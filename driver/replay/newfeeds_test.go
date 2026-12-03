package replay

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"slices"
	"testing"
	"time"

	modbus "github.com/Project-Helianthus/helianthus-modbusreg/driver"
	"github.com/Project-Helianthus/helianthus-modbusreg/internal/sunspecfixture"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/life"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

type meterFeedVector struct {
	Unit         byte
	Position     uint32
	Points       map[string][]uint16
	Reads        [][2]uint16
	Publications map[string]string
}

func TestManagedMeterPublishesQualifiedQuantities(t *testing.T) {
	raw, err := os.ReadFile("testdata/newfeeds.json")
	if err != nil {
		t.Fatal(err)
	}
	var vector struct{ Meter meterFeedVector }
	if err := json.Unmarshal(raw, &vector); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	replies := make(chan []sunSpecReplayRead, 1)
	image := meterFeedImage(t, vector.Meter.Points)
	go serveSunSpecReplayPhases(ctx, listener, 40000, image,
		[]sunSpecReplayPhase{{revision: "1", expected: make([]sunSpecReplayRead, len(vector.Meter.Reads))}}, replies)

	factory := sunSpecReplaySessionFactory{
		Factory: new(modbus.Factory), ready: make(chan semdriver.Session, 1), stopped: make(chan semdriver.CloseReport, 1),
	}
	config := sunSpecReplayConfig(t, listener, vector.Meter.Unit, time.Hour)
	config.Instance = "site-meter"
	config.Options = json.RawMessage(fmt.Sprintf(`{
		"label":"Site meter","family":"sunspec","units":[%d],
		"pacing":{"cycle":3600000000000,"backoff_floor":1000000000,"backoff_ceiling":30000000000},
		"meter":{"site":"site-one","grid_connections":["grid-one"],
			"meters":[{"position":%d,"role":"grid_connection","grid_connection":"grid-one"}],
			"freshness":{"policy_id":"test.meter","version":"1.0.0","fresh_for_ns":"60000000000",
			  "retain_for_ns":"120000000000","max_wall_uncertainty_ns":"0"}}
	}`, vector.Meter.Unit, vector.Meter.Position))
	installation := life.Installation{Key: "installation.test", Bridge: "bridge.test", StateDir: t.TempDir(),
		Instances: []life.InstanceConfig{{Driver: "modbusreg", Instance: "site-meter", Enabled: true, Config: config}}}
	host, err := runtime.OpenHost(ctx, installation, runtime.HostOptions{}, factory)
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
	select {
	case session := <-factory.ready:
		got := awaitMeterFeed(t, ctx, session, vector.Meter.Publications)
		if err := compareSessionOutputs("meter", []string{"publications"},
			publicationClass(t, vector.Meter.Publications), publicationClass(t, got), nil); err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	select {
	case reads := <-replies:
		addresses := make([][2]uint16, 0, len(reads))
		for _, read := range reads {
			if read.Unit != vector.Meter.Unit || read.Function != 3 || read.Words == "" {
				t.Fatalf("unexpected meter read: %+v", read)
			}
			addresses = append(addresses, [2]uint16{read.Offset, read.Quantity})
		}
		if !slices.Equal(addresses, vector.Meter.Reads) {
			t.Fatalf("meter read ranges = %v, want %v", addresses, vector.Meter.Reads)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func meterFeedImage(t *testing.T, points map[string][]uint16) []byte {
	t.Helper()
	registry := sunspecfixture.Registry(t)
	words := []uint16{0x5375, 0x6e53}
	words = append(words, sunspecfixture.CommonWords(t, registry, "Synthetic", "Site meter", "Fixture")...)
	words = append(words, sunspecfixture.ModelWords(t, registry, 203, 105, points)...)
	words = append(words, 0xffff, 0)
	image := make([]byte, 2*len(words))
	for index, word := range words {
		binary.BigEndian.PutUint16(image[index*2:], word)
	}
	return image
}

func awaitMeterFeed(t *testing.T, ctx context.Context, session semdriver.Session, want map[string]string) map[string]string {
	t.Helper()
	ticks := time.NewTicker(5 * time.Millisecond)
	defer ticks.Stop()
	for {
		cut, err := session.SemanticInput().Capture(ctx, semdriver.Filter{})
		if err != nil {
			t.Fatal(err)
		}
		values := make(map[string]string)
		for _, snapshot := range cut.Snapshots {
			for _, fact := range snapshot.Facts {
				id := string(fact.Key.FactID)
				if _, ok := want[id]; !ok {
					continue
				}
				for _, candidate := range fact.Candidates {
					if candidate.Value == nil {
						continue
					}
					if _, duplicate := values[id]; duplicate {
						t.Fatalf("multiple meter values for %s", id)
					}
					values[id] = sunSpecPhysicalValue(t, *candidate.Value)
				}
			}
		}
		if len(values) == len(want) {
			return values
		}
		select {
		case <-ctx.Done():
			t.Fatalf("incomplete meter publication: %v", values)
		case <-ticks.C:
		}
	}
}
