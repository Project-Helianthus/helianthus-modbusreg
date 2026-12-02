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

func TestGen3FactoryRequiresExplicitActivationAndPlansWithoutOpening(t *testing.T) {
	options := json.RawMessage(`{"tesla_gen3_hsc":{"evse":"evse-east","connector":"connector-east",
		"charger":{"Endpoint":"charger-east","Node":1,"Version":"24.4.3","ResponseTimeout":10000000,
			"MaxResponseDelay":10000000,"MaxQuiescence":100000000,"PollInterval":1000000000,
			"AcquisitionDeadline":1000000000,"ActivationTimeout":200000000,"MaxAttempts":1,
			"Operations":["` + string(tesla.FC100OperationWCGetVitals) + `"],
			"Windows":{"` + string(tesla.FC100OperationWCGetVitals) + `":{"Freshness":1000000000,"Retention":2000000000}}},
		"freshness":{"policy_id":"test.evse","version":"1.0.0","fresh_for_ns":"10000000","retain_for_ns":"20000000","max_wall_uncertainty_ns":"0"}}}`)
	config := semdriver.Config{Instance: "evse-east", Enabled: true, Transport: json.RawMessage(`{"serial_path":"/dev/synthetic-serial"}`), Options: options}
	factory := new(Factory)
	if _, err := factory.Plan(config); err == nil {
		t.Fatal("an absent activation policy was accepted")
	}
	var configured factoryOptions
	if err := json.Unmarshal(options, &configured); err != nil {
		t.Fatal(err)
	}
	configured.Gen3.Activation = gen3ActivationBounds{MaxEchoes: 2, MaxCapture: 100, TurnaroundBudget: 30 * time.Millisecond}
	var err error
	config.Options, err = json.Marshal(map[string]*gen3Options{"tesla_gen3_hsc": configured.Gen3})
	if err != nil {
		t.Fatal(err)
	}
	plans, err := factory.Plan(config)
	if err != nil {
		t.Fatal(err)
	}
	instance, err := factory.Construct(context.Background(), plans[0])
	if err != nil {
		t.Fatal(err)
	}
	charger := instance.(*gen3Instance)
	if charger.options.Activation != configured.Gen3.Activation || charger.options.Charger.SerialPath != "/dev/synthetic-serial" || charger.reader.Load() != nil {
		t.Fatal("the factory changed the configured activation or opened an endpoint")
	}
}

type activationTestEndpoint struct {
	tesla.Gen3ReadEndpoint
	exchange func(context.Context, modbus.RTUActivationEchoConfig) (modbus.RTUActivationEchoEvidence, error)
}

func (e activationTestEndpoint) ExchangeActivationEcho(ctx context.Context, config modbus.RTUActivationEchoConfig) (modbus.RTUActivationEchoEvidence, error) {
	return e.exchange(ctx, config)
}

func TestGen3ActivationUsesOwnedEchoAndCurrentEvidence(t *testing.T) {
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
