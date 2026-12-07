package driver

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"testing"

	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/life"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func TestManagedChargerGraphsStayIndependentAcrossOpenOrder(t *testing.T) {
	instances := []life.InstanceConfig{
		scopedChargerConfig(t, "evse-a"),
		scopedChargerConfig(t, "evse-b"),
		scopedChargerConfig(t, "evse-c"),
	}
	state := t.TempDir()
	first := collectChargerGraphs(t, instances, state)
	slices.Reverse(instances)
	fresh := collectChargerGraphs(t, instances, t.TempDir())
	reopened := collectChargerGraphs(t, instances, state)
	if !reflect.DeepEqual(first, reopened) {
		t.Fatalf("reopened instance graphs changed: %v vs %v", first, reopened)
	}
	for instance, graph := range first {
		if !reflect.DeepEqual(fresh[instance].kinds, graph.kinds) {
			t.Fatalf("fresh reverse graph for %s changed: %v vs %v", instance, fresh[instance], graph)
		}
	}
}

func scopedChargerConfig(t *testing.T, name string) life.InstanceConfig {
	t.Helper()
	config := gen3CurrentTestConfig(t)
	config.Instance = name
	config.Transport = json.RawMessage(`{"serial_path":"/dev/synthetic-` + name + `"}`)
	var options factoryOptions
	if err := json.Unmarshal(config.Options, &options); err != nil {
		t.Fatal(err)
	}
	options.TeslaHSC.Charger.Endpoint = name
	var err error
	config.Options, err = json.Marshal(map[string]*gen3Options{"tesla_gen3_hsc": options.TeslaHSC})
	if err != nil {
		t.Fatal(err)
	}
	return life.InstanceConfig{Driver: modbusKind, Instance: semdriver.InstanceKey(name), Enabled: true, Config: config}
}

type chargerGraphShape struct {
	kinds map[semreg.DefinitionID]int
	ids   map[semreg.ResourceID]semreg.DefinitionID
}

func collectChargerGraphs(t *testing.T, instances []life.InstanceConfig, state string) map[semdriver.InstanceKey]chargerGraphShape {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), managedHostTestTimeout)
	defer cancel()
	factory := mixedReplayFactory{Factory: new(Factory), started: make(chan mixedStart, len(instances))}
	host, err := runtime.OpenHost(ctx, life.Installation{Key: "installation.test", Bridge: "bridge.test", StateDir: state, Instances: instances}, managedHostOptions(ctx, 0), factory)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := host.Close(context.Background()); err != nil {
			t.Error(err)
		}
	}()
	if err := host.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := host.WaitInitial(ctx); err != nil {
		t.Fatal(err)
	}
	graphs := make(map[semdriver.InstanceKey]chargerGraphShape)
	owners := make(map[semreg.ResourceID]semdriver.InstanceKey)
	for range instances {
		step := managedStepContext(t)
		select {
		case start := <-factory.started:
			if start.err != nil {
				t.Fatalf("%s: %v", start.name, start.err)
			}
			graph := inspectChargerGraph(t, step, start)
			for id := range graph.ids {
				if old, duplicate := owners[id]; duplicate {
					t.Fatalf("charger instances %s and %s share resource %s", old, start.name, id)
				}
				owners[id] = start.name
			}
			graphs[start.name] = graph
		case <-step.Done():
			t.Fatal(step.Err())
		}
	}
	return graphs
}

