package storage

import (
	"encoding/binary"
	"slices"
	"strconv"
	"testing"
	"time"

	wire "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-modbusreg/huawei"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/roweval"
)

func TestHuaweiSOCProjectionBounds(t *testing.T) {
	const child, generation, cycle = 3, 7, 4
	profiles, err := huawei.CatalogMonitoringProfiles()
	if err != nil {
		t.Fatal(err)
	}
	for _, card := range []string{"LB-C00", "MA-V200"} {
		index := slices.IndexFunc(profiles, func(p huawei.CatalogMonitoringProfile) bool { return p.Card() == card })
		if index < 0 {
			t.Fatalf("profile card %s unavailable", card)
		}
		profile := profiles[index]
		for _, field := range []struct {
			offset, groupOffset, quantity uint16
		}{
			{37004, 37000, 5},
			{37760, 37758, 3},
			{38229, 38228, 2},
			{38271, 38270, 2},
			{38313, 38312, 2},
			{38355, 38354, 2},
			{38397, 38396, 2},
			{38439, 38438, 2},
		} {
			step := huawei.SUN2000ReadStep{Function: 3, UnitID: child, Offset: field.groupOffset, Quantity: field.quantity}
			if !slices.Contains(profile.Plan(child), step) {
				t.Fatalf("%s lacks FC03 step %+v", card, step)
			}
			at := RegisterSelector{wire.HoldingRegisters, field.offset, 1}
			row, unit, pack, ok := huaweiBatteryRow(at)
			if !ok {
				t.Fatalf("missing SOC row for %+v", at)
			}
			for _, tc := range []struct {
				name string
				word uint16
			}{
				{"100-percent", 1000},
				{"just-outside", 1001},
				{"max-word", 0xffff},
			} {
				t.Run(card+"/"+strconv.Itoa(int(field.offset))+"/"+tc.name, func(t *testing.T) {
					words := []uint16{1, 2, 3, 4, 5}[:field.quantity]
					words[field.offset-field.groupOffset] = tc.word
					group := huawei.SUN2000GroupReading{Offset: step.Offset, Quantity: step.Quantity,
						Outcome: huawei.SUN2000GroupAnswered, Cycle: cycle, Words: words}
					receipt := huawei.ProviderGroupEvidence{Offset: step.Offset, Quantity: step.Quantity, Outcome: group.Outcome,
						Cycle: cycle, ReadAt: time.Unix(0, 150), Generation: generation}
					decoded, err := profile.Decode(child, []huawei.SUN2000GroupReading{group})
					if err != nil {
						t.Fatal(err)
					}
					groups := decoded.Groups()
					index := slices.IndexFunc(groups, func(g huawei.SUN2000GroupReading) bool {
						return g.Offset == group.Offset && g.Quantity == group.Quantity && g.Outcome == group.Outcome && g.Cycle == group.Cycle
					})
					if index < 0 || !slices.Equal(groups[index].Words, words) {
						t.Fatalf("decoded group did not preserve the FC03 words %v at %d", words, group.Offset)
					}
					a := storageInput(at, "pack", "resource:synthetic-pack")
					var payload []byte
					for _, word := range words {
						payload = binary.BigEndian.AppendUint16(payload, word)
					}
					a.Template = candidate(a.Template.FreshnessPolicy.PolicyID, "150", payload)
					point, result, err := evaluateHuaweiBatteryPoint(child, generation, decoded.Facts(), groups,
						[]huawei.ProviderGroupEvidence{receipt}, row, unit, pack, a)
					if err != nil {
						t.Fatal(err)
					}
					if point.Group != receipt || !slices.Equal(groups[index].Words, words) {
						t.Fatalf("group evidence changed: receipt=%+v words=%v", point.Group, groups[index].Words)
					}
					native := result.Native
					wantNative := normalizedDecimal(strconv.Itoa(int(tc.word)), -1)
					if point.Fact.Availability != huawei.FactValue || point.Fact.Value != (huawei.Decimal{Coefficient: int64(tc.word), Exponent: -1}) ||
						native == nil || native.Raw != uint64(tc.word) || native.Reason != "" || native.Value == nil ||
						native.Value.Quantity == nil || native.Value.Quantity.Unit != "%" || native.Value.Quantity.Number != wantNative {
						t.Fatalf("native SOC changed: fact=%+v native=%+v", point.Fact, native)
					}
					if tc.word != 1000 {
						if result.Candidate != nil || result.Subject != nil || result.Reason != roweval.ReasonOutsideDomain {
							t.Fatalf("out-of-range SOC admitted: evaluation=%+v", result)
						}
						return
					}
					c := result.Candidate
					if result.Reason != "" || c == nil || c.Key.FactID != "storage.state.soc" || c.Value == nil ||
						c.Value.Quantity == nil || c.Value.Quantity.Unit != "unit.ratio" ||
						c.Value.Quantity.Number != (semreg.Decimal{Coefficient: "1", Exponent10: 0}) {
						t.Fatalf("100 percent did not project to a ratio of 1: evaluation=%+v", result)
					}
				})
			}
		}
	}
}
