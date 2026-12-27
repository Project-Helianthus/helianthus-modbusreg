package driver

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func openAdmissionAccess(t *testing.T, peer *admissionPeer) (*tcpRegisterAccess, resolvedTCP) {
	t.Helper()
	resolved := resolvedTCP{tcp: tcpOperand{Endpoint: "tcp://" + peer.listener.Addr().String(), DialTimeout: time.Second}}
	access, err := openTCPRegisterAccess(managedStepContext(t), resolved, "admission.replay")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = access.endpoint.Close() })
	return access, resolved
}

func readAdmission(ctx context.Context, access *tcpRegisterAccess, timeout time.Duration) ([]uint16, error) {
	request, err := modbus.NewReadRegistersRequest(modbus.FunctionReadHoldingRegisters, sunSpecBase, 2)
	if err != nil {
		return nil, err
	}
	view, err := access.read(ctx, 1, request, 0, timeout)
	if err != nil {
		return nil, err
	}
	return view.Record().Words, nil
}

// What a peer sends decides the outcome of one read. Only a reply of another
// unit on the transaction in flight is a conflict, and only without a correct
// reply.
func TestTCPReadOutcomeForOtherFrames(t *testing.T) {
	const timeout = 1500 * time.Millisecond
	const read = byte(modbus.FunctionReadHoldingRegisters)
	other := func(transactions int, unit, function byte) admissionScript {
		return sendFrames(func(correct []byte) [][]byte {
			return [][]byte{readdressed(correct, transactions, unit, function)}
		})
	}
	then := func(script admissionScript, joined bool, last func([]byte) []byte) admissionScript {
		return sendFrames(func(correct []byte) [][]byte {
			frames, _ := script(correct)
			frames = append(frames, last(correct))
			if joined {
				return [][]byte{slices.Concat(frames...)}
			}
			return frames
		})
	}
	matching := func(correct []byte) []byte { return correct }
	refusal := func(correct []byte) []byte { return exceptionFrame(correct, 1) }
	for _, tc := range []struct {
		name     string
		script   admissionScript
		answered bool
		conflict bool
		class    semdriver.FailureClass
	}{
		{name: "matching reply", answered: true},
		{name: "other unit", script: fromUnitTwo, conflict: true},
		{name: "exception of the other unit", conflict: true,
			script: sendFrames(func(correct []byte) [][]byte { return [][]byte{exceptionFrame(correct, 2)} })},
		{name: "other unit, then closed", conflict: true,
			script: func(correct []byte) ([][]byte, bool) { return [][]byte{readdressed(correct, 0, 2, read)}, true }},
		{name: "other unit, then the matching reply", script: then(fromUnitTwo, false, matching), answered: true},
		{name: "other unit with the matching reply", script: then(fromUnitTwo, true, matching), answered: true},
		{name: "other unit, then an exception", script: then(fromUnitTwo, false, refusal), class: semdriver.FailureOther},
		{name: "other transaction", script: other(9, 2, read), class: semdriver.FailureTimeout},
		{name: "other transaction, then the matching reply", script: then(other(9, 2, read), false, matching), answered: true},
		{name: "other function of the other unit", script: other(0, 2, 4), class: semdriver.FailureTimeout},
		{name: "other function of the unit", script: other(0, 1, 4), class: semdriver.FailureTimeout},
		{name: "no reply", script: sendFrames(func([]byte) [][]byte { return nil }), class: semdriver.FailureTimeout},
		{name: "closed", script: func([]byte) ([][]byte, bool) { return nil, true }, class: semdriver.FailureTransportClosed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			peer := startAdmissionPeer(t, map[byte][]uint16{1: inverterImage(t, "synthetic-a", 2500)})
			peer.set(1, tc.script)
			access, _ := openAdmissionAccess(t, peer)
			words, err := readAdmission(managedStepContext(t), access, timeout)
			if tc.answered {
				if err != nil || !slices.Equal(words, []uint16{0x5375, 0x6e53}) {
					t.Fatalf("read %x, %v, want the matching reply", words, err)
				}
				return
			}
			var conflict *unitConflictError
			if words != nil || err == nil || errors.As(err, &conflict) != tc.conflict {
				t.Fatalf("read %x, %v, want conflict %t", words, err, tc.conflict)
			}
			if tc.conflict {
				if conflict.cause() != causeUnitTwo || strings.Contains(err.Error(), "127.0.0.1") {
					t.Fatalf("cause %q, error %q", conflict.cause(), err)
				}
				return
			}
			if class, _, ok := exchangeFailure(err); !ok || class != tc.class {
				t.Fatalf("%v is of class %q, want %s", err, class, tc.class)
			}
		})
	}
}

