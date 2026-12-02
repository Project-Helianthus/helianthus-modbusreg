package driver

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"testing"
	"time"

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
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	factory := mixedReplayFactory{Factory: new(Factory), started: make(chan mixedStart, len(instances))}
	host, err := runtime.OpenHost(ctx, life.Installation{Key: "installation.test", Bridge: "bridge.test", StateDir: state, Instances: instances}, runtime.HostOptions{}, factory)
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
		select {
		case start := <-factory.started:
			if start.err != nil {
				t.Fatalf("%s: %v", start.name, start.err)
			}
			graph := inspectChargerGraph(t, ctx, start)
			for id := range graph.ids {
				if old, duplicate := owners[id]; duplicate {
					t.Fatalf("charger instances %s and %s share resource %s", old, start.name, id)
				}
				owners[id] = start.name
			}
			graphs[start.name] = graph
		case <-ctx.Done():
			t.Fatal(ctx.Err())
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
	for _, snapshot := range cut.Snapshots {
		for _, resource := range snapshot.Resources {
			if _, selected := want[resource.Kind]; !selected {
				continue
			}
			shape.ids[resource.ResourceID] = resource.Kind
			shape.kinds[resource.Kind]++
		}
	}
	if !reflect.DeepEqual(want, shape.kinds) {
		t.Fatalf("%s graph = %v, want %v", start.name, shape.kinds, want)
	}
	return shape
}
