package driver

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-modbusreg/sunspec"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

const addressOnlySunSpec = `{"label":"east","family":"sunspec"}`

// The offsets of the model headers in the synthetic storage chain, and the end
// of its last model. The ordinal of Common is 1 and that of the meter 6.
const (
	addressControlsHeader = 95
	addressMeterHeader    = 205
	addressChainEnd       = 312

	addressPack  = "unit-1.position-1"
	addressMeter = "unit-1.position-6"
	// vendorModel occupies the space of a model without being one the chain
	// decodes.
	vendorModel = 64001
)

var gatewayMeter = gatewayPolicy("pv.telemetry.fast.v1", 30*time.Second, 300*time.Second)

func addressImage(t *testing.T) []uint16 {
	t.Helper()
	image := sunSpecStorageTestImage(t)
	setSunSpecText(image, 52, 16, "synthetic-a")
	return image
}

// withModels replaces the end of the chain with the given model blocks.
func withModels(image []uint16, models ...[]uint16) []uint16 {
	out := slices.Clone(image[:len(image)-2])
	for _, model := range models {
		out = append(out, model...)
	}
	return append(out, 0xffff, 0)
}

// derModel builds a model of the 700 or 800 series from named points.
func derModel(t *testing.T, id, length uint16, points map[string]uint16) []uint16 {
	t.Helper()
	registry, err := sunspec.NewStandardSunSpecDecoderRegistry(sunspec.ModelsRevisionV2)
	if err != nil {
		t.Fatal(err)
	}
	words := make([]uint16, int(length)+2)
	words[0], words[1] = id, length
	key := sunspec.DecoderKey{ModelID: id, ModelLength: length, SchemaRevision: sunspec.ModelsRevisionV2}
	for name, value := range points {
		field, isScale := strings.CutSuffix(name, "#sf")
		point, scale, ok := registry.FixedPointLayout(key, fmt.Sprintf("sunspec.der.v2.%d.%s", id, field))
		if !ok {
			t.Fatalf("model %d has no point %s", id, field)
		}
		if isScale {
			point = scale
		}
		// A point of more than one word holds its value in the last one.
		words[point.WordOffset+point.WordWidth-1] = value
	}
	return words
}

// portModel is a model 714 with one port of the given type: 0 is PV, 1 storage.
func portModel(portType uint16) []uint16 {
	words := make([]uint16, 45)
	words[0], words[1], words[4] = 714, 43, 1
	words[20], words[31] = portType, 400 // port type and DC voltage
	return words
}

func batteryModel(t *testing.T) []uint16 {
	return derModel(t, 802, 62, map[string]uint16{"V": 5120, "V#sf": 0xffff, "SoC": 777, "SoC#sf": 0xffff})
}

func capacityModel(t *testing.T) []uint16 {
	return derModel(t, 713, 7, map[string]uint16{"WHRtg": 10, "WHRtg#sf": 3, "SoC": 600, "SoC#sf": 0xffff})
}

func addressInverterSlot() string {
	return gatewayOperatorSlot("Synthetic maker", "Storage family", "synthetic-a")
}

func addressMeterFacts(t *testing.T, slot string, policy semreg.FreshnessPolicy) []gatewayFact {
	t.Helper()
	anchors := newGatewayAnchors(t)
	meter := anchors.must(t, "resource.meter", "", slot)
	phase := anchors.must(t, "resource.phase", meter, "phase_a")
	return []gatewayFact{
		{"infrastructure.ac.current", "infrastructure.dimension.phase", phase, "1", 1, "unit.ampere", policy},
		{"infrastructure.ac.voltage", "infrastructure.dimension.phase", phase, "23", 1, "unit.volt", policy},
		{"infrastructure.energy.export", "infrastructure.dimension.meter", meter, "36", 2, "unit.joule", policy},
		{"infrastructure.energy.import", "infrastructure.dimension.meter", meter, "72", 2, "unit.joule", policy},
	}
}

// couplings returns the interfaces each inverter is coupled to.
func couplings(session *gatewaySession) map[semreg.ResourceID][]semreg.ResourceID {
	out := map[semreg.ResourceID][]semreg.ResourceID{}
	for _, relation := range recordedSnapshot(session).Relations {
		if relation.Definition == couplingDefinition && !slices.Contains(out[relation.From], relation.To) {
			out[relation.From] = append(out[relation.From], relation.To)
		}
	}
	for _, targets := range out {
		slices.Sort(targets)
	}
	return out
}

func sortedSlots(session *gatewaySession, kind semreg.DefinitionID) []string {
	slots := session.slots(kind)
	slices.Sort(slots)
	return slices.Compact(slots)
}

