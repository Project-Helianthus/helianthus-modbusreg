package driver

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-modbusreg/huawei"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/life"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/tree"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

const (
	nativeTestGap     = 10 * time.Millisecond
	nativeTestAddress = uint16(700)
)

type nativePeerRequest struct {
	unit, function   byte
	offset, quantity uint16
	arrived          time.Time
	answered         time.Time
	wire             []byte
}

func (r nativePeerRequest) native() bool { return r.offset == nativeTestAddress }

// nativePeer is a replay server that records every request and every
// connection. It serves a register image and, elsewhere, words that follow
// from the unit, the function and the address.
type nativePeer struct {
	listener net.Listener
	image    []uint16
	silent   atomic.Bool // Native reads get no answer.
	reset    atomic.Bool // Native reads get a connection reset.

	mu          sync.Mutex
	current     net.Conn
	connections int
	open        int
	maxOpen     int
	overlaps    int
	requests    []nativePeerRequest
}

func startNativePeer(t *testing.T, image []uint16) *nativePeer {
	t.Helper()
	peer := &nativePeer{listener: mixedReplayListener(t), image: image}
	go func() {
		for {
			conn, err := peer.listener.Accept()
			if err != nil {
				return
			}
			peer.mu.Lock()
			peer.current = conn
			peer.connections++
			peer.open++
			peer.maxOpen = max(peer.maxOpen, peer.open)
			peer.mu.Unlock()
			go peer.serve(conn)
		}
	}()
	t.Cleanup(peer.drop)
	return peer
}

// setImage replaces the served register image while the peer is in use.
func (p *nativePeer) setImage(image []uint16) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.image = image
}

func (p *nativePeer) word(unit, function byte, address uint16) uint16 {
	p.mu.Lock()
	defer p.mu.Unlock()
	if index := int(address) - int(sunSpecBase); index >= 0 && index < len(p.image) {
		return p.image[index]
	}
	return address*31 + uint16(unit)*7 + uint16(function)
}

func (p *nativePeer) serve(conn net.Conn) {
	defer func() {
		_ = conn.Close()
		p.mu.Lock()
		p.open--
		p.mu.Unlock()
	}()
	input := bufio.NewReader(conn)
	header := make([]byte, 12)
	for {
		if _, err := io.ReadFull(input, header); err != nil {
			return
		}
		request := nativePeerRequest{unit: header[6], function: header[7], arrived: time.Now(),
			offset: binary.BigEndian.Uint16(header[8:10]), quantity: binary.BigEndian.Uint16(header[10:12])}
		// A second request that arrives before the answer is an overlap.
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Millisecond))
		_, early := input.Peek(1)
		_ = conn.SetReadDeadline(time.Time{})
		silent := p.silent.Load() && request.native()
		if !silent {
			request.wire = append(append([]byte{}, header[:4]...), 0, byte(3+2*request.quantity), request.unit, request.function, byte(2*request.quantity))
			for index := range request.quantity {
				request.wire = binary.BigEndian.AppendUint16(request.wire, p.word(request.unit, request.function, request.offset+index))
			}
			request.answered = time.Now()
		}
		p.mu.Lock()
		if early == nil {
			p.overlaps++
		}
		p.requests = append(p.requests, request)
		p.mu.Unlock()
		if silent {
			continue
		}
		if p.reset.Load() && request.native() {
			_ = conn.(*net.TCPConn).SetLinger(0)
			return
		}
		if _, err := conn.Write(request.wire); err != nil {
			return
		}
	}
}

func (p *nativePeer) drop() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.current != nil {
		_ = p.current.Close()
	}
}

func (p *nativePeer) seen() []nativePeerRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]nativePeerRequest(nil), p.requests...)
}

func (p *nativePeer) count() int { return len(p.seen()) }

func (p *nativePeer) await(t *testing.T, what string, ok func([]nativePeerRequest) bool) {
	t.Helper()
	ctx := managedStepContext(t)
	for !ok(p.seen()) {
		select {
		case <-ctx.Done():
			t.Fatalf("no %s after %d requests", what, p.count())
		case <-time.After(time.Millisecond):
		}
	}
}

