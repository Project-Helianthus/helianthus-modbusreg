package driver

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/evse/reader"
	"github.com/Project-Helianthus/helianthus-modbusreg/tesla"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/life"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func TestChargerStartsWhenSerialDeviceAppearsLater(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	t.Cleanup(cancel)
	path := filepath.Join(t.TempDir(), "synthetic-serial")
	config := gen3StartOptions(t, func(*gen3Options) {})
	config.Transport, _ = json.Marshal(map[string]string{"serial_path": path})
	var opens atomic.Int32
	host := startChargerHost(t, ctx, config, func(cfg modbus.RTUProductionConfig) (tesla.Gen3ReadEndpoint, error) {
		opens.Add(1)
		if err := modbus.ValidateRTUProductionConfig(cfg); err != nil {
			return nil, err
		}
		if _, err := os.Stat(cfg.Serial.Path); err != nil {
			return nil, err
		}
		return openChargerCurrentReplay(cfg)
	})
	waitForChargerStartRetry(t, ctx, host)
	if opens.Load() != 1 {
		t.Fatalf("serial opens before the path appeared = %d, want 1", opens.Load())
	}
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	awaitChargerStartState(t, ctx, host, life.ObservedRunning)
	if opens.Load() != 2 {
		t.Fatalf("serial opens after the path appeared = %d, want 2", opens.Load())
	}
	t.Log("serial path absent: BACKOFF with RETRY_SCHEDULED; path present: RUNNING after the second open")
}

func TestChargerInRoutedModeIsFoundByTheReadinessRead(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		name, want := "enabled", life.ObservedRunning
		if !enabled {
			name, want = "default-off", life.ObservedBackoff
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			t.Cleanup(cancel)
			config := gen3StartOptions(t, func(options *gen3Options) {
				options.Charger.ReadinessProbe = enabled
				options.Charger.ActivationTimeout = 30 * time.Millisecond
			})
			opened := make(chan *silentRoutedCharger, 1)
			host := startChargerHost(t, ctx, config, func(cfg modbus.RTUProductionConfig) (tesla.Gen3ReadEndpoint, error) {
				endpoint, err := openChargerCurrentReplay(cfg)
				if err != nil {
					return nil, err
				}
				replay := endpoint.(*gen3CurrentReplay)
				replay.activated.Store(true)
				station := &silentRoutedCharger{gen3CurrentReplay: replay}
				opened <- station
				return station, nil
			})
			if enabled {
				awaitChargerStartState(t, ctx, host, want)
			} else {
				waitForChargerStartRetry(t, ctx, host)
			}
			station := <-opened
			if got := station.requests.Load(); (got != 0) != enabled {
				t.Fatalf("routed read count = %d, readiness enabled = %t", got, enabled)
			}
			if station.writes.Load() != 0 {
				t.Fatal("addressed write issued during readiness")
			}
			if enabled {
				t.Log("silent window followed by acknowledged readiness read: RUNNING")
			} else {
				select {
				case <-opened:
					t.Log("silent window with no readiness read: BACKOFF with RETRY_SCHEDULED, followed by another open")
				case <-ctx.Done():
					t.Fatal("the scheduled attempt did not open the serial path again")
				}
			}
		})
	}
}

