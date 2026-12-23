package driver

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-modbusreg/sunspec"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/tree"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

type unitRequest struct {
	unit, function    byte
	address, quantity uint16
}

// unitPeer serves one chain per unit. It answers a unit without a chain with
// the gateway exception, and a silent unit not at all.
type unitPeer struct {
	listener net.Listener

	mu       sync.Mutex
	images   map[byte][]uint16
	silent   map[byte]bool
	drops    map[byte]bool
	requests []unitRequest
}

func startUnitPeer(t *testing.T, images map[byte][]uint16) *unitPeer {
	t.Helper()
	peer := &unitPeer{listener: mixedReplayListener(t), images: images, silent: map[byte]bool{}, drops: map[byte]bool{}}
	var open sync.Map
	go func() {
		for {
			conn, err := peer.listener.Accept()
			if err != nil {
				return
			}
			open.Store(conn, true)
			go peer.serve(conn)
		}
	}()
	t.Cleanup(func() {
		open.Range(func(conn, _ any) bool { _ = conn.(net.Conn).Close(); return true })
	})
	return peer
}

func (p *unitPeer) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	header := make([]byte, 12)
	for {
		if _, err := io.ReadFull(conn, header); err != nil {
			return
		}
		request := unitRequest{unit: header[6], function: header[7],
			address: binary.BigEndian.Uint16(header[8:10]), quantity: binary.BigEndian.Uint16(header[10:12])}
		p.mu.Lock()
		p.requests = append(p.requests, request)
		image, silent := p.images[request.unit], p.silent[request.unit]
		dropped := p.drops[request.unit]
		response, ok := p.answer(conn, header, request, image)
		p.mu.Unlock()
		if dropped {
			return
		}
		if silent {
			continue
		}
		if !ok {
			return
		}
		if response != nil {
			if _, err := conn.Write(response); err != nil {
				return
			}
		}
	}
}

func (p *unitPeer) answer(conn net.Conn, header []byte, request unitRequest, image []uint16) ([]byte, bool) {
	address, count := int(request.address)-int(sunSpecBase), int(request.quantity)
	response := slices.Clone(header[:4])
	if image == nil || address < 0 || address+count > len(image) {
		return append(response, 0, 3, request.unit, request.function|0x80, 0x0b), true
	}
	if request.function == 16 {
		return nil, ackSunSpecWrite(conn, image[address:address+count], header)
	}
	response = binary.BigEndian.AppendUint16(response, uint16(3+2*count))
	response = append(response, request.unit, request.function, byte(2*count))
	for _, word := range image[address : address+count] {
		response = binary.BigEndian.AppendUint16(response, word)
	}
	return response, true
}

// drop makes the peer close the connection on a request for the unit.
func (p *unitPeer) drop(unit byte, dropped bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.drops[unit] = dropped
}

// set changes what a unit answers with.
func (p *unitPeer) set(unit byte, image []uint16, silent bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.images[unit], p.silent[unit] = image, silent
}

func (p *unitPeer) seen() []unitRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.requests)
}

// unitOrder lists the units of the requests, one entry for each run of one unit.
func (p *unitPeer) unitOrder() []byte {
	var order []byte
	for _, request := range p.seen() {
		if len(order) == 0 || order[len(order)-1] != request.unit {
			order = append(order, request.unit)
		}
	}
	return order
}

func modelWord(t *testing.T, model, length uint16, field string) int {
	t.Helper()
	registry, err := sunspec.NewStandardSunSpecDecoderRegistry(sunspec.ModelsRevisionV1)
	if err != nil {
		t.Fatal(err)
	}
	point, _, ok := registry.FixedPointLayout(sunspec.DecoderKey{ModelID: model, ModelLength: length, SchemaRevision: sunspec.ModelsRevisionV1}, field)
	if !ok {
		t.Fatalf("model %d has no point %s", model, field)
	}
	return int(point.WordOffset)
}