// Frames of an earlier request prove nothing about the read in flight, whether
// that request ended with a reply or with a timeout.
func TestTCPReadIgnoresFramesOfAnEarlierRequest(t *testing.T) {
	const read = byte(modbus.FunctionReadHoldingRegisters)
	for _, tc := range []struct {
		name     string
		first    admissionScript
		unit     byte
		answered bool
	}{
		{name: "completed, other unit", unit: 2},
		{name: "completed, other unit, then the matching reply", unit: 2, answered: true},
		{name: "abandoned, other unit", first: sendFrames(func([]byte) [][]byte { return nil }), unit: 2},
		{name: "abandoned, late reply", first: sendFrames(func([]byte) [][]byte { return nil }), unit: 1},
		{name: "abandoned, late reply, then the matching reply", first: sendFrames(func([]byte) [][]byte { return nil }), unit: 1, answered: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := managedStepContext(t)
			peer := startAdmissionPeer(t, map[byte][]uint16{1: inverterImage(t, "synthetic-a", 2500)})
			peer.set(1, tc.first)
			access, _ := openAdmissionAccess(t, peer)
			if _, err := readAdmission(ctx, access, time.Second); (err == nil) != (tc.first == nil) {
				t.Fatalf("first read: %v", err)
			}
			peer.set(1, sendFrames(func(correct []byte) [][]byte {
				frames := [][]byte{readdressed(correct, -1, tc.unit, read)}
				if tc.answered {
					frames = append(frames, correct)
				}
				return frames
			}))
			words, err := readAdmission(ctx, access, time.Second)
			if tc.answered {
				if err != nil || len(words) != 2 {
					t.Fatalf("read %x, %v, want the matching reply", words, err)
				}
				return
			}
			var conflict *unitConflictError
			if errors.As(err, &conflict) || !isTimeout(err) {
				t.Fatalf("read ended with %v, want a timeout", err)
			}
		})
	}
}