func assertSlots(t *testing.T, session *gatewaySession, want map[semreg.DefinitionID][]string) {
	t.Helper()
	for _, kind := range []semreg.DefinitionID{"resource.battery", "resource.storage_system", "resource.battery_pack",
		"resource.meter", "resource.site", "resource.grid_connection"} {
		if got := sortedSlots(session, kind); !slices.Equal(got, want[kind]) {
			t.Errorf("%s slots = %v, want %v", kind, got, want[kind])
		}
	}
}

func assertNoSettingOwner(t *testing.T, session *gatewaySession) {
	t.Helper()
	if len(session.routes) != 0 || len(session.executors) != 0 {
		t.Errorf("an endpoint without a block declared %d setting routes and %d executors", len(session.routes), len(session.executors))
	}
}

func TestSunSpecAddressOnlyPublishesTheInverterBatteryAndMeter(t *testing.T) {
	anchors := newGatewayAnchors(t)
	inverter := anchors.must(t, "resource.inverter", "", addressInverterSlot())
	pack := anchors.must(t, "resource.battery_pack", "", addressPack)
	port := anchors.must(t, "resource.battery_pack", "", addressPack+"-port-1")
	soc := func(coefficient string, exponent int32) gatewayFact {
		return gatewayFact{"storage.state.soc", "storage.dimension.pack", pack, coefficient, exponent, "unit.ratio", gatewayBattery}
	}
	voltage := func(subject semreg.ResourceID, coefficient string, exponent int32) gatewayFact {
		return gatewayFact{"storage.pack.voltage", "storage.dimension.pack", subject, coefficient, exponent, "unit.volt", gatewayBattery}
	}
	withoutControls := func() []uint16 {
		image := addressImage(t)
		image[addressControlsHeader] = vendorModel
		return image
	}
	for _, tc := range []struct {
		name    string
		image   []uint16
		packs   []string
		battery []gatewayFact
	}{
		{"storage model 124", addressImage(t), []string{addressPack},
			[]gatewayFact{soc("75", -2), voltage(pack, "512", 0)}},
		{"battery model 802", withModels(withoutControls(), batteryModel(t)), []string{addressPack},
			[]gatewayFact{soc("777", -3), voltage(pack, "512", 0)}},
		{"storage models 713 and 714", withModels(withoutControls(), capacityModel(t), portModel(1)),
			[]string{addressPack, addressPack + "-port-1"}, []gatewayFact{soc("6", -1), voltage(port, "4", 2),
				{"storage.energy.nominal_capacity", "storage.dimension.pack", pack, "36", 6, "unit.joule", gatewayBattery}}},
		{"storage port of model 714 alone", withModels(withoutControls(), portModel(1)),
			[]string{addressPack, addressPack + "-port-1"}, []gatewayFact{voltage(port, "4", 2)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session, _ := startSunSpecImage(t, addressOnlySunSpec, tc.image)
			want := gatewaySunSpecFacts(t, addressInverterSlot())
			want = append(want, tc.battery...)
			want = append(want, addressMeterFacts(t, addressMeter, gatewayMeter)...)
			assertGatewayFacts(t, session, want)
			assertSlots(t, session, map[semreg.DefinitionID][]string{"resource.battery_pack": tc.packs, "resource.meter": {addressMeter}})
			var interfaces []semreg.ResourceID
			for _, slot := range tc.packs {
				parent := anchors.must(t, "resource.battery_pack", "", slot)
				interfaces = append(interfaces, anchors.must(t, "resource.storage_interface", parent, "dc"))
			}
			slices.Sort(interfaces)
			if got := couplings(session); !reflect.DeepEqual(got, map[semreg.ResourceID][]semreg.ResourceID{inverter: interfaces}) {
				t.Errorf("couplings %v, want %s to %v", got, inverter, interfaces)
			}
			assertNoSettingOwner(t, session)
		})
	}
}

