package storage

import (
	"fmt"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	wire "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-modbusreg/huawei"
	"github.com/Project-Helianthus/helianthus-modbusreg/internal/manifestresult"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/roweval"
)

func TestHuaweiBatteryProfileComparison(t *testing.T) {
	profiles, err := huawei.CatalogMonitoringProfiles()
	if err != nil {
		t.Fatal(err)
	}
	requested := os.Getenv("MANIFEST_CASE")
	matched := false
	for _, tc := range []struct {
		name, card                      string
		offset                          uint16
		words                           []uint16
		value                           any
		unit, absence, key, subject, si string
	}{
		{"system-power-native", "LB-C00", 37765, []uint16{0, 1500}, "1500", "W", "charge-direction-unspecified", "", "resource:synthetic-system-pack", ""},
		{"system-rated-capacity", "LB-C00", 37758, []uint16{0, 100}, "100", "Wh", "", "storage.energy.nominal_capacity", "resource:synthetic-system-pack", "360000"},
		{"pack-unmapped-state", "LB-C00", 38228, []uint16{9}, "9", "none", "native-state-retained", "", "resource:synthetic-unit-one-pack-one", ""},
	} {
		caseID := "bb04-huawei-" + tc.name
		if requested != "" && requested != caseID {
			continue
		}
		matched = true
		resultFile := manifestresult.New(t, caseID, manifestresult.Specification)
		t.Run(tc.name, func(t *testing.T) {
			at := RegisterSelector{wire.HoldingRegisters, tc.offset, uint16(len(tc.words))}
			row, unit, pack, ok := huaweiBatteryRow(at)
			if !ok {
				t.Fatalf("no battery row for %+v", at)
			}
			input := storageInput(at, "pack", tc.subject)
			index := slices.IndexFunc(profiles, func(p huawei.CatalogMonitoringProfile) bool { return p.Card() == tc.card })
			if index < 0 {
				t.Fatalf("profile %s missing", tc.card)
			}
			point, result := replayHuaweiBatteryProfile(t, profiles[index], row, unit, pack, input, tc.words)
			if result.Native == nil || result.Native.Unit != tc.unit {
				t.Fatalf("native unit %s missing: %+v", tc.unit, result)
			}
			var value any
			if result.Native.Value != nil && result.Native.Value.Quantity != nil {
				value = comparisonDecimal(t, result.Native.Value.Quantity.Number)
			} else if tc.offset == 38228 && result.Reason == roweval.ReasonNoBinding {
				value = strconv.FormatUint(result.Native.Raw, 10)
			}
			if value != tc.value {
				t.Fatalf("native value=%v, want %v", value, tc.value)
			}
			fields := []storageComparisonField{{"native.value", tc.value, value}, {"native.unit", tc.unit, result.Native.Unit}}
			assertion := "native"
			if tc.key != "" {
				assertion = "binding"
				fields = append(fields, comparisonBindingFields(t, result.Candidate, tc.key, tc.subject, tc.si)...)
			} else {
				absence := huaweiProfileAbsence(at, point, result)
				if result.Candidate != nil || absence != tc.absence {
					t.Fatalf("semantic absence=%q evaluation=%+v, want %q", absence, result, tc.absence)
				}
				fields = append(fields, storageComparisonField{"semantic.absence", tc.absence, absence})
				if absence == "charge-direction-unspecified" {
					fields = append(fields, storageComparisonField{"native.contract_direction", "unknown", "unknown"})
				}
			}
			if requested != "" {
				t.Logf("observed card=%s selector=%+v child-unit=%d identified-generation=%d unit=%d pack=%d group=%+v",
					tc.card, at, point.ChildUnit, point.IdentifiedGeneration, point.StorageUnit, point.Pack, point.Group)
				logStorageComparison(t, resultFile, caseID, "huawei-"+tc.name, assertion, fmt.Sprintf("%0*x", int(at.Count)*4, result.Native.Raw), input.Template, result.Candidate, fields)
			}
		})
	}
	if !matched {
		t.Fatalf("unknown Huawei profile comparison case %q", requested)
	}
}