// assertOwned checks that the peer saw one connection at a time, one request
// at a time, and the configured gap after every answer.
func (p *nativePeer) assertOwned(t *testing.T, connections int) {
	t.Helper()
	requests := p.seen()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.connections != connections || p.maxOpen != 1 || p.overlaps != 0 {
		t.Fatalf("connections=%d at once=%d overlapping requests=%d, want %d, 1 and 0", p.connections, p.maxOpen, p.overlaps, connections)
	}
	for index := 1; index < len(requests); index++ {
		if gap := requests[index].arrived.Sub(requests[index-1].answered); !requests[index-1].answered.IsZero() && gap < nativeTestGap {
			t.Fatalf("request %d followed the previous answer after %s, want %s", index, gap, nativeTestGap)
		}
	}
}

type nativeTestFactory struct {
	*Factory
	adapt   func(semdriver.Instance)
	started chan startObservation
	stopped chan semdriver.CloseReport
}

func (f nativeTestFactory) Construct(ctx context.Context, plan semdriver.InstancePlan) (semdriver.Instance, error) {
	instance, err := f.Factory.Construct(ctx, plan)
	if err != nil {
		return nil, err
	}
	if f.adapt != nil {
		f.adapt(instance)
	}
	return nativeTestInstance{inspectedInstance{Instance: instance, started: f.started}, f.stopped}, nil
}

// nativeTestInstance keeps the close report the host otherwise reduces to one
// error.
type nativeTestInstance struct {
	inspectedInstance
	stopped chan semdriver.CloseReport
}

func (i nativeTestInstance) Stop(ctx context.Context) semdriver.CloseReport {
	report := i.inspectedInstance.Stop(ctx)
	i.stopped <- report
	return report
}

type nativeTestHost struct {
	*runtime.Runtime
	startObservation
	ref     life.Ref
	started chan startObservation
	stopped chan semdriver.CloseReport
	// ready, when set, runs between the preparation of a call and the call.
	ready func()
}

func openNativeTestHost(t *testing.T, state string, config semdriver.Config, adapt func(semdriver.Instance)) *nativeTestHost {
	t.Helper()
	ctx := managedStepContext(t)
	started, stopped := make(chan startObservation, 2), make(chan semdriver.CloseReport, 8)
	key := semdriver.InstanceKey(config.Instance)
	host, err := runtime.OpenHost(ctx, life.Installation{Key: "installation.test", Bridge: "bridge.test", StateDir: state,
		Instances: []life.InstanceConfig{{Driver: modbusKind, Instance: key, Enabled: true, Config: config}},
	}, managedHostOptions(ctx, 512), nativeTestFactory{Factory: new(Factory), adapt: adapt, started: started, stopped: stopped})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = host.Close(context.Background()) })
	if err := host.Start(ctx); err != nil {
		t.Fatal(err)
	}
	opened := &nativeTestHost{Runtime: host, ref: life.Ref{Driver: modbusKind, Instance: key}, started: started, stopped: stopped}
	opened.awaitStart(t)
	if err := host.WaitInitial(ctx); err != nil {
		t.Fatal(err)
	}
	return opened
}

func (h *nativeTestHost) awaitStart(t *testing.T) {
	t.Helper()
	select {
	case h.startObservation = <-h.started:
		if h.err != nil {
			t.Fatal(h.err)
		}
	case <-managedStepContext(t).Done():
		t.Fatal("the instance did not start")
	}
}

type nativeAnswer struct {
	raw     []byte
	failure string
	at      time.Time
}

