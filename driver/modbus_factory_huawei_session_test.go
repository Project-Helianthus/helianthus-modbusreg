package driver

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"slices"
	"testing"
	"time"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-modbusreg/huawei"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

type huaweiExchange struct {
	unit     byte
	request  []byte
	response []byte
}

func TestHuaweiProviderSessionRetainsPagesAndRegisterExceptions(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	config := resolvedTCP{tcp: tcpOperand{Endpoint: "tcp://" + listener.Addr().String(), DialTimeout: time.Second}}
	access, err := openTCPRegisterAccess(ctx, config, "huawei.readonly")
	if err != nil {
		t.Fatal(err)
	}
	session := &huaweiProviderSession{access: access}
	t.Cleanup(func() { _ = session.Close() })
	peer, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = peer.Close() })
	exchanges := []huaweiExchange{
		{1, []byte{0x2b, 0x0e, 3, 0}, []byte{0x2b, 0x0e, 3, 0x83, 0xff, 0x81, 1, 0x80, 1, 'X'}},
		{1, []byte{3, 0, 1, 0, 2}, []byte{3, 4, 0, 1, 0, 2}},
		{1, []byte{3, 0, 1, 0, 2}, []byte{0x83, 2}},
	}
	served := make(chan error, 1)
	go func() { served <- serveHuaweiExchanges(peer, exchanges) }()
	page, err := session.ReadDeviceIdentification(ctx, 1, huawei.IdentificationRequest{ReadDeviceIDCode: 3})
	if err != nil || !page.More || page.NextObjectID != 0x81 || page.DeclaredObjects != 1 ||
		len(page.Objects) != 1 || string(page.Objects[0].Value) != "X" {
		t.Fatalf("identification page %+v (%v)", page, err)
	}
	request, err := modbus.NewReadRegistersRequest(modbus.FunctionReadHoldingRegisters, 1, 2)
	if err != nil {
		t.Fatal(err)
	}
	response, err := session.ReadHolding(ctx, 1, request)
	if err != nil || !slices.Equal(response.Words, []uint16{1, 2}) {
		t.Fatalf("holding registers %+v (%v)", response, err)
	}
	_, err = session.ReadHolding(ctx, 1, request)
	var refusal *modbus.ProtocolError
	if !errors.As(err, &refusal) || refusal.Kind != modbus.ErrorExceptionResponse || refusal.ExceptionCode != 2 {
		t.Fatalf("native exception was lost: %v", err)
	}
	if err := <-served; err != nil {
		t.Fatal(err)
	}
}

func TestManagedSDongleRetainsARefusedQualificationWithoutPublishing(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	transport, err := json.Marshal(tcpOperand{Endpoint: "tcp://" + listener.Addr().String(), DialTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	factory := new(Factory)
	plans, err := factory.Plan(semdriver.Config{
		Instance: "dongle-a", Enabled: true, Transport: transport,
		Options: json.RawMessage(`{"label":"dongle-a","family":"huawei.sdongle","units":[1],"pv":{"freshness":{"policy_id":"test.pv","version":"1.0.0","fresh_for_ns":"10000000","retain_for_ns":"20000000","max_wall_uncertainty_ns":"0"}}}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	instance, err := factory.Construct(ctx, plans[0])
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { instance.Stop(context.Background()) })
	served := make(chan error, 1)
	go func() {
		peer, err := listener.Accept()
		if err != nil {
			served <- err
			return
		}
		defer func() { _ = peer.Close() }()
		served <- serveHuaweiExchanges(peer, []huaweiExchange{{100, []byte{3, 0x92, 0x22, 0, 3}, []byte{0x83, 2}}})
	}()
	session := &growattTestSession{instance: "dongle-a", members: map[string]semdriver.NativeReader{}}
	if err := instance.Start(ctx, session); err != nil {
		t.Fatal(err)
	}
	if err := <-served; err != nil {
		t.Fatal(err)
	}
	read := session.members["read-cycle:last-cycle"]
	if read == nil || session.committed || session.allocations != 0 {
		t.Fatal("an unqualified read did not stay diagnostic-only")
	}
	data, err := read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var cycle huawei.ProviderCycle
	if err := json.Unmarshal(data, &cycle); err != nil {
		t.Fatal(err)
	}
	if cycle.Outcome != huawei.ProviderCycleInsufficient || len(cycle.Exchanges) != 1 || cycle.Exchanges[0].ExceptionCode != 2 {
		t.Fatalf("unexpected qualification evidence %+v", cycle)
	}
	if report := instance.Stop(ctx); !report.Confirmed || report.Err != nil {
		t.Fatalf("stop: %+v", report)
	}
}

func serveHuaweiExchanges(peer net.Conn, exchanges []huaweiExchange) error {
	var header [7]byte
	for _, exchange := range exchanges {
		if _, err := io.ReadFull(peer, header[:]); err != nil {
			return err
		}
		length := int(binary.BigEndian.Uint16(header[4:6])) - 1
		if length != len(exchange.request) || header[6] != exchange.unit {
			return errors.New("unexpected request header")
		}
		pdu := make([]byte, length)
		if _, err := io.ReadFull(peer, pdu); err != nil {
			return err
		}
		if !slices.Equal(pdu, exchange.request) {
			return errors.New("unexpected request PDU")
		}
		binary.BigEndian.PutUint16(header[4:6], uint16(1+len(exchange.response)))
		if _, err := peer.Write(append(header[:], exchange.response...)); err != nil {
			return err
		}
	}
	return nil
}