// unitImage is a synthetic chain of one device with its own serial, inverter
// power and meter power. Its rating admits a limit of 4500 W.
func unitImage(t *testing.T, serial string, inverterWatts, meterPower uint16) []uint16 {
	t.Helper()
	image := addressImage(t)
	setSunSpecText(image, 52, 16, serial)
	image[121+modelWord(t, 103, 50, "inverter.ac.power.active")] = inverterWatts
	image[205+modelWord(t, 203, 105, "meter.ac.power.active.total")] = meterPower
	image[173+modelWord(t, 121, 30, "der.settings.max_active_power")] = 9000
	return image
}

// inverterImage is unitImage without a battery and a meter, which a host
// commits faster over many cycles.
func inverterImage(t *testing.T, serial string, inverterWatts uint16) []uint16 {
	t.Helper()
	image := unitImage(t, serial, inverterWatts, 0)
	image[addressControlsHeader], image[addressMeterHeader] = vendorModel, vendorModel
	return image
}

func twoUnitImages(t *testing.T) map[byte][]uint16 {
	return map[byte][]uint16{1: unitImage(t, "synthetic-a", 2500, 150), 2: unitImage(t, "synthetic-b", 1800, 90)}
}

func unitsConfig(t *testing.T, peer *unitPeer, operands string, cycle time.Duration) semdriver.Config {
	t.Helper()
	return semdriver.Config{Instance: "solar-east", Enabled: true, Transport: mixedReplayTransport(t, peer.listener),
		Options: json.RawMessage(`{"label":"east","family":"sunspec",` + operands + nativePacing(cycle) + `}`)}
}

// powers returns the newest value of one element for each subject resource.
func powers(snapshot semreg.Snapshot, element semreg.DefinitionID) map[semreg.ResourceID]string {
	out := map[semreg.ResourceID]string{}
	for _, fact := range snapshot.Facts {
		for _, candidate := range fact.Candidates {
			if candidate.Key.FactID != element || candidate.Value == nil || candidate.Value.Quantity == nil {
				continue
			}
			number := candidate.Value.Quantity.Number
			out[semreg.ResourceID(*candidate.Key.Dimensions[0].Value.Text)] = fmt.Sprintf("%se%d", number.Coefficient, number.Exponent10)
		}
	}
	return out
}

func sortedValues(values map[semreg.ResourceID]string) []string {
	out := make([]string, 0, len(values))
	for _, value := range values {
		out = append(out, value)
	}
	slices.Sort(out)
	return out
}

func resourceCounts(snapshot semreg.Snapshot) map[semreg.DefinitionID]int {
	counts := map[semreg.DefinitionID]int{}
	for _, kind := range resourceKinds(snapshot) {
		counts[kind]++
	}
	return counts
}

func readSunSpecStatus(t *testing.T, host *nativeTestHost) sunSpecInstanceStatus {
	t.Helper()
	raw, failure := host.invoke(t, "read-instance-status", `{}`)
	if failure != "" {
		t.Fatal(failure)
	}
	var status sunSpecInstanceStatus
	if err := json.Unmarshal(raw, &status); err != nil {
		t.Fatal(err)
	}
	return status
}

func awaitSunSpecStatus(t *testing.T, host *nativeTestHost, want ...sunSpecUnitStatus) {
	t.Helper()
	ctx := managedStepContext(t)
	for {
		status := readSunSpecStatus(t, host)
		if status.Family == familySunSpec && slices.Equal(status.Units, want) {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("status = %+v, want units %+v", status, want)
		case <-time.After(5 * time.Millisecond):
		}
	}
}

// nativeMemberValues reads one member name from every native node of one contract.
func nativeMemberValues(t *testing.T, host *nativeTestHost, contract semdriver.SchemaRef, local string) []string {
	t.Helper()
	ctx := managedStepContext(t)
	cut, err := host.Cut(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cut.Close() }()
	root := host.session.Native().Root()
	nodes, err := cut.List(ctx, root, tree.Page{Size: 64, Filter: tree.Filter{Kind: tree.EntryNode, Contract: contract}})
	if err != nil {
		t.Fatal(err)
	}
	var values []string
	for _, entry := range nodes.Entries {
		path, err := tree.ParseNodePath(string(entry.Ref))
		if err != nil {
			t.Fatal(err)
		}
		members, err := cut.List(ctx, semdriver.NodeRef{Bridge: root.Bridge, ID: path.NodeID()}, tree.Page{Size: 256})
		if err != nil || members.Next != "" {
			t.Fatalf("incomplete member list: %v", err)
		}
		for _, member := range members.Entries {
			if string(member.Local) != local {
				continue
			}
			got, err := cut.Read(ctx, member.Ref, tree.ReadOptions{})
			if err != nil {
				t.Fatal(err)
			}
			values = append(values, string(got.Encoded))
		}
	}
	slices.Sort(values)
	return values
}

