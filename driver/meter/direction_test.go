package meter

import (
	"slices"
	"strconv"
	"testing"

	"github.com/Project-Helianthus/helianthus-modbusreg/internal/sunspecfixture"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
)

// marked reports whether a fact is published with the direction mark.
func marked(f Fact) bool {
	return slices.Contains(f.Candidate.Quality.Reasons, semreg.ReasonDirectionUnstated)
}

func sunSpecSite(t *testing.T, model, length uint16, power []uint16) Publication {
	t.Helper()
	r := registry(t)
	points := map[string][]uint16{"W": power}
	if model < 211 {
		points["W_SF"], points["TotWhImp"], points["TotWhExp"] = int16Word(0), accumulator(100), accumulator(20)
	}
	meter := sunspecfixture.ModelWords(t, r, model, length, points)
	cfg := sunSpecConfig(SunSpecMeter{Unit: 240, Position: 2, Role: RoleGridConnection, GridConnection: "gc-1"})
	pub, err := testPublisher(t, cfg).Publish(Input{Template: template(), SunSpec: []SunSpecUnit{{Unit: 240, Snapshot: chain(t, r, 240, sunspecfixture.CommonWords(t, r, "Maker", "Meter", ""), meter)}}})
	if err != nil {
		t.Fatal(err)
	}
	return pub
}

// TestEveryMeterFamilyReadsOneSignForOneFlow publishes an importing and an
// exporting site through each meter source. The registers of a source that
// states positive as fed to the grid carry the opposite sign of the flow; the
// published power is positive into the premises for every source.
func TestEveryMeterFamilyReadsOneSignForOneFlow(t *testing.T) {
	// flow is the power into the premises in watts.
	families := []struct {
		name    string
		publish func(t *testing.T, flow int32) Publication
	}{
		{"sunspec-integer", func(t *testing.T, flow int32) Publication {
			return sunSpecSite(t, 203, 105, int16Word(int16(flow)))
		}},
		{"sunspec-float", func(t *testing.T, flow int32) Publication {
			return sunSpecSite(t, 213, 124, floatWords(float32(flow)))
		}},
		{"smartlogger-stated-edition", func(t *testing.T, flow int32) Publication {
			g := newLoggerRig(t, loggerSignedBuild)
			g.loggerMeter(11, -flow, 980)
			cfg := loggerConfig("")
			cfg.Huawei = cfg.Huawei[:1]
			return publishHuawei(t, cfg, HuaweiCycle{Path: PathLogger, Cycle: g.cycle()})
		}},
		{"sdongle-child-meter", func(t *testing.T, flow int32) Publication {
			cycle := sdongleCycle(t, newSDongleRig(t, 7), -flow, flow)
			return publishHuawei(t, dongleConfig(7), HuaweiCycle{Path: PathSDongle, Cycle: cycle})
		}},
	}
	for _, family := range families {
		for _, flow := range []int32{750, -750} {
			t.Run(family.name+"/"+strconv.Itoa(int(flow)), func(t *testing.T) {
				pub := family.publish(t, flow)
				gc := nodeOf(t, pub, kindGridConnection, "gc-1")
				value, imported, exported := strconv.Itoa(int(flow)), "0", "0"
				if flow > 0 {
					imported = value
				} else {
					exported = strconv.Itoa(int(-flow))
				}
				pcc := requireFact(t, pub, gc, string(gc.ID), want{"infrastructure.power.pcc", "grid", unitWatt, value})
				if marked(pcc) {
					t.Fatalf("a converted value carries the mark: %v", pcc.Candidate.Quality.Reasons)
				}
				requireFact(t, pub, gc, string(gc.ID), want{"infrastructure.power.import_active", "grid", unitWatt, imported})
				requireFact(t, pub, gc, string(gc.ID), want{"infrastructure.power.export_active", "grid", unitWatt, exported})
			})
		}
	}
}

// TestMeterSourcesWithoutADirectionKeepTheValueAndMarkIt publishes both flows
// through the meter sources that state no sign: the value is the register's.
func TestMeterSourcesWithoutADirectionKeepTheValueAndMarkIt(t *testing.T) {
	families := []struct {
		name    string
		publish func(t *testing.T, register int32) Publication
	}{
		{"smartlogger-unstated-edition", func(t *testing.T, register int32) Publication {
			g := newLoggerRig(t, loggerObservedBuild)
			g.loggerMeter(11, register, 980)
			cfg := loggerConfig("")
			cfg.Huawei = cfg.Huawei[:1]
			return publishHuawei(t, cfg, HuaweiCycle{Path: PathLogger, Cycle: g.cycle()})
		}},
		{"emma-built-in-sensor", func(t *testing.T, register int32) Publication {
			g := newEMMARig(t)
			g.site([3]uint64{1234, 56, 78}, [3]uint64{987654, 4500, 6000}, 5000, 2345, -500)
			g.meter(register)
			return publishHuawei(t, emmaConfig(), HuaweiCycle{Path: PathEMMA, Cycle: g.cycle()})
		}},
	}
	for _, family := range families {
		for _, register := range []int32{750, -750} {
			t.Run(family.name+"/"+strconv.Itoa(int(register)), func(t *testing.T) {
				pub := family.publish(t, register)
				gc := nodeOf(t, pub, kindGridConnection, "gc-1")
				pcc := requireFact(t, pub, gc, string(gc.ID), want{"infrastructure.power.pcc", "grid", unitWatt, strconv.Itoa(int(register))})
				if !marked(pcc) {
					t.Fatalf("a value without a stated direction carries no mark: %v", pcc.Candidate.Quality.Reasons)
				}
				factor := requireFact(t, pub, gc, string(gc.ID), want{"infrastructure.ac.power_factor", "grid", unitRatio, "0.98"})
				if !marked(factor) {
					t.Fatalf("the power factor does not follow the active power: %v", factor.Candidate.Quality.Reasons)
				}
				if hasFact(pub, gc, "infrastructure.power.import_active") || hasFact(pub, gc, "infrastructure.power.export_active") {
					t.Fatal("a value without a stated direction was split into import and export")
				}
			})
		}
	}
}
