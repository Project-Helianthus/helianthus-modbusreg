package replay

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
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
	vector := loadNewFeedVectors(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)

	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	replies := make(chan []sunSpecReplayRead, 1)
	image := meterFeedImage(t, vector.Meter.Points)
	go serveSunSpecReplayPhases(ctx, listener, 40000, image,
		[]sunSpecReplayPhase{{revision: "1", expected: make([]sunSpecReplayRead, len(vector.Meter.Reads))}}, replies)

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
	session := startManagedFeed(t, ctx, config)
	verifyManagedFeed(t, ctx, session, "meter", vector.Meter.Publications)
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

func awaitManagedFeed(t *testing.T, ctx context.Context, session semdriver.Session, want map[string]string) map[string]string {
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
						t.Fatalf("multiple managed values for %s", id)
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
			t.Fatalf("incomplete managed publication: %v", values)
		case <-ticks.C:
		}
	}
}

type managerFeedVector struct {
	WireUnit     byte `json:"wire_unit"`
	Unit         byte
	Exchanges    []struct{ Request, Response string }
	Publications map[string]string
}

type newFeedVectors struct {
	Meter         meterFeedVector
	Manager       managerFeedVector
	BatteryLimits []batteryLimitVector `json:"battery_limits"`
}

func loadNewFeedVectors(t *testing.T) newFeedVectors {
	t.Helper()
	raw, err := os.ReadFile("testdata/newfeeds.json")
	if err != nil {
		t.Fatal(err)
	}
	var vectors newFeedVectors
	if err := json.Unmarshal(raw, &vectors); err != nil {
		t.Fatal(err)
	}
	return vectors
}

func startManagedFeed(t *testing.T, ctx context.Context, config semdriver.Config) semdriver.Session {
	t.Helper()
	return startManagedFeedWithOptions(t, ctx, config, runtime.HostOptions{})
}

func startManagedFeedWithOptions(t *testing.T, ctx context.Context, config semdriver.Config, options runtime.HostOptions) semdriver.Session {
	t.Helper()
	factory := sunSpecReplaySessionFactory{
		Factory: new(modbus.Factory), ready: make(chan semdriver.Session, 1), stopped: make(chan semdriver.CloseReport, 1),
	}
	installation := life.Installation{Key: "installation.test", Bridge: "bridge.test", StateDir: t.TempDir(),
		Instances: []life.InstanceConfig{{Driver: "modbusreg", Instance: semdriver.InstanceKey(config.Instance), Enabled: true, Config: config}}}
	host, err := runtime.OpenHost(ctx, installation, options, factory)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := host.Close(closeCtx); err != nil {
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
	case session := <-factory.ready:
		return session
	case <-ctx.Done():
		t.Fatal(ctx.Err())
		return nil
	}
}

func verifyManagedFeed(t *testing.T, ctx context.Context, session semdriver.Session, source string, want map[string]string) {
	t.Helper()
	got := awaitManagedFeed(t, ctx, session, want)
	if err := compareSessionOutputs(source, []string{"publications"}, publicationClass(t, want), publicationClass(t, got), nil); err != nil {
		t.Fatal(err)
	}
}

func TestManagedEnergyManagerPublishesQualifiedSiteFacts(t *testing.T) {
	vector := loadNewFeedVectors(t).Manager
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)

	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	replies := make(chan error, 1)
	go func() {
		peer, err := listener.Accept()
		if err != nil {
			replies <- err
			return
		}
		defer func() { _ = peer.Close() }()
		deadline, _ := ctx.Deadline()
		if err := peer.SetDeadline(deadline); err != nil {
			replies <- err
			return
		}
		replies <- serveManagerFeed(peer, vector)
		_, _ = io.Copy(io.Discard, peer)
	}()

	config := sunSpecReplayConfig(t, listener, vector.Unit, time.Hour)
	config.Instance = "site-manager"
	config.Options = json.RawMessage(fmt.Sprintf(`{
		"label":"Site manager","family":"huawei.emma","units":[%d],
		"pacing":{"cycle":3600000000000,"backoff_floor":1000000000,"backoff_ceiling":30000000000},
		"pv":{"system":"solar-east","freshness":{"policy_id":"test.manager","version":"1.0.0",
		   "fresh_for_ns":"60000000000","retain_for_ns":"120000000000","max_wall_uncertainty_ns":"0"}},
		"huawei_storage":{"emma_site":"battery-east","freshness":{"policy_id":"test.manager","version":"1.0.0",
		   "fresh_for_ns":"60000000000","retain_for_ns":"120000000000","max_wall_uncertainty_ns":"0"}}
	}`, vector.Unit))
	session := startManagedFeed(t, ctx, config)
	select {
	case err := <-replies:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	verifyManagedFeed(t, ctx, session, "energy-manager", vector.Publications)
}

func serveManagerFeed(peer net.Conn, vector managerFeedVector) error {
	for index, exchange := range vector.Exchanges {
		header := make([]byte, 7)
		if _, err := io.ReadFull(peer, header); err != nil {
			return err
		}
		size := int(binary.BigEndian.Uint16(header[4:6])) - 1
		if binary.BigEndian.Uint16(header[2:4]) != 0 || header[6] != vector.WireUnit || size != len(exchange.Request)/2 {
			return fmt.Errorf("exchange %d: unexpected request header %x", index, header)
		}
		request := make([]byte, size)
		if _, err := io.ReadFull(peer, request); err != nil {
			return err
		}
		if hex.EncodeToString(request) != exchange.Request {
			return fmt.Errorf("exchange %d: request %x, want %s", index, request, exchange.Request)
		}
		response, err := hex.DecodeString(exchange.Response)
		if err != nil {
			return err
		}
		binary.BigEndian.PutUint16(header[4:6], uint16(1+len(response)))
		if _, err := peer.Write(append(header, response...)); err != nil {
			return err
		}
	}
	return nil
}
