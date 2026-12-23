package driver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/storage"
	"github.com/Project-Helianthus/helianthus-modbusreg/huawei"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/identity"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

const defaultsPacing = `"pacing":{"gap":0,"settle":0,"cycle":60000000000,"backoff_floor":1000000000,"backoff_ceiling":30000000000}`

// gatewayAnchors resolves resource identifiers by the anchor rule of
// helianthus-gateway: kind, parent and slot, without the driver instance.
type gatewayAnchors struct{ *identity.Allocator }

func newGatewayAnchors(t *testing.T) gatewayAnchors {
	t.Helper()
	allocator, err := identity.NewAllocator(identity.NewMemoryStore(), nil)
	if err != nil {
		t.Fatal(err)
	}
	return gatewayAnchors{allocator}
}

func (g gatewayAnchors) resolve(kind semreg.DefinitionID, parent semreg.ResourceID, slot string) (semreg.ResourceID, error) {
	anchor := identity.Anchor{
		Class: semreg.AnchorEquipment, Basis: semreg.AnchorOperatorSlot, Source: identity.SourceOperatorLabel,
		Slot: slot, Parent: parent, Evidence: []semreg.EvidenceRef{sunSpecEvidence("test.gateway.anchor", slot)},
	}
	switch {
	case parent != "":
		anchor.Class, anchor.Basis, anchor.Source = semreg.AnchorComponent, semreg.AnchorNativeSlot, identity.SourceNativePosition
	case kind == "resource.pv_system":
		anchor.Class = semreg.AnchorFunction
	}
	id, _, err := g.Resolve(kind, anchor)
	return id, err
}

func (g gatewayAnchors) must(t *testing.T, kind semreg.DefinitionID, parent semreg.ResourceID, slot string) semreg.ResourceID {
	t.Helper()
	id, err := g.resolve(kind, parent, slot)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

type gatewaySession struct {
	*recordingTCPTestSession
	anchors gatewayAnchors
}

func newGatewaySession(t *testing.T, instance semdriver.InstanceKey) *gatewaySession {
	t.Helper()
	return &gatewaySession{anchors: newGatewayAnchors(t), recordingTCPTestSession: &recordingTCPTestSession{
		growattTestSession: growattTestSession{instance: instance, members: map[string]semdriver.NativeReader{}},
		methods:            map[semdriver.MemberID]semdriver.NativeMethod{},
		executors:          map[string]semdriver.Executor{},
	}}
}

func (s *gatewaySession) ResourceIdentity() semdriver.ResourceIdentity { return s }
func (s *gatewaySession) Allocate(key semdriver.NodeKey) (semreg.ResourceID, error) {
	return s.anchors.resolve(key.Kind, key.Anchor.Parent, key.Anchor.Slot)
}

func (s *gatewaySession) facts() map[string]semreg.FactCandidate {
	facts := map[string]semreg.FactCandidate{}
	for _, batch := range s.batches {
		for _, fact := range batch.FactUpserts {
			for _, dimension := range fact.Key.Dimensions {
				facts[factSubject(fact.Key.FactID, dimension.ID, semreg.ResourceID(*dimension.Value.Text))] = fact
			}
		}
	}
	return facts
}

func (s *gatewaySession) slots(kind semreg.DefinitionID) []string {
	var slots []string
	for _, batch := range s.batches {
		for _, resource := range batch.ResourceUpserts {
			if resource.Kind == kind {
				slots = append(slots, *resource.Anchor.Slot)
			}
		}
	}
	return slots
}

func factSubject(id, dimension semreg.DefinitionID, subject semreg.ResourceID) string {
	return string(id) + "|" + string(dimension) + "|" + string(subject)
}

// gatewayFact is one fact helianthus-gateway publishes. Without a unit the
// coefficient is the token of a symbol.
type gatewayFact struct {
	id, dimension semreg.DefinitionID
	subject       semreg.ResourceID
	coefficient   string
	exponent      int32
	unit          semreg.DefinitionID
	policy        semreg.FreshnessPolicy
}

func gatewayPolicy(id semreg.PolicyID, fresh, retain time.Duration) semreg.FreshnessPolicy {
	return semreg.FreshnessPolicy{
		PolicyID: id, Version: "1.0.0", MaxWallUncertaintyNS: "0",
		FreshForNS: semreg.Uint64(fmt.Sprint(fresh.Nanoseconds())), RetainForNS: semreg.Uint64(fmt.Sprint(retain.Nanoseconds())),
	}
}

var (
	gatewayTelemetry   = gatewayPolicy("pv.telemetry.fast.v1", 30*time.Second, 300*time.Second)
	gatewayAccumulator = gatewayPolicy("pv.accumulator.v1", 900*time.Second, 86400*time.Second)
	gatewayStatus      = gatewayPolicy("pv.status.v1", 60*time.Second, 600*time.Second)
	gatewayHuawei      = gatewayPolicy("pv.telemetry.fast.v1", 60*time.Second, 300*time.Second)
	gatewayBattery     = gatewayPolicy("policy:gateway-storage-native-receipt", 60*time.Second, 300*time.Second)
	explicitFreshness  = gatewayPolicy("test.explicit", 7*time.Second, 11*time.Second)
)

func assertGatewayFacts(t *testing.T, session *gatewaySession, want []gatewayFact) {
	t.Helper()
	facts := session.facts()
	for _, expected := range want {
		fact, ok := facts[factSubject(expected.id, expected.dimension, expected.subject)]
		if !ok {
			t.Errorf("%s is not published on the gateway resource %s", expected.id, expected.subject)
			continue
		}
		value := semreg.Value{Kind: semreg.ValueSymbol, Symbol: &semreg.Symbol{Namespace: expected.id, Token: expected.coefficient, Known: true}}
		if expected.unit != "" {
			value = semreg.Value{Kind: semreg.ValueQuantity, Quantity: &semreg.Quantity{Unit: expected.unit, Number: semreg.Decimal{Coefficient: expected.coefficient, Exponent10: expected.exponent}}}
		}
		if !reflect.DeepEqual(*fact.Value, value) {
			got, _ := json.Marshal(fact.Value)
			t.Errorf("%s = %s, want %s x 10^%d %s", expected.id, got, expected.coefficient, expected.exponent, expected.unit)
		}
		if fact.FreshnessPolicy != expected.policy {
			t.Errorf("%s freshness = %+v, want %+v", expected.id, fact.FreshnessPolicy, expected.policy)
		}
	}
	for _, batch := range session.batches {
		if stamp, _ := session.Prepare(nil); batch.AssetID != stamp.AssetID {
			t.Errorf("batch left the host asset for %s", batch.AssetID)
		}
	}
}

func startDefaultInstance(t *testing.T, instance semdriver.Instance, session semdriver.Session) {
	t.Helper()
	ctx := managedStepContext(t)
	if err := instance.Start(ctx, session); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { instance.Stop(context.Background()) })
}

