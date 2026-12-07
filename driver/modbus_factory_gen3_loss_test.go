package driver

import (
	"context"
	"io/fs"
	"sync/atomic"
	"testing"
	"time"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-modbusreg/tesla"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/life"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func TestRunningChargerRetriesAfterProviderLoss(t *testing.T) {
	for _, tc := range []struct {
		name          string
		deviceAbsent  bool
		chargerSilent bool
	}{
		{name: "serial device removed", deviceAbsent: true},
		{name: "charger silent", chargerSilent: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
			t.Cleanup(cancel)
			var line chargerLossLine
			host, started := startChargerLossHost(t, ctx, &line)
			awaitChargerStartState(t, ctx, host, life.ObservedRunning)
			before := awaitSuccessfulChargerStart(t, ctx, started)
			waitChargerCurrent(t, ctx, before.instance.reader.Load())
			line.deviceAbsent.Store(tc.deviceAbsent)
			line.silent.Store(tc.chargerSilent)

			waiting := awaitChargerLossBackoff(t, ctx, host)
			if waiting.Reason != life.ReasonRetryScheduled || waiting.NextAttempt < 1 || waiting.NextAttemptUTC.IsZero() {
				t.Fatalf("expected a scheduled retry with an attempt and due time: %+v", waiting)
			}
			if line.firstTimeouts.Load() < 2 || (tc.deviceAbsent && line.failedOpens.Load() == 0) ||
				(tc.chargerSilent && line.readinessTimeouts.Load() == 0) {
				t.Fatalf("poll timeouts = %d, failed opens = %d, silent-window readiness timeouts = %d",
					line.firstTimeouts.Load(), line.failedOpens.Load(), line.readinessTimeouts.Load())
			}
			assertChargerGenerationFenced(t, ctx, before)
			line.deviceAbsent.Store(false)
			line.silent.Store(false)
			awaitChargerStartState(t, ctx, host, life.ObservedRunning)
			after := awaitSuccessfulChargerStart(t, ctx, started)
			if signal := after.instance.TerminalFailure(); after.instance == before.instance || signal == nil || signal == before.instance.TerminalFailure() {
				t.Fatal("recovery reused the retired provider generation")
			}
			waitChargerCurrent(t, ctx, after.instance.reader.Load())
			t.Logf("BACKOFF with RETRY_SCHEDULED, attempt %d with due time; RUNNING with a fresh provider generation", waiting.NextAttempt)
		})
	}
}

type chargerLossFactory struct {
	chargerStartFactory
	started chan gen3ReplayStart
}

func (f chargerLossFactory) Construct(ctx context.Context, plan semdriver.InstancePlan) (semdriver.Instance, error) {
	instance, err := f.chargerStartFactory.Construct(ctx, plan)
	if err != nil {
		return nil, err
	}
	return gen3ReplayInstance{gen3Instance: instance.(*gen3Instance), started: f.started}, nil
}

func startChargerLossHost(t *testing.T, ctx context.Context, line *chargerLossLine) (*runtime.Runtime, <-chan gen3ReplayStart) {
	t.Helper()
	config := chargerLossOptions(t)
	factory := chargerLossFactory{chargerStartFactory: chargerStartFactory{Factory: new(Factory), open: line.open}, started: make(chan gen3ReplayStart, 8)}
	host, err := runtime.OpenHost(ctx, life.Installation{
		Key: "installation.test", Bridge: "bridge.test", StateDir: t.TempDir(),
		Instances: []life.InstanceConfig{{Driver: modbusKind, Instance: semdriver.InstanceKey(config.Instance), Enabled: true, Config: config}},
	}, runtime.HostOptions{}, factory)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := host.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	if err := host.Start(ctx); err != nil {
		t.Fatal(err)
	}
	return host, factory.started
}

func awaitSuccessfulChargerStart(t *testing.T, ctx context.Context, started <-chan gen3ReplayStart) gen3ReplayStart {
	t.Helper()
	for {
		select {
		case start := <-started:
			if start.err == nil {
				return start
			}
		case <-ctx.Done():
			t.Fatal("host did not start a provider")
		}
	}
}

func assertChargerGenerationFenced(t *testing.T, ctx context.Context, before gen3ReplayStart) {
	t.Helper()
	if !before.instance.fenced.Load() {
		t.Fatal("host did not fence the failed provider")
	}
	if tx, err := before.session.Publisher().Begin(ctx); err == nil {
		_ = tx.Abort(ctx)
		t.Fatal("the failed provider's publication session still admits transactions")
	}
}

