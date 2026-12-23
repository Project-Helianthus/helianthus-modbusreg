package driver

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/pv"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/storage"
	"github.com/Project-Helianthus/helianthus-modbusreg/huawei"
	"github.com/Project-Helianthus/helianthus-modbusreg/sunspec"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/life"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

const couplingPolicy = `"freshness":{"policy_id":"test.coupling","version":"1.0.0","fresh_for_ns":"60000000000","retain_for_ns":"120000000000","max_wall_uncertainty_ns":"0"}`

var (
	couplingDefinition = semreg.CoreElement("relation.storage_coupling", "1.0.0")
	arrayDefinition    = semreg.PackElement(semreg.DefinitionRef{Pack: semreg.PackRef{ID: "helianthus.pack.pv", Version: "1.0.0"}, ID: "pv.relation.inverter_array", Version: "1.0.0"})
)

// inverterRelation is a qualified relation by the kinds and slots of its ends.
type inverterRelation struct {
	definition semreg.DefinitionID
	inverter   string
	kind       semreg.DefinitionID
	slot       string
}

// inverterRelations returns the storage couplings and the array relations of a
// snapshot. Every one must have the exact owner and be qualified.
func inverterRelations(t *testing.T, snapshot semreg.Snapshot) []inverterRelation {
	t.Helper()
	resources := make(map[semreg.ResourceID]semreg.Resource)
	for _, resource := range snapshot.Resources {
		if resource.State == semreg.ResourceCurrent {
			resources[resource.ResourceID] = resource
		}
	}
	var out []inverterRelation
	for _, relation := range snapshot.Relations {
		switch relation.Definition.ID {
		case couplingDefinition.ID:
			if relation.Definition != couplingDefinition || relation.BasisClass != semreg.RelationGateRule {
				t.Fatalf("coupling identity %+v, basis %s", relation.Definition, relation.BasisClass)
			}
		case arrayDefinition.ID:
			if relation.Definition != arrayDefinition || relation.BasisClass != semreg.RelationConfiguration {
				t.Fatalf("array relation identity %+v, basis %s", relation.Definition, relation.BasisClass)
			}
		case "relation.storage_system_inverter":
			t.Fatal("an inverter of a PV system has a storage system parent")
		default:
			continue
		}
		from, to := resources[relation.From], resources[relation.To]
		if relation.State != semreg.LinkQualified || from.Kind != "resource.inverter" || to.Kind == "" {
			t.Fatalf("relation %+v from %q to %q", relation, from.Kind, to.Kind)
		}
		out = append(out, inverterRelation{relation.Definition.ID, *from.Anchor.Slot, to.Kind, *to.Anchor.Slot})
	}
	slices.SortFunc(out, func(a, b inverterRelation) int {
		return slices.Compare([]string{string(a.definition), a.inverter, string(a.kind), a.slot}, []string{string(b.definition), b.inverter, string(b.kind), b.slot})
	})
	return out
}

func relationCounts(relations []inverterRelation) map[semreg.DefinitionID]int {
	counts := make(map[semreg.DefinitionID]int)
	for _, relation := range relations {
		counts[relation.kind]++
	}
	return counts
}

func couplingSunSpecOptions(blocks string) string {
	return `{"label":"east","family":"sunspec","units":[1],` + blocks + nativePacing(time.Hour) + `}`
}

func couplingSunSpecConfig(t *testing.T, peer *nativePeer, blocks string) semdriver.Config {
	t.Helper()
	return semdriver.Config{Instance: "solar-east", Enabled: true, Transport: mixedReplayTransport(t, peer.listener),
		Options: json.RawMessage(couplingSunSpecOptions(blocks))}
}

// recordedSnapshot collects the graph an instance staged on a recording
// session. It costs a fraction of a host, so the cases that differ only in the
// configuration or the device use it.
func recordedSnapshot(session *gatewaySession) semreg.Snapshot {
	var snapshot semreg.Snapshot
	for _, batch := range session.batches {
		snapshot.Resources = append(snapshot.Resources, batch.ResourceUpserts...)
		snapshot.Relations = append(snapshot.Relations, batch.RelationUpserts...)
	}
	return snapshot
}