func constructDefault(t *testing.T, factory *Factory, config semdriver.Config) semdriver.Instance {
	t.Helper()
	plans, err := factory.Plan(config)
	if err != nil {
		t.Fatal(err)
	}
	instance, err := factory.Construct(context.Background(), plans[0])
	if err != nil {
		t.Fatal(err)
	}
	return instance
}

// serveDefaultPeer accepts one connection and hands it to serve.
func serveDefaultPeer(t *testing.T, serve func(net.Conn)) json.RawMessage {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		peer, err := listener.Accept()
		if err != nil {
			return
		}
		defer func() { _ = peer.Close() }()
		serve(peer)
	}()
	transport, err := json.Marshal(tcpOperand{Endpoint: "tcp://" + listener.Addr().String(), DialTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	return transport
}

func setSunSpecText(image []uint16, offset, words int, value string) {
	clear(image[offset : offset+words])
	for index, character := range []byte(value) {
		image[offset+index/2] |= uint16(character) << (8 * (1 - uint(index%2)))
	}
}

func startDefaultSunSpec(t *testing.T, options, manufacturer, model, serial string) *gatewaySession {
	t.Helper()
	image := sunSpecStorageTestImage(t)
	setSunSpecText(image, 4, 16, manufacturer)
	setSunSpecText(image, 20, 16, model)
	setSunSpecText(image, 52, 16, serial)
	session, _ := startSunSpecImage(t, options, image)
	return session
}

func startSunSpecImage(t *testing.T, options string, image []uint16) (*gatewaySession, *atomic.Int32) {
	t.Helper()
	requests := new(atomic.Int32)
	transport := serveDefaultPeer(t, func(peer net.Conn) { serveSunSpecRegisters(peer, image, requests) })
	session := newGatewaySession(t, "solar-east")
	startDefaultInstance(t, constructDefault(t, new(Factory), semdriver.Config{
		Instance: "solar-east", Enabled: true, Transport: transport, Options: json.RawMessage(options),
	}), session)
	return session, requests
}

func gatewayOperatorSlot(manufacturer, model, serial string) string {
	sum := sha256.Sum256([]byte("pv-operator-slot\x00" + manufacturer + "\x00" + model + "\x00" + serial))
	return hex.EncodeToString(sum[:])[:32]
}

func gatewaySunSpecFacts(t *testing.T, slot string) []gatewayFact {
	t.Helper()
	anchors := newGatewayAnchors(t)
	inverter := anchors.must(t, "resource.inverter", "", slot)
	system := anchors.must(t, "resource.pv_system", "", slot)
	want := []gatewayFact{
		{"pv.ac.aggregate_active_power", "pv.dimension.inverter", inverter, "25", 2, "unit.watt", gatewayTelemetry},
		{"pv.ac.frequency", "pv.dimension.inverter", inverter, "5001", -2, "unit.hertz", gatewayTelemetry},
		{"pv.temperature.inverter", "pv.dimension.inverter", inverter, "30815", -2, "unit.kelvin", gatewayTelemetry},
		{"pv.energy.generated", "pv.dimension.system", system, "4444416", 2, "unit.joule", gatewayAccumulator},
		{"pv.status.operating", "pv.dimension.inverter", inverter, "generating", 0, "", gatewayStatus},
	}
	for index, phase := range []struct{ current, voltage string }{{"3", "23"}, {"4", "231"}, {"5", "232"}} {
		id := anchors.must(t, "resource.phase", inverter, fmt.Sprintf("L%d", index+1))
		exponent := int32(0)
		if phase.voltage == "23" {
			exponent = 1
		}
		want = append(want,
			gatewayFact{"pv.ac.current", "pv.dimension.phase", id, phase.current, 0, "unit.ampere", gatewayTelemetry},
			gatewayFact{"pv.ac.voltage", "pv.dimension.phase", id, phase.voltage, exponent, "unit.volt", gatewayTelemetry})
	}
	return want
}

func TestSunSpecDefaultsKeepTheGatewayPublication(t *testing.T) {
	options := `{"label":"east","family":"sunspec","units":[1],` + defaultsPacing + `}`
	for _, device := range []struct{ name, manufacturer, model, serial string }{
		{"base", "Synthetic maker", "Storage family", "synthetic-a"},
		{"manufacturer", "Synthetic other", "Storage family", "synthetic-a"},
		{"model", "Synthetic maker", "Other family", "synthetic-a"},
		{"serial", "Synthetic maker", "Storage family", "synthetic-b"},
	} {
		t.Run(device.name, func(t *testing.T) {
			session := startDefaultSunSpec(t, options, device.manufacturer, device.model, device.serial)
			assertGatewayFacts(t, session, gatewaySunSpecFacts(t, gatewayOperatorSlot(device.manufacturer, device.model, device.serial)))
			if len(session.routes) != 0 {
				t.Fatalf("a PV block the options did not hold declared %d setting routes", len(session.routes))
			}
		})
	}

	// A connection-only endpoint starts on every chain the native settings owner
	// reads, which holds up to 4096 words.
	short := sunSpecStorageTestImage(t)
	setSunSpecText(short, 52, 16, "synthetic-a")
	want := gatewaySunSpecFacts(t, gatewayOperatorSlot("Synthetic maker", "Storage family", "synthetic-a"))
	reference, _ := startSunSpecImage(t, options, short)
	if len(reference.methods) == 0 {
		t.Fatal("the short chain registered no native setting")
	}
	for _, words := range []int{1025, 2049, 4096} {
		end := len(short) - 2
		image := append(append([]uint16(nil), short[:end]...), make([]uint16, words-end)...)
		image[end], image[end+1], image[words-2] = 64999, uint16(words-end-4), 0xffff
		for _, models := range []string{"", `,"sunspec_models":[1,103]`, `,"sunspec_models":[1,103,701]`} {
			t.Logf("chain of %d words with models %q", words, models)
			session, _ := startSunSpecImage(t, `{"label":"east","family":"sunspec","units":[1]`+models+`}`, image)
			assertGatewayFacts(t, session, want)
			for method := range reference.methods {
				if session.methods[method] == nil {
					t.Errorf("startup omitted %s", method)
				}
			}
		}
	}
	for _, block := range []string{`"pv":{}`, `"storage":{}`} {
		configured := planDefaultOptions(t, `{"label":"east","family":"sunspec","units":[1],`+block+`}`)
		plan, err := configured.sunSpecAcquisitionPlan()
		if err != nil {
			t.Fatal(err)
		}
		if got := plan.Limits().MaxTotalWords; got != 1024 {
			t.Errorf("%s walks up to %d words, want 1024", block, got)
		}
	}
}

func TestSunSpecDefaultsWalkABatteryChainOnce(t *testing.T) {
	image := sunSpecStorageTestImage(t)
	image = append(image[:len(image)-2], make([]uint16, 64+60+64+2)...)
	const base, bank, str = 312, 376, 436
	image[base], image[base+1], image[base+56] = 802, 62, 0xffff
	image[bank], image[bank+1], image[bank+2] = 803, 58, 1
	image[str], image[str+1], image[str+2], image[str+3] = 804, 62, 9, 1
	image[len(image)-2] = 0xffff
	const chainRequests = 20 // signature, nine model header/payload pairs and end marker
	owned, _ := startSunSpecImage(t, `{"label":"east","family":"sunspec","units":[1],"pv":{}}`, image)
	for _, models := range []string{"", `,"sunspec_models":[1,103,802,803,804]`} {
		session, requests := startSunSpecImage(t, `{"label":"east","family":"sunspec","units":[1]`+models+`}`, image)
		if got := requests.Load(); got != chainRequests {
			t.Errorf("startup with models %q sent %d requests, want one %d-request chain", models, got, chainRequests)
		}
		if len(session.facts()) == 0 {
			t.Errorf("startup with models %q published no PV value", models)
		}
		// An explicit block lets the settings owner walk the chain itself.
		for method := range owned.methods {
			if session.methods[method] == nil {
				t.Errorf("startup with models %q omitted %s", models, method)
			}
		}
		if session.methods["east.m804.o9.SetCon"] == nil || len(session.methods) != len(owned.methods) {
			t.Errorf("startup with models %q registered %d methods, want %d", models, len(session.methods), len(owned.methods))
		}
	}
}

func explicitFreshnessJSON(t *testing.T) string {
	t.Helper()
	encoded, err := json.Marshal(explicitFreshness)
	if err != nil {
		t.Fatal(err)
	}
	return `"freshness":` + string(encoded)
}

func TestSunSpecExplicitOperandsWinOverTheDefaults(t *testing.T) {
	freshness := explicitFreshnessJSON(t)
	slot := gatewayOperatorSlot("Synthetic maker", "Storage family", "synthetic-a")
	for _, tc := range []struct {
		name, block, system string
		explicit            bool
	}{
		{"both", `{"system":"solar-array",` + freshness + `}`, "solar-array", true},
		{"system", `{"system":"solar-array"}`, "solar-array", false},
		{"freshness", `{` + freshness + `}`, slot, true},
		{"empty block", `{}`, slot, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session := startDefaultSunSpec(t, `{"label":"east","family":"sunspec","units":[1],"pv":`+tc.block+`}`, "Synthetic maker", "Storage family", "synthetic-a")
			system := newGatewayAnchors(t).must(t, "resource.pv_system", "", tc.system)
			want := gatewaySunSpecFacts(t, slot)
			for index := range want {
				if want[index].dimension == "pv.dimension.system" {
					want[index].subject = system
				}
				if tc.explicit {
					want[index].policy = explicitFreshness
				}
			}
			assertGatewayFacts(t, session, want)
			if len(session.routes) == 0 {
				t.Fatal("a configured PV block lost its setting routes")
			}
		})
	}
}

