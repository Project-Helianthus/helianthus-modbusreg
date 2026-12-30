package driver

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"math/big"
	"net"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-modbusreg/huawei"
	"github.com/Project-Helianthus/helianthus-modbusreg/internal/sunspecfixture"
	"github.com/Project-Helianthus/helianthus-modbusreg/sunspec"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/tree"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// readPoint is what a host draws from one point.
type readPoint struct {
	ref      tree.Ref
	instance semdriver.InstanceKey
	status   tree.Status
	value    string
	unit     semreg.DefinitionID
	schema   semdriver.SchemaRef
	channel  string
	age      time.Duration
	held     bool
	received time.Time
}

// hostPointUnits lists the units a host draws, and whether each is a
// temperature.
var hostPointUnits = map[semreg.DefinitionID]bool{
	"unit.kelvin": true, "unit.joule": false, "unit.kilowatt_hour": false, "unit.watt": false, "unit.second": false,
	"unit.ratio": false, "unit.percent": false, "unit.count": false, "unit.hertz": false, "unit.ampere": false, "unit.volt": false,
}

var hostDeviceKind = regexp.MustCompile(`^native\.device\.[a-z][a-z0-9]*(_[a-z0-9]+)*$`)

// assertDeclaration checks one point as a host does before it draws it: the
// contract, the device class, the mode, the name, the unit with its schema and
// the canonical decimal of an index.
func assertDeclaration(t *testing.T, node, member tree.Descriptor) {
	t.Helper()
	temperature, known := hostPointUnits[member.Unit]
	schema := semdriver.SchemaRef("modbusreg.retained_point.number")
	if temperature {
		schema = "modbusreg.retained_point.temperature"
	}
	if node.Contract != "modbusreg.retained_point" || !hostDeviceKind.MatchString(string(node.NodeKind)) || member.Mode != "retained" ||
		member.Local == "" || !known || member.Schema != schema {
		t.Fatalf("a host draws no point from %s %s: %+v", node.Contract, node.NodeKind, member)
	}
	if member.Channel != "" {
		if index, err := strconv.ParseUint(member.Channel, 10, 64); err != nil || strconv.FormatUint(index, 10) != member.Channel {
			t.Fatalf("point %s has the index %q", member.Local, member.Channel)
		}
	}
}

// readPoints reads every retained point of the instance, keyed by device class,
// point name and, for an indexed point, the index in brackets.
func readPoints(t *testing.T, host *nativeTestHost) map[string]readPoint {
	t.Helper()
	return readInstancePoints(t, host.Runtime, host.session)
}

func readInstancePoints(t *testing.T, host *runtime.Runtime, session semdriver.Session) map[string]readPoint {
	t.Helper()
	ctx := managedStepContext(t)
	cut, err := host.Cut(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cut.Close() }()
	root := session.Native().Root()
	points := map[string]readPoint{}
	page := tree.Page{Size: 256, Filter: tree.Filter{Kind: tree.EntryNode, Contract: retainedPointContract}}
	for {
		nodes, err := cut.List(ctx, root, page)
		if err != nil {
			t.Fatal(err)
		}
		for _, node := range nodes.Entries {
			path, err := tree.ParseNodePath(string(node.Ref))
			if err != nil {
				t.Fatal(err)
			}
			members, err := cut.List(ctx, semdriver.NodeRef{Bridge: root.Bridge, ID: path.NodeID()}, tree.Page{Size: 8})
			if err != nil || len(members.Entries) != 1 {
				t.Fatalf("point node %s: %d members, %v", node.Ref, len(members.Entries), err)
			}
			member := members.Entries[0]
			assertDeclaration(t, node, member)
			key := strings.TrimPrefix(string(node.NodeKind), "native.device.") + "/" + member.Local
			if member.Channel != "" {
				key += "[" + member.Channel + "]"
			}
			if _, duplicate := points[key]; duplicate {
				t.Fatalf("two points have the labels %s", key)
			}
			got, err := cut.Read(ctx, member.Ref, tree.ReadOptions{})
			if err != nil {
				t.Fatal(err)
			}
			point := readPoint{ref: member.Ref, instance: member.Instance.Instance, status: got.Status, value: string(got.Encoded),
				unit: member.Unit, schema: member.Schema, channel: member.Channel}
			if got.ReceivedAt != nil {
				nanoseconds, err := strconv.ParseInt(string(got.ReceivedAt.UnixNanoseconds), 10, 64)
				if err != nil || got.ReceivedAt.ClockID != "clock.utc" {
					t.Fatalf("point %s has the receipt %+v", member.Local, got.ReceivedAt)
				}
				point.received = time.Unix(0, nanoseconds)
			}
			if got.Age != nil {
				nanoseconds, err := strconv.ParseInt(string(*got.Age), 10, 64)
				if err != nil {
					t.Fatal(err)
				}
				point.age, point.held = time.Duration(nanoseconds), true
			}
			points[key] = point
		}
		if nodes.Next == "" {
			return points
		}
		page.Token = nodes.Next
	}
}