func TestSunSpecInverterRelationsFollowTheDevice(t *testing.T) {
	const (
		solar        = `"pv":{"system":"solar-array",` + couplingPolicy + `},`
		battery      = `"storage":{"battery":"battery-east","segments":[{"position":1,"pack":"pack-east"}],` + couplingPolicy + `},`
		unnamed      = `"storage":{"segments":[{"position":1,"pack":"pack-east"}],` + couplingPolicy + `},`
		otherDevice  = `"storage":{"battery":"battery-east","segments":[{"position":7,"pack":"pack-east"}],` + couplingPolicy + `},`
		array        = semreg.DefinitionID("resource.pv_array")
		batteryKind  = semreg.DefinitionID("resource.battery")
		storageIface = semreg.DefinitionID("resource.storage_interface")
	)
	for _, tc := range []struct {
		name, blocks string
		noStorage    bool // The chain carries no model 124.
		ratingOnly   bool // The chain carries model 120 in its place.
		want         map[semreg.DefinitionID]int
	}{
		{"hybrid", solar + battery, false, false, map[semreg.DefinitionID]int{array: 1, batteryKind: 1, storageIface: 1}},
		{"battery without a slot", solar + unnamed, false, false, map[semreg.DefinitionID]int{array: 1, storageIface: 1}},
		{"no PV system", battery, false, false, map[semreg.DefinitionID]int{batteryKind: 1, storageIface: 1}},
		{"no battery", solar, true, false, map[semreg.DefinitionID]int{array: 1}},
		{"battery not configured", solar, false, false, map[semreg.DefinitionID]int{array: 1}},
		{"battery configured and not read", solar + battery, true, false, map[semreg.DefinitionID]int{array: 1}},
		{"rating model alone", solar + battery, false, true, map[semreg.DefinitionID]int{array: 1}},
		{"battery of another device", solar + otherDevice, false, false, map[semreg.DefinitionID]int{array: 1}},
		{"connection only", "", false, false, map[semreg.DefinitionID]int{storageIface: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			image := nativeSunSpecImage(t)
			if tc.noStorage {
				image[95] = 64001
			}
			if tc.ratingOnly {
				replaceStorageWithRating(t, image)
			}
			session, _ := startSunSpecImage(t, couplingSunSpecOptions(tc.blocks), image)
			if got := relationCounts(inverterRelations(t, recordedSnapshot(session))); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("relations of the inverter: %v, want %v", got, tc.want)
			}
		})
	}
}

// replaceStorageWithRating puts a nameplate model with an energy rating and a
// vendor block in the space of the immediate and storage controls.
func replaceStorageWithRating(t *testing.T, image []uint16) {
	t.Helper()
	registry, err := sunspec.NewStandardSunSpecDecoderRegistry(sunspec.ModelsRevisionV1)
	if err != nil {
		t.Fatal(err)
	}
	clear(image[69:121])
	image[69], image[70], image[97], image[98] = 120, 26, 64001, 22
	point, _, ok := registry.FixedPointLayout(sunspec.DecoderKey{ModelID: 120, ModelLength: 26, SchemaRevision: sunspec.ModelsRevisionV1}, "storage.rating.energy")
	if !ok {
		t.Fatal("model 120 has no energy rating")
	}
	image[69+point.WordOffset] = 9000
}

func TestSunSpecRTUInverterHasTheArrayOfItsSystem(t *testing.T) {
	config := sunSpecRTUTestConfig("/dev/synthetic-sunspec")
	config.Options = json.RawMessage(`{"sunspec_rtu":{"unit_id":7,"pv":{"system":"solar-array",` + couplingPolicy + `}}}`)
	instance := constructSunSpecRTU(t, config)
	endpoint := &sunSpecRTUTestEndpoint{generation: 1, image: sunSpecRTUImage(t, 103, 123.4, false)}
	instance.open = func(config modbus.RTUProductionConfig) (sunSpecRTUEndpoint, error) {
		endpoint.admission = config.Admission
		return endpoint, nil
	}
	session := newGatewaySession(t, "solar-east")
	startDefaultInstance(t, instance, session)
	arrays := session.slots("resource.pv_array")
	var relations []semreg.RelationInstance
	for _, batch := range session.batches {
		relations = append(relations, batch.RelationUpserts...)
	}
	relations = slices.DeleteFunc(relations, func(r semreg.RelationInstance) bool { return r.Definition != arrayDefinition })
	if len(arrays) != 1 || !strings.HasPrefix(arrays[0], "solar-array/") || len(relations) != 1 || relations[0].Definition != arrayDefinition {
		t.Fatalf("arrays %v, relations %+v", arrays, relations)
	}
}

