package infrastructure

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"testing"

	wire "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/meter"
	"github.com/Project-Helianthus/helianthus-modbusreg/huawei"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	infra "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/packs/infrastructure"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/roweval"
)

func TestEMMADayBoundary(t *testing.T) {
	var vectors struct {
		Read []struct {
			Name, Joules         string
			Fact                 semreg.DefinitionID
			Function             wire.FunctionCode
			Group, Offset, Count uint16
			Raw                  uint64
			Exponent10           int32
		}
	}
	raw, err := os.ReadFile("huawei_site_vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &vectors); err != nil {
		t.Fatal(err)
	}
	const policy = "infrastructure.telemetry.v1"
	table := EMMAEnergyRows(policy)
	roles := roweval.Roles{
		Subjects: map[string]roweval.RoleBinding{
			"load":  {ServiceInstance: "service.synthetic.load"},
			"meter": {ServiceInstance: "service.synthetic.meter"},
		},
		Catalog: []semreg.DefinitionIndex{infra.New().Definitions()},
	}
	desc := SiteDescriptors()
	if err := roweval.ValidateTable(table, desc, roles); err != nil {
		t.Fatal(err)
	}
	for _, midnight := range []bool{false, true} {
		payload := make([]byte, 36)
		for _, v := range vectors.Read {
			dst := payload[2*v.Offset:]
			if v.Count == 4 {
				binary.BigEndian.PutUint64(dst, v.Raw)
			} else if !midnight {
				binary.BigEndian.PutUint32(dst, uint32(v.Raw))
			}
		}
		for _, v := range vectors.Read {
			t.Run(fmt.Sprintf("%s/reset=%t", v.Name, midnight), func(t *testing.T) {
				a := roweval.Acquired[SiteSelector]{
					Selector: SiteSelector{v.Function, v.Group, v.Offset, v.Count},
					Payload:  payload, Roles: roles, Descriptors: desc, Template: testCandidate(policy, payload),
					Coordinates: map[string]string{"load-resource": "resource:synthetic-load", "meter-resource": "resource:synthetic-meter"},
				}
				got, err := roweval.Evaluate(table, a)
				if err != nil || got.Native == nil || got.Native.Value == nil || got.Native.Unit != "kWh" {
					t.Fatalf("reading = %+v, %v", got, err)
				}
				if v.Fact == "" {
					want := v.Raw
					if midnight {
						want = 0
					}
					if got.Candidate != nil || got.Reason != roweval.ReasonNoBinding || got.Native.Raw != want {
						t.Fatalf("daily reading = %+v", got)
					}
					return
				}
				if got.Native.Raw != v.Raw || got.Candidate == nil || got.Candidate.Key.FactID != v.Fact {
					t.Fatalf("cumulative reading = %+v", got)
				}
				q := got.Candidate.Value.Quantity
				if q == nil || q.Unit != "unit.joule" || q.Number.Coefficient != v.Joules || q.Number.Exponent10 != v.Exponent10 {
					t.Fatalf("cumulative quantity = %+v", q)
				}
			})
		}
	}
}
func testCandidate(policy semreg.PolicyID, raw []byte) semreg.FactCandidate {
	binding, source, epoch, gen := semreg.NativeBindingID("binding.synthetic"), semreg.SourceID("source.synthetic"), semreg.SourceEpochID("epoch.synthetic"), semreg.Uint64("2")
	ev := []semreg.EvidenceRef{{Owner: "test.synthetic", Kind: "evidence.native", Digest: semreg.Digest(fmt.Sprintf("sha256:%x", sha256.Sum256(raw))), Contract: "test.native/v1", Access: semreg.EvidenceAccessPublic, Redaction: semreg.RedactionNone}}
	return semreg.FactCandidate{CandidateID: "candidate.synthetic.1", Revision: "7", BindingID: &binding, SourceEpochID: &epoch, DriverGeneration: &gen,
		Quality:         semreg.Quality{Assertion: semreg.AssertionObserved, Qualification: semreg.QualificationQualified, Promotion: semreg.PromotionPromoted, Validity: semreg.ValidityGood, Availability: semreg.AvailabilityAvailable, Freshness: semreg.FreshnessFresh, Reasons: []semreg.DefinitionID{}},
		Times:           semreg.Times{ReceivedAt: semreg.TimePoint{UnixNanoseconds: "100", ClockID: "clock.synthetic", UncertaintyNS: "0"}, ReceiptMonotonic: semreg.MonotonicPoint{ClockEpochID: "clock:synthetic", Nanoseconds: "100"}, EvaluatedAt: semreg.TimePoint{UnixNanoseconds: "300", ClockID: "clock.synthetic", UncertaintyNS: "0"}, EvaluateMonotonic: semreg.MonotonicPoint{ClockEpochID: "clock:synthetic", Nanoseconds: "200"}, SourceAt: &semreg.TimePoint{UnixNanoseconds: "90", ClockID: "clock.synthetic", UncertaintyNS: "5"}},
		FreshnessPolicy: semreg.FreshnessPolicy{PolicyID: policy, Version: "1.0.0", FreshForNS: "1000", RetainForNS: "2000", MaxWallUncertaintyNS: "0"},
		Origin:          semreg.OriginRef{OriginID: "origin.synthetic", Kind: semreg.OriginNativeObservation, SourceID: &source, SourceEpochID: &epoch, BindingID: &binding, Evidence: ev}, Evidence: ev}
}

