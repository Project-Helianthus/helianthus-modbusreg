package driver

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync/atomic"
	"testing"
	"time"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-modbusreg/sunspec"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func TestManagedGrowattFactoryPublishesThroughSession(t *testing.T) {
	ctx := context.Background()
	factory := new(Factory)
	config := growattTestConfig()
	plans, err := factory.Plan(config)
	if err != nil {
		t.Fatal(err)
	}
	instance, err := factory.Construct(ctx, plans[0])
	if err != nil {
		t.Fatal(err)
	}
	rtu := growattTestEndpoint(t)
	instance.(*growattInstance).open = func(config modbus.RTUProductionConfig) (growattEndpoint, error) {
		rtu.admission = config.Admission
		if config.Serial.Path != "/dev/synthetic-rs485" || config.Serial.Baud != 9600 || config.Endpoint != "battery-east" {
			t.Fatal("configured endpoint operands changed")
		}
		return rtu, nil
	}
	session := &growattTestSession{members: map[string]semdriver.NativeReader{}}
	if err := instance.Start(ctx, session); err != nil {
		t.Fatal(err)
	}
	if !session.committed || len(session.batch.ResourceUpserts) != 5 || len(session.batch.FactUpserts) == 0 ||
		session.allocations != 5 || rtu.reads != 7 {
		t.Fatalf("commit=%t resources=%d facts=%d allocations=%d reads=%d", session.committed,
			len(session.batch.ResourceUpserts), len(session.batch.FactUpserts), session.allocations, rtu.reads)
	}
	if len(session.members) == 0 {
		t.Fatal("no retained native members")
	}
	for name, read := range session.members {
		if value, err := read(ctx); err != nil || !json.Valid(value) {
			t.Fatalf("detached read %q returned %s, %v", name, value, err)
		}
	}
	if rtu.reads != 7 {
		t.Fatalf("detached reads caused bus traffic: %d reads", rtu.reads)
	}
	instance.FenceWithdrawal()
	if rtu.admission.AdmitRTURead(modbus.RTUReadAdmissionRequest{
		Endpoint: "battery-east", UnitID: 1, Function: modbus.FunctionReadHoldingRegisters, Offset: 1, Quantity: 7,
	}) {
		t.Fatal("fenced instance admitted a request")
	}
	if stopped := instance.Stop(ctx); !stopped.Confirmed || !rtu.closed {
		t.Fatalf("stop = %+v, closed = %t", stopped, rtu.closed)
	}
}

func TestManagedGrowattRequiresScopedIdentityBeforeOpen(t *testing.T) {
	factory := new(Factory)
	plans, err := factory.Plan(growattTestConfig())
	if err != nil {
		t.Fatal(err)
	}
	instance, err := factory.Construct(context.Background(), plans[0])
	if err != nil {
		t.Fatal(err)
	}
	instance.(*growattInstance).open = func(modbus.RTUProductionConfig) (growattEndpoint, error) {
		t.Fatal("opened transport with no resource identity")
		return nil, nil
	}
	if err := instance.Start(context.Background(), nil); err == nil {
		t.Fatal("instance accepted a missing session identity")
	}
}

func growattTestConfig() semdriver.Config {
	return semdriver.Config{
		Instance: "battery-east", Enabled: true,
		Transport: json.RawMessage(`{"serial_path":"/dev/synthetic-rs485","baud":9600,"parity":"none","stop_bits":1,
			"response_timeout":1000000000,"max_response_delay":100000000,"max_quiescence":200000000}`),
		Options: json.RawMessage(`{"growatt_bms_rs485":{"unit_id":1,"battery":"battery","system":"system","freshness":{
			"policy_id":"policy:gateway-storage-native-receipt","version":"1.0.0","fresh_for_ns":"60000000000",
			"retain_for_ns":"300000000000","max_wall_uncertainty_ns":"0"}}}`),
	}
}

type recordedGrowattWindow struct {
	Offset uint16
	Words  []uint16
}

type recordedGrowattEndpoint struct {
	admission modbus.RTUReadAdmission
	windows   []recordedGrowattWindow
	reads     int
	closed    bool
}

func growattTestEndpoint(t *testing.T) *recordedGrowattEndpoint {
	t.Helper()
	raw, err := os.ReadFile("storage/testdata/growatt_rs485_direction.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Base       []recordedGrowattWindow `json:"base_template"`
		Diagnostic []recordedGrowattWindow `json:"diagnostic_replies"`
	}
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	return &recordedGrowattEndpoint{windows: append(fixture.Base, fixture.Diagnostic...)}
}

