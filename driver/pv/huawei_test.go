package pv

import (
	"slices"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-modbusreg/huawei"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// dongleChild decodes a SUN2000 child of the S-Dongle profile from register words
// given by their absolute offsets.
func dongleChild(t *testing.T, unit uint8, words map[uint16][]uint16) huawei.ProviderChildObservation {
	t.Helper()
	profile := huawei.SUN2000MonitoringProfiles()[1]
	var groups []huawei.SUN2000GroupReading
	for _, step := range profile.Plan(unit) {
		g := huawei.SUN2000GroupReading{Offset: step.Offset, Quantity: step.Quantity, Outcome: huawei.SUN2000GroupAnswered, Words: make([]uint16, step.Quantity), Cycle: 1}
		for offset, ws := range words {
			if offset >= step.Offset && int(offset)+len(ws) <= int(step.Offset)+int(step.Quantity) {
				copy(g.Words[offset-step.Offset:], ws)
			}
		}
		groups = append(groups, g)
	}
	reading, err := profile.Decode(unit, groups)
	if err != nil {
		t.Fatal(err)
	}
	return huawei.ProviderChildObservation{UnitID: unit, Family: profile.Family(), ProfileID: profile.ID(), Model: "synthetic", Evidence: huawei.ProviderEvidenceCurrent, Reading: reading}
}

func pairWords(v uint32) []uint16 { return []uint16{uint16(v >> 16), uint16(v)} }

func dongleCycle(path huawei.ProviderPath, children ...huawei.ProviderChildObservation) huawei.ProviderCycle {
	return huawei.ProviderCycle{ProviderID: "synthetic", Path: path, Cycle: 1, Generation: 1, CompletedAt: time.Unix(1000, 0), Outcome: "COMPLETE", Children: children}
}

func TestADongleFamilyChildPublishesItsReadings(t *testing.T) {
	child := dongleChild(t, 1, map[uint16][]uint16{
		32016: {3500, 1250}, 32018: {0, 0}, 32020: {3400, 1100},
		32064: pairWords(4500), 32080: pairWords(4200), 32089: {0x0200},
		32106: pairWords(123456), 32112: pairWords(51), 32114: pairWords(1234), 32116: pairWords(23456), 32118: pairWords(345678),
	})
	pub := publish(t, testConfig(), Input{Huawei: []huawei.ProviderCycle{dongleCycle(huawei.ProviderPathSmartLogger, child)}})
	inv := pub.node(t, kindInverter, "instance.synthetic/1#1")
	system := pub.node(t, kindSystem, "instance.synthetic/1")
	id, sys := string(inv.ID), string(system.ID)
	requireQuantity(t, pub, "pv.dc.aggregate_power", id, "unit.watt", "4500")
	requireQuantity(t, pub, "pv.ac.aggregate_active_power", id, "unit.watt", "4200")
	requireSymbol(t, pub, "pv.status.operating", id, "generating")
	requireSymbol(t, pub, "pv.status.derating", id, "clear")
	requireSymbol(t, pub, "pv.status.fault", id, "clear")
	// kWh become joule: 1234.56 kWh = 4444416000 J
	requireQuantity(t, pub, "pv.energy.generated", sys, "unit.joule", "4444416000")
	requireQuantity(t, pub, "pv.energy.yield_day", sys, "unit.joule", "44424000")
	requireQuantity(t, pub, "pv.energy.yield_month", sys, "unit.joule", "844416000")
	requireQuantity(t, pub, "pv.energy.yield_year", sys, "unit.joule", "12444408000")
	// a string with a zero pair is native evidence, not a string of the graph
	strings := map[string]string{}
	for _, n := range pub.Nodes {
		if n.Key.Kind == kindString {
			if n.Key.Anchor.Parent != inv.ID {
				t.Fatalf("string %s is not a component of its inverter", n.Key.Anchor.Slot)
			}
			strings[n.Key.Anchor.Slot] = string(n.Ref.ID)
		}
		if n.Key.Kind == kindInput {
			t.Fatalf("a string published a DC input: %+v", n.Key)
		}
	}
	if len(strings) != 2 || strings["1"] == "" || strings["3"] == "" {
		t.Fatalf("strings %v", strings)
	}
	requireQuantity(t, pub, "pv.string.voltage", strings["1"], "unit.volt", "350")
	requireQuantity(t, pub, "pv.string.current", strings["1"], "unit.ampere", "12.5")
	// 350.0 V x 12.50 A and 340.0 V x 11.00 A
	requireQuantity(t, pub, "pv.string.power", strings["1"], "unit.watt", "4375")
	requireQuantity(t, pub, "pv.string.voltage", strings["3"], "unit.volt", "340")
	requireQuantity(t, pub, "pv.string.power", strings["3"], "unit.watt", "3740")
	pub.absent(t, "pv.dc.voltage")
	pub.absent(t, "pv.dc.current")
	pub.absent(t, "pv.dc.power")
	for _, n := range []string{"L1", "L2", "L3"} {
		pub.node(t, kindPhase, n)
	}
	counts := map[string]int{}
	for _, l := range pub.DongleLinks {
		counts[string(l.Key.Type.ID)]++
	}
	for k, want := range map[string]int{"pv.relation.system_inverter": 1, "pv.relation.inverter_phase": 3, "pv.relation.inverter_string": 2, "pv.relation.inverter_input": 0, "relation.relays": 1} {
		if counts[k] != want {
			t.Fatalf("%s: %d, want %d (%v)", k, counts[k], want, counts)
		}
	}
	if len(pub.Links) != 0 {
		t.Fatal("a dongle-family relation was staged with the SunSpec ones")
	}
	// the reading stays in the namespace with its unit
	found := false
	for _, m := range pub.Members {
		if m.Key.Local == "huawei.sun2000.m1.input_power" && m.Point.Unit == "kW" && m.Point.Value == "4.5" {
			found = true
		}
	}
	if !found {
		t.Fatal("the typed reading is not in the namespace")
	}
}

func fact(key, unit, state string, c int64, e int16) huawei.SUN2000Fact {
	return huawei.SUN2000Fact{Key: key, Unit: unit, State: state, Availability: huawei.FactValue, Value: huawei.Decimal{Coefficient: c, Exponent: e}}
}

func childOf(t *testing.T, facts ...huawei.SUN2000Fact) Publication {
	t.Helper()
	r := &run{p: testPublisher(t, testConfig()), in: Input{Template: template()}, nodes: map[string]Node{}, linked: map[string]bool{}}
	if err := r.childFacts(dongleCycle(huawei.ProviderPathSDongle), 1, facts, nil); err != nil {
		t.Fatal(err)
	}
	r.sort()
	return r.out
}

func TestTheRowsOfTheTypedReadings(t *testing.T) {
	const m = "huawei.sun2000.mc."
	pub := childOf(t,
		fact(m+"active_power", "kW", "", -1500, -3), fact(m+"reactive_power", "kvar", "", 250, -3), fact(m+"power_factor", "", "", 987, -3),
		fact(m+"frequency", "Hz", "", 5002, -2), fact(m+"internal_temperature", "℃", "", 355, -1),
		fact(m+"phase_voltage_a", "V", "", 2301, -1), fact(m+"phase_voltage_b", "V", "", 2302, -1), fact(m+"phase_voltage_c", "V", "", 2303, -1),
		fact(m+"phase_current_a", "A", "", 1234, -3), fact(m+"phase_current_c", "A", "", 5, -3),
		fact(m+"line_voltage_ab", "V", "", 4001, -1), fact(m+"line_voltage_bc", "V", "", 4002, -1), fact(m+"line_voltage_ca", "V", "", 4003, -1),
		fact(m+"energy_dc_input", "kWh", "", 98765, -2),
	)
	inv := string(pub.node(t, kindInverter, "instance.synthetic/1#1").ID)
	phase := func(slot string) string { return string(pub.node(t, kindPhase, slot).ID) }
	// the sign of the active power is kept
	requireQuantity(t, pub, "pv.ac.aggregate_active_power", inv, "unit.watt", "-1500")
	requireQuantity(t, pub, "pv.ac.aggregate_reactive_power", inv, "unit.volt_ampere_reactive", "250")
	requireQuantity(t, pub, "pv.ac.power_factor", inv, "unit.ratio", "0.987")
	requireQuantity(t, pub, "pv.ac.frequency", inv, "unit.hertz", "50.02")
	requireQuantity(t, pub, "pv.temperature.inverter", inv, "unit.kelvin", "308.65")
	requireQuantity(t, pub, "pv.ac.voltage", phase("L1"), "unit.volt", "230.1")
	requireQuantity(t, pub, "pv.ac.voltage", phase("L2"), "unit.volt", "230.2")
	requireQuantity(t, pub, "pv.ac.voltage", phase("L3"), "unit.volt", "230.3")
	requireQuantity(t, pub, "pv.ac.current", phase("L1"), "unit.ampere", "1.234")
	requireQuantity(t, pub, "pv.ac.current", phase("L3"), "unit.ampere", "0.005")
	requireQuantity(t, pub, "infrastructure.ac.voltage_line_line", string(pub.node(t, kindLinePair, "line_ab").ID), "unit.volt", "400.1")
	requireQuantity(t, pub, "infrastructure.ac.voltage_line_line", string(pub.node(t, kindLinePair, "line_ca").ID), "unit.volt", "400.3")
	// phase B current was not read: nothing is published for it
	if _, ok := pub.find("pv.ac.current", phase("L2")); ok {
		t.Fatal("a missing reading was published")
	}
	// the DC-input energy counter publishes on its inverter in joule (kWh x 3 600 000)
	// and the native kWh observation stays in the namespace
	requireQuantity(t, pub, "pv.dc.aggregate_energy", inv, "unit.joule", "3555540000")
	counter, ok := pub.find("pv.dc.aggregate_energy", inv)
	if !ok || counter.Candidate.Key.Dimensions[0].ID != "pv.dimension.inverter" || counter.Native.Unit != "kWh" {
		t.Fatalf("counter fact %+v", counter)
	}
	retained := false
	for _, mem := range pub.Members {
		retained = retained || (mem.Point.Field == m+"energy_dc_input" && mem.Point.Unit == "kWh" && mem.Point.Value == "987.65")
	}
	if !retained {
		t.Fatal("the native counter is not retained")
	}
}

func TestEachStateOfTheDictionaryHasItsRow(t *testing.T) {
	for _, tc := range []struct {
		state, operating, derating, fault string
	}{
		{"grid_connected", "generating", "clear", "clear"}, {"running_power_limited", "generating", "active", "clear"},
		{"standby_grid_check", "standby", "clear", "clear"}, {"starting", "idle", "clear", "clear"}, {"command_shutdown", "idle", "clear", "clear"},
		{"fault_shutdown", "idle", "clear", "present"}, {"power_limit_shutdown", "idle", "active", "clear"},
	} {
		pub := childOf(t, fact("huawei.sun2000.mc.status", "", tc.state, 512, 0))
		inv := string(pub.node(t, kindInverter, "instance.synthetic/1#1").ID)
		requireSymbol(t, pub, "pv.status.operating", inv, tc.operating)
		requireSymbol(t, pub, "pv.status.derating", inv, tc.derating)
		requireSymbol(t, pub, "pv.status.fault", inv, tc.fault)
	}
}

func TestAStateOutsideTheTableIsPublishedRawWithItsReason(t *testing.T) {
	pub := childOf(t, fact("huawei.sun2000.mc.status", "", "iv_scan", 2048, 0))
	pub.absent(t, "pv.status.operating")
	listed := false
	for _, w := range pub.Withheld {
		listed = listed || w.Reason == reasonStateNotTable+":iv_scan"
	}
	raw := false
	for _, m := range pub.Members {
		raw = raw || (m.Point.Field == "huawei.sun2000.mc.status" && m.Point.State == "iv_scan" && m.Point.Value == "2048")
	}
	if !listed || !raw {
		t.Fatalf("listed=%v raw=%v", listed, raw)
	}
}

func TestRetainedHuaweiPlantPowerKeepsDegradedAvailability(t *testing.T) {
	cycle := dongleCycle(huawei.ProviderPathSmartLogger)
	cycle.Plant = []huawei.ProviderPlantGroup{{
		ProviderGroupEvidence: huawei.ProviderGroupEvidence{Retained: true},
		Facts: []huawei.ProviderPlantFact{{
			Key: "plant_ac_power", Offset: 40525, Unit: "kW", Availability: huawei.FactValue,
			Value: huawei.Decimal{Coefficient: 75, Exponent: -1},
		}},
	}}
	out := publish(t, testConfig(), Input{Huawei: []huawei.ProviderCycle{cycle}})
	facts := out.factsOf("pv.system.active_power")
	if len(facts) != 1 {
		t.Fatalf("plant active-power facts = %d, want 1", len(facts))
	}
	quality := facts[0].Candidate.Quality
	if quality.Availability != semreg.AvailabilityDegraded || quality.Freshness != semreg.FreshnessFresh || !slices.Equal(quality.Reasons, []semreg.DefinitionID{semreg.ReasonDirectionUnstated}) {
		t.Fatalf("retained plant quality changed: %+v", quality)
	}
}

func TestPlantEnergyAndYieldOnThePVSystem(t *testing.T) {
	logger := dongleCycle(huawei.ProviderPathSmartLogger)
	logger.Plant = []huawei.ProviderPlantGroup{
		{UnitID: 0, Facts: []huawei.ProviderPlantFact{
			{Key: "plant_dc_input_power", Offset: 40521, Unit: "kW", Availability: huawei.FactValue, Value: huawei.Decimal{Coefficient: 8000, Exponent: -3}},
			{Key: "plant_ac_power", Offset: 40525, Unit: "kW", Availability: huawei.FactValue, Value: huawei.Decimal{Coefficient: 7500, Exponent: -3}},
		}},
		{UnitID: 0, Facts: []huawei.ProviderPlantFact{
			{Key: "plant_total_energy", Offset: 40560, Unit: "kWh", Availability: huawei.FactValue, Value: huawei.Decimal{Coefficient: 12345, Exponent: -1}},
			{Key: "plant_daily_energy", Offset: 40562, Unit: "kWh", Availability: huawei.FactValue, Value: huawei.Decimal{Coefficient: 205, Exponent: -1}},
		}},
	}
	emma := dongleCycle(huawei.ProviderPathEMMA)
	emma.EMMASite = []huawei.EMMASiteGroup{{Facts: []huawei.EMMASiteFact{
		{Key: "gateway-self.30346", Offset: 30346, Type: "U32", Unit: "kWh", Exponent: -2, Unsigned: 1500, Availability: huawei.FactValue},
		{Key: "gateway-self.30348", Offset: 30348, Type: "U64", Unit: "kWh", Exponent: -2, Unsigned: 250000, Availability: huawei.FactValue},
		{Key: "gateway-self.30354", Offset: 30354, Type: "U32", Unit: "kW", Exponent: -3, Unsigned: 6000, Availability: huawei.FactValue},
		{Key: "gateway-self.30364", Offset: 30364, Type: "I32", Unit: "kW", Exponent: -3, Signed: 5900, Availability: huawei.FactValue},
	}}}
	dongle := dongleCycle(huawei.ProviderPathSDongle)
	dongle.Plant = []huawei.ProviderPlantGroup{{UnitID: 100, Facts: []huawei.ProviderPlantFact{
		{Key: "plant_dc_input_power", Offset: 37498, Unit: "kW", Availability: huawei.FactValue, Value: huawei.Decimal{Coefficient: 5000, Exponent: -3}},
		{Key: "plant_ac_power", Offset: 37516, Unit: "kW", Availability: huawei.FactValue, Value: huawei.Decimal{Coefficient: 4800, Exponent: -3}},
	}}}

	pub := publish(t, testConfig(), Input{Huawei: []huawei.ProviderCycle{logger, emma}})
	system := string(pub.node(t, kindSystem, "plant-1").ID)
	// logger: 1234.5 kWh and 20.5 kWh; EMMA: 2500 kWh and 15 kWh, on the one PV system
	var generated, day []string
	for _, f := range pub.factsOf("pv.energy.generated") {
		generated = append(generated, f.Candidate.Value.Quantity.Number.Coefficient+"e"+string(rune('0'+f.Candidate.Value.Quantity.Number.Exponent10%10)))
	}
	if len(pub.factsOf("pv.energy.generated")) != 2 || len(pub.factsOf("pv.energy.yield_day")) != 2 {
		t.Fatalf("generated %v day %v", generated, day)
	}
	for _, f := range append(pub.factsOf("pv.energy.generated"), pub.factsOf("pv.energy.yield_day")...) {
		if *f.Candidate.Key.Dimensions[0].Value.Text != system || f.Candidate.Key.Dimensions[0].ID != "pv.dimension.system" {
			t.Fatalf("plant energy on %v", f.Candidate.Key.Dimensions)
		}
	}
	// plant AC power publishes on the PV system (kW x 1000, sign kept), never on an
	// inverter's element; the plant DC power has no system element and stays native
	pub.absent(t, "pv.ac.aggregate_active_power")
	pub.absent(t, "pv.dc.aggregate_power")
	ac := pub.factsOf("pv.system.active_power")
	if len(ac) != 2 {
		t.Fatalf("plant ac facts %d", len(ac))
	}
	got := map[string]bool{}
	for _, f := range ac {
		if d := f.Candidate.Key.Dimensions[0]; d.ID != "pv.dimension.system" || *d.Value.Text != system {
			t.Fatalf("plant ac on %v", f.Candidate.Key.Dimensions)
		}
		q := f.Candidate.Value.Quantity
		n, err := ratOf(q.Number)
		if err != nil || q.Unit != "unit.watt" {
			t.Fatalf("plant ac value %+v", q)
		}
		got[n.RatString()] = true
		requireInPack(t, f)
	}
	// logger 7.5 kW and EMMA 5.9 kW
	if !got["7500"] || !got["5900"] {
		t.Fatalf("plant ac values %v", got)
	}
	gaps := map[string]int{}
	for _, w := range pub.Withheld {
		gaps[w.Reason]++
	}
	if gaps[reasonNoPlantDCPower] != 2 {
		t.Fatalf("gaps %v", gaps)
	}
	// the S-Dongle path supplies neither plant energy nor daily yield: nothing is declared
	pub = publish(t, testConfig(), Input{Huawei: []huawei.ProviderCycle{dongle}})
	pub.absent(t, "pv.energy.generated")
	pub.absent(t, "pv.energy.yield_day")
	listed := false
	for _, w := range pub.Withheld {
		listed = listed || w.Reason == "path_supplies_no_plant_total_energy_or_daily_yield"
	}
	if !listed {
		t.Fatal("the gap is not listed")
	}
}

func TestCompanionsAndTheUnknownRelaysRelation(t *testing.T) {
	child := dongleChild(t, 1, map[uint16][]uint16{32089: {0x0200}})
	battery := driver.NodeRef{Bridge: "bridge.synthetic", ID: "resource:battery.synthetic"}
	with := publish(t, testConfig(), Input{Huawei: []huawei.ProviderCycle{dongleCycle(huawei.ProviderPathSDongle, child)}, Companions: []Companion{{Unit: 1, Node: battery}}})
	inv := with.node(t, kindInverter, "instance.synthetic/1#1")
	found := false
	for _, l := range with.DongleLinks {
		found = found || (l.Key.Type.ID == "relation.relays" && l.Key.From == inv && l.Key.To == battery && l.Basis[0].Kind == "evidence.native_observation")
	}
	if !found || len(with.UnknownLinks) != 0 {
		t.Fatalf("relays to a current battery: found=%v unknown=%v", found, with.UnknownLinks)
	}
	without := publish(t, testConfig(), Input{Huawei: []huawei.ProviderCycle{dongleCycle(huawei.ProviderPathSDongle, child)}, Companions: []Companion{{Unit: 9, Node: battery}}})
	for _, l := range without.DongleLinks {
		if l.Key.Type.ID == "relation.relays" {
			t.Fatal("a relays link was claimed with no current battery or meter for the unit")
		}
	}
	if len(without.UnknownLinks) != 1 || without.UnknownLinks[0].Reason != reasonNoCompanion {
		t.Fatalf("unknown links %+v", without.UnknownLinks)
	}
}

func TestTheLoggerRelaysUseThePlannedSlot(t *testing.T) {
	child := dongleChild(t, 1, map[uint16][]uint16{32089: {0x0200}})
	pub := publish(t, testConfig(), Input{Huawei: []huawei.ProviderCycle{dongleCycle(huawei.ProviderPathSmartLogger, child)}})
	logger := pub.node(t, kindEquipment, "logger-slot-1")
	inv := pub.node(t, kindInverter, "instance.synthetic/1#1")
	var relays int
	for _, l := range pub.DongleLinks {
		if l.Key.Type.ID == "relation.relays" && l.Key.From == logger && l.Key.To == inv {
			relays++
		}
	}
	if relays != 1 {
		t.Fatalf("%d logger relays", relays)
	}
	other := testConfig()
	other.LoggerSlot = "logger-slot-2"
	again := publish(t, other, Input{Huawei: []huawei.ProviderCycle{dongleCycle(huawei.ProviderPathSmartLogger, child)}})
	if again.node(t, kindEquipment, "logger-slot-2").ID == logger.ID {
		t.Fatal("a different planned slot gave the same logger equipment")
	}
}

// stringFacts are the two readings of one string of a read.
func stringFacts(index int, cycle uint64, retained bool) []huawei.SUN2000Fact {
	v := fact("huawei.sun2000.mc.pv_string_voltage", "V", "", 6205, -1)
	a := fact("huawei.sun2000.mc.pv_string_current", "A", "", 512, -2)
	v.Index, v.Cycle, v.Retained = index, cycle, retained
	a.Index, a.Cycle, a.Retained = index, cycle, retained
	return []huawei.SUN2000Fact{v, a}
}

func TestTheStringPowerIsDerivedFromItsTwoReadings(t *testing.T) {
	for _, retained := range []bool{false, true} {
		pub := childOf(t, stringFacts(2, 7, retained)...)
		node := string(pub.node(t, kindString, "2").ID)
		// 620.5 V x 5.12 A
		requireQuantity(t, pub, "pv.string.power", node, "unit.watt", "3176.96")
		voltage, _ := pub.find("pv.string.voltage", node)
		current, _ := pub.find("pv.string.current", node)
		power, _ := pub.find("pv.string.power", node)
		derivation := power.Candidate.Derivation
		if power.Origin != driver.OriginDerived || power.Candidate.Quality.Assertion != semreg.AssertionInferred || power.Candidate.BindingID != nil ||
			derivation == nil || len(derivation.Inputs) != 2 {
			t.Fatalf("power candidate %+v", power.Candidate)
		}
		inputs := []semreg.CandidateID{derivation.Inputs[0].CandidateID, derivation.Inputs[1].CandidateID}
		if !slices.Contains(inputs, voltage.Candidate.CandidateID) || !slices.Contains(inputs, current.Candidate.CandidateID) {
			t.Fatalf("power inputs %v", inputs)
		}
		if stale := power.Candidate.Quality.Freshness == semreg.FreshnessStale; stale != retained {
			t.Fatalf("retained %t: power quality %+v", retained, power.Candidate.Quality)
		}
		if power.Subject.Service.ID != "pv.service.string" || power.Subject.Capability.ID != "pv.capability.read.string" {
			t.Fatalf("power subject %+v", power.Subject)
		}
	}
}

func TestAStringWithoutBothWordsOfOneReadHasNoPower(t *testing.T) {
	change := func(index int, edit func(*huawei.SUN2000Fact)) []huawei.SUN2000Fact {
		facts := stringFacts(1, 7, false)
		edit(&facts[index])
		return facts
	}
	for _, tc := range []struct {
		name             string
		facts            []huawei.SUN2000Fact
		strings, present int
	}{
		{"missing voltage", stringFacts(1, 7, false)[1:], 0, 0},
		{"missing current", stringFacts(1, 7, false)[:1], 0, 0},
		{"unknown current", change(1, func(f *huawei.SUN2000Fact) { f.Availability = huawei.FactUnknown }), 0, 0},
		{"zero pair", []huawei.SUN2000Fact{change(0, func(f *huawei.SUN2000Fact) { f.Value.Coefficient = 0 })[0],
			change(1, func(f *huawei.SUN2000Fact) { f.Value.Coefficient = 0 })[1]}, 0, 0},
		{"rejected voltage", change(0, func(f *huawei.SUN2000Fact) { f.Unit = "kV" }), 1, 1},
		{"rejected current", change(1, func(f *huawei.SUN2000Fact) { f.Unit = "mA" }), 1, 1},
		{"another cycle", change(1, func(f *huawei.SUN2000Fact) { f.Cycle = 8 }), 1, 2},
		{"one retained", change(1, func(f *huawei.SUN2000Fact) { f.Retained = true }), 1, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pub := childOf(t, tc.facts...)
			pub.absent(t, "pv.string.power")
			nodes := 0
			for _, n := range pub.Nodes {
				if n.Key.Kind == kindString {
					nodes++
				}
			}
			if values := len(pub.factsOf("pv.string.voltage")) + len(pub.factsOf("pv.string.current")); nodes != tc.strings || values != tc.present {
				t.Fatalf("%d strings and %d readings, want %d and %d", nodes, values, tc.strings, tc.present)
			}
		})
	}
}

