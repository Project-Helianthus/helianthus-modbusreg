package tesla

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
)

func TestRestartedChargerIsMetByAFreshActivationWindow(t *testing.T) {
	harness := newTeslaGen3ReadHarness(t, func(config *Gen3ReadAcquisitionConfig) {
		config.Operations = []FC100Operation{FC100OperationWCGetVitals, FC100OperationWCGetSystemInfo}
	})
	acq := harness.acquisition
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	first := harness.endpoint()
	first.push(hscVitalsTerminal(t))
	initial, err := acq.Acquire(ctx, FC100OperationWCGetVitals)
	if err != nil || initial.State != Gen3ReadEvidenceAck {
		t.Fatalf("initial read = %s, %v", initial.State, err)
	}
	harness.clock.advance(time.Minute)
	for range 4 {
		first.push(teslaGen3FakeStep{outcome: "timeout"})
	}
	records, err := acq.PollOnce(ctx)
	if err != nil || len(records) != 2 || records[0].State != Gen3ReadEvidenceTimeout || records[1].State != Gen3ReadEvidenceTimeout ||
		records[0].Attempt != 2 || records[1].Attempt != 2 || first.exchanges() != 5 {
		t.Fatalf("timeout cycle = %v, %v, exchanges %d", records, err, first.exchanges())
	}
	if retained, ok := acq.Retained(FC100OperationWCGetVitals); !ok || retained.Current || retained.LastGood.RequestID != initial.RequestID {
		t.Fatalf("prior observation = %+v", retained)
	}
	if acq.State() != Gen3ReadLifecycleUnavailable || acq.ActivationOpening() != nil {
		t.Errorf("timeout cycle left state %s with opening %v", acq.State(), acq.ActivationOpening())
	}
	wire := newRestartingChargerWire()
	acq.config.Activation = restartingChargerActivation(func(ctx context.Context, _ HSCActivationRequest) (HSCActivationReport, error) {
		close(wire.listening)
		return wire.activate(ctx)
	})
	restarted := make(chan error, 1)
	go func() { restarted <- acq.Restart(ctx) }()
	select {
	case <-wire.listening:
	case err := <-restarted:
		t.Fatalf("Restart returned without a new activation window: %v", err)
	case <-ctx.Done():
		t.Fatal("Restart did not open activation")
	}
	wire.completeActivation(t, ctx)
	select {
	case err := <-restarted:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("Restart did not establish readiness")
	}
	opening := acq.ActivationOpening()
	if opening == nil || opening.Epoch != initial.LifecycleEpoch+1 ||
		opening.Basis != HSCActivationBasisDriverExchange || !hscActivationReportAccepted(opening.Report) {
		t.Fatalf("no echo/pass for the restarted station: %+v", opening)
	}
	harness.endpoint().push(hscVitalsTerminal(t))
	next, err := acq.Acquire(ctx, FC100OperationWCGetVitals)
	if err != nil || next.State != Gen3ReadEvidenceAck || next.LifecycleEpoch != opening.Epoch || next.EndpointInstance == initial.EndpointInstance {
		t.Fatalf("new epoch read = %+v, %v", next, err)
	}
	t.Log("both reads timed out after two attempts; Restart opened epoch 2 with an echo and pass, and the next read acknowledged")
}

