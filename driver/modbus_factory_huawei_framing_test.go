package driver

import (
	"context"
	"testing"
	"time"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-modbusreg/huawei"
)

func TestManagedHuaweiUsesItsNativeTCPFraming(t *testing.T) {
	for _, family := range []string{"huawei.sdongle", "huawei.smartlogger", "huawei.emma", "sunspec", ""} {
		config := resolvedTCP{options: tcpOptions{Family: family}, tcp: tcpOperand{Endpoint: "tcp://192.0.2.9:502", DialTimeout: time.Second}}
		result, err := config.endpointConfig()
		if err != nil {
			t.Fatal(err)
		}
		tolerant := family == "huawei.sdongle" || family == "huawei.smartlogger" || family == "huawei.emma"
		if (result.Framing == modbus.TCPFramingTolerant) != tolerant {
			t.Errorf("unexpected framing %v for %q", result.Framing, family)
		}
	}
}

func TestManagedSmartLoggerRetainsAnOversizeIdentificationPage(t *testing.T) {
	listener := mixedReplayListener(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	config := resolvedTCP{options: tcpOptions{Family: "huawei.smartlogger"}, tcp: tcpOperand{Endpoint: "tcp://" + listener.Addr().String(), DialTimeout: time.Second}}
	access, err := openTCPRegisterAccess(ctx, config, "huawei.readonly")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = access.endpoint.Close() })
	peer, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = peer.Close() })
	// The frozen SmartLogger dialect uses an identification object padded
	// to 254 bytes, producing a 263-byte PDU on the native wire.
	value := make([]byte, 254)
	copy(value, "1=Smart Logger;2=V300R023C10SPC620;3=synthetic")
	reply := append([]byte{0x2b, 0x0e, 3, 3, 0xff, 0x89, 0x0d, 0x88, 0xfe}, value...)
	done := make(chan error, 1)
	go func() {
		done <- serveHuaweiExchanges(peer, []huaweiExchange{{0, []byte{0x2b, 0x0e, 3, 0x88}, reply}})
	}()
	actual, err := newHuaweiProviderSession(access).ReadDeviceIdentification(ctx, 0, huawei.IdentificationRequest{ReadDeviceIDCode: 3, ObjectID: 0x88})
	if err != nil {
		t.Fatal(err)
	}
	if len(actual.Objects) != 1 || actual.Objects[0].ObjectID != 0x88 || actual.ResponseBytes != len(reply) || actual.NextObjectID != 0x89 {
		t.Fatalf("native page lost bytes or continuation: %+v", actual)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}
