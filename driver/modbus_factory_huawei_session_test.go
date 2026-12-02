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
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

type huaweiExchange struct {
	unit     byte
	request  []byte
	response []byte
}

func TestHuaweiCyclePublishesOnOneSourceWithScopedDerivedInputs(t *testing.T) {
	ctx := context.Background()
	started := time.Unix(1_800_000_000, 0)
	freshness := semreg.FreshnessPolicy{PolicyID: "test.huawei", Version: "1.0.0", FreshForNS: "10000000", RetainForNS: "20000000", MaxWallUncertaintyNS: "0"}
	instance := &huaweiInstance{
		plan:   semdriver.InstancePlan{Instance: "site-east", Transports: []semdriver.TransportClaim{{}}},
		access: &tcpRegisterAccess{connectedAt: started},
		config: resolvedTCP{options: tcpOptions{
			Family: "huawei.emma", Label: "east", PV: &sunSpecPVOptions{System: "solar-east", Freshness: freshness},
			HuaweiStorage: &huaweiStorageOptions{EMMASite: "battery-east", Freshness: freshness},
			HuaweiMeter: &huaweiMeterOptions{Site: "site-east", GridConnections: []string{"grid-east"}, Freshness: freshness,
				GridPoints: []huaweiGridPointOption{{Slot: "emma-east", GridConnection: "grid-east"}}},
		}},
	}
	session := &recordingTCPTestSession{
		growattTestSession: growattTestSession{instance: "site-east", members: map[string]semdriver.NativeReader{}},
	}
	owners, err := instance.makePublishers(session)
	if err != nil {
		t.Fatal(err)
	}
	cycle := huawei.ProviderCycle{
		ProviderID: huawei.EMMAReadOnlyProviderID, Path: huawei.ProviderPathEMMA, Cycle: 2, Generation: 1,
		StartedAt: started, CompletedAt: started.Add(time.Second), Outcome: huawei.ProviderCycleComplete,
		EMMASite: []huawei.EMMASiteGroup{{Facts: []huawei.EMMASiteFact{
			{Key: "grid_feed_in", Offset: 30332, Type: "U64", Unit: "kWh", Unsigned: 10, Availability: huawei.FactValue},
			{Key: "grid_supply", Offset: 30338, Type: "U64", Unit: "kWh", Unsigned: 20, Availability: huawei.FactValue},
			{Key: "inverter_active_power", Offset: 30364, Type: "I32", Unit: "kW", Signed: 23, Exponent: -1, Availability: huawei.FactValue},
			{Key: "battery_soc", Offset: 30368, Type: "U16", Unit: "%", Unsigned: 60, Availability: huawei.FactValue},
		}}},
		EMMASitePower: []huawei.EMMASitePowerReading{{Offset: 30358, Unit: "kW", Availability: huawei.FactValue,
			Direction: huawei.EMMASitePowerImport, Value: huawei.Decimal{Coefficient: 7, Exponent: -1}, Derived: true}},
	}
	if err := instance.publishCycle(ctx, owners, cycle, []string{"synthetic-typed-provider-cycle"}); err != nil {
		t.Fatal(err)
	}
	if len(session.batches) != 3 {
		t.Fatalf("expected storage, meter and PV batches: got %d", len(session.batches))
	}
	assertHuaweiBatches(t, session.batches)
}

func assertHuaweiBatches(t *testing.T, batches []semreg.PublicationBatch) {
	t.Helper()
	allFacts := map[semreg.DefinitionID]semreg.FactCandidate{}
	meterInputs := map[semreg.CandidateID]semreg.NativeBindingID{}
	for index, batch := range batches {
		if len(batch.SourceUpserts) != 1 || batch.SourceUpserts[0] != batches[0].SourceUpserts[0] {
			t.Fatalf("batch %d changed the endpoint source", index)
		}
		for _, candidate := range batch.FactUpserts {
			if err := candidate.Validate(); err != nil {
				t.Fatalf("invalid %s: %v", candidate.Key.FactID, err)
			}
			allFacts[candidate.Key.FactID] = candidate
			if index == 1 && candidate.BindingID != nil {
				meterInputs[candidate.CandidateID] = *candidate.BindingID
			}
		}
	}
	if allFacts["storage.state.soc"].Value == nil || allFacts["pv.system.active_power"].Value == nil {
		t.Fatal("the storage or PV owner did not publish its qualified fact")
	}
	derived := allFacts["infrastructure.power.pcc"].Derivation
	if derived == nil || len(derived.Inputs) != 2 {
		t.Fatalf("missing derived meter fact: %+v", derived)
	}
	for _, input := range derived.Inputs {
		if len(input.SourcePaths) != 1 || meterInputs[input.CandidateID] == "" || meterInputs[input.CandidateID] != input.SourcePaths[0].BindingID {
			t.Fatalf("derived input lost the staged counter identity: %+v", input)
		}
	}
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
