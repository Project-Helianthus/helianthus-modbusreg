package storage

import (
	"testing"

	wire "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-modbusreg/huawei"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
)

func TestEMMABatteryPowerKeepsIndependentBatteryLineage(t *testing.T) {
	g := huawei.ProviderGroupEvidence{Offset: 30360, Quantity: 2, Outcome: huawei.SUN2000GroupAnswered, Cycle: 2, Generation: 1}
	c := huawei.ProviderCycle{EMMASite: []huawei.EMMASiteGroup{{ProviderGroupEvidence: g, Words: []uint16{0, 1250}, Facts: []huawei.EMMASiteFact{
		{Offset: 30360, Key: "site_30360", Type: "I32", Unit: "kW", Exponent: -3, Signed: 1250, Availability: huawei.FactValue},
	}}}, EMMASitePower: []huawei.EMMASitePowerReading{
		{Offset: 30358, CounterOffsets: [2]uint16{30338, 30332}, Direction: huawei.EMMASitePowerImport, Derived: true},
		{Offset: 30360, PowerEvidence: g, Unit: "kW", Availability: huawei.FactValue, Derived: true, Direction: huawei.EMMASitePowerDischarge, Value: huawei.Decimal{Coefficient: -1250, Exponent: -3}, CounterOffsets: [2]uint16{30308, 30314},
			Previous: huawei.EMMASitePowerCounterSample{Totals: [2]uint64{30, 37}}, Current: huawei.EMMASitePowerCounterSample{Totals: [2]uint64{30, 38}}},
	}}
	a := storageInput(RegisterSelector{wire.HoldingRegisters, 30360, 2}, "pack", "resource:synthetic-site-battery")
	path := semreg.SourcePathRef{BindingID: *a.Template.BindingID, SourceID: *a.Template.Origin.SourceID, SourceEpochID: *a.Template.SourceEpochID, DriverGeneration: *a.Template.DriverGeneration}
	a.Template.BindingID, a.Template.SourceEpochID, a.Template.DriverGeneration = nil, nil, nil
	a.Template.Quality.Assertion = semreg.AssertionInferred
	a.Template.Origin = semreg.OriginRef{OriginID: "origin.synthetic.derived", Kind: semreg.OriginDerived, Evidence: a.Template.Evidence}
	a.Template.Derivation = &semreg.Derivation{Algorithm: "derivation.synthetic", Version: "1.0.0", Evidence: a.Template.Evidence, Inputs: []semreg.DerivationInput{{CandidateID: "candidate.synthetic.input", CandidateRevision: "1", SourcePaths: []semreg.SourcePathRef{path}}}}
	p, got, err := EvaluateEMMABattery(c, a)
	if err != nil || p.Power == nil || p.Power.CounterOffsets != [2]uint16{30308, 30314} ||
		p.Power.Previous.Totals != [2]uint64{30, 37} || p.Power.Current.Totals != [2]uint64{30, 38} ||
		p.Native.Signed != 1250 || got.Native == nil || got.Native.Raw != 1250 || got.Candidate == nil || got.Candidate.Derivation == nil {
		t.Fatalf("native/derived power: %+v %+v %v", p, got, err)
	}
	assertStorageQuantity(t, got.Candidate, "storage.pack.power", "storage.dimension.pack", "resource:synthetic-site-battery", "unit.watt", "-125", 1)
	c.EMMASitePower[1].Derived = false
	c.EMMASitePower[1].Availability = huawei.FactUnknown
	c.EMMASitePower[1].Reason = "both_counters_advanced"
	c.EMMASitePower[1].Current.Totals = [2]uint64{31, 38}
	p, got, err = EvaluateEMMABattery(c, a)
	if err != nil || got.Candidate != nil || got.Native == nil || got.Native.Raw != 1250 ||
		got.Detail != "both_counters_advanced" || !c.EMMASitePower[0].Derived || p.Power == nil {
		t.Fatalf("ambiguous battery counters: %+v %+v %v", p, got, err)
	}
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
	}{
		{30308, 125, "storage.energy.charged", "45"},
		{30314, 275, "storage.energy.discharged", "99"},
	} {
		at := RegisterSelector{wire.HoldingRegisters, tc.offset, 4}
		p, got, err := EvaluateEMMABattery(cycle, storageInput(at, "pack", "resource:synthetic-site-battery"))
		if err != nil || p.Native.Unsigned != tc.raw || p.Native.Exponent != -2 || p.Group.Cycle != 7 ||
			got.Native == nil || got.Native.Raw != tc.raw || got.Native.Unit != "kWh" {
			t.Fatalf("energy total %d: %+v %+v %v", tc.offset, p, got, err)
		}
		assertStorageQuantity(t, got.Candidate, tc.element, "storage.dimension.pack", "resource:synthetic-site-battery", "unit.joule", tc.coefficient, 5)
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
	point, got, err := EvaluateEMMABattery(cycle, storageInput(sel, "pack", siteBattery))
	if err != nil || point.Native.Key != "gateway-self.30368" || point.Native.Unsigned != 7890 ||
		point.Native.Exponent != -2 || point.Native.Unit != "%" || point.Group.Cycle != 7 ||
		got.Native == nil || got.Native.Raw != 7890 || got.Native.Unit != "%" {
		t.Fatalf("site battery state of charge: %+v %+v %v", point, got, err)
	}
	assertStorageQuantity(t, got.Candidate, "storage.state.soc", "storage.dimension.pack", siteBattery, "unit.ratio", "789", -3)
}