func TestSDonglePolarityFromNativeSample(t *testing.T) {
	const policy = "infrastructure.telemetry.v1"
	const role = "grid_connection"
	roles := roweval.Roles{
		Subjects: map[string]roweval.RoleBinding{role: {ServiceInstance: "service.synthetic.grid"}},
		Catalog:  []semreg.DefinitionIndex{infra.New().Definitions()},
	}
	for _, test := range []struct {
		sample      int32
		fact        semreg.DefinitionID
		coefficient string
		exponent    int32
	}{
		{119, "infrastructure.power.import_active", "119", 0},
		{-237, "infrastructure.power.export_active", "237", 0},
		{0, "infrastructure.power.pcc", "0", 0},
	} {
		payload := make([]byte, 16)
		binary.BigEndian.PutUint32(payload[8:], uint32(test.sample))
		table, err := SDongleGridDirectionRows(payload, policy)
		if err != nil {
			t.Fatal(err)
		}
		a := roweval.Acquired[SiteSelector]{
			Selector: SiteSelector{3, 37498, 4, 2}, Payload: payload, Template: testCandidate(policy, payload),
			Roles: roles, Descriptors: SiteDescriptors(), Coordinates: map[string]string{"grid_connection-resource": "resource:synthetic-grid"},
		}
		got, err := roweval.Evaluate(table, a)
		if err != nil || got.Native == nil || got.Native.Raw != uint64(uint32(test.sample)) {
			t.Fatalf("reading = %+v,%v", got, err)
		}
		if got.Candidate == nil || got.Candidate.Key.FactID != test.fact {
			t.Fatalf("direction = %+v", got)
		}
		q := got.Candidate.Value.Quantity
		if q == nil || q.Unit != "unit.watt" || q.Number.Coefficient != test.coefficient || q.Number.Exponent10 != test.exponent {
			t.Fatalf("power = %+v", q)
		}
	}
}

