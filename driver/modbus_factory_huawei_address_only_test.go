package driver

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"maps"
	"math/big"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-modbusreg/huawei"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// addressOnlyConfig is the record of an endpoint that names its address, family
// and units: no pv, huawei_storage or huawei_meter block.
func addressOnlyConfig(t *testing.T, family, units string, cycle time.Duration, replies map[string][]byte) semdriver.Config {
	t.Helper()
	listener := mixedReplayListener(t)
	go serveDongleReplies(listener, replies)
	return semdriver.Config{Instance: "endpoint-east", Enabled: true, Transport: mixedReplayTransport(t, listener),
		Options: json.RawMessage(`{"label":"east","family":"` + family + `","units":` + units + `,` + nativePacing(cycle) + `}`)}
}

// unpacedProvider gives the instance the real read-only provider of its family
// on a clock that does not wait between requests.
func unpacedProvider(t *testing.T, family string, units ...uint8) func(semdriver.Instance) {
	return func(instance semdriver.Instance) {
		now := time.Now()
		options := huawei.ProviderConfig{Source: "east", AllowedUnits: units,
			Clock: func() time.Time { return now },
			Wait:  func(ctx context.Context, gap time.Duration) error { now = now.Add(gap); return ctx.Err() },
		}
		var provider huaweiReadProvider
		var err error
		switch family {
		case familySmartLogger:
			provider, err = huawei.NewSmartLoggerReadOnlyProvider(options)
		case familySDongle:
			provider, err = huawei.NewSDongleReadOnlyProvider(options)
		case familyEMMA:
			provider, err = huawei.NewEMMAReadOnlyProvider(options)
		}
		if err != nil {
			t.Error(err)
			return
		}
		instance.(*huaweiInstance).provider = provider
	}
}

func replayReplies(script []huaweiExchange) map[string][]byte {
	replies := make(map[string][]byte, len(script))
	for _, exchange := range script {
		replies[string(exchange.unit)+string(exchange.request)] = exchange.response
	}
	return replies
}

// setRegisters writes words into every recorded register reply of a unit that
// covers them.
func setRegisters(t *testing.T, replies map[string][]byte, unit byte, offset uint16, words ...uint16) {
	t.Helper()
	written := 0
	for key, response := range replies {
		request, ours := strings.CutPrefix(key, string(unit))
		if !ours || len(request) != 5 || request[0] != 3 {
			continue
		}
		first, quantity := int(binary.BigEndian.Uint16([]byte(request[1:3]))), int(binary.BigEndian.Uint16([]byte(request[3:5])))
		if len(response) != 2+2*quantity {
			continue
		}
		patched := slices.Clone(response)
		for index, word := range words {
			if at := int(offset) + index - first; at >= 0 && at < quantity {
				binary.BigEndian.PutUint16(patched[2+2*at:], word)
				written++
			}
		}
		replies[key] = patched
	}
	if written < len(words) {
		t.Fatalf("the recorded replies of unit %d do not cover %d words at %d", unit, len(words), offset)
	}
}

func addRegisters(replies map[string][]byte, unit byte, offset uint16, words ...uint16) {
	exchange := dongleWords(unit, offset, words...)
	replies[string(unit)+string(exchange.request)] = exchange.response
}

// dongleAddressReplies is two inverters behind one S-Dongle. Unit 1 has the
// meter; unit 2 answers its meter area with an exception.
func dongleAddressReplies(t *testing.T, running ...uint16) map[string][]byte {
	t.Helper()
	replies := couplingDongleReplies(t, running...)
	setRegisters(t, replies, 1, 32080, 0, 5100) // 5.100 kW
	setRegisters(t, replies, 2, 32080, 0, 4200) // 4.200 kW
	setRegisters(t, replies, 1, 32089, 512)     // grid connected
	setRegisters(t, replies, 1, 37004, 607)     // 60.7 %
	setRegisters(t, replies, 2, 37004, 708)     // 70.8 %
	setRegisters(t, replies, 1, 37101, 0, 2300) // phase A 230.0 V
	setRegisters(t, replies, 1, 37107, 0, 410)  // phase A 4.10 A
	setRegisters(t, replies, 1, 37113, 0, 1500) // 1500 W
	setRegisters(t, replies, 1, 37119, 0, 1234) // exported 12.34 kWh
	setRegisters(t, replies, 1, 37121, 0, 567)  // imported 5.67 kWh
	for _, meter := range []struct{ offset, quantity uint16 }{{37100, 1}, {37101, 24}, {37125, 1}, {37126, 13}} {
		delete(replies, string(byte(2))+string(dongleWords(2, meter.offset, make([]uint16, meter.quantity)...).request))
	}
	return replies
}