func TestSunSpecUnitsPublishTwoInvertersWithTheirOwnValues(t *testing.T) {
	peer := startUnitPeer(t, twoUnitImages(t))
	host := openNativeTestHost(t, t.TempDir(), unitsConfig(t, peer, `"units":[1,2],`, time.Hour), nil)
	if got := peer.unitOrder(); !slices.Equal(got, []byte{1, 2}) {
		t.Fatalf("units were read in the order %v, want 1 and then 2", got)
	}
	snapshot := host.snapshot(t)
	counts := resourceCounts(snapshot)
	for _, kind := range []semreg.DefinitionID{"resource.inverter", "resource.pv_system", "resource.battery_pack",
		"resource.storage_interface", "resource.meter"} {
		if counts[kind] != 2 {
			t.Errorf("%d %s, want 2", counts[kind], kind)
		}
	}
	inverters := powers(snapshot, "pv.ac.aggregate_active_power")
	if got := sortedValues(inverters); !slices.Equal(got, []string{"18e2", "25e2"}) {
		t.Errorf("inverter powers %v, want one of each unit", got)
	}
	if got := len(inverterRelations(t, snapshot)); got == 0 {
		t.Error("no relation of an inverter")
	}
	// Each unit has its own native meter node with its own value.
	meters := nativeMemberValues(t, host, "modbus.meter/v1", "meter.ac.power.active.total")
	if len(meters) != 2 || !strings.Contains(meters[0], `"coefficient":"15","exponent10":2`) ||
		!strings.Contains(meters[1], `"coefficient":"9","exponent10":2`) {
		t.Errorf("native meter powers = %v, want 1500 W of unit 1 and 900 W of unit 2", meters)
	}
	// Each unit has its own native PV node and its own settings methods.
	ctx := managedStepContext(t)
	cut, err := host.Cut(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cut.Close() }()
	root := host.session.Native().Root()
	nodes, err := cut.List(ctx, root, tree.Page{Size: 64, Filter: tree.Filter{Kind: tree.EntryNode, Contract: "modbus.pv/v1"}})
	if err != nil || len(nodes.Entries) != 2 {
		t.Fatalf("native PV nodes %+v, %v", nodes, err)
	}
	for _, method := range []string{"east.m123.o2.WMaxLim_Ena", "east.unit-2.m123.o2.WMaxLim_Ena"} {
		if _, failure := host.invoke(t, method, `{"word":1}`); failure != "" {
			t.Errorf("%s: %s", method, failure)
		}
	}
	var written []byte
	for _, request := range peer.seen() {
		if request.function == 16 {
			written = append(written, request.unit)
		}
	}
	if !slices.Equal(written, []byte{1, 2}) {
		t.Errorf("the settings of the two units wrote to %v", written)
	}
	awaitSunSpecStatus(t, host, sunSpecUnitStatus{Unit: 1}, sunSpecUnitStatus{Unit: 2})
}

func TestSunSpecUnitsReadOnlyTheNamedUnit(t *testing.T) {
	images := twoUnitImages(t)
	images[3] = unitImage(t, "synthetic-c", 1200, 70)
	peer := startUnitPeer(t, images)
	host := openNativeTestHost(t, t.TempDir(), unitsConfig(t, peer, `"units":[3],`, time.Hour), nil)
	if got := peer.unitOrder(); !slices.Equal(got, []byte{3}) {
		t.Fatalf("units %v were read, want 3 alone", got)
	}
	snapshot := host.snapshot(t)
	if got := sortedValues(powers(snapshot, "pv.ac.aggregate_active_power")); !slices.Equal(got, []string{"12e2"}) {
		t.Errorf("inverter powers %v, want the one of unit 3", got)
	}
}

