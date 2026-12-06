package huawei

import (
	"slices"
	"strings"
	"testing"
)

func TestSDongleOptionalWindowRefusalsKeepChildCurrent(t *testing.T) {
	fixture, _ := h06Load(t, "sdongle_provider_cycles.json")
	t.Run("optional windows", func(t *testing.T) {
		rig := newH06Rig(t, fixture.Path, []uint8{1})
		first := scriptWithoutPlantReads(t, rig.sources, fixture.Path, fixture.Cycles[0])
		later := scriptWithoutPlantReads(t, rig.sources, fixture.Path, fixture.Cycles[1])
		battery := batteryTestReplies(1, nil, 0)
		meter := dongleMeterReplies()
		for _, windows := range [][]h06Expected{battery, meter} {
			for i := range windows {
				windows[i].answer = h06Answer{err: h06Exception(3, 3)}
			}
		}
		first = append(withSyntheticPlantReads(fixture.Path, first), battery...)
		first = append(first, meter...)
		later = withSyntheticPlantReads(fixture.Path, later)
		for i, script := range [][]h06Expected{first, later, later} {
			cycle := rig.refresh(t, script...)
			child := requireSDongleWindowEvidence(t, cycle, ProviderEvidenceCurrent, ProviderReasonRead)
			for _, window := range later[len(later)-4:] {
				group := batteryTestGroup(t, child, window.offset)
				if group.Outcome != SUN2000GroupAnswered || group.Retained || group.Cycle != cycle.Cycle {
					t.Fatalf("cycle %d: monitoring window %d did not refresh: %+v", cycle.Cycle, window.offset, group)
				}
			}
			requireSDongleOptionalWindowLosses(t, cycle, child, battery, meter, i == 0)
		}
	})
	t.Run("core monitoring window", func(t *testing.T) {
		rig := newH06Rig(t, fixture.Path, []uint8{1})
		script := h06Script(t, rig.sources, fixture.Path, fixture.Cycles[0])
		power := slices.IndexFunc(script, func(read h06Expected) bool {
			return read.unit == 1 && read.offset == 32064 && read.quantity == 32
		})
		if power < 0 {
			t.Fatal("missing core power read in the script")
		}
		script[power].answer = h06Answer{err: h06Exception(3, 3)}
		cycle := rig.refresh(t, script...)
		child := requireSDongleWindowEvidence(t, cycle, ProviderEvidenceStale, ProviderReasonChildException)
		requireSDongleRefusal(t, cycle, batteryTestGroup(t, child, 32064), script[power], true)
	})
}

func requireSDongleWindowEvidence(t *testing.T, cycle ProviderCycle, evidence ProviderEvidenceState, reason ProviderReason) ProviderChildObservation {
	t.Helper()
	if cycle.Outcome != ProviderCycleComplete || len(cycle.Children) != 1 {
		t.Fatalf("cycle %d: outcome %s, children %+v", cycle.Cycle, cycle.Outcome, h06ChildSummary(cycle))
	}
	child := cycle.Children[0]
	if child.UnitID != 1 || child.Evidence != evidence || child.Reason != reason {
		t.Fatalf("cycle %d: child %d = %s/%s, want unit 1 %s/%s", cycle.Cycle, child.UnitID, child.Evidence, child.Reason, evidence, reason)
	}
	return child
}

func requireSDongleOptionalWindowLosses(t *testing.T, cycle ProviderCycle, child ProviderChildObservation, battery, meter []h06Expected, first bool) {
	t.Helper()
	for _, window := range battery {
		requireSDongleRefusal(t, cycle, batteryTestGroup(t, child, window.offset), window, first)
	}
	batteryFacts := 0
	for _, fact := range child.Reading.Facts() {
		if strings.Contains(fact.Key, ".storage.") {
			batteryFacts++
			if fact.Availability != FactUnknown || fact.Grade != GradeUnknown {
				t.Fatalf("cycle %d: refused battery fact was admitted: %+v", cycle.Cycle, fact)
			}
		}
	}
	if batteryFacts == 0 || len(cycle.Meter) != len(meter) {
		t.Fatalf("cycle %d: got %d battery facts and %d meter windows", cycle.Cycle, batteryFacts, len(cycle.Meter))
	}
	for i, group := range cycle.Meter {
		window := meter[i]
		requireSDongleRefusal(t, cycle, group.ProviderGroupEvidence, window, first)
		if group.UnitID != window.unit || len(group.Words) != 0 {
			t.Fatalf("cycle %d: unexpected refused meter group: %+v", cycle.Cycle, group)
		}
		if (window.quantity > 1) != (len(group.Facts) > 0) {
			t.Fatalf("cycle %d: unexpected meter facts for %d: %+v", cycle.Cycle, window.offset, group.Facts)
		}
		for _, fact := range group.Facts {
			if fact.Availability != FactUnknown || fact.Grade != GradeUnknown {
				t.Fatalf("cycle %d: refused meter fact was admitted: %+v", cycle.Cycle, fact)
			}
		}
	}
}

func requireSDongleRefusal(t *testing.T, cycle ProviderCycle, group ProviderGroupEvidence, window h06Expected, first bool) {
	t.Helper()
	wantOutcome := SUN2000GroupNotRead
	if first {
		wantOutcome = SUN2000GroupException
	}
	if group.Offset != window.offset || group.Quantity != window.quantity || !group.Refused || group.Outcome != wantOutcome ||
		(first && group.ExceptionCode != 3) || group.Cycle != 0 {
		t.Fatalf("cycle %d: unexpected refusal evidence for %v: %+v", cycle.Cycle, window, group)
	}
	if !slices.ContainsFunc(cycle.Loss, func(loss ProviderLoss) bool {
		return loss.Kind == ProviderLossRefusedGroup && loss.HasUnit && loss.UnitID == window.unit &&
			loss.Offset == window.offset && loss.Quantity == window.quantity
	}) {
		t.Fatalf("cycle %d: missing refusal loss for %v", cycle.Cycle, window)
	}
}