func TestRunningChargerKeepsGenerationAfterLocalRecovery(t *testing.T) {
	for _, tc := range []struct {
		name           string
		dropOne        bool
		expectedOpens  int32
		expectedMisses int32
	}{
		{name: "one lost reply", dropOne: true, expectedOpens: 1, expectedMisses: 1},
		{name: "local restart succeeds", expectedOpens: 2, expectedMisses: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
			t.Cleanup(cancel)
			var line chargerLossLine
			host := startChargerHost(t, ctx, chargerLossOptions(t), line.open)
			awaitChargerStartState(t, ctx, host, life.ObservedRunning)
			waitForChargerLossFixture(t, ctx, func() bool { return line.firstReads.Load() > 0 })
			ref := life.Ref{Driver: modbusKind, Instance: "evse-east"}
			before, changed, err := host.Watch(ref)
			if err != nil {
				t.Fatal(err)
			}
			if tc.dropOne {
				line.dropNext.Store(true)
			} else {
				line.firstSilent.Store(true)
			}
			waitForChargerLossFixture(t, ctx, func() bool { return line.recoveredReads.Load() > 0 })
			after, err := host.Snapshot(ref)
			if err != nil {
				t.Fatal(err)
			}
			if after.ObservedState != life.ObservedRunning || after.Generation != before.Generation {
				t.Fatalf("local recovery changed the host generation or state: before %+v, after %+v", before, after)
			}
			select {
			case <-changed:
				t.Fatal("local recovery changed the host lifecycle")
			default:
			}
			if opens, misses := line.opens.Load(), line.firstTimeouts.Load(); opens != tc.expectedOpens || misses != tc.expectedMisses {
				t.Fatalf("opens = %d, poll timeouts = %d; want %d and %d", opens, misses, tc.expectedOpens, tc.expectedMisses)
			}
			t.Logf("RUNNING generation %d with no lifecycle transition", after.Generation)
		})
	}
}

func chargerLossOptions(t *testing.T) semdriver.Config {
	t.Helper()
	return gen3StartOptions(t, func(options *gen3Options) {
		cfg := &options.Charger
		cfg.ReadinessProbe = true
		cfg.MaxAttempts = 2
		cfg.ActivationTimeout = 30 * time.Millisecond
		cfg.PollInterval = 10 * time.Millisecond
		cfg.Windows[tesla.FC100OperationWCGetProvisional] = tesla.Gen3ReadWindow{Freshness: time.Millisecond, Retention: time.Second}
	})
}

func awaitChargerLossBackoff(t *testing.T, ctx context.Context, host *runtime.Runtime) life.Status {
	t.Helper()
	for {
		status, changed, err := host.Watch(life.Ref{Driver: modbusKind, Instance: "evse-east"})
		if err != nil {
			t.Fatal(err)
		}
		if status.ObservedState == life.ObservedBackoff {
			return status
		}
		if status.ObservedState == life.ObservedFailed {
			t.Fatalf("expected BACKOFF, got %s (%s)", status.ObservedState, status.Reason)
		}
		select {
		case <-ctx.Done():
			t.Fatalf("expected BACKOFF, stayed %s (%s)", status.ObservedState, status.Reason)
		case <-changed:
		}
	}
}

func waitForChargerLossFixture(t *testing.T, ctx context.Context, ready func() bool) {
	t.Helper()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for !ready() {
		select {
		case <-ctx.Done():
			t.Fatal("synthetic charger did not complete the expected read")
		case <-ticker.C:
		}
	}
}

type chargerLossLine struct {
	deviceAbsent, silent, dropNext, firstSilent   atomic.Bool
	opens, failedOpens, firstReads, firstTimeouts atomic.Int32
	readinessTimeouts, recoveredReads             atomic.Int32
}

func (l *chargerLossLine) open(cfg modbus.RTUProductionConfig) (tesla.Gen3ReadEndpoint, error) {
	if l.deviceAbsent.Load() {
		l.failedOpens.Add(1)
		return nil, fs.ErrNotExist
	}
	return &chargerLossEndpoint{
		gen3LifecycleEndpoint: gen3LifecycleEndpoint{endpoint: cfg.Endpoint},
		line:                  l, cfg: cfg, first: l.opens.Add(1) == 1, generation: 1,
	}, nil
}