func TestChargerPlansAndStartsWithTheConfiguredActivationBounds(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), life.DefaultOperationBudget)
	t.Cleanup(cancel)
	config := gen3StartOptions(t, func(options *gen3Options) {
		options.Charger.ReadinessProbe = true
		options.Graph = reader.GraphConfig{}
		options.Charger.MaxAttempts = 3
		options.Charger.ActivationTimeout = 20 * time.Second
		options.Activation = gen3ActivationBounds{MaxEchoes: 10, TurnaroundBudget: 20 * time.Second, MaxCapture: 256}
	})
	started := make(chan modbus.RTUActivationEchoConfig, 1)
	factory := new(Factory)
	plans, err := factory.Plan(config)
	if err != nil {
		t.Fatal(err)
	}
	instance, err := factory.Construct(ctx, plans[0])
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { instance.Stop(context.Background()) })
	charger := instance.(*gen3Instance)
	charger.open = func(cfg modbus.RTUProductionConfig) (tesla.Gen3ReadEndpoint, error) {
		if err := modbus.ValidateRTUProductionConfig(cfg); err != nil {
			return nil, err
		}
		endpoint, err := openChargerCurrentReplay(cfg)
		if err != nil {
			return nil, err
		}
		replay := endpoint.(*gen3CurrentReplay)
		replay.activated.Store(true)
		return configuredActivationCharger{silentRoutedCharger: silentRoutedCharger{replay}, started: started}, nil
	}
	session := &growattTestSession{instance: "evse-east", members: map[string]semdriver.NativeReader{}}
	if err := instance.Start(ctx, session); err != nil {
		t.Fatal(err)
	}
	got := <-started
	if got.Window != 20*time.Second || got.TurnaroundBudget != 20*time.Second || got.MaxEchoes != 10 || got.MaxCapture != 256 {
		t.Fatalf("applied activation bounds changed: %+v", got)
	}
	acq := charger.reader.Load().Acquisition()
	opening := acq.ActivationOpening()
	read, ok := acq.Retained(tesla.FC100OperationWCGetProvisional)
	if opening == nil || opening.Basis != tesla.HSCActivationBasisReadinessProbe || !ok || !read.Current || read.LastGood.MaxAttempts != 3 {
		t.Fatalf("expected a readiness read with the configured attempt bound: %+v, %+v", opening, read)
	}
	wantRetry := semdriver.RetryPolicy{
		Budget: 1, InitialDelay: time.Second, MaxDelay: 5 * time.Second, JitterRatio: -1,
		Persistent: semdriver.PersistentRetry{Enabled: true, InitialDelay: time.Second, MaxDelay: 5 * time.Second},
	}
	if plans[0].RetryPolicy != wantRetry {
		t.Fatalf("retry policy = %+v, want %+v", plans[0].RetryPolicy, wantRetry)
	}
	t.Log("a 20 s silent activation and the readiness read completed within the host's default 30 s start budget")
}

func TestChargerActivationKeepsEchoLimitAndWriteFault(t *testing.T) {
	for _, tc := range []struct {
		name     string
		evidence modbus.RTUActivationEchoEvidence
		err      error
	}{
		{name: "echo-limit", evidence: modbus.RTUActivationEchoEvidence{TerminalOutcome: "echo_limit_reached",
			Capture: tesla.HSCActivationGreeting(), Events: []modbus.RTUActivationEchoEvent{{Kind: modbus.RTUActivationEchoEventEcho}}}, err: context.DeadlineExceeded},
		{name: "write-fault", evidence: modbus.RTUActivationEchoEvidence{TerminalOutcome: "write_fault",
			Capture: tesla.HSCActivationGreeting(), Events: []modbus.RTUActivationEchoEvent{{Kind: modbus.RTUActivationEchoEventGreeting}}}, err: io.ErrShortWrite},
		{name: "partial-probe", evidence: modbus.RTUActivationEchoEvidence{TerminalOutcome: "window_ended",
			Capture: tesla.HSCActivationGreeting()[:3]}, err: context.DeadlineExceeded},
		{name: "echo-without-pass", evidence: modbus.RTUActivationEchoEvidence{TerminalOutcome: "window_ended",
			Capture: tesla.HSCActivationGreeting(), Events: []modbus.RTUActivationEchoEvent{{Kind: modbus.RTUActivationEchoEventEcho}}}, err: context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var fenced atomic.Bool
			activation := gen3ActivationDriver{endpoint: "charger-east", window: time.Second, fenced: &fenced}
			endpoint := activationTestEndpoint{exchange: func(context.Context, modbus.RTUActivationEchoConfig) (modbus.RTUActivationEchoEvidence, error) {
				return tc.evidence, tc.err
			}}
			if _, err := activation.DriveTeslaHSCActivation(context.Background(), tesla.HSCActivationRequest{Endpoint: "charger-east", Owned: endpoint}); !errors.Is(err, tc.err) {
				t.Fatalf("activation error = %v, want %v", err, tc.err)
			}
		})
	}
}

