package driver

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"os"
	"testing"
	"time"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/evse/reader"
	"github.com/Project-Helianthus/helianthus-modbusreg/tesla"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/life"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func TestManagedChargerPublishesLifetimeEnergyOnItsStation(t *testing.T) {
	const lifetime = tesla.FC100OperationWCGetLifetimeStats
	data, err := os.ReadFile("replay/testdata/newfeeds.json")
	if err != nil {
		t.Fatal(err)
	}
	var vectors struct {
		Station struct {
			StationSlot  string `json:"station_slot"`
			Request      string `json:"request_payload_hex"`
			Terminal     string `json:"terminal_payload_hex"`
			Publications map[semreg.DefinitionID]semreg.Quantity
		} `json:"station_lifetime_energy"`
	}
	if err := json.Unmarshal(data, &vectors); err != nil {
		t.Fatal(err)
	}
	vector := vectors.Station
	terminal, err := hex.DecodeString(vector.Terminal)
	if err != nil {
		t.Fatal(err)
	}
	config := gen3CurrentTestConfig(t)
	var options factoryOptions
	if err := json.Unmarshal(config.Options, &options); err != nil {
		t.Fatal(err)
	}
	hsc := options.TeslaHSC
	hsc.Graph.Station = vector.StationSlot
	hsc.Charger.Version = "26.42.0"
	hsc.Charger.ProvisionalReadbackQualified = false
	hsc.Charger.Operations = []tesla.FC100Operation{lifetime}
	hsc.Charger.Windows = map[tesla.FC100Operation]tesla.Gen3ReadWindow{lifetime: {Freshness: time.Minute, Retention: time.Hour}}
	hsc.Charger.PollInterval = time.Hour
	config.Options, err = json.Marshal(map[string]*gen3Options{"tesla_gen3_hsc": hsc})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	factory := gen3ReplayFactory{
		Factory: new(Factory), started: make(chan gen3ReplayStart, 1), endpoints: make(chan *gen3CurrentReplay, 1),
		response: func(req modbus.PrivateFunctionRequest) ([]byte, bool) {
			return terminal, req.FunctionCode() == 100 && hex.EncodeToString(req.Payload()) == vector.Request
		},
	}
	host, err := runtime.OpenHost(ctx, life.Installation{
		Key: "installation.test", Bridge: "bridge.test", StateDir: t.TempDir(),
		Instances: []life.InstanceConfig{{Driver: modbusKind, Instance: semdriver.InstanceKey(config.Instance), Enabled: true, Config: config}},
	}, runtime.HostOptions{}, factory)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := host.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	if err := host.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := host.WaitInitial(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case started := <-factory.started:
		if started.err != nil {
			t.Fatal(started.err)
		}
		checkManagedStationEnergy(t, ctx, started.session.SemanticInput(), vector.StationSlot, vector.Publications)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	select {
	case endpoint := <-factory.endpoints:
		if endpoint.requests.Load() != 1 || endpoint.writes.Load() != 0 {
			t.Fatalf("station lifetime read sent %d exchanges and %d writes", endpoint.requests.Load(), endpoint.writes.Load())
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func checkManagedStationEnergy(t *testing.T, ctx context.Context, input semdriver.SemanticInput, stationSlot string, want map[semreg.DefinitionID]semreg.Quantity) {
	t.Helper()
	if len(want) != 2 {
		t.Fatalf("station energy vector has %d values, want 2", len(want))
	}
	poll := time.NewTicker(5 * time.Millisecond)
	defer poll.Stop()
	for {
		cut, err := input.Capture(ctx, semdriver.Filter{})
		if err != nil {
			t.Fatal(err)
		}
		if matchesManagedStationEnergy(t, cut, stationSlot, want) {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-poll.C:
		}
	}
}

func matchesManagedStationEnergy(t *testing.T, cut semdriver.SemanticCut, stationSlot string, want map[semreg.DefinitionID]semreg.Quantity) bool {
	t.Helper()
	got := make(map[semreg.DefinitionID]bool, len(want))
	for _, snapshot := range cut.Snapshots {
		var station semreg.ResourceID
		for _, resource := range snapshot.Resources {
			if resource.Kind != reader.KindStation {
				continue
			}
			if station != "" || resource.Anchor.Class != semreg.AnchorEquipment ||
				resource.Anchor.Basis != semreg.AnchorOperatorSlot || resource.Anchor.Parent != nil ||
				resource.Anchor.Slot == nil || *resource.Anchor.Slot != stationSlot {
				t.Fatalf("unexpected station anchor: %+v", resource)
			}
			station = resource.ResourceID
		}
		for _, fact := range snapshot.Facts {
			expected, wanted := want[fact.Key.FactID]
			if !wanted {
				continue
			}
			if station == "" || len(fact.Key.Dimensions) != 1 || len(fact.Candidates) != 1 || got[fact.Key.FactID] {
				t.Fatalf("station lifetime scope or candidate multiplicity: %+v", fact)
			}
			dimension := fact.Key.Dimensions[0]
			candidate := fact.Candidates[0]
			if dimension.ID != "evse.dimension.asset" || dimension.Value.Text == nil || *dimension.Value.Text != string(station) ||
				candidate.Value == nil || candidate.Value.Quantity == nil || *candidate.Value.Quantity != expected ||
				len(candidate.Evidence) == 0 || candidate.Evidence[0].Kind != "native.tesla.wc3.lifetime_statistics" {
				t.Fatalf("station %s lifetime evidence = %+v, want %+v", station, candidate, expected)
			}
			got[fact.Key.FactID] = true
		}
	}
	return len(got) == len(want)
}
