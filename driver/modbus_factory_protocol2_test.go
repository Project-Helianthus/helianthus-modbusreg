package driver

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"slices"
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

// protocolIITestIdentity is a synthetic FC03 observation of unit 17 for MID.
func protocolIIPointImage() []uint16 {
	words := make([]uint16, 250)
	for offset, word := range map[int]uint16{
		0: 1, 1: 1, 2: 2, 4: 42, 37: 5003, 41: 2301, 58: 9, 93: 255, 94: 412, 101: 87, 104: 42, 113: 64, 125: 500,
		141: 0x0102, 143: 0xfff6, 174: 0x0002, 177: 0x0009, 198: 2, 200: 1500, 206: 0x2a03, 232: 0xffff, 233: 0xfff6, 238: 9,
	} {
		words[offset] = word
	}
	return words
}

type protocolIITestPoint struct {
	Offset, Width int
	Bit           *int
	Name, Unit    string
	Scale, Value  *float64
	Code          string
	Set           *bool
	Raw           *int
	Validity      string
}

func (p protocolIITestPoint) equal(want protocolIITestPoint) bool {
	near := func(a, b *float64) bool { return (a == nil) == (b == nil) && (a == nil || math.Abs(*a-*b) < 1e-9) }
	same := func(a, b *int) bool { return (a == nil) == (b == nil) && (a == nil || *a == *b) }
	return p.Offset == want.Offset && p.Width == want.Width && p.Name == want.Name && p.Unit == want.Unit && p.Code == want.Code &&
		p.Validity == want.Validity && near(p.Scale, want.Scale) && near(p.Value, want.Value) && same(p.Bit, want.Bit) && same(p.Raw, want.Raw) &&
		(p.Set == nil) == (want.Set == nil) && (p.Set == nil || *p.Set == *want.Set)
}

