package driver

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/life"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// admissionPause separates two frames of a peer, so that the transport
// examines the first one alone.
const admissionPause = 30 * time.Millisecond

const causeUnitTwo = "the device answered for unit 2 instead of unit 1"

// admissionScript returns the frames a peer sends for one request and whether
// it then closes the connection. correct is the matching reply.
type admissionScript func(correct []byte) (frames [][]byte, hangUp bool)

// admissionPeer serves one chain per unit and lets a script replace replies.
type admissionPeer struct {
	listener net.Listener

	mu       sync.Mutex
	images   map[byte][]uint16
	scripts  map[byte]admissionScript
	pause    time.Duration
	requests int
	open     map[net.Conn]bool
}

func startAdmissionPeer(t *testing.T, images map[byte][]uint16) *admissionPeer {
	t.Helper()
	peer := &admissionPeer{listener: mixedReplayListener(t), images: images, pause: admissionPause,
		scripts: map[byte]admissionScript{}, open: map[net.Conn]bool{}}
	go func() {
		for {
			conn, err := peer.listener.Accept()
			if err != nil {
				return
			}
			peer.mu.Lock()
			peer.open[conn] = true
			peer.mu.Unlock()
			go peer.serve(conn)
		}
	}()
	t.Cleanup(func() {
		peer.mu.Lock()
		defer peer.mu.Unlock()
		for conn := range peer.open {
			_ = conn.Close()
		}
	})
	return peer
}

func (p *admissionPeer) serve(conn net.Conn) {
	defer func() {
		_ = conn.Close()
		p.mu.Lock()
		delete(p.open, conn)
		p.mu.Unlock()
	}()
	header := make([]byte, 12)
	for {
		if _, err := io.ReadFull(conn, header); err != nil {
			return
		}
		request := unitRequest{unit: header[6], function: header[7],
			address: binary.BigEndian.Uint16(header[8:10]), quantity: binary.BigEndian.Uint16(header[10:12])}
		p.mu.Lock()
		p.requests++
		image, script, pause := p.images[request.unit], p.scripts[request.unit], p.pause
		p.mu.Unlock()
		correct, ok := new(unitPeer).answer(conn, header, request, image)
		if !ok {
			return
		}
		frames, hangUp := [][]byte{correct}, false
		if script != nil {
			frames, hangUp = script(correct)
		}
		for index, frame := range frames {
			if index > 0 {
				time.Sleep(pause)
			}
			if _, err := conn.Write(frame); err != nil {
				return
			}
		}
		if hangUp {
			return
		}
	}
}

func (p *admissionPeer) set(unit byte, script admissionScript) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.scripts[unit] = script
}

// setPause sets the time between two frames of a reply.
func (p *admissionPeer) setPause(pause time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.pause = pause
}

func (p *admissionPeer) seen() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.requests
}

// awaitClosed waits until the driver has closed every connection to the peer.
func (p *admissionPeer) awaitClosed(t *testing.T) {
	t.Helper()
	ctx := managedStepContext(t)
	for {
		p.mu.Lock()
		open := len(p.open)
		p.mu.Unlock()
		if open == 0 {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("%d connections stay open", open)
		case <-time.After(5 * time.Millisecond):
		}
	}
}

// readdressed changes the transaction, the unit and the function of a reply.
func readdressed(correct []byte, transactions int, unit, function byte) []byte {
	frame := slices.Clone(correct)
	binary.BigEndian.PutUint16(frame, uint16(int(binary.BigEndian.Uint16(frame))+transactions))
	frame[6], frame[7] = unit, function
	return frame
}

func exceptionFrame(correct []byte, unit byte) []byte {
	return append(slices.Clone(correct[:4]), 0, 3, unit, correct[7]|0x80, 2)
}

func fromUnitTwo(correct []byte) ([][]byte, bool) {
	return [][]byte{readdressed(correct, 0, 2, 3)}, false
}

func sendFrames(build func(correct []byte) [][]byte) admissionScript {
	return func(correct []byte) ([][]byte, bool) { return build(correct), false }
}

