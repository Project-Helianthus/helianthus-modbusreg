package driver

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/evse/reader"
	"github.com/Project-Helianthus/helianthus-modbusreg/tesla"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func gen3FixtureConfig(t *testing.T, activation gen3ActivationBounds) semdriver.Config {
	t.Helper()
	options := json.RawMessage(`{"tesla_gen3_hsc":{"evse":"evse-east","connector":"connector-east",
		"charger":{"Endpoint":"charger-east","Node":1,"Version":"wc3_24_44_3","ResponseTimeout":1000000000,
			"MaxResponseDelay":10000000,"MaxQuiescence":100000000,"PollInterval":1000000000,
			"AcquisitionDeadline":1000000000,"ActivationTimeout":200000000,"MaxAttempts":1,
			"Operations":["` + string(tesla.FC100OperationWCGetVitals) + `"],
			"Windows":{"` + string(tesla.FC100OperationWCGetVitals) + `":{"Freshness":1000000000,"Retention":2000000000}}},
		"freshness":{"policy_id":"test.evse","version":"1.0.0","fresh_for_ns":"10000000","retain_for_ns":"20000000","max_wall_uncertainty_ns":"0"}}}`)
	config := semdriver.Config{Instance: "evse-east", Enabled: true, Transport: json.RawMessage(`{"serial_path":"/dev/synthetic-serial"}`), Options: options}
	var configured factoryOptions
	if err := json.Unmarshal(options, &configured); err != nil {
		t.Fatal(err)
	}
	configured.TeslaHSC.Activation = activation
	var err error
	config.Options, err = json.Marshal(map[string]*gen3Options{"tesla_gen3_hsc": configured.TeslaHSC})
	if err != nil {
		t.Fatal(err)
	}
	return config
}

func TestChargerFactoryRequiresExplicitActivationAndPlansWithoutOpening(t *testing.T) {
	factory := new(Factory)
	if _, err := factory.Plan(gen3FixtureConfig(t, gen3ActivationBounds{})); err == nil {
		t.Fatal("an absent activation policy was accepted")
	}
	bounds := gen3ActivationBounds{MaxEchoes: 2, MaxCapture: 100, TurnaroundBudget: 30 * time.Millisecond}
	config := gen3FixtureConfig(t, bounds)
	plans, err := factory.Plan(config)
	if err != nil {
		t.Fatal(err)
	}
	instance, err := factory.Construct(context.Background(), plans[0])
	if err != nil {
		t.Fatal(err)
	}
	charger := instance.(*gen3Instance)
	if charger.options.Activation != bounds || charger.options.Charger.SerialPath != "/dev/synthetic-serial" || charger.reader.Load() != nil {
		t.Fatal("the factory changed the configured activation or opened an endpoint")
	}
}