// The slot of unit 1 is today's. Another unit adds itself to the slot of the
// same manufacturer, model and serial.
func TestSunSpecUnitsNameEachResource(t *testing.T) {
	anchors := newGatewayAnchors(t)
	identity := gatewayOperatorSlot("Synthetic maker", "Storage family", "synthetic-a")
	for _, tc := range []struct {
		units         string
		slots, meters []string
	}{
		{``, []string{identity}, []string{"unit-1.position-6"}},
		{`"units":[1],`, []string{identity}, []string{"unit-1.position-6"}},
		{`"units":[2],`, []string{identity + ".unit-2"}, []string{"unit-2.position-6"}},
		{`"units":[3],`, []string{identity + ".unit-3"}, []string{"unit-3.position-6"}},
		{`"units":[1,2],`, []string{identity, identity + ".unit-2"}, []string{"unit-1.position-6", "unit-2.position-6"}},
		{`"units":[2,1],`, []string{identity, identity + ".unit-2"}, []string{"unit-1.position-6", "unit-2.position-6"}},
	} {
		t.Run(tc.units, func(t *testing.T) {
			// Every unit states the same identity.
			same := unitImage(t, "synthetic-a", 2500, 150)
			peer := startUnitPeer(t, map[byte][]uint16{1: same, 2: same, 3: same})
			instance := constructDefault(t, new(Factory), unitsConfig(t, peer, tc.units, time.Hour))
			session := newGatewaySession(t, "solar-east")
			startDefaultInstance(t, instance, session)
			packs := make([]string, len(tc.meters))
			for index, meter := range tc.meters {
				packs[index] = strings.Replace(meter, "position-6", "position-1", 1)
			}
			assertSlots(t, session, map[semreg.DefinitionID][]string{"resource.meter": tc.meters, "resource.battery_pack": packs})
			inverters := slices.Clone(tc.slots)
			slices.Sort(inverters)
			if got := sortedSlots(session, "resource.inverter"); !slices.Equal(got, inverters) {
				t.Errorf("inverter slots %v, want %v", got, tc.slots)
			}
			couplings := couplings(session)
			for _, slot := range tc.slots {
				if len(couplings[anchors.must(t, "resource.inverter", "", slot)]) != 1 {
					t.Errorf("the inverter of %s is not coupled to its own battery: %v", slot, couplings)
				}
			}
		})
	}
}

func TestSunSpecUnitsKeepTheirResourcesAfterARestart(t *testing.T) {
	same := unitImage(t, "synthetic-a", 2500, 150)
	// Without the meter a host commits the two units faster.
	unmetered := slices.Clone(same)
	unmetered[addressMeterHeader] = vendorModel
	for _, tc := range []struct {
		name, first, second string
		image               []uint16
	}{
		{"one unit named after none", ``, `"units":[1],`, same},
		{"another order", `"units":[1,2],`, `"units":[2,1],`, unmetered},
	} {
		t.Run(tc.name, func(t *testing.T) {
			peer, state := startUnitPeer(t, map[byte][]uint16{1: tc.image, 2: tc.image}), t.TempDir()
			host := openNativeTestHost(t, state, unitsConfig(t, peer, tc.first, time.Hour), nil)
			first := host.snapshot(t)
			if err := host.Close(managedStepContext(t)); err != nil {
				t.Fatal(err)
			}
			second := openNativeTestHost(t, state, unitsConfig(t, peer, tc.second, time.Hour), nil).snapshot(t)
			assertSameGraph(t, second, first)
		})
	}
}

// awaitRepublished waits until a later poll publishes the inverter power of one
// value again. The other observations stay as they were while their unit is away.
func awaitRepublished(t *testing.T, host *nativeTestHost, before semreg.Snapshot, value string) {
	t.Helper()
	ctx, initial := managedStepContext(t), observationRevisions(before)
	for {
		for _, fact := range host.snapshot(t).Facts {
			for _, candidate := range fact.Candidates {
				if candidate.Key.FactID != "pv.ac.aggregate_active_power" || candidate.Value == nil || candidate.Value.Quantity == nil {
					continue
				}
				number := candidate.Value.Quantity.Number
				if fmt.Sprintf("%se%d", number.Coefficient, number.Exponent10) == value && initial[candidate.CandidateID] != candidate.Revision {
					return
				}
			}
		}
		select {
		case <-ctx.Done():
			t.Fatalf("no later poll published the inverter of power %s", value)
		case <-time.After(5 * time.Millisecond):
		}
	}
}