func huaweiDefaultsCycle(t *testing.T, family, profileID string, unit byte) huawei.ProviderCycle {
	t.Helper()
	registers := map[uint16]uint16{
		32016: 6205, 32017: 512, // string 1: 620.5 V, 5.12 A
		32020: 6100, // string 3: 610.0 V without current; string 2 stays a zero pair
		32065: 5250, // input power: 5.250 kW
		32081: 5100, // active power: 5.100 kW
		32089: 512,  // status: grid connected
		32107: 1234, // accumulated energy: 12.34 kWh
	}
	cycle := activeHuaweiObservationForUnit(t, unit)
	child := &cycle.Children[0]
	for _, profile := range huawei.SUN2000MonitoringProfiles() {
		if profile.ID() != profileID {
			continue
		}
		var groups []huawei.SUN2000GroupReading
		for _, step := range profile.Plan(unit) {
			words := make([]uint16, step.Quantity)
			for index := range words {
				words[index] = registers[step.Offset+uint16(index)]
			}
			groups = append(groups, huawei.SUN2000GroupReading{Offset: step.Offset, Quantity: step.Quantity, Words: words, Outcome: huawei.SUN2000GroupAnswered, Cycle: 1})
		}
		reading, err := profile.Decode(unit, groups)
		if err != nil {
			t.Fatal(err)
		}
		child.ProfileID, child.Family, child.Reading = profile.ID(), profile.Family(), reading
	}
	if family == familySDongle {
		cycle.Path, cycle.ProviderID = huawei.ProviderPathSDongle, huawei.SDongleReadOnlyProviderID
	}
	return cycle
}