// invokeAll prepares every input first, so that the calls follow each other
// without the work of a listing between them.
func (h *nativeTestHost) invokeAll(t *testing.T, local string, inputs ...string) []nativeAnswer {
	t.Helper()
	ctx := managedStepContext(t)
	cut, err := h.Cut(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cut.Close() }()
	entries, err := cut.List(ctx, h.session.Native().Root(), tree.Page{Size: 64, Filter: tree.Filter{Kind: tree.EntryMethod}})
	if err != nil {
		t.Fatal(err)
	}
	var method tree.MethodRef
	for _, entry := range entries.Entries {
		key, err := tree.ParseKey(string(entry.Ref))
		if err != nil || key.Domain != tree.KeywordNative {
			continue
		}
		if _, name, err := tree.ParseNativeSegment(key.Segment); err == nil && string(name) == local {
			method = entry.Ref
		}
	}
	if method == "" {
		t.Fatalf("the instance has no native method %s among %d", local, len(entries.Entries))
	}
	prepared := make([]tree.Prepared, len(inputs))
	for index, input := range inputs {
		if prepared[index], err = h.Prepare(ctx, cut.ID(), method, tree.Input{Encoded: []byte(input)}); err != nil {
			t.Fatal(err)
		}
	}
	if h.ready != nil {
		h.ready()
	}
	answers := make([]nativeAnswer, len(inputs))
	for index := range prepared {
		answers[index].at = time.Now()
		receipt, err := h.Invoke(ctx, prepared[index])
		if err != nil {
			answers[index].failure = err.Error()
			continue
		}
		outcome, err := h.Outcome(ctx, receipt.ID)
		if err != nil {
			t.Fatal(err)
		}
		answers[index].raw, answers[index].failure = outcome.Native, outcome.Error
	}
	return answers
}

func (h *nativeTestHost) invoke(t *testing.T, local, input string) ([]byte, string) {
	t.Helper()
	answer := h.invokeAll(t, local, input)[0]
	return answer.raw, answer.failure
}

func (h *nativeTestHost) snapshot(t *testing.T) semreg.Snapshot {
	t.Helper()
	stamp, err := h.session.Prepare(nil)
	if err != nil {
		t.Fatal(err)
	}
	cut, err := h.session.SemanticInput().Capture(managedStepContext(t), semdriver.Filter{Assets: []semreg.AssetID{stamp.AssetID}})
	if err != nil || len(cut.Snapshots) != 1 {
		t.Fatalf("capture: %v, %d snapshots", err, len(cut.Snapshots))
	}
	return cut.Snapshots[0]
}

func (h *nativeTestHost) awaitRefresh(t *testing.T, before semreg.Snapshot) {
	t.Helper()
	ctx, initial := managedStepContext(t), observationRevisions(before)
	for !observationsRefreshed(initial, h.snapshot(t)) {
		select {
		case <-ctx.Done():
			t.Fatal("no later poll published")
		case <-time.After(5 * time.Millisecond):
		}
	}
}

func nativePacing(cycle time.Duration) string {
	return fmt.Sprintf(`"pacing":{"gap":%d,"settle":0,"cycle":%d,"backoff_floor":100000000,"backoff_ceiling":1000000000}`, nativeTestGap, cycle)
}

func nativeSunSpecImage(t *testing.T) []uint16 {
	t.Helper()
	image := sunSpecStorageTestImage(t)
	for offset, words := range map[int]int{4: 16, 20: 16, 44: 8, 52: 16} {
		clear(image[offset : offset+words])
	}
	setSunSpecText(image, 4, 16, "Fronius")
	setSunSpecText(image, 20, 16, "Synthetic model")
	setSunSpecText(image, 52, 16, "synthetic-a")
	return image
}

func nativeSunSpecConfig(t *testing.T, peer *nativePeer, cycle time.Duration) semdriver.Config {
	t.Helper()
	return semdriver.Config{Instance: "solar-east", Enabled: true, Transport: mixedReplayTransport(t, peer.listener),
		Options: json.RawMessage(`{"label":"east","family":"sunspec","units":[1],` + nativePacing(cycle) + `}`)}
}

func nativeHuaweiConfig(t *testing.T, peer *nativePeer, cycle time.Duration) semdriver.Config {
	t.Helper()
	return semdriver.Config{Instance: "logger-east", Enabled: true, Transport: mixedReplayTransport(t, peer.listener),
		Options: json.RawMessage(`{"label":"east","family":"huawei.smartlogger","units":[1,2],` + nativePacing(cycle) + `}`)}
}

