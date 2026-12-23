package storage

import (
	"slices"
	"testing"

	wire "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-modbusreg/huawei"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
)

func directionMarked(c *semreg.FactCandidate) bool {
	return slices.Contains(c.Quality.Reasons, semreg.ReasonDirectionUnstated)
}

// Battery current words state no direction: the value is the register's and the
// candidate carries the mark, while the other quantities of the pack carry none.
func TestSunSpecPackCurrentAndPowerCarryTheDirectionMark(t *testing.T) {
	block := modelBlock(802, 62)
	model := storageModels(t, block)[0]
	seen := map[semreg.DefinitionID]bool{}
	for _, point := range SunSpecPoints(model) {
		if name := point.Point.PointName; name != "A" && name != "W" && name != "V" && name != "SoC" {
			continue
		}
		_, got, err := EvaluateSunSpec(model, storageInput(point.Selector, "pack", "resource:synthetic-pack"))
		if err != nil {
			t.Fatal(err)
		}
		if got.Candidate == nil {
			continue
		}
		element := got.Candidate.Key.FactID
		seen[element] = true
		if want := element == "storage.pack.current" || element == "storage.pack.power"; directionMarked(got.Candidate) != want {
			t.Fatalf("%s: reasons %v", element, got.Candidate.Quality.Reasons)
		}
	}
	if !seen["storage.pack.current"] || !seen["storage.pack.power"] || len(seen) < 3 {
		t.Fatalf("elements %v", seen)
	}
}

func TestHuaweiBatteryCurrentCarriesTheDirectionMark(t *testing.T) {
	profiles, err := huawei.CatalogMonitoringProfiles()
	if err != nil {
		t.Fatal(err)
	}
	profile := profiles[slices.IndexFunc(profiles, func(p huawei.CatalogMonitoringProfile) bool { return p.Card() == "LB-C00" })]
	for _, offset := range []uint16{37021, 37751, 37764} {
		at := RegisterSelector{wire.HoldingRegisters, offset, 1}
		row, unit, pack, ok := huaweiBatteryRow(at)
		if !ok {
			t.Fatalf("no battery row at %d", offset)
		}
		for _, raw := range []int16{125, -125} {
			_, got := replayHuaweiBatteryProfile(t, profile, row, unit, pack, storageInput(at, "pack", "resource:synthetic-pack"), []uint16{uint16(raw)})
			if got.Candidate == nil || got.Candidate.Key.FactID != "storage.pack.current" {
				t.Fatalf("battery current %d: %+v", offset, got)
			}
			number := got.Candidate.Value.Quantity.Number
			if (raw < 0) != (number.Coefficient[0] == '-') || !directionMarked(got.Candidate) {
				t.Fatalf("register %d raw %d: value %+v reasons %v", offset, raw, number, got.Candidate.Quality.Reasons)
			}
		}
	}
}
