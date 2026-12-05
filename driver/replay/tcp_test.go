package replay

import (
	"encoding/binary"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	contract "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func replayTCP(t *testing.T, serve func(net.Conn) error) net.Listener {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		for {
			peer, err := listener.Accept()
			if err != nil {
				if errors.Is(err, net.ErrClosed) {
					err = nil
				}
				done <- err
				return
			}
			err = serve(peer)
			_ = peer.Close()
			if err != nil {
				done <- err
				return
			}
		}
	}()
	t.Cleanup(func() {
		_ = listener.Close()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(3 * time.Second):
			t.Error("loopback server did not stop")
		}
	})
	return listener
}

func tcpConfig(t *testing.T, listener net.Listener, name string, options map[string]any) contract.Config {
	t.Helper()
	return contract.Config{
		Instance: name, Enabled: true, Options: replayJSON(t, options),
		Transport: replayJSON(t, map[string]any{"endpoint": "tcp://" + listener.Addr().String(), "dial_timeout": time.Second}),
	}
}

func readTCP(peer net.Conn) ([7]byte, []byte, error) {
	var header [7]byte
	if _, err := io.ReadFull(peer, header[:]); err != nil {
		return header, nil, err
	}
	length := int(binary.BigEndian.Uint16(header[4:6]))
	if header[2] != 0 || header[3] != 0 || length < 2 {
		return header, nil, errors.New("invalid Modbus TCP header")
	}
	pdu := make([]byte, length-1)
	_, err := io.ReadFull(peer, pdu)
	return header, pdu, err
}

func replyTCP(peer net.Conn, header [7]byte, pdu []byte) error {
	binary.BigEndian.PutUint16(header[4:6], uint16(len(pdu)+1))
	_, err := peer.Write(append(header[:], pdu...))
	return err
}

func tcpPacing(cycle time.Duration) map[string]any {
	return map[string]any{"cycle": cycle, "backoff_floor": time.Second, "backoff_ceiling": 30 * time.Second}
}

func replayFreshness() map[string]any {
	return map[string]any{"policy_id": "policy:replay", "version": "1.0.0", "fresh_for_ns": "60000000000",
		"retain_for_ns": "300000000000", "max_wall_uncertainty_ns": "0"}
}
