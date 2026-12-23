package pv

import (
	"fmt"
	"slices"
	"strconv"
	"testing"

	"github.com/Project-Helianthus/helianthus-modbusreg/huawei"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
)

// marked reports whether a fact is published with the direction mark.
func marked(f Fact) bool {
	return slices.Contains(f.Candidate.Quality.Reasons, semreg.ReasonDirectionUnstated)
}

// requireDirected checks the value of every fact of an element and that none
// carries the direction mark.
func requireDirected(t *testing.T, p Publication, element semreg.DefinitionID, dim string, unit semreg.DefinitionID, value int) {
	t.Helper()
	requireQuantity(t, p, element, dim, unit, strconv.Itoa(value))
	if f, _ := p.find(element, dim); marked(f) {
		t.Fatalf("%s: a directed value carries the mark: %v", element, f.Candidate.Quality.Reasons)
	}
}

// TestEveryInverterFamilyReadsOneSignForOneFlow publishes a site that exports
// (the inverter generates) and a site that imports (the inverter draws) through
// each inverter source: generated power that leaves the inverter is positive.
func TestEveryInverterFamilyReadsOneSignForOneFlow(t *testing.T) {
	sunSpec := func(model uint16, values map[string][]uint16) func(*testing.T) Publication {
		return func(t *testing.T) Publication {
			return publish(t, testConfig(), Input{SunSpec: []SunSpecUnit{{Unit: 1, Snapshot: chain(t, 1, commonBlock("Maker", "Model", "SN-1"), inverterBlock(t, model, values))}}})
		}
	}
	// flow is the power that leaves the inverter in watts.
	for _, flow := range []int{4200, -4200} {
		families := map[string]func(*testing.T) Publication{}
		for _, model := range []uint16{101, 102, 103} {
			families[fmt.Sprintf("sunspec-%d", model)] = sunSpec(model, integerValues(model, map[string][]uint16{"inverter.ac.power.active": word(int16(flow))}))
		}
		for _, model := range []uint16{111, 112, 113} {
			families[fmt.Sprintf("sunspec-%d", model)] = sunSpec(model, floatValues(model, map[string][]uint16{"inverter.ac.power.active": floatWords(float32(flow))}))
		}
		families["sunspec-der-701"] = func(t *testing.T) Publication {
			ac := derBlock(t, 701, 153, map[string][]uint16{"ACType": {2}, "W": word(int16(flow)), "W_SF": word(0), "WL1": word(int16(flow / 3)), "WL2": word(int16(flow / 3)), "WL3": word(int16(flow / 3))})
			return publish(t, testConfig(), Input{SunSpec: []SunSpecUnit{{Unit: 1, Snapshot: chain(t, 1, derCommonBlock("Maker", "Model", "SN-D"), ac)}}})
		}
		// The typed readings carry the signed value of register 32080.
		families["huawei-sun2000"] = func(t *testing.T) Publication {
			return childOf(t, fact("huawei.sun2000.mc.active_power", "kW", "", int64(flow), -3))
		}
		for name, build := range families {
			t.Run(name+"/"+strconv.Itoa(flow), func(t *testing.T) {
				pub := build(t)
				inv := string(pub.inverters()[0].Ref.ID)
				requireDirected(t, pub, "pv.ac.aggregate_active_power", inv, "unit.watt", flow)
				if name != "sunspec-der-701" {
					return
				}
				for _, n := range pub.Nodes {
					if n.Key.Kind == kindPhase {
						requireDirected(t, pub, "pv.ac.active_power", string(n.Ref.ID), "unit.watt", flow/3)
					}
				}
			})
		}
	}
}

// TestPlantPowerWithoutAStatedDirectionKeepsTheValueAndTheMark covers the
// three gateway registers of the plant AC power, none of which states a sign.
func TestPlantPowerWithoutAStatedDirectionKeepsTheValueAndTheMark(t *testing.T) {
	plant := func(path huawei.ProviderPath, offset uint16, watts int64) huawei.ProviderCycle {
		c := dongleCycle(path)
		c.Plant = []huawei.ProviderPlantGroup{{Facts: []huawei.ProviderPlantFact{{
			Key: "plant_ac_power", Offset: offset, Unit: "kW", Availability: huawei.FactValue,
			Value: huawei.Decimal{Coefficient: watts, Exponent: -3},
		}}}}
		return c
	}
	for _, watts := range []int64{4200, -4200} {
		emma := dongleCycle(huawei.ProviderPathEMMA)
		emma.EMMASite = []huawei.EMMASiteGroup{{Facts: []huawei.EMMASiteFact{{
			Key: "gateway-self.30364", Offset: 30364, Type: "I32", Unit: "kW", Exponent: -3, Signed: int32(watts), Availability: huawei.FactValue,
		}}}}
		for name, cycle := range map[string]huawei.ProviderCycle{
			"smartlogger-40525": plant(huawei.ProviderPathSmartLogger, 40525, watts),
			"sdongle-37516":     plant(huawei.ProviderPathSDongle, 37516, watts),
			"emma-30364":        emma,
		} {
			t.Run(name+"/"+strconv.FormatInt(watts, 10), func(t *testing.T) {
				pub := publish(t, testConfig(), Input{Huawei: []huawei.ProviderCycle{cycle}})
				facts := pub.factsOf("pv.system.active_power")
				if len(facts) != 1 {
					t.Fatalf("plant active-power facts = %d, want 1", len(facts))
				}
				quality := facts[0].Candidate.Quality
				if !marked(facts[0]) || quality.Validity != semreg.ValidityGood || quality.Availability != semreg.AvailabilityAvailable {
					t.Fatalf("quality %+v", quality)
				}
				requireQuantity(t, pub, "pv.system.active_power", *facts[0].Candidate.Key.Dimensions[0].Value.Text, "unit.watt", strconv.FormatInt(watts, 10))
			})
		}
	}
}