func gen3StartOptions(t *testing.T, edit func(*gen3Options)) semdriver.Config {
	t.Helper()
	config := gen3CurrentTestConfig(t)
	var options factoryOptions
	if err := json.Unmarshal(config.Options, &options); err != nil {
		t.Fatal(err)
	}
	options.TeslaHSC.Charger.ResponseTimeout = time.Second
	edit(options.TeslaHSC)
	var err error
	config.Options, err = json.Marshal(options)
	if err != nil {
		t.Fatal(err)
	}
	return config
}

type silentRoutedCharger struct{ *gen3CurrentReplay }

func (*silentRoutedCharger) ExchangeActivationEcho(ctx context.Context, _ modbus.RTUActivationEchoConfig) (modbus.RTUActivationEchoEvidence, error) {
	<-ctx.Done()
	return modbus.RTUActivationEchoEvidence{TerminalOutcome: "window_ended"}, ctx.Err()
}

type configuredActivationCharger struct {
	silentRoutedCharger
	started chan modbus.RTUActivationEchoConfig
}

func (e configuredActivationCharger) ExchangeActivationEcho(ctx context.Context, config modbus.RTUActivationEchoConfig) (modbus.RTUActivationEchoEvidence, error) {
	e.started <- config
	return e.silentRoutedCharger.ExchangeActivationEcho(ctx, config)
}

type chargerStartFactory struct {
	*Factory
	open tesla.Gen3ReadEndpointOpener
}

func (f chargerStartFactory) Construct(ctx context.Context, plan semdriver.InstancePlan) (semdriver.Instance, error) {
	instance, err := f.Factory.Construct(ctx, plan)
	if err == nil {
		instance.(*gen3Instance).open = f.open
	}
	return instance, err
}

func startChargerHost(t *testing.T, ctx context.Context, config semdriver.Config, open tesla.Gen3ReadEndpointOpener) *runtime.Runtime {
	t.Helper()
	host, err := runtime.OpenHost(ctx, life.Installation{
		Key: "installation.test", Bridge: "bridge.test", StateDir: t.TempDir(),
		Instances: []life.InstanceConfig{{Driver: modbusKind, Instance: semdriver.InstanceKey(config.Instance), Enabled: true, Config: config}},
	}, runtime.HostOptions{}, chargerStartFactory{Factory: new(Factory), open: open})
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
	return host
}

func waitForChargerStartRetry(t *testing.T, ctx context.Context, host *runtime.Runtime) {
	t.Helper()
	status := awaitChargerStartState(t, ctx, host, life.ObservedBackoff)
	if status.Reason != life.ReasonRetryScheduled || status.NextAttempt != 1 || status.NextAttemptUTC.IsZero() {
		t.Fatalf("start retry = %s (%s), next attempt %d at %v", status.ObservedState, status.Reason, status.NextAttempt, status.NextAttemptUTC)
	}
}

func awaitChargerStartState(t *testing.T, ctx context.Context, host *runtime.Runtime, want life.ObservedState) life.Status {
	t.Helper()
	for {
		status, changed, err := host.Watch(life.Ref{Driver: modbusKind, Instance: "evse-east"})
		if err != nil {
			t.Fatal(err)
		}
		if status.ObservedState == want {
			return status
		}
		if status.ObservedState == life.ObservedFailed || status.ObservedState == life.ObservedRunning || (status.ObservedState == life.ObservedBackoff && want != life.ObservedRunning) {
			t.Fatalf("want %s, got %s (%s), next attempt %d", want, status.ObservedState, status.Reason, status.NextAttempt)
		}
		select {
		case <-ctx.Done():
			t.Fatalf("waiting for %s: %v", want, ctx.Err())
		case <-changed:
		}
	}
}