func TestEMMAGridExchangeUsesDerivedDirection(t *testing.T) {
	const policy = "infrastructure.telemetry.v1"
	roles := roweval.Roles{
		Subjects: map[string]roweval.RoleBinding{
			"grid_connection": {ServiceInstance: "service.synthetic.grid"},
			"load":            {ServiceInstance: "service.synthetic.load"},
		},
		Catalog: []semreg.DefinitionIndex{infra.New().Definitions()},
	}
	payload := make([]byte, 24)
	binary.BigEndian.PutUint32(payload[8:], 337)
	template := testCandidate(policy, payload)
	setDerivedTemplate(&template)
	a := roweval.Acquired[SiteSelector]{
		Selector: SiteSelector{3, 30354, 4, 2}, Payload: payload, Roles: roles,
		Descriptors: SiteDescriptors(), Template: template,
		Coordinates: map[string]string{"grid_connection-resource": "resource:synthetic-grid"},
	}
	for _, tc := range []struct {
		name     string
		exchange huawei.EMMASitePowerReading
		fact     semreg.DefinitionID
	}{
		{"unchanged-counters", huawei.EMMASitePowerReading{
			Offset: 30358, Availability: huawei.FactUnknown, Reason: "neither_counter_advanced",
		}, ""},
		{"export-counter-advanced", huawei.EMMASitePowerReading{
			Offset: 30358, Availability: huawei.FactValue, Derived: true, Direction: huawei.EMMASitePowerExport,
			Value: huawei.Decimal{Coefficient: -337, Exponent: -3}, CounterOffsets: [2]uint16{30338, 30332},
		}, "infrastructure.power.export_active"},
		{"import-counter-advanced", huawei.EMMASitePowerReading{
			Offset: 30358, Availability: huawei.FactValue, Derived: true, Direction: huawei.EMMASitePowerImport,
			Value: huawei.Decimal{Coefficient: 337, Exponent: -3}, CounterOffsets: [2]uint16{30338, 30332},
		}, "infrastructure.power.import_active"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			table := EMMASitePowerRows(tc.exchange, policy)
			if err := roweval.ValidateTable(table, a.Descriptors, roles); err != nil {
				t.Fatal(err)
			}
			got, err := roweval.Evaluate(table, a)
			if err != nil || got.Native == nil || got.Native.Raw != 337 {
				t.Fatalf("reading = %+v,%v", got, err)
			}
			if !tc.exchange.Derived {
				if got.Candidate != nil || got.Reason != roweval.ReasonNoBinding {
					t.Fatalf("unknown cycle = %+v", got)
				}
				return
			}
			if got.Candidate == nil || got.Candidate.Key.FactID != tc.fact || got.Candidate.Derivation == nil {
				t.Fatalf("derived cycle = %+v", got)
			}
			q := got.Candidate.Value.Quantity
			if q == nil || q.Number.Coefficient != "337" || q.Number.Exponent10 != 0 || q.Unit != "unit.watt" {
				t.Fatalf("derived power = %+v", q)
			}
		})
	}
}
func setDerivedTemplate(tpl *semreg.FactCandidate) {
	path := semreg.SourcePathRef{BindingID: *tpl.BindingID, SourceID: *tpl.Origin.SourceID, SourceEpochID: *tpl.SourceEpochID, DriverGeneration: *tpl.DriverGeneration}
	tpl.BindingID, tpl.SourceEpochID, tpl.DriverGeneration = nil, nil, nil
	tpl.Quality.Assertion = semreg.AssertionInferred
	tpl.Origin = semreg.OriginRef{OriginID: "origin.synthetic.derived", Kind: semreg.OriginDerived, Evidence: tpl.Evidence}
	tpl.Derivation = &semreg.Derivation{Algorithm: "derivation.synthetic", Version: "2.0.0", Evidence: tpl.Evidence, Inputs: []semreg.DerivationInput{{CandidateID: "candidate.synthetic.input", CandidateRevision: "4", SourcePaths: []semreg.SourcePathRef{path}}}}
}

func TestSDonglePlantRowsLeaveGridExchangeNative(t *testing.T) {
	for _, binding := range SDonglePlantPowerRows("infrastructure.telemetry.v1").Bindings {
		if binding.NativeID == "grid_exchange_power" {
			t.Fatal("plant batch also publishes the split grid sample")
		}
	}
}