// Every field of the evidence must agree with the request in flight.
func TestOnlyTheLiveRequestEstablishesAUnitConflict(t *testing.T) {
	const connection, generation = 7, 3
	evidence := modbus.DiagnosticFrameProvenance{
		ConnectionID: connection, ReceivedTransportGeneration: generation, ActiveTransportGeneration: generation,
		UnitID: 2, ReceivedFunction: modbus.FunctionReadHoldingRegisters,
		TransactionIDPresent: true, TransactionDisposition: modbus.TransactionActive,
		RequestedUnitID: 1, RequestedFunction: modbus.FunctionReadHoldingRegisters,
	}
	for _, tc := range []struct {
		name string
		edit func(*modbus.DiagnosticFrameProvenance)
		want bool
	}{
		{"live request", func(*modbus.DiagnosticFrameProvenance) {}, true},
		{"another received unit", func(f *modbus.DiagnosticFrameProvenance) { f.UnitID = 0 }, true},
		{"exception", func(f *modbus.DiagnosticFrameProvenance) { f.ReceivedFunction |= 0x80 }, true},
		{"nonzero transaction", func(f *modbus.DiagnosticFrameProvenance) { f.TransactionID = 9 }, true},
		{"no frame", func(f *modbus.DiagnosticFrameProvenance) { *f = modbus.DiagnosticFrameProvenance{} }, false},
		{"the requested unit", func(f *modbus.DiagnosticFrameProvenance) { f.UnitID = 1 }, false},
		{"other connection", func(f *modbus.DiagnosticFrameProvenance) { f.ConnectionID++ }, false},
		{"other received generation", func(f *modbus.DiagnosticFrameProvenance) { f.ReceivedTransportGeneration-- }, false},
		{"other active generation", func(f *modbus.DiagnosticFrameProvenance) { f.ActiveTransportGeneration++ }, false},
		{"no transaction", func(f *modbus.DiagnosticFrameProvenance) { f.TransactionIDPresent = false }, false},
		{"abandoned", func(f *modbus.DiagnosticFrameProvenance) { f.TransactionDisposition = modbus.TransactionAbandoned }, false},
		{"retired", func(f *modbus.DiagnosticFrameProvenance) { f.TransactionDisposition = modbus.TransactionRetired }, false},
		{"stale", func(f *modbus.DiagnosticFrameProvenance) {
			f.TransactionDisposition = modbus.TransactionStaleGeneration
		}, false},
		{"unknown", func(f *modbus.DiagnosticFrameProvenance) { f.TransactionDisposition = modbus.TransactionUnknown }, false},
		{"other requested unit", func(f *modbus.DiagnosticFrameProvenance) { f.RequestedUnitID = 3 }, false},
		{"other requested function", func(f *modbus.DiagnosticFrameProvenance) { f.RequestedFunction = 4 }, false},
		{"other received function", func(f *modbus.DiagnosticFrameProvenance) { f.ReceivedFunction = 4 }, false},
	} {
		frame := evidence
		tc.edit(&frame)
		if got := answersForAnotherUnit(frame, connection, generation, 1, modbus.FunctionReadHoldingRegisters); got != tc.want {
			t.Errorf("%s: conflict %t, want %t", tc.name, got, tc.want)
		}
	}
}

// A canceled read reports the cancellation, whatever arrived before it, and the
// next connection generation admits its own replies and conflicts only.
func TestTCPReadCancellationAndReconnectKeepTheirOwnEvidence(t *testing.T) {
	peer := startAdmissionPeer(t, map[byte][]uint16{1: inverterImage(t, "synthetic-a", 2500)})
	sent := make(chan struct{}, 4)
	peer.set(1, func(correct []byte) ([][]byte, bool) {
		sent <- struct{}{}
		return fromUnitTwo(correct)
	})
	access, resolved := openAdmissionAccess(t, peer)
	ctx, cancel := context.WithCancel(managedStepContext(t))
	go func() {
		<-sent
		time.Sleep(admissionPause)
		cancel()
	}()
	_, err := readAdmission(ctx, access, 20*time.Second)
	var conflict *unitConflictError
	if !errors.Is(err, context.Canceled) || errors.As(err, &conflict) {
		t.Fatalf("canceled read = %v", err)
	}
	if deviceFailure(err) != err {
		t.Fatal("a canceled read was described as a device failure")
	}
	if waiting := access.endpoint.Snapshot().Resources.WaitingResponses; waiting != 0 {
		t.Fatalf("%d requests stay in flight after the cancellation", waiting)
	}

	step := managedStepContext(t)
	if err := access.reconnect(step, resolved.tcp.DialTimeout); err != nil {
		t.Fatal(err)
	}
	if _, err = readAdmission(step, access, time.Second); !errors.As(err, &conflict) {
		t.Fatalf("read on the next connection = %v, want its conflict", err)
	}
	if got := conflict.frame.ReceivedTransportGeneration; got != access.connection.Generation() || got < 2 {
		t.Fatalf("conflict of generation %d on generation %d", got, access.connection.Generation())
	}
	peer.set(1, nil)
	if words, err := readAdmission(step, access, 10*time.Second); err != nil || len(words) != 2 {
		t.Fatalf("read %x, %v, want the matching reply", words, err)
	}
}

