package driver

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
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
		Options:   json.RawMessage(`{"label":"synthetic-der","family":"sunspec","sunspec_models":[1,120,713]}`),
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

	image := make([]uint16, 126)
	copy(image, []uint16{0x5375, 0x6e53, 1, 66})
	copy(image[70:], []uint16{120, 26})
	copy(image[98:], []uint16{713, 7})
	copy(image[107:], []uint16{713, 6})
	copy(image[115:], []uint16{715, 7})
	image[124] = 0xffff
	var requests atomic.Int32
	go serveSunSpecRegisters(peer, image, &requests)
	snapshot, err := access.sunSpecChain(ctx, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(snapshot.RawWords(), image) {
		t.Fatal("snapshot did not retain the full wire image")
	}
	for _, test := range []struct {
		key         sunspec.DecoderKey
		occurrences int
	}{
		{sunspec.DecoderKey{ModelID: 1, ModelLength: 66, SchemaRevision: sunspec.ModelsRevisionV2}, 1},
		{sunspec.DecoderKey{ModelID: 120, ModelLength: 26, SchemaRevision: sunspec.ModelsRevisionV1}, 1},
		{sunspec.DecoderKey{ModelID: 713, ModelLength: 7, SchemaRevision: sunspec.ModelsRevisionV2}, 2},
		{sunspec.DecoderKey{ModelID: 715}, 1},
	} {
		block := snapshot.ByModelID(test.key.ModelID)
		if len(block) != test.occurrences {
			t.Fatalf("model %d occurrences = %d, want %d", test.key.ModelID, len(block), test.occurrences)
		}
		for index, occurrence := range block {
			key, ok := occurrence.DecoderKey()
			wantKey := test.key.SchemaRevision != "" && index == 0
			if ok != wantKey || (ok && key != test.key) {
				t.Fatalf("model %d occurrence %d decoder = %+v, %t, want %+v, %t", test.key.ModelID, index, key, ok, test.key, wantKey)
			}
		}
	}
}

func TestManagedSunSpecDefaultsWithoutDeclaredModels(t *testing.T) {
	for _, options := range []string{
		`{"label":"synthetic","family":"sunspec"}`,
		`{"label":"synthetic","family":"sunspec","sunspec_models":[]}`,
	} {
		config := semdriver.Config{
			Instance: "sunspec-default", Enabled: true,
			Transport: json.RawMessage(`{"endpoint":"tcp://example.invalid:502","dial_timeout":1000000000}`),
			Options:   json.RawMessage(options),
		}
		factory := new(Factory)
		plans, err := factory.Plan(config)
		if err != nil {
			t.Fatal(err)
		}
		instance, err := factory.Construct(context.Background(), plans[0])
		if err != nil {
			t.Fatal(err)
		}
		if revision := instance.(*sunSpecInstance).config.sunSpecPlan.SchemaRevision(); revision != sunspec.ModelsRevisionV1 {
			t.Fatalf("plan for %s uses revision %q, want %q", options, revision, sunspec.ModelsRevisionV1)
		}
	}
}

func TestManagedSunSpecPublishesDEROnlyPower(t *testing.T) {
	t.Run("DER-only chain", func(t *testing.T) { testManagedSunSpecDERPower(t, false) })
	t.Run("with unlisted V1 controls", func(t *testing.T) { testManagedSunSpecDERPower(t, true) })
}

func testManagedSunSpecDERPower(t *testing.T, includeUnlistedControls bool) {
	t.Helper()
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
	wantRequests := int32(7)
	if includeUnlistedControls {
		legacy := sunSpecStorageTestImage(t)
		image = append(image[:len(image)-2], legacy[95:121]...)
		image = append(image, 0xffff, 0)
		wantRequests += 2
	}
	var requests atomic.Int32
	go func() {
		peer, err := listener.Accept()
		if err != nil {
			return
		}
		defer func() { _ = peer.Close() }()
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
	if count := requests.Load(); count != wantRequests {
		t.Fatalf("startup sent %d requests, want the %d chain reads", count, wantRequests)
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
	ownerKind := semreg.DefinitionID("registry.sunspec.inverter.monitoring")
	for _, snapshot := range cut.Snapshots {
		for _, source := range snapshot.Sources {
			if source.ProtocolID != "modbus.sunspec" || source.ProfileID != "sunspec.endpoint" ||
				source.State != semreg.SourceCurrent || source.RegistryEvidence.Kind != "registry.sunspec.models" ||
				source.RegistryEvidence.Digest != digest {
				continue
			}
			for _, fact := range snapshot.Facts {
				for _, candidate := range fact.Candidates {
					if candidate.Value == nil || candidate.BindingID == nil ||
						candidate.SourceEpochID == nil || *candidate.SourceEpochID != source.SourceEpochID ||
						candidate.Origin.SourceID == nil || *candidate.Origin.SourceID != source.SourceID {
						continue
					}
					value := candidate.Value.Quantity
					if candidate.Key.FactID == "pv.ac.aggregate_active_power" && value != nil && value.Unit == "unit.watt" &&
						value.Number.Coefficient == "-3" && value.Number.Exponent10 == 1 {
						for _, link := range snapshot.IdentityLinks {
							if link.BindingID == *candidate.BindingID && slices.ContainsFunc(link.Basis, func(e semreg.EvidenceRef) bool {
								return e.Kind == ownerKind && e.Digest == digest
							}) {
								return
							}
						}
					}
				}
			}
		}
	}
	t.Fatal("host cut omitted signed Model 701 power under the V2 SunSpec source")
}