func TestStartUpProbeSeenDuringAReadOpensActivation(t *testing.T) {
	for _, basis := range []HSCActivationBasis{HSCActivationBasisDriverExchange, HSCActivationBasisReadinessProbe} {
		t.Run(string(basis), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			wire := newRestartingChargerWire()
			config := teslaGen3ReadTestConfig(t, nil)
			config.Operations = []FC100Operation{FC100OperationWCGetVitals}
			config.PollInterval = time.Minute
			config.ActivationTimeout = 100 * time.Millisecond
			config.ReadinessProbe = basis == HSCActivationBasisReadinessProbe
			config.Open = func(cfg modbus.RTUProductionConfig) (Gen3ReadEndpoint, error) {
				wire.endpoint = &teslaGen3FakeEndpoint{config: cfg, generation: 1}
				return wire, nil
			}
			vitals := hscVitalsTerminal(t)
			config.Activation = restartingChargerActivation(func(ctx context.Context, request HSCActivationRequest) (HSCActivationReport, error) {
				if request.Epoch == 1 {
					return hscActivationSuccess(), nil
				}
				if request.Owned != wire || wire.endpoint.recovers != 1 || wire.endpoint.fenced {
					return HSCActivationReport{}, errors.New("activation did not recover the owned endpoint")
				}
				close(wire.listening)
				if basis == HSCActivationBasisReadinessProbe {
					<-ctx.Done()
					wire.endpoint.push(vitals)
					return HSCActivationReport{}, nil
				}
				return wire.activate(ctx)
			})
			acq, err := NewGen3ReadAcquisition(config)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = acq.Close() }()
			if err := acq.Start(ctx); err != nil {
				t.Fatal(err)
			}
			wire.endpoint.push(vitals)
			initial, err := acq.Acquire(ctx, FC100OperationWCGetVitals)
			if err != nil || initial.State != Gen3ReadEvidenceAck {
				t.Fatalf("initial read = %s, %v", initial.State, err)
			}
			type result struct {
				record Gen3ReadRecord
				err    error
			}
			done := make(chan result, 1)
			go func() {
				record, err := acq.Acquire(ctx, FC100OperationWCGetVitals)
				done <- result{record, err}
			}()
			select {
			case <-wire.started:
			case <-ctx.Done():
				t.Fatal("addressed read did not begin")
			}
			wire.received <- HSCActivationGreeting()
			select {
			case <-wire.listening:
			case got := <-done:
				t.Fatalf("read returned before opening activation: %s, %v", got.record.State, got.err)
			case <-ctx.Done():
				t.Fatal("activation window did not open during the read")
			}
			if acq.State() != Gen3ReadLifecycleActivating || acq.ActivationOpening() != nil {
				t.Fatalf("prior readiness survived: %s, %+v", acq.State(), acq.ActivationOpening())
			}
			select {
			case echo := <-wire.echoed:
				t.Fatalf("the consumed probe was echoed: %x", echo)
			default:
			}
			if basis == HSCActivationBasisDriverExchange {
				wire.completeActivation(t, ctx)
			}
			select {
			case got := <-done:
				frames := got.record.ResponseADUs()
				if got.err != nil || got.record.State != Gen3ReadEvidenceTimeout || len(frames) != 1 || !bytes.Equal(frames[0], HSCActivationGreeting()) {
					t.Fatalf("interrupted read = %+v, %v", got.record, got.err)
				}
			case <-ctx.Done():
				t.Fatal("the interrupted read did not finish")
			}
			opening := acq.ActivationOpening()
			if acq.State() != Gen3ReadLifecycleReady || opening == nil || opening.Epoch != initial.LifecycleEpoch+1 || opening.Basis != basis {
				t.Fatalf("readiness after activation = %s, %+v", acq.State(), opening)
			}
			if basis == HSCActivationBasisReadinessProbe {
				if retained, ok := acq.Retained(FC100OperationWCGetVitals); !ok || !retained.Current || retained.LastGood.LifecycleEpoch != opening.Epoch {
					t.Fatalf("acknowledged readiness read was not retained: %+v", retained)
				}
			}
			wire.endpoint.push(vitals)
			next, err := acq.Acquire(ctx, FC100OperationWCGetVitals)
			if err != nil || next.State != Gen3ReadEvidenceAck || next.Generation <= initial.Generation || next.LifecycleEpoch != opening.Epoch {
				t.Fatalf("new epoch read = %+v, %v", next, err)
			}
			t.Logf("the read opened activation before any poll tick; epoch 2 became ready via %s", basis)
		})
	}
}

func TestBufferedStartUpProbeInvalidatesAnAddressedReceipt(t *testing.T) {
	for _, tc := range []struct {
		name        string
		buffered    []byte
		wantRestart bool
	}{
		{name: "probe-after-refusal", buffered: append(HSCActivationRefusal(), HSCActivationGreeting()...), wantRestart: true},
		{name: "incomplete-probe", buffered: HSCActivationGreeting()[:5]},
		{name: "ordinary-payload"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			harness := newTeslaGen3ReadHarness(t, nil)
			body := append([]byte{0x08, 0x01, 0x7a, 0x06}, HSCActivationGreeting()...)
			harness.endpoint().push(teslaGen3FakeStep{
				receive:  func(context.Context) []byte { return tc.buffered },
				terminal: teslaGen3ReadTerminal(t, FC100OperationWCGetVitals, body),
			})
			record, err := harness.acquisition.Acquire(context.Background(), FC100OperationWCGetVitals)
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantRestart {
				if record.State != Gen3ReadEvidenceIndeterminate || record.TerminalBody() != nil ||
					harness.witness.calls() != 2 || harness.opens != 2 {
					t.Fatalf("buffered probe did not retire the addressed receipt: %+v", record)
				}
			} else if record.State != Gen3ReadEvidenceAck || harness.witness.calls() != 1 || harness.opens != 1 {
				t.Fatalf("ordinary receipt unexpectedly restarted activation: %+v", record)
			}
		})
	}
}

