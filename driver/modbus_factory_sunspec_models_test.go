package driver

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-modbusreg/sunspec"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/life"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func TestManagedSunSpecAcquiresDeclaredDERModels(t *testing.T) {
	listener := mixedReplayListener(t)
	config := semdriver.Config{
		Instance: "sunspec-der",
		Enabled:  true,

		Transport: mixedReplayTransport(t, listener),
		Options:   json.RawMessage(`{"label":"synthetic-der","family":"sunspec","sunspec_models":[1,713]}`),
	}
	factory := new(Factory)
	plans, err := factory.Plan(config)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	instance, err := factory.Construct(ctx, plans[0])
	if err != nil {
		t.Fatal(err)
	}
	access, err := openTCPRegisterAccess(ctx, instance.(*sunSpecInstance).config, config.Instance)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = access.endpoint.Close() })
	peer, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = peer.Close() })

	image := make([]uint16, 81)
	copy(image, []uint16{0x5375, 0x6e53, 1, 66})
	copy(image[70:], []uint16{713, 7})
	image[79] = 0xffff
	var requests atomic.Int32
	go serveSunSpecRegisters(peer, image, &requests)
	snapshot, err := access.sunSpecChain(ctx, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	for id, length := range map[uint16]uint16{1: 66, 713: 7} {
		block := snapshot.ByModelID(id)
		if len(block) != 1 {
			t.Fatalf("model %d occurrences = %d, want one", id, len(block))
		}
		key, ok := block[0].DecoderKey()
		want := sunspec.DecoderKey{ModelID: id, ModelLength: length, SchemaRevision: sunspec.ModelsRevisionV2}
		if !ok || key != want {
			t.Fatalf("model %d decoder = %+v, %t, want %+v", id, key, ok, want)
		}
	}
}

func TestManagedSunSpecPublishesDEROnlyPower(t *testing.T) {
	listener := mixedReplayListener(t)
	config := sunSpecTestConfig(mixedReplayTransport(t, listener))
	var options tcpOptions
	if err := json.Unmarshal(config.Options, &options); err != nil {
		t.Fatal(err)
	}
	options.SunSpecModels = []uint16{1, 701}
	options.Meter, options.Storage = nil, nil
	options.PV.Freshness.FreshForNS = "60000000000"
	options.PV.Freshness.RetainForNS = "120000000000"

	encoded, err := json.Marshal(options)
	if err != nil {
		t.Fatal(err)
	}
	config.Options = encoded
	image := managedDERPowerImage(t)
	go func() {
		peer, err := listener.Accept()
		if err != nil {
			return
		}
		defer func() { _ = peer.Close() }()
		var requests atomic.Int32
		serveSunSpecRegisters(peer, image, &requests)
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	started := make(chan startObservation, 1)
	host, err := runtime.OpenHost(ctx, life.Installation{
		Key: "installation.test", Bridge: "bridge.test", StateDir: t.TempDir(),
		Instances: []life.InstanceConfig{{Driver: modbusKind, Instance: semdriver.InstanceKey(config.Instance), Enabled: true, Config: config}},
	}, runtime.HostOptions{}, inspectedFactory{Factory: new(Factory), started: started})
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
	case observed := <-started:
		if observed.err != nil {
			t.Fatal(observed.err)
		}
		assertManagedDERPower(t, ctx, observed.session)
	default:
		t.Fatal("configured SunSpec publisher did not start")
	}
}

func managedDERPowerImage(t *testing.T) []uint16 {
	t.Helper()
	registry, err := sunspec.NewStandardSunSpecDecoderRegistry(sunspec.ModelsRevisionV2)
	if err != nil {
		t.Fatal(err)
	}
	image := make([]uint16, 227)
	copy(image, []uint16{0x5375, 0x6e53, 1, 66})
	for offset, value := range map[int]string{4: "Synthetic maker", 20: "DER fixture", 44: "1.0", 52: "synthetic"} {
		for index, b := range []byte(value) {
			image[offset+index/2] |= uint16(b) << (8 * (1 - uint(index%2)))
		}
	}
	image[68], image[70], image[71], image[225] = 0x8000, 701, 153, 0xffff
	key := sunspec.DecoderKey{ModelID: 701, ModelLength: 153, SchemaRevision: sunspec.ModelsRevisionV2}
	for name, word := range map[string]uint16{"ACType": 2, "W": 0xffe2, "W_SF": 0} {
		point, _, ok := registry.FixedPointLayout(key, "sunspec.der.v2.701."+name)
		if !ok || point.WordWidth != 1 {
			t.Fatalf("no exact Model 701 fixture layout for %s", name)
		}
		image[70+point.WordOffset] = word
	}
	return image
}

func assertManagedDERPower(t *testing.T, ctx context.Context, session semdriver.Session) {
	t.Helper()
	cut, err := session.SemanticInput().Capture(ctx, semdriver.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	digest := semreg.Digest(fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(sunspec.ModelsRevisionV2))))
	for _, snapshot := range cut.Snapshots {
		for _, source := range snapshot.Sources {
			if source.ProtocolID != "modbus.sunspec" || source.State != semreg.SourceCurrent || source.RegistryEvidence.Digest != digest {
				continue
			}
			for _, fact := range snapshot.Facts {
				for _, candidate := range fact.Candidates {
					if candidate.Value == nil {
						continue
					}
					value := candidate.Value.Quantity
					if candidate.Key.FactID == "pv.ac.aggregate_active_power" && value != nil && value.Unit == "unit.watt" &&
						value.Number.Coefficient == "-3" && value.Number.Exponent10 == 1 {
						return
					}
				}
			}
		}
	}
	t.Fatal("host cut omitted signed Model 701 power under the V2 SunSpec source")
}