// A string is named by its inverter and its native index.
func TestEachInverterKeepsItsOwnStrings(t *testing.T) {
	words := map[uint16][]uint16{32016: {3500, 1250}, 32018: {3400, 1100}}
	cycle := dongleCycle(huawei.ProviderPathSmartLogger, dongleChild(t, 1, words), dongleChild(t, 2, words))
	pub := publish(t, testConfig(), Input{Huawei: []huawei.ProviderCycle{cycle}})
	seen := map[semreg.ResourceID]bool{}
	for _, slot := range []string{"instance.synthetic/1#1", "instance.synthetic/2#1"} {
		inverter := pub.node(t, kindInverter, slot)
		linked := map[semreg.ResourceID]bool{}
		for _, l := range pub.DongleLinks {
			if l.Key.Type.ID == "pv.relation.inverter_string" && l.Key.From == inverter {
				linked[l.Key.To.ID] = true
			}
		}
		for _, n := range pub.Nodes {
			if n.Key.Kind == kindString && n.Key.Anchor.Parent == inverter.ID {
				if seen[n.Ref.ID] || !linked[n.Ref.ID] {
					t.Fatalf("string %s of %s: shared or not linked", n.Key.Anchor.Slot, slot)
				}
				seen[n.Ref.ID] = true
			}
		}
		if len(linked) != 2 {
			t.Fatalf("%s has %d linked strings", slot, len(linked))
		}
	}
	if len(seen) != 4 || len(pub.factsOf("pv.string.power")) != 4 {
		t.Fatalf("%d strings and %d powers", len(seen), len(pub.factsOf("pv.string.power")))
	}
}