func TestPollWithAnAcknowledgedOperationKeepsReadiness(t *testing.T) {
	harness := newTeslaGen3ReadHarness(t, func(config *Gen3ReadAcquisitionConfig) {
		config.Operations = []FC100Operation{FC100OperationWCGetVitals, FC100OperationWCGetSystemInfo}
	})
	endpoint := harness.endpoint()
	endpoint.push(teslaGen3FakeStep{outcome: "timeout"})
	endpoint.push(teslaGen3FakeStep{outcome: "timeout"})
	endpoint.push(teslaGen3FakeStep{terminal: teslaGen3ReadTerminal(t, FC100OperationWCGetSystemInfo, []byte{0x08, 0x01})})
	records, err := harness.acquisition.PollOnce(context.Background())
	opening := harness.acquisition.ActivationOpening()
	if err != nil || len(records) != 2 || records[0].State != Gen3ReadEvidenceTimeout || records[1].State != Gen3ReadEvidenceAck ||
		opening == nil || opening.Epoch != 1 || harness.acquisition.State() != Gen3ReadLifecycleReady {
		t.Fatalf("mixed cycle = %v, %v, opening %+v", records, err, opening)
	}
}

type restartingChargerActivation func(context.Context, HSCActivationRequest) (HSCActivationReport, error)

func (f restartingChargerActivation) DriveTeslaHSCActivation(ctx context.Context, request HSCActivationRequest) (HSCActivationReport, error) {
	return f(ctx, request)
}

type restartingChargerWire struct {
	endpoint  *teslaGen3FakeEndpoint
	received  chan []byte
	started   chan struct{}
	listening chan struct{}
	nextProbe chan []byte
	echoed    chan []byte
	pass      chan []byte
}

func newRestartingChargerWire() *restartingChargerWire {
	return &restartingChargerWire{
		received:  make(chan []byte, 1),
		started:   make(chan struct{}),
		listening: make(chan struct{}),
		nextProbe: make(chan []byte, 1),
		echoed:    make(chan []byte, 1),
		pass:      make(chan []byte, 1),
	}
}

func (w *restartingChargerWire) completeActivation(t *testing.T, ctx context.Context) {
	t.Helper()
	w.nextProbe <- HSCActivationGreeting()
	select {
	case echo := <-w.echoed:
		if !bytes.Equal(echo, HSCActivationGreeting()) {
			t.Fatalf("next probe echo = %x", echo)
		}
	case <-ctx.Done():
		t.Fatal("the station's next probe was not echoed")
	}
	w.pass <- HSCActivationConfirmation()
}

func (w *restartingChargerWire) ExchangePrivateFunction(ctx context.Context, unit byte, request modbus.PrivateFunctionRequest, policy modbus.PrivateFunctionResponsePolicy, classifier modbus.RTUPrivateFunctionResponseClassifier) ([]modbus.RTUPrivateFunctionResponseADU, modbus.RTUPrivateFunctionEvidence, error) {
	if w.endpoint.exchanges() != 1 {
		return w.endpoint.ExchangePrivateFunction(ctx, unit, request, policy, classifier)
	}
	w.endpoint.push(teslaGen3FakeStep{outcome: "timeout", started: w.started, receive: w.receiveProbe})
	return w.endpoint.ExchangePrivateFunction(ctx, unit, request, policy, classifier)
}

func (w *restartingChargerWire) receiveProbe(ctx context.Context) []byte {
	select {
	case probe := <-w.received:
		return probe
	case <-ctx.Done():
		return nil
	}
}

func (w *restartingChargerWire) Recover(ctx context.Context) error { return w.endpoint.Recover(ctx) }
func (w *restartingChargerWire) Close() error                      { return w.endpoint.Close() }

func (w *restartingChargerWire) activate(ctx context.Context) (HSCActivationReport, error) {
	var probe []byte
	select {
	case probe = <-w.nextProbe:
	case <-ctx.Done():
		return HSCActivationReport{}, ctx.Err()
	}
	w.echoed <- bytes.Clone(probe)
	select {
	case pass := <-w.pass:
		return HSCActivationReport{Events: []HSCActivationEvent{
			{Kind: HSCActivationEventGreeting, Bytes: probe},
			{Kind: HSCActivationEventEcho, Bytes: probe},
			{Kind: HSCActivationEventConfirmation, Bytes: pass},
		}}, nil
	case <-ctx.Done():
		return HSCActivationReport{}, ctx.Err()
	}
}
