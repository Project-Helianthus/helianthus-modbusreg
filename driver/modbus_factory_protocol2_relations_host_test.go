package driver

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/internal/receipttime"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/life"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/tree"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/graph"
)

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

// The host already exceeds the full-cut limit when either PV instance starts.
func TestPVPublicationsDoNotDependOnTheNumberOfOtherAssets(t *testing.T) {
	t.Parallel()
	ctx := managedStepContext(t)
	port := protocolIIPort("east", 325)
	configs := []semdriver.Config{
		protocolIIHostConfig("east", "MID", ""),
		sunSpecRTUStepConfig("/dev/synthetic-solar"),
	}
	host, started, publisher, remote := startCrowdedPVHost(t, configs, port)
	input := host.Tree().SemanticInput(semdriver.Filter{})
	if _, err := input.Capture(ctx, semdriver.Filter{}); semreg.ErrorIdentifier(err) != semreg.BoundsExceeded {
		t.Fatalf("full capture before either start = %v, want bounds exceeded", err)
	}

	first := make([]semreg.Snapshot, len(configs))
	for i, config := range configs {
		first[i] = startCrowdedPV(t, host, config, started)
	}
	if got := topologyRelations(t, first[0]); !slices.Equal(got, protocolIIRelations()) {
		t.Errorf("Protocol II first publication: relations %v, want %v", got, protocolIIRelations())
	}
	if got, want := topologyRelations(t, first[1]), publishedTopology(first[1], func(string) string { return "solar-array" }); len(got) == 0 || !slices.Equal(got, want) {
		t.Errorf("SunSpec first publication: relations %v, want %v", got, want)
	}
	if got := relationCounts(inverterRelations(t, first[1])); !reflect.DeepEqual(got, map[semreg.DefinitionID]int{
		"resource.pv_array": 1,
	}) {
		t.Errorf("SunSpec first publication: inverter attachments %v", got)
	}
	if t.Failed() {
		return
	}

	// Put both inverters in an operator system whose asset is outside each
	// endpoint's local snapshot. Leave the existing driver relations in place.
	_, eastKey := systemInverterAbsence(t, first[0])
	_, solarKey := systemInverterAbsence(t, first[1])
	system, eastAssignment := operatorSystem(eastKey)
	_, solarAssignment := operatorSystem(solarKey)
	assignments := []semreg.RelationInstance{eastAssignment, solarAssignment}
	slices.SortFunc(assignments, func(a, b semreg.RelationInstance) int {
		return compareRelationKeys(relationKey(a), relationKey(b))
	})
	if err := publisher.Publish(managedStepContext(t), semreg.PublicationBatch{AssetID: remote, SourceID: crowdedFiller,
		ResourceUpserts: []semreg.Resource{system}, RelationUpserts: assignments}); err != nil {
		t.Fatal(err)
	}
	port.await(t)
	port.await(t)
	for _, power := range []int{533, 649} {
		port.set(func() { port.replies = protocolIIReplies(3, power) })
		port.step(t, "")
		next := host.assetOf(t, "east", first[0].AssetID)
		if got := topologyRelations(t, next); !slices.Equal(got, withoutSystemInverter()) {
			t.Fatalf("Protocol II after refresh: relations %v, want %v", got, withoutSystemInverter())
		}
		before, after := candidatesOf(first[0], "pv.ac.aggregate_active_power"), candidatesOf(next, "pv.ac.aggregate_active_power")
		if len(before) != 1 || len(after) != 1 || !newReceipt(before[0], after[0]) {
			t.Fatalf("observation %+v after %+v", after, before)
		}
		first[0] = next
	}

	for i, config := range configs {
		key := semdriver.InstanceKey(config.Instance)
		host.setDesired(t, key, life.MethodStop, life.ObservedStopped)
		if key == "east" {
			port.gate <- struct{}{}
		}
		again := startCrowdedPV(t, host, config, started)
		want := len(first[i].Relations)
		if key == "solar-east" {
			want-- // The operator owns the system relation now.
		}
		if len(again.Relations) != want || len(again.Facts) != len(first[i].Facts) ||
			!reflect.DeepEqual(resourceKinds(again), resourceKinds(first[i])) {
			t.Fatalf("%s after restart: %d relations, %d facts, want %d relations and %d facts on the same resources",
				key, len(again.Relations), len(again.Facts), want, len(first[i].Facts))
		}
		if key == "east" {
			assertOwnSubjects(t, again)
		}
	}
	cut, err := input.Capture(managedStepContext(t), semdriver.Filter{Assets: []semreg.AssetID{remote}})
	if err != nil || len(cut.Snapshots) != 1 {
		t.Fatalf("operator asset capture: %v, %d snapshots", err, len(cut.Snapshots))
	}
	held := heldRelations(cut)
	for _, want := range assignments {
		if got := held[relationKey(want)]; !reflect.DeepEqual(got, want) {
			t.Errorf("operator assignment = %+v, want %+v", got, want)
		}
	}
	assertCrowdedOperatorPath(t, host, []semreg.AssetID{first[0].AssetID, first[1].AssetID, remote}, eastAssignment, solarAssignment,
		len(protocolIIRelations())+len(topologyRelations(t, first[1])))
}

const crowdedFiller semreg.SourceID = "source:filler"

