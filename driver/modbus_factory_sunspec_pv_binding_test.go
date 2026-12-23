package driver

import (
	"slices"
	"testing"

	"github.com/Project-Helianthus/helianthus-modbusreg/sunspec"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
	semgraph "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/graph"
)

func TestSunSpecBindingGenerationReplacement(t *testing.T) {
	first := sunSpecBindingBatch("1", "0")
	second := sunSpecBindingBatch("2", "1")
	catalog, err := semgraph.Embedded()
	if err != nil {
		t.Fatal(err)
	}
	kernel, err := semreg.NewGraphPublicationKernel(first.AssetID, catalog)
	if err != nil {
		t.Fatal(err)
	}

	resources := []semreg.ResourceID{"inverter:east", "inverter:west"}
	graph := tcpPublicationGraph{sunSpecRevision: sunspec.ModelsRevisionV1, family: "pv", profile: "sunspec.inverter.monitoring"}
	for _, id := range resources {
		graph.nodes = append(graph.nodes, tcpPublicationNode{
			Key: semdriver.NodeKey{Kind: "resource.inverter", Anchor: semdriver.AnchorKey{Slot: string(id)}},
			Ref: semdriver.NodeRef{ID: id},
		})
	}
	evidence := sunSpecEvidence("evidence.sunspec.register_acquisition", "synthetic PV acquisition")
	origin := semreg.OriginRef{Kind: semreg.OriginNativeObservation, SourceID: &first.SourceID, SourceEpochID: &first.SourceEpochID, Evidence: []semreg.EvidenceRef{evidence}}
	graph.fillBatch(&first, first, origin, nil)
	initial := applySunSpecBindingBatch(t, kernel, first)

	currentResources := existingTCPResources(semdriver.SemanticCut{Snapshots: []semreg.Snapshot{initial}})
	graph.fillBatch(&second, second, origin, currentResources)
	second.GenerationFences = []semreg.GenerationFence{{
		SourceID: first.SourceID, SourceEpochID: first.SourceEpochID, DriverGeneration: first.DriverGeneration,
		Reason: "lifecycle.driver_replaced", Evidence: []semreg.EvidenceRef{evidence}, Revision: "1",
	}}
	replaced := applySunSpecBindingBatch(t, kernel, second)
	if len(initial.Bindings) != len(resources) || len(replaced.Bindings) != 2*len(resources) {
		t.Fatalf("binding count after first and second publications = %d and %d", len(initial.Bindings), len(replaced.Bindings))
	}
	for _, id := range resources {
		oldLink := sunSpecBindingLink(t, first, id)
		newLink := sunSpecBindingLink(t, second, id)
		if newLink.BindingID == oldLink.BindingID {
			t.Errorf("resource %s reused fenced binding %s", id, oldLink.BindingID)
		}
		for _, want := range []struct {
			link       semreg.IdentityLink
			generation semreg.Uint64
			state      semreg.BindingState
		}{
			{oldLink, "1", semreg.BindingFenced},
			{newLink, "2", semreg.BindingCurrent},
		} {
			if !slices.ContainsFunc(replaced.Bindings, func(binding semreg.NativeBinding) bool {
				return binding.BindingID == want.link.BindingID && binding.State == want.state &&
					binding.DriverGeneration == want.generation && binding.SourceEpochID == first.SourceEpochID
			}) {
				t.Errorf("resource %s generation %s binding %s is missing or is not %s", id, want.generation, want.link.BindingID, want.state)
			}
		}
	}
	if !slices.EqualFunc(initial.Resources, replaced.Resources, func(a, b semreg.Resource) bool {
		return a.ResourceID == b.ResourceID && a.State == semreg.ResourceCurrent && b.State == semreg.ResourceCurrent
	}) {
		t.Fatal("generation replacement changed the current resource identities")
	}
	t.Log("kernel accepted both generations in one epoch with stable resources, distinct bindings and fenced generation 1 bindings")
}

func TestTCPBindingVariesWithPublicationIdentity(t *testing.T) {
	const resource semreg.ResourceID = "inverter:east"
	graph := tcpPublicationGraph{family: "pv"}
	original := graph.binding("epoch:pv", "1", resource)
	for _, tc := range []struct {
		name string
		id   semreg.NativeBindingID
	}{
		{"namespace", (tcpPublicationGraph{family: "meter"}).binding("epoch:pv", "1", resource)},
		{"source epoch", graph.binding("epoch:next", "1", resource)},
		{"driver generation", graph.binding("epoch:pv", "2", resource)},
		{"resource", graph.binding("epoch:pv", "1", "inverter:west")},
		{"resource incarnation", (tcpPublicationGraph{
			family: "pv", bindingIncarnations: map[semreg.ResourceID]uint64{resource: 1},
		}).binding("epoch:pv", "1", resource)},
	} {
		if tc.id == original {
			t.Errorf("changing %s reused binding %s", tc.name, original)
		}
	}
}

func sunSpecBindingBatch(generation, expected semreg.Uint64) semreg.PublicationBatch {
	return semreg.PublicationBatch{
		Contract: semreg.ContractKernelV1, BatchID: semreg.BatchID("batch:pv:" + generation),
		AssetID: "asset:pv", SourceID: "source:pv", SourceEpochID: "epoch:pv",
		DriverGeneration: generation, Sequence: "1", ExpectedSemanticRevision: expected,
		ObservedAt:    semreg.TimePoint{ClockID: "clock.utc", UnixNanoseconds: "100", UncertaintyNS: "0"},
		SourceUpserts: []semreg.SourceDescriptor{}, SourceRetirements: []semreg.SourceEpochID{},
		BindingUpserts: []semreg.NativeBinding{}, IdentityLinkUpserts: []semreg.IdentityLink{},
		FactUpserts: []semreg.FactCandidate{}, FactWithdrawals: []semreg.CandidateID{},
		ServiceUpserts: []semreg.ServiceInstance{}, ServiceWithdrawals: []semreg.ServiceInstanceID{},
		CapabilityUpserts: []semreg.CapabilityInstance{}, CapabilityWithdrawals: []semreg.CapabilityInstanceID{},
		GenerationFences: []semreg.GenerationFence{},
	}
}

func applySunSpecBindingBatch(t *testing.T, kernel *semreg.PublicationKernel, batch semreg.PublicationBatch) semreg.Snapshot {
	t.Helper()
	digest, err := batch.ComputedDigest()
	if err != nil {
		t.Fatal(err)
	}
	batch.BatchDigest = digest
	monotonic := semreg.MonotonicPoint{ClockEpochID: "clock:pv", Nanoseconds: batch.DriverGeneration}
	snapshot, _, err := kernel.Apply(batch, monotonic)
	if err != nil {
		t.Fatalf("apply generation %s: %v", batch.DriverGeneration, err)
	}
	return snapshot
}

func sunSpecBindingLink(t *testing.T, batch semreg.PublicationBatch, id semreg.ResourceID) semreg.IdentityLink {
	t.Helper()
	for _, link := range batch.IdentityLinkUpserts {
		if link.Resource != nil && *link.Resource == id {
			return link
		}
	}
	t.Fatalf("generation %s has no identity link for %s", batch.DriverGeneration, id)
	return semreg.IdentityLink{}
}