// A device of the 700 series states its inverter values in model 701 alone.
func TestSunSpecAddressOnlyPublishesASeries700Chain(t *testing.T) {
	der := managedDERPowerImage(t)
	chain := slices.Clone(der[:len(der)-2])
	for _, model := range [][]uint16{capacityModel(t), portModel(1), addressImage(t)[addressMeterHeader:addressChainEnd]} {
		chain = append(chain, model...)
	}
	session, requests := startSunSpecImage(t, addressOnlySunSpec, append(chain, 0xffff, 0))
	// The signature, five model headers with their payloads, the second read of
	// the long model 701 and the end marker.
	if got := requests.Load(); got != 13 {
		t.Errorf("startup sent %d requests, want one 13-request chain", got)
	}
	facts := map[semreg.DefinitionID]bool{}
	for _, fact := range session.facts() {
		facts[fact.Key.FactID] = true
	}
	for _, id := range []semreg.DefinitionID{"pv.ac.aggregate_active_power", "storage.state.soc", "storage.pack.voltage", "infrastructure.energy.import"} {
		if !facts[id] {
			t.Errorf("%s is not published", id)
		}
	}
	// The meter is the fifth model of the chain.
	assertSlots(t, session, map[semreg.DefinitionID][]string{
		"resource.battery_pack": {addressPack, addressPack + "-port-1"}, "resource.meter": {"unit-1.position-5"}})
	got := couplings(session)
	if len(got) != 1 {
		t.Fatalf("%d coupled inverters, want 1", len(got))
	}
	for _, interfaces := range got {
		if len(interfaces) != 2 {
			t.Errorf("the inverter is coupled to %v, want the interface of the pack and of its port", interfaces)
		}
	}
	assertNoSettingOwner(t, session)
}

// Model 701 beside a 100 series model states no second inverter value, when the
// vendor profile alone admits the 100 series model and when a reading leaves it
// unqualified.
func TestSunSpecAddressOnlyKeepsOneInverterPowerBesideModel701(t *testing.T) {
	registry, err := sunspec.NewStandardSunSpecDecoderRegistry(sunspec.ModelsRevisionV1)
	if err != nil {
		t.Fatal(err)
	}
	cabinet, _, ok := registry.FixedPointLayout(sunspec.DecoderKey{ModelID: 103, ModelLength: 50,
		SchemaRevision: sunspec.ModelsRevisionV1}, "inverter.temperature.cabinet")
	if !ok {
		t.Fatal("fixture cabinet temperature has no offset")
	}
	temperature := 121 + int(cabinet.WordOffset)
	const power = semreg.DefinitionID("pv.ac.aggregate_active_power")
	powers := func(session *gatewaySession) map[semreg.CandidateID]string {
		out := map[semreg.CandidateID]string{}
		for _, batch := range session.batches {
			for _, fact := range batch.FactUpserts {
				if fact.Key.FactID == power {
					number := fact.Value.Quantity.Number
					out[fact.CandidateID] = fmt.Sprintf("%se%d", number.Coefficient, number.Exponent10)
				}
			}
		}
		return out
	}
	assertOnlyModel103 := func(t *testing.T, session *gatewaySession) {
		t.Helper()
		got := powers(session)
		if len(got) != 1 {
			t.Fatalf("inverter power candidates %v, want the one of model 103", got)
		}
		for _, value := range got {
			if value != "25e2" {
				t.Fatalf("inverter power %s, want 25e2 of model 103", value)
			}
		}
	}
	image := func(t *testing.T) []uint16 {
		return withModels(addressImage(t), managedDERPowerImage(t)[70:225])
	}

	t.Run("admitted by the vendor profile alone", func(t *testing.T) {
		words := image(t)
		setSunSpecText(words, 4, 16, "Fronius")
		words[temperature] = 0x8000
		session, _ := startSunSpecImage(t, addressOnlySunSpec, words)
		assertOnlyModel103(t, session)
	})

	t.Run("unqualified for one reading", func(t *testing.T) {
		words := image(t)
		requests := new(atomic.Int32)
		transport := serveDefaultPeer(t, func(peer net.Conn) { serveSunSpecRegisters(peer, words, requests) })
		instance := constructDefault(t, new(Factory), semdriver.Config{Instance: "solar-east", Enabled: true, Transport: transport,
			Options: json.RawMessage(`{"label":"east","family":"sunspec",` + nativePacing(time.Hour) + `}`)})
		session := newGatewaySession(t, "solar-east")
		startDefaultInstance(t, instance, session)
		assertOnlyModel103(t, session)
		// The peer reads the image only while it answers, and the cycle is an hour.
		good := words[temperature]
		for _, word := range []uint16{0x8000, good} {
			words[temperature] = word
			before := requests.Load()
			instance.(*sunSpecInstance).refresh(managedStepContext(t))
			if requests.Load() == before {
				t.Fatal("the refresh read nothing")
			}
			assertOnlyModel103(t, session)
		}
	})
}