func (r *recordedGrowattEndpoint) Read(_ context.Context, unit byte, req modbus.ReadRegistersRequest) (modbus.ReadRegistersResponse, modbus.RTUReadEvidence, error) {
	admission := modbus.RTUReadAdmissionRequest{
		Endpoint: "battery-east", UnitID: unit, Function: req.Function(), Offset: req.Offset(), Quantity: req.Quantity(),
	}
	if !r.admission.AdmitRTURead(admission) || r.reads >= len(r.windows) {
		return modbus.ReadRegistersResponse{}, modbus.RTUReadEvidence{}, errors.New("unadmitted read")
	}
	window := r.windows[r.reads]
	if window.Offset != req.Offset() || len(window.Words) != int(req.Quantity()) {
		return modbus.ReadRegistersResponse{}, modbus.RTUReadEvidence{}, fmt.Errorf("unexpected request: %v", req)
	}
	r.reads++
	response := modbus.ReadRegistersResponse{
		Words:      append([]uint16(nil), window.Words...),
		Provenance: modbus.ReadProvenance{Function: req.Function(), Table: modbus.HoldingRegisters, Offset: req.Offset(), Quantity: req.Quantity()},
	}
	evidence := modbus.RTUReadEvidence{
		Endpoint: "battery-east", Generation: 1, RequestID: uint64(r.reads), ReceivedAt: time.Duration(r.reads) * time.Millisecond,
		ReceiptWall: time.Unix(1_800_000_000, int64(r.reads)*int64(time.Millisecond)), ClockEpoch: "test-monotonic",
	}
	return response, evidence, nil
}

func (r *recordedGrowattEndpoint) Close() error {
	r.closed = true
	return nil
}

type growattTestInput interface{ semdriver.SemanticInput }

type growattTestSession struct {
	semdriver.Session
	growattTestInput
	semdriver.PublicationTransaction
	semdriver.NativeRegistry
	batch       semreg.PublicationBatch
	committed   bool
	allocations int
	members     map[string]semdriver.NativeReader
	instance    semdriver.InstanceKey
}

func (s *growattTestSession) ResourceIdentity() semdriver.ResourceIdentity { return s }
func (s *growattTestSession) Scope() semdriver.ResourceScope {
	instance := s.instance
	if instance == "" {
		instance = "battery-east"
	}
	return semdriver.ResourceScope{Installation: "test", Bridge: "test-bridge", Driver: modbusKind, Instance: instance}
}
func (s *growattTestSession) Allocate(key semdriver.NodeKey) (semreg.ResourceID, error) {
	if key.Driver != modbusKind || key.Instance != s.Scope().Instance || key.Installation != "test" {
		return "", errors.New("allocation escaped its scope")
	}
	s.allocations++
	return semreg.ResourceID("resource:" + string(key.Kind) + ":" + key.Anchor.Slot), nil
}
func (s *growattTestSession) Native() semdriver.NativeRegistry       { return s }
func (s *growattTestSession) SemanticInput() semdriver.SemanticInput { return s }
func (s *growattTestSession) Publisher() semdriver.Publisher         { return s }
func (s *growattTestSession) Begin(context.Context) (semdriver.PublicationTransaction, error) {
	return s, nil
}
func (*growattTestSession) Capture(context.Context, semdriver.Filter) (semdriver.SemanticCut, error) {
	return semdriver.SemanticCut{}, nil
}
func (*growattTestSession) Prepare(mutate func(*semreg.PublicationBatch)) (semreg.PublicationBatch, error) {
	batch := semreg.PublicationBatch{
		AssetID: "asset:growatt-a", SourceID: "source:growatt-a", SourceEpochID: "epoch:growatt-a",
		DriverGeneration: "1", Sequence: "1",
		ObservedAt: semreg.TimePoint{UnixNanoseconds: "1800000000004000000", ClockID: "wall.utc", UncertaintyNS: "0"},
	}
	if mutate != nil {
		mutate(&batch)
	}
	return batch, nil
}
func (*growattTestSession) OperatorLinks([]semreg.NativeBinding) []semreg.IdentityLink { return nil }
func (*growattTestSession) StageLink(semdriver.LinkClaim) error                        { return nil }
func (*growattTestSession) Abort(context.Context) error                                { return nil }
func (s *growattTestSession) Stage(batch semreg.PublicationBatch) error                { s.batch = batch; return nil }
func (s *growattTestSession) Commit(context.Context) error                             { s.committed = true; return nil }
func (*growattTestSession) Node(spec semdriver.NodeSpec) (semdriver.NodeRef, error) {
	return semdriver.NodeRef{Bridge: "test-bridge", ID: semreg.ResourceID(spec.Local)}, nil
}
func (s *growattTestSession) ReadMember(node semdriver.NodeRef, spec semdriver.MemberSpec, reader semdriver.NativeReader) error {
	s.members[string(node.ID)+":"+string(spec.Local)] = reader
	return nil
}

