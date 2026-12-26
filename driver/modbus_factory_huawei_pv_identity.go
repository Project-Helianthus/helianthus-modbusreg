package driver

import (
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/Project-Helianthus/helianthus-modbusreg/huawei"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
)

type huaweiPVChild struct {
	incarnation uint64
	withdrawn   bool
	inverter    semreg.ResourceID
	withheld    []semreg.ResourceID
	links       map[semreg.NativeBindingID]semreg.IdentityLink
	facts       map[semreg.CandidateID]bool
}

func (c huaweiPVChild) resources() []semreg.ResourceID {
	var out []semreg.ResourceID
	for _, link := range c.links {
		out = append(out, *link.Resource)
	}
	return out
}

type huaweiPVChildren map[uint8]huaweiPVChild

type huaweiPVChildPlan struct {
	committed    huaweiPVChildren
	withdraw     huaweiPVChildren
	units        map[semreg.ResourceID]uint8
	incarnations map[semreg.ResourceID]uint64
	withheld     map[semreg.ResourceID]bool
	inverters    map[uint8]semreg.ResourceID
}

func planHuaweiPVChildren(previous huaweiPVChildren, cycle huawei.ProviderCycle, units map[semreg.ResourceID]uint8) huaweiPVChildPlan {
	plan := huaweiPVChildPlan{
		committed: make(huaweiPVChildren), withdraw: make(huaweiPVChildren),
		units: units, incarnations: make(map[semreg.ResourceID]uint64),
		withheld: make(map[semreg.ResourceID]bool), inverters: make(map[uint8]semreg.ResourceID),
	}
	for unit, child := range previous {
		child.links = maps.Clone(child.links)
		child.facts = maps.Clone(child.facts)
		plan.committed[unit] = child
	}
	for _, native := range cycle.Children {
		unit := native.UnitID
		prior, ok := previous[unit]
		switch {
		case cycle.Outcome == huawei.ProviderCycleComplete && native.Evidence == huawei.ProviderEvidenceWithheld &&
			(native.Reason == huawei.ProviderReasonIdentityMismatch || native.Reason == huawei.ProviderReasonNotListed):
			if ok && !prior.withdrawn {
				plan.withdraw[unit] = prior
				plan.committed[unit] = huaweiPVChild{
					incarnation: prior.incarnation + 1, withdrawn: true, inverter: prior.inverter, withheld: prior.resources(),
				}
			}
		case cycle.Outcome == huawei.ProviderCycleComplete && native.Evidence == huawei.ProviderEvidenceCurrent:
			if !ok || prior.withdrawn {
				plan.committed[unit] = huaweiPVChild{incarnation: prior.incarnation}
			}
		}
	}
	for resource, unit := range plan.units {
		child := plan.committed[unit]
		if child.withdrawn {
			plan.withheld[resource] = true
		} else if child.incarnation != 0 {
			plan.incarnations[resource] = child.incarnation
		}
	}
	return plan
}

func (p huaweiPVChildPlan) updateBatch(batch *semreg.PublicationBatch) {
	bindings := make(map[semreg.NativeBindingID]uint8)
	for _, link := range batch.IdentityLinkUpserts {
		if link.Resource == nil {
			continue
		}
		unit := p.units[*link.Resource]
		if unit == 0 {
			continue
		}
		child := p.child(unit)
		child.links[link.BindingID] = link
		p.committed[unit] = child
	}
	for unit, child := range p.committed {
		for id := range child.links {
			bindings[id] = unit
		}
		if id := p.inverters[unit]; id != "" && len(child.links) != 0 {
			child.inverter = id
			p.committed[unit] = child
		}
	}
	for _, candidate := range batch.FactUpserts {
		binding := candidate.BindingID
		if derivation := candidate.Derivation; binding == nil && derivation != nil {
			// A computed value belongs to the child its inputs were read from.
			binding = &derivation.Inputs[0].SourcePaths[0].BindingID
		}
		if binding == nil {
			continue
		}
		if unit := bindings[*binding]; unit != 0 {
			child := p.child(unit)
			child.facts[candidate.CandidateID] = true
			p.committed[unit] = child
		}
	}
	for _, child := range p.withdraw {
		for _, link := range child.links {
			revision, _ := strconv.ParseUint(string(link.Revision), 10, 64)
			link.Revision = semreg.Uint64(strconv.FormatUint(revision+1, 10))
			link.State = semreg.LinkWithdrawn
			batch.IdentityLinkUpserts = append(batch.IdentityLinkUpserts, link)
		}
		for id := range child.facts {
			batch.FactWithdrawals = append(batch.FactWithdrawals, id)
		}
	}
	slices.SortFunc(batch.IdentityLinkUpserts, func(a, b semreg.IdentityLink) int {
		return strings.Compare(string(a.BindingID), string(b.BindingID))
	})
	slices.Sort(batch.FactWithdrawals)
}

func (p huaweiPVChildPlan) child(unit uint8) huaweiPVChild {
	child := p.committed[unit]
	if child.links == nil {
		child.links = make(map[semreg.NativeBindingID]semreg.IdentityLink)
		child.facts = make(map[semreg.CandidateID]bool)
	}
	return child
}

func (s *endpointPublicationSession) commitHuaweiPVChildren(batch semreg.PublicationBatch, plan huaweiPVChildPlan) {
	s.huaweiPVChildren = plan.committed
	for _, id := range batch.FactWithdrawals {
		delete(s.facts, id)
		delete(s.huaweiPVReceipts, id)
	}
	for _, child := range plan.withdraw {
		for id := range child.links {
			delete(s.bindings, id)
		}
	}
}
