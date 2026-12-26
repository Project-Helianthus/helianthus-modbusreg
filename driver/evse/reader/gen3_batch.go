package reader

import (
	"sort"
	"strconv"

	"github.com/Project-Helianthus/helianthus-modbusreg/driver/certification"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/internal/receipttime"
	references "github.com/Project-Helianthus/helianthus-modbusreg/driverdata/certification"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func batchEmpty(b semreg.PublicationBatch) bool {
	return len(b.BindingUpserts) == 0 && len(b.IdentityLinkUpserts) == 0 && len(b.FactUpserts) == 0 && len(b.FactWithdrawals) == 0 &&
		len(b.ServiceUpserts) == 0 && len(b.CapabilityUpserts) == 0 && len(b.ResourceUpserts) == 0 && len(b.RelationUpserts) == 0
}

// batch stages the difference between the view and what is published: the
// binding, services and capabilities on the first batch, a candidate for every
// fact that has a value and is new or changed, and a withdrawal for every
// published candidate whose fact is gone, whether the element is now unknown or
// has a disposition. An element without a value is never a candidate: its
// disposition (element, role, reason, receipt) is the separate output, which
// states why the element has no value.
func (r *ChargerReader) batch(view View, at At) (semreg.PublicationBatch, map[semreg.CandidateID]uint64, []Fact, []Disposition) {
	p := r.pub
	b := semreg.PublicationBatch{
		Contract: semreg.ContractKernelV1,
		BatchID:  semreg.BatchID(opaque("batch:tesla-wc3", append(p.scope(), strconv.FormatUint(r.seq+1, 10))...)),
		AssetID:  p.Asset, SourceID: p.Source, SourceEpochID: p.Epoch, DriverGeneration: p.uint64(p.Generation),
		Sequence: p.uint64(r.seq + 1), ExpectedSemanticRevision: p.uint64(r.semantic), ObservedAt: receipttime.At(at.Wall),
		SourceUpserts: []semreg.SourceDescriptor{}, SourceRetirements: []semreg.SourceEpochID{}, BindingUpserts: []semreg.NativeBinding{},
		IdentityLinkUpserts: []semreg.IdentityLink{}, FactUpserts: []semreg.FactCandidate{}, FactWithdrawals: []semreg.CandidateID{},
		ServiceUpserts: []semreg.ServiceInstance{}, ServiceWithdrawals: []semreg.ServiceInstanceID{},
		CapabilityUpserts: []semreg.CapabilityInstance{}, CapabilityWithdrawals: []semreg.CapabilityInstanceID{},
		GenerationFences: []semreg.GenerationFence{},
	}
	if r.seq == 0 {
		binding := p.binding(r.cfg.Version, r.cfg.Node, r.cfg.Endpoint)
		b.BindingUpserts = append(b.BindingUpserts, binding)
		if p.SourceStartedAt.ClockID != "" {
			b.SourceUpserts = append(b.SourceUpserts, p.sourceDescriptor(binding, r.cfg.Version))
		}
		if !r.graph.empty() {
			b.IdentityLinkUpserts = append(b.IdentityLinkUpserts, semreg.IdentityLink{
				AssetID: p.Asset, BindingID: p.bindingID(), State: semreg.LinkQualified, Revision: "1",
				Resource: &p.stationResource, Basis: p.graphOrigin("binding", string(p.stationResource)).Evidence,
			})
			b.ResourceUpserts = append(b.ResourceUpserts, r.graph.resources...)
			b.RelationUpserts = append(b.RelationUpserts, r.graph.relations...)
		}
		services := map[semreg.DefinitionID]semreg.ServiceInstanceID{}
		capabilities := Capabilities(false)
		if r.setting {
			capabilities = append(capabilities, SetAllocated, SetAllocatedWithExpiry, SetSupply)
		}
		for _, c := range capabilities {
			service, ok := services[c.Service]
			if !ok {
				s := p.service(c.Service)
				b.ServiceUpserts = append(b.ServiceUpserts, s)
				service = s.InstanceID
				services[c.Service] = service
			}
			b.CapabilityUpserts = append(b.CapabilityUpserts, p.capability(c, service))
		}
	}
	items := append([]Fact(nil), view.Facts...)
	revisions := map[semreg.CandidateID]uint64{}
	for id, rev := range r.revisions {
		revisions[id] = rev
	}
	_, chargedPublished := r.published[p.candidateID(elementStationCharged, roleStation)]
	_, dischargedPublished := r.published[p.candidateID(elementStationDischarged, roleStation)]
	stationPublished := chargedPublished || dischargedPublished
	present := map[semreg.CandidateID]bool{}
	for _, f := range items {
		if f.Role == roleStation && !stationPublished {
			b.ServiceUpserts = append(b.ServiceUpserts, p.service("evse.service.station"))
			stationPublished = true
		}
		id := p.candidateID(f.Element, f.Role)
		present[id] = true
		if prior, ok := r.published[id]; ok && prior.fact == f {
			continue
		}
		revisions[id]++
		b.FactUpserts = append(b.FactUpserts, p.candidate(f, at, revisions[id]))
	}
	for id := range r.published {
		if !present[id] {
			b.FactWithdrawals = append(b.FactWithdrawals, id)
		}
	}
	sortWithdrawals(b.FactWithdrawals)
	sort.Slice(b.FactUpserts, func(i, j int) bool { return b.FactUpserts[i].CandidateID < b.FactUpserts[j].CandidateID })
	sort.Slice(b.ServiceUpserts, func(i, j int) bool { return b.ServiceUpserts[i].InstanceID < b.ServiceUpserts[j].InstanceID })
	sort.Slice(b.CapabilityUpserts, func(i, j int) bool { return b.CapabilityUpserts[i].InstanceID < b.CapabilityUpserts[j].InstanceID })
	return b, revisions, items, append([]Disposition(nil), view.Dispositions...)
}

// accuracyTargets associates the publication with its configured meter.
// The Gen3 feed has no device-reported meter variant or firmware.
func (r *ChargerReader) accuracyTargets(facts []Fact, at At) []certification.Target {
	for _, fact := range facts {
		template := r.pub.candidate(fact, at, 1)
		if template.Value.Kind != semreg.ValueQuantity {
			continue
		}
		producer := r.session.Native().Root()
		for _, resource := range r.graph.resources {
			if resource.Kind == KindMeter {
				return []certification.Target{{
					Device: references.Query{Driver: "tesla-gen3-evse", Vendor: "Tesla", Flavor: versionToken(r.cfg.Version)},
					Domain: certification.EVSE, Subject: driver.NodeRef{Bridge: producer.Bridge, ID: resource.ResourceID},
					Producer: producer, Template: &template,
				}}
			}
		}
		break
	}
	return nil
}

func sortWithdrawals(ids []semreg.CandidateID) {
	for i := 1; i < len(ids); i++ {
		for j := i; j > 0 && ids[j] < ids[j-1]; j-- {
			ids[j], ids[j-1] = ids[j-1], ids[j]
		}
	}
}