func TestSunSpecAccessRetainsTypedChainAndRefusesFencedWrite(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	resolved := resolvedTCP{tcp: tcpOperand{Endpoint: "tcp://" + listener.Addr().String(), DialTimeout: time.Second}}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	access, err := openTCPRegisterAccess(ctx, resolved, "synthetic:sunspec")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = access.endpoint.Close() }()
	peer, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = peer.Close() }()
	var requests atomic.Int32
	image := sunSpecTestImage()
	go serveSunSpecRegisters(peer, image, &requests)
	snapshot, err := access.sunSpecChain(ctx, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.RawWords()) != 71 || requests.Load() == 0 {
		t.Fatalf("read returned %d words after %d requests", len(snapshot.RawWords()), requests.Load())
	}
	before := requests.Load()
	access.fenced.Store(true)
	_, err = access.WriteMultiple(ctx, 1, 40100, []uint16{1}, func(modbus.RegisterWriteAdmissionRequest) bool {
		t.Error("fenced access called the setting owner admission")
		return true
	})
	var refusal *modbus.ProtocolError
	if !errors.As(err, &refusal) || refusal.Field != "register_write_admission" || requests.Load() != before {
		t.Fatalf("refused write altered transport: requests %d, want %d, error %v", requests.Load(), before, err)
	}
}