func TestSunSpecUnitThatDoesNotAnswerLeavesTheOthersPublishing(t *testing.T) {
	for _, tc := range []struct {
		name   string
		absent byte
		silent bool
	}{
		{"unit 2 refused", 2, false},
		{"unit 2 silent", 2, true},
		{"unit 1 refused", 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			absent := tc.absent
			images := map[byte][]uint16{1: inverterImage(t, "synthetic-a", 2500), 2: inverterImage(t, "synthetic-b", 1800)}
			answering := images[absent]
			peer := startUnitPeer(t, images)
			if tc.silent {
				peer.set(absent, answering, true)
			} else {
				peer.set(absent, nil, false)
			}
			host := openNativeTestHost(t, t.TempDir(), unitsConfig(t, peer, `"units":[1,2],`, 200*time.Millisecond), nil)
			want := []sunSpecUnitStatus{{Unit: 1}, {Unit: 2}}
			want[absent-1].Failure = huaweiRefreshFailed
			awaitSunSpecStatus(t, host, want...)
			before := host.snapshot(t)
			if got := resourceCounts(before)["resource.inverter"]; got != 1 {
				t.Fatalf("%d inverters while unit %d does not answer, want 1", got, absent)
			}
			answeringPower := "25e2"
			if absent == 1 {
				answeringPower = "18e2"
			}
			awaitRepublished(t, host, before, answeringPower)

			peer.set(absent, answering, false)
			awaitSunSpecStatus(t, host, sunSpecUnitStatus{Unit: 1}, sunSpecUnitStatus{Unit: 2})
			both := []string{"18e2", "25e2"}
			if got := sortedValues(powers(host.snapshot(t), "pv.ac.aggregate_active_power")); !slices.Equal(got, both) {
				t.Fatalf("inverter powers %v after unit %d answered, want %v", got, absent, both)
			}
			method := "east.m123.o2.WMaxLim_Ena"
			if absent == 2 {
				method = "east.unit-2.m123.o2.WMaxLim_Ena"
			}
			if _, failure := host.invoke(t, method, `{"word":1}`); failure != "" {
				t.Fatalf("%s of the unit that answered late: %s", method, failure)
			}

			// What the unit published stays when it stops answering again.
			peer.set(absent, nil, false)
			awaitSunSpecStatus(t, host, want...)
			awaitRepublished(t, host, host.snapshot(t), answeringPower)
			if got := sortedValues(powers(host.snapshot(t), "pv.ac.aggregate_active_power")); !slices.Equal(got, both) {
				t.Fatalf("inverter powers %v after unit %d stopped answering, want %v", got, absent, both)
			}
		})
	}
}