func resourceKinds(snapshot semreg.Snapshot) map[semreg.ResourceID]semreg.DefinitionID {
	kinds := make(map[semreg.ResourceID]semreg.DefinitionID)
	for _, resource := range snapshot.Resources {
		kinds[resource.ResourceID] = resource.Kind
	}
	return kinds
}

func relationKeys(t *testing.T, snapshot semreg.Snapshot) map[semreg.RelationKey]bool {
	t.Helper()
	inverterRelations(t, snapshot)
	keys := make(map[semreg.RelationKey]bool)
	for _, relation := range snapshot.Relations {
		keys[relationKey(relation)] = true
	}
	return keys
}

// couplingEpochs fails unless every coupling belongs to the current epoch of
// the host's source.
func couplingEpochs(t *testing.T, host *nativeTestHost, snapshot semreg.Snapshot) {
	t.Helper()
	stamp, err := host.session.Prepare(nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, relation := range snapshot.Relations {
		if relation.Definition == couplingDefinition && *relation.Origin.SourceEpochID != stamp.SourceEpochID {
			t.Fatalf("a coupling of epoch %s is kept on %s", *relation.Origin.SourceEpochID, stamp.SourceEpochID)
		}
	}
}

func assertSameGraph(t *testing.T, got, want semreg.Snapshot) {
	t.Helper()
	if !reflect.DeepEqual(resourceKinds(got), resourceKinds(want)) || !reflect.DeepEqual(relationKeys(t, got), relationKeys(t, want)) {
		t.Fatalf("a restart changed the graph:\n%v\n%v", relationKeys(t, got), relationKeys(t, want))
	}
}

// hybridImage is a device of models 103 and 124. Vendor blocks take the space
// of the other models, whose facts no relation depends on and every host start
// would replay.
func hybridImage(t *testing.T) []uint16 {
	t.Helper()
	image := nativeSunSpecImage(t)
	for _, header := range []int{69, 173, 205} {
		image[header] = 64001
	}
	return image
}

// startHybridHost opens the installation and returns the relations as the kind
// and the start of the slot of each attachment.
func startHybridHost(t *testing.T, state string, peer *nativePeer, blocks string) (*nativeTestHost, semreg.Snapshot, []string) {
	t.Helper()
	host := openNativeTestHost(t, state, couplingSunSpecConfig(t, peer, blocks), nil)
	snapshot := host.snapshot(t)
	couplingEpochs(t, host, snapshot)
	var found []string
	for _, relation := range inverterRelations(t, snapshot) {
		found = append(found, string(relation.kind)+"="+relation.slot[:min(len(relation.slot), len("system-a"))])
	}
	return host, snapshot, found
}

const hybridBlocks = `"pv":{"system":"system-a",` + couplingPolicy + `},"storage":{"system":"storage1","battery":"battery1","segments":[{"position":1,"pack":"pack-east"}],` + couplingPolicy + `},`

var hybridRelations = []string{"resource.pv_array=system-a", "resource.battery=battery1", "resource.storage_interface=dc"}

// A restart on the same state keeps the graph, and so does a later poll.
func TestSunSpecInverterRelationsSurviveARestartOnTheHost(t *testing.T) {
	t.Parallel()
	peer, state := startNativePeer(t, hybridImage(t)), t.TempDir()
	host, first, found := startHybridHost(t, state, peer, hybridBlocks)
	if !reflect.DeepEqual(found, hybridRelations) {
		t.Fatalf("relations %v, want %v", found, hybridRelations)
	}
	if err := host.Close(managedStepContext(t)); err != nil {
		t.Fatal(err)
	}
	host, second, _ := startHybridHost(t, state, peer, hybridBlocks)
	assertSameGraph(t, second, first)
	// The cycle is an hour, so this is the only later poll.
	host.instance.(*sunSpecInstance).refresh(managedStepContext(t))
	later := host.snapshot(t)
	if !observationsRefreshed(observationRevisions(second), later) || !reflect.DeepEqual(later.Relations, second.Relations) {
		t.Fatal("a later poll published nothing or changed the relations")
	}
}

// A restart under another configuration keeps no relation it does not state.
func TestSunSpecInverterRelationsFollowTheConfigurationOnTheHost(t *testing.T) {
	t.Parallel()
	peer, state := startNativePeer(t, hybridImage(t)), t.TempDir()
	host, _, found := startHybridHost(t, state, peer, hybridBlocks)
	if !reflect.DeepEqual(found, hybridRelations) {
		t.Fatalf("relations %v, want %v", found, hybridRelations)
	}
	if err := host.Close(managedStepContext(t)); err != nil {
		t.Fatal(err)
	}
	_, _, found = startHybridHost(t, state, peer, `"pv":{"system":"system-b",`+couplingPolicy+`},`)
	if want := []string{"resource.pv_array=system-b"}; !reflect.DeepEqual(found, want) {
		t.Fatalf("relations %v, want %v", found, want)
	}
}

func TestUpdateRelationsStatesNewAndWithdrawsEndedOnes(t *testing.T) {
	relation := func(definition semreg.ElementRef, from, to semreg.ResourceID) semreg.RelationInstance {
		return semreg.RelationInstance{Definition: definition, From: from, To: to}
	}
	system := semreg.PackElement(semreg.DefinitionRef{Pack: arrayDefinition.Owner.Pack, ID: "pv.relation.system_inverter", Version: "1.0.0"})
	array, battery := relation(arrayDefinition, "inverter-a", "array-a"), relation(couplingDefinition, "inverter-a", "battery-a")
	otherArray, unrelated := relation(arrayDefinition, "inverter-b", "array-b"), relation(system, "inverter-a", "system")
	replaced := relation(arrayDefinition, "inverter-a", "array-new")
	held := []semreg.RelationInstance{array, battery, otherArray, unrelated}
	for _, tc := range []struct {
		name      string
		bound     semreg.LinkState
		stated    []semreg.RelationInstance
		withdrawn map[semreg.ResourceID]bool
		added     []semreg.RelationInstance
		ended     []semreg.RelationInstance
	}{
		{"unchanged", semreg.LinkQualified, []semreg.RelationInstance{array, battery}, nil, nil, nil},
		{"no system any more", semreg.LinkQualified, nil, nil, nil, []semreg.RelationInstance{array}},
		{"another system", semreg.LinkQualified, []semreg.RelationInstance{replaced}, nil, []semreg.RelationInstance{replaced}, []semreg.RelationInstance{array}},
		{"inverter not bound", semreg.LinkWithdrawn, nil, nil, nil, nil},
		{"inverter withdrawn", semreg.LinkWithdrawn, nil, map[semreg.ResourceID]bool{"inverter-a": true}, nil, []semreg.RelationInstance{array, battery}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inverter := semreg.ResourceID("inverter-a")
			batch := semreg.PublicationBatch{IdentityLinkUpserts: []semreg.IdentityLink{{Resource: &inverter, State: tc.bound}}}
			updateRelations(&batch, semdriver.SemanticCut{Snapshots: []semreg.Snapshot{{Relations: held}}}, tc.stated, tc.withdrawn)
			var ended []semreg.RelationKey
			for _, relation := range tc.ended {
				ended = append(ended, relationKey(relation))
			}
			if !reflect.DeepEqual(batch.RelationUpserts, tc.added) || !reflect.DeepEqual(batch.RelationWithdrawals, ended) {
				t.Fatalf("added %+v, ended %+v", batch.RelationUpserts, batch.RelationWithdrawals)
			}
		})
	}
}