// loggerAddressReplies is a SmartLogger that lists one inverter with a battery
// at unit 3 and a meter at unit 11.
func loggerAddressReplies(t *testing.T) map[string][]byte {
	t.Helper()
	script := catalogBatteryReplay(t, smartLoggerBatteryIdentityReplay())
	self := "1=Smart Logger;2=V300R023C10SPC620;5=0;8=SmartLogger"
	child := "1=" + batteryReplayModel + ";2=" + batteryReplaySoftware + ";5=3;8=SUN2000"
	meter := "1=PowerMeter;5=11;8=PowerMeter"
	script[1].response = dongleReplayPage(3, 3, []byte{0x87, 1, 3}, dongleIdentityObject(0x88, self),
		dongleIdentityObject(0x89, child), dongleIdentityObject(0x8a, meter))
	replies := replayReplies(script)
	words := make([]uint16, 33)
	words[1], words[13], words[19] = 23001, 114, 600 // 230.01 V, 11.4 A, 0.600 kW
	addRegisters(replies, 11, 32260, words...)
	words = make([]uint16, 30)
	words[9], words[17], words[25] = 10000, 2000, 8000 // the three counters
	addRegisters(replies, 11, 32335, words...)
	setRegisters(t, replies, 3, 32080, 0, 5100)
	return replies
}

// emmaAddressReplies is an EMMA with one inverter with a battery at unit 3,
// its built-in sensor and its site groups.
func emmaAddressReplies(t *testing.T) map[string][]byte {
	t.Helper()
	replies := replayReplies(catalogBatteryReplay(t, emmaBatteryIdentityReplay()))
	setRegisters(t, replies, 3, 32080, 0, 5100)
	setRegisters(t, replies, 0, 30308, 0, 0, 0, 30000) // charged 300.00 kWh
	setRegisters(t, replies, 0, 30314, 0, 0, 0, 20000) // discharged 200.00 kWh
	setRegisters(t, replies, 0, 30326, 0, 0, 0, 50000) // consumed 500.00 kWh
	setRegisters(t, replies, 0, 30332, 0, 0, 0, 1000)  // exported 10.00 kWh
	setRegisters(t, replies, 0, 30338, 0, 0, 0, 2000)  // supplied 20.00 kWh
	setRegisters(t, replies, 0, 30364, 0, 2300)        // inverter power 2.300 kW
	setRegisters(t, replies, 0, 31639, 0, 23002)       // phase A 230.02 V
	setRegisters(t, replies, 0, 31651, 0, 41)          // phase A 4.1 A
	return replies
}

// publishedCut is a snapshot with every resource named by its slot, after the
// slot of its parent for a component.
type publishedCut struct {
	ids      map[string]semreg.ResourceID
	values   map[string]string
	policies map[string]semreg.FreshnessPolicy
	received map[string]semreg.TimePoint
}