func startDefaultHuawei(t *testing.T, family, profile, label string, unit byte, block string, settings ...huaweiExchange) *gatewaySession {
	t.Helper()
	hold := make(chan struct{})
	t.Cleanup(func() { close(hold) })
	transport := serveDefaultPeer(t, func(peer net.Conn) {
		_ = serveHuaweiExchanges(peer, settings)
		<-hold
	})
	instance := constructDefault(t, new(Factory), semdriver.Config{
		Instance: "instance-key", Enabled: true, Transport: transport,
		Options: json.RawMessage(fmt.Sprintf(`{"label":%q,"family":%q,"units":[%d],%s%s}`, label, family, unit, defaultsPacing, block)),
	})
	instance.(*huaweiInstance).provider = activeHuaweiProvider{cycle: huaweiDefaultsCycle(t, family, profile, unit)}
	session := newGatewaySession(t, "instance-key")
	startDefaultInstance(t, instance, session)
	return session
}

func gatewayHuaweiFacts(t *testing.T, profile, child string) []gatewayFact {
	t.Helper()
	anchors := newGatewayAnchors(t)
	inverter := anchors.must(t, "resource.inverter", "", child+"#1")
	system := anchors.must(t, "resource.pv_system", "", child)
	first := anchors.must(t, "resource.pv_string", inverter, "1")
	third := anchors.must(t, "resource.pv_string", inverter, "3")
	// The power of a string is its two words of one read: 6205 and 512 are
	// 620.5 V and 5.12 A, so 3176.96 W.
	want := []gatewayFact{
		{"pv.string.voltage", "pv.dimension.string", first, "6205", -1, "unit.volt", gatewayHuawei},
		{"pv.string.current", "pv.dimension.string", first, "512", -2, "unit.ampere", gatewayHuawei},
		{"pv.string.power", "pv.dimension.string", first, "317696", -2, "unit.watt", gatewayHuawei},
		{"pv.string.voltage", "pv.dimension.string", third, "61", 1, "unit.volt", gatewayHuawei},
		{"pv.string.current", "pv.dimension.string", third, "0", 0, "unit.ampere", gatewayHuawei},
		{"pv.string.power", "pv.dimension.string", third, "0", 0, "unit.watt", gatewayHuawei},
		{"pv.energy.generated", "pv.dimension.system", system, "44424", 3, "unit.joule", gatewayHuawei},
	}
	if profile == huawei.SUN2000M3MonitoringProfileID {
		return want // This profile reads no inverter power or status window.
	}
	return append(want, []gatewayFact{
		{"pv.dc.aggregate_power", "pv.dimension.inverter", inverter, "525", 1, "unit.watt", gatewayHuawei},
		{"pv.ac.aggregate_active_power", "pv.dimension.inverter", inverter, "51", 2, "unit.watt", gatewayHuawei},
		{"pv.status.operating", "pv.dimension.inverter", inverter, "generating", 0, "", gatewayHuawei},
	}...)
}

func TestHuaweiDefaultsKeepTheGatewayPublication(t *testing.T) {
	for _, family := range []string{familySmartLogger, familySDongle} {
		for _, endpoint := range []struct {
			label, profile string
			unit           byte
		}{
			{"east", huawei.SUN2000M1MonitoringProfileID, 1}, {"west", huawei.SUN2000M1MonitoringProfileID, 1},
			{"east", huawei.SUN2000M1MonitoringProfileID, 12}, {"south", huawei.SUN2000M3MonitoringProfileID, 1},
		} {
			child := fmt.Sprintf("%s/%d", endpoint.label, endpoint.unit)
			t.Run(family+" "+child, func(t *testing.T) {
				session := startDefaultHuawei(t, family, endpoint.profile, endpoint.label, endpoint.unit, "")
				assertGatewayFacts(t, session, gatewayHuaweiFacts(t, endpoint.profile, child))
				assertHuaweiStrings(t, session, child)
				if len(session.routes) != 0 {
					t.Fatalf("a PV block the options did not hold declared %d setting routes", len(session.routes))
				}
			})
		}
	}
}

