package driver

import (
	"slices"
	"strconv"
	"strings"

	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
)

const (
	pvDimensionPrefix  = "pv.dimension."
	pvServicePrefix    = "pv.service."
	pvCapabilityPrefix = "pv.capability.read."
)

// publishedPVService is one committed PV service with its read capability.
type publishedPVService struct {
	service    semreg.ServiceInstance
	capability semreg.CapabilityInstance
}

// fillServices adds the service each system, inverter, phase and string fact
// names, with its read capability on the binding of the fact.
func (g tcpPublicationGraph) fillServices(batch *semreg.PublicationBatch, stamp semreg.PublicationBatch, origin semreg.OriginRef) {
	seen := make(map[string]bool)
	for _, fact := range g.facts {
		for _, dimension := range fact.candidate.Key.Dimensions {
			role, ok := strings.CutPrefix(string(dimension.ID), pvDimensionPrefix)
			if !ok || role != "system" && role != "inverter" && role != "phase" && role != "string" {
				continue
			}
			resource := fact.resource
			subject := string(resource) + "." + string(dimension.ID)
			if seen[subject] {
				continue
			}
			seen[subject] = true
			definition := func(prefix string) semreg.DefinitionRef {
				return semreg.DefinitionRef{Pack: semreg.PackRef{ID: fact.candidate.Key.PackID, Version: fact.candidate.Key.PackVersion},
					ID: semreg.DefinitionID(prefix + role), Version: fact.candidate.Key.PackVersion}
			}
			service := semreg.ServiceInstance{
				InstanceID: semreg.ServiceInstanceID("service." + subject), AssetID: stamp.AssetID, Definition: definition(pvServicePrefix),
				BindingID:     g.binding(stamp.SourceEpochID, stamp.DriverGeneration, resource),
				SourceEpochID: stamp.SourceEpochID, DriverGeneration: stamp.DriverGeneration,
				Qualification: semreg.QualificationQualified, Availability: semreg.AvailabilityAvailable, Revision: "1", Resource: &resource,
			}
			batch.ServiceUpserts = append(batch.ServiceUpserts, service)
			batch.CapabilityUpserts = append(batch.CapabilityUpserts, semreg.CapabilityInstance{
				InstanceID: semreg.CapabilityInstanceID("capability." + subject), AssetID: stamp.AssetID, ServiceInstance: service.InstanceID,
				Definition: definition(pvCapabilityPrefix), BindingID: service.BindingID,
				SourceEpochID: stamp.SourceEpochID, DriverGeneration: stamp.DriverGeneration,
				Qualification: semreg.QualificationQualified, Availability: semreg.AvailabilityAvailable,
				Constraints: []semreg.TypedField{}, ActivationEvidence: origin.Evidence, Revision: "1",
			})
		}
	}
	sortServices(batch)
}

func sortServices(batch *semreg.PublicationBatch) {
	slices.SortFunc(batch.ServiceUpserts, func(a, b semreg.ServiceInstance) int {
		return strings.Compare(string(a.InstanceID), string(b.InstanceID))
	})
	slices.SortFunc(batch.CapabilityUpserts, func(a, b semreg.CapabilityInstance) int {
		return strings.Compare(string(a.InstanceID), string(b.InstanceID))
	})
}

// updateServices leaves out each service the session already publishes on the
// same binding and advances the revision of one that moves to another binding.
func (s *endpointPublicationSession) updateServices(batch *semreg.PublicationBatch) {
	unchanged := func(id semreg.ServiceInstanceID, binding semreg.NativeBindingID) bool {
		prior, ok := s.services[id]
		return ok && prior.service.BindingID == binding && prior.service.Availability == semreg.AvailabilityAvailable
	}
	batch.ServiceUpserts = slices.DeleteFunc(batch.ServiceUpserts, func(item semreg.ServiceInstance) bool {
		return unchanged(item.InstanceID, item.BindingID)
	})
	batch.CapabilityUpserts = slices.DeleteFunc(batch.CapabilityUpserts, func(item semreg.CapabilityInstance) bool {
		return unchanged(item.ServiceInstance, item.BindingID)
	})
	for index := range batch.ServiceUpserts {
		if prior, ok := s.services[batch.ServiceUpserts[index].InstanceID]; ok {
			batch.ServiceUpserts[index].Revision = followingRevision(prior.service.Revision)
		}
	}
	for index := range batch.CapabilityUpserts {
		if prior, ok := s.services[batch.CapabilityUpserts[index].ServiceInstance]; ok {
			batch.CapabilityUpserts[index].Revision = followingRevision(prior.capability.Revision)
		}
	}
}

// suspendServices marks the services of each withdrawn child unavailable. A
// child that identifies again publishes under the same service instance, which
// the kernel refuses once the service or its capability is withdrawn. The pack
// admits no unavailable capability, so the service alone carries the loss.
func (s *endpointPublicationSession) suspendServices(batch *semreg.PublicationBatch, withdrawn huaweiPVChildren) {
	for _, child := range withdrawn {
		for _, published := range s.services {
			if _, ok := child.links[published.service.BindingID]; !ok {
				continue
			}
			published.service.Availability = semreg.AvailabilityUnavailable
			published.service.Revision = followingRevision(published.service.Revision)
			batch.ServiceUpserts = append(batch.ServiceUpserts, published.service)
		}
	}
	sortServices(batch)
}

func (s *endpointPublicationSession) rememberServices(batch semreg.PublicationBatch) {
	if s.services == nil {
		s.services = make(map[semreg.ServiceInstanceID]publishedPVService)
	}
	for _, service := range batch.ServiceUpserts {
		published := s.services[service.InstanceID]
		published.service = service
		s.services[service.InstanceID] = published
	}
	for _, capability := range batch.CapabilityUpserts {
		published := s.services[capability.ServiceInstance]
		published.capability = capability
		s.services[capability.ServiceInstance] = published
	}
}

func followingRevision(revision semreg.Uint64) semreg.Uint64 {
	value, _ := strconv.ParseUint(string(revision), 10, 64)
	return semreg.Uint64(strconv.FormatUint(value+1, 10))
}
