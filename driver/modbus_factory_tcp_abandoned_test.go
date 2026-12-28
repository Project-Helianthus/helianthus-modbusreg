package driver

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
)

// receiveSink runs its hook, once set, while the transport reports a frame.
type receiveSink struct{ hook atomic.Pointer[func()] }

func (s *receiveSink) RecordTCPTransportEvent(event modbus.TCPTransportEvent) {
	if hook := s.hook.Load(); hook != nil && event.Kind == modbus.TCPEventResponseReceive {
		(*hook)()
	}
}

// openAfterAnAbandonedRead opens a connection that still holds the record of one
// read without a reply.
func openAfterAnAbandonedRead(t *testing.T) (*admissionPeer, *tcpRegisterAccess, *receiveSink) {
	t.Helper()
	peer := startAdmissionPeer(t, map[byte][]uint16{1: inverterImage(t, "synthetic-a", 2500)})
	peer.set(1, sendFrames(func([]byte) [][]byte { return nil }))
	sink := new(receiveSink)
	access, _ := openObservedAccess(t, peer, sink, 32)
	if _, err := readAdmission(managedStepContext(t), access, 300*time.Millisecond); !isTimeout(err) {
		t.Fatalf("first read ended with %v, want a timeout", err)
	}
	return peer, access, sink
}

// A caller that gives up while the transport reports a malformed late reply gets
// its own reason. The malformed reply is that of the earlier request.
func TestTCPReadKeepsTheEndOfItsCallerBehindAMalformedEarlierReply(t *testing.T) {
	for _, tc := range []struct {
		name string
		open func(context.Context) (context.Context, context.CancelFunc)
		end  func(context.Context, context.CancelFunc)
		want error
	}{
		{"canceled", context.WithCancel, func(_ context.Context, cancel context.CancelFunc) { cancel() }, context.Canceled},
		{"deadline", func(ctx context.Context) (context.Context, context.CancelFunc) {
			return context.WithTimeout(ctx, time.Second)
		}, func(ctx context.Context, _ context.CancelFunc) { <-ctx.Done() }, context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			peer, access, sink := openAfterAnAbandonedRead(t)
			peer.set(1, sendFrames(func(correct []byte) [][]byte { return [][]byte{malformedEarlierReply(correct)} }))
			ctx, cancel := tc.open(managedStepContext(t))
			defer cancel()
			hook := func() { tc.end(ctx, cancel) }
			sink.hook.Store(&hook)
			_, err := readAdmission(ctx, access, 20*time.Second)
			sink.hook.Store(nil)
			if !errors.Is(err, tc.want) {
				t.Fatalf("read ended with %v, want %v", err, tc.want)
			}
			if _, cause, _ := exchangeFailure(err); cause == causeInvalidReply {
				t.Fatalf("%v has the cause of the earlier reply", err)
			}
			if waiting := access.endpoint.Snapshot().Resources.WaitingResponses; waiting != 0 {
				t.Fatalf("%d requests stay in flight", waiting)
			}
			peer.set(1, nil)
			if words, err := readAdmission(managedStepContext(t), access, 10*time.Second); err != nil || len(words) != 2 {
				t.Fatalf("read %x, %v, want the matching reply", words, err)
			}
		})
	}
}