func publishedCutOf(t *testing.T, snapshot semreg.Snapshot) publishedCut {
	t.Helper()
	resources := map[semreg.ResourceID]semreg.Resource{}
	for _, resource := range snapshot.Resources {
		resources[resource.ResourceID] = resource
	}
	var name func(semreg.ResourceID) string
	name = func(id semreg.ResourceID) string {
		resource := resources[id]
		if resource.Anchor.Slot == nil {
			t.Fatalf("resource %s has no slot", id)
		}
		if resource.Anchor.Parent != nil {
			return name(*resource.Anchor.Parent) + "/" + *resource.Anchor.Slot
		}
		return *resource.Anchor.Slot
	}
	cut := publishedCut{ids: map[string]semreg.ResourceID{}, values: map[string]string{},
		policies: map[string]semreg.FreshnessPolicy{}, received: map[string]semreg.TimePoint{}}
	for id, resource := range resources {
		key := strings.TrimPrefix(string(resource.Kind), "resource.") + " " + name(id)
		if _, twice := cut.ids[key]; twice {
			t.Fatalf("two resources are %q", key)
		}
		cut.ids[key] = id
	}
	for _, fact := range snapshot.Facts {
		if len(fact.Key.Dimensions) == 0 {
			continue
		}
		subject := semreg.ResourceID(*fact.Key.Dimensions[0].Value.Text)
		resource, ok := resources[subject]
		if !ok {
			continue
		}
		key := strings.TrimPrefix(string(resource.Kind), "resource.") + " " + name(subject) + " " + string(fact.Key.FactID)
		for _, candidate := range fact.Candidates {
			switch {
			case candidate.Value == nil:
				continue
			case candidate.Value.Quantity != nil:
				cut.values[key] = decimalText(t, candidate.Value.Quantity.Number) + " " + strings.TrimPrefix(string(candidate.Value.Quantity.Unit), "unit.")
			case candidate.Value.Symbol != nil:
				cut.values[key] = candidate.Value.Symbol.Token
			}
			cut.policies[key], cut.received[key] = candidate.FreshnessPolicy, candidate.Times.ReceivedAt
		}
	}
	return cut
}

func decimalText(t *testing.T, number semreg.Decimal) string {
	t.Helper()
	value, ok := new(big.Rat).SetString(fmt.Sprintf("%se%d", number.Coefficient, number.Exponent10))
	if !ok {
		t.Fatalf("decimal %+v", number)
	}
	if value.IsInt() {
		return value.Num().String()
	}
	return strings.TrimRight(value.FloatString(6), "0")
}

// of lists the slots of the resources of one kind.
func (c publishedCut) of(kind string) []string {
	out := []string{}
	for key := range c.ids {
		if slot, ok := strings.CutPrefix(key, kind+" "); ok {
			out = append(out, slot)
		}
	}
	slices.Sort(out)
	return out
}

func (c publishedCut) require(t *testing.T, want map[string]string) {
	t.Helper()
	for key, value := range want {
		if got := c.values[key]; got != value {
			t.Errorf("%s = %q, want %q", key, got, value)
		}
	}
}

// requireBatteryAndMeterFreshness holds every battery value to the battery
// policy and every meter and load value to the telemetry policy of the family.
func (c publishedCut) requireBatteryAndMeterFreshness(t *testing.T) {
	t.Helper()
	for key, policy := range c.policies {
		kind, _, _ := strings.Cut(key, " ")
		var want semreg.FreshnessPolicy
		switch {
		case strings.Contains(key, " storage."):
			want = gatewayBattery
		case strings.Contains(key, " infrastructure."), strings.Contains(key, " pv."):
			want = gatewayHuawei
		default:
			continue
		}
		if policy != want {
			t.Errorf("%s %s freshness = %+v, want %+v", kind, key, policy, want)
		}
	}
}