type wantPoint struct {
	value string
	unit  semreg.DefinitionID
}

// assertPoints checks value, unit, schema and an age from minimum to limit of
// each fresh point. An observed member without a revision reads as live.
func assertPoints(t *testing.T, points map[string]readPoint, minimum, limit time.Duration, want map[string]wantPoint) {
	t.Helper()
	for key, expected := range want {
		got, ok := points[key]
		if !ok {
			t.Errorf("no point %s", key)
			continue
		}
		schema := retainedPointNumberSchema
		if expected.unit == unitKelvin {
			schema = retainedPointTemperatureSchema
		}
		if got.value != expected.value || got.unit != expected.unit || got.schema != schema || got.status != tree.StatusLiveOnly {
			t.Errorf("%s = %q %s (%s, %s), want %q %s current", key, got.value, got.unit, got.schema, got.status, expected.value, expected.unit)
		}
		if !got.held || got.age < minimum || got.age > limit {
			t.Errorf("%s age = %s (held %t), want %s to %s", key, got.age, got.held, minimum, limit)
		}
	}
}

func assertNoPoint(t *testing.T, points map[string]readPoint, fragments ...string) {
	t.Helper()
	for key := range points {
		for _, fragment := range fragments {
			if strings.Contains(key, fragment) {
				t.Errorf("point %s carries %q", key, fragment)
			}
		}
	}
}

// longFreshness keeps the values of a formed SunSpec endpoint fresh for longer
// than a slow run takes. It changes nothing else the endpoint does.
func longFreshness(instance semdriver.Instance) {
	policy := defaultPolicy("test.points", "3600000000000", "7200000000000")
	options := &instance.(*sunSpecInstance).config.options
	options.PV = &pvOptions{Freshness: policy, formed: true}
	storage, meters := *options.Storage, *options.Meter
	storage.Freshness, meters.Freshness = policy, policy
	options.Storage, options.Meter = &storage, &meters
}

// agingGrowattEndpoint receives each reply now, less a known delay, and can
// lose its line.
type agingGrowattEndpoint struct {
	*recordedGrowattEndpoint
	delay time.Duration
	lost  atomic.Bool
}

func (e *agingGrowattEndpoint) Read(ctx context.Context, unit byte, request modbus.ReadRegistersRequest) (modbus.ReadRegistersResponse, modbus.RTUReadEvidence, error) {
	if e.lost.Load() {
		return modbus.ReadRegistersResponse{}, modbus.RTUReadEvidence{}, errors.New("synthetic line loss")
	}
	response, evidence, err := e.recordedGrowattEndpoint.Read(ctx, unit, request)
	evidence.ReceiptWall = time.Now().Add(-e.delay)
	return response, evidence, err
}

func TestRetainedPointsOfAGrowattBattery(t *testing.T) {
	began := time.Now()
	config := growattTestConfig()
	config.Options = json.RawMessage(strings.Replace(string(config.Options), `"fresh_for_ns":"60000000000","retain_for_ns":"300000000000"`,
		`"fresh_for_ns":"3600000000000","retain_for_ns":"7200000000000"`, 1))
	endpoint := &agingGrowattEndpoint{recordedGrowattEndpoint: growattTestEndpoint(t), delay: 10 * time.Second}
	host := openNativeTestHost(t, t.TempDir(), config, func(instance semdriver.Instance) {
		instance.(*growattInstance).open = func(rtu modbus.RTUProductionConfig) (growattEndpoint, error) {
			endpoint.admission = rtu.Admission
			return endpoint, nil
		}
	})
	reads := endpoint.reads
	points := readPoints(t, host)
	oldest := endpoint.delay + time.Since(began)
	assertPoints(t, points, endpoint.delay, oldest, map[string]wantPoint{
		"battery/soc":                   {"75", "unit.percent"},
		"battery/voltage":               {"52", "unit.volt"},
		"battery/current":               {"-1", "unit.ampere"},
		"battery/temperature":           {points["battery/temperature"].value, unitKelvin},
		"battery/cycle_count":           {points["battery/cycle_count"].value, "unit.count"},
		"battery/charge_time":           {points["battery/charge_time"].value, "unit.second"},
		"battery/average_cell_voltage":  {points["battery/average_cell_voltage"].value, "unit.volt"},
		"battery/floating_pack_voltage": {points["battery/floating_pack_voltage"].value, "unit.volt"},
	})
	fixture := growattTestEndpoint(t).windows
	celsius := int16(fixture[1].Words[11])
	if want := strconv.FormatFloat(float64(int(celsius)*100+27315)/100, 'g', -1, 64); points["battery/temperature"].value != want {
		t.Errorf("temperature = %s K, want %s", points["battery/temperature"].value, want)
	}
	// The diagnostic replies hold the two cell blocks after the group word.
	for index, words := range [][]uint16{fixture[5].Words, fixture[6].Words} {
		for position, millivolts := range words {
			key := "battery/cell_voltage[" + strconv.Itoa(index*16+position+1) + "]"
			if millivolts == 0 {
				if got, ok := points[key]; !ok || got.status != tree.StatusAbsent || got.held {
					t.Errorf("%s of a placeholder word = %+v", key, got)
				}
				continue
			}
			want := strconv.FormatFloat(float64(millivolts)/1000, 'g', -1, 64)
			assertPoints(t, points, endpoint.delay, oldest, map[string]wantPoint{key: {want, "unit.volt"}})
		}
	}
	assertNoPoint(t, points, "capacity", "amp_hours", "version", "company", "state", "balance", "group")
	if endpoint.reads != reads {
		t.Fatalf("reading the points sent %d requests", endpoint.reads-reads)
	}

	endpoint.lost.Store(true)
	if _, failure := host.invoke(t, "observe-growatt-storage", `{}`); failure == "" {
		t.Fatal("an observation over a lost line did not fail")
	}
	lost := readPoints(t, host)["battery/voltage"]
	if !lost.held || lost.age <= points["battery/voltage"].age {
		t.Fatalf("after the loss the voltage is %+v, before %+v", lost, points["battery/voltage"])
	}
}

