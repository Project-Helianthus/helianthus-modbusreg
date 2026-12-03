package driver

import (
	"testing"

	"github.com/Project-Helianthus/helianthus-modbusreg/huawei"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
)

func TestHuaweiPVChildIdentityLossWithdrawsOnlyTheAffectedChild(t *testing.T) {
	sibling := huaweiPVChildPublication("binding:sibling", "candidate:sibling", "resource:sibling")
	victim := huaweiPVChildPublication("binding:victim", "candidate:victim", "resource:victim")
	previous := huaweiPVChildren{1: sibling, 2: victim}
	cycle := huawei.ProviderCycle{
		Outcome: huawei.ProviderCycleComplete,
		Children: []huawei.ProviderChildObservation{
			{UnitID: 1, Evidence: huawei.ProviderEvidenceCurrent},
			{UnitID: 2, Evidence: huawei.ProviderEvidenceWithheld, Reason: huawei.ProviderReasonIdentityMismatch},
		},
	}
	plan := planHuaweiPVChildren(previous, cycle, nil)
	batch := &semreg.PublicationBatch{Sequence: "12"}
	plan.updateBatch(batch)
	if len(batch.FactWithdrawals) != 1 || batch.FactWithdrawals[0] != "candidate:victim" {
		t.Fatalf("fact withdrawals = %v", batch.FactWithdrawals)
	}
	if len(batch.IdentityLinkUpserts) != 1 || batch.IdentityLinkUpserts[0].BindingID != "binding:victim" ||
		batch.IdentityLinkUpserts[0].State != semreg.LinkWithdrawn || batch.IdentityLinkUpserts[0].Revision != "2" {
		t.Fatalf("identity withdrawals = %+v", batch.IdentityLinkUpserts)
	}
	if previous[2].withdrawn || plan.committed[1].withdrawn || !plan.committed[2].withdrawn {
		t.Fatal("staging mutated prior state or withdrew the healthy sibling")
	}

	incomplete := planHuaweiPVChildren(plan.committed, huawei.ProviderCycle{Outcome: huawei.ProviderCycleIncomplete}, nil)
	if len(incomplete.withdraw) != 0 || !incomplete.committed[2].withdrawn {
		t.Fatal("incomplete listing changed the committed child identity")
	}

	resource := semreg.ResourceID("resource:victim")
	units := map[semreg.ResourceID]uint8{resource: 2}

	cycle.Children[1] = huawei.ProviderChildObservation{UnitID: 2, Evidence: huawei.ProviderEvidenceStale}
	stale := planHuaweiPVChildren(incomplete.committed, cycle, units)
	if !stale.withheld[resource] {
		t.Fatal("retained observation reopened a withdrawn identity")
	}

	cycle.Children[1].Evidence = huawei.ProviderEvidenceCurrent
	restored := planHuaweiPVChildren(stale.committed, cycle, units)
	replacement := tcpPublicationGraph{protocol: "modbus.huawei", family: "pv", bindingIncarnations: restored.incarnations}
	original := tcpPublicationGraph{protocol: "modbus.huawei", family: "pv"}
	if restored.withheld[resource] || replacement.binding("source-epoch:test", resource) == original.binding("source-epoch:test", resource) {
		t.Fatal("requalification did not allocate a new binding on the same resource")
	}
}

func huaweiPVChildPublication(binding semreg.NativeBindingID, fact semreg.CandidateID, resource semreg.ResourceID) huaweiPVChild {
	return huaweiPVChild{
		links: map[semreg.NativeBindingID]semreg.IdentityLink{
			binding: {BindingID: binding, Resource: &resource, State: semreg.LinkQualified, Revision: "1"},
		},
		facts: map[semreg.CandidateID]bool{fact: true},
	}
}