func TestSDongleAddressAlonePublishesInvertersBatteriesAndTheMeter(t *testing.T) {
	t.Parallel()
	host := openNativeTestHost(t, t.TempDir(), addressOnlyConfig(t, familySDongle, "[1,2]", time.Hour, dongleAddressReplies(t, 2, 2)),
		unpacedProvider(t, familySDongle, 1, 2))
	snapshot := host.snapshot(t)
	cut := publishedCutOf(t, snapshot)
	for kind, want := range map[string][]string{
		"inverter": {"east/1#1", "east/2#1"}, "battery": {"east/1", "east/2"}, "meter": {"east/1"},
		"storage_system": {}, "site": {}, "grid_connection": {}, "load": {},
	} {
		if got := cut.of(kind); !reflect.DeepEqual(got, want) {
			t.Errorf("%s resources %v, want %v", kind, got, want)
		}
	}
	cut.require(t, map[string]string{
		"inverter east/1#1 pv.ac.aggregate_active_power":      "5100 watt",
		"inverter east/2#1 pv.ac.aggregate_active_power":      "4200 watt",
		"battery_pack east/1/unit-1 storage.pack.voltage":     "512 volt",
		"battery_pack east/1/unit-1 storage.state.soc":        "0.607 ratio",
		"battery_pack east/2/unit-1 storage.state.soc":        "0.708 ratio",
		"phase east/1/phase_a infrastructure.ac.voltage":      "230 volt",
		"phase east/1/phase_a infrastructure.ac.current":      "4.1 ampere",
		"meter east/1 infrastructure.energy.export":           "44424000 joule",
		"meter east/1 infrastructure.energy.import":           "20412000 joule",
		"meter east/1 infrastructure.power.pcc":               "",
		"meter east/1 infrastructure.power.import_active":     "",
		"inverter east/1#1 pv.status.operating":               "generating",
		"battery_pack east/1/unit-1 storage.status.operating": "active",
	})
	cut.requireBatteryAndMeterFreshness(t)
	couplings := couplingsOf(inverterRelations(t, snapshot))
	if want := map[string][]string{"east/1#1": {"east/1", "dc"}, "east/2#1": {"east/2", "dc"}}; !reflect.DeepEqual(couplings, want) {
		t.Errorf("couplings %v, want %v", couplings, want)
	}
	assertInterfacesFollowTheirBattery(t, snapshot)
}

func TestAChildWithoutABatteryGivesNoBatteryResource(t *testing.T) {
	for _, tc := range []struct {
		name    string
		running []uint16
		want    []string
	}{
		{"battery on unit 2 only", []uint16{0, 2}, []string{"east/2"}},
		{"battery on unit 1 only", []uint16{2, 0}, []string{"east/1"}},
		{"no battery", []uint16{0, 0}, []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := addressOnlyConfig(t, familySDongle, "[1,2]", time.Hour, couplingDongleReplies(t, tc.running...))
			instance := constructDefault(t, new(Factory), config)
			unpacedProvider(t, familySDongle, 1, 2)(instance)
			session := newGatewaySession(t, "endpoint-east")
			startDefaultInstance(t, instance, session)
			snapshot := recordedSnapshot(session)
			var batteries []string
			for _, resource := range snapshot.Resources {
				if resource.Kind == "resource.battery" && !slices.Contains(batteries, *resource.Anchor.Slot) {
					batteries = append(batteries, *resource.Anchor.Slot)
				}
			}
			slices.Sort(batteries)
			if !slices.Equal(batteries, tc.want) {
				t.Fatalf("batteries %v, want %v", batteries, tc.want)
			}
		})
	}
}

