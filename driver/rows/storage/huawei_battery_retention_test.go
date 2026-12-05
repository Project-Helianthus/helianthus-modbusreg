package storage

import (
	"strconv"
	"testing"
	"time"

	wire "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-modbusreg/huawei"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/roweval"
)

func TestHuaweiBatteryAnsweredGroupMetadata(t *testing.T) {
	profiles, err := huawei.CatalogMonitoringProfiles()
	if err != nil {
		t.Fatal(err)
	}
	for _, card := range []string{"LB-C00", "MA-V200"} {
		t.Run(card, func(t *testing.T) {
			var profile huawei.CatalogMonitoringProfile
			for _, candidate := range profiles {
				if candidate.Card() == card {
					profile = candidate
					break
				}
			}
			for _, field := range []struct {
				offset, count, groupOffset, quantity uint16
				unit                                 string
			}{
				{37758, 2, 37758, 3, "Wh"},
				{37760, 1, 37758, 3, "%"},
				{37765, 2, 37762, 5, "W"},
				{37780, 2, 37780, 8, "kWh"},
				{37782, 2, 37780, 8, "kWh"},
			} {
				t.Run(strconv.Itoa(int(field.offset)), func(t *testing.T) {
					at := RegisterSelector{wire.HoldingRegisters, field.offset, field.count}
					row, unit, pack, ok := huaweiBatteryRow(at)
					if !ok {
						t.Fatalf("missing battery row for %+v", at)
					}
					a := storageInput(at, "pack", "resource:synthetic-system-pack")
					for _, tc := range []struct {
						name     string
						cycle    uint64
						retained bool
						raw      uint16
					}{
						{name: "retained available", cycle: 4, retained: true, raw: 29},
						{name: "retained unknown", cycle: 7, retained: true},
						{name: "fresh unknown", cycle: 11},
						{name: "absent"},
					} {
						t.Run(tc.name, func(t *testing.T) {
							unrelated := huawei.SUN2000GroupReading{Offset: 37743, Quantity: 2, Outcome: huawei.SUN2000GroupAnswered, Words: []uint16{0, 41}, Cycle: 19, Retained: true}
							readings := []huawei.SUN2000GroupReading{unrelated}
							groups := []huawei.ProviderGroupEvidence{{Offset: 37743, Quantity: 2, Outcome: unrelated.Outcome, Cycle: 19, Retained: true}}
							var wantGroup huawei.ProviderGroupEvidence
							if tc.cycle != 0 {
								words := make([]uint16, field.quantity)
								words[field.offset-field.groupOffset+field.count-1] = tc.raw
								readings = append(readings, huawei.SUN2000GroupReading{
									Offset: field.groupOffset, Quantity: field.quantity, Outcome: huawei.SUN2000GroupAnswered,
									Words: words, Cycle: tc.cycle, Retained: tc.retained,
								})
								wantGroup = huawei.ProviderGroupEvidence{
									Offset: field.groupOffset, Quantity: field.quantity, Outcome: huawei.SUN2000GroupAnswered,
									Cycle: tc.cycle, Retained: tc.retained, Generation: 3, ReadAt: time.Unix(0, int64(tc.cycle)),
								}
								groups = append(groups, wantGroup)
							}
							decoded, err := profile.Decode(3, readings)
							if err != nil {
								t.Fatal(err)
							}
							point, evaluation, err := evaluateHuaweiBatteryPoint(3, 3, decoded.Facts(), decoded.Groups(), groups, row, unit, pack, a)
							if err != nil || evaluation.Candidate != nil {
								t.Fatalf("evaluation = %+v, error = %v", evaluation, err)
							}
							wantAvailability, wantGrade := huawei.FactUnknown, huawei.GradeUnknown
							if tc.raw != 0 {
								wantAvailability, wantGrade = huawei.FactValue, huawei.GradeHypothesis
							}
							fact := point.Fact
							if fact.Availability != wantAvailability || fact.Grade != wantGrade || fact.Unit != field.unit ||
								fact.Cycle != tc.cycle || fact.Retained != tc.retained || fact.Value.Coefficient != int64(tc.raw) ||
								point.Group != wantGroup {
								t.Fatalf("fact = %+v, group = %+v, want group %+v", fact, point.Group, wantGroup)
							}
							native := evaluation.Native
							if tc.cycle == 0 {
								if native != nil {
									t.Fatalf("absent group supplied native evidence: %+v", native)
								}
							} else if native == nil || native.Raw != uint64(tc.raw) || native.Unit != field.unit ||
								(tc.raw == 0 && (native.Value != nil || evaluation.Reason != roweval.ReasonSentinel)) {
								t.Fatalf("native evidence = %+v, reason = %s", native, evaluation.Reason)
							}
						})
					}
				})
			}
		})
	}
}
