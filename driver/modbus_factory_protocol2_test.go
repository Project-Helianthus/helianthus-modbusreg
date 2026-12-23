package driver

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-modbusreg/growatt"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func protocolIITestConfig(family string) semdriver.Config {
	cfg := growattTestConfig()
	cfg.Options = json.RawMessage(strings.ReplaceAll(`{"protocol_ii":{"family":"FAMILY","unit_id":17,"freshness":{
		"policy_id":"pv.telemetry.fast.v1","version":"1.0.0","fresh_for_ns":"60000000000",
		"retain_for_ns":"300000000000","max_wall_uncertainty_ns":"0"}}}`, "FAMILY", family))
	return cfg
}

func TestProtocolIIRequiresDocumentedConfiguredFamily(t *testing.T) {
	for _, family := range []string{"", "MIN"} {
		if _, err := new(Factory).Plan(protocolIITestConfig(family)); !errors.Is(err, growatt.ErrGrowattNoAdmissibleProfile) {
			t.Errorf("family %q: %v", family, err)
		}
	}
}

func TestManagedProtocolIIRetainsTheTwoConfiguredReadWindows(t *testing.T) {
	ctx := context.Background()
	factory := new(Factory)
	plans, err := factory.Plan(protocolIITestConfig("MID"))
	if err != nil {
		t.Fatal(err)
	}
	instance, err := factory.Construct(ctx, plans[0])
	if err != nil {
		t.Fatal(err)
	}
	endpoint := &protocolIITestEndpoint{t: t}
	instance.(*protocolIIInstance).open = func(config modbus.RTUProductionConfig) (growattEndpoint, error) {
		if config.Serial.Path != "/dev/synthetic-rs485" || config.Endpoint != "battery-east" {
			t.Fatalf("unexpected configured endpoint: %+v", config)
		}
		endpoint.admission = config.Admission
		return endpoint, nil
	}
	session := &growattTestSession{members: map[string]semdriver.NativeReader{}}
	if err := instance.Start(ctx, session); err != nil {
		t.Fatal(err)
	}
	if !session.committed {
		t.Fatal("Protocol II facts were not committed")
	}
	for _, source := range session.batch.SourceUpserts {
		if err := source.Validate(); err != nil {
			t.Fatal(err)
		}
	}
	for _, resource := range session.batch.ResourceUpserts {
		if err := resource.Validate(); err != nil {
			t.Fatal(err)
		}
	}
	for fact, want := range map[semreg.DefinitionID]semreg.Decimal{
		"pv.dc.aggregate_power":        {Coefficient: "12"},
		"pv.ac.aggregate_active_power": {Coefficient: "325", Exponent10: -1},
		"pv.energy.generated":          {Coefficient: "9", Exponent10: 6},
		"pv.temperature.inverter":      {Coefficient: "29865", Exponent10: -2},
		"pv.dc.voltage":                {Coefficient: "101", Exponent10: -1},
		"pv.dc.current":                {Coefficient: "42", Exponent10: -1},
		"pv.dc.power":                  {Coefficient: "35", Exponent10: -1},
	} {
		found := false
		for _, candidate := range session.batch.FactUpserts {
			if candidate.Key.FactID != fact {
				continue
			}
			if fact == "pv.dc.voltage" || fact == "pv.dc.current" || fact == "pv.dc.power" {
				subject := candidate.Key.Dimensions[0].Value.Text
				if subject == nil || !strings.HasSuffix(*subject, ":input-1") {
					continue
				}
			}
			found = true
			if candidate.Value.Quantity == nil || candidate.Value.Quantity.Number != want || candidate.Quality.Promotion != semreg.PromotionPromoted {
				t.Errorf("%s = %+v, want promoted %+v", fact, candidate.Value.Quantity, want)
			}
		}
		if !found {
			t.Errorf("missing %s", fact)
		}
	}
	read := session.members["inverter:registers"]
	if read == nil {
		t.Fatal("no retained FC04 image")
	}
	raw, err := read(ctx)
	var image growatt.ProtocolIIFC04Slice
	if err != nil || json.Unmarshal(raw, &image) != nil || len(image.Words) != 250 || image.Words[125] != 15 || endpoint.reads != 2 {
		t.Fatalf("retained image = %+v, reads = %d, error = %v", image, endpoint.reads, err)
	}
	qualification := session.members["inverter:qualification"]
	if qualification == nil {
		t.Fatal("configured family provenance was not retained")
	}
	state, err := qualification(ctx)
	if err != nil || !strings.Contains(string(state), `"automatic_qualification":"unknown"`) ||
		!strings.Contains(string(state), `"identity_observed":false`) {
		t.Fatalf("qualification = %s, error = %v", state, err)
	}
	instance.FenceWithdrawal()
	if endpoint.admission.AdmitRTURead(modbus.RTUReadAdmissionRequest{
		Endpoint: "battery-east", UnitID: 17, Function: modbus.FunctionReadInputRegisters, Offset: 125, Quantity: 125,
	}) {
		t.Fatal("fenced instance admitted FC04")
	}
	if report := instance.Stop(ctx); !report.Confirmed || !endpoint.closed {
		t.Fatalf("stop = %+v, closed = %t", report, endpoint.closed)
	}
}

type protocolIITestEndpoint struct {
	t         *testing.T
	admission modbus.RTUReadAdmission
	reads     int
	closed    bool
}

func (e *protocolIITestEndpoint) Read(_ context.Context, unit byte, req modbus.ReadRegistersRequest) (modbus.ReadRegistersResponse, modbus.RTUReadEvidence, error) {
	e.t.Helper()
	admission := modbus.RTUReadAdmissionRequest{Endpoint: "battery-east", UnitID: unit, Function: req.Function(), Offset: req.Offset(), Quantity: req.Quantity()}
	if !e.admission.AdmitRTURead(admission) || unit != 17 || req.Offset() != uint16(125*e.reads) || e.reads >= 2 {
		e.t.Fatalf("unexpected FC04 window: %+v", admission)
	}
	words := make([]uint16, 125)
	if e.reads == 0 {
		words[0], words[2], words[36], words[56], words[93] = 1, 120, 325, 25, 255
		words[3], words[4], words[6] = 101, 42, 35
	} else {
		words[0] = 15
	}
	e.reads++
	return modbus.ReadRegistersResponse{Words: words, Provenance: modbus.ReadProvenance{
		Function: req.Function(), Table: modbus.InputRegisters, Offset: req.Offset(), Quantity: req.Quantity(),
	}}, modbus.RTUReadEvidence{ReceiptWall: time.Unix(1_800_000_000, 0), ReceivedAt: time.Second, ClockEpoch: "test-monotonic"}, nil
}

func (*protocolIITestEndpoint) Recover(context.Context) error { return nil }

func (e *protocolIITestEndpoint) Close() error {
	e.closed = true
	return nil
}