func TestInverterWithoutABatteryHasNoCouplingOnTheHost(t *testing.T) {
	t.Parallel()
	image := hybridImage(t)
	image[95] = 64001 // The chain carries no model 124.
	host := openNativeTestHost(t, t.TempDir(), couplingSunSpecConfig(t, startNativePeer(t, image), `"pv":{"system":"solar-array",`+couplingPolicy+`},`), nil)
	want := map[semreg.DefinitionID]int{"resource.pv_array": 1}
	if got := relationCounts(inverterRelations(t, host.snapshot(t))); !reflect.DeepEqual(got, want) {
		t.Fatalf("relations of the inverter: %v, want %v", got, want)
	}
}

const couplingDongleBlocks = `"pv":{"system":"solar",` + couplingPolicy + `},
  "huawei_storage":{"system":"storage","batteries":[{"unit":1,"battery":"battery-one"},{"unit":2,"battery":"battery-two"}],` + couplingPolicy + `},`

func couplingDongleConfig(t *testing.T, listener net.Listener) semdriver.Config {
	t.Helper()
	return semdriver.Config{Instance: "dongle-east", Enabled: true, Transport: mixedReplayTransport(t, listener),
		Options: json.RawMessage(`{"label":"east","family":"huawei.sdongle","units":[1,2],` + couplingDongleBlocks + nativePacing(time.Hour) + `}`)}
}