func TestChargerPlanRefusesWhatStartRefuses(t *testing.T) {
	bounds := gen3ActivationBounds{MaxEchoes: 2, MaxCapture: 100, TurnaroundBudget: 30 * time.Millisecond}
	for _, tc := range []struct {
		name   string
		change func(*gen3Options)
		reason string
	}{
		{"serial timing", func(o *gen3Options) { o.Charger.ResponseTimeout = 10 * time.Millisecond }, "rtu_production_config"},
		{"activation timeout", func(o *gen3Options) { o.Charger.ActivationTimeout = time.Minute + time.Nanosecond }, "time bound is invalid"},
		{"acquisition deadline", func(o *gen3Options) { o.Charger.AcquisitionDeadline = 5*time.Minute + time.Nanosecond }, "time bound is invalid"},
		{"deadline shorter than response timeout", func(o *gen3Options) { o.Charger.AcquisitionDeadline-- }, "time bound is invalid"},
		{"read window", func(o *gen3Options) {
			window := o.Charger.Windows[tesla.FC100OperationWCGetVitals]
			window.Retention = 24*time.Hour + time.Nanosecond
			o.Charger.Windows[tesla.FC100OperationWCGetVitals] = window
		}, "freshness or retention window is invalid"},
		{"unidentified version", func(o *gen3Options) { o.Charger.Version = "unidentified" }, "version_unidentified"},
		{"version below the read floor", func(o *gen3Options) { o.Charger.Version = "wc3_24_44_2" }, "below_floor"},
		{"empty evse", func(o *gen3Options) { o.EVSE = "" }, "publication.evse"},
		{"empty connector", func(o *gen3Options) { o.Connector = "" }, "publication.connector"},
		{"invalid graph", func(o *gen3Options) { o.Graph.Connectors[0].Slot = "invalid" }, "is not a number"},
		{"graph missing connector", func(o *gen3Options) { o.Graph.Connectors[0].Label = "connector-west" }, "graph has no connector"},
		{"graph evse mismatch", func(o *gen3Options) { o.Graph.EVSE = "evse-west" }, "differs from the publication evse"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := gen3FixtureConfig(t, bounds)
			var options factoryOptions
			if err := json.Unmarshal(config.Options, &options); err != nil {
				t.Fatal(err)
			}
			options.TeslaHSC.Graph = reader.GraphConfig{
				Station: "station-east", EVSE: "evse-east",
				Connectors: []reader.GraphConnector{{Label: "connector-east", Slot: "1"}},
			}
			tc.change(options.TeslaHSC)
			var err error
			config.Options, err = json.Marshal(options)
			if err != nil {
				t.Fatal(err)
			}
			factory := new(Factory)
			plans, err := factory.Plan(config)
			if err == nil {
				if len(plans) != 1 {
					t.Fatalf("plan returned %d plans without a refusal", len(plans))
				}
				ctx := context.Background()
				instance, err := factory.Construct(ctx, plans[0])
				if err != nil {
					t.Fatal(err)
				}
				instance.(*gen3Instance).open = func(config modbus.RTUProductionConfig) (tesla.Gen3ReadEndpoint, error) {
					if err := modbus.ValidateRTUProductionConfig(config); err != nil {
						return nil, err
					}
					t.Fatal("start reached the endpoint with a valid transport configuration")
					return nil, nil
				}
				t.Cleanup(func() { instance.Stop(ctx) })
				session := &growattTestSession{instance: "evse-east"}
				t.Fatalf("plan accepted the declaration; start returned %v", instance.Start(ctx, session))
			}
			if len(plans) != 0 || !strings.Contains(err.Error(), tc.reason) {
				t.Fatalf("plan returned %d plans, error %v; want refusal containing %q", len(plans), err, tc.reason)
			}
		})
	}
}

func TestChargerFactoryStartsOwnerAndPollsOnTheActivatedEndpoint(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	factory := new(Factory)
	config := gen3FixtureConfig(t, gen3ActivationBounds{MaxEchoes: 2, MaxCapture: 100, TurnaroundBudget: 30 * time.Millisecond})
	plans, err := factory.Plan(config)
	if err != nil {
		t.Fatal(err)
	}
	instance, err := factory.Construct(ctx, plans[0])
	if err != nil {
		t.Fatal(err)
	}
	defer instance.Stop(context.Background())
	owned := &gen3LifecycleEndpoint{polled: make(chan byte, 1)}
	instance.(*gen3Instance).open = func(config modbus.RTUProductionConfig) (tesla.Gen3ReadEndpoint, error) {
		if config.Endpoint != "charger-east" || config.Serial.Path != "/dev/synthetic-serial" || config.Serial.Baud != 115200 {
			t.Fatal("the reader opened different transport operands")
		}
		return owned, nil
	}
	session := &growattTestSession{instance: "evse-east", members: map[string]semdriver.NativeReader{}}
	if err := instance.Start(ctx, session); err != nil {
		t.Fatal(err)
	}
	select {
	case unit := <-owned.polled:
		if unit != 1 || !owned.activated.Load() || len(session.members) == 0 {
			t.Fatal("poll did not follow activation in the same instance")
		}
	case <-ctx.Done():
		t.Fatal("the configured owner never polled")
	}
	if report := instance.Stop(ctx); !report.Confirmed || report.Err != nil || !owned.closed.Load() {
		t.Fatalf("stop did not close the activated endpoint: %+v", report)
	}
}

type gen3LifecycleEndpoint struct {
	tesla.Gen3ReadEndpoint
	polled    chan byte
	endpoint  string
	activated atomic.Bool
	closed    atomic.Bool
}

