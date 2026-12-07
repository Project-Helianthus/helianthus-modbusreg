package storage

import (
	"fmt"
	"os"
	"testing"

	wire "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-modbusreg/huawei"
	"github.com/Project-Helianthus/helianthus-modbusreg/internal/manifestresult"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/roweval"
)

func TestEMMABatteryPowerKeepsIndependentBatteryLineage(t *testing.T) {
	g := huawei.ProviderGroupEvidence{Offset: 30360, Quantity: 2, Outcome: huawei.SUN2000GroupAnswered, Cycle: 2, Generation: 1}
	c := huawei.ProviderCycle{EMMASite: []huawei.EMMASiteGroup{{ProviderGroupEvidence: g, Words: []uint16{0, 1250}, Facts: []huawei.EMMASiteFact{
		{Offset: 30360, Key: "site_30360", Type: "I32", Unit: "kW", Exponent: -3, Signed: 1250, Availability: huawei.FactValue, PolarityUnknown: true},
	}}}, EMMASitePower: []huawei.EMMASitePowerReading{
		{Offset: 30358, CounterOffsets: [2]uint16{30338, 30332}, Direction: huawei.EMMASitePowerImport, Derived: true},
		{Offset: 30360, PowerEvidence: g, Unit: "kW", Availability: huawei.FactValue, Derived: true, Direction: huawei.EMMASitePowerDischarge, Value: huawei.Decimal{Coefficient: -1250, Exponent: -3}, CounterOffsets: [2]uint16{30308, 30314},
			Previous: huawei.EMMASitePowerCounterSample{Totals: [2]uint64{30, 37}}, Current: huawei.EMMASitePowerCounterSample{Totals: [2]uint64{30, 38}}},
	}}
	a := storageInput(RegisterSelector{wire.HoldingRegisters, 30360, 2}, "pack", "resource:synthetic-site-battery")
	path := semreg.SourcePathRef{BindingID: *a.Template.BindingID, SourceID: *a.Template.Origin.SourceID, SourceEpochID: *a.Template.SourceEpochID, DriverGeneration: *a.Template.DriverGeneration}
	a.Template.BindingID, a.Template.SourceEpochID, a.Template.DriverGeneration = nil, nil, nil
	a.Template.Quality.Assertion = semreg.AssertionInferred
	a.Template.Evidence[0].Kind = "evidence.battery-counters"
	a.Template.Origin = semreg.OriginRef{OriginID: "origin.synthetic.derived", Kind: semreg.OriginDerived, Evidence: a.Template.Evidence}
	a.Template.Derivation = &semreg.Derivation{Algorithm: "derivation.synthetic", Version: "1.0.0", Evidence: a.Template.Evidence, Inputs: []semreg.DerivationInput{{CandidateID: "candidate.synthetic.input", CandidateRevision: "1", SourcePaths: []semreg.SourcePathRef{path}}}}
	p, got, err := EvaluateEMMABattery(c, a)
	if err != nil || p.Power == nil || p.Power.CounterOffsets != [2]uint16{30308, 30314} ||
		p.Power.Previous.Totals != [2]uint64{30, 37} || p.Power.Current.Totals != [2]uint64{30, 38} ||
		p.Native.Signed != 1250 || got.Native == nil || got.Native.Raw != 1250 || got.Candidate == nil || got.Candidate.Derivation == nil {
		t.Fatalf("native/derived power: %+v %+v %v", p, got, err)
	}
	assertStorageQuantity(t, got.Candidate, "storage.pack.power", "storage.dimension.pack", "resource:synthetic-site-battery", "unit.watt", "-125", 1)
	logEMMAPower(t, "discharge", a, c, p, got)
	c.EMMASitePower[1].Derived = false
	c.EMMASitePower[1].Direction = ""
	c.EMMASitePower[1].Availability = huawei.FactUnknown
	c.EMMASitePower[1].Reason = "both_counters_advanced"
	c.EMMASitePower[1].Current.Totals = [2]uint64{31, 38}
	p, got, err = EvaluateEMMABattery(c, a)
	if err != nil || got.Candidate != nil || got.Native == nil || got.Native.Raw != 1250 ||
		got.Detail != "both_counters_advanced" || !c.EMMASitePower[0].Derived || p.Power == nil {
		t.Fatalf("ambiguous battery counters: %+v %+v %v", p, got, err)
	}
	logEMMAPower(t, "ambiguous-battery", a, c, p, got)
}