func TestProtocolIIRegistersStateUnitsScalesAndValidity(t *testing.T) {
	t.Parallel()
	reading := func(offset, width int, name, unit string, scale, value float64) protocolIITestPoint {
		return protocolIITestPoint{Offset: offset, Width: width, Name: name, Unit: unit, Scale: &scale, Value: &value, Validity: "valid"}
	}
	word := func(offset int, name, code string, raw int, validity string) protocolIITestPoint {
		return protocolIITestPoint{Offset: offset, Width: 1, Name: name, Code: code, Raw: &raw, Validity: validity}
	}
	bit := func(offset, bit int, name string, set bool) protocolIITestPoint {
		return protocolIITestPoint{Offset: offset, Width: 1, Bit: &bit, Name: name, Set: &set, Validity: "valid"}
	}
	opaque := func(offset, bit, raw int) protocolIITestPoint {
		set := true
		return protocolIITestPoint{Offset: offset, Width: 1, Bit: &bit, Set: &set, Raw: &raw, Validity: "unknown"}
	}
	common := map[int][]protocolIITestPoint{
		0:   {word(0, "inverter_run_state", "normal", 1, "valid")},
		1:   {reading(1, 2, "aggregate_pv_input_power", "W", 0.1, 6553.8)},
		3:   {reading(3, 1, "pv_input_voltage", "V", 0.1, 0)}, // No sentinel is documented.
		4:   {reading(4, 1, "pv_input_current", "A", 0.1, 4.2)},
		37:  {reading(37, 1, "grid_frequency", "Hz", 0.01, 50.03)},
		40:  {reading(40, 2, "phase_1_apparent_power", "VA", 0.1, 230.1)},
		57:  {reading(57, 2, "total_work_time", "s", 0.5, 4.5)},
		93:  {reading(93, 1, "inverter_temperature", "C", 0.1, 25.5)},
		94:  {word(94, "inverter_ipm_temperature", "", 412, "unknown")},
		101: {reading(101, 1, "real_output_power_percent", "percent", 1, 87)},
		104: {word(104, "derating_code", "", 42, "invalid")},
		125: {word(125, "", "", 500, "absent")},
		141: {word(141, "pid_working_status", "normal", 0x0102, "valid"), opaque(141, 8, 0x0102)},
		143: {reading(143, 1, "string_current", "A", 0.1, -1)},
		177: {bit(177, 0, "output_overvoltage", true), bit(177, 1, "isolation", false), bit(177, 2, "bus_voltage", false), opaque(177, 3, 9)},
		198: {word(198, "aging_test_flag", "", 2, "invalid")},
		200: {reading(200, 1, "pv_isolation", "kilohm", 1, 1500)},
		206: {word(206, "compensation_status", "both", 0x2a03, "valid"), word(206, "compensation_ratio", "", 42, "unknown")},
		232: {reading(232, 2, "output_reactive_power", "W", 0.1, -1)},
		238: {word(238, "arc_fault_status", "", 9, "invalid")},
	}
	for index := range 16 {
		common[174] = append(common[174], bit(174, index, "string_unmatch_bits", index == 1))
	}
	for family, own := range map[string]protocolIITestPoint{
		"MAX": reading(113, 1, "real_output_power_percent", "percent", 1, 64),
		"MID": word(113, "", "", 64, "absent"),
		"MAC": word(113, "", "", 64, "absent"),
	} {
		t.Run(family, func(t *testing.T) {
			t.Parallel()
			image, port := protocolIIPointImage(), protocolIIPort("east", 0)
			port.replies = func(offset, quantity uint16) []uint16 { return slices.Clone(image[offset : offset+quantity]) }
			host := startProtocolIIHost(t, t.TempDir(), map[semdriver.InstanceKey]*serialReplay{"east": port}, protocolIIHostConfig("east", family, ""))
			if err := host.starts["east"].err; err != nil {
				t.Fatal(err)
			}
			var registers struct {
				Offset *int
				Words  []uint16
				Points []protocolIITestPoint
			}
			if err := json.Unmarshal(host.member(t, "east", "registers"), &registers); err != nil {
				t.Fatal(err)
			}
			if registers.Offset == nil || *registers.Offset != 0 || !slices.Equal(registers.Words, image) {
				t.Fatalf("raw image changed: offset %v, words %v", registers.Offset, registers.Words)
			}
			got, covered := map[int][]protocolIITestPoint{}, map[int]bool{}
			for _, point := range registers.Points {
				got[point.Offset] = append(got[point.Offset], point)
				for word := range point.Width {
					covered[point.Offset+word] = true
				}
			}
			if len(covered) != len(image) {
				t.Errorf("points cover %d words, want %d", len(covered), len(image))
			}
			check := func(offset int, want []protocolIITestPoint) {
				if !slices.EqualFunc(got[offset], want, protocolIITestPoint.equal) {
					have, _ := json.Marshal(got[offset])
					expected, _ := json.Marshal(want)
					t.Errorf("offset %d = %s\nwant %s", offset, have, expected)
				}
			}
			for offset, want := range common {
				check(offset, want)
			}
			check(113, []protocolIITestPoint{own})
			assertProtocolIIReads(t, port, 2, 1)
		})
	}
}

func TestProtocolIIAnUndocumentedRunStateKeepsTheLastReading(t *testing.T) {
	t.Parallel()
	port := protocolIIPort("east", 325)
	host := startProtocolIIHost(t, t.TempDir(), map[semdriver.InstanceKey]*serialReplay{"east": port}, protocolIIHostConfig("east", "MID", ""))
	if err := host.starts["east"].err; err != nil {
		t.Fatal(err)
	}
	port.await(t)
	port.await(t)
	before := host.member(t, "east", "registers")
	port.set(func() { port.replies = protocolIIReplies(2, 417) })
	port.step(t, "")
	if after := host.member(t, "east", "registers"); before == nil || string(after) != string(before) {
		t.Fatalf("registers = %s, want %s", after, before)
	}
	if got := host.powers(t, "east"); !slices.Equal(got, []string{"325"}) {
		t.Fatalf("published powers = %v", got)
	}
}