// A caller that gives up before the wait begins leaves no request in flight,
// so the next read is the only one a dropped frame can answer.
func TestTCPReadLeavesNoRequestInFlight(t *testing.T) {
	peer := startAdmissionPeer(t, map[byte][]uint16{1: inverterImage(t, "synthetic-a", 2500)})
	peer.set(1, sendFrames(func([]byte) [][]byte { return nil }))
	access, _ := openAdmissionAccess(t, peer)
	step := managedStepContext(t)
	request, err := modbus.NewReadRegistersRequest(modbus.FunctionReadHoldingRegisters, sunSpecBase, 2)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := access.endpoint.EnqueueRead(modbus.TCPReadPlan{
		Connection: access.connection, UnitID: 1, AuthorizationScope: access.scope, PollGeneration: 90, DeadlineIdentity: 90,
		Timeout: 20 * time.Second, Reads: []modbus.TCPLogicalRead{{LogicalViewID: 90, Request: request}},
	})
	if err != nil {
		t.Fatal(err)
	}
	dispatch, ok := access.endpoint.Dispatch()
	if !ok {
		t.Fatal("the read did not dispatch")
	}
	if _, err := access.endpoint.Write(step, dispatch); err != nil {
		t.Fatal(err)
	}
	ended, cancel := context.WithCancel(step)
	cancel()
	if _, err := access.awaitReply(ended, handle, 1, request.Function()); !errors.Is(err, context.Canceled) {
		t.Fatalf("wait = %v, want the cancellation", err)
	}
	if waiting := access.endpoint.Snapshot().Resources.WaitingResponses; waiting != 0 {
		t.Fatalf("%d requests stay in flight", waiting)
	}
	// The reply of the other unit to the abandoned read proves nothing.
	peer.set(1, sendFrames(func(correct []byte) [][]byte {
		return [][]byte{readdressed(correct, -1, 2, 3), correct}
	}))
	if words, err := readAdmission(step, access, 10*time.Second); err != nil || len(words) != 2 {
		t.Fatalf("read %x, %v, want the matching reply", words, err)
	}
}

// A malformed late reply to an abandoned request is an error of that request.
// The matching reply of the read in flight counts, whether both arrive together
// or one after the other, and so does its Modbus exception.
func TestTCPReadSurvivesAMalformedReplyToAnEarlierRequest(t *testing.T) {
	malformed := func(correct []byte) []byte {
		frame := readdressed(correct, -1, 1, byte(modbus.FunctionReadHoldingRegisters))
		frame[8]-- // The byte count disagrees with the registers that follow.
		return frame
	}
	for _, tc := range []struct {
		name     string
		frames   func(correct []byte) [][]byte
		answered bool
		cause    string
	}{
		{"together with the matching reply", func(correct []byte) [][]byte {
			return [][]byte{slices.Concat(malformed(correct), correct)}
		}, true, ""},
		{"then the matching reply", func(correct []byte) [][]byte { return [][]byte{malformed(correct), correct} }, true, ""},
		{"together with an exception", func(correct []byte) [][]byte {
			return [][]byte{slices.Concat(malformed(correct), exceptionFrame(correct, 1))}
		}, false, "the device answered with Modbus exception 2"},
		{"then an exception", func(correct []byte) [][]byte {
			return [][]byte{malformed(correct), exceptionFrame(correct, 1)}
		}, false, "the device answered with Modbus exception 2"},
		{"alone", func(correct []byte) [][]byte { return [][]byte{malformed(correct)} }, false, causeNoAnswer},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := managedStepContext(t)
			peer := startAdmissionPeer(t, map[byte][]uint16{1: inverterImage(t, "synthetic-a", 2500)})
			peer.set(1, sendFrames(func([]byte) [][]byte { return nil }))
			access, _ := openAdmissionAccess(t, peer)
			if _, err := readAdmission(ctx, access, 300*time.Millisecond); !isTimeout(err) {
				t.Fatalf("first read ended with %v, want a timeout", err)
			}
			peer.set(1, sendFrames(tc.frames))
			words, err := readAdmission(ctx, access, time.Second)
			if tc.answered {
				if err != nil || !slices.Equal(words, []uint16{0x5375, 0x6e53}) {
					t.Fatalf("read %x, %v, want the matching reply", words, err)
				}
				return
			}
			var conflict *unitConflictError
			if errors.As(err, &conflict) || isTimeout(err) != (tc.cause == causeNoAnswer) {
				t.Fatalf("read ended with %v, want %q", err, tc.cause)
			}
			if _, cause, ok := exchangeFailure(err); !ok || cause != tc.cause {
				t.Fatalf("%v has the cause %q, want %q", err, cause, tc.cause)
			}
		})
	}
}