func TestEMMABatteryEnergyUsesDirectionalTotals(t *testing.T) {
	cycle := huawei.ProviderCycle{EMMASite: []huawei.EMMASiteGroup{{
		ProviderGroupEvidence: huawei.ProviderGroupEvidence{Offset: 30306, Quantity: 12, Cycle: 7, Outcome: huawei.SUN2000GroupAnswered},
		Words:                 []uint16{0, 90, 0, 0, 0, 125, 0, 70, 0, 0, 0, 275},
		Facts: []huawei.EMMASiteFact{
			{Offset: 30306, Key: "site_30306", Type: "U32", Unit: "kWh", Exponent: -2, Unsigned: 90, Availability: huawei.FactValue},
			{Offset: 30308, Key: "site_30308", Type: "U64", Unit: "kWh", Exponent: -2, Unsigned: 125, Availability: huawei.FactValue},
			{Offset: 30312, Key: "site_30312", Type: "U32", Unit: "kWh", Exponent: -2, Unsigned: 70, Availability: huawei.FactValue},
			{Offset: 30314, Key: "site_30314", Type: "U64", Unit: "kWh", Exponent: -2, Unsigned: 275, Availability: huawei.FactValue},
		},
	}}}
	for _, tc := range []struct {
		offset      uint16
		raw         uint64
		element     semreg.DefinitionID
		coefficient string
		caseName    string
		native, si  string
	}{
		{30308, 125, "storage.energy.charged", "45", "charged-total", "1.25", "4500000"},
		{30314, 275, "storage.energy.discharged", "99", "discharged-total", "2.75", "9900000"},
	} {
		at := RegisterSelector{wire.HoldingRegisters, tc.offset, 4}
		input := storageInput(at, "pack", "resource:synthetic-site-battery")
		p, got, err := EvaluateEMMABattery(cycle, input)
		if err != nil || p.Native.Unsigned != tc.raw || p.Native.Exponent != -2 || p.Group.Cycle != 7 ||
			got.Native == nil || got.Native.Raw != tc.raw || got.Native.Unit != "kWh" {
			t.Fatalf("energy total %d: %+v %+v %v", tc.offset, p, got, err)
		}
		assertStorageQuantity(t, got.Candidate, tc.element, "storage.dimension.pack", "resource:synthetic-site-battery", "unit.joule", tc.coefficient, 5)
		logEMMAQuantity(t, tc.caseName, tc.native, "kWh", string(tc.element), tc.si, input, p, got)
	}
}

func TestEMMABatteryStateOfChargePublishesSiteBatteryRatio(t *testing.T) {
	const siteBattery = "resource:synthetic-site-battery"
	cycle := huawei.ProviderCycle{EMMASite: []huawei.EMMASiteGroup{{
		ProviderGroupEvidence: huawei.ProviderGroupEvidence{Offset: 30368, Quantity: 1, Cycle: 7, Outcome: huawei.SUN2000GroupAnswered},
		Words:                 []uint16{7890},
		Facts: []huawei.EMMASiteFact{{
			Offset: 30368, Key: "gateway-self.30368", Type: "U16", Unit: "%", Exponent: -2,
			Unsigned: 7890, Availability: huawei.FactValue, Grade: huawei.GradeHypothesis,
		}},
	}}}
	sel := RegisterSelector{wire.HoldingRegisters, 30368, 1}
	input := storageInput(sel, "pack", siteBattery)
	point, got, err := EvaluateEMMABattery(cycle, input)
	if err != nil || point.Native.Key != "gateway-self.30368" || point.Native.Unsigned != 7890 ||
		point.Native.Exponent != -2 || point.Native.Unit != "%" || point.Group.Cycle != 7 ||
		got.Native == nil || got.Native.Raw != 7890 || got.Native.Unit != "%" {
		t.Fatalf("site battery state of charge: %+v %+v %v", point, got, err)
	}
	assertStorageQuantity(t, got.Candidate, "storage.state.soc", "storage.dimension.pack", siteBattery, "unit.ratio", "789", -3)
	logEMMAQuantity(t, "soc", "78.9", "%", "storage.state.soc", "0.789", input, point, got)
}