const nativeHuaweiReads = 12

// readingHuaweiProvider reads the instance session before it returns each
// cycle, so that the wire shows when the poll runs.
type readingHuaweiProvider struct {
	mu      sync.Mutex
	session huawei.ProviderSession
	cycle   huawei.ProviderCycle
	fail    bool
}

func (p *readingHuaweiProvider) Start(session huawei.ProviderSession) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.session = session
	return nil
}
func (p *readingHuaweiProvider) Reconnect(session huawei.ProviderSession) error {
	return p.Start(session)
}
func (p *readingHuaweiProvider) Close() error { return nil }

func (p *readingHuaweiProvider) set(change func(*readingHuaweiProvider)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	change(p)
}

func (p *readingHuaweiProvider) Refresh(ctx context.Context) (huawei.ProviderCycle, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.fail {
		return huawei.ProviderCycle{}, fmt.Errorf("synthetic refresh failure")
	}
	started := time.Now()
	for index := range nativeHuaweiReads {
		request, err := modbus.NewReadRegistersRequest(modbus.FunctionReadHoldingRegisters, uint16(32000+index), 2)
		if err != nil {
			return huawei.ProviderCycle{}, err
		}
		if _, err := p.session.ReadHolding(ctx, 1, request); err != nil {
			return huawei.ProviderCycle{}, err
		}
	}
	out := p.cycle
	out.StartedAt, out.CompletedAt = started, time.Now()
	p.cycle.Cycle++
	return out, nil
}

func newReadingHuaweiProvider(t *testing.T) *readingHuaweiProvider {
	t.Helper()
	return &readingHuaweiProvider{cycle: huaweiDefaultsCycle(t, familySmartLogger, huawei.SUN2000M1MonitoringProfileID, 1)}
}

// nativePollStart is the first request of a poll of either family.
func nativePollStart(request nativePeerRequest) bool {
	return request.offset == sunSpecBase || request.offset == 32000
}

type nativePollCase struct {
	name, publishes string
	open            func(*testing.T, time.Duration) (*nativePeer, *nativeTestHost)
}

func nativePollCases() []nativePollCase {
	return []nativePollCase{
		{"sunspec", "pv.ac.aggregate_active_power", func(t *testing.T, cycle time.Duration) (*nativePeer, *nativeTestHost) {
			peer := startNativePeer(t, nativeSunSpecImage(t))
			return peer, openNativeTestHost(t, t.TempDir(), nativeSunSpecConfig(t, peer, cycle), nil)
		}},
		{"huawei", "pv.ac.aggregate_active_power", func(t *testing.T, cycle time.Duration) (*nativePeer, *nativeTestHost) {
			peer := startNativePeer(t, nil)
			provider := newReadingHuaweiProvider(t)
			return peer, openNativeTestHost(t, t.TempDir(), nativeHuaweiConfig(t, peer, cycle), func(instance semdriver.Instance) {
				instance.(*huaweiInstance).provider = provider
			})
		}},
	}
}

func assertRegisterRead(t *testing.T, peer *nativePeer, raw []byte, unit, function byte, quantity uint16) {
	t.Helper()
	var got registerReadResult
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("%s: %v", raw, err)
	}
	var request nativePeerRequest
	for _, seen := range peer.seen() {
		if seen.native() && seen.unit == unit && seen.function == function && seen.quantity == quantity {
			request = seen
		}
	}
	words := make([]uint16, quantity)
	for index := range words {
		words[index] = peer.word(unit, function, nativeTestAddress+uint16(index))
	}
	want := got
	want.EndpointRef = endpointReference("tcp://" + peer.listener.Addr().String())
	want.UnitID, want.Function, want.Offset, want.Quantity, want.Words = unit, function, nativeTestAddress, quantity, words
	want.WireBytesHex = hex.EncodeToString(request.wire)
	if len(request.wire) == 0 || !reflect.DeepEqual(got, want) {
		t.Fatalf("register read = %+v, want %+v", got, want)
	}
	if got.WireResponseID == 0 || got.LogicalViewID == 0 || got.PhysicalRequestID == 0 || got.ConnectionID == 0 ||
		got.TransportGeneration == 0 || got.PollGenerationID == 0 || got.DeadlineIdentity == 0 {
		t.Fatalf("register read without provenance: %+v", got)
	}
	if strings.Contains(string(raw), "127.0.0.1") {
		t.Fatalf("the result names the endpoint: %s", raw)
	}
}