// The power of a string is formed from readings of one cycle. That is one read
// only while every profile holds both words of a string in one read group.
func TestEveryProfileReadsBothWordsOfAStringTogether(t *testing.T) {
	const marked = 0x4000
	words := func(plan []huawei.SUN2000ReadStep) []huawei.SUN2000GroupReading {
		var groups []huawei.SUN2000GroupReading
		for _, step := range plan {
			values := make([]uint16, step.Quantity)
			for i := range values {
				values[i] = marked
			}
			groups = append(groups, huawei.SUN2000GroupReading{Offset: step.Offset, Quantity: step.Quantity, Words: values, Outcome: huawei.SUN2000GroupAnswered, Cycle: uint64(step.Offset)})
		}
		return groups
	}
	check := func(profile string, facts []huawei.SUN2000Fact) {
		current := map[int]uint64{}
		for _, f := range facts {
			if nameOf(f.Key) == huaweiStringCurrent && f.Availability == huawei.FactValue {
				current[f.Index] = f.Cycle
			}
		}
		for _, f := range facts {
			if group, ok := current[f.Index]; ok && nameOf(f.Key) == huaweiStringVoltage && f.Cycle != group {
				t.Errorf("%s string %d: voltage from group %d, current from %d", profile, f.Index, f.Cycle, group)
			}
		}
		if len(current) == 0 {
			t.Logf("%s reads no string current", profile)
		}
	}
	for _, profile := range huawei.SUN2000MonitoringProfiles() {
		reading, err := profile.Decode(1, words(profile.Plan(1)))
		if err != nil {
			t.Fatal(err)
		}
		check(profile.ID(), reading.Facts())
	}
	catalog, err := huawei.CatalogMonitoringProfiles()
	if err != nil {
		t.Fatal(err)
	}
	for _, profile := range catalog {
		reading, err := profile.Decode(1, words(profile.Plan(1)))
		if err != nil {
			t.Fatal(err)
		}
		check(profile.ID(), reading.Facts())
	}
}
