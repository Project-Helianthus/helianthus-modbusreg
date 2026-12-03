package huawei

import (
	"bytes"
	"fmt"
	"testing"
)

func TestSDongleQualifiesEachAllowlistedChildWithinTheSharedGuard(t *testing.T) {
	t.Run("both have independent route evidence", func(t *testing.T) {
		out := replaySDongleRoutedChildren(t, 7)
		requireSDongleCurrentChild(t, out.Children[0], 1)
		requireSDongleCurrentChild(t, out.Children[1], 7)
	})
	t.Run("inventory cannot route an uncorroborated child", func(t *testing.T) {
		out := replaySDongleRoutedChildren(t, 9)
		requireSDongleCurrentChild(t, out.Children[0], 1)
		rejected := out.Children[1]
		if rejected.UnitID != 7 || rejected.Evidence != ProviderEvidenceWithheld ||
			rejected.Reason != ProviderReasonIdentityInsuff || len(rejected.Reading.Facts()) != 0 {
			t.Fatalf("uncorroborated child: %+v", rejected)
		}
	})
}

func requireSDongleCurrentChild(t *testing.T, child ProviderChildObservation, unit uint8) {
	t.Helper()
	if child.UnitID != unit || child.Reason != ProviderReasonRead || child.Reading.UnitID() != unit {
		t.Fatalf("routed child %d: %+v", unit, child)
	}
}

func TestSDongleRetriesBusyChildWithinTheSharedGuard(t *testing.T) {
	fixture, _ := h06Load(t, "sdongle_provider_cycles.json")
	rig := newH06Rig(t, fixture.Path, []uint8{1, 7})
	captured := h06Script(t, rig.sources, fixture.Path, fixture.Cycles[0])
	cycle := rig.refresh(t, scriptSDongleRoutedChildren(t, captured, 7, true)...)
	if cycle.Outcome != ProviderCycleComplete || len(cycle.Children) != 2 {
		t.Fatalf("busy child cycle outcome %s, children %+v", cycle.Outcome, h06ChildSummary(cycle))
	}
	requireSDongleCurrentChild(t, cycle.Children[0], 1)
	requireSDongleCurrentChild(t, cycle.Children[1], 7)
	var attempts []ProviderExchangeOutcome
	for _, exchange := range cycle.Exchanges {
		if exchange.UnitID == 7 && exchange.Function == 3 && exchange.Offset == huaweiSUN2000ModelOffset {
			attempts = append(attempts, exchange.Outcome)
		}
	}
	if len(attempts) != 2 || attempts[0] != ProviderExchangeException || attempts[1] != ProviderExchangeAnswered {
		t.Fatalf("busy child model attempts = %v", attempts)
	}
}

func replaySDongleRoutedChildren(t *testing.T, secondInventoryUnit uint8) ProviderCycle {
	t.Helper()
	fixture, _ := h06Load(t, "sdongle_provider_cycles.json")
	rig := newH06Rig(t, fixture.Path, []uint8{7, 1})
	captured := h06Script(t, rig.sources, fixture.Path, fixture.Cycles[0])
	out := rig.refresh(t, scriptSDongleRoutedChildren(t, captured, secondInventoryUnit, false)...)
	if out.Outcome != ProviderCycleComplete || len(out.Children) != 2 {
		t.Fatalf("outcome %s, children %+v", out.Outcome, h06ChildSummary(out))
	}
	return out
}

func scriptSDongleRoutedChildren(t *testing.T, captured []h06Expected, secondInventoryUnit uint8, busy bool) []h06Expected {
	t.Helper()
	var script, acquisition, plant, monitor []h06Expected
	var closing h06Expected
	for _, exchange := range captured {
		switch {
		case closing.function != 0 && exchange.unit == 1:
			monitor = append(monitor, exchange)
		case closing.function != 0:
			plant = append(plant, exchange)
		case exchange.unit == 1:
			acquisition = append(acquisition, exchange)
		case len(acquisition) != 0:
			closing = exchange
		default:
			script = append(script, exchange)
		}
	}
	script = append(script, acquisition...)
	for _, original := range acquisition {
		exchange := original
		exchange.unit = 7
		if busy && exchange.offset == huaweiSUN2000ModelOffset && exchange.function == 3 {
			refused := exchange
			refused.answer = h06Answer{err: h06Exception(3, 6)}
			script = append(script, refused)
		}
		if page := exchange.answer.page; page != nil {
			routed := page.clone()
			for i := range routed.Objects {
				routed.Objects[i].Value = bytes.ReplaceAll(routed.Objects[i].Value, []byte(";5=1;"), fmt.Appendf(nil, ";5=%d;", secondInventoryUnit))
			}
			exchange.answer.page = &routed
		}
		script = append(script, exchange)
	}
	script = append(script, closing)
	script = append(script, plant...)
	script = append(script, monitor...)
	if secondInventoryUnit == 7 {
		for _, exchange := range monitor {
			exchange.unit = 7
			script = append(script, exchange)
		}
	}
	return script
}
