package driver

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/Project-Helianthus/helianthus-modbusreg/driver/certification"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/internal/receipttime"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/limits"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/meter"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/pv"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/storage"
	"github.com/Project-Helianthus/helianthus-modbusreg/sunspec"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func publishSunSpecPV(ctx context.Context, session *endpointPublicationSession, owner *pv.Publisher, unit uint8, snapshot sunspec.ChainSnapshot, receipt storage.Receipt, attached ...pv.Attachment) (limits.Inverter, error) {
	var inverter limits.Inverter
	stamp, err := session.Prepare(nil)
	if err != nil {
		return inverter, err
	}
	reading := sunSpecEvidence("evidence.sunspec.register_acquisition", strings.Join(receipt.Evidence, "\n"))
	template := tcpFactTemplate(stamp, reading, receipt)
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
	if err := stageSunSpecPV(ctx, session, owner, stamp, template, publication, attached...); err != nil {
		return inverter, err
	}
	// The native limits owner requires a single Common segment.
	if len(snapshot.ByModelID(1)) == 1 && pv.HasStandardSunSpecPVSource(snapshot) {
		for _, node := range publication.Nodes {
			if node.Key.Kind == "resource.inverter" {
				inverter = limits.Inverter{Unit: unit, Base: sunSpecBase, Resource: node.Ref.ID, Binding: tcpBinding("sunspec-pv", stamp.SourceEpochID, stamp.DriverGeneration, node.Ref.ID)}
				break
			}
		}
	}
	return inverter, nil
}

