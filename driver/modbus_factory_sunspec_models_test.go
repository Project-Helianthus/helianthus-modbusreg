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

	"github.com/Project-Helianthus/helianthus-modbusreg/driver/storage"
	"github.com/Project-Helianthus/helianthus-modbusreg/internal/sunspecfixture"
	"github.com/Project-Helianthus/helianthus-modbusreg/sunspec"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/life"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/tree"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func TestManagedSunSpecAcquisitionRetainsWordAndOccurrenceBounds(t *testing.T) {
	for _, tc := range []struct {
		name        string
		models      []uint16
		words       int
		occurrences int
		wantError   string
	}{
		{"default word limit", nil, 1024, 1, ""},
		{"default over word limit", nil, 1025, 1, "SunSpec total word bound exceeded"},
		{"storage declaration keeps word limit", []uint16{713}, 1025, 1, "SunSpec total word bound exceeded"},
		{"DER inverter word limit", []uint16{701}, 2048, 1, ""},
		{"DER inverter over word limit", []uint16{701}, 2049, 1, "SunSpec total word bound exceeded"},
		{"DER inverter occurrence limit", []uint16{701}, 100, 32, ""},
		{"DER inverter over occurrence limit", []uint16{701}, 103, 33, "SunSpec occurrence bound exceeded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan, err := sunSpecAcquisitionPlan(tc.models)
			if err != nil {
				t.Fatal(err)
			}
			image := []uint16{0x5375, 0x6e53}
			for index := 1; index < tc.occurrences; index++ {
				image = append(image, 65000, 1, uint16(index))
			}
			image = append(image, managedFroniusBlock(65000, uint16(tc.words-len(image)-4))...)
			image = append(image, 0xffff, 0)
			walk := sunspec.NewChain(plan)
			id := sunspecfixture.FirstLogicalViewID
			offset := 0
			for requests := walk.NextRequests(); len(requests) == 1; requests = walk.NextRequests() {
				request := requests[0]
				count := int(request.WordCount())
				if count < 1 || count > 125 || request.Address() != sunSpecBase+uint16(offset) || offset+count > len(image) {
					t.Fatalf("unexpected request at %d for %d words, image offset %d", request.Address(), count, offset)
				}
				snapshot, err := sunspecfixture.AdmitNext(t, walk, &id, image[offset:offset+count])
				if err != nil {
					if err.Error() != tc.wantError || len(walk.NextRequests()) != 0 {
						t.Fatalf("walk error = %v, want %q and no outstanding reads", err, tc.wantError)
					}
					return
				}
				offset += count
				if snapshot.RawWordCount() != 0 {
					if tc.wantError != "" || !slices.Equal(snapshot.RawWords(), image) || snapshot.OccurrenceCount() != tc.occurrences {
						t.Fatalf("unexpected terminal snapshot, want error %q, %d words, %d occurrences", tc.wantError, tc.words, tc.occurrences)
					}
					return
				}
			}
			t.Fatal("walk ended without the expected terminal snapshot or bound error")
		})
	}
}

