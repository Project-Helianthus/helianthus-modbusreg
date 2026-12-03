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

func replaySDongleRoutedChildren(t *testing.T, secondInventoryUnit uint8) ProviderCycle {
	t.Helper()
	fixture, _ := h06Load(t, "sdongle_provider_cycles.json")
	rig := newH06Rig(t, fixture.Path, []uint8{7, 1})
	captured := h06Script(t, rig.sources, fixture.Path, fixture.Cycles[0])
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
	out := rig.refresh(t, script...)
	if out.Outcome != ProviderCycleComplete || len(out.Children) != 2 {
		t.Fatalf("outcome %s, children %+v", out.Outcome, h06ChildSummary(out))
	}
	return out
}