func TestSunSpecAddressOnlyCouplesEachBatteryToItsOwnInverter(t *testing.T) {
	first := addressImage(t)
	// The second device repeats the Common and inverter models of the first and
	// carries a battery model.
	common, inverter := slices.Clone(first[2:69]), slices.Clone(first[121:173])
	setSunSpecText(common, 50, 16, "synthetic-b")
	image := withModels(first, common, inverter, batteryModel(t))
	session, _ := startSunSpecImage(t, addressOnlySunSpec, image)

	anchors := newGatewayAnchors(t)
	want := map[semreg.ResourceID][]semreg.ResourceID{}
	// The first device has six models, so the second Common model is the seventh.
	for serial, slot := range map[string]string{"synthetic-a": addressPack, "synthetic-b": "unit-1.position-7"} {
		from := anchors.must(t, "resource.inverter", "", gatewayOperatorSlot("Synthetic maker", "Storage family", serial))
		pack := anchors.must(t, "resource.battery_pack", "", slot)
		want[from] = []semreg.ResourceID{anchors.must(t, "resource.storage_interface", pack, "dc")}
	}
	if got := couplings(session); !reflect.DeepEqual(got, want) {
		t.Fatalf("couplings %v, want %v", got, want)
	}
}

func TestSunSpecAddressOnlyWithoutAStorageOrMeterModel(t *testing.T) {
	bare := func() []uint16 {
		image := addressImage(t)
		image[addressControlsHeader], image[addressMeterHeader] = vendorModel, vendorModel
		return image
	}
	rated := func() []uint16 {
		image := addressImage(t)
		replaceStorageWithRating(t, image)
		image[addressMeterHeader] = vendorModel
		return image
	}
	for name, image := range map[string][]uint16{
		"no storage or meter model": bare(),
		"rating model 120":          rated(),
		"PV port of model 714":      withModels(bare(), portModel(0)),
	} {
		t.Run(name, func(t *testing.T) {
			session, _ := startSunSpecImage(t, addressOnlySunSpec, image)
			assertGatewayFacts(t, session, gatewaySunSpecFacts(t, addressInverterSlot()))
			assertSlots(t, session, nil)
			if got := session.slots("resource.storage_interface"); len(got) != 0 {
				t.Errorf("storage interfaces %v without a battery", got)
			}
		})
	}
}

func TestSunSpecAddressOnlyWalksTheChainOnce(t *testing.T) {
	// The signature, six model headers with their payloads and the end marker.
	const chainRequests = 14
	session, requests := startSunSpecImage(t, addressOnlySunSpec, addressImage(t))
	if got := requests.Load(); got != chainRequests {
		t.Errorf("startup sent %d requests, want one %d-request chain", got, chainRequests)
	}
	assertSlots(t, session, map[semreg.DefinitionID][]string{"resource.battery_pack": {addressPack}, "resource.meter": {addressMeter}})
	assertNoSettingOwner(t, session)
}

// A block the options hold keeps the publication as it was: nothing is formed
// beside it.
func TestSunSpecEndpointWithABlockFormsNoOtherBlock(t *testing.T) {
	for _, tc := range []struct {
		name, block string
		want        map[semreg.DefinitionID][]string
	}{
		{"pv", `"pv":{}`, nil},
		{"storage", `"storage":{"segments":[{"position":1,"pack":"pack-east"}]}`,
			map[semreg.DefinitionID][]string{"resource.battery_pack": {"pack-east"}}},
		{"meter", `"meter":{}`, map[semreg.DefinitionID][]string{"resource.meter": {addressMeter}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session, _ := startSunSpecImage(t, `{"label":"east","family":"sunspec",`+tc.block+`}`, addressImage(t))
			assertSlots(t, session, tc.want)
		})
	}
}

func TestSunSpecMeterBlockWithoutFreshnessTakesTheDefault(t *testing.T) {
	for _, tc := range []struct {
		name, block string
		policy      semreg.FreshnessPolicy
	}{
		{"absent", `{}`, gatewayMeter},
		{"explicit", `{` + explicitFreshnessJSON(t) + `}`, explicitFreshness},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session, _ := startSunSpecImage(t, `{"label":"east","family":"sunspec","meter":`+tc.block+`}`, addressImage(t))
			assertGatewayFacts(t, session, addressMeterFacts(t, addressMeter, tc.policy))
		})
	}
	for _, partial := range []string{`{}`, `{"policy_id":"test.partial","version":"1.0.0"}`} {
		_, err := new(Factory).Plan(semdriver.Config{Instance: "instance-key", Enabled: true,
			Transport: json.RawMessage(`{"endpoint":"tcp://synthetic","dial_timeout":1}`),
			Options:   json.RawMessage(`{"label":"east","family":"sunspec","meter":{"freshness":` + partial + `}}`)})
		if err == nil || strings.Contains(err.Error(), "configuration object") {
			t.Errorf("plan error for meter freshness %s = %v, want a freshness refusal", partial, err)
		}
	}
}