// meteredImage is unitImage with a second meter of the same model and an MPPT
// model of two modules, the second with other values.
func meteredImage(t *testing.T, serial string, inverterWatts uint16) []uint16 {
	t.Helper()
	image := unitImage(t, serial, inverterWatts, 150)
	second := slices.Clone(image[addressMeterHeader:addressChainEnd])
	second[modelWord(t, 203, 105, "meter.ac.power.active.total")] = 90
	mppt := make([]uint16, 50)
	mppt[0], mppt[1], mppt[8] = 160, 48, 2
	for module := range 2 {
		at := 10 + 20*module
		mppt[at], mppt[at+10], mppt[at+11] = uint16(module+1), uint16(400+module), uint16(1000+module)
		mppt[at+16] = 30
	}
	return withModels(image, second, mppt)
}

func TestRetainedPointsOfASunSpecChain(t *testing.T) {
	// The unit numbers and serials of the two units must reach no label.
	first := meteredImage(t, "synthetic-a", 2500)
	// The inverter marks its power as not implemented.
	second := unitImage(t, "synthetic-b", 0x8000, 40)
	second[121+modelWord(t, 103, 50, "inverter.scale.frequency")] = 20
	peer := startUnitPeer(t, map[byte][]uint16{17: first, 29: second})
	began := time.Now()
	host := openNativeTestHost(t, t.TempDir(), unitsConfig(t, peer, `"units":[17,29],`, time.Hour), longFreshness)
	requests := len(peer.seen())
	points := readPoints(t, host)
	assertPoints(t, points, 0, time.Since(began), map[string]wantPoint{
		"inverter/m103.W":         {"2500", "unit.watt"},
		"inverter/m103.PhVphA":    {"230", "unit.volt"},
		"inverter/m103.AphA":      {"3", "unit.ampere"},
		"inverter/m103.Hz":        {"50.01", "unit.hertz"},
		"inverter/m103.TmpCab":    {"308.15", unitKelvin},
		"inverter/m103.p2.PhVphA": {"230", "unit.volt"},
		"meter/m203.W":            {"1500", "unit.watt"},
		"meter/m203.o2.W":         {"900", "unit.watt"},
		"meter/m203.p2.W":         {"400", "unit.watt"},
		"inverter/m160.DCV[1]":    {"400", "unit.volt"},
		"inverter/m160.DCV[2]":    {"401", "unit.volt"},
		"inverter/m160.DCW[2]":    {"1001", "unit.watt"},
		"inverter/m160.Tmp[1]":    {"303.15", unitKelvin},
		"battery/m124.ChaState":   {"75", "unit.percent"},
		"battery/m124.InWRte":     {"0", "unit.percent"},
		"battery/m124.InBatV":     {"512", "unit.volt"},
		"inverter/m121.WMax":      {"9000", "unit.watt"},
	})
	absent := points["inverter/m103.p2.W"]
	if absent.status != tree.StatusAbsent || absent.held || absent.value != "" {
		t.Errorf("a power the device does not implement = %+v, want no observation", absent)
	}
	// A scale factor outside its range leaves an observation without a number.
	invalid := points["inverter/m103.p2.Hz"]
	if invalid.status != tree.StatusStale || !invalid.held || invalid.value != "" {
		t.Errorf("a frequency with an invalid scale = %+v, want a held observation without a value", invalid)
	}
	assertNoPoint(t, points, "17", "29", "synthetic", "m1.", ".DA", ".ID", ".Tms", "_SF", "Evt", ".DCSt")
	if after := len(peer.seen()); after != requests {
		t.Fatalf("reading the points sent %d requests", after-requests)
	}
}