func TestHuaweiExplicitOperandsWinOverTheDefaults(t *testing.T) {
	freshness := explicitFreshnessJSON(t)
	for _, tc := range []struct {
		name, block, child string
		explicit           bool
	}{
		{"both", `{"system":"plant",` + freshness + `}`, "instance-key/1", true},
		{"freshness", `{` + freshness + `}`, "east/1", true},
		{"system", `{"system":"plant"}`, "instance-key/1", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session := startDefaultHuawei(t, familySmartLogger, huawei.SUN2000M1MonitoringProfileID, "east", 1, `,"pv":`+tc.block,
				dongleWords(1, 40126, 0, 5000), dongleWords(1, 47416, 0, 5000))
			want := gatewayHuaweiFacts(t, huawei.SUN2000M1MonitoringProfileID, tc.child)
			for index := range want {
				if tc.explicit {
					want[index].policy = explicitFreshness
				}
			}
			assertGatewayFacts(t, session, want)
			inverter := newGatewayAnchors(t).must(t, "resource.inverter", "", tc.child+"#1")
			found := false
			for _, route := range session.routes {
				found = found || *route.For.Key.Dimensions[0].Value.Text == string(inverter)
			}
			if !found {
				t.Fatalf("none of %d setting routes names the child inverter %s", len(session.routes), inverter)
			}
		})
	}
}

func TestHuaweiPlantAndChildTotalsKeepSeparateSubjects(t *testing.T) {
	const instanceKey = "east/1"
	instance := constructDefault(t, new(Factory), semdriver.Config{
		Instance: instanceKey, Enabled: true, Transport: json.RawMessage(`{"endpoint":"tcp://synthetic","dial_timeout":1}`),
		Options: json.RawMessage(`{"label":"east","family":"huawei.smartlogger","units":[1]}`),
	}).(*huaweiInstance)
	session := newGatewaySession(t, instanceKey)
	publishers, err := instance.makePublishers(session)
	if err != nil {
		t.Fatal(err)
	}
	cycle := huaweiDefaultsCycle(t, familySmartLogger, huawei.SUN2000M1MonitoringProfileID, 1)
	cycle.StartedAt, cycle.CompletedAt = time.Now(), time.Now()
	cycle.Plant = []huawei.ProviderPlantGroup{{Facts: []huawei.ProviderPlantFact{{
		Key: "plant_total_energy", Offset: 40560, Unit: "kWh", Availability: huawei.FactValue, Value: huawei.Decimal{Coefficient: 5000},
	}}}}
	nodes, err := publishHuaweiPV(context.Background(), publishers.session, publishers.pv, familySmartLogger, cycle,
		storage.Receipt{ObservationID: "synthetic", Wall: cycle.CompletedAt, Mono: time.Second, ClockEpoch: "clock:synthetic", Evidence: []string{"synthetic"}})
	if err != nil {
		t.Fatal(err)
	}
	child := session.anchors.must(t, "resource.pv_system", "", "east/1")
	plant := session.anchors.must(t, "resource.pv_system", "", "east/1/plant")
	assertGatewayFacts(t, session, []gatewayFact{
		{"pv.energy.generated", "pv.dimension.system", child, "44424", 3, "unit.joule", gatewayHuawei},
		{"pv.energy.generated", "pv.dimension.system", plant, "18", 9, "unit.joule", gatewayHuawei},
	})
	slots := map[semreg.ResourceID]string{}
	for _, node := range instance.settingNodes(nodes) {
		slots[node.Ref.ID] = node.Key.Anchor.Slot
	}
	if slots[plant] != instanceKey || slots[child] != instanceKey+"/1" {
		t.Fatalf("setting owners see the plant as %q and the child as %q", slots[plant], slots[child])
	}
}

func TestSettingNodesKeepReferencesUnderTheInstanceSlots(t *testing.T) {
	instance := constructDefault(t, new(Factory), semdriver.Config{
		Instance: "instance-key", Enabled: true, Transport: json.RawMessage(`{"endpoint":"tcp://synthetic","dial_timeout":1}`),
		Options: json.RawMessage(`{"label":"east","family":"huawei.smartlogger","units":[1]}`),
	}).(*huaweiInstance)
	publishers, err := instance.makePublishers(newGatewaySession(t, "instance-key"))
	if err != nil {
		t.Fatal(err)
	}
	cycle := huaweiDefaultsCycle(t, familySmartLogger, huawei.SUN2000M1MonitoringProfileID, 1)
	cycle.StartedAt, cycle.CompletedAt = time.Now(), time.Now()
	instance.access = &tcpRegisterAccess{connectedAt: cycle.StartedAt}
	nodes, err := publishHuaweiPV(context.Background(), publishers.session, publishers.pv, familySmartLogger, cycle,
		storage.Receipt{ObservationID: "synthetic", Wall: cycle.CompletedAt, Mono: time.Second, ClockEpoch: "clock:synthetic", Evidence: []string{"synthetic"}})
	if err != nil {
		t.Fatal(err)
	}
	inverters := 0
	for index, node := range instance.settingNodes(nodes) {
		if node.Ref != nodes[index].Ref {
			t.Fatal("a setting node names another resource")
		}
		if node.Key.Kind == "resource.inverter" {
			inverters++
			if nodes[index].Key.Anchor.Slot != "east/1#1" || node.Key.Anchor.Slot != "instance-key/1#1" {
				t.Fatalf("inverter slot %s became %s", nodes[index].Key.Anchor.Slot, node.Key.Anchor.Slot)
			}
		}
	}
	if inverters != 1 {
		t.Fatalf("%d inverter nodes, want 1", inverters)
	}
}