func TestManagedSunSpecDispatchesAndFencesNativeMethods(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	image := sunSpecStorageTestImage(t)
	var requests atomic.Int32
	peerDone := make(chan struct{})
	go func() {
		defer close(peerDone)
		peer, err := listener.Accept()
		if err != nil {
			return
		}
		defer func() { _ = peer.Close() }()
		serveSunSpecRegisters(peer, image, &requests)
	}()
	factory := new(Factory)
	transport, err := json.Marshal(tcpOperand{Endpoint: "tcp://" + listener.Addr().String(), DialTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	plans, err := factory.Plan(semdriver.Config{
		Instance: "solar-east", Enabled: true, Transport: transport,
		Options: json.RawMessage(`{"label":"east","family":"sunspec","units":[1],"storage":{
			"battery":"battery-east","segments":[{"position":1,"pack":"pack-east"}],
			"freshness":{"policy_id":"test.storage","version":"1.0.0","fresh_for_ns":"10000000","retain_for_ns":"20000000","max_wall_uncertainty_ns":"0"}}}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	instance, err := factory.Construct(ctx, plans[0])
	if err != nil {
		t.Fatal(err)
	}
	defer instance.Stop(context.Background())
	session := &sunSpecTestSession{
		growattTestSession: growattTestSession{instance: "solar-east", members: map[string]semdriver.NativeReader{}},
		methods:            map[semdriver.MemberID]semdriver.NativeMethod{},
	}
	if err := instance.Start(ctx, session); err != nil {
		t.Fatal(err)
	}
	assertSunSpecStorage(t, ctx, session, &requests)
	invoke := session.methods["east.m123.o2.WMaxLim_Ena"]
	if invoke == nil {
		t.Fatalf("the owner method was not registered: %v", session.methods)
	}
	got, err := invoke(ctx, []byte(`{"word":1}`))
	if err != nil || !bytes.Contains(got, []byte(`"readback":"match"`)) {
		t.Fatalf("registered operation: %s (%v)", got, err)
	}
	instance.FenceWithdrawal()
	before := requests.Load()
	if _, err := invoke(ctx, []byte(`{"word":0}`)); err == nil || requests.Load() != before {
		t.Fatalf("fenced operation changed the wire after %d requests: %v", before, err)
	}
	if report := instance.Stop(ctx); !report.Confirmed || report.Err != nil {
		t.Fatalf("stop: %+v", report)
	}
	select {
	case <-peerDone:
	case <-ctx.Done():
		t.Fatal("stop did not close the peer connection")
	}
}

type sunSpecTestSession struct {
	growattTestSession
	methods map[semdriver.MemberID]semdriver.NativeMethod
}

func assertSunSpecStorage(t *testing.T, ctx context.Context, session *sunSpecTestSession, requests *atomic.Int32) {
	t.Helper()
	if !session.committed || session.allocations == 0 || len(session.batch.FactUpserts) == 0 || len(session.members) == 0 {
		t.Fatalf("no scoped storage graph: committed=%t allocations=%d facts=%d members=%d", session.committed,
			session.allocations, len(session.batch.FactUpserts), len(session.members))
	}
	soc := false
	for _, candidate := range session.batch.FactUpserts {
		if err := candidate.Validate(); err != nil {
			t.Fatalf("invalid storage candidate %s: %v", candidate.Key.FactID, err)
		}
		if candidate.Key.FactID == "storage.state.soc" {
			soc = true
		}
	}
	if !soc {
		t.Fatal("the qualified Model 124 observation did not publish state of charge")
	}
	before := requests.Load()
	for _, reader := range session.members {
		if data, err := reader(ctx); err != nil || !json.Valid(data) {
			t.Fatalf("retained read: %s (%v)", data, err)
		}
	}
	if requests.Load() != before {
		t.Fatalf("detached read changed the wire after %d requests", before)
	}
}

func sunSpecStorageTestImage(t *testing.T) []uint16 {
	t.Helper()
	image := append(sunSpecTestImage()[:69], make([]uint16, 54)...)
	image[69], image[70], image[92] = 123, 24, 0xffff
	image[95], image[96], image[121] = 124, 24, 0xffff
	for offset, value := range map[int]string{4: "Synthetic maker", 20: "Storage family", 44: "1.0", 52: "sanitized"} {
		for index, character := range []byte(value) {
			image[offset+index/2] |= uint16(character) << (8 * (1 - uint(index%2)))
		}
	}
	registry, err := sunspec.NewStandardSunSpecDecoderRegistry(sunspec.ModelsRevisionV1)
	if err != nil {
		t.Fatal(err)
	}
	key := sunspec.DecoderKey{ModelID: 124, ModelLength: 24, SchemaRevision: sunspec.ModelsRevisionV1}
	for field, word := range map[string]uint16{
		"storage.status.state_of_charge": 7500, "storage.scale.state_of_charge": 0xfffe,
		"storage.status.internal_battery_voltage": 5120, "storage.scale.internal_battery_voltage": 0xffff,
	} {
		point, _, ok := registry.FixedPointLayout(key, field)
		if !ok {
			t.Fatalf("fixture field %s has no offset", field)
		}
		image[95+point.WordOffset] = word
	}
	return image
}

func (s *sunSpecTestSession) Native() semdriver.NativeRegistry { return s }
func (*sunSpecTestSession) Root() semdriver.NodeRef {
	return semdriver.NodeRef{Bridge: "test-bridge", ID: "driver.modbusreg.solar-east"}
}
func (s *sunSpecTestSession) Method(_ semdriver.NodeRef, spec semdriver.MethodSpec, fn semdriver.NativeMethod) error {
	s.methods[spec.Local] = fn
	return nil
}

func sunSpecTestImage() []uint16 {
	image := make([]uint16, 71)
	copy(image[:], []uint16{0x5375, 0x6e53, 1, 65})
	image[69] = 0xffff
	return image
}

func serveSunSpecRegisters(peer net.Conn, image []uint16, requests *atomic.Int32) {
	request := make([]byte, 12)
	for {
		if _, err := io.ReadFull(peer, request); err != nil {
			return
		}
		requests.Add(1)
		addr := int(binary.BigEndian.Uint16(request[8:10])) - int(sunSpecBase)
		count := int(binary.BigEndian.Uint16(request[10:12]))
		if addr < 0 || count == 0 || addr+count > len(image) {
			return
		}
		if request[7] == byte(modbus.FunctionWriteMultipleRegisters) {
			if !ackSunSpecWrite(peer, image[addr:addr+count], request) {
				return
			}
			continue
		}
		if request[7] != byte(modbus.FunctionReadHoldingRegisters) {
			return
		}
		response := make([]byte, 9+2*count)
		copy(response[:8], request[:8])
		binary.BigEndian.PutUint16(response[4:6], uint16(3+2*count))
		response[8] = byte(count * 2)
		for index, word := range image[addr : addr+count] {
			binary.BigEndian.PutUint16(response[9+2*index:], word)
		}
		if _, err := peer.Write(response); err != nil {
			return
		}
	}
}

func ackSunSpecWrite(peer net.Conn, target []uint16, header []byte) bool {
	payload := make([]byte, 1+2*len(target))
	if _, err := io.ReadFull(peer, payload); err != nil || int(payload[0]) != len(payload)-1 {
		return false
	}
	for index := range target {
		target[index] = binary.BigEndian.Uint16(payload[1+2*index:])
	}
	binary.BigEndian.PutUint16(header[4:6], 6)
	_, err := peer.Write(header)
	return err == nil
}