// stallingSink holds the transport after it has received a frame.
type stallingSink struct{ stall time.Duration }

func (s stallingSink) RecordTCPTransportEvent(event modbus.TCPTransportEvent) {
	if event.Kind == modbus.TCPEventResponseReceive {
		time.Sleep(s.stall)
	}
}

// A deadline that passes while the transport examines a dropped frame ends the
// read at once and keeps the connection for the next one.
func TestTCPReadEndsWhenItsDeadlinePassesBehindADroppedFrame(t *testing.T) {
	const timeout = 300 * time.Millisecond
	ctx := managedStepContext(t)
	peer := startAdmissionPeer(t, map[byte][]uint16{1: inverterImage(t, "synthetic-a", 2500)})
	peer.set(1, fromUnitTwo)
	access, resolved := openAdmissionAccess(t, peer)
	if err := access.endpoint.Close(); err != nil {
		t.Fatal(err)
	}
	config, err := resolved.endpointConfig()
	if err != nil {
		t.Fatal(err)
	}
	config.EventSink = stallingSink{stall: timeout + 100*time.Millisecond}
	if access.endpoint, err = modbus.NewTCPEndpoint(config); err != nil {
		t.Fatal(err)
	}
	access.clock = config.Clock
	if access.connection, err = access.endpoint.DialConnection(ctx, resolved.tcp.DialTimeout); err != nil {
		t.Fatal(err)
	}

	started := time.Now()
	_, err = readAdmission(ctx, access, timeout)
	var conflict *unitConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("read ended with %v, want the conflict", err)
	}
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Fatalf("a read of %s held the connection for %s", timeout, elapsed)
	}
	state := access.endpoint.Snapshot()
	if state.ReconnectRequired || state.Resources.ActiveConnections != 1 || state.Resources.WaitingResponses != 0 {
		t.Fatalf("the read left %+v", state)
	}
	peer.set(1, nil)
	if words, err := readAdmission(ctx, access, 5*time.Second); err != nil || len(words) != 2 {
		t.Fatalf("read %x, %v, want the matching reply", words, err)
	}
}

// A register read whose peer answers for another unit and closes names the
// conflict. A second read on a silent connection would replace it by a timeout.
func TestReadConnectedKeepsTheConflictOfAClosedConnection(t *testing.T) {
	peer := startAdmissionPeer(t, map[byte][]uint16{1: inverterImage(t, "synthetic-a", 2500)})
	access, resolved := openAdmissionAccess(t, peer)
	peer.set(1, func(correct []byte) ([][]byte, bool) {
		peer.set(1, sendFrames(func([]byte) [][]byte { return nil }))
		frames, _ := fromUnitTwo(correct)
		return frames, true
	})
	request, err := modbus.NewReadRegistersRequest(modbus.FunctionReadHoldingRegisters, sunSpecBase, 2)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(managedStepContext(t), registerReadTimeout)
	defer cancel()
	_, err = access.readConnected(ctx, 1, request, resolved.tcp.DialTimeout)
	var conflict *unitConflictError
	if !errors.As(err, &conflict) || !strings.Contains(withoutEndpoint(ctx, err).Error(), causeUnitTwo) {
		t.Fatalf("read ended with %v, want the conflict", err)
	}
	if seen := peer.seen(); seen != 1 {
		t.Fatalf("the peer saw %d requests, want one", seen)
	}
	peer.set(1, nil)
	if _, err := access.readConnected(managedStepContext(t), 1, request, resolved.tcp.DialTimeout); err != nil {
		t.Fatalf("the next register read: %v", err)
	}
}
