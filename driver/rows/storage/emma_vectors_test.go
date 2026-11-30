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