func TestSDongleUnchangedCountersUseNativePCC(t *testing.T) {
	const policy = "infrastructure.telemetry.v1"
	tpl := testCandidate(policy, []byte("synthetic"))
	mp, err := meter.New(meter.Config{
		Installation: "installation.synthetic", Driver: "modbus", Instance: "instance.synthetic", Bridge: "bridge.synthetic",
		Freshness: tpl.FreshnessPolicy, Site: meter.Site{Slot: "site", GridConnections: []string{"grid"}},
		Huawei:     []meter.HuaweiMeter{{Path: meter.PathSDongle, Slot: "meter", Unit: 1, Role: meter.RoleGridConnection, GridConnection: "grid"}},
		GridPoints: []meter.HuaweiGridPoint{{Path: meter.PathSDongle, Slot: "plant", GridConnection: "grid"}},
	}, newGraphAllocator(t))
	if err != nil {
		t.Fatal(err)
	}
	for i, tc := range []struct {
		pcc                      int64
		importWatts, exportWatts string
	}{{119, "119", "0"}, {-237, "0", "237"}} {
		cycle := huawei.ProviderCycle{
			Path: huawei.ProviderPathSDongle, Cycle: uint64(i + 1),
			Meter: []huawei.ProviderMeterGroup{{UnitID: 1, Facts: []huawei.ProviderMeterFact{
				{Key: "import_active_energy", Offset: 37121, Unit: "kWh", Availability: huawei.FactValue, Value: huawei.Decimal{Coefficient: 43, Exponent: -2}},
				{Key: "export_active_energy", Offset: 37119, Unit: "kWh", Availability: huawei.FactValue, Value: huawei.Decimal{Coefficient: 71, Exponent: -2}},
			}}},
			Plant: []huawei.ProviderPlantGroup{{Facts: []huawei.ProviderPlantFact{
				{Key: "plant_grid_exchange_power", Offset: 37502, Unit: "kW", Availability: huawei.FactValue, Value: huawei.Decimal{Coefficient: tc.pcc, Exponent: -3}},
			}}},
		}
		pub, err := mp.Publish(meter.Input{Template: tpl, Huawei: []meter.HuaweiCycle{{Path: meter.PathSDongle, Cycle: cycle}}})
		if err != nil {
			t.Fatal(err)
		}
		want := map[semreg.DefinitionID]semreg.Quantity{
			"infrastructure.power.pcc":           {Number: semreg.Decimal{Coefficient: fmt.Sprint(tc.pcc)}, Unit: "unit.watt"},
			"infrastructure.power.import_active": {Number: semreg.Decimal{Coefficient: tc.importWatts}, Unit: "unit.watt"},
			"infrastructure.power.export_active": {Number: semreg.Decimal{Coefficient: tc.exportWatts}, Unit: "unit.watt"},
			"infrastructure.energy.import":       {Number: semreg.Decimal{Coefficient: "1548", Exponent10: 3}, Unit: "unit.joule"},
			"infrastructure.energy.export":       {Number: semreg.Decimal{Coefficient: "2556", Exponent10: 3}, Unit: "unit.joule"},
		}
		for _, fact := range pub.Facts {
			c := fact.Candidate
			expected, ok := want[c.Key.FactID]
			if !ok || c.Value.Quantity == nil || *c.Value.Quantity != expected || c.Derivation != nil {
				t.Fatalf("cycle %d unexpected or derived fact %+v, want %+v", cycle.Cycle, c, expected)
			}
			delete(want, c.Key.FactID)
		}
		if len(want) != 0 || len(pub.Unknown) != 0 {
			t.Fatalf("cycle %d missing %v, unknown %v", cycle.Cycle, want, pub.Unknown)
		}
	}
}

func TestHuaweiSiteDCPowerStaysNative(t *testing.T) {
	const policy = "infrastructure.telemetry.v1"
	const raw = uint32(0x80000015)
	payload := make([]byte, 16)
	binary.BigEndian.PutUint32(payload, raw)
	roles := roweval.Roles{
		Subjects: map[string]roweval.RoleBinding{"load": {ServiceInstance: "service.synthetic.load"}},
		Catalog:  []semreg.DefinitionIndex{infra.New().Definitions()},
	}
	for _, tc := range []struct {
		row   string
		group uint16
		table roweval.Table[SiteSelector]
	}{
		{"plant_dc_input_power", 37498, SDonglePlantPowerRows(policy)},
		{"site_pv_power", 30354, EMMASitePowerRows(huawei.EMMASitePowerReading{}, policy)},
	} {
		t.Run(tc.row, func(t *testing.T) {
			got, err := roweval.Evaluate(tc.table, roweval.Acquired[SiteSelector]{
				Selector: SiteSelector{3, tc.group, 0, 2}, Payload: payload,
				Roles: roles, Descriptors: SiteDescriptors(), Template: testCandidate(policy, payload),
				Coordinates: map[string]string{"load-resource": "resource:synthetic-load"},
			})
			if err != nil || got.Native == nil || got.Native.RowID != tc.row || got.Native.Raw != uint64(raw) ||
				got.Native.Value == nil || got.Candidate != nil || got.Reason != roweval.ReasonNoBinding {
				t.Fatalf("site DC reading = %+v, %v", got, err)
			}
			want := semreg.Quantity{Number: semreg.Decimal{Coefficient: "2147483669", Exponent10: -3}, Unit: "kW"}
			if q := got.Native.Value.Quantity; q == nil || *q != want {
				t.Fatalf("native quantity = %+v, want %+v", q, want)
			}
		})
	}
}
