package storage

import (
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	wire "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-modbusreg/huawei"
	"github.com/Project-Helianthus/helianthus-modbusreg/internal/manifestresult"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/roweval"
)

func TestHuaweiBatteryPowerUsesTheExactRegisterSign(t *testing.T) {
	profiles, err := huawei.CatalogMonitoringProfiles()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		card    string
		offset  uint16
		watts   int32
		unit    int
		pack    int
		publish bool
	}{
		{"MA-V200", 37001, 1500, 1, 0, true},
		{"MA-V200", 37743, -1500, 2, 0, true},
		{"LB-C00", 37001, -1500, 1, 0, true},
		{"LB-C00", 37743, 1500, 2, 0, true},
		{"MA-V200", 37765, 1500, 0, 0, false},
		{"MA-V200", 38233, -1500, 1, 1, false},
	} {
		name := fmt.Sprintf("%s-unit-%d-power", strings.ToLower(tc.card), tc.unit)
		caseID := "bb04-huawei-" + name
		var resultFile *manifestresult.Result
		if tc.publish {
			resultFile = manifestresult.New(t, caseID, manifestresult.Specification)
		}
		t.Run(tc.card+"/"+strconv.Itoa(int(tc.offset)), func(t *testing.T) {
			profile := profiles[slices.IndexFunc(profiles, func(p huawei.CatalogMonitoringProfile) bool { return p.Card() == tc.card })]
			at := RegisterSelector{wire.HoldingRegisters, tc.offset, 2}
			row, unit, pack, ok := huaweiBatteryRow(at)
			if !ok || unit != tc.unit || pack != tc.pack {
				t.Fatalf("selector resolved unit %d pack %d, want unit %d pack %d", unit, pack, tc.unit, tc.pack)
			}
			var group huawei.SUN2000GroupReading
			for _, step := range profile.Plan(3) {
				if covers(step.Offset, step.Quantity, at) {
					words := make([]uint16, step.Quantity)
					start := int(tc.offset - step.Offset)
					words[start], words[start+1] = uint16(uint32(tc.watts)>>16), uint16(tc.watts)
					group = huawei.SUN2000GroupReading{Offset: step.Offset, Quantity: step.Quantity, Outcome: huawei.SUN2000GroupAnswered, Cycle: 4, Words: words}
					break
				}
			}
			subject := "resource:synthetic-unit-" + strconv.Itoa(unit)
			a := storageInput(at, "pack", subject)
			receipt := huawei.ProviderGroupEvidence{Offset: group.Offset, Quantity: group.Quantity, Outcome: group.Outcome, Cycle: 4, ReadAt: time.Unix(0, 150), Generation: 7}
			for _, retained := range []bool{false, true} {
				group.Retained, receipt.Retained = retained, retained
				decoded, err := profile.Decode(3, []huawei.SUN2000GroupReading{group})
				if err != nil {
					t.Fatal(err)
				}
				point, result, err := evaluateHuaweiBatteryPoint(3, 7, decoded.Facts(), decoded.Groups(), []huawei.ProviderGroupEvidence{receipt}, row, unit, pack, a)
				if err != nil || result.Native == nil || result.Native.Raw != uint64(uint32(tc.watts)) || point.Group != receipt {
					t.Fatalf("point=%+v evaluation=%+v error=%v", point, result, err)
				}
				if !tc.publish || retained {
					if result.Candidate != nil || result.Reason != roweval.ReasonNoBinding {
						t.Fatalf("native-only sample became a candidate: %+v", result.Candidate)
					}
					continue
				}
				assertStorageQuantity(t, result.Candidate, "storage.pack.power", "storage.dimension.pack", semreg.DefinitionID(subject), "unit.watt", strconv.Itoa(int(tc.watts/100)), 2)
				if os.Getenv("MANIFEST_CASE") == caseID {
					direction := string(point.Fact.PowerSign)
					if direction == "" {
						direction = "unknown"
					}
					fields := []storageComparisonField{
						{"native.value", strconv.FormatInt(int64(tc.watts), 10), comparisonDecimal(t, result.Native.Value.Quantity.Number)},
						{"native.unit", "W", result.Native.Unit},
						{"native.contract_direction", "positive:charging,negative:discharging", direction},
					}
					t.Logf("observed card=%s selector=%+v subject=%s binding=%s value=%s source=%s provenance=%s",
						tc.card, at, subject, result.Candidate.Key.FactID, comparisonDecimal(t, result.Candidate.Value.Quantity.Number),
						*result.Candidate.Origin.SourceID, result.Candidate.Evidence[0].Kind)
					logStorageComparison(t, resultFile, caseID, "huawei-"+name, "native", fmt.Sprintf("%08x", result.Native.Raw), a.Template, nil, fields)
				}
			}
		})
	}
}