// awaitPoint reads one point until it has the status.
func awaitPoint(t *testing.T, host *nativeTestHost, key string, status tree.Status) readPoint {
	t.Helper()
	ctx := managedStepContext(t)
	for {
		point := readPoints(t, host)[key]
		if point.status == status {
			return point
		}
		select {
		case <-ctx.Done():
			t.Fatalf("%s = %+v, want %s", key, point, status)
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func TestRetainedPointsAgeAfterALostConnection(t *testing.T) {
	peer := startUnitPeer(t, map[byte][]uint16{1: unitImage(t, "synthetic-a", 2500, 150)})
	options := `"pv":{"freshness":{"policy_id":"test.points","version":"1.0.0","fresh_for_ns":"10000000000","retain_for_ns":"60000000000","max_wall_uncertainty_ns":"0"}},`
	host := openNativeTestHost(t, t.TempDir(), unitsConfig(t, peer, options, 100*time.Millisecond), nil)
	before := awaitPoint(t, host, "inverter/m103.W", tree.StatusLiveOnly)
	if before.value != "2500" {
		t.Fatalf("before the loss the power is %+v", before)
	}
	peer.drop(1, true)
	lost := awaitPoint(t, host, "inverter/m103.W", tree.StatusStale)
	if lost.value != "" || !lost.held || lost.age < 10*time.Second {
		t.Fatalf("after the loss the power is %+v", lost)
	}
	time.Sleep(200 * time.Millisecond)
	if later := readPoints(t, host)["inverter/m103.W"]; later.age <= lost.age {
		t.Fatalf("the age did not grow: %s, then %s", lost.age, later.age)
	}
}

func TestRetainedPointsOfAHuaweiEndpoint(t *testing.T) {
	began := time.Now()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	config := dongleReplayConfig(mixedReplayTransport(t, listener))
	options := strings.ReplaceAll(string(config.Options), `"fresh_for_ns":"60000000000","retain_for_ns":"120000000000"`,
		`"fresh_for_ns":"7200000000000","retain_for_ns":"14400000000000"`)
	options = strings.Replace(options, `"label":"dongle-east",`, `"label":"dongle-east","huawei_meter":{"freshness":{"policy_id":"test.meter","version":"1.0.0","fresh_for_ns":"7200000000000","retain_for_ns":"14400000000000","max_wall_uncertainty_ns":"0"}},`, 1)
	config.Options = json.RawMessage(options)
	replay := dongleChildReplay(t)
	served := make(chan net.Conn, 1)
	failed := make(chan error, 1)
	go func() {
		peer, err := listener.Accept()
		if err != nil {
			failed <- err
			return
		}
		if err := serveHuaweiExchanges(peer, replay); err != nil {
			failed <- err
			return
		}
		served <- peer
	}()
	// The replay passes the pacing gaps on a clock of its own, which runs
	// ahead. An age is then zero until real time reaches the cycle.
	now := time.Now()
	provider, err := huawei.NewSDongleReadOnlyProvider(huawei.ProviderConfig{
		Source: "dongle-east", AllowedUnits: []uint8{1},
		Clock: func() time.Time { return now },
		Wait:  func(ctx context.Context, gap time.Duration) error { now = now.Add(gap); return ctx.Err() },
	})
	if err != nil {
		t.Fatal(err)
	}
	host := openNativeTestHost(t, t.TempDir(), config, func(instance semdriver.Instance) {
		instance.(*huaweiInstance).provider = provider
	})
	var peer net.Conn
	select {
	case peer = <-served:
		defer func() { _ = peer.Close() }()
	case err := <-failed:
		t.Fatal(err)
	}
	points := readPoints(t, host)
	assertPoints(t, points, 0, time.Since(began), map[string]wantPoint{
		"inverter/plant_dc_input_power":           {"100", "unit.watt"},
		"inverter/plant_ac_power":                 {"500", "unit.watt"},
		"meter/plant_consumption_power":           {"200", "unit.watt"},
		"meter/plant_grid_exchange_power":         {"300", "unit.watt"},
		"battery/plant_battery_power":             {"400", "unit.watt"},
		"inverter/rated_power":                    {"8000", "unit.watt"},
		"inverter/active_power":                   {"0", "unit.watt"},
		"battery/storage_unit_bus_voltage[1]":     {"512", "unit.volt"},
		"battery/storage_unit_state_of_charge[1]": {"60", "unit.percent"},
		"meter/active_power":                      {"0", "unit.watt"},
	})
	assertNoPoint(t, points, "alarm", "status", "state_code", "register_", "storage.", "37", "synthetic", "dongle")
	if err := peer.SetReadDeadline(time.Now().Add(200 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	var request [1]byte
	var timeout net.Error
	if count, err := peer.Read(request[:]); count != 0 || !errors.As(err, &timeout) || !timeout.Timeout() {
		t.Fatalf("reading the points sent a request: %d bytes, %v", count, err)
	}
}

// The pacing of the S-Dongle path makes a cycle last minutes, longer than the
// default freshness window. A value of the cycle that just completed is served.
func TestRetainedPointsOfAPacedDongleCycleAreFreshByDefault(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	config := dongleReplayConfig(mixedReplayTransport(t, listener))
	replay := dongleChildReplay(t)
	served := make(chan net.Conn, 1)
	failed := make(chan error, 1)
	go func() {
		peer, err := listener.Accept()
		if err != nil {
			failed <- err
			return
		}
		if err := serveHuaweiExchanges(peer, replay); err != nil {
			failed <- err
			return
		}
		served <- peer
	}()
	// The clock passes the real pacing gaps and starts in the past, so that the
	// cycle completes at about the present.
	began := time.Now().Add(-5 * time.Minute)
	now := began
	provider, err := huawei.NewSDongleReadOnlyProvider(huawei.ProviderConfig{
		Source: "dongle-east", AllowedUnits: []uint8{1},
		Clock: func() time.Time { return now },
		Wait:  func(ctx context.Context, gap time.Duration) error { now = now.Add(gap); return ctx.Err() },
	})
	if err != nil {
		t.Fatal(err)
	}
	host := openNativeTestHost(t, t.TempDir(), config, func(instance semdriver.Instance) {
		instance.(*huaweiInstance).provider = provider
	})
	select {
	case peer := <-served:
		defer func() { _ = peer.Close() }()
	case err := <-failed:
		t.Fatal(err)
	}
	assertPoints(t, readPoints(t, host), 0, time.Since(began), map[string]wantPoint{
		"inverter/plant_ac_power":         {"500", "unit.watt"},
		"meter/plant_grid_exchange_power": {"300", "unit.watt"},
		"battery/plant_battery_power":     {"400", "unit.watt"},
		"meter/active_power":              {"0", "unit.watt"},
	})
}

// An EMMA reads its built-in meter at its own unit, which no configured list
// holds. Its points take no place among the configured units.
func TestRetainedPointsOfTheBuiltInMeterOfAnEMMA(t *testing.T) {
	began := time.Now()
	host := openNativeTestHost(t, t.TempDir(), addressOnlyConfig(t, familyEMMA, "[3]", time.Hour, emmaAddressReplies(t)),
		unpacedProvider(t, familyEMMA, 3))
	assertPoints(t, readPoints(t, host), 0, time.Since(began), map[string]wantPoint{
		"meter/phase_a_voltage": {"230.02", "unit.volt"},
		"meter/phase_a_current": {"4.1", "unit.ampere"},
	})
}

func TestRetainedPointsOfASunSpecChainOnRTU(t *testing.T) {
	began := time.Now()
	endpoint := &sunSpecRTUTestEndpoint{generation: 1, image: sunSpecRTUImage(t, 103, 123.4, true)}
	host := openNativeTestHost(t, t.TempDir(), sunSpecRTUTestConfig("/dev/synthetic-sunspec"), func(instance semdriver.Instance) {
		instance.(*sunSpecRTUInstance).config.options.PV.Freshness = defaultPolicy("test.pv", "3600000000000", "7200000000000")
		instance.(*sunSpecRTUInstance).open = func(rtu modbus.RTUProductionConfig) (sunSpecRTUEndpoint, error) {
			endpoint.admission = rtu.Admission
			return endpoint, nil
		}
	})
	requests := endpoint.requestID
	points := readPoints(t, host)
	assertPoints(t, points, 0, time.Since(began), map[string]wantPoint{
		"inverter/m103.W":      {"123.4", "unit.watt"},
		"inverter/m160.DCW[1]": {"42", "unit.watt"},
		"inverter/m160.DCW[2]": {"84", "unit.watt"},
	})
	if got := points["inverter/m103.TmpCab"]; got.status != tree.StatusAbsent || got.held {
		t.Errorf("a temperature the device does not implement = %+v", got)
	}
	assertNoPoint(t, points, "synthetic", "MPPT", "p7", ".p2.")
	if endpoint.requestID != requests {
		t.Fatalf("reading the points sent %d requests", endpoint.requestID-requests)
	}
}

// pointRegistry records the declared points of a helper under test.
type pointRegistry struct {
	semdriver.ObservedNativeRegistry
	nodes   map[semdriver.NodeID]semdriver.NodeSpec
	readers map[string]semdriver.ObservedReader
}

func (r *pointRegistry) Node(spec semdriver.NodeSpec) (semdriver.NodeRef, error) {
	if _, duplicate := r.nodes[spec.Local]; duplicate {
		return semdriver.NodeRef{}, errors.New("duplicate point node")
	}
	r.nodes[spec.Local] = spec
	return semdriver.NodeRef{Bridge: "bridge.test", ID: semreg.ResourceID(spec.Local)}, nil
}

func (r *pointRegistry) ObserveMember(node semdriver.NodeRef, spec semdriver.MemberSpec, read semdriver.ObservedReader) error {
	class := strings.TrimPrefix(string(r.nodes[semdriver.NodeID(node.ID)].Kind), "native.device.")
	r.readers[class+"/"+string(spec.Local)+"/"+spec.Channel] = read
	return nil
}

type pointSession struct {
	semdriver.Session
	registry *pointRegistry
}

func (s pointSession) Native() semdriver.NativeRegistry { return s.registry }

func testPoints(t *testing.T) (*retainedPoints, *pointRegistry) {
	t.Helper()
	registry := &pointRegistry{nodes: map[semdriver.NodeID]semdriver.NodeSpec{}, readers: map[string]semdriver.ObservedReader{}}
	window := pointWindow{telemetry: time.Minute, accumulator: time.Hour}
	points := newRetainedPoints(pointSession{registry: registry}, map[string]pointWindow{classInverter: window, classBattery: window, classMeter: window})
	if points == nil {
		t.Fatal("no points for an observed registry")
	}
	return points, registry
}

func (r *pointRegistry) read(t *testing.T, key string) semdriver.NativeObservation {
	t.Helper()
	read, ok := r.readers[key]
	if !ok {
		t.Fatalf("no point %s", key)
	}
	observation, err := read(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return observation
}

func TestRetainedPointsOfSunSpecDCPortClasses(t *testing.T) {
	points, registry := testPoints(t)
	common := make([]uint16, 68)
	common[0], common[1] = 1, 66
	words := make([]uint16, 20+25*3)
	words[0], words[1], words[4], words[6] = 714, uint16(len(words)-2), 3, 900
	// Each port supplies a type, a voltage, power and a temperature.
	words[20], words[31], words[32], words[41] = 0, 400, 600, 25
	words[45], words[56], words[57], words[66] = 1, 52, 300, 30
	words[70], words[81] = 0xffff, 70
	spec := sunspec.ChainPlanSpec{
		SchemaRevision: sunspec.ModelsRevisionV2,
		DecoderKeys: []sunspec.DecoderKey{
			{ModelID: 1, ModelLength: 66, SchemaRevision: sunspec.ModelsRevisionV2},
			{ModelID: 714, ModelLength: words[1], SchemaRevision: sunspec.ModelsRevisionV2},
		},
	}
	snapshot := sunspecfixture.WalkWords(t, spec, nil, common, words)
	if err := points.holdSunSpec(snapshot, 1, time.Now()); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{
		"inverter/m714.DCW/":  "900",
		"inverter/m714.DCV/1": "400", "inverter/m714.DCW/1": "600", "inverter/m714.Tmp/1": "298.15",
		"battery/m714.DCV/2": "52", "battery/m714.DCW/2": "300", "battery/m714.Tmp/2": "303.15",
	} {
		if got := string(registry.read(t, key).Encoded); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
	for _, key := range []string{"inverter/m714.DCV/2", "inverter/m714.DCV/3", "battery/m714.DCV/3"} {
		if _, ok := registry.readers[key]; ok {
			t.Errorf("unexpected point %s", key)
		}
	}
}

func TestRetainedPointsAgeHuaweiRatingsFromTheirReadCycle(t *testing.T) {
	points, registry := testPoints(t)
	now := time.Now()
	firstReceipt := now.Add(-2 * time.Minute)
	rating := huawei.SUN2000Fact{Key: "profile.rated_power", Unit: "kW", Cycle: 1,
		Availability: huawei.FactValue, Value: huawei.Decimal{Coefficient: 8000, Exponent: -3}}
	poll := func(number uint64, at time.Time) {
		t.Helper()
		cycle := huawei.ProviderCycle{Cycle: number, CompletedAt: at,
			Children: []huawei.ProviderChildObservation{{UnitID: 1, Ratings: []huawei.SUN2000Fact{rating}}}}
		if err := points.holdHuawei(cycle, []uint8{1}); err != nil {
			t.Fatal(err)
		}
	}
	poll(1, firstReceipt)
	// The provider can return an admission rating with Retained false when
	// a later cycle answers a monitoring group.
	poll(2, now)
	got := registry.read(t, "inverter/rated_power/")
	want := semreg.Int64(strconv.FormatInt(firstReceipt.UnixNano(), 10))
	if got.ReceivedAt == nil || got.ReceivedAt.UnixNanoseconds != want || got.Freshness != semreg.FreshnessStale || len(got.Encoded) != 0 {
		t.Errorf("rating after a monitoring poll = %+v, want stale rating received at %s", got, want)
	}
	rating.Cycle = 3
	rating.Value.Coefficient = 9000
	poll(3, now)
	got = registry.read(t, "inverter/rated_power/")
	want = semreg.Int64(strconv.FormatInt(now.UnixNano(), 10))
	if got.ReceivedAt == nil || got.ReceivedAt.UnixNanoseconds != want || got.Freshness != semreg.FreshnessFresh || string(got.Encoded) != "9000" {
		t.Errorf("reread rating = %+v, want fresh 9000 W received at %s", got, want)
	}
}

// Each field of the identity of a point separates it from another: the device
// class, the name and the index. A helper that left one out of the node
// identity would declare the same node twice.
func TestRetainedPointIdentity(t *testing.T) {
	points, registry := testPoints(t)
	for index, key := range []pointKey{
		{class: classInverter, name: "active_power", channel: "1"},
		{class: classMeter, name: "active_power", channel: "1"},
		{class: classInverter, name: "input_power", channel: "1"},
		{class: classInverter, name: "active_power", channel: "2"},
	} {
		if err := points.hold(key, pointUnits["W"], big.NewRat(int64(index), 1), time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	for index, name := range []string{"inverter/active_power/1", "meter/active_power/1", "inverter/input_power/1", "inverter/active_power/2"} {
		if got := string(registry.read(t, name).Encoded); got != strconv.Itoa(index) {
			t.Errorf("%s = %s, want %d", name, got, index)
		}
	}
}

func TestRetainedPointFreshnessFollowsTheKindOfValue(t *testing.T) {
	points, registry := testPoints(t)
	received := time.Now().Add(-10 * time.Minute)
	for name, unit := range map[string]string{"power": "W", "energy": "kWh", "small_energy": "Wh"} {
		if err := points.hold(pointKey{class: classInverter, name: name}, pointUnits[unit], big.NewRat(2, 1), received); err != nil {
			t.Fatal(err)
		}
	}
	for name, want := range map[string]string{"power": "", "energy": "2", "small_energy": "7200"} {
		if got := string(registry.read(t, "inverter/"+name+"/").Encoded); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
}

func TestRetainedPointUnits(t *testing.T) {
	for native, want := range map[string]wantPoint{
		"kW": {"2000", "unit.watt"}, "mV": {"0.002", "unit.volt"}, "mSecs": {"0.002", "unit.second"}, "mins": {"120", "unit.second"},
		"°C": {"275.15", unitKelvin}, "℃": {"275.15", unitKelvin}, "Wh": {"7200", unitJoule}, "kWh": {"2", unitKilowattHour},
		"% WMax": {"2", "unit.percent"}, "cos()": {"2", "unit.ratio"},
	} {
		points, registry := testPoints(t)
		if err := points.hold(pointKey{class: classInverter, name: "value"}, pointUnits[native], big.NewRat(2, 1), time.Now()); err != nil {
			t.Fatal(err)
		}
		if got := string(registry.read(t, "inverter/value/").Encoded); got != want.value || pointUnits[native].unit != want.unit {
			t.Errorf("2 %s = %s %s, want %s %s", native, got, pointUnits[native].unit, want.value, want.unit)
		}
	}
	for _, native := range []string{"VA", "var", "Var", "Ah", "AH", "Wh/m2", "W/m2", "% WMax/sec", "% WMax/min", "%ARtg/%dV", "kVA", "kVar", "MΩ", "ohms", ""} {
		if unit, ok := pointUnits[native]; ok {
			t.Errorf("%q takes the unit %s", native, unit.unit)
		}
	}
}

// huaweiTestCycle is a cycle of one meter group and one plant group, a second
// configured child and the site values of an EMMA.
func huaweiTestCycle(number uint64, at time.Time, meter huawei.ProviderGroupEvidence, value huawei.FactAvailability) huawei.ProviderCycle {
	meter.ReadAt = at
	answered := huawei.ProviderGroupEvidence{Outcome: huawei.SUN2000GroupAnswered, ReadAt: at}
	return huawei.ProviderCycle{Cycle: number, CompletedAt: at,
		Meter: []huawei.ProviderMeterGroup{{UnitID: 4, ProviderGroupEvidence: meter, Facts: []huawei.ProviderMeterFact{
			{Key: "power_factor", Availability: value, Value: huawei.Decimal{Coefficient: 990, Exponent: -3}},
		}}},
		Plant: []huawei.ProviderPlantGroup{{ProviderGroupEvidence: answered, Facts: []huawei.ProviderPlantFact{
			{Key: "plant_daily_energy", Unit: "kWh", Availability: huawei.FactValue, Value: huawei.Decimal{Coefficient: 15, Exponent: -1}},
		}}},
		EMMASite: []huawei.EMMASiteGroup{{ProviderGroupEvidence: answered, Facts: []huawei.EMMASiteFact{
			{Key: "gateway-self.30358", Offset: 30358, Type: "I32", Unit: "kW", Exponent: -3, Signed: -1500, Availability: huawei.FactValue},
			{Key: "gateway-self.30368", Offset: 30368, Type: "U16", Unit: "%", Exponent: -2, Unsigned: 5000, Availability: huawei.FactValue},
		}}},
		Children: []huawei.ProviderChildObservation{{UnitID: 4, Ratings: []huawei.SUN2000Fact{
			{Key: "profile.pv_string_voltage", Index: 2, Unit: "V", Availability: huawei.FactValue, Value: huawei.Decimal{Coefficient: 300}, Cycle: number},
			{Key: "profile.storage.38459", Unit: "℃", Availability: huawei.FactValue, Value: huawei.Decimal{Coefficient: 215, Exponent: -1}, Cycle: number},
			{Key: "profile.register_32095", Unit: "kW", Availability: huawei.FactValue, Cycle: number},
			{Key: "profile.storage.37000", Availability: huawei.FactValue, Cycle: number},
		}}},
	}
}

func TestRetainedPointsOfHuaweiCycles(t *testing.T) {
	points, registry := testPoints(t)
	units := []uint8{3, 4}
	answered := huawei.ProviderGroupEvidence{Outcome: huawei.SUN2000GroupAnswered}
	first := time.Now().Add(-20 * time.Second)
	if err := points.holdHuawei(huaweiTestCycle(1, first, answered, huawei.FactValue), units); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{
		"meter/p2.power_factor/": "0.99", "inverter/plant_daily_energy/": "1.5",
		"meter/site_grid_exchange_power/": "-1500", "battery/site_battery_state_of_charge/": "50",
		"inverter/p2.pv_string_voltage/2": "300",
		// The register of the second pack of the second storage unit.
		"battery/p2.storage_unit_2_pack_min_temperature/1": "294.65",
	} {
		if got := string(registry.read(t, key).Encoded); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
	if len(registry.readers) != 6 {
		t.Errorf("%d points, want six", len(registry.readers))
	}
	age := func() time.Duration {
		observation := registry.read(t, "meter/p2.power_factor/")
		nanoseconds, err := strconv.ParseInt(string(*observation.Age), 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		return time.Duration(nanoseconds)
	}
	// A retained group and a group without an answer keep the earlier sample.
	for _, evidence := range []huawei.ProviderGroupEvidence{
		{Outcome: huawei.SUN2000GroupAnswered, Retained: true}, {Outcome: huawei.SUN2000GroupFailed},
	} {
		if err := points.holdHuawei(huaweiTestCycle(2, time.Now(), evidence, huawei.FactValue), units); err != nil {
			t.Fatal(err)
		}
		if got := age(); got < 20*time.Second {
			t.Errorf("group %+v renewed the sample to an age of %s", evidence, got)
		}
	}
	// An answered group without a value and a refused group hold nothing.
	for _, test := range []struct {
		evidence huawei.ProviderGroupEvidence
		value    huawei.FactAvailability
	}{
		{answered, huawei.FactUnknown},
		{huawei.ProviderGroupEvidence{Outcome: huawei.SUN2000GroupNotRead, Refused: true}, huawei.FactValue},
	} {
		if err := points.holdHuawei(huaweiTestCycle(3, first, answered, huawei.FactValue), units); err != nil {
			t.Fatal(err)
		}
		if err := points.holdHuawei(huaweiTestCycle(4, time.Now(), test.evidence, test.value), units); err != nil {
			t.Fatal(err)
		}
		if got := registry.read(t, "meter/p2.power_factor/"); !got.Absent {
			t.Errorf("group %+v with %s holds %+v", test.evidence, test.value, got)
		}
	}
}

// A rating register that holds the all-ones U32 word is one the inverter does
// not implement: its point holds no observation, also after an earlier value.
func TestRetainedPointsOfAHuaweiRatingThatIsNotImplemented(t *testing.T) {
	points, registry := testPoints(t)
	cycle := func(word int64) huawei.ProviderCycle {
		child := huawei.ProviderChildObservation{UnitID: 1}
		for _, name := range []string{"rated_power", "active_limit"} {
			child.Ratings = append(child.Ratings, huawei.SUN2000Fact{Key: "profile." + name, Unit: "kW",
				Availability: huawei.FactValue, Value: huawei.Decimal{Coefficient: word, Exponent: -3}})
		}
		return huawei.ProviderCycle{CompletedAt: time.Now(), Children: []huawei.ProviderChildObservation{child}}
	}
	for _, word := range []int64{8000, math.MaxUint32} {
		if err := points.holdHuawei(cycle(word), []uint8{1}); err != nil {
			t.Fatal(err)
		}
		for _, key := range []string{"inverter/rated_power/", "inverter/active_limit/"} {
			got := registry.read(t, key)
			if absent := word == math.MaxUint32; got.Absent != absent || !absent && string(got.Encoded) != "8000" {
				t.Errorf("%s of the word %d = %+v", key, word, got)
			}
		}
	}
}