func TestSmartLoggerAddressAlonePublishesTheInverterBatteryAndMeter(t *testing.T) {
	t.Parallel()
	state := t.TempDir()
	start := func() *nativeTestHost {
		return openNativeTestHost(t, state, addressOnlyConfig(t, familySmartLogger, "[3,11]", time.Hour, loggerAddressReplies(t)),
			unpacedProvider(t, familySmartLogger, 3, 11))
	}
	host := start()
	snapshot := host.snapshot(t)
	cut := publishedCutOf(t, snapshot)
	for kind, want := range map[string][]string{
		"inverter": {"east/3#1"}, "battery": {"east/3"}, "meter": {"east/11"}, "storage_system": {}, "site": {}, "grid_connection": {}, "load": {},
	} {
		if got := cut.of(kind); !reflect.DeepEqual(got, want) {
			t.Errorf("%s resources %v, want %v", kind, got, want)
		}
	}
	cut.require(t, map[string]string{
		"inverter east/3#1 pv.ac.aggregate_active_power":                   "5100 watt",
		"battery_pack east/3/unit-1 storage.pack.voltage":                  "512 volt",
		"battery_pack east/3/unit-1 storage.state.soc":                     "0.6 ratio",
		"storage_interface east/3/system/dc storage.limit.charge_power":    "0 watt",
		"storage_interface east/3/system/dc storage.limit.discharge_power": "0 watt",
		"phase east/11/phase_a infrastructure.ac.voltage":                  "230.01 volt",
		"phase east/11/phase_a infrastructure.ac.current":                  "11.4 ampere",
		// The logger's counters state no direction and stay native.
		"meter east/11 infrastructure.energy.export": "",
		"meter east/11 infrastructure.energy.import": "",
	})
	cut.requireBatteryAndMeterFreshness(t)
	// The replies leave the maximum power words at zero: beside a running unit
	// they are 0 W limits, so the DC interface of the system pack is coupled too.
	if got, want := couplingsOf(inverterRelations(t, snapshot)), map[string][]string{"east/3#1": {"east/3", "dc"}}; !reflect.DeepEqual(got, want) {
		t.Errorf("couplings %v, want %v", got, want)
	}
	if err := host.Close(managedStepContext(t)); err != nil {
		t.Fatal(err)
	}
	if restarted := publishedCutOf(t, start().snapshot(t)); !reflect.DeepEqual(restarted.ids, cut.ids) {
		t.Errorf("resources after a restart %v, want %v", restarted.ids, cut.ids)
	}
}

func TestEMMAAddressAlonePublishesTheInverterSiteBatteryAndGridPoint(t *testing.T) {
	t.Parallel()
	host := openNativeTestHost(t, t.TempDir(), addressOnlyConfig(t, familyEMMA, "[3]", time.Hour, emmaAddressReplies(t)),
		unpacedProvider(t, familyEMMA, 3))
	snapshot := host.snapshot(t)
	cut := publishedCutOf(t, snapshot)
	for kind, want := range map[string][]string{
		"inverter": {"east/3#1"}, "battery": {"east/3", "east/site"}, "meter": {"east/0", "east/site"}, "load": {"east/site"},
		"storage_system": {}, "site": {}, "grid_connection": {},
	} {
		if got := cut.of(kind); !reflect.DeepEqual(got, want) {
			t.Errorf("%s resources %v, want %v", kind, got, want)
		}
	}
	cut.require(t, map[string]string{
		"inverter east/3#1 pv.ac.aggregate_active_power":                   "5100 watt",
		"battery_pack east/3/unit-1 storage.state.soc":                     "0.6 ratio",
		"storage_interface east/3/system/dc storage.limit.charge_power":    "0 watt",
		"storage_interface east/3/system/dc storage.limit.discharge_power": "0 watt",
		"battery_pack east/site/site storage.state.soc":                    "0.6 ratio",
		"battery_pack east/site/site storage.energy.charged":               "1080000000 joule",
		"battery_pack east/site/site storage.energy.discharged":            "720000000 joule",
		"meter east/site infrastructure.energy.export":                     "36000000 joule",
		"meter east/site infrastructure.energy.import":                     "72000000 joule",
		"load east/site infrastructure.load.energy_consumed":               "1800000000 joule",
		"load east/site infrastructure.load.active_power":                  "0 watt",
		"phase east/0/phase_a infrastructure.ac.voltage":                   "230.02 volt",
		"phase east/0/phase_a infrastructure.ac.current":                   "4.1 ampere",
		"meter east/0 infrastructure.energy.export":                        "",
		"meter east/0 infrastructure.energy.import":                        "",
		"meter east/site infrastructure.power.pcc":                         "",
		"grid_connection east/site infrastructure.power.pcc":               "",
		"pv_system endpoint-east pv.system.active_power":                   "2300 watt",
	})
	cut.requireBatteryAndMeterFreshness(t)
	// The replies leave the maximum power words at zero: beside a running unit
	// they are 0 W limits, so the DC interface of the system pack is coupled too.
	if got, want := couplingsOf(inverterRelations(t, snapshot)), map[string][]string{"east/3#1": {"east/3", "dc"}}; !reflect.DeepEqual(got, want) {
		t.Errorf("couplings %v, want %v", got, want)
	}
}