// A Huawei read that ends before its reply leaves no request in flight. A reply
// of another unit to it then proves nothing about the next register read.
func TestHuaweiReadLeavesNoRequestForALaterConflict(t *testing.T) {
	const read = byte(modbus.FunctionReadHoldingRegisters)
	for _, tc := range []struct {
		name   string
		frame  func(correct []byte) []byte
		cancel bool
	}{
		{"malformed reply to an earlier request", malformedEarlierReply, false},
		{"canceled behind a dropped frame", func(correct []byte) []byte { return readdressed(correct, 9, 2, read) }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			peer, access, sink := openAfterAnAbandonedRead(t)
			peer.set(1, sendFrames(func(correct []byte) [][]byte { return [][]byte{tc.frame(correct)} }))
			request, err := modbus.NewReadRegistersRequest(modbus.FunctionReadHoldingRegisters, sunSpecBase, 2)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(managedStepContext(t))
			defer cancel()
			if tc.cancel {
				hook := func() { cancel() }
				sink.hook.Store(&hook)
			}
			_, err = newHuaweiProviderSession(access).ReadHolding(ctx, 1, request)
			sink.hook.Store(nil)
			if err == nil || errors.Is(err, context.Canceled) != tc.cancel || isTimeout(err) {
				t.Fatalf("Huawei read ended with %v", err)
			}
			if waiting := access.endpoint.Snapshot().Resources.WaitingResponses; waiting != 0 {
				t.Errorf("%d requests stay in flight after the Huawei read", waiting)
			}
			peer.set(1, sendFrames(func(correct []byte) [][]byte { return [][]byte{readdressed(correct, -1, 2, read)} }))
			_, err = readAdmission(managedStepContext(t), access, time.Second)
			var conflict *unitConflictError
			if errors.As(err, &conflict) || !isTimeout(err) {
				t.Fatalf("register read ended with %v, want a timeout", err)
			}
		})
	}
}

// The transport numbers the requests of a connection with 16 bits. Once it gives
// a completed number to a new read, it calls a delayed duplicate of the old reply
// active, and does not state the earlier use. Such a frame proves no conflict. The
// last read before that and a read on the next connection still name theirs.
func TestTCPReadIgnoresADelayedDuplicateOfAReusedTransaction(t *testing.T) {
	t.Parallel()
	peer := startAdmissionPeer(t, map[byte][]uint16{1: inverterImage(t, "synthetic-a", 2500), 2: inverterImage(t, "synthetic-b", 1800)})
	access, resolved := openAdmissionAccess(t, peer)
	request, err := modbus.NewReadRegistersRequest(modbus.FunctionReadHoldingRegisters, sunSpecBase, 2)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	var old []byte
	peer.set(2, func(correct []byte) ([][]byte, bool) {
		old = slices.Clone(correct)
		return [][]byte{correct}, false
	})
	if _, err := access.read(ctx, 2, request, 0, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	for sent := 1; sent < tcpTransactions-1; sent++ {
		if _, err := access.read(ctx, 1, request, 0, 10*time.Second); err != nil {
			t.Fatalf("read %d: %v", sent, err)
		}
	}
	peer.set(1, fromUnitTwo)
	var conflict *unitConflictError
	if _, err := readAdmission(ctx, access, 300*time.Millisecond); !errors.As(err, &conflict) || conflict.frame.TransactionID != tcpTransactions-1 {
		t.Fatalf("the last read with a new transaction ended with %v, want its conflict", err)
	}

	reused := make(chan bool, 1)
	peer.set(1, func(correct []byte) ([][]byte, bool) {
		reused <- slices.Equal(correct[:2], old[:2])
		return [][]byte{old}, false
	})
	_, err = readAdmission(ctx, access, 300*time.Millisecond)
	select {
	case same := <-reused:
		if !same {
			t.Fatal("the read did not reuse the transaction of the first one")
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("the peer got no request: %v", err)
	}
	if errors.As(err, new(*unitConflictError)) || !isTimeout(err) {
		t.Fatalf("read behind a delayed duplicate ended with %v, want a timeout", err)
	}
	peer.set(1, func(correct []byte) ([][]byte, bool) {
		return [][]byte{readdressed(correct, 0, 2, byte(modbus.FunctionReadHoldingRegisters)), correct}, false
	})
	if words, err := readAdmission(ctx, access, 10*time.Second); err != nil || len(words) != 2 {
		t.Fatalf("read %x, %v, want the matching reply", words, err)
	}

	if err := access.endpoint.CloseConnection(access.connection); err != nil {
		t.Fatal(err)
	}
	if err := access.reconnect(ctx, resolved.tcp.DialTimeout); err != nil {
		t.Fatal(err)
	}
	peer.set(1, fromUnitTwo)
	if _, err := readAdmission(ctx, access, 300*time.Millisecond); !errors.As(err, &conflict) {
		t.Fatalf("read on the next connection ended with %v, want its conflict", err)
	}
}