func TestManagedSunSpecAcquiresDeclaredDERModels(t *testing.T) {
	image := make([]uint16, 126)
	copy(image, []uint16{0x5375, 0x6e53, 1, 66})
	copy(image[70:], []uint16{120, 26})
	copy(image[98:], []uint16{713, 7})
	copy(image[107:], []uint16{713, 6})
	copy(image[115:], []uint16{715, 7})
	image[124] = 0xffff
	snapshot := acquireManagedSunSpec(t, `{"label":"synthetic-der","family":"sunspec","sunspec_models":[1,120,713]}`, image)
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

func acquireManagedSunSpec(t *testing.T, options string, image []uint16) sunspec.ChainSnapshot {
	t.Helper()
	listener := mixedReplayListener(t)
	config := semdriver.Config{
		Instance: "sunspec-der",
		Enabled:  true,

		Transport: mixedReplayTransport(t, listener),
		Options:   json.RawMessage(options),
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

	var requests atomic.Int32
	go serveSunSpecRegisters(peer, image, &requests)
	snapshot, err := access.sunSpecChain(ctx, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	return snapshot
}

func TestManagedSunSpecACNativeFactParity(t *testing.T) {
	derImage := managedDERPowerImage(t)
	legacy := sunSpecStorageTestImage(t)
	legacyImage := append(slices.Clone(legacy[:69]), legacy[121:173]...)
	legacyImage = append(legacyImage, 0xffff, 0)

	power := func(options string, image []uint16, model uint16, revision sunspec.SchemaRevision) sunspec.CapabilityFact {
		t.Helper()
		snapshot := acquireManagedSunSpec(t, options, image)
		decisions, err := sunspec.EvaluateCapabilities(snapshot)
		if err != nil {
			t.Fatal(err)
		}
		for _, decision := range decisions {
			occurrence, ok := decision.SourceOccurrence()
			if !ok || !decision.Admitted() || occurrence.ModelID() != model || occurrence.SchemaRevision != revision {
				continue
			}
			for _, fact := range decision.Facts() {
				if fact.FieldID() == "inverter.ac.power.active" {
					return fact
				}
			}
		}
		t.Fatalf("model %d omitted native inverter active power", model)
		return sunspec.CapabilityFact{}
	}

	first := power(`{"label":"synthetic","family":"sunspec","sunspec_models":[1,103]}`, legacyImage, 103, sunspec.ModelsRevisionV1)
	second := power(`{"label":"synthetic","family":"sunspec","sunspec_models":[1,701]}`, derImage, 701, sunspec.ModelsRevisionV2)
	firstValue, firstOK := first.Value().Number()
	secondValue, secondOK := second.Value().Number()
	if first.FieldID() != second.FieldID() || first.Unit() != "W" || second.Unit() != "W" ||
		!firstOK || firstValue != "2500" || !secondOK || secondValue != "-30" {
		t.Fatalf("active power: V1 = %s %s %s, V2 = %s %s %s", first.FieldID(), firstValue, first.Unit(), second.FieldID(), secondValue, second.Unit())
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

func TestManagedSunSpecDERStoragePublicationAndNativeFactParity(t *testing.T) {
	legacyImage, derImage := managedStorageImages(t)
	legacyMembers := captureManagedStorage(t, []uint16{1, 120, 124}, legacyImage)
	derMembers := captureManagedStorage(t, []uint16{1, 713, 714, 802, 803, 804, 805}, derImage)

	for _, pair := range []struct {
		id                      string
		legacyPrefix, derPrefix string
		legacyUnit              string
		derUnit                 string
	}{
		{"storage.rating.energy", "model_120.occurrence_2.", "model_713.occurrence_2.", "Wh", "Wh"},
		{"storage.rating.energy", "model_120.occurrence_2.", "model_802.occurrence_4.", "Wh", "Wh"},
		{"storage.rating.charge", "model_120.occurrence_2.", "model_802.occurrence_4.", "AH", "Ah"},
		{"storage.rating.max_charge_power", "model_120.occurrence_2.", "model_802.occurrence_4.", "W", "W"},
		{"storage.rating.max_discharge_power", "model_120.occurrence_2.", "model_802.occurrence_4.", "W", "W"},
		{"storage.status.state_of_charge", "model_124.occurrence_3.", "model_713.occurrence_2.", "% AhrRtg", "Pct"},
		{"storage.status.state_of_charge", "model_124.occurrence_3.", "model_802.occurrence_4.", "% AhrRtg", "%WHRtg"},
		{"storage.status.charge_state", "model_124.occurrence_3.", "model_802.occurrence_4.", "none", "none"},
	} {
		first, second := legacyMembers[pair.legacyPrefix+pair.id], derMembers[pair.derPrefix+pair.id]
		if first.Source != pair.id || second.Source != first.Source || first.Unit != pair.legacyUnit || second.Unit != pair.derUnit {
			t.Errorf("%s vs %s (%s): native payloads = %+v vs %+v", pair.legacyPrefix, pair.derPrefix, pair.id, first, second)
		}
	}
	for _, sample := range []struct {
		prefix, id, unit, coefficient string
		exponent                      int
	}{
		{"model_713.occurrence_2.", "storage.rating.energy", "Wh", "4", 2},
		{"model_714.occurrence_3.group_1.", "der.dc.port.voltage", "V", "51", 0},
		{"model_802.occurrence_4.", "battery.base.power", "W", "-125", 0},
		{"model_803.occurrence_5.group_1.", "battery.string.module_count", "none", "2", 0},
		{"model_804.occurrence_6.group_1.", "battery.module.cell_count", "none", "12", 0},
		{"model_805.occurrence_7.", "battery.module.cell_count", "none", "13", 0},
	} {
		got := derMembers[sample.prefix+sample.id]
		if got.Source != sample.id || got.Unit != sample.unit || got.Value.Coefficient != sample.coefficient || int(got.Value.Exponent10) != sample.exponent {
			t.Errorf("%s%s: native payload = %+v", sample.prefix, sample.id, got)
		}
	}
	const capacity = "model_713.occurrence_2."
	if status := derMembers[capacity+"storage.status.operating_health"]; status.Text != "WARNING" {
		t.Errorf("Model 713 operating health: %+v", status)
	}
	if _, found := derMembers[capacity+"storage.status.charge_state"]; found {
		t.Error("Model 713 operating health was reported as charge state")
	}
}

func managedStorageImages(t *testing.T) (legacyImage, derImage []uint16) {
	t.Helper()
	legacyRegistry, err := sunspec.NewStandardSunSpecDecoderRegistry(sunspec.ModelsRevisionV1)
	if err != nil {
		t.Fatal(err)
	}
	derRegistry, err := sunspec.NewStandardSunSpecDecoderRegistry(sunspec.ModelsRevisionV2)
	if err != nil {
		t.Fatal(err)
	}
	set := func(registry sunspec.DecoderRegistry, key sunspec.DecoderKey, words []uint16, fields map[string]uint16) {
		t.Helper()
		for field, word := range fields {
			point, _, ok := registry.FixedPointLayout(key, field)
			if !ok || point.WordWidth != 1 {
				t.Fatalf("no single-word fixture layout for model %d, field %s", key.ModelID, field)
			}
			words[point.WordOffset] = word
		}
	}
	legacy := sunSpecStorageTestImage(t)
	rating := make([]uint16, 28)
	rating[0], rating[1] = 120, 26
	set(legacyRegistry, sunspec.DecoderKey{ModelID: 120, ModelLength: 26, SchemaRevision: sunspec.ModelsRevisionV1}, rating, map[string]uint16{
		"storage.rating.energy": 400, "storage.rating.charge": 80,
		"storage.rating.max_charge_power": 280, "storage.rating.max_discharge_power": 320,
	})
	set(legacyRegistry, sunspec.DecoderKey{ModelID: 124, ModelLength: 24, SchemaRevision: sunspec.ModelsRevisionV1}, legacy[95:121], map[string]uint16{
		"storage.status.charge_state": 3,
	})
	legacyImage = append(slices.Clone(legacy[:69]), rating...)
	legacyImage = append(legacyImage, legacy[95:121]...)
	legacyImage = append(legacyImage, 0xffff, 0)

	block := func(id, length uint16, points map[string]uint16) []uint16 {
		words := make([]uint16, int(length)+2)
		words[0], words[1] = id, length
		fields := make(map[string]uint16, len(points))
		for point, value := range points {
			fields[fmt.Sprintf("sunspec.der.v2.%d.%s", id, point)] = value
		}
		set(derRegistry, sunspec.DecoderKey{ModelID: id, ModelLength: length, SchemaRevision: sunspec.ModelsRevisionV2}, words, fields)
		return words
	}
	port := block(714, 43, nil)
	port[4], port[20], port[31] = 1, 1, 51 // NPrt, PrtTyp and DCV
	bank := block(803, 58, nil)
	bank[2], bank[28] = 1, 2 // NStr and StrNMod
	str := block(804, 62, nil)
	str[3], str[48] = 1, 12 // NMod and ModNCell
	derImage = slices.Clone(managedDERPowerImage(t)[:70])
	for _, model := range [][]uint16{
		block(713, 7, map[string]uint16{"WHRtg": 400, "SoC": 65, "Sta": 1}),
		port,
		block(802, 62, map[string]uint16{"WHRtg": 350, "AHRtg": 80, "WChaRteMax": 280, "WDisChaRteMax": 320, "SoC": 75, "ChaSt": 3, "W": 0xff83}),
		bank,
		str,
		block(805, 42, map[string]uint16{"NCell": 13}),
	} {
		derImage = append(derImage, model...)
	}
	return legacyImage, append(derImage, 0xffff, 0)
}

func captureManagedStorage(t *testing.T, models []uint16, image []uint16) map[string]storage.Native {
	t.Helper()
	listener := mixedReplayListener(t)
	config := sunSpecTestConfig(mixedReplayTransport(t, listener))
	var options tcpOptions
	if err := json.Unmarshal(config.Options, &options); err != nil {
		t.Fatal(err)
	}
	options.SunSpecModels = models
	options.Meter, options.PV = nil, nil
	options.Storage.Freshness.FreshForNS = "60000000000"
	options.Storage.Freshness.RetainForNS = "120000000000"
	var err error
	config.Options, err = json.Marshal(options)
	if err != nil {
		t.Fatal(err)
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
	ctx, cancel := context.WithTimeout(context.Background(), managedHostTestTimeout)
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
	var session semdriver.Session
	select {
	case observed := <-started:
		if observed.err != nil {
			t.Fatal(observed.err)
		}
		session = observed.session
	default:
		t.Fatal("configured SunSpec publisher did not start")
	}
	chainReads := int32(2 + 2*len(models))
	wantReads := chainReads
	if slices.Contains(models, 713) {
		assertManagedDERStorageFacts(t, managedStepContext(t), session)
		// The separate by-hand BESS owner qualifies its settings with its own V2 chain.
		wantReads += chainReads
	}

	native := managedStepContext(t)
	cut, err := host.Cut(native)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := cut.Close(); err != nil {
			t.Error(err)
		}
	}()
	root := session.Native().Root()
	nodes, err := cut.List(native, root, tree.Page{Size: 64, Filter: tree.Filter{Kind: tree.EntryNode, Contract: "modbus.storage/v1"}})
	if err != nil || len(nodes.Entries) != 1 {
		t.Fatalf("storage native nodes = %+v, %v", nodes, err)
	}
	path, err := tree.ParseNodePath(string(nodes.Entries[0].Ref))
	if err != nil {
		t.Fatal(err)
	}
	node := semdriver.NodeRef{Bridge: root.Bridge, ID: path.NodeID()}
	members, err := cut.List(native, node, tree.Page{Size: 256, Filter: tree.Filter{Schema: "modbus.storage.native/v1"}})
	if err != nil || members.Next != "" {
		t.Fatalf("incomplete list of storage native members: %v", err)
	}
	values := make(map[string]storage.Native, len(members.Entries))
	for _, member := range members.Entries {
		got, err := cut.Read(managedStepContext(t), member.Ref, tree.ReadOptions{})
		if err != nil {
			t.Fatal(err)
		}
		var native storage.Native
		if err := json.Unmarshal(got.Encoded, &native); err != nil {
			t.Fatalf("read native member %s: %v", member.Local, err)
		}
		values[member.Local] = native
	}
	if got := requests.Load(); got != wantReads {
		t.Errorf("requests = %d, want %d chain reads including by-hand qualification", got, wantReads)
	}
	return values
}

func assertManagedDERStorageFacts(t *testing.T, ctx context.Context, session semdriver.Session) {
	t.Helper()
	cut, err := session.SemanticInput().Capture(ctx, semdriver.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	want := map[semreg.DefinitionID]semreg.Quantity{
		"storage.energy.nominal_capacity": {Unit: "unit.joule", Number: semreg.Decimal{Coefficient: "144", Exponent10: 4}},
		"storage.state.soc":               {Unit: "unit.ratio", Number: semreg.Decimal{Coefficient: "65", Exponent10: -2}},
		"storage.pack.power":              {Unit: "unit.watt", Number: semreg.Decimal{Coefficient: "-125"}},
	}
	digest := semreg.Digest(fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(sunspec.ModelsRevisionV2))))
	for _, snapshot := range cut.Snapshots {
		for _, source := range snapshot.Sources {
			if source.ProfileID != "sunspec.endpoint" || source.State != semreg.SourceCurrent || source.RegistryEvidence.Digest != digest {
				continue
			}
			for _, fact := range snapshot.Facts {
				for _, candidate := range fact.Candidates {
					expected, required := want[candidate.Key.FactID]
					if required && candidate.Value != nil && candidate.Value.Quantity != nil &&
						*candidate.Value.Quantity == expected && candidate.SourceEpochID != nil && *candidate.SourceEpochID == source.SourceEpochID &&
						candidate.Origin.SourceID != nil && *candidate.Origin.SourceID == source.SourceID {
						delete(want, candidate.Key.FactID)
					}
				}
			}
		}
	}
	if len(want) != 0 {
		t.Errorf("V2 host cut omitted storage facts: %v", want)
	}
}