// Without a block no setting owner starts and no setting route is declared, and
// the meter power stays readable as a native point.
func TestAddressAloneStartsNoSettingOwner(t *testing.T) {
	for _, tc := range []struct {
		family, units, meter string
		allowed              []uint8
		replies              func(*testing.T) map[string][]byte
	}{
		{familySDongle, "[1,2]", "east/1", []uint8{1, 2}, func(t *testing.T) map[string][]byte { return dongleAddressReplies(t, 2, 2) }},
		{familySmartLogger, "[3,11]", "east/11", []uint8{3, 11}, loggerAddressReplies},
		{familyEMMA, "[3]", "east/0", []uint8{3}, emmaAddressReplies},
	} {
		t.Run(tc.family, func(t *testing.T) {
			instance := constructDefault(t, new(Factory), addressOnlyConfig(t, tc.family, tc.units, time.Hour, tc.replies(t)))
			unpacedProvider(t, tc.family, tc.allowed...)(instance)
			session := newGatewaySession(t, "endpoint-east")
			startDefaultInstance(t, instance, session)
			owner := instance.(*huaweiInstance)
			if len(owner.active) != 0 || len(owner.export) != 0 || len(owner.storageLimits) != 0 {
				t.Errorf("setting owners started: %d active, %d export, %d storage", len(owner.active), len(owner.export), len(owner.storageLimits))
			}
			if len(session.routes) != 0 || len(session.executors) != 0 {
				t.Errorf("declared %d setting routes and %d executors", len(session.routes), len(session.executors))
			}
			read := session.members[tc.meter+"/meter:active_power"]
			if read == nil {
				t.Fatalf("meter %s has no native power point", tc.meter)
			}
			if raw, err := read(context.Background()); err != nil || !strings.Contains(string(raw), `"Unit"`) {
				t.Fatalf("native power point %s: %v", raw, err)
			}
		})
	}
}