func TestSunSpecRTUDefaultsUseTheSunSpecIdentity(t *testing.T) {
	for _, tc := range []struct {
		name, block, system string
		energy              semreg.FreshnessPolicy
	}{
		{"unit only", "", gatewayOperatorSlot("Fronius", "Symo", "sanitized"), gatewayTelemetry},
		{"explicit", `,"pv":{"system":"solar-array",` + explicitFreshnessJSON(t) + `}`, "solar-array", explicitFreshness},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := sunSpecRTUTestConfig("/dev/synthetic-sunspec")
			config.Options = json.RawMessage(`{"sunspec_rtu":{"unit_id":7` + tc.block + `}}`)
			instance := constructSunSpecRTU(t, config)
			endpoint := &sunSpecRTUTestEndpoint{generation: 1, image: sunSpecRTUImage(t, 103, 123.4, false)}
			instance.open = func(config modbus.RTUProductionConfig) (sunSpecRTUEndpoint, error) {
				endpoint.admission = config.Admission
				return endpoint, nil
			}
			session := newGatewaySession(t, "solar-east")
			startDefaultInstance(t, instance, session)
			inverter := newGatewayAnchors(t).must(t, "resource.inverter", "", gatewayOperatorSlot("Fronius", "Symo", "sanitized"))
			assertGatewayFacts(t, session, []gatewayFact{
				{"pv.ac.aggregate_active_power", "pv.dimension.inverter", inverter, "1234", -1, "unit.watt", tc.energy},
			})
			if slots := session.slots("resource.pv_system"); !reflect.DeepEqual(slots, []string{tc.system}) {
				t.Fatalf("PV system slots %v, want %s", slots, tc.system)
			}
		})
	}
}

func TestGrowattDefaultsPublishThePackAlone(t *testing.T) {
	for _, tc := range []struct {
		name, block string
		policy      semreg.FreshnessPolicy
		resources   []semreg.DefinitionID
	}{
		{"unit only", "", gatewayBattery, []semreg.DefinitionID{"resource.battery_pack"}},
		{"explicit", `,"battery":"battery","system":"system",` + explicitFreshnessJSON(t), explicitFreshness,
			[]semreg.DefinitionID{"resource.battery", "resource.battery_pack", "resource.storage_system"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := growattTestConfig()
			config.Options = json.RawMessage(`{"growatt_bms_rs485":{"unit_id":1` + tc.block + `}}`)
			instance := constructDefault(t, new(Factory), config).(*growattInstance)
			endpoint := growattTestEndpoint(t)
			for index := range endpoint.windows {
				if window := &endpoint.windows[index]; window.Offset == 13 {
					window.Words[6] = 2 // charging
				}
			}
			instance.open = func(config modbus.RTUProductionConfig) (growattEndpoint, error) {
				endpoint.admission = config.Admission
				return endpoint, nil
			}
			session := newGatewaySession(t, "battery-east")
			startDefaultInstance(t, instance, session)
			asset, _ := session.Prepare(nil)
			sum := sha256.Sum256([]byte("helianthus.gateway.storage.pack_slot/v1\x00" + string(asset.AssetID)))
			slot := hex.EncodeToString(sum[:])[:32]
			if slots := session.slots("resource.battery_pack"); !reflect.DeepEqual(slots, []string{slot}) {
				t.Fatalf("pack slots %v do not follow the gateway rule for the session asset", slots)
			}
			pack := newGatewayAnchors(t).must(t, "resource.battery_pack", "", slot)
			assertGatewayFacts(t, session, []gatewayFact{
				{"storage.capacity.charge", "storage.dimension.pack", pack, "5", -1, "unit.ampere_hour", tc.policy},
				{"storage.capacity.discharge", "storage.dimension.pack", pack, "6", -1, "unit.ampere_hour", tc.policy},
				{"storage.pack.current", "storage.dimension.pack", pack, "-1", 0, "unit.ampere", tc.policy},
				{"storage.pack.voltage", "storage.dimension.pack", pack, "52", 0, "unit.volt", tc.policy},
				{"storage.state.soc", "storage.dimension.pack", pack, "75", -2, "unit.ratio", tc.policy},
				{"storage.temperature.pack", "storage.dimension.pack", pack, "29815", -2, "unit.kelvin", tc.policy},
				{"storage.status.operating", "storage.dimension.pack", pack, "active", 0, "", tc.policy},
			})
			for _, kind := range []semreg.DefinitionID{"resource.battery", "resource.battery_pack", "resource.storage_system"} {
				want := 0
				for _, listed := range tc.resources {
					if listed == kind {
						want = 1
					}
				}
				if got := len(session.slots(kind)); got != want {
					t.Errorf("published %d %s, want %d", got, kind, want)
				}
			}
			for _, fact := range session.facts() {
				if fact.FreshnessPolicy != tc.policy {
					t.Errorf("%s freshness = %+v, want %+v", fact.Key.FactID, fact.FreshnessPolicy, tc.policy)
				}
			}
		})
	}
}