func (e *gen3LifecycleEndpoint) ExchangeActivationEcho(_ context.Context, config modbus.RTUActivationEchoConfig) (modbus.RTUActivationEchoEvidence, error) {
	endpoint := e.endpoint
	if endpoint == "" {
		endpoint = "charger-east"
	}
	if config.Admission.AdmitRTUActivationEcho(modbus.RTUActivationEchoAdmissionRequest{Endpoint: endpoint, Generation: 1, Greeting: config.Greeting}) {
		e.activated.Store(true)
	}
	return modbus.RTUActivationEchoEvidence{Current: e.activated.Load(), ClockEpoch: "clock:test", Events: []modbus.RTUActivationEchoEvent{
		{Kind: modbus.RTUActivationEchoEventGreeting, Offset: time.Millisecond},
		{Kind: modbus.RTUActivationEchoEventEcho, Offset: 2 * time.Millisecond, Turnaround: time.Millisecond},
		{Kind: modbus.RTUActivationEchoEventConfirmation, Offset: 3 * time.Millisecond},
	}}, nil
}

func (e *gen3LifecycleEndpoint) ExchangePrivateFunction(ctx context.Context, unit byte, _ modbus.PrivateFunctionRequest, _ modbus.PrivateFunctionResponsePolicy, _ modbus.RTUPrivateFunctionResponseClassifier) ([]modbus.RTUPrivateFunctionResponseADU, modbus.RTUPrivateFunctionEvidence, error) {
	select {
	case e.polled <- unit:
	case <-ctx.Done():
	}
	return nil, modbus.RTUPrivateFunctionEvidence{}, context.Canceled
}

func (e *gen3LifecycleEndpoint) Close() error {
	e.closed.Store(true)
	return nil
}

type activationTestEndpoint struct {
	tesla.Gen3ReadEndpoint
	exchange func(context.Context, modbus.RTUActivationEchoConfig) (modbus.RTUActivationEchoEvidence, error)
}

func (e activationTestEndpoint) ExchangeActivationEcho(ctx context.Context, config modbus.RTUActivationEchoConfig) (modbus.RTUActivationEchoEvidence, error) {
	return e.exchange(ctx, config)
}

func TestChargerActivationUsesOwnedEchoAndCurrentEvidence(t *testing.T) {
	var fenced atomic.Bool
	activation := gen3ActivationDriver{endpoint: "charger-east", window: time.Second,
		bounds: gen3ActivationBounds{MaxEchoes: 2, MaxCapture: 100, TurnaroundBudget: 30 * time.Millisecond}, fenced: &fenced}
	observed := modbus.RTUActivationEchoEvidence{Current: true, ClockEpoch: "clock:test", Events: []modbus.RTUActivationEchoEvent{
		{Kind: modbus.RTUActivationEchoEventGreeting, Offset: time.Millisecond},
		{Kind: modbus.RTUActivationEchoEventEcho, Offset: 2 * time.Millisecond, Turnaround: time.Millisecond},
		{Kind: modbus.RTUActivationEchoEventConfirmation, Offset: 3 * time.Millisecond},
	}}
	if report := gen3ActivationReport(observed); len(report.Events) != 3 || report.Events[2].Kind != tesla.HSCActivationEventConfirmation {
		t.Fatalf("current confirmation was lost: %+v", report)
	}
	endpoint := activationTestEndpoint{exchange: func(_ context.Context, config modbus.RTUActivationEchoConfig) (modbus.RTUActivationEchoEvidence, error) {
		if config.MaxEchoes != 2 || config.MaxCapture != 100 || config.TurnaroundBudget != 30*time.Millisecond || config.Window != time.Second {
			t.Fatal("activation changed the caller bounds")
		}
		candidate := modbus.RTUActivationEchoAdmissionRequest{Endpoint: "charger-east", Generation: 1, Greeting: tesla.HSCActivationGreeting()}
		if !config.Admission.AdmitRTUActivationEcho(candidate) {
			t.Fatal("the matching active endpoint was rejected")
		}
		fenced.Store(true)
		if config.Admission.AdmitRTUActivationEcho(candidate) {
			t.Fatal("a fenced echo was admitted")
		}
		observed.Current = false
		return observed, nil
	}}
	report, err := activation.DriveTeslaHSCActivation(context.Background(), tesla.HSCActivationRequest{Endpoint: "charger-east", Owned: endpoint})
	if err != nil || report.ClockEpoch != "clock:test" || len(report.Events) != 2 || report.Events[1].Kind != tesla.HSCActivationEventEcho {
		t.Fatalf("stale confirmation leaked into activation evidence: %+v (%v)", report, err)
	}
}
