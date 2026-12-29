package driver

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strconv"
	"testing"

	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/graph"
)

func TestRelationCaptureRejectsIncompleteOwnershipRead(t *testing.T) {
	const asset semreg.AssetID = "asset:local"
	relation := semreg.RelationInstance{Definition: arrayDefinition, From: "inverter", To: "array"}
	incomplete := &semreg.Error{ID: semreg.DanglingReference, Detail: "synthetic missing asset"}
	in := incompleteRelationInput{asset: asset, err: incomplete}
	session := endpointPublicationSession{Session: relationInputSession{input: in}}
	cut, err := session.captureRelations(context.Background(), asset, []semreg.RelationInstance{relation})
	if !errors.Is(err, incomplete) || len(cut.Snapshots) != 0 || cut.scoped != nil {
		t.Fatalf("capture returned %+v, %v, want the coverage error and no result", cut, err)
	}
}

func TestRelationCapturePreservesCancellationAndEndpointErrors(t *testing.T) {
	const asset semreg.AssetID = "asset:local"
	relation := semreg.RelationInstance{Definition: arrayDefinition, From: "inverter", To: "array"}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	stale := &semreg.Error{ID: semreg.StaleDriverGeneration}
	for _, test := range []struct {
		ctx       context.Context
		readError error
		want      error
	}{
		{canceled, &semreg.Error{ID: semreg.RevisionConflict}, context.Canceled},
		{context.Background(), stale, stale},
	} {
		in := incompleteRelationInput{asset: asset, err: test.readError}
		session := endpointPublicationSession{Session: relationInputSession{input: in}}
		cut, err := session.captureRelations(test.ctx, asset, []semreg.RelationInstance{relation})
		if !errors.Is(err, test.want) || len(cut.Snapshots) != 0 || cut.scoped != nil {
			t.Errorf("capture returned %+v, %v, want %v and no result", cut, err, test.want)
		}
	}
}

type relationInputSession struct {
	semdriver.Session
	input semdriver.SemanticInput
}

func (s relationInputSession) SemanticInput() semdriver.SemanticInput { return s.input }

type incompleteRelationInput struct {
	semdriver.SemanticInput
	asset semreg.AssetID
	err   error
}

func (in incompleteRelationInput) Capture(_ context.Context, filter semdriver.Filter) (semdriver.SemanticCut, error) {
	if len(filter.Assets) == 0 {
		return semdriver.SemanticCut{}, &semreg.Error{ID: semreg.BoundsExceeded, Detail: "synthetic full-cut bound"}
	}
	return semdriver.SemanticCut{Snapshots: []semreg.Snapshot{{AssetID: in.asset}}}, nil
}

