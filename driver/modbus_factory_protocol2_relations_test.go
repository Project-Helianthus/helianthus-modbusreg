package driver

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/life"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/tree"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/graph"
)

// protocolIIRelations are the relations of one endpoint: its system groups its
// inverter, which contains the eight PV inputs and the three phases of the
// input table.
func protocolIIRelations() []string {
	out := []string{"pv.relation.system_inverter system > inverter"}
	for input := 1; input <= 8; input++ {
		out = append(out, fmt.Sprintf("pv.relation.inverter_input inverter > input-%d", input))
	}
	for phase := 1; phase <= 3; phase++ {
		out = append(out, fmt.Sprintf("pv.relation.inverter_phase inverter > phase-%d", phase))
	}
	slices.Sort(out)
	return out
}

// graphOf captures one cut and returns the snapshot of the instance in it. A
// consumer's walk of that same cut from the PV system must follow exactly the
// relations of the snapshot.
func (h protocolIIHost) graphOf(t *testing.T, instance semdriver.InstanceKey) semreg.Snapshot {
	t.Helper()
	ctx := managedStepContext(t)
	session := h.starts[instance].session
	stamp, err := session.Prepare(nil)
	if err != nil {
		t.Fatal(err)
	}
	cut, err := session.SemanticInput().Capture(ctx, semdriver.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	own := cutOfAsset(cut, stamp.AssetID).Snapshots
	if len(own) != 1 {
		t.Fatalf("%d snapshots of %s", len(own), instance)
	}
	snapshot := own[0]
	view, err := h.Cut(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = view.Close() }()
	for id, kind := range resourceKinds(snapshot) {
		if kind != "resource.pv_system" {
			continue
		}
		walk, err := view.Traverse(ctx, graph.TraversalRequest{CutID: &cut.Ref.CutID, Entry: graph.EntryPoint{Kind: graph.EntryResource, Resource: id},
			Planes: []graph.PlaneID{graph.PlanePhysical}, Direction: graph.DirectionOutgoing, Depth: 8, PageSize: 256})
		if err != nil {
			t.Fatal(err)
		}
		followed, held := map[semreg.RelationKey]bool{}, map[semreg.RelationKey]bool{}
		for _, relation := range walk.Page.Relations {
			if relation.AssetID != stamp.AssetID || relation.State != semreg.LinkQualified {
				t.Fatalf("the walk of %s follows %+v", instance, relation)
			}
			followed[semreg.RelationKey{Definition: relation.Definition, From: relation.From, To: relation.To}] = true
		}
		for _, relation := range snapshot.Relations {
			held[relationKey(relation)] = true
		}
		if walk.Page.CutID != cut.Ref.CutID || !reflect.DeepEqual(followed, held) {
			t.Fatalf("the walk of %s follows %v, want %v", instance, followed, held)
		}
	}
	return snapshot
}

func startProtocolIIPair(t *testing.T) (protocolIIHost, *serialReplay, *serialReplay) {
	t.Helper()
	east, west := protocolIIPort("east", 325), protocolIIPort("west", 417)
	host := startProtocolIIHost(t, t.TempDir(), map[semdriver.InstanceKey]*serialReplay{"east": east, "west": west},
		protocolIIHostConfig("east", "MID", ""), protocolIIHostConfig("west", "MAX", ""))
	for name, port := range map[semdriver.InstanceKey]*serialReplay{"east": east, "west": west} {
		if err := host.starts[name].err; err != nil {
			t.Fatal(err)
		}
		port.await(t)
		port.await(t) // The first polled cycle waits.
	}
	return host, east, west
}

// assertOwnSubjects checks that each end of each relation is a current resource
// of the snapshot, and that each input and phase in a relation has a value in
// that snapshot.
func assertOwnSubjects(t *testing.T, snapshot semreg.Snapshot) {
	t.Helper()
	kinds, valued := resourceKinds(snapshot), map[semreg.ResourceID]bool{}
	for _, fact := range snapshot.Facts {
		for _, dimension := range fact.Key.Dimensions {
			if dimension.Value.Text != nil && len(fact.Candidates) != 0 {
				valued[semreg.ResourceID(*dimension.Value.Text)] = true
			}
		}
	}
	ends := map[semreg.DefinitionID][2]semreg.DefinitionID{
		"pv.relation.system_inverter": {"resource.pv_system", "resource.inverter"},
		"pv.relation.inverter_input":  {"resource.inverter", "resource.dc_input"},
		"pv.relation.inverter_phase":  {"resource.inverter", "resource.phase"},
	}
	for _, relation := range snapshot.Relations {
		if got := [2]semreg.DefinitionID{kinds[relation.From], kinds[relation.To]}; got != ends[relation.Definition.ID] {
			t.Errorf("%s joins %v", relation.Definition.ID, got)
		}
		if !valued[relation.From] || !valued[relation.To] {
			t.Errorf("%s joins a resource without a value: %s > %s", relation.Definition.ID, relation.From, relation.To)
		}
	}
}

func TestProtocolIIStatesTheRelationsOfEachEndpointOnTheHost(t *testing.T) {
	t.Parallel()
	host, east, _ := startProtocolIIPair(t)
	first, sibling := host.graphOf(t, "east"), host.graphOf(t, "west")
	for name, snapshot := range map[string]semreg.Snapshot{"east": first, "west": sibling} {
		if got := topologyRelations(t, snapshot); !slices.Equal(got, protocolIIRelations()) || len(snapshot.Relations) != len(got) {
			t.Fatalf("%s: relations %v among %d, want %v", name, got, len(snapshot.Relations), protocolIIRelations())
		}
		assertOwnSubjects(t, snapshot)
	}
	for id := range resourceKinds(first) {
		if _, shared := resourceKinds(sibling)[id]; shared {
			t.Fatalf("both endpoints publish %s", id)
		}
	}

	// A second observation refreshes the values and leaves the relations.
	east.set(func() { east.replies = protocolIIReplies(3, 533) })
	east.step(t, "")
	second := host.graphOf(t, "east")
	before, after := candidatesOf(first, "pv.ac.aggregate_active_power"), candidatesOf(second, "pv.ac.aggregate_active_power")
	if len(before) != 1 || len(after) != 1 || !newReceipt(before[0], after[0]) {
		t.Fatalf("second observation %+v, first %+v", after, before)
	}
	if !reflect.DeepEqual(second.Relations, first.Relations) || !slices.Equal(identities(second), identities(first)) {
		t.Fatalf("the second observation changed the relations: %v", topologyRelations(t, second))
	}

	// A failed read and a record that states nothing leave the values to age.
	// Neither adds nor ends a relation.
	for _, outcome := range []string{replayException, replayFault, ""} {
		if outcome == "" {
			east.set(func() { east.replies = protocolIIReplies(2, 649) })
		}
		east.step(t, outcome)
		stale := host.graphOf(t, "east")
		if got := candidatesOf(stale, "pv.ac.aggregate_active_power"); len(got) != 1 || !sameReading(after[0], got[0]) {
			t.Fatalf("outcome %q changed the reading: %+v", outcome, got)
		}
		if !reflect.DeepEqual(stale.Relations, first.Relations) {
			t.Fatalf("outcome %q changed the relations: %v", outcome, topologyRelations(t, stale))
		}
	}
	aged, err := semreg.EvaluateSnapshot(second, laterEvaluation(t, second, 2*time.Minute))
	if err != nil || len(aged.Facts) == 0 {
		t.Fatalf("evaluation: %v, %d values", err, len(aged.Facts))
	}
	for _, fact := range aged.Facts {
		if fact.Freshness != semreg.FreshnessStale {
			t.Fatalf("%s is %s", fact.CandidateID, fact.Freshness)
		}
	}
	if got := host.graphOf(t, "west"); !reflect.DeepEqual(got.Relations, sibling.Relations) {
		t.Fatalf("the cycles of east changed the relations of west: %v", topologyRelations(t, got))
	}
}

// assetOf reads the snapshot of one asset. It walks no path, so it also serves a
// graph in which the PV system of the endpoint has none.
func (h protocolIIHost) assetOf(t *testing.T, instance semdriver.InstanceKey, asset semreg.AssetID) semreg.Snapshot {
	t.Helper()
	cut, err := h.starts[instance].session.SemanticInput().Capture(managedStepContext(t), semdriver.Filter{Assets: []semreg.AssetID{asset}})
	if err != nil || len(cut.Snapshots) != 1 {
		t.Fatalf("capture: %v, %d snapshots", err, len(cut.Snapshots))
	}
	return cut.Snapshots[0]
}

// commitRelations publishes a change of the relations alone through the session
// of a running instance.
func (h protocolIIHost) commitRelations(t *testing.T, instance semdriver.InstanceKey, change func(*semreg.PublicationBatch)) {
	t.Helper()
	ctx, session := managedStepContext(t), h.starts[instance].session
	batch, err := session.Prepare(change)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := session.Publisher().Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Stage(batch); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

// An operator can state the same relation as the driver. The next observations
// publish their values and leave the operator record as it is.
func TestProtocolIIKeepsAnOperatorRelationOfTheSameKey(t *testing.T) {
	t.Parallel()
	host, east, _ := startProtocolIIPair(t)
	first := host.graphOf(t, "east")
	_, key := systemInverterAbsence(t, first)
	configured := heldRelations(semdriver.SemanticCut{Snapshots: []semreg.Snapshot{first}})[key]
	basis := []semreg.EvidenceRef{sunSpecEvidence("evidence.operator.configuration", "one inverter")}
	configured.BasisClass, configured.Basis, configured.Revision = semreg.RelationConfiguration, basis, "1"
	configured.Origin = semreg.OriginRef{OriginID: "origin:operator:one-inverter", Kind: semreg.OriginOperator, Evidence: basis}
	host.commitRelations(t, "east", func(batch *semreg.PublicationBatch) { batch.RelationWithdrawals = []semreg.RelationKey{key} })
	host.commitRelations(t, "east", func(batch *semreg.PublicationBatch) {
		batch.RelationUpserts = []semreg.RelationInstance{configured}
	})
	seeded := host.graphOf(t, "east")
	held, ok := heldRelations(semdriver.SemanticCut{Snapshots: []semreg.Snapshot{seeded}})[key]
	if len(seeded.Relations) != len(first.Relations) || !ok || held.BasisClass != semreg.RelationConfiguration || held.Origin.SourceEpochID != nil {
		t.Fatalf("the operator relation is not held: %+v", seeded.Relations)
	}

	former := candidatesOf(seeded, "pv.ac.aggregate_active_power")
	for _, power := range []int{533, 649} {
		east.set(func() { east.replies = protocolIIReplies(3, power) })
		east.step(t, "")
		next := host.graphOf(t, "east")
		read := candidatesOf(next, "pv.ac.aggregate_active_power")
		if len(former) != 1 || len(read) != 1 || !newReceipt(former[0], read[0]) {
			t.Fatalf("observation %+v after %+v", read, former)
		}
		if !reflect.DeepEqual(next.Relations, seeded.Relations) {
			t.Fatalf("the observation changed the relations: %+v, want %+v", next.Relations, seeded.Relations)
		}
		former = read
	}
}

// An operator can replace the relation of the endpoint while a poll that would
// end it runs. The poll ends only the record that it read, so the operator
// record stays, whether the change comes after its batch is prepared or before.
func TestPublicationKeepsAnOperatorRelationThatReplacedItsOwn(t *testing.T) {
	t.Parallel()
	t.Run("replacement before the revision check", testReplacementBeforeRevisionCheck)
	t.Run("replacement during the delegated commit", testReplacementDuringCommit)
}

func testReplacementBeforeRevisionCheck(t *testing.T) {
	host, _, _ := startProtocolIIPair(t)
	first := host.graphOf(t, "east")
	_, own := systemInverterAbsence(t, first)
	held := heldRelations(semdriver.SemanticCut{Snapshots: []semreg.Snapshot{first}})[own]
	system, elsewhere := operatorSystem(own)
	var change semreg.PublicationBatch
	operator := func(batch *semreg.PublicationBatch) {
		batch.ResourceUpserts, batch.RelationUpserts = change.ResourceUpserts, change.RelationUpserts
	}
	change.ResourceUpserts, change.RelationUpserts = []semreg.Resource{system}, []semreg.RelationInstance{elsewhere}
	host.commitRelations(t, "west", operator)

	ctx, session := managedStepContext(t), &endpointPublicationSession{Session: host.starts["east"].session}
	cut, err := session.captureRelations(ctx, first.AssetID)
	if err != nil {
		t.Fatal(err)
	}
	state := func(batch *semreg.PublicationBatch) { cut.state(batch, []semreg.RelationInstance{held}) }
	early, err := session.Prepare(state)
	if err != nil || !reflect.DeepEqual(early.RelationWithdrawals, []semreg.RelationKey{own}) {
		t.Fatalf("the poll ends %+v: %v", early.RelationWithdrawals, err)
	}
	replacement := elsewhere
	replacement.From, replacement.Revision = own.From, "2"
	change.ResourceUpserts, change.RelationUpserts = nil, []semreg.RelationInstance{replacement}
	host.commitRelations(t, "east", operator)
	seeded := host.assetOf(t, "east", first.AssetID)
	if got := heldRelations(semdriver.SemanticCut{Snapshots: []semreg.Snapshot{seeded}})[own]; got.Origin.Kind != semreg.OriginOperator {
		t.Fatalf("the operator relation is not held: %+v", got)
	}
	stale, err := session.Publisher().Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = stale.Stage(early); err == nil {
		err = stale.Commit(ctx)
	} else if abortErr := stale.Abort(ctx); abortErr != nil {
		t.Fatal(abortErr)
	}
	var refused *semreg.Error
	if !errors.As(err, &refused) || refused.ID != semreg.RevisionConflict {
		t.Fatalf("stale publication = %v, want revision conflict", err)
	}
	if got := host.assetOf(t, "east", first.AssetID); !reflect.DeepEqual(got.Relations, seeded.Relations) {
		t.Fatalf("relations %+v, want %+v", got.Relations, seeded.Relations)
	}
	late, err := session.Prepare(state)
	if err != nil || len(late.RelationWithdrawals) != 0 || len(late.RelationUpserts) != 0 {
		t.Fatalf("the late batch ends %+v and states %+v: %v", late.RelationWithdrawals, late.RelationUpserts, err)
	}
	// The refused commit ends its transaction, so the next one can begin.
	tx, err := session.Publisher().Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Stage(late); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if got := host.assetOf(t, "east", first.AssetID); !reflect.DeepEqual(got.Relations, seeded.Relations) {
		t.Fatalf("relations %+v, want %+v", got.Relations, seeded.Relations)
	}
}

// commitInterleave runs after the driver's commit check while leaving both
// publication transactions and any retry to the real host.
type commitInterleave struct {
	semdriver.PublicationTransaction
	beforeCommit func()
}

func (tx commitInterleave) Commit(ctx context.Context) error {
	tx.beforeCommit()
	return tx.PublicationTransaction.Commit(ctx)
}

func testReplacementDuringCommit(t *testing.T) {
	ctx := managedStepContext(t)
	const shared semreg.AssetID = "asset:shared"
	east := protocolIIPort("east", 325)
	battery := serialCycleBattery()
	sibling := battery.config()
	publisher := semdriver.InstanceKey(sibling.Instance)
	peer := newSerialReplay(battery, true)
	peer.instance, peer.replies = sibling.Instance, battery.replies(t, 75)
	host := startProtocolIIHostWithAssets(t, t.TempDir(), map[semdriver.InstanceKey]*serialReplay{"east": east, publisher: peer},
		map[semdriver.InstanceKey]semreg.AssetID{"east": shared, publisher: shared}, managedHostOptions(ctx, 512),
		protocolIIHostConfig("east", "MID", ""), sibling)
	for _, key := range []semdriver.InstanceKey{"east", publisher} {
		if err := host.starts[key].err; err != nil {
			t.Fatalf("%s: %v", key, err)
		}
	}
	east.await(t)
	east.await(t)
	session := &endpointPublicationSession{Session: host.starts["east"].session}
	stamp, err := session.Prepare(nil)
	if err != nil {
		t.Fatal(err)
	}
	first := host.assetOf(t, "east", shared)
	var held semreg.RelationInstance
	for _, relation := range first.Relations {
		if relation.Definition.ID == "pv.relation.system_inverter" && relation.Origin.SourceID != nil && *relation.Origin.SourceID == stamp.SourceID {
			held = relation
			break
		}
	}
	if held.From == "" {
		t.Fatal("the first publisher has no system relation")
	}
	own := relationKey(held)
	_, configured := operatorSystem(own)
	configured.From, configured.Revision = own.From, "2"
	host.commitRelations(t, "east", func(batch *semreg.PublicationBatch) {
		batch.RelationUpserts = []semreg.RelationInstance{configured}
	})
	cut, err := session.captureRelations(ctx, shared)
	if err != nil {
		t.Fatal(err)
	}
	stale, err := session.Prepare(func(batch *semreg.PublicationBatch) {
		batch.RelationWithdrawals = []semreg.RelationKey{own}
	})
	if err != nil || !reflect.DeepEqual(stale.RelationWithdrawals, []semreg.RelationKey{own}) {
		t.Fatalf("stale batch withdrawal = %v, prepare = %v", stale.RelationWithdrawals, err)
	}
	tx, err := session.Publisher().Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Stage(stale); err != nil {
		t.Fatal(err)
	}
	replacement := configured
	replacement.Basis = []semreg.EvidenceRef{sunSpecEvidence("evidence.operator.configuration", "revised plant assignment")}
	replacement.Origin = semreg.OriginRef{OriginID: "origin:operator:revised-plant", Kind: semreg.OriginOperator, Evidence: replacement.Basis}
	previous := heldRelations(cut.SemanticCut)[own]
	revision, err := strconv.ParseUint(string(previous.Revision), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	replacement.Revision = semreg.Uint64(strconv.FormatUint(revision+1, 10))
	var seeded semreg.Snapshot
	guarded := tx.(*relationTransaction)
	guarded.PublicationTransaction = commitInterleave{guarded.PublicationTransaction, func() {
		host.commitRelations(t, publisher, func(batch *semreg.PublicationBatch) {
			batch.RelationUpserts = []semreg.RelationInstance{replacement}
		})
		seeded = host.assetOf(t, "east", shared)
	}}
	err = tx.Commit(ctx)
	after := host.assetOf(t, "east", shared)
	var refused *semreg.Error
	if !errors.As(err, &refused) || refused.ID != semreg.RevisionConflict || !reflect.DeepEqual(after.Relations, seeded.Relations) {
		t.Fatalf("stale commit = %v, operator replacement survived = %t", err, reflect.DeepEqual(after.Relations, seeded.Relations))
	}
	if got := heldRelations(semdriver.SemanticCut{Snapshots: []semreg.Snapshot{after}})[own]; !reflect.DeepEqual(got, replacement) {
		t.Fatalf("operator replacement = %+v", got)
	}
	east.set(func() { east.replies = protocolIIReplies(3, 533) })
	east.step(t, "")
	next := host.assetOf(t, "east", shared)
	before, advanced := candidatesOf(after, "pv.ac.aggregate_active_power"), candidatesOf(next, "pv.ac.aggregate_active_power")
	if len(before) != 1 || len(advanced) != 1 || !newReceipt(before[0], advanced[0]) {
		t.Fatalf("subsequent poll: observation %+v after %+v", advanced, before)
	}
	if !reflect.DeepEqual(next.Relations, after.Relations) {
		t.Fatal("the subsequent poll changed the operator assignment or other relations")
	}
	assertOperatorPath(t, host.Runtime, replacement, len(protocolIIRelations()))
}

func TestPVPublicationsAdvanceValuesAndRelationsOnNormalHosts(t *testing.T) {
	t.Parallel()
	ctx, west := managedStepContext(t), protocolIIPort("west", 417)
	solar, storm := newGatewaySession(t, "solar-east"), &recordingTCPTestSession{growattTestSession: growattTestSession{instance: "west", members: map[string]semdriver.NativeReader{}}}
	chain := constructDefault(t, new(Factory), couplingSunSpecConfig(t, startNativePeer(t, twoInverterImage(t)), topologyPV)).(*sunSpecInstance)
	startDefaultInstance(t, chain, solar)
	inverter := constructDefault(t, new(Factory), protocolIIHostConfig("west", "MAX", "")).(*protocolIIInstance)
	inverter.open = west.open
	startDefaultInstance(t, inverter, storm)
	west.await(t)
	west.await(t) // The first polled cycle waits.
	chain.refresh(ctx)
	west.step(t, "")
	for name, batches := range map[string][]semreg.PublicationBatch{"sunspec": solar.batches, "protocol_ii": storm.batches} {
		former := map[semreg.CandidateID]semreg.FactCandidate{}
		relations, refreshed := 0, 0
		for _, batch := range batches {
			relations = max(relations, len(batch.RelationUpserts))
			for _, reading := range batch.FactUpserts {
				if first, ok := former[reading.CandidateID]; ok && newReceipt(first, reading) {
					refreshed++
				}
				former[reading.CandidateID] = reading
			}
		}
		if len(former) == 0 || refreshed != len(former) || relations < 12 {
			t.Errorf("%s: %d of %d values have a new receipt beside %d relations", name, refreshed, len(former), relations)
		}
	}
}

// TestPVPublicationsDoNotDependOnTheNumberOfOtherAssets checks an already
// assigned inverter while the host crosses the size limit of a full cut.
func TestPVPublicationsDoNotDependOnTheNumberOfOtherAssets(t *testing.T) {
	t.Parallel()
	ctx := managedStepContext(t)
	const filler semreg.SourceID = "source:filler"
	homes := make([]semreg.AssetID, graph.MaxCutMembers+1)
	for index := range homes {
		homes[index] = semreg.AssetID(fmt.Sprintf("asset:filler:%d", index))
	}
	options := managedHostOptions(ctx, 512)
	options.HostPublicationGrants = []runtime.HostPublicationGrant{{Source: filler, Assets: homes}}
	east, west := protocolIIPort("east", 325), protocolIIPort("west", 417)
	host := startProtocolIIHostWithAssets(t, t.TempDir(), map[semdriver.InstanceKey]*serialReplay{"east": east, "west": west},
		nil, options, protocolIIHostConfig("east", "MID", ""), protocolIIHostConfig("west", "MAX", ""))
	for key, port := range map[semdriver.InstanceKey]*serialReplay{"east": east, "west": west} {
		if err := host.starts[key].err; err != nil {
			t.Fatal(err)
		}
		port.await(t)
		port.await(t)
	}
	first, remote := host.graphOf(t, "east"), host.graphOf(t, "west")
	_, own := systemInverterAbsence(t, first)
	system, configured := operatorSystem(own)
	host.commitRelations(t, "east", func(batch *semreg.PublicationBatch) {
		batch.RelationWithdrawals = []semreg.RelationKey{own}
	})
	host.commitRelations(t, "west", func(batch *semreg.PublicationBatch) {
		batch.ResourceUpserts = []semreg.Resource{system}
		batch.RelationUpserts = []semreg.RelationInstance{configured}
	})
	assertOperatorPath(t, host.Runtime, configured, len(protocolIIRelations()))
	local := host.assetOf(t, "east", first.AssetID)
	assigned := host.assetOf(t, "west", remote.AssetID)
	if names := topologyRelations(t, local); !slices.Equal(names, withoutSystemInverter()) {
		t.Fatalf("local relations before the host grows = %v", names)
	}

	fill, err := host.OpenOwnedPublication(ctx, filler)
	if err != nil {
		t.Fatal(err)
	}
	stamp, err := host.starts["west"].session.Prepare(nil)
	if err != nil {
		t.Fatal(err)
	}
	source := sunSpecSource(semreg.PublicationBatch{SourceID: filler, ObservedAt: stamp.ObservedAt}, "test")
	batches := make([]semreg.PublicationBatch, 0, len(homes))
	for _, home := range homes {
		asset := system
		asset.ResourceID = semreg.ResourceID("resource:" + string(home))
		batches = append(batches, semreg.PublicationBatch{AssetID: home, SourceID: filler,
			SourceUpserts: []semreg.SourceDescriptor{source}, ResourceUpserts: []semreg.Resource{asset}})
	}
	add, err := fill.Stage(ctx, batches...)
	if err != nil {
		t.Fatal(err)
	}
	if err := add.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := host.starts["east"].session.SemanticInput().Capture(ctx, semdriver.Filter{}); semreg.ErrorIdentifier(err) != semreg.BoundsExceeded {
		t.Fatalf("full capture after adding %d snapshots = %v, want bounds exceeded", len(homes), err)
	}

	for _, power := range []int{533, 649} {
		east.set(func() { east.replies = protocolIIReplies(3, power) })
		east.step(t, "")
		next := host.assetOf(t, "east", first.AssetID)
		assertCrowdedOperatorPath(t, host, first.AssetID, remote.AssetID, configured)
		if !reflect.DeepEqual(next.Relations, local.Relations) ||
			!reflect.DeepEqual(host.assetOf(t, "west", remote.AssetID).Relations, assigned.Relations) {
			t.Fatal("the poll changed the local topology or the remote assignment")
		}
		before, after := candidatesOf(local, "pv.ac.aggregate_active_power"), candidatesOf(next, "pv.ac.aggregate_active_power")
		if len(before) != 1 || len(after) != 1 || !newReceipt(before[0], after[0]) {
			t.Fatalf("observation %+v after %+v", after, before)
		}
		local = next
	}
}

func assertCrowdedOperatorPath(t *testing.T, host protocolIIHost, local, remote semreg.AssetID, configured semreg.RelationInstance) {
	t.Helper()
	ctx := managedStepContext(t)
	view, err := host.Tree().Capture(ctx, tree.CutOptions{Filter: semdriver.Filter{Assets: []semreg.AssetID{local, remote}}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = view.Close() }()
	walk, err := view.Traverse(ctx, graph.TraversalRequest{Entry: graph.EntryPoint{Kind: graph.EntryResource, Resource: configured.From},
		Planes: []graph.PlaneID{graph.PlanePhysical}, Direction: graph.DirectionOutgoing, Depth: 8, PageSize: 256})
	if err != nil {
		t.Fatal(err)
	}
	if len(walk.Page.Relations) != len(protocolIIRelations()) {
		t.Fatalf("the scoped walk followed %d relations, want %d", len(walk.Page.Relations), len(protocolIIRelations()))
	}
	joined := false
	for _, relation := range walk.Page.Relations {
		if relation.State != semreg.LinkQualified {
			t.Fatalf("the scoped walk follows %+v", relation)
		}
		joined = joined || relation.AssetID == remote && relation.Definition == configured.Definition &&
			relation.From == configured.From && relation.To == configured.To
	}
	if !joined {
		t.Fatal("the scoped walk missed the remote operator assignment")
	}
}

// setDesired asks the host to stop or start one inverter and waits for it.
func (h protocolIIHost) setDesired(t *testing.T, instance semdriver.InstanceKey, method life.Method, state life.ObservedState) {
	t.Helper()
	ctx := managedStepContext(t)
	(&legacyHost{host: h.Runtime}).setDesired(t, ctx, life.Ref{Driver: modbusKind, Instance: instance}, method)
	awaitStartStatus(t, ctx, h.Runtime, semdriver.Config{Instance: string(instance)}, func(status life.Status) bool { return status.ObservedState == state })
}

func TestProtocolIIRelationsEndWithTheirEndpointAndReturn(t *testing.T) {
	t.Parallel()
	host, east, _ := startProtocolIIPair(t)
	first, sibling := host.graphOf(t, "east"), host.graphOf(t, "west")
	host.setDesired(t, "east", life.MethodStop, life.ObservedStopped)
	// Another instance still reads the asset of the stopped one.
	if stopped := host.assetOf(t, "west", first.AssetID); len(stopped.Relations) != 0 || len(stopped.Facts) != 0 || !reflect.DeepEqual(resourceKinds(stopped), resourceKinds(first)) {
		t.Fatalf("the stopped endpoint keeps %d relations and %d values", len(stopped.Relations), len(stopped.Facts))
	}
	if got := host.graphOf(t, "west"); !reflect.DeepEqual(got.Relations, sibling.Relations) {
		t.Fatalf("the stop of east changed the relations of west: %v", topologyRelations(t, got))
	}

	east.gate <- struct{}{} // The first read of the new start.
	host.setDesired(t, "east", life.MethodStart, life.ObservedRunning)
	assertSameTopology(t, first, host.assetOf(t, "west", first.AssetID))
}

// assertSameTopology checks that a later run states the same relations between
// the same resources, on bindings of its own.
func assertSameTopology(t *testing.T, first, again semreg.Snapshot) {
	t.Helper()
	if got := topologyRelations(t, again); !slices.Equal(got, protocolIIRelations()) || len(again.Relations) != len(first.Relations) {
		t.Fatalf("relations %v, want %v", got, protocolIIRelations())
	}
	for index, relation := range again.Relations {
		former := first.Relations[index]
		if relationKey(relation) != relationKey(former) || *relation.Origin.BindingID == *former.Origin.BindingID {
			t.Fatalf("relation %+v after %+v", relation, former)
		}
	}
}

// copyOfState copies the state directory of a host that runs, which is what an
// interrupted process leaves.
func copyOfState(t *testing.T, state string) string {
	t.Helper()
	out := t.TempDir()
	if err := filepath.WalkDir(state, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(state, path)
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return os.MkdirAll(filepath.Join(out, relative), 0o700)
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(out, relative), content, 0o600)
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

func openProtocolIIOnState(t *testing.T, state string) *nativeTestHost {
	t.Helper()
	port := protocolIIPort("east", 325)
	return openNativeTestHost(t, state, protocolIIHostConfig("east", "MID", ""), func(instance semdriver.Instance) {
		instance.(*protocolIIInstance).open = port.open
	})
}

// The later hosts open the state of a host that closed and that of an
// interrupted one.
func TestProtocolIIStatesItsRelationsAgainAfterARestart(t *testing.T) {
	t.Parallel()
	state := t.TempDir()
	host := openProtocolIIOnState(t, state)
	first := host.snapshot(t)
	if got := topologyRelations(t, first); !slices.Equal(got, protocolIIRelations()) {
		t.Fatalf("relations %v, want %v", got, protocolIIRelations())
	}
	interrupted := copyOfState(t, state)
	if err := host.Close(managedStepContext(t)); err != nil {
		t.Fatal(err)
	}
	for name, state := range map[string]string{"closed": state, "interrupted": interrupted} {
		t.Run(name, func(t *testing.T) {
			assertSameTopology(t, first, openProtocolIIOnState(t, state).snapshot(t))
		})
	}
}

// An operator can configure an array behind the inverter. The endpoint has no
// operand for one, so its first read after a restart leaves that relation.
func TestProtocolIIKeepsAnOperatorArrayRelationAfterARestart(t *testing.T) {
	t.Parallel()
	state := t.TempDir()
	host := openProtocolIIOnState(t, state)
	inverter := slotResource(t, host.snapshot(t), "inverter")
	slot, basis := "array", []semreg.EvidenceRef{sunSpecEvidence("evidence.operator.configuration", "one array")}
	origin := semreg.OriginRef{OriginID: "origin:operator:one-array", Kind: semreg.OriginOperator, Evidence: basis}
	array := semreg.Resource{ResourceID: "resource:operator:one-array", Kind: "resource.pv_array", State: semreg.ResourceCurrent, Origin: origin, Revision: "1",
		Anchor: semreg.ResourceAnchor{Class: semreg.AnchorFunction, Basis: semreg.AnchorOperatorSlot, Slot: &slot, Evidence: basis}}
	configured := semreg.RelationInstance{Definition: arrayDefinition, From: inverter, To: array.ResourceID, State: semreg.LinkQualified,
		BasisClass: semreg.RelationConfiguration, Basis: basis, Origin: origin, Revision: "1"}
	running := protocolIIHost{Runtime: host.Runtime, starts: map[semdriver.InstanceKey]startObservation{"east": host.startObservation}}
	running.commitRelations(t, "east", func(batch *semreg.PublicationBatch) {
		batch.ResourceUpserts, batch.RelationUpserts = []semreg.Resource{array}, []semreg.RelationInstance{configured}
	})
	seeded := host.snapshot(t)
	interrupted := copyOfState(t, state)
	if err := host.Close(managedStepContext(t)); err != nil {
		t.Fatal(err)
	}
	for name, state := range map[string]string{"closed": state, "interrupted": interrupted} {
		t.Run(name, func(t *testing.T) {
			again := openProtocolIIOnState(t, state).snapshot(t)
			assertSameTopologyExcept(t, seeded, again, relationKey(configured))
		})
	}
}

// assertSameTopologyExcept checks that a later run states the relations of the
// endpoint again and holds the operator relation of the key unchanged.
func assertSameTopologyExcept(t *testing.T, first, again semreg.Snapshot, key semreg.RelationKey) {
	t.Helper()
	operator := func(snapshot *semreg.Snapshot) semreg.RelationInstance {
		for at, relation := range snapshot.Relations {
			if relationKey(relation) == key {
				snapshot.Relations = slices.Delete(slices.Clone(snapshot.Relations), at, at+1)
				return relation
			}
		}
		t.Fatalf("the operator relation is not held: %+v", snapshot.Relations)
		return semreg.RelationInstance{}
	}
	if before, after := operator(&first), operator(&again); !reflect.DeepEqual(before, after) {
		t.Fatalf("operator relation %+v after %+v", after, before)
	}
	assertSameTopology(t, first, again)
}

// systemInverterAbsence is the operator statement that a PV system has no
// inverter, with the key of the relation it excludes.
func systemInverterAbsence(t *testing.T, snapshot semreg.Snapshot) (semreg.RelationAbsence, semreg.RelationKey) {
	t.Helper()
	at := 0
	for at < len(snapshot.Relations) && snapshot.Relations[at].Definition.ID != "pv.relation.system_inverter" {
		at++
	}
	if at == len(snapshot.Relations) {
		t.Fatalf("relations %v", topologyRelations(t, snapshot))
	}
	basis := []semreg.EvidenceRef{sunSpecEvidence("evidence.operator.configuration", "no inverter")}
	key := relationKey(snapshot.Relations[at])
	return semreg.RelationAbsence{Definition: key.Definition, Resource: key.From, Side: semreg.AbsenceFrom, State: semreg.LinkQualified,
		BasisClass: semreg.RelationConfiguration, Basis: basis, Revision: "1",
		Origin: semreg.OriginRef{OriginID: "origin:operator:no-inverter", Kind: semreg.OriginOperator, Evidence: basis}}, key
}

// withoutSystemInverter are the relations of an endpoint whose system has the
// operator absence.
func withoutSystemInverter() []string {
	var out []string
	for _, relation := range protocolIIRelations() {
		if !strings.HasPrefix(relation, "pv.relation.system_inverter ") {
			out = append(out, relation)
		}
	}
	return out
}

// An operator absence excludes the relation at its end. The next observation
// publishes its values without that relation and states it when the operator
// has withdrawn the absence.
func TestProtocolIIPublishesBesideAnOperatorAbsence(t *testing.T) {
	t.Parallel()
	host, east, _ := startProtocolIIPair(t)
	first := host.graphOf(t, "east")
	absence, key := systemInverterAbsence(t, first)
	host.commitRelations(t, "east", func(batch *semreg.PublicationBatch) {
		batch.RelationWithdrawals, batch.AbsenceUpserts = []semreg.RelationKey{key}, []semreg.RelationAbsence{absence}
	})
	seeded := host.assetOf(t, "east", first.AssetID)
	if len(seeded.RelationAbsences) != 1 {
		t.Fatalf("absences %+v", seeded.RelationAbsences)
	}
	power := 533
	reading := func() { east.replies = protocolIIReplies(3, power) }
	east.set(reading)
	east.step(t, "")
	beside := host.assetOf(t, "east", first.AssetID)
	before, after := candidatesOf(seeded, "pv.ac.aggregate_active_power"), candidatesOf(beside, "pv.ac.aggregate_active_power")
	if len(before) != 1 || len(after) != 1 || !newReceipt(before[0], after[0]) {
		t.Fatalf("observation %+v after %+v", after, before)
	}
	if !reflect.DeepEqual(beside.RelationAbsences, seeded.RelationAbsences) || !slices.Equal(topologyRelations(t, beside), withoutSystemInverter()) {
		t.Fatalf("relations %v beside %+v", topologyRelations(t, beside), beside.RelationAbsences)
	}

	host.commitRelations(t, "east", func(batch *semreg.PublicationBatch) {
		batch.AbsenceWithdrawals = []semreg.RelationAbsenceKey{{Definition: absence.Definition, Resource: absence.Resource, Side: absence.Side}}
	})
	power = 649
	east.set(reading)
	east.step(t, "")
	if got := topologyRelations(t, host.assetOf(t, "east", first.AssetID)); !slices.Equal(got, protocolIIRelations()) {
		t.Fatalf("relations %v after the absence, want %v", got, protocolIIRelations())
	}
}

// A state of a driver that stated no relation can hold an operator absence. The
// first read on that state publishes its values.
func TestProtocolIIFirstReadPublishesBesideAHeldAbsence(t *testing.T) {
	t.Parallel()
	state := t.TempDir()
	host := openProtocolIIOnState(t, state)
	first := host.snapshot(t)
	absence, _ := systemInverterAbsence(t, first)
	running := protocolIIHost{Runtime: host.Runtime, starts: map[semdriver.InstanceKey]startObservation{"east": host.startObservation}}
	running.commitRelations(t, "east", func(batch *semreg.PublicationBatch) {
		for _, relation := range first.Relations {
			batch.RelationWithdrawals = append(batch.RelationWithdrawals, relationKey(relation))
		}
		sortRelationKeys(batch.RelationWithdrawals)
		batch.AbsenceUpserts = []semreg.RelationAbsence{absence}
	})
	seeded := host.snapshot(t)
	if len(seeded.Relations) != 0 || len(seeded.RelationAbsences) != 1 {
		t.Fatalf("seeded relations %+v, absences %+v", seeded.Relations, seeded.RelationAbsences)
	}
	interrupted := copyOfState(t, state)
	if err := host.Close(managedStepContext(t)); err != nil {
		t.Fatal(err)
	}
	for name, state := range map[string]string{"closed": state, "interrupted": interrupted} {
		t.Run(name, func(t *testing.T) {
			again := openProtocolIIOnState(t, state).snapshot(t)
			if len(again.Facts) == 0 || len(again.Facts) != len(first.Facts) {
				t.Fatalf("%d values, want %d", len(again.Facts), len(first.Facts))
			}
			if !reflect.DeepEqual(again.RelationAbsences, seeded.RelationAbsences) || !slices.Equal(topologyRelations(t, again), withoutSystemInverter()) {
				t.Fatalf("relations %v beside %+v", topologyRelations(t, again), again.RelationAbsences)
			}
		})
	}
}

// An absence excludes the relations of its definition at its resource and side.
// A native absence of an earlier epoch of the same source ends with its binding.
func TestStateRelationsLeavesOutAnEndWithAnAbsence(t *testing.T) {
	definition := func(id semreg.DefinitionID) semreg.ElementRef {
		pack, _, _ := strings.Cut(string(id), ".")
		return semreg.PackElement(semreg.DefinitionRef{Pack: semreg.PackRef{ID: semreg.DefinitionID("helianthus.pack." + pack), Version: "1.0.0"}, ID: id, Version: "1.0.0"})
	}
	native := func(source semreg.SourceID, epoch semreg.SourceEpochID) semreg.OriginRef {
		return semreg.OriginRef{Kind: semreg.OriginNativeObservation, SourceID: &source, SourceEpochID: &epoch}
	}
	stated := semreg.RelationInstance{Definition: definition("pv.relation.inverter_input"), From: "inverter", To: "input-1", Origin: native("source.a", "epoch.b")}
	operator := semreg.OriginRef{Kind: semreg.OriginOperator}
	for _, test := range []struct {
		name       string
		definition semreg.DefinitionID
		resource   semreg.ResourceID
		side       semreg.AbsenceSide
		origin     semreg.OriginRef
		stated     bool
	}{
		{"operator absence at the start", "pv.relation.inverter_input", "inverter", semreg.AbsenceFrom, operator, false},
		{"operator absence at the end", "pv.relation.inverter_input", "input-1", semreg.AbsenceTo, operator, false},
		{"other side", "pv.relation.inverter_input", "inverter", semreg.AbsenceTo, operator, true},
		{"other resource", "pv.relation.inverter_input", "input-2", semreg.AbsenceTo, operator, true},
		{"other definition", "pv.relation.inverter_phase", "inverter", semreg.AbsenceFrom, operator, true},
		{"native absence of another source", "pv.relation.inverter_input", "inverter", semreg.AbsenceFrom, native("source.b", "epoch.a"), false},
		{"native absence of an earlier epoch", "pv.relation.inverter_input", "inverter", semreg.AbsenceFrom, native("source.a", "epoch.a"), true},
	} {
		held := semreg.Snapshot{RelationAbsences: []semreg.RelationAbsence{{Definition: definition(test.definition), Resource: test.resource, Side: test.side, Origin: test.origin}}}
		var batch semreg.PublicationBatch
		stateRelations(&batch, semdriver.SemanticCut{Snapshots: []semreg.Snapshot{held}}, []semreg.RelationInstance{stated})
		if got := len(batch.RelationUpserts) == 1; got != test.stated || len(batch.AbsenceWithdrawals) != 0 {
			t.Errorf("%s: stated %+v, ended %+v", test.name, batch.RelationUpserts, batch.AbsenceWithdrawals)
		}
	}

	// So does a relation that joins the far end to another resource, when it
	// takes part in the graph and does not end with an earlier epoch.
	for _, test := range []struct {
		name       string
		definition semreg.DefinitionID
		to         semreg.ResourceID
		state      semreg.LinkState
		origin     semreg.OriginRef
		stated     bool
	}{
		{"operator relation", "pv.relation.system_inverter", "inverter", semreg.LinkQualified, operator, false},
		{"operator relation in conflict", "pv.relation.system_inverter", "inverter", semreg.LinkConflict, operator, false},
		{"rejected operator relation", "pv.relation.system_inverter", "inverter", semreg.LinkRejected, operator, true},
		{"relation of another source", "pv.relation.system_inverter", "inverter", semreg.LinkQualified, native("source.b", "epoch.a"), false},
		{"relation of an earlier epoch", "pv.relation.system_inverter", "inverter", semreg.LinkQualified, native("source.a", "epoch.a"), true},
		{"relation of another inverter", "pv.relation.system_inverter", "inverter-b", semreg.LinkQualified, operator, true},
		{"relation of another definition", "pv.relation.inverter_phase", "inverter", semreg.LinkQualified, operator, true},
	} {
		held := semreg.RelationInstance{Definition: definition(test.definition), From: "plant", To: test.to, State: test.state, Origin: test.origin}
		own := semreg.RelationInstance{Definition: definition("pv.relation.system_inverter"), From: "system", To: "inverter", Origin: native("source.a", "epoch.b")}
		var batch semreg.PublicationBatch
		stateRelations(&batch, semdriver.SemanticCut{Snapshots: []semreg.Snapshot{{Relations: []semreg.RelationInstance{held}}}}, []semreg.RelationInstance{own})
		if got := len(batch.RelationUpserts) == 1; got != test.stated || len(batch.RelationWithdrawals) != 0 {
			t.Errorf("%s: stated %+v, ended %+v", test.name, batch.RelationUpserts, batch.RelationWithdrawals)
		}
	}

	// A relation that the publication holds itself ends for an operator relation
	// alone. The relation of another source or epoch is not its own to end, and
	// the claim of another source is no operator assignment.
	mine := native("source.a", "epoch.b")
	for _, test := range []struct {
		name          string
		held, claimed semreg.DefinitionID
		holder        semreg.OriginRef
		to            semreg.ResourceID
		state         semreg.LinkState
		claimant      semreg.OriginRef
		ended         bool
	}{
		{"operator system", "pv.relation.system_inverter", "pv.relation.system_inverter", mine, "part", semreg.LinkQualified, operator, true},
		{"operator system in conflict", "pv.relation.system_inverter", "pv.relation.system_inverter", mine, "part", semreg.LinkConflict, operator, true},
		{"operator circuit", "pv.relation.inverter_phase", "infrastructure.relation.circuit_phase", mine, "part", semreg.LinkQualified, operator, true},
		{"rejected operator system", "pv.relation.system_inverter", "pv.relation.system_inverter", mine, "part", semreg.LinkRejected, operator, false},
		{"operator system of another inverter", "pv.relation.system_inverter", "pv.relation.system_inverter", mine, "other", semreg.LinkQualified, operator, false},
		{"system of another source", "pv.relation.system_inverter", "pv.relation.system_inverter", mine, "part", semreg.LinkQualified, native("source.b", "epoch.a"), false},
		{"held by another source", "pv.relation.system_inverter", "pv.relation.system_inverter", native("source.b", "epoch.b"), "part", semreg.LinkQualified, operator, false},
		{"held of an earlier epoch", "pv.relation.system_inverter", "pv.relation.system_inverter", native("source.a", "epoch.a"), "part", semreg.LinkQualified, operator, false},
		{"held by the operator", "pv.relation.system_inverter", "pv.relation.system_inverter", operator, "part", semreg.LinkQualified, operator, false},
	} {
		own := semreg.RelationInstance{Definition: definition(test.held), From: "start", To: "part", State: semreg.LinkQualified, BasisClass: semreg.RelationGateRule, Origin: mine}
		held := own
		held.Origin = test.holder
		if test.holder.Kind == semreg.OriginOperator {
			held.BasisClass = semreg.RelationConfiguration
		}
		claimed := semreg.RelationInstance{Definition: definition(test.claimed), From: "plant", To: test.to, State: test.state, Origin: test.claimant}
		cut := semdriver.SemanticCut{Snapshots: []semreg.Snapshot{
			{AssetID: "asset.a", Relations: []semreg.RelationInstance{held}}, {AssetID: "asset.b", Relations: []semreg.RelationInstance{claimed}},
		}}
		var want []semreg.RelationKey
		if test.ended {
			want = []semreg.RelationKey{relationKey(own)}
		}
		// The shared publication ends its relations in the same way.
		single, shared := semreg.PublicationBatch{AssetID: "asset.a"}, semreg.PublicationBatch{AssetID: "asset.a"}
		stateRelations(&single, cut, []semreg.RelationInstance{own})
		updateRelations(&shared, cut, []semreg.RelationInstance{own}, nil)
		for _, batch := range []semreg.PublicationBatch{single, shared} {
			if len(batch.RelationUpserts) != 0 || !reflect.DeepEqual(batch.RelationWithdrawals, want) {
				t.Errorf("%s: stated %+v, ended %+v", test.name, batch.RelationUpserts, batch.RelationWithdrawals)
			}
		}
	}

	// A phase or a string is part of one resource, whatever definition says so.
	catalog, err := graph.Embedded()
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name      string
		held, own semreg.DefinitionID
		to        semreg.ResourceID
		state     semreg.LinkState
		stated    bool
	}{
		{"phase of a circuit", "infrastructure.relation.circuit_phase", "pv.relation.inverter_phase", "part", semreg.LinkQualified, false},
		{"phase of a circuit in conflict", "infrastructure.relation.circuit_phase", "pv.relation.inverter_phase", "part", semreg.LinkConflict, false},
		{"rejected phase of a circuit", "infrastructure.relation.circuit_phase", "pv.relation.inverter_phase", "part", semreg.LinkRejected, true},
		{"another phase of a circuit", "infrastructure.relation.circuit_phase", "pv.relation.inverter_phase", "other", semreg.LinkQualified, true},
		{"phase of a connector", "evse.relation.connector_phase", "pv.relation.inverter_phase", "part", semreg.LinkQualified, false},
		{"string of an array", "pv.relation.array_string", "pv.relation.inverter_string", "part", semreg.LinkQualified, false},
	} {
		if contained, ok := catalog.RelationDefinition(definition(test.held)); !ok || contained.CoreType != string(graph.CoreContains) {
			t.Fatalf("%s: %s is no containment", test.name, test.held)
		}
		held := semreg.RelationInstance{Definition: definition(test.held), From: "holder", To: test.to, State: test.state, Origin: operator}
		own := semreg.RelationInstance{Definition: definition(test.own), From: "inverter", To: "part", Origin: native("source.a", "epoch.b")}
		var batch semreg.PublicationBatch
		stateRelations(&batch, semdriver.SemanticCut{Snapshots: []semreg.Snapshot{{Relations: []semreg.RelationInstance{held}}}}, []semreg.RelationInstance{own})
		if got := len(batch.RelationUpserts) == 1; got != test.stated || len(batch.RelationWithdrawals) != 0 {
			t.Errorf("%s: stated %+v, ended %+v", test.name, batch.RelationUpserts, batch.RelationWithdrawals)
		}
	}
}

func slotResource(t *testing.T, snapshot semreg.Snapshot, slot string) semreg.ResourceID {
	t.Helper()
	for _, resource := range snapshot.Resources {
		if resource.Anchor.Slot != nil && *resource.Anchor.Slot == slot {
			return resource.ResourceID
		}
	}
	t.Fatalf("no resource in slot %s", slot)
	return ""
}

// The shared publication restates the relations of a SunSpec chain in the same
// way.
func TestSunSpecStatesItsRelationsAgainAfterAnInterruption(t *testing.T) {
	t.Parallel()
	peer, state := startNativePeer(t, twoInverterImage(t)), t.TempDir()
	host := openNativeTestHost(t, state, couplingSunSpecConfig(t, peer, topologyPV), nil)
	first := host.snapshot(t)
	interrupted := copyOfState(t, state)
	if err := host.Close(managedStepContext(t)); err != nil {
		t.Fatal(err)
	}
	again := openNativeTestHost(t, interrupted, couplingSunSpecConfig(t, peer, topologyPV), nil).snapshot(t)
	if got, want := topologyRelations(t, again), topologyRelations(t, first); len(want) != 12 || !slices.Equal(got, want) {
		t.Fatalf("relations %v, want %v", got, want)
	}
}

// Another asset can hold the operator system of the inverters of a SunSpec
// chain. The first publication on that state leaves them there.
func TestSunSpecFirstReadKeepsItsInvertersInASystemOfAnotherAsset(t *testing.T) {
	t.Parallel()
	peer, state := startNativePeer(t, twoInverterImage(t)), t.TempDir()
	sunSpec, sibling := couplingSunSpecConfig(t, peer, topologyPV), protocolIIHostConfig("west", "MAX", "")
	host := startProtocolIIHost(t, state, map[semdriver.InstanceKey]*serialReplay{"west": protocolIIPort("west", 417)}, sunSpec, sibling)
	stamp, err := host.starts["solar-east"].session.Prepare(nil)
	if err != nil {
		t.Fatal(err)
	}
	first := host.assetOf(t, "solar-east", stamp.AssetID)
	var system semreg.Resource
	var own []semreg.RelationKey
	var configured []semreg.RelationInstance
	for _, relation := range first.Relations {
		if relation.Definition.ID == "pv.relation.system_inverter" {
			plant, joined := operatorSystem(relationKey(relation))
			system, own, configured = plant, append(own, relationKey(relation)), append(configured, joined)
		}
	}
	if len(configured) != 2 {
		t.Fatalf("relations %v", topologyRelations(t, first))
	}
	seed := func(batch *semreg.PublicationBatch) {
		if batch.AssetID == stamp.AssetID {
			batch.RelationWithdrawals = own
			return
		}
		batch.ResourceUpserts, batch.RelationUpserts = []semreg.Resource{system}, configured
	}
	host.commitRelations(t, "solar-east", seed)
	host.commitRelations(t, "west", seed)
	seeded := topologyRelations(t, host.assetOf(t, "solar-east", stamp.AssetID))
	interrupted := copyOfState(t, state)
	if err := host.Close(managedStepContext(t)); err != nil {
		t.Fatal(err)
	}
	for name, state := range map[string]string{"closed": state, "interrupted": interrupted} {
		again := startProtocolIIHost(t, state, map[semdriver.InstanceKey]*serialReplay{"west": protocolIIPort("west", 417)}, sunSpec, sibling)
		if err := again.starts["solar-east"].err; err != nil {
			t.Fatal(err)
		}
		snapshot := again.assetOf(t, "solar-east", stamp.AssetID)
		if got := topologyRelations(t, snapshot); len(got) != 10 || !slices.Equal(got, seeded) || len(snapshot.Facts) != len(first.Facts) {
			t.Fatalf("%s: %d values and relations %v, want %d and %v", name, len(snapshot.Facts), got, len(first.Facts), seeded)
		}
		for _, relation := range configured {
			// Two inverters, each with three phases and two inputs.
			assertOperatorPath(t, again.Runtime, relation, 12)
		}
		if err := again.Close(managedStepContext(t)); err != nil {
			t.Fatal(err)
		}
	}
}

// An operator can configure a circuit that contains a phase of the inverter.
// The first read on that state leaves the phase to the circuit and states every
// other relation.
func TestProtocolIIFirstReadKeepsAPhaseInAnOperatorCircuit(t *testing.T) {
	t.Parallel()
	state := t.TempDir()
	host := openProtocolIIOnState(t, state)
	first := host.snapshot(t)
	slot, basis := "circuit", []semreg.EvidenceRef{sunSpecEvidence("evidence.operator.configuration", "one circuit")}
	origin := semreg.OriginRef{OriginID: "origin:operator:one-circuit", Kind: semreg.OriginOperator, Evidence: basis}
	circuit := semreg.Resource{ResourceID: "resource:operator:one-circuit", Kind: "resource.electrical_circuit", State: semreg.ResourceCurrent, Origin: origin, Revision: "1",
		Anchor: semreg.ResourceAnchor{Class: semreg.AnchorFunction, Basis: semreg.AnchorOperatorSlot, Slot: &slot, Evidence: basis}}
	configured := semreg.RelationInstance{From: circuit.ResourceID, To: slotResource(t, first, "phase-2"), State: semreg.LinkQualified,
		Definition: semreg.PackElement(semreg.DefinitionRef{Pack: semreg.PackRef{ID: "helianthus.pack.infrastructure", Version: "1.0.0"},
			ID: "infrastructure.relation.circuit_phase", Version: "1.0.0"}),
		BasisClass: semreg.RelationConfiguration, Basis: basis, Origin: origin, Revision: "1"}
	running := protocolIIHost{Runtime: host.Runtime, starts: map[semdriver.InstanceKey]startObservation{"east": host.startObservation}}
	running.commitRelations(t, "east", func(batch *semreg.PublicationBatch) {
		for _, relation := range first.Relations {
			batch.RelationWithdrawals = append(batch.RelationWithdrawals, relationKey(relation))
		}
		sortRelationKeys(batch.RelationWithdrawals)
		batch.ResourceUpserts, batch.RelationUpserts = []semreg.Resource{circuit}, []semreg.RelationInstance{configured}
	})
	interrupted := copyOfState(t, state)
	if err := host.Close(managedStepContext(t)); err != nil {
		t.Fatal(err)
	}
	var want []string
	for _, relation := range protocolIIRelations() {
		if relation != "pv.relation.inverter_phase inverter > phase-2" {
			want = append(want, relation)
		}
	}
	for name, state := range map[string]string{"closed": state, "interrupted": interrupted} {
		again := openProtocolIIOnState(t, state)
		snapshot := again.snapshot(t)
		if got := topologyRelations(t, snapshot); !slices.Equal(got, want) || len(snapshot.Facts) != len(first.Facts) {
			t.Fatalf("%s: %d values and relations %v, want %d and %v", name, len(snapshot.Facts), got, len(first.Facts), want)
		}
		assertOperatorPath(t, again.Runtime, configured, 1)
	}
}

func TestProtocolIIARefusedFirstRecordStatesNoRelation(t *testing.T) {
	port := protocolIIPort("east", 325)
	port.replies = protocolIIReplies(2, 325)
	factory := new(Factory)
	plans, err := factory.Plan(protocolIIHostConfig("east", "MID", ""))
	if err != nil {
		t.Fatal(err)
	}
	instance, err := factory.Construct(context.Background(), plans[0])
	if err != nil {
		t.Fatal(err)
	}
	instance.(*protocolIIInstance).open = port.open
	session := &growattTestSession{instance: "east", members: map[string]semdriver.NativeReader{}}
	if err := instance.Start(context.Background(), session); err == nil || session.committed {
		t.Fatalf("start = %v, committed = %t", err, session.committed)
	}
}

// The relations carry what the shared PV publication states for a SunSpec
// inverter: definition, basis, state and the form of the evidence. Only the
// rule, the ends and the origin are their own.
func TestProtocolIIRelationsHaveTheFormOfTheSharedPublication(t *testing.T) {
	t.Parallel()
	form := func(snapshot semreg.Snapshot) map[semreg.DefinitionID]semreg.RelationInstance {
		out := map[semreg.DefinitionID]semreg.RelationInstance{}
		for _, relation := range snapshot.Relations {
			if !strings.HasPrefix(string(relation.Definition.ID), "pv.relation.") || topologyBasis[relation.Definition.ID] == "" {
				continue
			}
			if !reflect.DeepEqual(relation.Basis, relation.Origin.Evidence) || len(relation.Basis) != 1 {
				t.Fatalf("evidence of %s: %+v and %+v", relation.Definition.ID, relation.Basis, relation.Origin.Evidence)
			}
			evidence := relation.Basis[0]
			evidence.Digest = ""
			relation.From, relation.To = "", ""
			relation.Basis = []semreg.EvidenceRef{evidence}
			relation.Origin = semreg.OriginRef{Kind: relation.Origin.Kind}
			if former, ok := out[relation.Definition.ID]; ok && !reflect.DeepEqual(former, relation) {
				t.Fatalf("two forms of %s: %+v and %+v", relation.Definition.ID, former, relation)
			}
			out[relation.Definition.ID] = relation
		}
		return out
	}
	inverter := openProtocolIIOnState(t, t.TempDir())
	shared := openNativeTestHost(t, t.TempDir(), couplingSunSpecConfig(t, startNativePeer(t, twoInverterImage(t)), `"pv":{`+couplingPolicy+`},`), nil)
	got, want := form(inverter.snapshot(t)), form(shared.snapshot(t))
	if len(want) != 3 || !reflect.DeepEqual(got, want) {
		t.Fatalf("relations %+v, want the form %+v", got, want)
	}
}

// Each input and phase needs a value of its own in the record. A slot, a
// missing end or the value of another resource relates nothing.
func TestProtocolIITopologyNeedsBothSubjects(t *testing.T) {
	node := func(kind semreg.DefinitionID, slot string) tcpPublicationNode {
		return tcpPublicationNode{Key: semdriver.NodeKey{Kind: kind, Anchor: semdriver.AnchorKey{Slot: slot}},
			Ref: semdriver.NodeRef{Bridge: "bridge.test", ID: semreg.ResourceID(slot)}}
	}
	system, inverter := node("resource.pv_system", "system"), node("resource.inverter", "inverter")
	input, phase := node("resource.dc_input", "input-3"), node("resource.phase", "phase-2")
	const grouped, fed, phased = "pv.relation.system_inverter system > inverter", "pv.relation.inverter_input inverter > input-3", "pv.relation.inverter_phase inverter > phase-2"
	all := []tcpPublicationNode{system, inverter, input, phase}
	for _, test := range []struct {
		name   string
		nodes  []tcpPublicationNode
		valued []semreg.ResourceID
		want   []string
	}{
		{"complete", all, []semreg.ResourceID{"input-3", "phase-2"}, []string{fed, phased, grouped}},
		{"input without a value", all, []semreg.ResourceID{"phase-2"}, []string{phased, grouped}},
		{"phase without a value", all, []semreg.ResourceID{"input-3"}, []string{fed, grouped}},
		{"value of another input", all, []semreg.ResourceID{"input-4", "phase-2"}, []string{phased, grouped}},
		{"no input", []tcpPublicationNode{system, inverter, phase}, []semreg.ResourceID{"input-3", "phase-2"}, []string{phased, grouped}},
		{"no phase", []tcpPublicationNode{system, inverter, input}, []semreg.ResourceID{"input-3", "phase-2"}, []string{fed, grouped}},
		{"no system", []tcpPublicationNode{inverter, input, phase}, []semreg.ResourceID{"input-3", "phase-2"}, []string{fed, phased}},
		{"no inverter", []tcpPublicationNode{system, input, phase}, []semreg.ResourceID{"input-3", "phase-2"}, nil},
		{"another kind in the slot of an input", []tcpPublicationNode{system, inverter, node("resource.pv_string", "input-3")}, []semreg.ResourceID{"input-3"}, []string{grouped}},
	} {
		published := tcpPublicationGraph{nodes: test.nodes}
		for _, resource := range test.valued {
			published.facts = append(published.facts, tcpPublicationFact{resource: resource})
		}
		var got []string
		for _, relation := range published.relations(semreg.PublicationBatch{}, protocolIITopology(published)) {
			got = append(got, string(relation.Definition.ID)+" "+string(relation.From)+" > "+string(relation.To))
		}
		if !slices.Equal(got, test.want) {
			t.Errorf("%s: relations %v, want %v", test.name, got, test.want)
		}
	}
}

// A held relation is stated again only when it is of an earlier epoch of the
// same source. The host gives a held relation a binding identifier of its own.
func TestUpdateRelationsRestatesAGateRuleOfAnEarlierEpoch(t *testing.T) {
	relation := func(source semreg.SourceID, epoch semreg.SourceEpochID, binding semreg.NativeBindingID) semreg.RelationInstance {
		out := semreg.RelationInstance{From: "inverter", To: "input-1", Definition: semreg.PackElement(semreg.DefinitionRef{
			Pack: semreg.PackRef{ID: "helianthus.pack.pv", Version: "1.0.0"}, ID: "pv.relation.inverter_input", Version: "1.0.0"})}
		if epoch != "" {
			out.Origin.SourceID, out.Origin.SourceEpochID, out.Origin.BindingID = &source, &epoch, &binding
		}
		return out
	}
	stated, operator := relation("source.a", "epoch.b", "binding"), relation("", "", "")
	for _, test := range []struct {
		name         string
		held, stated semreg.RelationInstance
		restated     bool
	}{
		{"same epoch", relation("source.a", "epoch.b", "binding@host"), stated, false},
		{"earlier epoch", relation("source.a", "epoch.a", "binding@host"), stated, true},
		{"another source", relation("source.b", "epoch.a", "binding@host"), stated, false},
		{"operator relation", operator, operator, false},
		{"gate rule on a held operator relation", operator, stated, false},
	} {
		var batch semreg.PublicationBatch
		updateRelations(&batch, semdriver.SemanticCut{Snapshots: []semreg.Snapshot{{Relations: []semreg.RelationInstance{test.held}}}}, []semreg.RelationInstance{test.stated}, nil)
		if restated := len(batch.RelationUpserts) == 1; restated != test.restated || len(batch.RelationWithdrawals) != 0 {
			t.Errorf("%s: stated %+v, ended %+v", test.name, batch.RelationUpserts, batch.RelationWithdrawals)
		}
	}

	earlier := relation("source.a", "epoch.a", "binding@host")
	earlier.State = semreg.LinkQualified
	unseen := stated
	unseen.To = "input-2"
	local := relationCapture{SemanticCut: semdriver.SemanticCut{Snapshots: []semreg.Snapshot{
		{Relations: []semreg.RelationInstance{earlier}},
	}}, assetOnly: true}
	var partial semreg.PublicationBatch
	local.state(&partial, []semreg.RelationInstance{stated, unseen})
	if !reflect.DeepEqual(partial.RelationUpserts, []semreg.RelationInstance{stated}) || len(partial.RelationWithdrawals) != 0 {
		t.Errorf("local capture restated %+v, ended %+v", partial.RelationUpserts, partial.RelationWithdrawals)
	}

	// The cut holds the relations of every asset. The publication of a newly
	// bound inverter ends the unstated array relation of its own asset alone.
	inverter := semreg.ResourceID("inverter")
	mine := semreg.RelationInstance{Definition: arrayDefinition, From: inverter, To: "array-a"}
	other := semreg.RelationInstance{Definition: arrayDefinition, From: inverter, To: "array-b"}
	batch := semreg.PublicationBatch{AssetID: "asset.a", IdentityLinkUpserts: []semreg.IdentityLink{{Resource: &inverter, State: semreg.LinkQualified}}}
	updateRelations(&batch, semdriver.SemanticCut{Snapshots: []semreg.Snapshot{
		{AssetID: "asset.a", Relations: []semreg.RelationInstance{mine}}, {AssetID: "asset.b", Relations: []semreg.RelationInstance{other}},
	}}, nil, nil)
	if want := []semreg.RelationKey{relationKey(mine)}; !reflect.DeepEqual(batch.RelationWithdrawals, want) {
		t.Errorf("ended %+v, want %+v", batch.RelationWithdrawals, want)
	}
}