// A battery value that a later reading no longer states is withdrawn, as with a
// storage block.
func TestSunSpecAddressOnlyWithdrawsABatteryTheChainNoLongerStates(t *testing.T) {
	image := addressImage(t)
	requests := new(atomic.Int32)
	transport := serveDefaultPeer(t, func(peer net.Conn) { serveSunSpecRegisters(peer, image, requests) })
	instance := constructDefault(t, new(Factory), semdriver.Config{Instance: "solar-east", Enabled: true, Transport: transport,
		Options: json.RawMessage(`{"label":"east","family":"sunspec",` + nativePacing(time.Hour) + `}`)})
	session := newGatewaySession(t, "solar-east")
	startDefaultInstance(t, instance, session)
	pack := newGatewayAnchors(t).must(t, "resource.battery_pack", "", addressPack)
	published, ok := session.facts()[factSubject("storage.state.soc", "storage.dimension.pack", pack)]
	if !ok {
		t.Fatal("startup published no state of charge")
	}
	// The peer reads the image only while it answers, and the cycle is an hour.
	image[addressControlsHeader] = vendorModel
	before := len(session.batches)
	instance.(*sunSpecInstance).refresh(managedStepContext(t))
	for _, batch := range session.batches[before:] {
		if slices.Contains(batch.FactWithdrawals, published.CandidateID) {
			return
		}
	}
	t.Fatalf("the state of charge %s was not withdrawn", published.CandidateID)
}

func TestSunSpecAddressOnlyKeepsItsResourcesAfterARestart(t *testing.T) {
	t.Parallel()
	peer, state := startNativePeer(t, addressImage(t)), t.TempDir()
	open := func() (*nativeTestHost, semreg.Snapshot) {
		host := openNativeTestHost(t, state, semdriver.Config{Instance: "solar-east", Enabled: true,
			Transport: mixedReplayTransport(t, peer.listener),
			Options:   json.RawMessage(`{"label":"east","family":"sunspec",` + nativePacing(time.Hour) + `}`)}, nil)
		return host, host.snapshot(t)
	}
	host, first := open()
	counts := map[semreg.DefinitionID]int{}
	for _, kind := range resourceKinds(first) {
		counts[kind]++
	}
	for _, kind := range []semreg.DefinitionID{"resource.battery_pack", "resource.storage_interface", "resource.meter"} {
		if counts[kind] != 1 {
			t.Fatalf("%d %s, want 1", counts[kind], kind)
		}
	}
	if err := host.Close(managedStepContext(t)); err != nil {
		t.Fatal(err)
	}
	_, second := open()
	assertSameGraph(t, second, first)
}

func TestProtocolIIPlansAndPublishesWithoutAFreshnessPolicy(t *testing.T) {
	for _, family := range []string{"MAX", "MID", "MAC"} {
		t.Run(family, func(t *testing.T) {
			ctx := context.Background()
			config := protocolIITestConfig(family)
			config.Options = json.RawMessage(`{"protocol_ii":{"family":"` + family + `","unit_id":17}}`)
			instance := constructDefault(t, new(Factory), config)
			endpoint := &protocolIITestEndpoint{t: t}
			instance.(*protocolIIInstance).open = func(config modbus.RTUProductionConfig) (growattEndpoint, error) {
				endpoint.admission = config.Admission
				return endpoint, nil
			}
			session := &growattTestSession{members: map[string]semdriver.NativeReader{}}
			if err := instance.Start(ctx, session); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { instance.Stop(ctx) })
			if len(session.batch.FactUpserts) == 0 {
				t.Fatal("no value was published")
			}
			for _, fact := range session.batch.FactUpserts {
				if fact.FreshnessPolicy != gatewayMeter {
					t.Errorf("%s freshness = %+v, want %+v", fact.Key.FactID, fact.FreshnessPolicy, gatewayMeter)
				}
			}
		})
	}
	for _, partial := range []string{`{}`, `{"policy_id":"test.partial","version":"1.0.0"}`} {
		config := protocolIITestConfig("MID")
		config.Options = json.RawMessage(`{"protocol_ii":{"family":"MID","unit_id":17,"freshness":` + partial + `}}`)
		_, err := new(Factory).Plan(config)
		if err == nil || strings.Contains(err.Error(), "configuration object") {
			t.Errorf("plan error for protocol_ii freshness %s = %v, want a freshness refusal", partial, err)
		}
	}
}