func stageSunSpecPV(ctx context.Context, session *endpointPublicationSession, owner *pv.Publisher, stamp semreg.PublicationBatch, template semreg.FactCandidate, publication pv.Publication, attached ...pv.Attachment) error {
	if err := owner.Attach(&publication, attached...); err != nil {
		return err
	}
	graph := tcpPublicationGraph{sunSpecRevision: session.sunSpecRevision, family: "pv", profile: "sunspec.inverter.monitoring"}
	for _, node := range publication.Nodes {
		graph.nodes = append(graph.nodes, tcpPublicationNode(node))
	}
	for _, fact := range publication.Facts {
		graph.facts = append(graph.facts, tcpPublicationFact{resource: fact.Node.ID, candidate: fact.Candidate})
	}
	stated := graph.relations(stamp, publication)
	cut, err := session.captureRelations(ctx, stamp.AssetID, stated)
	if err != nil {
		return err
	}
	batch, err := session.Prepare(func(batch *semreg.PublicationBatch) {
		graph.fillBatch(batch, stamp, template.Origin, existingTCPResources(cutOfAsset(cut.SemanticCut, stamp.AssetID)))
		session.updateGraph(batch)
		cut.state(batch, stated)
		if !cut.assetOnly && (cut.scoped == nil || unchangedSince(cut.SemanticCut, batch)) {
			endUnstatedRelations(batch, cut.SemanticCut, stated, nil)
		}
	})
	if err != nil {
		return err
	}
	tx, err := session.Publisher().Begin(ctx)
	if err != nil {
		return err
	}
	if err := certification.StageTakeover(ctx, tx, batch, session.SemanticInput); err != nil {
		return errors.Join(err, tx.Abort(ctx))
	}
	if err := owner.StageSunSpec(ctx, tx, batch, publication); err != nil {
		return errors.Join(err, tx.Abort(ctx))
	}
	if err := ctx.Err(); err != nil {
		return errors.Join(err, tx.Abort(ctx))
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	session.rememberGraph(batch)
	return nil
}

func tcpFactTemplate(stamp semreg.PublicationBatch, reading semreg.EvidenceRef, receipt storage.Receipt) semreg.FactCandidate {
	binding := semreg.NativeBindingID("binding:sunspec:acquisition")
	wall := receipttime.At(receipt.Wall)
	mono := semreg.MonotonicPoint{ClockEpochID: semreg.ClockEpochID(receipt.ClockEpoch), Nanoseconds: semreg.Uint64(strconv.FormatInt(receipt.Mono.Nanoseconds(), 10))}
	return semreg.FactCandidate{
		Revision: stamp.Sequence, SourceEpochID: &stamp.SourceEpochID, DriverGeneration: &stamp.DriverGeneration, BindingID: &binding,
		Times: semreg.Times{ReceivedAt: wall, ReceiptMonotonic: mono, EvaluatedAt: wall, EvaluateMonotonic: mono},
		Quality: semreg.Quality{Assertion: semreg.AssertionObserved, Qualification: semreg.QualificationQualified, Promotion: semreg.PromotionPromoted,
			Validity: semreg.ValidityGood, Availability: semreg.AvailabilityAvailable, Freshness: semreg.FreshnessFresh},
		Origin: semreg.OriginRef{OriginID: "origin:sunspec:acquisition", Kind: semreg.OriginNativeObservation,
			SourceID: &stamp.SourceID, SourceEpochID: &stamp.SourceEpochID, BindingID: &binding, Evidence: []semreg.EvidenceRef{reading}},
		Evidence: []semreg.EvidenceRef{reading},
	}
}

type tcpPublicationGraph struct {
	sunSpecRevision     sunspec.SchemaRevision
	protocol            string
	registry            semreg.EvidenceRef
	family              string
	profile             semreg.DefinitionID
	nodes               []tcpPublicationNode
	facts               []tcpPublicationFact
	bindingIncarnations map[semreg.ResourceID]uint64
}

type tcpPublicationNode struct {
	Key semdriver.NodeKey
	Ref semdriver.NodeRef
}

type tcpPublicationFact struct {
	resource  semreg.ResourceID
	candidate semreg.FactCandidate
}

func (g tcpPublicationGraph) namespace() string {
	if g.protocol == "" {
		return "sunspec-" + g.family
	}
	return g.protocol + "-" + g.family
}

func (g tcpPublicationGraph) fillBatch(batch *semreg.PublicationBatch, stamp semreg.PublicationBatch, origin semreg.OriginRef, existing map[semreg.ResourceID]bool) {
	source := sunSpecSource(stamp, g.sunSpecRevision)
	if g.protocol != "" {
		source.ProtocolID = semreg.DefinitionID(g.protocol)
	}
	source.ProfileID = g.profile
	source.RegistryEvidence = g.registry
	if g.protocol == "" {
		source.RegistryEvidence = sunSpecEvidence(semreg.DefinitionID("registry."+g.profile), string(g.sunSpecRevision))
	}
	batch.SourceUpserts = append(batch.SourceUpserts, source)
	for _, node := range g.nodes {
		resource := node.Ref.ID
		bound := g.binding(stamp.SourceEpochID, stamp.DriverGeneration, resource)
		native := sunSpecEvidence("evidence.modbus.native_binding", string(resource))
		native.Contract = source.RegistryEvidence.Contract
		if !existing[resource] {
			batch.ResourceUpserts = append(batch.ResourceUpserts, tcpResource(g.namespace(), node, origin, stamp.DriverGeneration))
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
	g.fillFacts(batch, stamp)
	g.fillServices(batch, stamp, origin)

	slices.SortFunc(batch.ResourceUpserts, func(a, b semreg.Resource) int { return strings.Compare(string(a.ResourceID), string(b.ResourceID)) })
	slices.SortFunc(batch.BindingUpserts, func(a, b semreg.NativeBinding) int { return strings.Compare(string(a.BindingID), string(b.BindingID)) })
	slices.SortFunc(batch.IdentityLinkUpserts, func(a, b semreg.IdentityLink) int { return strings.Compare(string(a.BindingID), string(b.BindingID)) })
	slices.SortFunc(batch.FactUpserts, func(a, b semreg.FactCandidate) int {
		return strings.Compare(string(a.CandidateID), string(b.CandidateID))
	})
}

func (g tcpPublicationGraph) fillFacts(batch *semreg.PublicationBatch, stamp semreg.PublicationBatch) {
	paths := make(map[semreg.CandidateID]semreg.SourcePathRef, len(g.facts))
	ids := make(map[semreg.CandidateID]semreg.CandidateID, len(g.facts))
	for _, fact := range g.facts {
		id := fact.candidate.CandidateID
		binding := g.binding(stamp.SourceEpochID, stamp.DriverGeneration, fact.resource)
		paths[id] = semreg.SourcePathRef{BindingID: binding, SourceID: stamp.SourceID, SourceEpochID: stamp.SourceEpochID, DriverGeneration: stamp.DriverGeneration}
		key := string(stamp.SourceEpochID) + "\x00" + string(id)
		if incarnation := g.bindingIncarnations[fact.resource]; incarnation != 0 {
			key += "\x00" + strconv.FormatUint(incarnation, 10)
		}
		digest := sha256.Sum256([]byte(key))
		ids[id] = semreg.CandidateID(fmt.Sprintf("candidate:%s:%x", g.namespace(), digest))
	}
	for _, fact := range g.facts {
		candidate := fact.candidate
		bound := paths[candidate.CandidateID].BindingID
		candidate.CandidateID = ids[candidate.CandidateID]
		candidate.Origin.OriginID = semreg.OriginID(strings.Replace(string(candidate.CandidateID), "candidate", "origin", 1))
		if candidate.Derivation == nil {
			candidate.BindingID, candidate.Origin.BindingID = &bound, &bound
		} else {
			derivation := *candidate.Derivation
			derivation.Inputs = slices.Clone(derivation.Inputs)
			for index := range derivation.Inputs {
				input := &derivation.Inputs[index]
				input.SourcePaths = []semreg.SourcePathRef{paths[input.CandidateID]}
				input.CandidateID = ids[input.CandidateID]
			}
			slices.SortFunc(derivation.Inputs, func(a, b semreg.DerivationInput) int {
				return strings.Compare(string(a.CandidateID), string(b.CandidateID))
			})
			candidate.Derivation = &derivation
		}
		batch.FactUpserts = append(batch.FactUpserts, candidate)
	}
}

func tcpResource(namespace string, node tcpPublicationNode, origin semreg.OriginRef, generation semreg.Uint64) semreg.Resource {
	anchor := semreg.ResourceAnchor{Class: semreg.AnchorEquipment, Basis: semreg.AnchorNativeSlot, Slot: &node.Key.Anchor.Slot, Evidence: origin.Evidence}
	switch node.Key.Kind {
	case "resource.pv_system", "resource.pv_array", "resource.site", "resource.grid_connection", "resource.load":
		anchor.Class = semreg.AnchorFunction
	case "resource.phase", "resource.line_pair", "resource.dc_input", "resource.pv_string":
		anchor.Class, anchor.Parent = semreg.AnchorComponent, &node.Key.Anchor.Parent
	}
	bound := tcpBinding(namespace, *origin.SourceEpochID, generation, node.Ref.ID)
	origin.BindingID = &bound
	origin.OriginID = semreg.OriginID(fmt.Sprintf("origin:%s:%x", namespace, sha256.Sum256([]byte(node.Ref.ID))))
	switch node.Key.Kind {
	case "resource.site", "resource.grid_connection", "resource.pv_array":
		evidence := sunSpecEvidence("evidence.operator.configuration", string(node.Key.Anchor.Parent)+"\x00"+node.Key.Anchor.Slot)
		origin = semreg.OriginRef{OriginID: origin.OriginID, Kind: semreg.OriginOperator, Evidence: []semreg.EvidenceRef{evidence}}
		anchor.Basis, anchor.Evidence = semreg.AnchorOperatorSlot, origin.Evidence
	}
	return semreg.Resource{ResourceID: node.Ref.ID, Kind: node.Key.Kind, Anchor: anchor, State: semreg.ResourceCurrent, Origin: origin, Revision: "1"}
}

func (g tcpPublicationGraph) binding(epoch semreg.SourceEpochID, generation semreg.Uint64, resource semreg.ResourceID) semreg.NativeBindingID {
	if incarnation := g.bindingIncarnations[resource]; incarnation != 0 {
		resource = semreg.ResourceID(string(resource) + "#" + strconv.FormatUint(incarnation, 10))
	}
	return tcpBinding(g.namespace(), epoch, generation, resource)
}

func tcpBinding(namespace string, epoch semreg.SourceEpochID, generation semreg.Uint64, resource semreg.ResourceID) semreg.NativeBindingID {
	key := string(epoch) + "\x00" + string(generation) + "\x00" + string(resource)
	return semreg.NativeBindingID(fmt.Sprintf("binding:%s:%x", namespace, sha256.Sum256([]byte(key))))
}

func sunSpecEvidence(kind semreg.DefinitionID, value string) semreg.EvidenceRef {
	return semreg.EvidenceRef{Owner: "helianthus-modbusreg", Kind: kind, Contract: "modbus.sunspec/v1", Access: semreg.EvidenceAccessPublic,
		Redaction: semreg.RedactionNone, Digest: semreg.Digest(fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(value))))}
}

func existingTCPResources(cut semdriver.SemanticCut) map[semreg.ResourceID]bool {
	existing := map[semreg.ResourceID]bool{}
	for _, snapshot := range cut.Snapshots {
		for _, resource := range snapshot.Resources {
			existing[resource.ResourceID] = resource.State == semreg.ResourceCurrent
		}
	}
	return existing
}

// updateGraph reuses graph bindings and advances each existing observation
// by its own revision. Other publishers may commit between two observations.
func (s *endpointPublicationSession) updateGraph(batch *semreg.PublicationBatch) {
	batch.BindingUpserts = slices.DeleteFunc(batch.BindingUpserts, func(item semreg.NativeBinding) bool {
		return s.bindings[item.BindingID]
	})
	batch.IdentityLinkUpserts = slices.DeleteFunc(batch.IdentityLinkUpserts, func(item semreg.IdentityLink) bool {
		return s.bindings[item.BindingID]
	})
	s.updateServices(batch)
	revisions := make(map[semreg.CandidateID]semreg.Uint64, len(batch.FactUpserts))
	for idx := range batch.FactUpserts {
		fact := &batch.FactUpserts[idx]
		if previous, ok := s.facts[fact.CandidateID]; ok {
			revision, _ := strconv.ParseUint(string(previous), 10, 64)
			fact.Revision = semreg.Uint64(strconv.FormatUint(revision+1, 10))
		}
		revisions[fact.CandidateID] = fact.Revision
	}
	for idx := range batch.FactUpserts {
		if derivation := batch.FactUpserts[idx].Derivation; derivation != nil {
			for input := range derivation.Inputs {
				source := &derivation.Inputs[input]
				if revision, ok := revisions[source.CandidateID]; ok {
					source.CandidateRevision = revision
				}
			}
		}
	}
}

func (s *endpointPublicationSession) rememberGraph(batch semreg.PublicationBatch) {
	if s.bindings == nil {
		s.bindings = make(map[semreg.NativeBindingID]bool)
		s.facts = make(map[semreg.CandidateID]semreg.Uint64)
	}
	for _, binding := range batch.BindingUpserts {
		s.bindings[binding.BindingID] = true
	}
	for _, fact := range batch.FactUpserts {
		s.facts[fact.CandidateID] = fact.Revision
	}
	s.rememberServices(batch)
}

func pvAttachments(stored []storage.Attachment) []pv.Attachment {
	out := make([]pv.Attachment, len(stored))
	for index, attachment := range stored {
		out[index] = pv.Attachment(attachment)
	}
	return out
}

func (g tcpPublicationGraph) relations(stamp semreg.PublicationBatch, publication pv.Publication) []semreg.RelationInstance {
	binding := func(resource semreg.ResourceID) semreg.NativeBindingID {
		return g.binding(stamp.SourceEpochID, stamp.DriverGeneration, resource)
	}
	out := append(publication.Relations(stamp.SourceID, stamp.SourceEpochID, binding),
		publication.TopologyRelations(stamp.SourceID, stamp.SourceEpochID, binding)...)
	slices.SortFunc(out, func(a, b semreg.RelationInstance) int { return compareRelationKeys(relationKey(a), relationKey(b)) })
	return out
}

func relationKey(relation semreg.RelationInstance) semreg.RelationKey {
	return semreg.RelationKey{Definition: relation.Definition, From: relation.From, To: relation.To}
}

type relationCapture struct {
	semdriver.SemanticCut
	scoped              *semdriver.RelationRead
	assetOnly           bool
	coverageUnavailable bool
}

// captureRelations falls back to one asset for resources and to the committed
// records at the proposed relation ends for assignments across the host.
func (s *endpointPublicationSession) captureRelations(ctx context.Context, asset semreg.AssetID, stated []semreg.RelationInstance) (relationCapture, error) {
	input := s.SemanticInput()
	cut, err := input.Capture(ctx, semdriver.Filter{})
	if err != nil && semreg.ErrorIdentifier(err) != semreg.BoundsExceeded {
		return relationCapture{SemanticCut: cut}, err
	}
	if err == nil && len(cut.Ref.NotIncluded) == 0 {
		return relationCapture{SemanticCut: cut}, nil
	}
	local, err := input.Capture(ctx, semdriver.Filter{Assets: []semreg.AssetID{asset}})
	if err != nil {
		return relationCapture{}, err
	}
	reader, ok := input.(semdriver.RelationSemanticInput)
	if !ok {
		return relationCapture{SemanticCut: local, assetOnly: true}, nil
	}
	if len(stated) == 0 {
		return relationCapture{SemanticCut: local}, nil
	}
	read, err := reader.ReadRelations(ctx, relationQuery(stated))
	if semreg.ErrorIdentifier(err) == semreg.RevisionConflict {
		if err := ctx.Err(); err != nil {
			return relationCapture{}, err
		}
		// ReadRelations reports a revision conflict when recovery leaves
		// committed ownership incomplete. The local resources can still be used.
		return relationCapture{SemanticCut: local, assetOnly: true, coverageUnavailable: true}, nil
	}
	if err != nil {
		return relationCapture{}, err
	}
	return relationCapture{SemanticCut: local, scoped: &read}, nil
}

func relationQuery(stated []semreg.RelationInstance) semdriver.RelationQuery {
	var query semdriver.RelationQuery
	seen := make(map[semreg.RelationAbsenceKey]bool)
	add := func(definition semreg.ElementRef, resource semreg.ResourceID, side semreg.AbsenceSide) {
		end := semreg.RelationAbsenceKey{Definition: definition, Resource: resource, Side: side}
		if !seen[end] {
			query.Ends = append(query.Ends, end)
			seen[end] = true
		}
	}
	packRelation := func(pack, id semreg.DefinitionID) semreg.ElementRef {
		return semreg.PackElement(semreg.DefinitionRef{Pack: semreg.PackRef{ID: pack, Version: "1.0.0"}, ID: id, Version: "1.0.0"})
	}
	for _, relation := range stated {
		add(relation.Definition, relation.From, semreg.AbsenceFrom)
		add(relation.Definition, relation.To, semreg.AbsenceTo)
		switch relation.Definition.ID {
		case "pv.relation.inverter_phase":
			add(packRelation("helianthus.pack.infrastructure", "infrastructure.relation.circuit_phase"), relation.To, semreg.AbsenceTo)
			add(packRelation("helianthus.pack.evse", "evse.relation.connector_phase"), relation.To, semreg.AbsenceTo)
		case "pv.relation.inverter_string":
			add(packRelation("helianthus.pack.pv", "pv.relation.array_string"), relation.To, semreg.AbsenceTo)
		}
	}
	return query
}

// Publisher refuses a batch that withdraws relations when its asset has changed
// since the batch was prepared. A withdrawal names its relation by the key
// alone, and the host stamps the batch with the revision it finds at the stage,
// so the batch could otherwise end a record that has replaced the known one.
func (s *endpointPublicationSession) Publisher() semdriver.Publisher {
	return relationPublisher{Publisher: s.Session.Publisher(), session: s.Session}
}

type relationPublisher struct {
	semdriver.Publisher
	session semdriver.Session
}

func (p relationPublisher) Begin(ctx context.Context) (semdriver.PublicationTransaction, error) {
	tx, err := p.Publisher.Begin(ctx)
	if err != nil {
		return nil, err
	}
	return &relationTransaction{PublicationTransaction: tx, session: p.session}, nil
}

type relationTransaction struct {
	semdriver.PublicationTransaction
	session semdriver.Session
	// prepared is the asset revision of a staged batch that withdraws relations.
	prepared *semreg.Uint64
}

func (t *relationTransaction) Stage(batch semreg.PublicationBatch) error {
	if len(batch.RelationWithdrawals) != 0 {
		t.prepared = &batch.ExpectedSemanticRevision
	}
	return t.PublicationTransaction.Stage(batch)
}

func (t *relationTransaction) Commit(ctx context.Context) error {
	if t.prepared != nil {
		current, err := t.session.Prepare(nil)
		if err == nil && current.ExpectedSemanticRevision != *t.prepared {
			err = &semreg.Error{ID: semreg.RevisionConflict, Detail: "relation withdrawal of a changed asset"}
		}
		if err != nil {
			return errors.Join(err, t.Abort(ctx))
		}
	}
	return t.PublicationTransaction.Commit(ctx)
}

// RetireOwnedDeclaredCandidate passes a certification retirement to the host.
func (t *relationTransaction) RetireOwnedDeclaredCandidate(key semreg.FactKey, id semreg.CandidateID) error {
	retirer, ok := t.PublicationTransaction.(interface {
		RetireOwnedDeclaredCandidate(semreg.FactKey, semreg.CandidateID) error
	})
	if !ok {
		return fmt.Errorf("candidate retirement is unavailable on %T", t.PublicationTransaction)
	}
	return retirer.RetireOwnedDeclaredCandidate(key, id)
}

// stateRelations adds each stated relation the graph does not hold. A gate rule
// of an earlier epoch of the same source ends with its binding, which can be in
// the batch that binds the inverter again, so it is stated anew. A held operator
// relation has no epoch and is kept, and so is the relation of another source,
// which that source alone may replace. A relation with a held absence at one of
// its ends is left out, because the graph refuses a batch that states both. So is
// a relation whose far end is already joined to another resource, because the
// graph then marks both relations as a conflict. When an operator joined it
// there, the publication also ends the gate rule that it holds itself for the
// stated relation, unless the asset has changed since the cut. It ends no other
// relation.
func stateRelations(batch *semreg.PublicationBatch, cut semdriver.SemanticCut, stated []semreg.RelationInstance) {
	relationCapture{SemanticCut: cut}.state(batch, stated)
}

// A local capture can witness an existing assignment. It cannot rule out a
// relation or absence elsewhere, so it only carries forward a held qualified
// assignment when the driver's earlier epoch is being replaced.
func (c relationCapture) state(batch *semreg.PublicationBatch, stated []semreg.RelationInstance) {
	if c.coverageUnavailable {
		return
	}
	observed := c.SemanticCut
	if c.scoped != nil {
		var records semreg.Snapshot
		for _, row := range c.scoped.Relations {
			records.Relations = append(records.Relations, row.Relation)
		}
		for _, row := range c.scoped.Absences {
			records.RelationAbsences = append(records.RelationAbsences, row.Absence)
		}
		observed = semdriver.SemanticCut{Snapshots: []semreg.Snapshot{records}}
	}
	held := heldRelations(observed)
	local := heldRelations(cutOfAsset(c.SemanticCut, batch.AssetID))
	for _, relation := range stated {
		if excludedByAbsence(observed, relation) {
			continue
		}
		key := relationKey(relation)
		former, ok := held[key]
		if joined, byOperator := joinedElsewhere(observed, relation); joined {
			own := local[key]
			if !c.assetOnly && byOperator && own.BasisClass == semreg.RelationGateRule &&
				ofTheSameEpoch(own.Origin, relation.Origin) && unchangedSince(c.SemanticCut, batch) {
				batch.RelationWithdrawals = append(batch.RelationWithdrawals, key)
			}
			continue
		}
		if c.assetOnly && (!ok || former.State != semreg.LinkQualified) {
			continue
		}
		if !ok || ofAnEarlierEpoch(former.Origin, relation.Origin) {
			batch.RelationUpserts = append(batch.RelationUpserts, relation)
		}
	}
}

// unchangedSince reports whether the asset of the batch still has the revision
// that the cut holds.
func unchangedSince(cut semdriver.SemanticCut, batch *semreg.PublicationBatch) bool {
	return slices.ContainsFunc(cut.Snapshots, func(snapshot semreg.Snapshot) bool {
		return snapshot.AssetID == batch.AssetID && snapshot.Revisions.Semantic == batch.ExpectedSemanticRevision
	})
}

// updateRelations states the relations of a publication. It also withdraws the
// relations of a withdrawn inverter or meter, and the array or grid-connection
// relation of a newly bound inverter or meter that the configuration no longer
// states. It withdraws no relation of another asset in the cut.
func updateRelations(batch *semreg.PublicationBatch, cut semdriver.SemanticCut, stated []semreg.RelationInstance, withdrawn map[semreg.ResourceID]bool) {
	stateRelations(batch, cut, stated)
	endUnstatedRelations(batch, cut, stated, withdrawn)
}

func endUnstatedRelations(batch *semreg.PublicationBatch, cut semdriver.SemanticCut, stated []semreg.RelationInstance, withdrawn map[semreg.ResourceID]bool) {
	bound := make(map[semreg.ResourceID]bool)
	for _, link := range batch.IdentityLinkUpserts {
		if link.Resource != nil && link.State == semreg.LinkQualified {
			bound[*link.Resource] = true
		}
	}
	current := make(map[semreg.RelationKey]bool)
	for _, relation := range stated {
		current[relationKey(relation)] = true
	}
	for key := range heldRelations(cutOfAsset(cut, batch.AssetID)) {
		if current[key] {
			continue
		}
		var ended bool
		switch key.Definition.ID {
		case "pv.relation.inverter_array":
			ended = bound[key.From] || withdrawn[key.From]
		case "relation.storage_coupling", "pv.relation.inverter_input", "pv.relation.inverter_string", "pv.relation.inverter_phase":
			ended = withdrawn[key.From]
		case "pv.relation.system_inverter":
			ended = withdrawn[key.To]
		case "infrastructure.relation.grid_connection_meter":
			ended = bound[key.To] || withdrawn[key.To]
		}
		if ended {
			batch.RelationWithdrawals = append(batch.RelationWithdrawals, key)
		}
	}
	sortRelationKeys(batch.RelationWithdrawals)
}

// updateMeterRelations states the relations of a meter publication. Each such
// publication states every configured site relation, so one that binds a
// resource for the first time also withdraws a site relation it does not state.
func updateMeterRelations(batch *semreg.PublicationBatch, cut semdriver.SemanticCut, stated []semreg.RelationInstance) {
	updateRelations(batch, cut, stated, nil)
	if len(batch.IdentityLinkUpserts) == 0 {
		return
	}
	for key := range heldRelations(cut) {
		if key.Definition.ID == "infrastructure.relation.site_grid_connection" &&
			!slices.ContainsFunc(stated, func(relation semreg.RelationInstance) bool { return relationKey(relation) == key }) {
			batch.RelationWithdrawals = append(batch.RelationWithdrawals, key)
		}
	}
	sortRelationKeys(batch.RelationWithdrawals)
}

// endUnconfiguredMeterRelations withdraws each grid-connection meter relation
// that the configuration no longer names. Such a meter may never be bound again,
// so the publication of any meter ends it.
func endUnconfiguredMeterRelations(batch *semreg.PublicationBatch, cut semdriver.SemanticCut, owner *meter.Publisher) {
	for _, snapshot := range cut.Snapshots {
		resources := make(map[semreg.ResourceID]semreg.Resource, len(snapshot.Resources))
		for _, resource := range snapshot.Resources {
			resources[resource.ResourceID] = resource
		}
		slot := func(id semreg.ResourceID) string {
			if value := resources[id].Anchor.Slot; value != nil {
				return *value
			}
			return ""
		}
		// The site of a grid connection is the one its site relation names.
		sites := make(map[semreg.ResourceID]string)
		for _, relation := range snapshot.Relations {
			if relation.Definition.ID == "infrastructure.relation.site_grid_connection" {
				sites[relation.To] = slot(relation.From)
			}
		}
		for _, relation := range snapshot.Relations {
			if relation.Definition.ID != "infrastructure.relation.grid_connection_meter" {
				continue
			}
			if !owner.ConfiguresGridMeter(sites[relation.From], slot(relation.From), slot(relation.To)) {
				batch.RelationWithdrawals = append(batch.RelationWithdrawals, relationKey(relation))
			}
		}
	}
	sortRelationKeys(batch.RelationWithdrawals)
	batch.RelationWithdrawals = slices.Compact(batch.RelationWithdrawals)
}

// cutOfAsset is the part of a cut that holds the snapshot of one asset.
func cutOfAsset(cut semdriver.SemanticCut, asset semreg.AssetID) semdriver.SemanticCut {
	cut.Snapshots = slices.DeleteFunc(slices.Clone(cut.Snapshots), func(snapshot semreg.Snapshot) bool { return snapshot.AssetID != asset })
	return cut
}

func heldRelations(cut semdriver.SemanticCut) map[semreg.RelationKey]semreg.RelationInstance {
	held := make(map[semreg.RelationKey]semreg.RelationInstance)
	for _, snapshot := range cut.Snapshots {
		for _, relation := range snapshot.Relations {
			held[relationKey(relation)] = relation
		}
	}
	return held
}

// excludedByAbsence reports whether the graph holds the statement that an end of
// the relation has no relation of its definition. An absence of an earlier epoch
// of the same source ends with its binding and excludes nothing.
func excludedByAbsence(cut semdriver.SemanticCut, relation semreg.RelationInstance) bool {
	for _, snapshot := range cut.Snapshots {
		for _, absence := range snapshot.RelationAbsences {
			atEnd := absence.Side == semreg.AbsenceFrom && absence.Resource == relation.From ||
				absence.Side == semreg.AbsenceTo && absence.Resource == relation.To
			if atEnd && absence.Definition == relation.Definition && !ofAnEarlierEpoch(absence.Origin, relation.Origin) {
				return true
			}
		}
	}
	return false
}

// joinedElsewhere reports whether the graph joins the far end of a PV topology
// relation to another resource by the same definition or by another one that
// excludes it, and whether an operator configured such a relation. The catalog
// admits one PV system for an inverter and one inverter for an input, a string
// or a phase. A relation of an earlier epoch of the same source ends with its
// binding and joins nothing.
func joinedElsewhere(cut semdriver.SemanticCut, relation semreg.RelationInstance) (joined, byOperator bool) {
	switch relation.Definition.ID {
	case "pv.relation.system_inverter", "pv.relation.inverter_input", "pv.relation.inverter_string", "pv.relation.inverter_phase":
	default:
		return false, false
	}
	for _, snapshot := range cut.Snapshots {
		for _, held := range snapshot.Relations {
			if excludesDefinition(held.Definition, relation.Definition) && held.To == relation.To && held.From != relation.From &&
				(held.State == semreg.LinkQualified || held.State == semreg.LinkConflict) && !ofAnEarlierEpoch(held.Origin, relation.Origin) {
				joined = true
				byOperator = byOperator || held.Origin.Kind == semreg.OriginOperator
			}
		}
	}
	return joined, byOperator
}

// excludesDefinition reports whether one resource cannot be the far end of a
// held and of a stated relation from different resources. By the catalog a
// resource is part of one other at most, across all containment definitions.
// The definitions named here are the others that contain a phase or a string.
func excludesDefinition(held, stated semreg.ElementRef) bool {
	switch stated.ID {
	case "pv.relation.inverter_phase":
		return held == stated || held.ID == "infrastructure.relation.circuit_phase" || held.ID == "evse.relation.connector_phase"
	case "pv.relation.inverter_string":
		return held == stated || held.ID == "pv.relation.array_string"
	}
	return held == stated
}

// ofAnEarlierEpoch reports whether a held record is of the source that states a
// relation now and of another epoch of that source. The host gives a held record
// a binding identifier of its own, so the bindings do not compare.
func ofAnEarlierEpoch(former, next semreg.OriginRef) bool {
	return former.SourceID != nil && next.SourceID != nil && *former.SourceID == *next.SourceID &&
		former.SourceEpochID != nil && next.SourceEpochID != nil && *former.SourceEpochID != *next.SourceEpochID
}

// ofTheSameEpoch reports whether a held record is of the source and the epoch
// that state a relation now.
func ofTheSameEpoch(former, next semreg.OriginRef) bool {
	return former.SourceID != nil && next.SourceID != nil && *former.SourceID == *next.SourceID &&
		former.SourceEpochID != nil && next.SourceEpochID != nil && *former.SourceEpochID == *next.SourceEpochID
}

func sortRelationKeys(keys []semreg.RelationKey) { slices.SortFunc(keys, compareRelationKeys) }

func compareRelationKeys(a, b semreg.RelationKey) int {
	return strings.Compare(string(a.Definition.ID)+"\x00"+string(a.From)+"\x00"+string(a.To), string(b.Definition.ID)+"\x00"+string(b.From)+"\x00"+string(b.To))
}
