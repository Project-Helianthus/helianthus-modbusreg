package storage

import (
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	wire "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-modbusreg/huawei"
	"github.com/Project-Helianthus/helianthus-modbusreg/internal/manifestresult"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/roweval"
)

func TestHuaweiIndependentZeroUnitPowerComparison(t *testing.T) {
	const caseID = "bb04-huawei-independent-zero-unit-power"
	const child, generation = 3, 7
	at := RegisterSelector{wire.HoldingRegisters, 37743, 2}
	input := storageInput(at, "pack", "resource:synthetic-unit-2")
	row, unit, pack, ok := huaweiBatteryRow(at)
	if !ok || unit != 2 || pack != 0 {
		t.Fatalf("selector %+v resolved to unit %d pack %d", at, unit, pack)
	}
	profiles, err := huawei.CatalogMonitoringProfiles()
	if err != nil {
		t.Fatal(err)
	}
	index := slices.IndexFunc(profiles, func(p huawei.CatalogMonitoringProfile) bool { return p.Card() == "LB-C00" })
	if index < 0 {
		t.Fatal("selected profile is unavailable")
	}
	profile := profiles[index]
	if !slices.ContainsFunc(profile.Plan(child), func(step huawei.SUN2000ReadStep) bool {
		return step.UnitID == child && step.Function == uint8(wire.FunctionReadHoldingRegisters) && step.Offset == at.Offset && step.Quantity == at.Count
	}) {
		t.Fatalf("selector %+v is missing from the selected profile", at)
	}
	receipt := huawei.ProviderGroupEvidence{
		Offset: at.Offset, Quantity: at.Count, Outcome: huawei.SUN2000GroupAnswered, Cycle: 4, ReadAt: time.Unix(0, 150), Generation: generation,
	}
	decoded, err := profile.Decode(child, []huawei.SUN2000GroupReading{{
		Offset: receipt.Offset, Quantity: receipt.Quantity, Outcome: receipt.Outcome, Cycle: receipt.Cycle, Words: []uint16{0, 0},
	}})
	if err != nil {
		t.Fatal(err)
	}
	groups := decoded.Groups()
	groupIndex := slices.IndexFunc(groups, func(group huawei.SUN2000GroupReading) bool {
		return group.Offset == receipt.Offset && group.Quantity == receipt.Quantity && group.Cycle == receipt.Cycle && group.Outcome == receipt.Outcome
	})
	if groupIndex < 0 || !slices.Equal(groups[groupIndex].Words, []uint16{0, 0}) {
		t.Fatalf("zero reply lost its raw words: %+v", groups)
	}
	point, result, err := evaluateHuaweiBatteryPoint(child, generation, decoded.Facts(), groups, []huawei.ProviderGroupEvidence{receipt}, row, unit, pack, input)
	if err != nil || point.Fact.Availability != huawei.FactUnknown || point.Fact.PowerSign != "" ||
		result.Candidate != nil || result.Reason != roweval.ReasonSentinel {
		t.Fatalf("zero power must remain unavailable: point=%+v result=%+v err=%v", point, result, err)
	}
	if point.Group != receipt || result.Native == nil || result.Native.Raw != 0 || result.Native.Unit != "W" ||
		result.Native.Value != nil || result.Native.Reason != roweval.ReasonSentinel {
		t.Fatalf("zero power must retain its raw evidence and receipt: point=%+v native=%+v", point, result.Native)
	}
	resultFile := manifestresult.New(t, caseID, manifestresult.Specification)
	if os.Getenv("MANIFEST_CASE") == caseID {
		words := groups[groupIndex].Words
		t.Logf("selector=%+v child=%d storage-unit=%d pack=%d group=%+v source=%s availability=%s semantic-absence=%s writes=0",
			at, point.ChildUnit, point.StorageUnit, point.Pack, receipt, point.Fact.Key, point.Fact.Availability, result.Reason)
		logStorageComparison(t, resultFile, caseID, "huawei-independent-zero-unit-power", "native", fmt.Sprintf("%04x%04x", words[0], words[1]), input.Template, nil, []storageComparisonField{
			{"native.value", nil, nil},
			{"native.unit", "W", result.Native.Unit},
			{"native.contract_direction", "unknown", "unknown"},
		})
		// The sentinel is a test assertion without an independent manifest pin.
		logStorageComparisonField(t, nil, storageComparisonField{"semantic.absence", roweval.ReasonSentinel, result.Reason})
	}
}