// couplingDongleReplies answers two inverters behind one dongle from the
// replay of a single child. Each battery has the given running state and a
// stated charge and discharge limit.
func couplingDongleReplies(t *testing.T, running ...uint16) map[string][]byte {
	t.Helper()
	replies := make(map[string][]byte)
	for _, exchange := range dongleChildReplay(t) {
		if exchange.unit != 1 {
			replies[string(exchange.unit)+string(exchange.request)] = exchange.response
			continue
		}
		for index, state := range running {
			unit, response := byte(index+1), slices.Clone(exchange.response)
			if exchange.request[0] == 3 {
				first := binary.BigEndian.Uint16(exchange.request[1:3])
				for offset, word := range map[uint16]uint16{37000: state, 37047: 5000, 37049: 5000} {
					if at := int(offset) - int(first); at >= 0 && 2*at+4 <= len(response) {
						binary.BigEndian.PutUint16(response[2+2*at:], word)
					}
				}
			} else {
				response = []byte(strings.Replace(string(response), ";5=1;", ";5="+string('0'+rune(unit))+";", 1))
			}
			replies[string(unit)+string(exchange.request)] = response
		}
	}
	return replies
}

func serveDongleReplies(listener net.Listener, replies map[string][]byte) {
	for {
		peer, err := listener.Accept()
		if err != nil {
			return
		}
		header := make([]byte, 7)
		for {
			if _, err := io.ReadFull(peer, header); err != nil {
				break
			}
			request := make([]byte, int(binary.BigEndian.Uint16(header[4:6]))-1)
			if _, err := io.ReadFull(peer, request); err != nil {
				break
			}
			response, ok := replies[string(header[6])+string(request)]
			if !ok {
				response = []byte{request[0] | 0x80, 2}
			}
			binary.BigEndian.PutUint16(header[4:6], uint16(1+len(response)))
			if _, err := peer.Write(append(slices.Clone(header), response...)); err != nil {
				break
			}
		}
		_ = peer.Close()
	}
}

// adaptCoupledDongle gives the instance a provider that does not wait between
// its requests.
func adaptCoupledDongle(t *testing.T, instance semdriver.Instance) {
	t.Helper()
	now := time.Now()
	provider, err := huawei.NewSDongleReadOnlyProvider(huawei.ProviderConfig{Source: "dongle-east", AllowedUnits: []uint8{1, 2},
		Clock: func() time.Time { return now },
		Wait:  func(ctx context.Context, gap time.Duration) error { now = now.Add(gap); return ctx.Err() },
	})
	if err != nil {
		t.Error(err)
		return
	}
	instance.(*huaweiInstance).provider = provider
}

func coupledDongleCycle(t *testing.T, instance semdriver.Instance) huawei.ProviderCycle {
	t.Helper()
	cycle := instance.(*huaweiInstance).latest.Load()
	if cycle == nil || len(cycle.Children) != 2 ||
		cycle.Children[0].Evidence != huawei.ProviderEvidenceCurrent || cycle.Children[1].Evidence != huawei.ProviderEvidenceCurrent {
		t.Fatalf("the replay does not qualify two inverters: %+v", cycle)
	}
	return *cycle
}

