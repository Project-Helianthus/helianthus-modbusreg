package storage

import (
	"encoding/binary"
	"reflect"
	"slices"
	"testing"
	"time"

	wire "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-modbusreg/huawei"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/roweval"
)

func TestHuaweiOperatingStatePublishesAddressedPack(t *testing.T) {
	const child, generation, cycle = 3, 7, 4
	const element = "storage.status.operating"
	profiles, err := huawei.CatalogMonitoringProfiles()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, card, subject, state, symbol string
		offset, groupCount, word           uint16
		unit                               int
		retained                           bool
		wantReason                         roweval.Reason
	}{
		{"system-running", "LB-C00", "resource:synthetic-system-pack", "running", element + ".active", 37762, 5, 0x0002, 0, false, ""},
		{"unit-two-running", "LB-C00", "resource:synthetic-unit-2", "running", element + ".active", 37741, 1, 0x0002, 2, false, ""},
		{"unit-one-idle", "LB-C00", "resource:synthetic-unit-1", "idle", element + ".idle", 37000, 5, 0x0001, 1, false, ""},
		{"unit-one-standby", "MA-V200", "resource:synthetic-unit-1", "standby", element + ".standby", 37000, 5, 0x0001, 1, false, ""},
		{"retained-running", "LB-C00", "resource:synthetic-unit-2", "running", "", 37741, 1, 0x0002, 2, true, roweval.ReasonNoBinding},
		{"unknown-word", "LB-C00", "resource:synthetic-unit-2", "", "", 37741, 1, 0xfffe, 2, false, roweval.ReasonSentinel},
	} {
		t.Run(tc.name, func(t *testing.T) {
			index := slices.IndexFunc(profiles, func(p huawei.CatalogMonitoringProfile) bool { return p.Card() == tc.card })
			if index < 0 {
				t.Fatalf("profile card %s unavailable", tc.card)
			}
			profile := profiles[index]
			at := RegisterSelector{wire.HoldingRegisters, tc.offset, 1}
			row, unit, pack, ok := huaweiBatteryRow(at)
			if !ok || unit != tc.unit || pack != 0 {
				t.Fatalf("selector %+v: unit=%d pack=%d matched=%t", at, unit, pack, ok)
			}
			steps := profile.Plan(child)
			for _, step := range steps {
				if step.Function != 3 || step.UnitID != child {
					t.Fatalf("expected only FC03 on the addressed child, got %+v", step)
				}
			}
			step := huawei.SUN2000ReadStep{Function: 3, UnitID: child, Offset: tc.offset, Quantity: tc.groupCount}
			if !slices.Contains(steps, step) {
				t.Fatalf("profile lacks the expected read %+v", step)
			}
			words := make([]uint16, tc.groupCount)
			words[0] = tc.word
			group := huawei.SUN2000GroupReading{Offset: step.Offset, Quantity: step.Quantity,
				Outcome: huawei.SUN2000GroupAnswered, Cycle: cycle, Words: words, Retained: tc.retained}
			receipt := huawei.ProviderGroupEvidence{Offset: step.Offset, Quantity: step.Quantity, Outcome: group.Outcome,
				Cycle: cycle, ReadAt: time.Unix(0, 150), Generation: generation, Retained: tc.retained}
			decoded, err := profile.Decode(child, []huawei.SUN2000GroupReading{group})
			if err != nil {
				t.Fatal(err)
			}
			a := storageInput(at, "pack", tc.subject)
			a.Template = candidate(a.Template.FreshnessPolicy.PolicyID, "150", binary.BigEndian.AppendUint16(nil, tc.word))
			point, result, err := evaluateHuaweiBatteryPoint(child, generation, decoded.Facts(), decoded.Groups(),
				[]huawei.ProviderGroupEvidence{receipt}, row, unit, pack, a)
			if err != nil || point.ChildUnit != child || point.IdentifiedGeneration != generation ||
				point.StorageUnit != tc.unit || point.Pack != 0 || point.Fact.State != tc.state ||
				result.Reason != tc.wantReason {
				t.Fatalf("point=%+v evaluation=%+v error=%v", point, result, err)
			}
			if result.Native == nil || result.Native.Unit != "none" {
				t.Fatalf("native state unit must be none: %+v", result.Native)
			}
			if tc.wantReason == roweval.ReasonSentinel {
				if point.Fact.Availability != huawei.FactUnknown || result.Candidate != nil {
					t.Fatalf("unknown word produced a current value: point=%+v evaluation=%+v", point, result)
				}
				return
			}
			if point.Group != receipt || result.Native == nil || result.Native.Raw != uint64(tc.word) ||
				point.Fact.Cycle != cycle || point.Fact.Retained != tc.retained || point.Fact.Grade != huawei.GradeHypothesis {
				t.Fatalf("native word or receipt lost: point=%+v evaluation=%+v", point, result)
			}
			if tc.retained {
				if result.Candidate != nil {
					t.Fatalf("retained word produced a current candidate: %+v", result.Candidate)
				}
				return
			}
			wantKey := semreg.FactKey{PackID: "helianthus.pack.storage", PackVersion: "1.1.0", FactID: element,
				Dimensions: []semreg.Dimension{{ID: "storage.dimension.pack", Value: semreg.Value{Kind: semreg.ValueText, Text: &tc.subject}}}}
			wantValue := semreg.Value{Kind: semreg.ValueSymbol,
				Symbol: &semreg.Symbol{Namespace: element, Token: tc.symbol, Known: true}}
			wantCandidate := a.Template
			wantCandidate.Key, wantCandidate.Value = wantKey, &wantValue
			if !reflect.DeepEqual(result.Candidate, &wantCandidate) {
				t.Fatalf("candidate=%+v, want key=%+v value=%+v", result.Candidate, wantKey, *wantValue.Symbol)
			}
			binding := storageBinding(point.Fact.Key, point.Fact.Key, huaweiOperatingBinding(point.Fact), a.Template.FreshnessPolicy.PolicyID)
			if binding.Write != nil {
				t.Fatalf("operating state has a write operation: %+v", binding.Write)
			}
		})
	}
}