// A unit that stays silent or closes the connection for many polls costs the
// others nothing, and is read again when it answers. The abandoned responses of
// one connection are bounded at 32.
func TestSunSpecUnitThatKeepsFailingNeverStopsTheOthers(t *testing.T) {
	silent := func(peer *unitPeer, image []uint16, failing bool) { peer.set(2, image, failing) }
	drops := func(peer *unitPeer, _ []uint16, failing bool) { peer.drop(2, failing) }
	for _, tc := range []struct {
		name    string
		polls   int
		fail    func(peer *unitPeer, image []uint16, failing bool)
		counted bool
	}{
		{"silent", 36, silent, false},
		{"drops the connection", 8, drops, false},
		{"drops the connection with counted events", 8, drops, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			images := map[byte][]uint16{1: inverterImage(t, "synthetic-a", 2500), 2: inverterImage(t, "synthetic-b", 1800)}
			answering := images[2]
			peer := startUnitPeer(t, images)
			// The polls are run by hand, so the paced poll never comes due.
			factory := new(Factory)
			instance := constructDefault(t, factory, unitsConfig(t, peer, `"units":[1,2],`, time.Hour)).(*sunSpecInstance)
			if tc.counted {
				// A SunSpec endpoint counts nothing itself. It stands in here for
				// the families whose transport events are counted.
				instance.config.events = factory.huaweiTransport.counter(familySmartLogger)
				instance.config.events.start()
			}
			startDefaultInstance(t, instance, newGatewaySession(t, "solar-east"))
			tc.fail(peer, answering, true)
			for poll := 1; poll <= tc.polls; poll++ {
				instance.refresh(managedStepContext(t))
				if first, second := instance.status.failures[1], instance.status.failures[2]; first != "" || second == "" {
					t.Fatalf("poll %d: unit 1 %q, unit 2 %q", poll, first, second)
				}
			}
			tc.fail(peer, answering, false)
			instance.refresh(managedStepContext(t))
			if first, second := instance.status.failures[1], instance.status.failures[2]; first != "" || second != "" {
				t.Fatalf("after unit 2 answered: unit 1 %q, unit 2 %q", first, second)
			}
			if !tc.counted {
				return
			}
			// The events are counted, and releasing the failed reads adds none.
			got := factory.TransportMetrics()
			if !strings.Contains(got, `outcome="write_invocation"`) || strings.Contains(got, `outcome="caller_cancellation"`) {
				t.Fatalf("counts:\n%s", got)
			}
		})
	}
}

func TestSunSpecUnitsFailTheStartWhenNoUnitIsRead(t *testing.T) {
	peer := startUnitPeer(t, map[byte][]uint16{})
	instance := constructDefault(t, new(Factory), unitsConfig(t, peer, `"units":[1,2],`, time.Hour))
	err := instance.Start(managedStepContext(t), newGatewaySession(t, "solar-east"))
	if err == nil {
		t.Fatal("a start without any unit succeeded")
	}
	assertStartErrorDecision(t, err, true)
	if got := peer.unitOrder(); !slices.Equal(got, []byte{1, 2}) {
		t.Errorf("units %v were read, want 1 and then 2", got)
	}
}

func TestSunSpecLimitIsWrittenToTheUnitOfItsInverter(t *testing.T) {
	for _, tc := range []struct {
		unit byte
		path string
	}{{1, "east"}, {2, "east.unit-2"}} {
		t.Run(tc.path, func(t *testing.T) {
			peer := startUnitPeer(t, map[byte][]uint16{1: inverterImage(t, "synthetic-a", 2500), 2: inverterImage(t, "synthetic-b", 1800)})
			host := openNativeTestHost(t, t.TempDir(), unitsConfig(t, peer, `"units":[1,2],"pv":{},`, time.Hour), nil)
			before := len(peer.seen())
			assertManagedWattSettingForRoute(t, managedStepContext(t), host.session, "pv.operation.set_active_power_limit",
				"sunspec.controls.active_power_limit."+tc.path)
			written := false
			confirmed := false
			for _, request := range peer.seen()[before:] {
				if request.unit != tc.unit {
					t.Fatalf("the limit of unit %d reached unit %d: %+v", tc.unit, request.unit, request)
				}
				written = written || request.function == 16
				confirmed = confirmed || written && request.function == 3 && request.address == sunSpecBase+71
			}
			if !written || !confirmed {
				t.Fatalf("written %t, confirmed %t on unit %d", written, confirmed, tc.unit)
			}
		})
	}
}

func TestSunSpecUnitsWithoutABlockDeclareNoSettingRoute(t *testing.T) {
	peer := startUnitPeer(t, twoUnitImages(t))
	instance := constructDefault(t, new(Factory), unitsConfig(t, peer, `"units":[1,2],`, time.Hour))
	session := newGatewaySession(t, "solar-east")
	startDefaultInstance(t, instance, session)
	assertNoSettingOwner(t, session)
}

// refusingSession refuses the first native method whose name has one prefix.
type refusingSession struct {
	*gatewaySession
	prefix  string
	refused bool
}

func (s *refusingSession) Native() semdriver.NativeRegistry { return s }