// recordCoupledDongle runs one cycle of the dongle on a recording session.
func recordCoupledDongle(t *testing.T, running ...uint16) (*gatewaySession, huawei.ProviderCycle) {
	t.Helper()
	listener := mixedReplayListener(t)
	go serveDongleReplies(listener, couplingDongleReplies(t, running...))
	instance := constructDefault(t, new(Factory), couplingDongleConfig(t, listener))
	adaptCoupledDongle(t, instance)
	session := newGatewaySession(t, "dongle-east")
	startDefaultInstance(t, instance, session)
	return session, coupledDongleCycle(t, instance)
}

func couplingsOf(relations []inverterRelation) map[string][]string {
	out := make(map[string][]string)
	for _, relation := range relations {
		if relation.definition == couplingDefinition.ID {
			out[relation.inverter] = append(out[relation.inverter], relation.slot)
		}
	}
	return out
}

const dongleInverterOne, dongleInverterTwo = "dongle-east/1#1", "dongle-east/2#1"

func assertDongleRelations(t *testing.T, snapshot semreg.Snapshot, want map[string][]string) {
	t.Helper()
	relations := inverterRelations(t, snapshot)
	if got := couplingsOf(relations); !reflect.DeepEqual(got, want) {
		t.Fatalf("couplings %v, want %v", got, want)
	}
	if got := relationCounts(relations)["resource.pv_array"]; got != 2 {
		t.Fatalf("%d array relations, want one for each inverter", got)
	}
	assertInterfacesFollowTheirBattery(t, snapshot)
}

func TestEachDongleFamilyBatteryIsCoupledToTheInverterOfItsUnit(t *testing.T) {
	for _, tc := range []struct {
		name    string
		running []uint16
		want    map[string][]string
	}{
		{"two batteries", []uint16{2, 2}, map[string][]string{dongleInverterOne: {"battery-one", "dc"}, dongleInverterTwo: {"battery-two", "dc"}}},
		{"no battery on unit 1", []uint16{0, 2}, map[string][]string{dongleInverterTwo: {"battery-two", "dc"}}},
		{"no battery", []uint16{0, 0}, map[string][]string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session, _ := recordCoupledDongle(t, tc.running...)
			assertDongleRelations(t, recordedSnapshot(session), tc.want)
		})
	}
}

// Two inverters with a battery each, on a host that starts twice on one state.
func TestDongleFamilyRelationsOnTheHost(t *testing.T) {
	t.Parallel()
	state := t.TempDir()
	var first semreg.Snapshot
	for start := range 2 {
		listener := mixedReplayListener(t)
		go serveDongleReplies(listener, couplingDongleReplies(t, 2, 2))
		host := openNativeTestHost(t, state, couplingDongleConfig(t, listener), func(instance semdriver.Instance) { adaptCoupledDongle(t, instance) })
		coupledDongleCycle(t, host.instance)
		snapshot := host.snapshot(t)
		assertDongleRelations(t, snapshot, map[string][]string{dongleInverterOne: {"battery-one", "dc"}, dongleInverterTwo: {"battery-two", "dc"}})
		couplingEpochs(t, host, snapshot)
		if start == 0 {
			first = snapshot
		} else {
			assertSameGraph(t, snapshot, first)
		}
		if err := host.Close(managedStepContext(t)); err != nil {
			t.Fatal(err)
		}
	}
}

// Both interfaces have the slot "dc", so each is matched by the battery its
// pack belongs to.
func assertInterfacesFollowTheirBattery(t *testing.T, snapshot semreg.Snapshot) {
	t.Helper()
	parent, inverters := make(map[semreg.ResourceID]semreg.ResourceID), make(map[semreg.ResourceID]semreg.ResourceID)
	for _, relation := range snapshot.Relations {
		switch relation.Definition.ID {
		case "storage.relation.battery_pack", "storage.relation.pack_interface":
			parent[relation.To] = relation.From
		case couplingDefinition.ID:
			if prior, ok := inverters[relation.To]; ok && prior != relation.From {
				t.Fatalf("%s is coupled to %s and %s", relation.To, prior, relation.From)
			}
			inverters[relation.To] = relation.From
		}
	}
	for storage, inverter := range inverters {
		if pack, ok := parent[storage]; ok && inverters[parent[pack]] != inverter {
			t.Fatalf("interface %s and its battery %s have different inverters", storage, parent[pack])
		}
	}
}