func TestReadRegistersSharesTheSessionOfARunningPoll(t *testing.T) {
	for _, tc := range nativePollCases() {
		t.Run(tc.name, func(t *testing.T) {
			peer, host := tc.open(t, time.Second)
			for _, read := range []struct {
				unit, function byte
				quantity       uint16
			}{{1, 3, 7}, {9, 4, 125}} {
				before := 0
				host.ready = func() {
					before = peer.count()
					peer.await(t, "next poll", func(seen []nativePeerRequest) bool {
						return len(seen) > before && nativePollStart(seen[len(seen)-1])
					})
				}
				input := fmt.Sprintf(`{"unit_id":%d,"function":%d,"offset":%d,"quantity":%d}`, read.unit, read.function, nativeTestAddress, read.quantity)
				raw, failure := host.invoke(t, "read-registers", input)
				if failure != "" {
					t.Fatal(failure)
				}
				assertRegisterRead(t, peer, raw, read.unit, read.function, read.quantity)
				peer.await(t, "request after the native read", func(seen []nativePeerRequest) bool { return !seen[len(seen)-1].native() })
				seen := peer.seen()
				for index := before; index < len(seen); index++ {
					if seen[index].native() && nativePollStart(seen[index+1]) {
						t.Fatal("the native read did not run inside a poll")
					}
				}
				host.awaitRefresh(t, host.snapshot(t))
			}
			peer.assertOwned(t, 1)
		})
	}
}

func TestReadRegistersRefusesBeforeTheWire(t *testing.T) {
	for _, tc := range nativePollCases() {
		t.Run(tc.name, func(t *testing.T) {
			peer, host := tc.open(t, time.Hour)
			before := peer.count()
			for name, input := range map[string]string{
				"unknown field":        `{"unit_id":1,"function":3,"offset":700,"quantity":1,"other":1}`,
				"missing unit":         `{"function":3,"offset":700,"quantity":1}`,
				"missing function":     `{"unit_id":1,"offset":700,"quantity":1}`,
				"missing offset":       `{"unit_id":1,"function":3,"quantity":1}`,
				"missing quantity":     `{"unit_id":1,"function":3,"offset":700}`,
				"unit 0":               `{"unit_id":0,"function":3,"offset":700,"quantity":1}`,
				"unit 248":             `{"unit_id":248,"function":3,"offset":700,"quantity":1}`,
				"function 2":           `{"unit_id":1,"function":2,"offset":700,"quantity":1}`,
				"function 6":           `{"unit_id":1,"function":6,"offset":700,"quantity":1}`,
				"function 259":         `{"unit_id":1,"function":259,"offset":700,"quantity":1}`,
				"offset below zero":    `{"unit_id":1,"function":3,"offset":-1,"quantity":1}`,
				"offset 65536":         `{"unit_id":1,"function":3,"offset":65536,"quantity":1}`,
				"quantity 0":           `{"unit_id":1,"function":3,"offset":700,"quantity":0}`,
				"quantity 126":         `{"unit_id":1,"function":3,"offset":700,"quantity":126}`,
				"range past the space": `{"unit_id":1,"function":3,"offset":65535,"quantity":2}`,
				"null":                 `null`,
			} {
				if raw, failure := host.invoke(t, "read-registers", input); failure == "" {
					t.Errorf("%s was answered with %s", name, raw)
				}
			}
			if got := peer.count(); got != before {
				t.Fatalf("refused reads sent %d requests", got-before)
			}
			// None of the refusals took a place in the quota. The last read of
			// the space is admitted.
			last := `{"unit_id":247,"function":3,"offset":65535,"quantity":1}`
			answers := host.invokeAll(t, "read-registers", last, last, last, last, last)
			if elapsed := answers[registerReadsPerSecond].at.Sub(answers[0].at); elapsed >= time.Second {
				t.Fatalf("five calls took %s, so the quota was not tested", elapsed)
			}
			for index, answer := range answers[:registerReadsPerSecond] {
				if answer.failure != "" {
					t.Fatalf("read %d: %s", index, answer.failure)
				}
			}
			if failure := answers[registerReadsPerSecond].failure; !strings.Contains(failure, "exhausted") || peer.count() != before+registerReadsPerSecond {
				t.Fatalf("fifth read = %q after %d requests", failure, peer.count()-before)
			}
			time.Sleep(time.Until(answers[0].at.Add(time.Second + 100*time.Millisecond)))
			if _, failure := host.invoke(t, "read-registers", last); failure != "" {
				t.Fatalf("a read in the next second was refused: %s", failure)
			}
		})
	}
}