func TestBatteryBlocksTakeTheGatewayFreshness(t *testing.T) {
	for _, tc := range []struct {
		name, family, block string
		want                semreg.FreshnessPolicy
	}{
		{"SunSpec default", familySunSpec, `"storage":{"battery":"battery-east"}`, gatewayBattery},
		{"SunSpec explicit", familySunSpec, `"storage":{"battery":"battery-east",` + explicitFreshnessJSON(t) + `}`, explicitFreshness},
		{"Huawei default", familySDongle, `"huawei_storage":{"system":"storage-east"}`, gatewayBattery},
		{"Huawei explicit", familySDongle, `"huawei_storage":{"system":"storage-east",` + explicitFreshnessJSON(t) + `}`, explicitFreshness},
	} {
		t.Run(tc.name, func(t *testing.T) {
			options := planDefaultOptions(t, `{"label":"east","family":"`+tc.family+`",`+tc.block+`}`)
			got := semreg.FreshnessPolicy{}
			if options.Storage != nil {
				got = options.Storage.Freshness
				if options.Storage.Battery != "battery-east" || options.Storage.System != "" {
					t.Fatalf("battery operands changed: %+v", options.Storage)
				}
			}
			if options.HuaweiStorage != nil {
				got = options.HuaweiStorage.Freshness
				if options.HuaweiStorage.System != "storage-east" {
					t.Fatalf("battery operands changed: %+v", options.HuaweiStorage)
				}
			}
			if got != tc.want {
				t.Fatalf("freshness = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func planDefaultOptions(t *testing.T, options string) tcpOptions {
	t.Helper()
	factory := new(Factory)
	plans, err := factory.Plan(semdriver.Config{
		Instance: "instance-key", Enabled: true, Options: json.RawMessage(options),
		Transport: json.RawMessage(`{"endpoint":"tcp://synthetic","dial_timeout":1}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	return factory.planned[plans[0].Instance].tcp.options
}

func TestExplicitOperandsAreStillValidated(t *testing.T) {
	partial := `{"freshness":{"policy_id":"test.partial","version":"1.0.0"}}`
	tcp := json.RawMessage(`{"endpoint":"tcp://synthetic","dial_timeout":1}`)
	for name, tc := range map[string]struct {
		transport json.RawMessage
		options   string
	}{
		"SunSpec PV":      {tcp, `{"label":"east","family":"sunspec","pv":` + partial + `}`},
		"SmartLogger PV":  {tcp, `{"label":"east","family":"huawei.smartlogger","pv":` + partial + `}`},
		"S-Dongle PV":     {tcp, `{"label":"east","family":"huawei.sdongle","pv":` + partial + `}`},
		"SunSpec battery": {tcp, `{"label":"east","family":"sunspec","storage":` + partial + `}`},
		"Huawei battery":  {tcp, `{"label":"east","family":"huawei.sdongle","huawei_storage":` + partial + `}`},
		"EMMA PV":         {tcp, `{"label":"east","family":"huawei.emma","pv":{}}`},
		"RS-485 battery":  {growattTestConfig().Transport, `{"growatt_bms_rs485":{"unit_id":1,` + partial[1:] + `}`},
		"RTU PV":          {sunSpecRTUTestConfig("/dev/synthetic").Transport, `{"sunspec_rtu":{"unit_id":7,"pv":` + partial + `}}`},
	} {
		t.Run(name, func(t *testing.T) {
			for _, options := range []string{tc.options, strings.Replace(tc.options, partial[1:len(partial)-1], `"freshness":{}`, 1)} {
				_, err := new(Factory).Plan(semdriver.Config{Instance: "instance-key", Enabled: true, Transport: tc.transport, Options: json.RawMessage(options)})
				if err == nil || strings.Contains(err.Error(), "configuration object") {
					t.Errorf("plan error for %s = %v, want a freshness refusal", options, err)
				}
			}
		})
	}
	if options := planDefaultOptions(t, `{"label":"east","family":"huawei.emma"}`); options.PV == nil || !options.PV.formed {
		t.Fatal("an EMMA without a PV block did not form one")
	}
}

func TestDefaultDongleReplayCountsItsTransportEvents(t *testing.T) {
	replay := dongleChildReplay(t)
	transport := serveDefaultPeer(t, func(peer net.Conn) { _ = serveHuaweiExchanges(peer, replay) })
	factory := new(Factory)
	config := dongleReplayConfig(transport)
	config.Options = json.RawMessage(`{"label":"dongle-east","family":"huawei.sdongle","units":[1]}`)
	instance := constructDefault(t, factory, config)
	provider, err := newDongleReplayProvider()
	if err != nil {
		t.Fatal(err)
	}
	instance.(*huaweiInstance).provider = provider
	if text := factory.TransportMetrics(); text != "" {
		t.Fatalf("counts before the start: %s", text)
	}
	session := newGatewaySession(t, "dongle-east")
	startDefaultInstance(t, instance, session)
	registers, pages := 0, 0
	for _, exchange := range replay {
		if exchange.request[0] == byte(modbus.FunctionReadHoldingRegisters) {
			registers++
		} else {
			pages++
		}
	}
	want := transportHeader
	for _, line := range []struct {
		function, outcome string
		count             int
	}{{"fc03", "response_receive", registers}, {"fc03", "write_invocation", registers}, {"fc2b_mei0e", "response_receive", pages}, {"fc2b_mei0e", "write_invocation", pages}} {
		want += transportLine(familySDongle, line.function, line.outcome, uint64(line.count))
	}
	if got := factory.TransportMetrics(); got != want {
		t.Fatalf("running counts:\n%s\nwant:\n%s", got, want)
	}
	if report := instance.Stop(context.Background()); !report.Confirmed {
		t.Fatalf("stop: %+v", report)
	}
	if text := factory.TransportMetrics(); text != "" {
		t.Fatalf("a stopped instance still counts: %s", text)
	}
}

const transportHeader = "# HELP helianthus_huawei_transport_events_total Read-only Huawei native transport events.\n" +
	"# TYPE helianthus_huawei_transport_events_total counter\n"

func transportLine(family, function, outcome string, count uint64) string {
	return fmt.Sprintf("helianthus_huawei_transport_events_total{family=\"%s\",function=\"%s\",outcome=\"%s\"} %d\n", family, function, outcome, count)
}

func recordTransport(counter *huaweiTransportCounter, function modbus.FunctionCode, kind modbus.TCPTransportEventKind, times int) {
	for range times {
		counter.RecordTCPTransportEvent(modbus.TCPTransportEvent{RequestedFunction: function, Kind: kind, Endpoint: "synthetic", UnitID: 3})
	}
}

func TestTransportMetricsCountFourEventsOfTwoReadFunctions(t *testing.T) {
	factory := new(Factory)
	logger := factory.huaweiTransport.counter(familySmartLogger)
	dongle := factory.huaweiTransport.counter(familySDongle)
	logger.start()
	dongle.start()
	for index, function := range []modbus.FunctionCode{modbus.FunctionReadHoldingRegisters, modbus.FunctionEncapsulatedInterface} {
		for offset, kind := range []modbus.TCPTransportEventKind{
			modbus.TCPEventCallerCancellation, modbus.TCPEventResponseReceive, modbus.TCPEventResponseTimerFire, modbus.TCPEventWriteInvocation,
		} {
			recordTransport(logger, function, kind, 4*index+offset+1)
		}
	}
	recordTransport(dongle, modbus.FunctionReadHoldingRegisters, modbus.TCPEventWriteInvocation, 9)

	want := transportHeader +
		transportLine("huawei.sdongle", "fc03", "write_invocation", 9) +
		transportLine("huawei.smartlogger", "fc03", "caller_cancellation", 1) +
		transportLine("huawei.smartlogger", "fc03", "response_receive", 2) +
		transportLine("huawei.smartlogger", "fc03", "response_timer_fire", 3) +
		transportLine("huawei.smartlogger", "fc03", "write_invocation", 4) +
		transportLine("huawei.smartlogger", "fc2b_mei0e", "caller_cancellation", 5) +
		transportLine("huawei.smartlogger", "fc2b_mei0e", "response_receive", 6) +
		transportLine("huawei.smartlogger", "fc2b_mei0e", "response_timer_fire", 7) +
		transportLine("huawei.smartlogger", "fc2b_mei0e", "write_invocation", 8)
	if got := factory.TransportMetrics(); got != want {
		t.Fatalf("metrics:\n%s\nwant:\n%s", got, want)
	}
}

func TestTransportMetricsWithoutACountHaveNoFamily(t *testing.T) {
	factory := new(Factory)
	if text := factory.TransportMetrics(); text != "" {
		t.Fatalf("an idle factory reported %q", text)
	}
	for _, tc := range []struct {
		family   string
		function modbus.FunctionCode
		kind     modbus.TCPTransportEventKind
	}{
		{"huawei.emma", modbus.FunctionReadHoldingRegisters, modbus.TCPEventWriteInvocation},
		{"sunspec", modbus.FunctionReadHoldingRegisters, modbus.TCPEventWriteInvocation},
		{familySmartLogger, modbus.FunctionReadInputRegisters, modbus.TCPEventWriteInvocation},
		{familySmartLogger, modbus.FunctionWriteMultipleRegisters, modbus.TCPEventWriteInvocation},
		{familySmartLogger, modbus.FunctionReadHoldingRegisters, modbus.TCPEventWriteReturn},
		{familySDongle, modbus.FunctionEncapsulatedInterface, modbus.TCPEventQuarantineTransition},
	} {
		counter := factory.huaweiTransport.counter(tc.family)
		counter.start()
		recordTransport(counter, tc.function, tc.kind, 1)
	}
	if text := factory.TransportMetrics(); text != "" {
		t.Fatalf("events outside the categories reported %q", text)
	}
}

func TestTransportMetricsSumTheRunningInstances(t *testing.T) {
	factory := new(Factory)
	first := factory.huaweiTransport.counter(familySDongle)
	second := factory.huaweiTransport.counter(familySDongle)
	first.start()
	second.start()
	recordTransport(first, modbus.FunctionReadHoldingRegisters, modbus.TCPEventResponseReceive, 2)
	recordTransport(second, modbus.FunctionReadHoldingRegisters, modbus.TCPEventResponseReceive, 3)
	line := func(count uint64) string {
		return transportHeader + transportLine("huawei.sdongle", "fc03", "response_receive", count)
	}
	if got := factory.TransportMetrics(); got != line(5) {
		t.Fatalf("two running instances: %s", got)
	}
	first.stop()
	if got := factory.TransportMetrics(); got != line(3) {
		t.Fatalf("after one stop: %s", got)
	}
	key := huaweiTransportKey{familySDongle, modbus.FunctionReadHoldingRegisters, modbus.TCPEventResponseReceive}
	second.totals[key] = ^uint64(0)
	recordTransport(second, modbus.FunctionReadHoldingRegisters, modbus.TCPEventResponseReceive, 1)
	if got := factory.TransportMetrics(); got != line(^uint64(0)) {
		t.Fatalf("a full counter wrapped: %s", got)
	}
}