// An inverter that no longer identifies loses its relations; its sibling keeps
// them, and the same inverter states them again when it returns.
func TestDongleFamilyRelationsFollowTheIdentityOfTheInverter(t *testing.T) {
	t.Parallel()
	_, cycle := recordCoupledDongle(t, 2, 2)
	ctx, config := managedStepContext(t), couplingDongleConfig(t, mixedReplayListener(t))
	factory := huaweiPVReplayFactory{Factory: new(Factory), publishers: make(chan huaweiPublishers, 1)}
	host, err := runtime.OpenHost(ctx, life.Installation{Key: "installation.test", Bridge: "bridge.test", StateDir: t.TempDir(),
		Instances: []life.InstanceConfig{{Driver: modbusKind, Instance: semdriver.InstanceKey(config.Instance), Enabled: true, Config: config}},
	}, managedHostOptions(ctx, 512), factory)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = host.Close(context.Background()) }()
	if err := host.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := host.WaitInitial(ctx); err != nil {
		t.Fatal(err)
	}
	owners := <-factory.publishers
	run := func(attachedUnits []uint8, children ...huawei.ProviderChildObservation) []inverterRelation {
		t.Helper()
		cycle.Cycle++
		cycle.Children = children
		receipt := storage.Receipt{Wall: time.Now(), Mono: time.Duration(cycle.Cycle) * time.Second, ClockEpoch: "clock:huawei:test", Evidence: []string{"test"}}
		observation := storage.HuaweiFromCycle(cycle, receipt)
		if err := owners.storage.PublishHuawei(ctx, observation); err != nil {
			t.Fatal(err)
		}
		stored, err := owners.storage.HuaweiAttachments(observation)
		if err != nil {
			t.Fatal(err)
		}
		attached := slices.DeleteFunc(pvAttachments(stored), func(a pv.Attachment) bool { return !slices.Contains(attachedUnits, a.Unit) })
		if _, err := publishHuaweiPV(ctx, owners.session, owners.pv, familySDongle, cycle, receipt, attached...); err != nil {
			t.Fatal(err)
		}
		cut, err := owners.session.SemanticInput().Capture(ctx, semdriver.Filter{Assets: []semreg.AssetID{owners.stamp.AssetID}})
		if err != nil || len(cut.Snapshots) != 1 {
			t.Fatalf("capture: %v, %d snapshots", err, len(cut.Snapshots))
		}
		return inverterRelations(t, cut.Snapshots[0])
	}
	one, two := cycle.Children[0], cycle.Children[1]
	lost := huawei.ProviderChildObservation{UnitID: 2, Evidence: huawei.ProviderEvidenceWithheld, Reason: huawei.ProviderReasonIdentityMismatch}
	both := []uint8{1, 2}
	initial := run(both, one, two)
	sibling := slices.DeleteFunc(slices.Clone(initial), func(relation inverterRelation) bool { return relation.inverter == dongleInverterTwo })
	if len(initial) != 6 || len(sibling) != 3 {
		t.Fatalf("relations %v", initial)
	}
	for _, step := range []struct {
		name     string
		attached []uint8
		children []huawei.ProviderChildObservation
		want     []inverterRelation
	}{
		{"repeated on unit 1, battery not read on unit 2", []uint8{1}, []huawei.ProviderChildObservation{one, two}, initial},
		{"identity lost", both, []huawei.ProviderChildObservation{one, lost}, sibling},
		{"identity still lost", both, []huawei.ProviderChildObservation{one, lost}, sibling},
		{"identity returned", both, []huawei.ProviderChildObservation{one, two}, initial},
	} {
		if got := run(step.attached, step.children...); !reflect.DeepEqual(got, step.want) {
			t.Fatalf("%s: relations %v, want %v", step.name, got, step.want)
		}
	}
}