func (s *refusingSession) Method(parent semdriver.NodeRef, spec semdriver.MethodSpec, method semdriver.NativeMethod) error {
	if !s.refused && strings.HasPrefix(string(spec.Local), s.prefix) {
		s.refused = true
		return errors.New("synthetic refusal")
	}
	return s.gatewaySession.Method(parent, spec, method)
}

// Settings that did not start on one unit are started by a later poll.
func TestSunSpecUnitSettingsStartAgainAfterAFailure(t *testing.T) {
	peer := startUnitPeer(t, twoUnitImages(t))
	instance := constructDefault(t, new(Factory), unitsConfig(t, peer, `"units":[1,2],`, time.Hour)).(*sunSpecInstance)
	session := &refusingSession{gatewaySession: newGatewaySession(t, "solar-east"), prefix: "east.unit-2."}
	if err := instance.Start(managedStepContext(t), session); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { instance.Stop(context.Background()) })
	method := semdriver.MemberID("east.unit-2.m123.o2.WMaxLim_Ena")
	if got := instance.status.failures[2]; got != huaweiPublicationFailed || session.methods[method] != nil {
		t.Fatalf("after the refused start: failure %q", got)
	}
	instance.refresh(managedStepContext(t))
	if got := instance.status.failures[2]; got != "" || session.methods[method] == nil {
		t.Fatalf("after the next poll: failure %q, %d methods", got, len(session.methods))
	}
}

// A block names the meters and storage segments of the first unit's chain.
func TestSunSpecUnitsGiveTheBlocksToTheFirstUnit(t *testing.T) {
	peer := startUnitPeer(t, twoUnitImages(t))
	block := `"units":[2,1],"storage":{"segments":[{"position":1,"pack":"pack-east"}]},` +
		`"meter":{"site":"site-east","grid_connections":["grid-east"],"meters":[{"position":6,"role":"grid_connection","grid_connection":"grid-east"}]},`
	instance := constructDefault(t, new(Factory), unitsConfig(t, peer, block, time.Hour))
	session := newGatewaySession(t, "solar-east")
	startDefaultInstance(t, instance, session)
	assertSlots(t, session, map[semreg.DefinitionID][]string{
		"resource.battery_pack": {"pack-east"}, "resource.site": {"site-east"},
		"resource.grid_connection": {"grid-east"}, "resource.meter": {"unit-1.position-6", "unit-2.position-6"},
	})
	anchors := newGatewayAnchors(t)
	inverter := anchors.must(t, "resource.inverter", "", gatewayOperatorSlot("Synthetic maker", "Storage family", "synthetic-b")+".unit-2")
	if got := couplings(session); len(got) != 1 || len(got[inverter]) != 1 {
		t.Errorf("couplings %v, want the pack on the inverter of the first unit", got)
	}
	var metered []semreg.ResourceID
	for _, batch := range session.batches {
		for _, relation := range batch.RelationUpserts {
			if relation.Definition.ID == "infrastructure.relation.grid_connection_meter" {
				metered = append(metered, relation.To)
			}
		}
	}
	want := anchors.must(t, "resource.meter", "", "unit-2.position-6")
	if !slices.Equal(metered, []semreg.ResourceID{want}) {
		t.Errorf("grid connection meters %v, want %s of the first unit", metered, want)
	}
}

func TestSunSpecUnitsPlan(t *testing.T) {
	plan := func(operands string) (*sunSpecInstance, error) {
		factory := new(Factory)
		plans, err := factory.Plan(semdriver.Config{Instance: "solar-east", Enabled: true,
			Transport: json.RawMessage(`{"endpoint":"tcp://example.invalid:502","dial_timeout":1000000000}`),
			Options:   json.RawMessage(`{"label":"east","family":"sunspec"` + operands + `}`)})
		if err != nil {
			return nil, err
		}
		instance, err := factory.Construct(context.Background(), plans[0])
		if err != nil {
			return nil, err
		}
		return instance.(*sunSpecInstance), nil
	}
	for _, refused := range []string{`[]`, `[0]`, `[248]`, `[1,1]`, `[2,3,2]`, `[1,0]`} {
		if _, err := plan(`,"units":` + refused); err == nil {
			t.Errorf("units %s were planned", refused)
		}
	}
	for operands, want := range map[string][]uint8{``: {1}, `,"units":[1]`: {1}, `,"units":[247]`: {247}, `,"units":[3,1,2]`: {3, 1, 2}} {
		instance, err := plan(operands)
		if err != nil || !reflect.DeepEqual(instance.config.options.Units, want) {
			t.Errorf("units of %q: %v, %v", operands, instance, err)
		}
	}
	// A meter on an inverter unit is read with that chain.
	instance, err := plan(`,"units":[1,2],"meter":{"meters":[{"unit":2,"position":6},{"position":6},{"unit":9,"position":2}]}`)
	if err != nil || len(instance.config.meterUnits) != 1 || instance.config.meterUnits[0].UnitID != 9 {
		t.Fatalf("meter units %+v, %v", instance, err)
	}
}