func inspectChargerGraph(t *testing.T, ctx context.Context, start mixedStart) chargerGraphShape {
	t.Helper()
	mixedRequireFacts(t, ctx, start.session, "evse.limit.allocated_current", "evse.limit.configured_current")
	stamp, err := start.session.Prepare(nil)
	if err != nil {
		t.Fatal(err)
	}
	cut, err := start.session.SemanticInput().Capture(ctx, semdriver.Filter{Assets: []semreg.AssetID{stamp.AssetID}})
	if err != nil {
		t.Fatal(err)
	}
	want := map[semreg.DefinitionID]int{"resource.charging_station": 1, "resource.evse": 1, "resource.connector": 1}
	shape := chargerGraphShape{ids: make(map[semreg.ResourceID]semreg.DefinitionID), kinds: make(map[semreg.DefinitionID]int)}
	if len(cut.Snapshots) != 1 {
		t.Fatalf("%s captured %d assets, want one", start.name, len(cut.Snapshots))
	}
	snapshot := cut.Snapshots[0]
	resources := make(map[semreg.DefinitionID]semreg.Resource)
	for _, resource := range snapshot.Resources {
		if _, selected := want[resource.Kind]; !selected {
			t.Fatalf("%s unexpected resource kind: %s", start.name, resource.Kind)
		}
		shape.ids[resource.ResourceID] = resource.Kind
		shape.kinds[resource.Kind]++
		resources[resource.Kind] = resource
	}
	if !reflect.DeepEqual(want, shape.kinds) {
		t.Fatalf("%s graph = %v, want %v", start.name, shape.kinds, want)
	}
	station, evse, connector := resources["resource.charging_station"], resources["resource.evse"], resources["resource.connector"]
	assertChargerGraphAnchor(t, station, "station-east", "")
	assertChargerGraphAnchor(t, evse, "evse-east", station.ResourceID)
	assertChargerGraphAnchor(t, connector, "1", evse.ResourceID)
	assertChargerGraphLinks(t, snapshot, station.ResourceID, evse.ResourceID, connector.ResourceID)
	return shape
}

func assertChargerGraphAnchor(t *testing.T, resource semreg.Resource, slot string, parent semreg.ResourceID) {
	t.Helper()
	anchor := resource.Anchor
	class := semreg.AnchorEquipment
	if parent != "" {
		class = semreg.AnchorComponent
	}
	if resource.State != semreg.ResourceCurrent || anchor.Basis != semreg.AnchorOperatorSlot ||
		anchor.Class != class || anchor.Slot == nil || *anchor.Slot != slot ||
		(parent == "" && anchor.Parent != nil) || (parent != "" && (anchor.Parent == nil || *anchor.Parent != parent)) {
		t.Fatalf("%s resource = %+v, want current %s slot %q parent %q", resource.Kind, resource, class, slot, parent)
	}
}

func assertChargerGraphLinks(t *testing.T, snapshot semreg.Snapshot, station, evse, connector semreg.ResourceID) {
	t.Helper()
	pack := semreg.PackRef{ID: "helianthus.pack.evse", Version: "1.0.0"}
	relations := map[semreg.ElementRef][2]semreg.ResourceID{
		semreg.PackElement(semreg.DefinitionRef{Pack: pack, ID: "evse.relation.asset_evse", Version: "1.0.0"}):     {station, evse},
		semreg.PackElement(semreg.DefinitionRef{Pack: pack, ID: "evse.relation.evse_connector", Version: "1.0.0"}): {evse, connector},
	}
	for _, relation := range snapshot.Relations {
		link, ok := relations[relation.Definition]
		if !ok || relation.From != link[0] || relation.To != link[1] ||
			relation.State != semreg.LinkQualified || relation.BasisClass != semreg.RelationConfiguration {
			t.Fatalf("unexpected charger relation: %+v", relation)
		}
		delete(relations, relation.Definition)
	}
	if len(relations) != 0 {
		t.Fatalf("missing charger relations: %v", relations)
	}
	links := slices.DeleteFunc(slices.Clone(snapshot.IdentityLinks), func(link semreg.IdentityLink) bool {
		return link.State == semreg.LinkWithdrawn
	})
	bindings := slices.DeleteFunc(slices.Clone(snapshot.Bindings), func(binding semreg.NativeBinding) bool {
		return binding.State != semreg.BindingCurrent
	})
	sources := slices.DeleteFunc(slices.Clone(snapshot.Sources), func(source semreg.SourceDescriptor) bool {
		return source.State != semreg.SourceCurrent
	})
	if len(links) != 1 || len(bindings) != 1 || len(sources) != 1 {
		t.Fatalf("expected one live station identity link, binding and source, got %d/%d/%d", len(links), len(bindings), len(sources))
	}
	link, binding, source := links[0], bindings[0], sources[0]
	if link.Resource == nil || *link.Resource != station || link.State != semreg.LinkQualified ||
		link.AssetID != snapshot.AssetID || link.BindingID != binding.BindingID || link.Key != nil || len(link.Basis) == 0 ||
		binding.AssetID != snapshot.AssetID || binding.State != semreg.BindingCurrent ||
		binding.SourceID != source.SourceID || binding.SourceEpochID != source.SourceEpochID ||
		source.State != semreg.SourceCurrent || source.ProtocolID != "modbus_fc100" {
		t.Fatalf("unexpected charger identity path: link=%+v binding=%+v source=%+v", link, binding, source)
	}
}