func admissionConfig(t *testing.T, instance string, peer *admissionPeer, operands string, cycle time.Duration) semdriver.Config {
	t.Helper()
	return semdriver.Config{Instance: instance, Enabled: true, Transport: mixedReplayTransport(t, peer.listener),
		Options: json.RawMessage(`{"label":"` + instance + `","family":"sunspec",` + operands + nativePacing(cycle) + `}`)}
}

// A reply from unit 2 to the read of unit 1 ends the start with its own cause.
// The sibling instance runs, nothing of the reply is published, and the
// instance runs once the reply is that of its unit.
func TestSunSpecStartNamesTheUnitThatAnsweredInstead(t *testing.T) {
	ctx := managedStepContext(t)
	conflicting := startAdmissionPeer(t, map[byte][]uint16{1: inverterImage(t, "synthetic-a", 2500)})
	conflicting.set(1, fromUnitTwo)
	matching := startAdmissionPeer(t, map[byte][]uint16{1: inverterImage(t, "synthetic-b", 1800)})
	east := admissionConfig(t, "solar-east", conflicting, `"units":[1],`, time.Hour)
	west := admissionConfig(t, "solar-west", matching, `"units":[1],`, time.Hour)

	started := make(chan startObservation, 16)
	var instances []life.InstanceConfig
	for _, config := range []semdriver.Config{east, west} {
		instances = append(instances, life.InstanceConfig{Driver: modbusKind, Instance: semdriver.InstanceKey(config.Instance), Enabled: true, Config: config})
	}
	host, err := runtime.OpenHost(ctx, life.Installation{Key: "installation.test", Bridge: "bridge.test", StateDir: t.TempDir(), Instances: instances},
		managedHostOptions(ctx, 512), inspectedFactory{Factory: new(Factory), started: started})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := host.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	if err := host.Start(ctx); err != nil {
		t.Fatal(err)
	}
	refused := awaitStartStatus(t, ctx, host, east, func(status life.Status) bool {
		if status.ObservedState == life.ObservedRunning || status.ObservedState == life.ObservedFailed {
			t.Fatalf("want a refusal with a retry, got %s (%s)", status.ObservedState, status.Reason)
		}
		return status.ObservedState == life.ObservedBackoff
	})
	assertStartBackoff(t, refused, semdriver.FailureOther, causeUnitTwo)
	conflicting.awaitClosed(t)

	running := func(status life.Status) bool { return status.ObservedState == life.ObservedRunning }
	sibling := awaitStartStatus(t, ctx, host, west, running)
	var session semdriver.Session
	for session == nil {
		select {
		case start := <-started:
			if start.err == nil {
				session = start.session
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	published := func() []string {
		cut, err := session.SemanticInput().Capture(ctx, semdriver.Filter{})
		if err != nil {
			t.Fatal(err)
		}
		values := map[semreg.ResourceID]string{}
		for _, snapshot := range cut.Snapshots {
			for resource, value := range powers(snapshot, "pv.ac.aggregate_active_power") {
				values[resource] = value
			}
		}
		return sortedValues(values)
	}
	if got := published(); !slices.Equal(got, []string{"18e2"}) {
		t.Fatalf("published inverter powers %v, want the one of the sibling", got)
	}

	conflicting.set(1, nil)
	admitted := awaitStartStatus(t, ctx, host, east, running)
	if admitted.DesiredRevision != refused.DesiredRevision {
		t.Fatal("the matching reply needed a new decision")
	}
	if got := published(); !slices.Equal(got, []string{"18e2", "25e2"}) {
		t.Fatalf("published inverter powers %v, want both", got)
	}
	if after := awaitStartStatus(t, ctx, host, west, running); after.Generation != sibling.Generation {
		t.Fatalf("the sibling restarted: generation %d to %d", sibling.Generation, after.Generation)
	}
}

func newAdmissionSession() *recordingTCPTestSession {
	return &recordingTCPTestSession{
		growattTestSession: growattTestSession{instance: "solar-east", members: map[string]semdriver.NativeReader{}},
		methods:            map[semdriver.MemberID]semdriver.NativeMethod{},
		executors:          map[string]semdriver.Executor{},
	}
}

// A refused start leaves no publication, no native value and no connection.
func TestSunSpecConflictingReplyPublishesNothing(t *testing.T) {
	peer := startAdmissionPeer(t, map[byte][]uint16{1: inverterImage(t, "synthetic-a", 2500)})
	peer.set(1, fromUnitTwo)
	instance := constructDefault(t, new(Factory), admissionConfig(t, "solar-east", peer, `"units":[1],`, time.Hour))
	session := newAdmissionSession()
	err := instance.Start(managedStepContext(t), session)
	var conflict *unitConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("start = %v, want the conflicting unit", err)
	}
	assertStartErrorDecision(t, err, true)
	frame := conflict.frame
	if frame.UnitID != 2 || frame.RequestedUnitID != 1 || frame.ConnectionID == 0 || frame.ReceivedTransportGeneration != 1 ||
		!frame.TransactionIDPresent || frame.TransactionDisposition != modbus.TransactionActive ||
		frame.RequestedFunction != modbus.FunctionReadHoldingRegisters || frame.ReceivedFunction != modbus.FunctionReadHoldingRegisters {
		t.Fatalf("evidence = %+v", frame)
	}
	if len(session.batches) != 0 || session.committed || len(session.members) != 0 || len(session.links) != 0 || len(session.routes) != 0 {
		t.Fatalf("a refused reply was published: %d batches, %d members", len(session.batches), len(session.members))
	}
	if peer.seen() != 1 {
		t.Fatalf("the peer saw %d requests, want one", peer.seen())
	}
	if report := instance.Stop(managedStepContext(t)); !report.Confirmed || report.Err != nil {
		t.Fatalf("stop: %+v", report)
	}
	peer.awaitClosed(t)
}

// Stop during a poll that another unit answers is confirmed, and the canceled
// poll does not become a conflict.
func TestSunSpecStopDuringAConflictingPoll(t *testing.T) {
	peer := startAdmissionPeer(t, map[byte][]uint16{1: inverterImage(t, "synthetic-a", 2500)})
	instance := constructDefault(t, new(Factory), admissionConfig(t, "solar-east", peer, `"units":[1],`, 100*time.Millisecond))
	startDefaultInstance(t, instance, newAdmissionSession())
	conflicting := make(chan struct{}, 64)
	peer.set(1, func(correct []byte) ([][]byte, bool) {
		conflicting <- struct{}{}
		return fromUnitTwo(correct)
	})
	ctx := managedStepContext(t)
	select {
	case <-conflicting:
	case <-ctx.Done():
		t.Fatal("no poll read the unit")
	}
	if report := instance.Stop(ctx); !report.Confirmed || report.Err != nil {
		t.Fatalf("stop: %+v", report)
	}
	peer.awaitClosed(t)
	if step := instance.(*sunSpecInstance).status.failures[1]; step == sunSpecUnitConflict {
		t.Fatal("the stopped poll was recorded as a conflict")
	}
}

// A cancellation during the wait for the requested unit ends the start without a
// publication and with a confirmed close.
func TestSunSpecStartCanceledDuringAConflictClosesTheConnection(t *testing.T) {
	peer := startAdmissionPeer(t, map[byte][]uint16{1: inverterImage(t, "synthetic-a", 2500)})
	ctx, cancel := context.WithCancel(managedStepContext(t))
	defer cancel()
	peer.set(1, func(correct []byte) ([][]byte, bool) {
		// Let the driver drop the conflicting frame and block on its next read.
		time.AfterFunc(5*admissionPause, cancel)
		return fromUnitTwo(correct)
	})
	instance := constructDefault(t, new(Factory), admissionConfig(t, "solar-east", peer, `"units":[1],`, time.Hour))
	session := newAdmissionSession()
	err := instance.Start(ctx, session)
	var conflict *unitConflictError
	var failure *StartFailure
	if !errors.Is(err, context.Canceled) || errors.As(err, &conflict) || errors.As(err, &failure) || isTimeout(err) {
		t.Fatalf("canceled start = %v, want cancellation without a start failure or timeout", err)
	}
	if len(session.batches) != 0 || len(session.members) != 0 {
		t.Fatal("a canceled start published")
	}
	if report := instance.Stop(managedStepContext(t)); !report.Confirmed || report.Err != nil {
		t.Fatalf("stop: %+v", report)
	}
	peer.awaitClosed(t)
}

// A start whose own deadline passes during the wait for the requested unit times
// out. It does not report a conflict, because the matching reply could still come.
func TestSunSpecStartDeadlineDuringAConflictIsATimeout(t *testing.T) {
	peer := startAdmissionPeer(t, map[byte][]uint16{1: inverterImage(t, "synthetic-a", 2500)})
	peer.set(1, fromUnitTwo)
	instance := constructDefault(t, new(Factory), admissionConfig(t, "solar-east", peer, `"units":[1],`, time.Hour))
	ctx, cancel := context.WithTimeout(managedStepContext(t), time.Second)
	defer cancel()
	err := instance.Start(ctx, newAdmissionSession())
	var conflict *unitConflictError
	var failure *StartFailure
	if errors.As(err, &conflict) || !errors.Is(err, context.DeadlineExceeded) || !errors.As(err, &failure) {
		t.Fatalf("start = %v, want the deadline of the caller", err)
	}
	if detail := failure.FailureDetail(); detail.Class != semdriver.FailureTimeout || detail.Cause != causeNoAnswer {
		t.Fatalf("failure = %+v, want a timeout", detail)
	}
	if peer.seen() != 1 {
		t.Fatalf("the peer saw %d requests, want one", peer.seen())
	}
	if report := instance.Stop(managedStepContext(t)); !report.Confirmed || report.Err != nil {
		t.Fatalf("stop: %+v", report)
	}
	peer.awaitClosed(t)
}

// A unit whose replies start to come from another unit keeps its values and
// states why. The other unit of the connection keeps publishing, and a register
// read on request names the same conflict.
func TestSunSpecUnitStatusNamesAConflict(t *testing.T) {
	peer := startAdmissionPeer(t, map[byte][]uint16{1: inverterImage(t, "synthetic-a", 2500), 3: inverterImage(t, "synthetic-c", 1200)})
	host := openNativeTestHost(t, t.TempDir(), admissionConfig(t, "solar-east", peer, `"units":[1,3],`, 200*time.Millisecond), nil)
	awaitSunSpecStatus(t, host, sunSpecUnitStatus{Unit: 1}, sunSpecUnitStatus{Unit: 3})
	both := []string{"12e2", "25e2"}

	peer.set(1, fromUnitTwo)
	awaitSunSpecStatus(t, host, sunSpecUnitStatus{Unit: 1, Failure: sunSpecUnitConflict}, sunSpecUnitStatus{Unit: 3})
	awaitRepublished(t, host, host.snapshot(t), "12e2")
	if got := sortedValues(powers(host.snapshot(t), "pv.ac.aggregate_active_power")); !slices.Equal(got, both) {
		t.Fatalf("inverter powers %v, want the earlier value of unit 1 and unit 3", got)
	}
	_, failure := host.invoke(t, "read-registers", `{"unit_id":1,"function":3,"offset":40000,"quantity":2}`)
	if !strings.Contains(failure, causeUnitTwo) || strings.Contains(failure, "127.0.0.1") {
		t.Fatalf("read-registers failed with %q", failure)
	}

	peer.set(1, sendFrames(func([]byte) [][]byte { return nil }))
	awaitSunSpecStatus(t, host, sunSpecUnitStatus{Unit: 1, Failure: huaweiRefreshFailed}, sunSpecUnitStatus{Unit: 3})
	peer.set(1, nil)
	awaitSunSpecStatus(t, host, sunSpecUnitStatus{Unit: 1}, sunSpecUnitStatus{Unit: 3})
}