// factValues returns the value of every published element and subject.
func factValues(session *gatewaySession) map[string]string {
	out := map[string]string{}
	for subject, fact := range session.facts() {
		value, _ := json.Marshal(fact.Value)
		out[subject] = string(value)
	}
	return out
}

// A chain of the 700 series publishes without a list what it publishes with one,
// for an endpoint with and without blocks.
func TestSunSpecSeries700ChainNeedsNoModelList(t *testing.T) {
	der := managedDERPowerImage(t)
	common := der[:len(der)-2]
	chain := func(padding int, models ...[]uint16) []uint16 {
		image := slices.Clone(common)
		for _, model := range models {
			image = append(image, model...)
		}
		if padding != 0 {
			image = append(image, managedFroniusBlock(65000, uint16(padding))...)
		}
		return append(image, 0xffff, 0)
	}
	for _, blocks := range []struct{ name, operands string }{
		{"address only", ``},
		{"pv block", `,"pv":{}`},
		{"pv and storage blocks", `,"pv":{},"storage":{"segments":[{"position":1,"pack":"pack-east"}]}`},
	} {
		for _, tc := range []struct {
			name    string
			image   []uint16
			element semreg.DefinitionID
		}{
			{"PV port", chain(0, portModel(0)), "pv.dc.voltage"},
			{"storage port", chain(0, portModel(1)), "pv.ac.aggregate_active_power"},
			{"chain above 1024 words", chain(900, portModel(0)), "pv.dc.voltage"},
		} {
			// An endpoint with a block walks up to 1024 words without a list.
			if blocks.operands != "" && len(tc.image) > 1024 {
				continue
			}
			t.Run(blocks.name+", "+tc.name, func(t *testing.T) {
				options := `{"label":"east","family":"sunspec"` + blocks.operands
				listed, _ := startSunSpecImage(t, options+`,"sunspec_models":[1,701,714]}`, tc.image)
				unlisted, _ := startSunSpecImage(t, options+`}`, tc.image)
				want, got := factValues(listed), factValues(unlisted)
				if !reflect.DeepEqual(got, want) {
					t.Errorf("without a list %v\nwith it %v", got, want)
				}
				published := false
				for key := range got {
					published = published || strings.HasPrefix(key, string(tc.element)+"|")
				}
				if !published {
					t.Errorf("%s is not published: %v", tc.element, got)
				}
			})
		}
	}
}

// A chain of models 101 to 124 publishes without a list what a list of its
// models publishes, through the V1 definitions alone.
func TestSunSpecSeries100ChainKeepsItsValues(t *testing.T) {
	image := addressImage(t)
	for _, operands := range []string{``, `,"pv":{}`, `,"pv":{},"storage":{"segments":[{"position":1,"pack":"pack-east"}]}`} {
		t.Run(operands, func(t *testing.T) {
			options := `{"label":"east","family":"sunspec"` + operands
			listed, _ := startSunSpecImage(t, options+`,"sunspec_models":[1,103,121,123,124,203]}`, image)
			unlisted, _ := startSunSpecImage(t, options+`}`, image)
			want, got := factValues(listed), factValues(unlisted)
			if len(got) == 0 || !reflect.DeepEqual(got, want) {
				t.Errorf("without a list %v\nwith it %v", got, want)
			}
		})
	}
}
