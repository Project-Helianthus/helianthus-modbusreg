package driver

import (
	"context"
	"fmt"
	"io"
	"testing"
	"time"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
)

func TestManagedTCPRecoveryUsesTheTransportReadBackoff(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	listener := mixedReplayListener(t)
	served := make(chan error, 1)
	go func() {
		old, err := listener.Accept()
		if err != nil {
			served <- err
			return
		}
		// Read one complete FC03 request before dropping the socket to
		// exercise the endpoint's recovery ownership on a transmitted read.
		header := make([]byte, 12)
		_, err = io.ReadFull(old, header)
		_ = old.Close()
		if err != nil {
			served <- err
			return
		}
		next, err := listener.Accept()
		if err != nil {
			served <- err
			return
		}
		defer func() { _ = next.Close() }()
		// Recovery must not replay the earlier request on the new socket.
		served <- serveHuaweiExchanges(next, []huaweiExchange{dongleWords(1, 200, 17)})
	}()
	resolved := resolvedTCP{tcp: tcpOperand{Endpoint: "tcp://" + listener.Addr().String(), DialTimeout: time.Second}}
	access, err := openTCPRegisterAccess(ctx, resolved, "recovery.replay")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = access.endpoint.Close() }()
	old := access.connection
	before := access.connectedAt
	if _, err := access.ReadHolding(ctx, 1, 100, 1); err == nil || !access.endpoint.Snapshot().ReconnectRequired {
		t.Fatalf("the socket failure did not leave transport recovery state: %v", err)
	}
	if err := access.reconnect(ctx, resolved.tcp.DialTimeout); err != nil {
		t.Fatal(err)
	}
	if access.connection.Generation() <= old.Generation() || access.connectedAt != before || !access.dialedAt.After(before) {
		t.Fatalf("recovery did not replace only the transport generation: %d to %d", old.Generation(), access.connection.Generation())
	}
	words, err := access.ReadHolding(ctx, 1, 200, 1)
	if err != nil || len(words) != 1 || words[0] != 17 {
		t.Fatal(fmt.Errorf("new read got %v: %w", words, err))
	}
	select {
	case err := <-served:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func TestManagedTCPRecoversAfterAnUncertainWriteWithoutResending(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	listener := mixedReplayListener(t)
	served := make(chan error, 1)
	go func() {
		old, err := listener.Accept()
		if err != nil {
			served <- err
			return
		}
		framedWrite := make([]byte, 15)
		_, err = io.ReadFull(old, framedWrite)
		_ = old.Close()
		if err != nil {
			served <- err
			return
		}
		next, err := listener.Accept()
		if err != nil {
			served <- err
			return
		}
		defer func() { _ = next.Close() }()
		served <- serveHuaweiExchanges(next, []huaweiExchange{dongleWords(1, 200, 17)})
	}()
	resolved := resolvedTCP{tcp: tcpOperand{Endpoint: "tcp://" + listener.Addr().String(), DialTimeout: time.Second}}
	access, err := openTCPRegisterAccess(ctx, resolved, "recovery.replay")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = access.endpoint.Close() }()
	_, err = access.WriteMultiple(ctx, 1, 120, []uint16{1}, func(modbus.RegisterWriteAdmissionRequest) bool { return true })
	if !modbus.IsRegisterWriteIndeterminate(err) || !access.endpoint.Snapshot().ReconnectRequired {
		t.Fatalf("no uncertain write or recovery after a lost response: %v", err)
	}
	if err := access.reconnect(ctx, resolved.tcp.DialTimeout); err != nil {
		t.Fatal(err)
	}
	if words, err := access.ReadHolding(ctx, 1, 200, 1); err != nil || len(words) != 1 || words[0] != 17 {
		t.Fatalf("new read got %v: %v", words, err)
	}
	select {
	case err := <-served:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}