// The published run state is compared with the vocabulary that the same cut
// declares for its fact.
func TestProtocolIIRunStateUsesTheDeclaredVocabulary(t *testing.T) {
	t.Parallel()
	port := protocolIIPort("east", 325)
	host := startProtocolIIHost(t, t.TempDir(), map[semdriver.InstanceKey]*serialReplay{"east": port}, protocolIIHostConfig("east", "MID", ""))
	if err := host.starts["east"].err; err != nil {
		t.Fatal(err)
	}
	port.await(t)
	port.await(t)
	ctx := managedStepContext(t)
	cut, err := host.Cut(ctx)
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := cut.Catalog(ctx)
	if err := errors.Join(err, cut.Close()); err != nil {
		t.Fatal(err)
	}
	const operating, fault = semreg.DefinitionID("pv.status.operating"), semreg.DefinitionID("pv.status.fault")
	declared := map[semreg.DefinitionID][]semreg.Symbol{}
	for _, field := range catalog.FieldMetadata {
		if id := field.Definition.ID; id == operating || id == fault {
			for _, symbol := range field.Symbols.Values {
				declared[id] = append(declared[id], semreg.Symbol{Namespace: symbol.Namespace, Token: symbol.Token, Known: true})
			}
		}
	}
	published := func() semreg.FactCandidate {
		t.Helper()
		captured, err := host.starts["east"].session.SemanticInput().Capture(managedStepContext(t), semdriver.Filter{})
		if err != nil {
			t.Fatal(err)
		}
		var states, powers []semreg.FactCandidate
		for _, snapshot := range captured.Snapshots {
			states = append(append(states, candidatesOf(snapshot, operating)...), candidatesOf(snapshot, fault)...)
			powers = append(powers, candidatesOf(snapshot, "pv.ac.aggregate_active_power")...)
		}
		if len(states) != 1 || states[0].Value == nil || states[0].Value.Symbol == nil || len(powers) != 1 {
			t.Fatalf("run states %+v and powers %+v, want one symbol and one power", states, powers)
		}
		// The state has the scope and the provenance of the other inverter
		// values of its reading.
		type origin struct {
			Dimensions []semreg.Dimension
			Binding    *semreg.NativeBindingID
			Epoch      *semreg.SourceEpochID
			Generation *semreg.Uint64
			Origin     semreg.OriginRef
			Evidence   []semreg.EvidenceRef
			Quality    semreg.Quality
			Times      semreg.Times
		}
		of := func(c semreg.FactCandidate) origin {
			c.Origin.OriginID = "" // names the one fact
			return origin{c.Key.Dimensions, c.BindingID, c.SourceEpochID, c.DriverGeneration, c.Origin, c.Evidence, c.Quality, c.Times}
		}
		if got, want := of(states[0]), of(powers[0]); !reflect.DeepEqual(got, want) {
			t.Fatalf("origin of the run state = %+v, want %+v", got, want)
		}
		return states[0]
	}
	native := func() uint16 {
		t.Helper()
		var image struct{ Words []uint16 }
		if err := json.Unmarshal(host.member(t, "east", "registers"), &image); err != nil || len(image.Words) != 250 {
			t.Fatalf("native image = %+v, %v", image, err)
		}
		return image.Words[0]
	}
	for _, reading := range []struct {
		code  int
		fact  semreg.DefinitionID
		token string
	}{{0, operating, "idle"}, {1, operating, "generating"}, {3, fault, "present"}, {0, operating, "idle"}} {
		port.set(func() { port.replies = protocolIIReplies(reading.code, 325) })
		port.step(t, "")
		got, want := published(), semreg.Symbol{Namespace: reading.fact, Token: reading.token, Known: true}
		if got.Key.FactID != reading.fact || *got.Value.Symbol != want || !slices.Contains(declared[reading.fact], *got.Value.Symbol) {
			t.Errorf("run state %d is published as %s %+v, want %+v of the declared %+v", reading.code, got.Key.FactID, *got.Value.Symbol, want, declared[reading.fact])
		}
		if raw := native(); raw != uint16(reading.code) {
			t.Errorf("native run state = %d, want %d", raw, reading.code)
		}
	}
	before := published()
	port.set(func() { port.replies = protocolIIReplies(2, 417) })
	port.step(t, "")
	if after := published(); after.Key.FactID != before.Key.FactID || *after.Value.Symbol != *before.Value.Symbol || !reflect.DeepEqual(after.Times.ReceivedAt, before.Times.ReceivedAt) {
		t.Errorf("run state after an undocumented code = %+v, want %+v", after, before)
	}
}