func TestReadRegistersReconnectsAndThePollPublishesAgain(t *testing.T) {
	for _, tc := range nativePollCases() {
		t.Run(tc.name, func(t *testing.T) {
			peer, host := tc.open(t, 2*time.Second)
			host.awaitRefresh(t, host.snapshot(t))
			before := host.snapshot(t)
			peer.drop()
			// An answer proves that the call reconnected inside its own timeout.
			raw, failure := host.invoke(t, "read-registers", `{"unit_id":1,"function":3,"offset":700,"quantity":2}`)
			if failure != "" {
				t.Fatalf("read after the drop = %q", failure)
			}
			assertRegisterRead(t, peer, raw, 1, 3, 2)
			host.awaitRefresh(t, before)
			mixedRequireFacts(t, managedStepContext(t), host.session, semreg.DefinitionID(tc.publishes))
			peer.assertOwned(t, 2)
		})
	}
}

func TestReadRegistersFailsWithoutNamingTheEndpoint(t *testing.T) {
	for _, tc := range nativePollCases() {
		for _, fault := range []struct {
			name   string
			inject func(*nativePeer)
		}{
			{"reset", func(peer *nativePeer) { peer.reset.Store(true) }},
			{"unreachable", func(peer *nativePeer) { _ = peer.listener.Close(); peer.drop() }},
		} {
			t.Run(tc.name+" "+fault.name, func(t *testing.T) {
				peer, host := tc.open(t, time.Hour)
				fault.inject(peer)
				raw, failure := host.invoke(t, "read-registers", `{"unit_id":1,"function":3,"offset":700,"quantity":1}`)
				if raw != nil || failure == "" || strings.Contains(failure, "127.0.0.1") {
					t.Fatalf("failed read = %s, %q", raw, failure)
				}
			})
		}
	}
}

func TestStopEndsARunningRegisterRead(t *testing.T) {
	for _, tc := range nativePollCases() {
		t.Run(tc.name, func(t *testing.T) {
			peer, host := tc.open(t, time.Hour)
			peer.silent.Store(true)
			failed := make(chan string, 1)
			go func() {
				_, failure := host.invoke(t, "read-registers", `{"unit_id":1,"function":3,"offset":700,"quantity":1}`)
				failed <- failure
			}()
			peer.await(t, "native request", func(seen []nativePeerRequest) bool { return seen[len(seen)-1].native() })
			if err := host.Close(managedStepContext(t)); err != nil {
				t.Fatalf("%v: %+v", err, <-host.stopped)
			}
			select {
			case failure := <-failed:
				if !strings.Contains(failure, "context canceled") || strings.Contains(failure, "127.0.0.1") {
					t.Fatalf("the stop left the read to end with %q", failure)
				}
			case <-managedStepContext(t).Done():
				t.Fatal("the read outlived the stop")
			}
		})
	}
}
