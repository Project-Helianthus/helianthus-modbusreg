package driver

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-modbusreg/tesla"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func gen3FixtureConfig(t *testing.T, activation gen3ActivationBounds) semdriver.Config {
	t.Helper()
	options := json.RawMessage(`{"tesla_gen3_hsc":{"evse":"evse-east","connector":"connector-east",
		"charger":{"Endpoint":"charger-east","Node":1,"Version":"wc3_24_44_3","ResponseTimeout":10000000,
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