// The identifiers stay the same after a cycle that misses one child, and after
// a restart whose first cycle misses it. The sessions share one identity store,
// as the starts of one installation do.
func TestAddressAloneKeepsItsResourceIdentifiers(t *testing.T) {
	config := addressOnlyConfig(t, familySDongle, "[1,2]", time.Hour, dongleAddressReplies(t, 2, 2))
	recorded := constructDefault(t, new(Factory), config)
	unpacedProvider(t, familySDongle, 1, 2)(recorded)
	startDefaultInstance(t, recorded, newGatewaySession(t, "endpoint-east"))
	full := *recorded.(*huaweiInstance).latest.Load()
	missing := full
	missing.Children = slices.DeleteFunc(slices.Clone(full.Children), func(c huawei.ProviderChildObservation) bool { return c.UnitID == 2 })
	missing.Meter = slices.DeleteFunc(slices.Clone(full.Meter), func(g huawei.ProviderMeterGroup) bool { return g.UnitID == 2 })

	anchors := newGatewayAnchors(t)
	// start gives a new instance, and the resources and fact subjects that each
	// of its cycles publishes.
	start := func() (func(huawei.ProviderCycle) map[string]bool, map[semreg.ResourceID]semreg.DefinitionID) {
		owner := constructDefault(t, new(Factory), config).(*huaweiInstance)
		session := newGatewaySession(t, "endpoint-east")
		session.anchors = anchors
		publishers, err := owner.makePublishers(session)
		if err != nil {
			t.Fatal(err)
		}
		connected, number := time.Now(), full.Cycle
		owner.access = &tcpRegisterAccess{connectedAt: connected}
		resources := map[semreg.ResourceID]semreg.DefinitionID{}
		return func(cycle huawei.ProviderCycle) map[string]bool {
			t.Helper()
			number++
			cycle.Cycle, cycle.StartedAt = number, time.Now()
			cycle.CompletedAt = cycle.StartedAt
			before := len(session.batches)
			if err := owner.publishCycle(context.Background(), publishers, cycle, []string{"synthetic"}); err != nil {
				t.Fatal(err)
			}
			subjects := map[string]bool{}
			for _, batch := range session.batches[before:] {
				for _, resource := range batch.ResourceUpserts {
					resources[resource.ResourceID] = resource.Kind
				}
				for _, fact := range batch.FactUpserts {
					subjects[string(fact.Key.FactID)+" "+*fact.Key.Dimensions[0].Value.Text] = true
				}
			}
			return subjects
		}, resources
	}
	kinds := func(resources map[semreg.ResourceID]semreg.DefinitionID) map[semreg.DefinitionID]int {
		out := map[semreg.DefinitionID]int{}
		for _, kind := range resources {
			out[kind]++
		}
		return out
	}

	publish, first := start()
	complete := publish(full)
	want := maps.Clone(first)
	if count := kinds(want); count["resource.inverter"] != 2 || count["resource.battery"] != 2 || count["resource.meter"] != 1 {
		t.Fatalf("resources %v", count)
	}
	partial := publish(missing)
	if len(partial) == 0 || len(partial) >= len(complete) {
		t.Fatalf("%d subjects without the child, %d with it", len(partial), len(complete))
	}
	for subject := range partial {
		if !complete[subject] {
			t.Errorf("the cycle without the child names a new subject %s", subject)
		}
	}
	if again := publish(full); !maps.Equal(again, complete) || !maps.Equal(first, want) {
		t.Errorf("the returned child changed the identifiers: %v, want %v", again, complete)
	}

	publish, restarted := start()
	publish(missing)
	if returned := publish(full); !maps.Equal(returned, complete) || !maps.Equal(restarted, want) {
		t.Errorf("a restart changed the identifiers: %v %v, want %v %v", restarted, returned, want, complete)
	}
}

func TestHuaweiMeterBlockFreshness(t *testing.T) {
	for _, family := range []string{familySmartLogger, familySDongle, familyEMMA} {
		for _, tc := range []struct {
			name, block string
			want        semreg.FreshnessPolicy
		}{
			{"no block", "", gatewayHuawei},
			{"block without freshness", `,"huawei_meter":{"site":"site-east"}`, gatewayHuawei},
			{"block with freshness", `,"huawei_meter":{` + explicitFreshnessJSON(t) + `}`, explicitFreshness},
		} {
			options := planDefaultOptions(t, `{"label":"east","family":"`+family+`"`+tc.block+`}`)
			if options.HuaweiMeter == nil || options.HuaweiMeter.Freshness != tc.want || options.HuaweiMeter.formed != (tc.block == "") {
				t.Errorf("%s, %s: meter block %+v", family, tc.name, options.HuaweiMeter)
			}
		}
		for _, partial := range []string{`{}`, `{"policy_id":"test.partial","version":"1.0.0"}`} {
			_, err := new(Factory).Plan(semdriver.Config{Instance: "instance-key", Enabled: true,
				Transport: json.RawMessage(`{"endpoint":"tcp://synthetic","dial_timeout":1}`),
				Options:   json.RawMessage(`{"label":"east","family":"` + family + `","huawei_meter":{"freshness":` + partial + `}}`)})
			if err == nil || strings.Contains(err.Error(), "configuration object") {
				t.Errorf("%s: plan error for freshness %s = %v, want a freshness refusal", family, partial, err)
			}
		}
	}
	if options := planDefaultOptions(t, `{"label":"east","family":"sunspec"}`); options.HuaweiMeter != nil || options.HuaweiStorage != nil {
		t.Fatal("a SunSpec endpoint received a Huawei block")
	}
}
