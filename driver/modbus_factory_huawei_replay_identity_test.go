package driver

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/Project-Helianthus/helianthus-modbusreg/huawei"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func awaitHuaweiReplayPoll(t *testing.T, ctx context.Context, waiting <-chan struct{}) {
	t.Helper()
	select {
	case <-waiting:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func assertHuaweiReplayIdentityTransitions(t *testing.T, ctx context.Context, session semdriver.Session, initial semdriver.SemanticCut,
	startup, timeout huawei.ProviderCycle, trigger chan<- struct{}, injected chan<- huawei.ProviderCycle, waiting <-chan struct{}, ended <-chan huawei.ProviderCycle,
) {
	t.Helper()
	missing := timeout
	missing.Children = slices.Clone(timeout.Children)
	for index := range missing.Children {
		if missing.Children[index].UnitID == 2 {
			missing.Children[index].Evidence = huawei.ProviderEvidenceWithheld
			missing.Children[index].Reason = huawei.ProviderReasonIdentityMismatch
		}
	}
	incomplete := missing
	incomplete.Outcome = huawei.ProviderCycleIncomplete
	incomplete.Children = nil
	steps := []struct {
		name      string
		cycle     huawei.ProviderCycle
		wantFacts int
	}{
		{"definitive identity loss", missing, 0},
		{"incomplete listing", incomplete, 0},
		{"stale identity restoration", timeout, 0},
		{"qualified identity restoration", startup, 20},
	}
	original := huaweiReplayChildLinks(initial)
	if len(original) == 0 {
		t.Fatal("initial Huawei child has no identity links")
	}
	awaitHuaweiReplayPoll(t, ctx, waiting)
	for index, step := range steps {
		step.cycle.Cycle = timeout.Cycle + uint64(index+1)
		injected <- step.cycle
		select {
		case trigger <- struct{}{}:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		select {
		case observed := <-ended:
			if observed.Cycle != step.cycle.Cycle {
				t.Fatalf("%s produced cycle %d; expected %d", step.name, observed.Cycle, step.cycle.Cycle)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		// The next poll starts after the previous cycle has finished publishing.
		awaitHuaweiReplayPoll(t, ctx, waiting)
		cut, err := session.SemanticInput().Capture(ctx, semdriver.Filter{})
		if err != nil {
			t.Fatal(err)
		}
		healthy, victim := huaweiReplayChildFactCounts(cut)
		if healthy != 20 || victim != step.wantFacts {
			t.Fatalf("%s: healthy child=%d, affected child=%d; expected 20 and %d", step.name, healthy, victim, step.wantFacts)
		}
		if err := compareHuaweiReplayChildLinks(original, huaweiReplayChildLinks(cut), step.wantFacts > 0); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		t.Logf("%s: healthy child=%d, affected child=%d", step.name, healthy, victim)
	}
}

func huaweiReplayChildFactCounts(cut semdriver.SemanticCut) (int, int) {
	counts := map[string]int{}
	for _, snapshot := range cut.Snapshots {
		nodes := huaweiReplayNodes(snapshot)
		for _, fact := range snapshot.Facts {
			if len(fact.Candidates) == 0 || len(fact.Key.Dimensions) == 0 || fact.Key.Dimensions[0].Value.Text == nil {
				continue
			}
			subject := semreg.ResourceID(*fact.Key.Dimensions[0].Value.Text)
			counts[huaweiReplayChildSlot(nodes, subject)]++
		}
	}
	return counts["1"], counts["2"]
}

func compareHuaweiReplayChildLinks(original, current map[semreg.NativeBindingID]semreg.IdentityLink, restore bool) error {
	found := make(map[semreg.ResourceID]bool)
	for _, link := range original {
		retired, ok := current[link.BindingID]
		if !ok || retired.State != semreg.LinkWithdrawn || *retired.Resource != *link.Resource {
			return fmt.Errorf("old route still active, missing or linked to another resource: %s", link.BindingID)
		}
		found[*link.Resource] = false
	}
	for id, link := range current {
		if link.State != semreg.LinkQualified {
			continue
		}
		if _, existed := original[id]; existed || !restore {
			return fmt.Errorf("unexpected current link %s", id)
		}
		if _, exists := found[*link.Resource]; !exists {
			return fmt.Errorf("restored link changed resource %s", *link.Resource)
		}
		found[*link.Resource] = true
	}
	if restore {
		for resource, restored := range found {
			if !restored {
				return fmt.Errorf("restored link missing for %s", resource)
			}
		}
	}
	return nil
}

func huaweiReplayChildLinks(cut semdriver.SemanticCut) map[semreg.NativeBindingID]semreg.IdentityLink {
	out := map[semreg.NativeBindingID]semreg.IdentityLink{}
	for _, snapshot := range cut.Snapshots {
		nodes := huaweiReplayNodes(snapshot)
		for _, link := range snapshot.IdentityLinks {
			if link.Resource == nil || !strings.HasPrefix(string(link.BindingID), "binding:modbus.huawei-pv:") {
				continue
			}
			if huaweiReplayChildSlot(nodes, *link.Resource) == "2" {
				out[link.BindingID] = link
			}
		}
	}
	return out
}

func huaweiReplayNodes(snapshot semreg.Snapshot) map[semreg.ResourceID]semreg.Resource {
	nodes := make(map[semreg.ResourceID]semreg.Resource, len(snapshot.Resources))
	for _, node := range snapshot.Resources {
		nodes[node.ResourceID] = node
	}
	return nodes
}

func huaweiReplayChildSlot(nodes map[semreg.ResourceID]semreg.Resource, subject semreg.ResourceID) string {
	node := nodes[subject]
	if node.Anchor.Parent != nil {
		node = nodes[*node.Anchor.Parent]
	}
	if node.Anchor.Slot == nil {
		return ""
	}
	slot := strings.TrimSuffix(*node.Anchor.Slot, "#1")
	return slot[strings.LastIndex(slot, "/")+1:]
}
