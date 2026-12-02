package driver

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/Project-Helianthus/helianthus-modbusreg/driver/limits"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/pv"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/storage"
	"github.com/Project-Helianthus/helianthus-modbusreg/sunspec"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func publishSunSpecPV(ctx context.Context, session semdriver.Session, owner *pv.Publisher, unit uint8, snapshot sunspec.ChainSnapshot, receipt storage.Receipt) (limits.Inverter, error) {
	var inverter limits.Inverter
	stamp, err := session.Prepare(nil)
	if err != nil {
		return inverter, err
	}
	reading := sunSpecPVEvidence("evidence.sunspec.register_acquisition", strings.Join(receipt.Evidence, "\n"))
	template := sunSpecPVTemplate(stamp, reading, receipt)
	publication, err := owner.Publish(pv.Input{SunSpec: []pv.SunSpecUnit{{Unit: unit, Snapshot: snapshot}}, Template: template})
	if err != nil {
		return inverter, err
	}
	if err := owner.Register(session.Native(), publication); err != nil {
		return inverter, err
	}
	if len(publication.Nodes) == 0 {
		return inverter, nil
	}
	cut, err := session.SemanticInput().Capture(ctx, semdriver.Filter{})
	if err != nil {
		return inverter, err
	}
	batch, err := session.Prepare(func(batch *semreg.PublicationBatch) {
		fillSunSpecPVBatch(batch, stamp, publication, template.Origin, existingPVResources(cut))
	})
	if err != nil {
		return inverter, err
	}
	tx, err := session.Publisher().Begin(ctx)
	if err != nil {
		return inverter, err
	}
	if err := owner.StageSunSpec(ctx, tx, batch, publication); err != nil {
		return inverter, errors.Join(err, tx.Abort(ctx))
	}
	if err := tx.Commit(ctx); err != nil {
		return inverter, err
	}
	// The native limits owner requires a single Common segment.
	if len(snapshot.ByModelID(1)) == 1 {
		for _, node := range publication.Nodes {
			if node.Key.Kind == "resource.inverter" {
				inverter = limits.Inverter{Unit: unit, Base: sunSpecBase, Resource: node.Ref.ID, Binding: sunSpecPVBinding(stamp.SourceEpochID, node.Ref.ID)}
				break
			}
		}
	}
	return inverter, nil
}

func sunSpecPVTemplate(stamp semreg.PublicationBatch, reading semreg.EvidenceRef, receipt storage.Receipt) semreg.FactCandidate {
	binding := semreg.NativeBindingID("binding:sunspec-pv:acquisition")
	wall := semreg.TimePoint{ClockID: "wall.utc", UnixNanoseconds: semreg.Int64(strconv.FormatInt(receipt.Wall.UnixNano(), 10)), UncertaintyNS: "0"}
	mono := semreg.MonotonicPoint{ClockEpochID: semreg.ClockEpochID(receipt.ClockEpoch), Nanoseconds: semreg.Uint64(strconv.FormatInt(receipt.Mono.Nanoseconds(), 10))}
	return semreg.FactCandidate{
		Revision: stamp.Sequence, SourceEpochID: &stamp.SourceEpochID, DriverGeneration: &stamp.DriverGeneration, BindingID: &binding,
		Times: semreg.Times{ReceivedAt: wall, ReceiptMonotonic: mono, EvaluatedAt: wall, EvaluateMonotonic: mono},
		Quality: semreg.Quality{Assertion: semreg.AssertionObserved, Qualification: semreg.QualificationQualified, Promotion: semreg.PromotionPromoted,
			Validity: semreg.ValidityGood, Availability: semreg.AvailabilityAvailable, Freshness: semreg.FreshnessFresh},
		Origin: semreg.OriginRef{OriginID: "origin:sunspec-pv:acquisition", Kind: semreg.OriginNativeObservation,
			SourceID: &stamp.SourceID, SourceEpochID: &stamp.SourceEpochID, BindingID: &binding, Evidence: []semreg.EvidenceRef{reading}},
		Evidence: []semreg.EvidenceRef{reading},
	}
}

