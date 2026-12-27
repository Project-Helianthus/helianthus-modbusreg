package driver

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
)

// stallingSink holds the transport after it has received a frame.
type stallingSink struct{ stall time.Duration }

func (s stallingSink) RecordTCPTransportEvent(event modbus.TCPTransportEvent) {
	if event.Kind == modbus.TCPEventResponseReceive {
		time.Sleep(s.stall)
	}
}

// openStallingAccess opens a connection whose transport stalls after each frame
// and keeps at most the given number of abandoned requests.
func openStallingAccess(t *testing.T, peer *admissionPeer, stall time.Duration, abandoned int) (*tcpRegisterAccess, resolvedTCP) {
	t.Helper()
	return openObservedAccess(t, peer, stallingSink{stall: stall}, abandoned)
}

// openObservedAccess opens a connection whose transport reports to sink and
// keeps at most the given number of abandoned requests.
func openObservedAccess(t *testing.T, peer *admissionPeer, sink modbus.TCPTransportEventSink, abandoned int) (*tcpRegisterAccess, resolvedTCP) {
	t.Helper()
	access, resolved := openAdmissionAccess(t, peer)
	if err := access.endpoint.Close(); err != nil {
		t.Fatal(err)
	}
	config, err := resolved.endpointConfig()
	if err != nil {
		t.Fatal(err)
	}
	config.EventSink = sink
	config.PoolLimits.Connection.MaxTombstones = abandoned
	if access.endpoint, err = modbus.NewTCPEndpoint(config); err != nil {
		t.Fatal(err)
	}
	access.clock = config.Clock
	if access.connection, err = access.endpoint.DialConnection(managedStepContext(t), resolved.tcp.DialTimeout); err != nil {
		t.Fatal(err)
	}
	return access, resolved
}

// A deadline that passes while the transport examines a dropped frame ends the
// read at once and keeps the connection for the next one.
func TestTCPReadEndsWhenItsDeadlinePassesBehindADroppedFrame(t *testing.T) {
	const timeout = 300 * time.Millisecond
	ctx := managedStepContext(t)
	peer := startAdmissionPeer(t, map[byte][]uint16{1: inverterImage(t, "synthetic-a", 2500)})
	peer.set(1, fromUnitTwo)
	access, _ := openStallingAccess(t, peer, timeout+100*time.Millisecond, 32)

	started := time.Now()
	_, err := readAdmission(ctx, access, timeout)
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

// A transport that can keep no further abandoned request closes the connection
// at the deadline of the read. The read still ends for its own reason: the
// conflict that was seen, or else the missing reply.
func TestTCPReadKeepsItsReasonWhenAbandonedRequestsAreFull(t *testing.T) {
	const timeout = 300 * time.Millisecond
	for _, tc := range []struct {
		name     string
		script   admissionScript
		conflict bool
	}{
		{"other unit", fromUnitTwo, true},
		{"other transaction", sendFrames(func(correct []byte) [][]byte {
			return [][]byte{readdressed(correct, 9, 2, byte(modbus.FunctionReadHoldingRegisters))}
		}), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := managedStepContext(t)
			peer := startAdmissionPeer(t, map[byte][]uint16{1: inverterImage(t, "synthetic-a", 2500)})
			peer.set(1, sendFrames(func([]byte) [][]byte { return nil }))
			access, resolved := openStallingAccess(t, peer, timeout+100*time.Millisecond, 1)
			if _, err := readAdmission(ctx, access, timeout); !isTimeout(err) {
				t.Fatalf("first read ended with %v, want a timeout", err)
			}
			peer.set(1, tc.script)
			_, err := readAdmission(ctx, access, timeout)
			if !abandonedRequestsFull(err) {
				t.Fatalf("read ended with %v, want the full table of abandoned requests", err)
			}
			var conflict *unitConflictError
			if errors.As(err, &conflict) != tc.conflict || !isTimeout(err) {
				t.Fatalf("read ended with %v, want conflict %t after a timeout", err, tc.conflict)
			}
			peer.set(1, nil)
			if err := access.reconnect(ctx, resolved.tcp.DialTimeout); err != nil {
				t.Fatal(err)
			}
			if words, err := readAdmission(ctx, access, 5*time.Second); err != nil || len(words) != 2 {
				t.Fatalf("read %x, %v, want the matching reply", words, err)
			}
		})
	}
}

// A caller whose deadline ends the wait early gets that deadline. The matching
// reply could still have come within the time of the read.
func TestTCPReadKeepsTheDeadlineOfItsCaller(t *testing.T) {
	peer := startAdmissionPeer(t, map[byte][]uint16{1: inverterImage(t, "synthetic-a", 2500)})
	peer.set(1, fromUnitTwo)
	access, _ := openAdmissionAccess(t, peer)
	ctx, cancel := context.WithTimeout(managedStepContext(t), 500*time.Millisecond)
	defer cancel()
	_, err := readAdmission(ctx, access, 20*time.Second)
	var conflict *unitConflictError
	if errors.As(err, &conflict) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("read ended with %v, want the deadline of the caller", err)
	}
	if stated := withoutEndpoint(ctx, err); !errors.Is(stated, context.DeadlineExceeded) || strings.Contains(stated.Error(), causeUnitTwo) {
		t.Fatalf("register read states %v, want the deadline of the caller", stated)
	}
}

// The wait for the pacing of the connection counts against the time of a
// register read, so the read still ends inside it and names the conflict.
func TestReadConnectedNamesAConflictAfterThePacing(t *testing.T) {
	peer := startAdmissionPeer(t, map[byte][]uint16{1: inverterImage(t, "synthetic-a", 2500)})
	peer.set(1, fromUnitTwo)
	access, resolved := openAdmissionAccess(t, peer)
	access.pacing = &tcpPacing{Settle: 800 * time.Millisecond}
	access.dialedAt = time.Now()
	request, err := modbus.NewReadRegistersRequest(modbus.FunctionReadHoldingRegisters, sunSpecBase, 2)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(managedStepContext(t), 2*time.Second)
	defer cancel()
	_, err = access.readConnected(ctx, 1, request, resolved.tcp.DialTimeout)
	var conflict *unitConflictError
	if !errors.As(err, &conflict) || ctx.Err() != nil {
		t.Fatalf("read ended with %v, want the conflict inside the time of the call", err)
	}
}