func (in incompleteRelationInput) ReadRelations(context.Context, semdriver.RelationQuery) (semdriver.RelationRead, error) {
	return semdriver.RelationRead{}, in.err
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
	cut, err := session.captureRelations(ctx, first.AssetID, []semreg.RelationInstance{held})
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
	cut, err := session.captureRelations(ctx, shared, []semreg.RelationInstance{configured})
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

// operatorSystem is a PV system that an operator configured, with the relation
// that joins the inverter to it.
func operatorSystem(inverter semreg.RelationKey) (semreg.Resource, semreg.RelationInstance) {
	slot, basis := "plant", []semreg.EvidenceRef{sunSpecEvidence("evidence.operator.configuration", "one plant")}
	origin := semreg.OriginRef{OriginID: "origin:operator:one-plant", Kind: semreg.OriginOperator, Evidence: basis}
	system := semreg.Resource{ResourceID: "resource:operator:one-plant", Kind: "resource.pv_system", State: semreg.ResourceCurrent, Origin: origin, Revision: "1",
		Anchor: semreg.ResourceAnchor{Class: semreg.AnchorFunction, Basis: semreg.AnchorOperatorSlot, Slot: &slot, Evidence: basis}}
	return system, semreg.RelationInstance{Definition: inverter.Definition, From: system.ResourceID, To: inverter.To, State: semreg.LinkQualified,
		BasisClass: semreg.RelationConfiguration, Basis: basis, Origin: origin, Revision: "1"}
}

// assertOperatorPath walks the graph from the operator resource. It must follow
// the operator relation and, with the ones behind it, the wanted number. When
// none is wanted the walk must follow nothing.
func assertOperatorPath(t *testing.T, host *runtime.Runtime, configured semreg.RelationInstance, want int) {
	t.Helper()
	ctx := managedStepContext(t)
	view, err := host.Cut(ctx)
	if err != nil {
		t.Fatal(err)
	}
	walk, err := view.Traverse(ctx, graph.TraversalRequest{Entry: graph.EntryPoint{Kind: graph.EntryResource, Resource: configured.From},
		Planes: []graph.PlaneID{graph.PlanePhysical}, Direction: graph.DirectionOutgoing, Depth: 8, PageSize: 256})
	if err := errors.Join(err, view.Close()); err != nil {
		t.Fatal(err)
	}
	joined := false
	for _, relation := range walk.Page.Relations {
		if relation.State != semreg.LinkQualified {
			t.Fatalf("the walk follows %+v", relation)
		}
		joined = joined || relation.Definition == configured.Definition && relation.From == configured.From && relation.To == configured.To
	}
	if joined != (want != 0) || len(walk.Page.Relations) != want {
		t.Fatalf("the walk from the operator resource follows %+v", walk.Page.Relations)
	}
}

// An operator can join the inverter to another PV system, of this endpoint's
// asset or of another one. The next observations publish their values and leave
// the inverter to that system. The endpoint states its own system again when
// the operator has withdrawn the relation. When the endpoint still holds its own
// relation as the operator states the other, the graph follows neither until the
// next successful poll ends the relation of the endpoint and no other record.
func TestProtocolIIKeepsTheInverterInAnOperatorSystem(t *testing.T) {
	t.Parallel()
	catalog, err := graph.Embedded()
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name string
		home semdriver.InstanceKey
		held bool
	}{{"east", "east", false}, {"west", "west", false}, {"east with the own relation held", "east", true}, {"west with the own relation held", "west", true}} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			home := test.home
			host, east, _ := startProtocolIIPair(t)
			first, sibling := host.graphOf(t, "east"), host.graphOf(t, "west")
			_, own := systemInverterAbsence(t, first)
			system, configured := operatorSystem(own)
			host.commitRelations(t, "east", func(batch *semreg.PublicationBatch) {
				batch.AbsenceUpserts = []semreg.RelationAbsence{{Definition: arrayDefinition, Resource: own.To, Side: semreg.AbsenceFrom, State: semreg.LinkQualified,
					BasisClass: semreg.RelationConfiguration, Basis: configured.Basis, Origin: configured.Origin, Revision: "1"}}
				if !test.held {
					batch.RelationWithdrawals = []semreg.RelationKey{own}
				}
			})
			host.commitRelations(t, home, func(batch *semreg.PublicationBatch) {
				batch.ResourceUpserts, batch.RelationUpserts = []semreg.Resource{system}, []semreg.RelationInstance{configured}
			})
			ownPath := configured
			ownPath.From = own.From
			seeded, producer := host.assetOf(t, "east", first.AssetID), host.assetOf(t, "west", sibling.AssetID)
			want := seeded.Relations
			if test.held {
				east.step(t, replayException) // A failed poll corrects nothing.
				failed := host.assetOf(t, "east", first.AssetID)
				if !reflect.DeepEqual(failed.Relations, seeded.Relations) || len(failed.Relations) < len(first.Relations) {
					t.Fatalf("relations %+v after a failed poll, want %+v", failed.Relations, seeded.Relations)
				}
				cut, err := graph.AssembleCut([]semreg.Snapshot{failed, producer}, catalog, graph.CutPartial)
				if err != nil {
					t.Fatal(err)
				}
				for _, key := range []semreg.RelationKey{own, relationKey(configured)} {
					if relation, ok := cut.Relation(key); !ok || relation.State != semreg.LinkConflict {
						t.Fatalf("relation %+v is not in conflict", relation)
					}
				}
				assertOperatorPath(t, host.Runtime, configured, 0)
				assertOperatorPath(t, host.Runtime, ownPath, 0)
				want = nil
				for _, relation := range seeded.Relations {
					if relation.State == semreg.LinkConflict {
						// The registry revises the record whose conflict ends.
						relation.State, relation.Revision = semreg.LinkQualified, "2"
					}
					if relationKey(relation) != own {
						want = append(want, relation)
					}
				}
				if len(want) != len(seeded.Relations)-1 {
					t.Fatalf("the endpoint does not hold its relation: %+v", seeded.Relations)
				}
			} else {
				assertOperatorPath(t, host.Runtime, configured, len(protocolIIRelations()))
			}
			former := candidatesOf(seeded, "pv.ac.aggregate_active_power")
			for cycle, power := range []int{533, 649, 533} {
				withdrawn := cycle == 2
				if withdrawn {
					host.commitRelations(t, home, func(batch *semreg.PublicationBatch) {
						batch.RelationWithdrawals = []semreg.RelationKey{relationKey(configured)}
					})
				}
				east.set(func() { east.replies = protocolIIReplies(3, power) })
				east.step(t, "")
				next := host.assetOf(t, "east", first.AssetID)
				value := candidatesOf(next, "pv.ac.aggregate_active_power")
				if len(former) != 1 || len(value) != 1 || !newReceipt(former[0], value[0]) {
					t.Fatalf("observation %+v after %+v", value, former)
				}
				former = value
				if len(seeded.RelationAbsences) != 1 || !reflect.DeepEqual(next.RelationAbsences, seeded.RelationAbsences) {
					t.Fatalf("absences %+v, want %+v", next.RelationAbsences, seeded.RelationAbsences)
				}
				if withdrawn {
					if got := topologyRelations(t, next); !slices.Equal(got, protocolIIRelations()) {
						t.Fatalf("relations %v after the operator relation, want %v", got, protocolIIRelations())
					}
					continue
				}
				if !reflect.DeepEqual(next.Relations, want) {
					t.Fatalf("relations %+v after the observation, want %+v", next.Relations, want)
				}
				if got := host.assetOf(t, "west", sibling.AssetID); !reflect.DeepEqual(got.Relations, producer.Relations) {
					t.Fatalf("the observation changed the relations of the other endpoint: %+v, want %+v", got.Relations, producer.Relations)
				}
				assertOperatorPath(t, host.Runtime, configured, len(protocolIIRelations()))
				assertOperatorPath(t, host.Runtime, ownPath, 0)
			}
		})
	}
}