func fillSunSpecPVBatch(batch *semreg.PublicationBatch, stamp semreg.PublicationBatch, publication pv.Publication, origin semreg.OriginRef, existing map[semreg.ResourceID]bool) {
	source := sunSpecSource(stamp)
	source.ProfileID = "sunspec.inverter.monitoring"
	source.RegistryEvidence = sunSpecPVEvidence("registry.sunspec.inverter.monitoring", string(sunspec.ModelsRevisionV1))
	batch.SourceUpserts = append(batch.SourceUpserts, source)
	for _, node := range publication.Nodes {
		resource := node.Ref.ID
		bound := sunSpecPVBinding(stamp.SourceEpochID, resource)
		native := sunSpecPVEvidence("evidence.sunspec.native_binding", string(resource))
		if !existing[resource] {
			batch.ResourceUpserts = append(batch.ResourceUpserts, sunSpecPVResource(node, origin))
		}
		batch.BindingUpserts = append(batch.BindingUpserts, semreg.NativeBinding{
			BindingID: bound, AssetID: stamp.AssetID, SourceID: stamp.SourceID, SourceEpochID: stamp.SourceEpochID,
			DriverGeneration: stamp.DriverGeneration, NativeResource: native, State: semreg.BindingCurrent, Revision: stamp.Sequence,
		})
		batch.IdentityLinkUpserts = append(batch.IdentityLinkUpserts, semreg.IdentityLink{
			AssetID: stamp.AssetID, BindingID: bound, State: semreg.LinkQualified, Resource: &resource,
			Basis: origin.Evidence, Revision: stamp.Sequence,
		})
	}
	for _, fact := range publication.Facts {
		candidate := fact.Candidate
		bound := sunSpecPVBinding(stamp.SourceEpochID, fact.Node.ID)
		candidate.BindingID, candidate.Origin.BindingID = &bound, &bound
		digest := sha256.Sum256([]byte(string(stamp.SourceEpochID) + "\x00" + string(candidate.CandidateID)))
		candidate.CandidateID = semreg.CandidateID(fmt.Sprintf("candidate:sunspec-pv:%x", digest))
		candidate.Origin.OriginID = semreg.OriginID(fmt.Sprintf("origin:sunspec-pv:%x", digest))
		batch.FactUpserts = append(batch.FactUpserts, candidate)
	}
	slices.SortFunc(batch.ResourceUpserts, func(a, b semreg.Resource) int { return strings.Compare(string(a.ResourceID), string(b.ResourceID)) })
	slices.SortFunc(batch.BindingUpserts, func(a, b semreg.NativeBinding) int { return strings.Compare(string(a.BindingID), string(b.BindingID)) })
	slices.SortFunc(batch.IdentityLinkUpserts, func(a, b semreg.IdentityLink) int { return strings.Compare(string(a.BindingID), string(b.BindingID)) })
	slices.SortFunc(batch.FactUpserts, func(a, b semreg.FactCandidate) int {
		return strings.Compare(string(a.CandidateID), string(b.CandidateID))
	})
}

func sunSpecPVResource(node pv.Node, origin semreg.OriginRef) semreg.Resource {
	anchor := semreg.ResourceAnchor{Class: semreg.AnchorEquipment, Basis: semreg.AnchorNativeSlot, Slot: &node.Key.Anchor.Slot, Evidence: origin.Evidence}
	switch node.Key.Kind {
	case "resource.pv_system":
		anchor.Class = semreg.AnchorFunction
	case "resource.phase", "resource.dc_input":
		anchor.Class, anchor.Parent = semreg.AnchorComponent, &node.Key.Anchor.Parent
	}
	bound := sunSpecPVBinding(*origin.SourceEpochID, node.Ref.ID)
	origin.BindingID = &bound
	origin.OriginID = semreg.OriginID(fmt.Sprintf("origin:sunspec-pv:%x", sha256.Sum256([]byte(node.Ref.ID))))
	return semreg.Resource{ResourceID: node.Ref.ID, Kind: node.Key.Kind, Anchor: anchor, State: semreg.ResourceCurrent, Origin: origin, Revision: "1"}
}

func sunSpecPVBinding(epoch semreg.SourceEpochID, resource semreg.ResourceID) semreg.NativeBindingID {
	return semreg.NativeBindingID(fmt.Sprintf("binding:sunspec-pv:%x", sha256.Sum256([]byte(string(epoch)+"\x00"+string(resource)))))
}

func sunSpecPVEvidence(kind semreg.DefinitionID, value string) semreg.EvidenceRef {
	return semreg.EvidenceRef{Owner: "helianthus-modbusreg", Kind: kind, Contract: "modbus.sunspec/v1", Access: semreg.EvidenceAccessPublic,
		Redaction: semreg.RedactionNone, Digest: semreg.Digest(fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(value))))}
}

func existingPVResources(cut semdriver.SemanticCut) map[semreg.ResourceID]bool {
	existing := map[semreg.ResourceID]bool{}
	for _, snapshot := range cut.Snapshots {
		for _, resource := range snapshot.Resources {
			existing[resource.ResourceID] = resource.State == semreg.ResourceCurrent
		}
	}
	return existing
}