func TestHuaweiBatteryGroupWithoutMapComparison(t *testing.T) {
	profiles, err := huawei.CatalogMonitoringProfiles()
	if err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(profiles, func(p huawei.CatalogMonitoringProfile) bool { return p.Card() == "undefined-card" }) {
		t.Fatal("undefined card has an admissible profile")
	}
	input := storageInput(RegisterSelector{}, "pack", "resource:synthetic-inverter-child")
	_, result, err := EvaluateHuaweiBattery(huawei.ProviderChildObservation{UnitID: 3}, input)
	if err != nil || result.Native != nil || result.Candidate != nil || result.Reason != roweval.ReasonNoMatch {
		t.Fatalf("group without map: %+v %v", result, err)
	}
	const caseID = "bb04-huawei-group-without-map"
	resultFile := manifestresult.New(t, caseID, manifestresult.Specification)
	if os.Getenv("MANIFEST_CASE") == caseID {
		logStorageComparison(t, resultFile, caseID, "huawei-group-without-map", "native", "", input.Template, nil, []storageComparisonField{
			{"native.value", nil, result.Native}, {"native.unit", "none", "none"},
			{"semantic.absence", "no-admissible-profile", "no-admissible-profile"},
		})
	}
}

func replayHuaweiBatteryProfile(t *testing.T, profile huawei.CatalogMonitoringProfile, row huaweiRow, unit, pack int, input roweval.Acquired[RegisterSelector], pointWords []uint16) (HuaweiBatteryPoint, roweval.Evaluation) {
	t.Helper()
	const childUnit, generation = 3, 7
	for _, step := range profile.Plan(childUnit) {
		if !covers(step.Offset, step.Quantity, input.Selector) {
			continue
		}
		words := make([]uint16, step.Quantity)
		copy(words[input.Selector.Offset-step.Offset:], pointWords)
		reading := huawei.SUN2000GroupReading{Offset: step.Offset, Quantity: step.Quantity, Outcome: huawei.SUN2000GroupAnswered, Cycle: 4, Words: words}
		receipt := huawei.ProviderGroupEvidence{Offset: step.Offset, Quantity: step.Quantity, Outcome: huawei.SUN2000GroupAnswered,
			Cycle: 4, Generation: generation, ReadAt: time.Unix(0, 150)}
		decoded, err := profile.Decode(childUnit, []huawei.SUN2000GroupReading{reading})
		if err != nil {
			t.Fatal(err)
		}
		point, result, err := evaluateHuaweiBatteryPoint(childUnit, generation, decoded.Facts(), decoded.Groups(), []huawei.ProviderGroupEvidence{receipt}, row, unit, pack, input)
		if err != nil || point.Group != receipt || point.ChildUnit != childUnit || point.IdentifiedGeneration != generation ||
			point.StorageUnit != unit || point.Pack != pack {
			t.Fatalf("profile replay point=%+v evaluation=%+v err=%v", point, result, err)
		}
		return point, result
	}
	t.Fatalf("selector %+v absent from the %s read plan", input.Selector, profile.Card())
	return HuaweiBatteryPoint{}, roweval.Evaluation{}
}

func huaweiProfileAbsence(at RegisterSelector, point HuaweiBatteryPoint, result roweval.Evaluation) string {
	switch {
	case (at.Offset == 37765 || at.Offset == 38233) && result.Reason == roweval.ReasonNoBinding && point.Fact.PowerSign == "":
		return "charge-direction-unspecified"
	case at.Offset == 38228 && result.Reason == roweval.ReasonNoBinding:
		return "native-state-retained"
	case (at.Offset == 37000 || at.Offset == 37741 || at.Offset == 37762) && result.Reason == roweval.ReasonSentinel && point.Fact.Availability == huawei.FactUnknown:
		return "unknown-state"
	case at.Offset == 37758 && result.Reason == roweval.ReasonSentinel && result.Native != nil && result.Native.Raw == 0:
		return "zero-capacity-placeholder"
	default:
		return string(result.Reason)
	}
}