func logEMMAPower(t *testing.T, name string, input roweval.Acquired[RegisterSelector], cycle huawei.ProviderCycle, point EMMABatteryPoint, result roweval.Evaluation) {
	t.Helper()
	caseID := "bb04-emma-" + name
	if os.Getenv("MANIFEST_CASE") != caseID {
		return
	}
	fields := []storageComparisonField{
		{"native.signed_power", "1.25", comparisonDecimal(t, result.Native.Value.Quantity.Number)},
		{"native.unit", "kW", result.Native.Unit},
		{"inferred.grid_direction", "import", cycle.EMMASitePower[0].Direction},
	}
	if point.Native.PolarityUnknown {
		fields = append(fields, storageComparisonField{"native.direction", "unknown", "unknown"})
	}
	template := candidate(input.Template.FreshnessPolicy.PolicyID, string(input.Template.Times.ReceivedAt.UnixNanoseconds), nil)
	assertion := "native"
	if result.Candidate != nil {
		assertion = "binding"
		fields = append(fields, storageComparisonField{"inferred.battery_direction", "discharge", point.Power.Direction})
		fields = append(fields, comparisonBindingFields(t, result.Candidate, "storage.pack.power", "resource:synthetic-site-battery", "-1250")...)
	} else {
		var direction any
		if point.Power.Direction != "" {
			direction = point.Power.Direction
		}
		fields = append(fields, storageComparisonField{"inferred.battery_direction", nil, direction},
			storageComparisonField{"semantic.absence", "both_counters_advanced", result.Detail})
	}
	t.Logf("observed selector=%+v original group=%+v derivation=%+v", input.Selector, point.Group, point.Power)
	resultFile := manifestresult.New(t, caseID, manifestresult.Specification)
	logStorageComparison(t, resultFile, caseID, "emma-"+name, assertion, fmt.Sprintf("%08x", result.Native.Raw), template, result.Candidate, fields)
}

func logEMMAQuantity(t *testing.T, name, native, unit, key, si string, input roweval.Acquired[RegisterSelector], point EMMABatteryPoint, result roweval.Evaluation) {
	t.Helper()
	caseID := "bb04-emma-" + name
	if os.Getenv("MANIFEST_CASE") != caseID {
		return
	}
	fields := []storageComparisonField{
		{"native.value", native, comparisonDecimal(t, result.Native.Value.Quantity.Number)},
		{"native.unit", unit, result.Native.Unit},
	}
	fields = append(fields, comparisonBindingFields(t, result.Candidate, key, "resource:synthetic-site-battery", si)...)
	t.Logf("observed selector=%+v original group=%+v", input.Selector, point.Group)
	resultFile := manifestresult.New(t, caseID, manifestresult.Specification)
	logStorageComparison(t, resultFile, caseID, "emma-"+name, "binding", fmt.Sprintf("%0*x", int(input.Selector.Count)*4, result.Native.Raw), input.Template, result.Candidate, fields)
}

func comparisonBindingFields(t *testing.T, fact *semreg.FactCandidate, key, subject, value string) []storageComparisonField {
	t.Helper()
	if fact == nil || fact.Value == nil || len(fact.Key.Dimensions) != 1 || fact.Key.Dimensions[0].Value.Text == nil {
		t.Fatalf("missing binding %s: %+v", key, fact)
	}
	var observed string
	switch {
	case fact.Value.Quantity != nil:
		observed = comparisonDecimal(t, fact.Value.Quantity.Number)
	case fact.Value.Symbol != nil:
		observed = fact.Value.Symbol.Token
	}
	return []storageComparisonField{
		{"binding.key", key, fact.Key.FactID},
		{"binding.subject", subject, *fact.Key.Dimensions[0].Value.Text},
		{"binding.value", value, observed},
	}
}