// A state of a driver that stated no relation can hold the inverter in an
// operator system. The first read on that state leaves it there.
func TestProtocolIIFirstReadKeepsTheInverterInAnOperatorSystem(t *testing.T) {
	t.Parallel()
	state := t.TempDir()
	host := openProtocolIIOnState(t, state)
	first := host.snapshot(t)
	_, own := systemInverterAbsence(t, first)
	system, configured := operatorSystem(own)
	running := protocolIIHost{Runtime: host.Runtime, starts: map[semdriver.InstanceKey]startObservation{"east": host.startObservation}}
	running.commitRelations(t, "east", func(batch *semreg.PublicationBatch) {
		for _, relation := range first.Relations {
			batch.RelationWithdrawals = append(batch.RelationWithdrawals, relationKey(relation))
		}
		sortRelationKeys(batch.RelationWithdrawals)
		batch.ResourceUpserts, batch.RelationUpserts = []semreg.Resource{system}, []semreg.RelationInstance{configured}
	})
	interrupted := copyOfState(t, state)
	if err := host.Close(managedStepContext(t)); err != nil {
		t.Fatal(err)
	}
	for name, state := range map[string]string{"closed": state, "interrupted": interrupted} {
		again := openProtocolIIOnState(t, state)
		if got := again.snapshot(t); len(got.Facts) != len(first.Facts) || len(got.Relations) != len(first.Relations) {
			t.Fatalf("%s: %d values and relations %+v", name, len(got.Facts), got.Relations)
		}
		assertOperatorPath(t, again.Runtime, configured, len(protocolIIRelations()))
	}
}
