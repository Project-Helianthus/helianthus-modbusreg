package driver

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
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
			Family: "huawei.emma", Label: "east", PV: &pvOptions{System: "solar-east", Freshness: freshness},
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
	session := newHuaweiProviderSession(access)
	t.Cleanup(func() { _ = access.endpoint.Close() })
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

func TestManagedEMMAPublishesQualifiedSiteFactsFromTCP(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	freshness := semreg.FreshnessPolicy{PolicyID: "test.emma", Version: "1.0.0", FreshForNS: "10000000", RetainForNS: "20000000", MaxWallUncertaintyNS: "0"}
	options, err := json.Marshal(tcpOptions{
		Label: "emma-a", Family: "huawei.emma", Units: []uint8{3},
		PV:            &pvOptions{System: "solar-east", Freshness: freshness},
		HuaweiStorage: &huaweiStorageOptions{EMMASite: "battery-east", Freshness: freshness},
	})
	if err != nil {
		t.Fatal(err)
	}
	transport, err := json.Marshal(tcpOperand{Endpoint: "tcp://" + listener.Addr().String(), DialTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	factory := new(Factory)
	plans, err := factory.Plan(semdriver.Config{Instance: "emma-a", Enabled: true, Transport: transport, Options: options})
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
		served <- serveHuaweiExchanges(peer, emmaSiteWireReplay())
	}()
	session := &recordingTCPTestSession{
		growattTestSession: growattTestSession{instance: "emma-a", members: map[string]semdriver.NativeReader{}},
		methods:            map[semdriver.MemberID]semdriver.NativeMethod{},
	}
	if err := instance.Start(ctx, session); err != nil {
		t.Fatal(err)
	}
	if err := <-served; err != nil {
		t.Fatal(err)
	}
	assertEMMASitePublication(t, ctx, session)
	if close := instance.Stop(ctx); !close.Confirmed || close.Err != nil {
		t.Fatalf("stop: %+v", close)
	}
}

func emmaSiteWireReplay() []huaweiExchange {
	text := func(offset, quantity uint16, value string) huaweiExchange {
		payload := make([]byte, 2*int(quantity))
		copy(payload, value)
		return huaweiReadReplay(offset, payload)
	}
	self := "1=EMMA-A01;2=V100R025C00SPC102;5=0;8=HEMS"
	inventory := append([]byte{0x2b, 0x0e, 3, 3, 0, 0, 2, 0x87, 1, 1, 0x88, byte(len(self))}, self...)
	power := make([]byte, 24)
	binary.BigEndian.PutUint32(power[20:], 2500)
	replay := []huaweiExchange{
		text(30000, 15, "SmartHEMS"),
		text(30222, 20, "EMMA-A01"),
		text(30035, 15, "SmartHEMS V100R025C00SPC102"),
		{0, []byte{0x2b, 0x0e, 3, 0x87}, inventory},
		huaweiReadReplay(30306, make([]byte, 92)),
		huaweiReadReplay(30354, power),
		huaweiReadReplay(30368, []byte{0x17, 0x70}),
	}
	for _, request := range []struct{ offset, quantity uint16 }{{31639, 20}, {31661, 10}, {31671, 4}, {31679, 4}, {31687, 4}} {
		replay = append(replay, huaweiReadReplay(request.offset, make([]byte, 2*int(request.quantity))))
	}
	return replay
}

func huaweiReadReplay(offset uint16, payload []byte) huaweiExchange {
	request := []byte{3, 0, 0, 0, 0}
	binary.BigEndian.PutUint16(request[1:3], offset)
	binary.BigEndian.PutUint16(request[3:5], uint16(len(payload)/2))
	return huaweiExchange{0, request, append([]byte{3, byte(len(payload))}, payload...)}
}

func assertEMMASitePublication(t *testing.T, ctx context.Context, session *recordingTCPTestSession) {
	t.Helper()
	read := session.members["read-cycle:last-cycle"]
	if read == nil {
		t.Fatal("missing native cycle reader")
	}
	raw, err := read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var cycle huawei.ProviderCycle
	if err := json.Unmarshal(raw, &cycle); err != nil {
		t.Fatal(err)
	}
	if cycle.Outcome != huawei.ProviderCycleComplete || cycle.Gateway.State != huawei.ProviderGatewayIdentified || cycle.WireAttempts != 12 {
		t.Fatalf("unexpected retained cycle: outcome=%s gateway=%s requests=%d", cycle.Outcome, cycle.Gateway.State, cycle.WireAttempts)
	}
	facts := map[semreg.DefinitionID]semreg.FactCandidate{}
	for _, batch := range session.batches {
		for _, candidate := range batch.FactUpserts {
			facts[candidate.Key.FactID] = candidate
		}
	}
	for _, want := range []struct {
		key         semreg.DefinitionID
		coefficient string
		exponent    int
	}{{"storage.state.soc", "6", -1}, {"pv.system.active_power", "25", 2}} {
		candidate := facts[want.key]
		if candidate.Value == nil || candidate.Value.Quantity == nil {
			t.Fatalf("qualified EMMA did not publish %s", want.key)
		}
		number := candidate.Value.Quantity.Number
		if string(number.Coefficient) != want.coefficient || int(number.Exponent10) != want.exponent {
			t.Fatalf("qualified EMMA %s: got %+v", want.key, number)
		}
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
	for index, exchange := range exchanges {
		if _, err := io.ReadFull(peer, header[:]); err != nil {
			return err
		}
		length := int(binary.BigEndian.Uint16(header[4:6])) - 1
		if length != len(exchange.request) || header[6] != exchange.unit {
			return fmt.Errorf("exchange %d: unexpected request unit or length %d/%d, expected %d/%d", index, header[6], length, exchange.unit, len(exchange.request))
		}
		pdu := make([]byte, length)
		if _, err := io.ReadFull(peer, pdu); err != nil {
			return err
		}
		if !slices.Equal(pdu, exchange.request) {
			return fmt.Errorf("exchange %d: request %x, expected %x", index, pdu, exchange.request)
		}
		binary.BigEndian.PutUint16(header[4:6], uint16(1+len(exchange.response)))
		if _, err := peer.Write(append(header[:], exchange.response...)); err != nil {
			return err
		}
	}
	return nil
}