type chargerLossEndpoint struct {
	gen3LifecycleEndpoint
	line         *chargerLossLine
	cfg          modbus.RTUProductionConfig
	first        bool
	silentWindow bool
	generation   uint64
	requests     uint64
}

func (e *chargerLossEndpoint) ExchangeActivationEcho(ctx context.Context, cfg modbus.RTUActivationEchoConfig) (modbus.RTUActivationEchoEvidence, error) {
	if !e.line.silent.Load() {
		return e.gen3LifecycleEndpoint.ExchangeActivationEcho(ctx, cfg)
	}
	<-ctx.Done()
	e.silentWindow = true
	return modbus.RTUActivationEchoEvidence{TerminalOutcome: "window_ended"}, ctx.Err()
}

func (e *chargerLossEndpoint) ExchangePrivateFunction(_ context.Context, unit byte, request modbus.PrivateFunctionRequest, _ modbus.PrivateFunctionResponsePolicy, _ modbus.RTUPrivateFunctionResponseClassifier) ([]modbus.RTUPrivateFunctionResponseADU, modbus.RTUPrivateFunctionEvidence, error) {
	candidate := modbus.RTUPrivateFunctionAdmissionRequest{Endpoint: e.cfg.Endpoint, Generation: e.generation, UnitID: unit, Function: request.FunctionCode(), Payload: request.Payload()}
	if !e.cfg.PrivateFunction.Admission.AdmitRTUPrivateFunction(candidate) {
		return nil, modbus.RTUPrivateFunctionEvidence{}, fs.ErrPermission
	}
	adu, err := modbus.EncodeRTUPrivateFunctionADU(unit, request)
	if err != nil {
		return nil, modbus.RTUPrivateFunctionEvidence{}, err
	}
	e.requests++
	mono := time.Duration(e.requests) * time.Millisecond
	evidence := modbus.RTUPrivateFunctionEvidence{Endpoint: e.cfg.Endpoint, Generation: e.generation, RequestID: e.requests, UnitID: unit,
		Function: request.FunctionCode(), RequestADU: adu, SentAt: mono, ReceivedAt: mono + time.Nanosecond,
		ReceiptWall: time.Now(), ClockEpoch: "clock:charger-loss"}
	if e.line.deviceAbsent.Load() || e.line.silent.Load() || (e.first && e.line.firstSilent.Load()) || e.line.dropNext.Swap(false) {
		if e.first {
			e.line.firstTimeouts.Add(1)
		}
		if e.silentWindow {
			e.line.readinessTimeouts.Add(1)
		}
		evidence.TerminalOutcome = "transport_fault"
		return nil, evidence, context.DeadlineExceeded
	}
	return e.acknowledge(unit, request, evidence)
}

func (e *chargerLossEndpoint) acknowledge(unit byte, request modbus.PrivateFunctionRequest, evidence modbus.RTUPrivateFunctionEvidence) ([]modbus.RTUPrivateFunctionResponseADU, modbus.RTUPrivateFunctionEvidence, error) {
	response, err := modbus.NewPrivateFunctionRequest(request.FunctionCode(), provisionalReadbackPayload(12))
	if err != nil {
		return nil, evidence, err
	}
	adu, err := modbus.EncodeRTUPrivateFunctionADU(unit, response)
	if err != nil {
		return nil, evidence, err
	}
	echo, err := modbus.DecodeRTUPrivateFunctionResponseADU(unit, request, evidence.RequestADU)
	if err != nil {
		return nil, evidence, err
	}
	terminal, err := modbus.DecodeRTUPrivateFunctionResponseADU(unit, request, adu)
	if err != nil {
		return nil, evidence, err
	}
	evidence.ResponseADUs = [][]byte{evidence.RequestADU, adu}
	evidence.Current, evidence.IntegrityValid, evidence.TerminalOutcome = true, true, "success"
	if e.first {
		e.line.firstReads.Add(1)
	}
	if e.line.firstTimeouts.Load() != 0 {
		e.line.recoveredReads.Add(1)
	}
	return []modbus.RTUPrivateFunctionResponseADU{echo, terminal}, evidence, nil
}

func (e *chargerLossEndpoint) Recover(context.Context) error {
	e.generation++
	return nil
}