func startCrowdedPVHost(t *testing.T, configs []semdriver.Config, port *serialReplay) (protocolIIHost, <-chan startObservation, *runtime.OwnedPublication, semreg.AssetID) {
	t.Helper()
	ctx, state := managedStepContext(t), t.TempDir()
	instances := make([]life.InstanceConfig, 0, len(configs))
	stopped := make([]life.ControlInstance, 0, len(configs))
	for _, config := range configs {
		key := semdriver.InstanceKey(config.Instance)
		ref := life.Ref{Driver: modbusKind, Instance: key}
		instances = append(instances, life.InstanceConfig{Driver: ref.Driver, Instance: key, Enabled: true, Config: config,
			Asset: semreg.AssetID("asset:" + config.Instance)})
		stopped = append(stopped, life.ControlInstance{InstanceID: ref.ID()})
	}
	// Seed stopped desired states so setup consumes none of the startup budget.
	lifecycle := filepath.Join(state, "lifecycle")
	if err := os.Mkdir(lifecycle, 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := life.OpenFileStore(lifecycle)
	if err != nil {
		t.Fatal(err)
	}
	_, err = store.Register(ctx, stopped)
	store.Close()
	store.Release()
	if err != nil {
		t.Fatal(err)
	}

	// The installation contributes one cut member. Each filler home needs only
	// a source descriptor to contribute one more real committed snapshot.
	homes := make([]semreg.AssetID, graph.MaxCutMembers)
	batches := make([]semreg.PublicationBatch, len(homes))
	source := sunSpecSource(semreg.PublicationBatch{SourceID: crowdedFiller, ObservedAt: receipttime.At(time.Now())}, "test")
	for i := range homes {
		homes[i] = semreg.AssetID(fmt.Sprintf("asset:filler:%d", i))
		batches[i] = semreg.PublicationBatch{AssetID: homes[i], SourceID: crowdedFiller, SourceUpserts: []semreg.SourceDescriptor{source}}
	}
	options := managedHostOptions(ctx, 512)
	options.HostPublicationGrants = []runtime.HostPublicationGrant{{Source: crowdedFiller, Assets: homes}}
	started := make(chan startObservation, len(configs))
	factory := crowdedPVFactory{
		protocolIIHostFactory{inspectedFactory{Factory: new(Factory), started: started}, map[semdriver.InstanceKey]*serialReplay{"east": port}},
		sunSpecRTUImage(t, 103, 350, true),
	}
	rt, err := runtime.OpenHost(ctx, life.Installation{Key: "installation.test", Bridge: "bridge.test", StateDir: state, Instances: instances},
		options, factory)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := rt.Close(managedStepContext(t)); err != nil {
			t.Error(err)
		}
	})
	if err := rt.Start(ctx); err != nil {
		t.Fatal(err)
	}
	publisher, err := rt.OpenOwnedPublication(ctx, crowdedFiller)
	if err != nil {
		t.Fatal(err)
	}
	add, err := publisher.Stage(ctx, batches...)
	if err != nil {
		t.Fatal(err)
	}
	if err := add.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return protocolIIHost{Runtime: rt, starts: map[semdriver.InstanceKey]startObservation{}}, started, publisher, homes[0]
}

type crowdedPVFactory struct {
	protocolIIHostFactory
	image []uint16
}

func (f crowdedPVFactory) Construct(ctx context.Context, plan semdriver.InstancePlan) (semdriver.Instance, error) {
	if plan.Instance != "solar-east" {
		return f.protocolIIHostFactory.Construct(ctx, plan)
	}
	instance, err := f.Factory.Construct(ctx, plan)
	if err != nil {
		return nil, err
	}
	solar := instance.(*sunSpecRTUInstance)
	solar.open = func(cfg modbus.RTUProductionConfig) (sunSpecRTUEndpoint, error) {
		return &sunSpecRTUTestEndpoint{admission: cfg.Admission, image: f.image, generation: 1}, nil
	}
	return inspectedInstance{Instance: instance, started: f.started}, nil
}

func startCrowdedPV(t *testing.T, host protocolIIHost, config semdriver.Config, started <-chan startObservation) semreg.Snapshot {
	t.Helper()
	instance := semdriver.InstanceKey(config.Instance)
	host.setDesired(t, instance, life.MethodStart, life.ObservedRunning)
	select {
	case start := <-started:
		if start.err != nil {
			t.Fatal(start.err)
		}
		host.starts[instance] = start
	default:
		t.Fatalf("%s has no start observation", instance)
	}
	return host.assetOf(t, instance, semreg.AssetID("asset:"+config.Instance))
}

func assertCrowdedOperatorPath(t *testing.T, host protocolIIHost, assets []semreg.AssetID, east, solar semreg.RelationInstance, want int) {
	t.Helper()
	ctx := managedStepContext(t)
	view, err := host.Tree().Capture(ctx, tree.CutOptions{Filter: semdriver.Filter{Assets: assets}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = view.Close() }()
	walk, err := view.Traverse(ctx, graph.TraversalRequest{Entry: graph.EntryPoint{Kind: graph.EntryResource, Resource: east.From},
		Planes: []graph.PlaneID{graph.PlanePhysical}, Direction: graph.DirectionOutgoing, Depth: 8, PageSize: 256})
	if err != nil {
		t.Fatal(err)
	}
	if len(walk.Page.Relations) != want {
		t.Fatalf("the scoped walk followed %d relations, want %d", len(walk.Page.Relations), want)
	}
	joined := make(map[semreg.ResourceID]bool)
	for _, relation := range walk.Page.Relations {
		if relation.State != semreg.LinkQualified {
			t.Fatalf("the scoped walk follows %+v", relation)
		}
		if relation.AssetID == assets[2] && relation.Definition == east.Definition && relation.From == east.From {
			joined[relation.To] = true
		}
	}
	if !joined[east.To] || !joined[solar.To] {
		t.Fatal("the scoped walk missed a remote operator assignment")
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
