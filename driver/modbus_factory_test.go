package driver

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/storage"
	"github.com/Project-Helianthus/helianthus-modbusreg/growatt"
	"github.com/Project-Helianthus/helianthus-modbusreg/sunspec"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func TestManagedGrowattFactoryPublishesThroughSession(t *testing.T) {
	for _, unit := range []byte{1, 7} {
		t.Run(fmt.Sprintf("unit_%d", unit), func(t *testing.T) {
			testManagedGrowattFactoryPublishesThroughSession(t, unit)
		})
	}
}

func testManagedGrowattFactoryPublishesThroughSession(t *testing.T, unit byte) {
	t.Helper()
	ctx := context.Background()
	factory := new(Factory)
	config := growattTestConfig()
	config.Options = bytes.Replace(config.Options, []byte(`"unit_id":1`), []byte(fmt.Sprintf(`"unit_id":%d`, unit)), 1)
	plans, err := factory.Plan(config)
	if err != nil {
		t.Fatal(err)
	}
	instance, err := factory.Construct(ctx, plans[0])
	if err != nil {
		t.Fatal(err)
	}
	rtu := growattTestEndpoint(t)
	first := rtu.windows
	rtu.windows = append(append(rtu.windows, first...), first[:4]...)
	rtu.expectedUnit = unit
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
	observation := session.methods["observe-growatt-storage"]
	if observation == nil {
		t.Fatal("Growatt observation method was not registered")
	}
	if _, err := observation(ctx, []byte(`{"unexpected":true}`)); err == nil || rtu.reads != 7 {
		t.Fatalf("invalid observation returned %v after %d reads", err, rtu.reads)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := observation(cancelled, []byte(`{}`)); !errors.Is(err, context.Canceled) || rtu.reads != 7 {
		t.Fatalf("cancelled observation returned %v after %d reads", err, rtu.reads)
	}
	session.committed = false
	value, err := observation(ctx, []byte(`{}`))
	if err != nil || rtu.reads != 14 || !session.committed {
		t.Fatalf("explicit observation returned %s, %v after %d reads, committed=%t", value, err, rtu.reads, session.committed)
	}
	assertManagedGrowattObservation(t, value, unit, first[:4], first[4:], 11)
	for name, read := range session.members {
		if strings.Contains(name, "cell_balance_state_") {
			if _, err := read(ctx); err != nil {
				t.Fatalf("diagnostic %q unavailable before partial sample: %v", name, err)
			}
			break
		}
	}
	session.committed = false
	value, err = observation(ctx, []byte(`{}`))
	if err != nil || rtu.reads != 18 || !session.committed {
		t.Fatalf("partial observation returned %s, %v after %d reads, committed=%t", value, err, rtu.reads, session.committed)
	}
	assertManagedGrowattObservation(t, value, unit, first[:4], nil, 18)
	for name, read := range session.members {
		switch {
		case strings.Contains(name, "cell_balance_state_"), strings.Contains(name, "cell_voltage_millivolts_"):
			if _, err := read(ctx); err == nil {
				t.Fatalf("diagnostic %q served an older cycle as current", name)
			}
		case strings.Contains(name, "pack_voltage_volts"):
			if _, err := read(ctx); err != nil {
				t.Fatalf("base observation %q unavailable after partial sample: %v", name, err)
			}
		}
	}
	session.committed = false
	rtu.windows = append(rtu.windows, first[:3]...)
	if value, err := observation(ctx, []byte(`{}`)); err == nil || value != nil || session.committed || rtu.reads != 21 {
		t.Fatalf("failed base observation returned %s, %v after %d reads, committed=%t", value, err, rtu.reads, session.committed)
	}

	rtu.windows = append(rtu.windows, first...)
	rtu.missingReceiptAt = 25
	if value, err := observation(ctx, []byte(`{}`)); err == nil || value != nil || session.committed || rtu.reads != 28 {
		t.Fatalf("missing base receipt returned %s, %v after %d reads, committed=%t", value, err, rtu.reads, session.committed)
	}

	rtu.windows = append(rtu.windows, first...)
	session.commitErr = errors.New("publication refused")
	if value, err := observation(ctx, []byte(`{}`)); !errors.Is(err, session.commitErr) || value != nil || session.committed || rtu.reads != 35 {
		t.Fatalf("failed publication returned %s, %v after %d reads, committed=%t", value, err, rtu.reads, session.committed)
	}
	if rtu.writeSends != 0 {
		t.Fatalf("observation attempted %d write sends", rtu.writeSends)
	}

	instance.FenceWithdrawal()
	if _, err := observation(ctx, []byte(`{}`)); err == nil || rtu.reads != 35 {
		t.Fatalf("fenced observation returned %v after %d reads", err, rtu.reads)
	}
	if rtu.admission.AdmitRTURead(modbus.RTUReadAdmissionRequest{
		Endpoint: "battery-east", UnitID: unit, Function: modbus.FunctionReadHoldingRegisters, Offset: 1, Quantity: 7,
	}) {
		t.Fatal("fenced instance admitted a request")
	}
	if stopped := instance.Stop(ctx); !stopped.Confirmed || !rtu.closed {
		t.Fatalf("stop = %+v, closed = %t", stopped, rtu.closed)
	}
}

func assertManagedGrowattObservation(t *testing.T, value []byte, unit byte, base, diagnostic []recordedGrowattWindow, receiptRead int) {
	t.Helper()
	var members map[string]json.RawMessage
	if err := json.Unmarshal(value, &members); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"UnitID", "Profile", "Qualified", "Status", "Slices", "Receipt", "Diagnostic"} {
		if _, ok := members[name]; !ok {
			t.Errorf("missing response member %q", name)
		}
	}
	var got struct {
		UnitID     byte
		Profile    string
		Qualified  bool
		Status     growatt.BMSTypedReadOnlyStatus
		Slices     []recordedGrowattWindow
		Receipt    storage.Receipt
		Diagnostic *storage.NativeDiagnostic
	}
	if err := json.Unmarshal(value, &got); err != nil {
		t.Fatal(err)
	}
	const wantProfile = "growatt.bms.rs485.1xsxxp.v2_02.readonly.v1"
	if got.UnitID != unit || got.Profile != wantProfile || !got.Qualified {
		t.Errorf("observation identity = (%d, %q, %t), want (%d, %q, true)", got.UnitID, got.Profile, got.Qualified, unit, wantProfile)
	}
	if got.Status.SOCPercent != 75 || got.Status.PackVoltageVolts != 52 || got.Status.PackCurrentAmps != -1 {
		t.Errorf("unexpected typed base status: %+v", got.Status)
	}
	if !reflect.DeepEqual(got.Slices, base) {
		t.Errorf("native slices = %+v, want %+v", got.Slices, base)
	}
	mono := time.Duration(receiptRead) * time.Millisecond
	if got.Receipt.ObservationID != fmt.Sprintf("battery-east:1:%d", receiptRead) ||
		got.Receipt.Mono != mono || got.Receipt.ClockEpoch != "test-monotonic" ||
		!got.Receipt.Wall.Equal(time.Unix(1_800_000_000, int64(mono))) {
		t.Errorf("receipt does not match final base read %d: %+v", receiptRead, got.Receipt)
	}
	if diagnostic == nil {
		if got.Diagnostic != nil {
			t.Error("incomplete diagnostic must be null")
		}
		return
	}
	if got.Diagnostic == nil {
		t.Fatal("complete diagnostic is missing")
	}
	if got.Diagnostic.ReportedGroupWord != diagnostic[0].Words[0] || len(got.Diagnostic.Windows) != len(diagnostic) {
		t.Fatalf("unexpected diagnostic: %+v", got.Diagnostic)
	}
	for index, want := range diagnostic {
		window := got.Diagnostic.Windows[index]
		if window.Offset != want.Offset || !reflect.DeepEqual(window.Words, want.Words) {
			t.Errorf("diagnostic window %d = %+v, want %+v", index, window, want)
		}
	}
	for index, group := range got.Diagnostic.Typed.CellVoltageGroups {
		want := diagnostic[index+1]
		if group.Offset != want.Offset || !reflect.DeepEqual(group.Millivolts[:], want.Words) {
			t.Errorf("cell voltage group %d = %+v, want %+v", index, group, want)
		}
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
	admission        modbus.RTUReadAdmission
	windows          []recordedGrowattWindow
	reads            int
	writeSends       int
	expectedUnit     byte
	missingReceiptAt int
	closed           bool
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
	if req.Function() != modbus.FunctionReadHoldingRegisters {
		r.writeSends++
	}
	if r.expectedUnit != 0 && unit != r.expectedUnit {
		return modbus.ReadRegistersResponse{}, modbus.RTUReadEvidence{}, fmt.Errorf("read addressed unit %d, want %d", unit, r.expectedUnit)
	}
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
	if r.reads == r.missingReceiptAt {
		evidence = modbus.RTUReadEvidence{}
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
	commitErr   error
	allocations int
	members     map[string]semdriver.NativeReader
	methods     map[semdriver.MemberID]semdriver.NativeMethod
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
	id := semreg.ResourceID("resource:" + string(key.Kind) + ":" + key.Anchor.Slot)
	if id.Validate() == nil {
		return id, nil
	}
	digest := sha256.Sum256([]byte(id))
	return semreg.ResourceID(fmt.Sprintf("resource:%x", digest[:16])), nil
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
		DriverGeneration: "1", Sequence: "1", ExpectedSemanticRevision: "0",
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
func (s *growattTestSession) Commit(context.Context) error {
	if s.commitErr != nil {
		return s.commitErr
	}
	s.committed = true
	return nil
}
func (*growattTestSession) Node(spec semdriver.NodeSpec) (semdriver.NodeRef, error) {
	return semdriver.NodeRef{Bridge: "test-bridge", ID: semreg.ResourceID(spec.Local)}, nil
}
func (*growattTestSession) Root() semdriver.NodeRef {
	return semdriver.NodeRef{Bridge: "test-bridge", ID: "resource:growatt-a"}
}
func (s *growattTestSession) Method(_ semdriver.NodeRef, spec semdriver.MethodSpec, call semdriver.NativeMethod) error {
	if s.methods == nil {
		s.methods = make(map[semdriver.MemberID]semdriver.NativeMethod)
	}
	s.methods[spec.Local] = call
	return nil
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
	plans, err := factory.Plan(sunSpecTestConfig(transport))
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
	session := &recordingTCPTestSession{
		growattTestSession: growattTestSession{instance: "solar-east", members: map[string]semdriver.NativeReader{}},
		methods:            map[semdriver.MemberID]semdriver.NativeMethod{},
		executors:          map[string]semdriver.Executor{},
	}
	if err := instance.Start(ctx, session); err != nil {
		t.Fatal(err)
	}
	// The signature, six model header/payload pairs and end marker are shared
	// by the observers and setting owners.
	const chainRequests = 14
	if got := requests.Load(); got != chainRequests {
		t.Fatalf("startup read %d requests, want one %d-request chain", got, chainRequests)
	}
	assertSunSpecStorage(t, ctx, session, &requests)
	assertSunSpecPV(t, session)
	assertSunSpecMeter(t, session)
	invoke := session.methods["east.m123.o2.WMaxLim_Ena"]
	if invoke == nil {
		t.Fatalf("the owner method was not registered: %v", session.methods)
	}
	beforeCommand := requests.Load()
	got, err := invoke(ctx, []byte(`{"word":1}`))
	if err != nil || !bytes.Contains(got, []byte(`"readback":"match"`)) {
		t.Fatalf("registered operation: %s (%v)", got, err)
	}
	if got := requests.Load() - beforeCommand; got != chainRequests+2 {
		t.Fatalf("native command sent %d requests, want a %d-request re-verification, a write and a readback", got, chainRequests)
	}
	instance.FenceWithdrawal()
	before := requests.Load()
	if _, err := invoke(ctx, []byte(`{"word":0}`)); err == nil || requests.Load() != before {
		t.Fatalf("fenced operation changed the wire after %d requests: %v", before, err)
	}
	if report := instance.Stop(ctx); !report.Confirmed || report.Err != nil {
		t.Fatalf("stop: %+v", report)
	}
	if len(session.executors) != 0 {
		t.Fatal("stop retained a semantic setting executor")
	}
	select {
	case <-peerDone:
	case <-ctx.Done():
		t.Fatal("stop did not close the peer connection")
	}
}

func sunSpecTestConfig(transport json.RawMessage) semdriver.Config {
	return semdriver.Config{
		Instance: "solar-east", Enabled: true, Transport: transport,
		Options: json.RawMessage(`{"label":"east","family":"sunspec","units":[1],
			"meter":{"site":"site-east","grid_connections":["grid-east"],"meters":[{"position":6,"role":"grid_connection","grid_connection":"grid-east"}],"freshness":{"policy_id":"test.meter","version":"1.0.0","fresh_for_ns":"10000000","retain_for_ns":"20000000","max_wall_uncertainty_ns":"0"}},
			"pv":{"system":"solar-array","freshness":{"policy_id":"test.pv","version":"1.0.0","fresh_for_ns":"10000000","retain_for_ns":"20000000","max_wall_uncertainty_ns":"0"}},"storage":{
			"battery":"battery-east","segments":[{"position":1,"pack":"pack-east"}],
			"freshness":{"policy_id":"test.storage","version":"1.0.0","fresh_for_ns":"10000000","retain_for_ns":"20000000","max_wall_uncertainty_ns":"0"}}}`),
	}
}

type recordingTCPTestSession struct {
	growattTestSession
	methods   map[semdriver.MemberID]semdriver.NativeMethod
	batches   []semreg.PublicationBatch
	links     []semdriver.LinkClaim
	routes    []semdriver.SettingRoute
	executors map[string]semdriver.Executor
}

func assertSunSpecStorage(t *testing.T, ctx context.Context, session *recordingTCPTestSession, requests *atomic.Int32) {
	t.Helper()
	if len(session.batches) != 5 || !session.committed || session.allocations == 0 || len(session.members) == 0 {
		t.Fatalf("no scoped storage graph: committed=%t allocations=%d facts=%d members=%d", session.committed,
			session.allocations, len(session.batch.FactUpserts), len(session.members))
	}
	b := session.batches[0]
	settings := session.batches[1]
	interfaces := map[semreg.ServiceInstanceID]semreg.NativeBindingID{}
	for _, service := range b.ServiceUpserts {
		if service.Definition.ID == "storage.service.interface" {
			interfaces[service.InstanceID] = service.BindingID
		}
	}
	if len(settings.ResourceUpserts) != 0 || len(settings.BindingUpserts) != 0 || len(settings.ServiceUpserts) != 0 || len(settings.CapabilityUpserts) != 2 {
		t.Fatalf("storage settings did not reuse the published interface: %+v", settings)
	}
	for _, capability := range settings.CapabilityUpserts {
		if interfaces[capability.ServiceInstance] != capability.BindingID {
			t.Fatalf("storage setting has no published interface: %+v", capability)
		}
	}
	soc := false
	for _, candidate := range b.FactUpserts {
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
	if len(b.SourceUpserts) != 1 || b.SourceUpserts[0].ProfileID != "sunspec.endpoint" {
		t.Fatalf("storage did not use the endpoint source: %+v", b.SourceUpserts)
	}
	for _, link := range b.IdentityLinkUpserts {
		found := false
		for _, evidence := range link.Basis {
			found = found || evidence.Kind == "registry.sunspec.storage.mapping"
		}
		if !found {
			t.Fatalf("missing storage registry provenance: %+v", link.Basis)
		}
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

func assertSunSpecPV(t *testing.T, session *recordingTCPTestSession) {
	t.Helper()
	storageBatch, pvBatch := session.batches[0], session.batches[3]
	limitBatch := session.batches[4]
	if len(pvBatch.SourceUpserts) != 1 || pvBatch.SourceUpserts[0] != storageBatch.SourceUpserts[0] {
		t.Fatal("PV and storage used different endpoint source metadata")
	}
	bindings := make(map[semreg.NativeBindingID]bool, len(pvBatch.BindingUpserts))
	for _, binding := range pvBatch.BindingUpserts {
		bindings[binding.BindingID] = true
	}
	if len(limitBatch.SourceUpserts) != 1 || limitBatch.SourceUpserts[0] != pvBatch.SourceUpserts[0] ||
		len(limitBatch.ResourceUpserts) != 0 || len(limitBatch.BindingUpserts) != 0 || len(limitBatch.CapabilityUpserts) != 1 ||
		len(session.routes) != 3 || !bindings[session.routes[2].Route.BindingID] || len(session.executors) != 3 {
		t.Fatalf("PV limit did not use the published inverter binding and endpoint: %+v", limitBatch)
	}
	for _, resource := range pvBatch.ResourceUpserts {
		if err := resource.Validate(); err != nil {
			t.Fatalf("invalid allocated PV resource %s: %v", resource.ResourceID, err)
		}
	}
	for _, candidate := range pvBatch.FactUpserts {
		if candidate.BindingID == nil || !bindings[*candidate.BindingID] {
			t.Fatalf("PV candidate %s has no owner binding", candidate.Key.FactID)
		}
		if err := candidate.Validate(); err != nil {
			t.Fatalf("invalid PV candidate %s: %v", candidate.Key.FactID, err)
		}
		if candidate.Key.FactID == "pv.ac.aggregate_active_power" && candidate.Value.Quantity.Number.Coefficient == "25" && candidate.Value.Quantity.Number.Exponent10 == 2 {
			return
		}
	}
	t.Fatal("the qualified Model 103 observation did not publish 2500 W")
}

func assertSunSpecMeter(t *testing.T, session *recordingTCPTestSession) {
	t.Helper()
	batch := session.batches[2]
	if len(batch.SourceUpserts) != 1 || batch.SourceUpserts[0] != session.batches[0].SourceUpserts[0] {
		t.Fatal("meter did not use the endpoint source")
	}
	for _, resource := range batch.ResourceUpserts {
		if err := resource.Validate(); err != nil {
			t.Fatalf("invalid allocated meter resource %s: %v", resource.ResourceID, err)
		}
	}
	hasRelation := false
	for _, link := range session.links {
		hasRelation = hasRelation || link.Key.Type.ID == "infrastructure.relation.site_grid_connection"
	}
	if !hasRelation {
		t.Fatal("the configured site and grid connection relation was not staged")
	}
	for _, candidate := range batch.FactUpserts {
		if err := candidate.Validate(); err != nil {
			t.Fatalf("invalid meter candidate %s: %v", candidate.Key.FactID, err)
		}
		if candidate.Key.FactID == "infrastructure.power.pcc" && candidate.Value.Quantity.Number.Coefficient == "15" && candidate.Value.Quantity.Number.Exponent10 == 2 {
			return
		}
	}
	t.Fatal("the qualified Model 203 did not publish 1500 W grid exchange")
}

func TestSunSpecOwnersShareOneSourceAndRetainRegistryEvidence(t *testing.T) {
	base := new(growattTestSession)
	stamp, err := base.Prepare(nil)
	if err != nil {
		t.Fatal(err)
	}
	session := &endpointPublicationSession{Session: base, source: sunSpecSource(stamp, sunspec.ModelsRevisionV1), sunSpecRevision: sunspec.ModelsRevisionV1}
	for _, profile := range []semreg.DefinitionID{"sunspec.storage.monitoring", "sunspec.inverter.monitoring", "sunspec.inverter.controls"} {
		ownerEvidence := semreg.EvidenceRef{Owner: "helianthus-modbusreg", Kind: profile}
		batch, err := session.Prepare(func(b *semreg.PublicationBatch) {
			b.SourceUpserts = []semreg.SourceDescriptor{{ProfileID: profile, RegistryEvidence: ownerEvidence}}
			b.IdentityLinkUpserts = []semreg.IdentityLink{{BindingID: "binding:test"}}
		})
		if err != nil {
			t.Fatal(err)
		}
		if batch.SourceUpserts[0] != session.source || len(batch.IdentityLinkUpserts[0].Basis) != 1 || batch.IdentityLinkUpserts[0].Basis[0] != ownerEvidence {
			t.Fatalf("profile %s did not share the endpoint and retain its evidence: %+v", profile, batch)
		}
	}
}

func sunSpecStorageTestImage(t *testing.T) []uint16 {
	t.Helper()
	image := append(sunSpecTestImage()[:69], make([]uint16, 245)...)
	image[69], image[70], image[92] = 123, 24, 0xffff
	image[95], image[96] = 124, 24
	image[121], image[122] = 103, 50
	image[173], image[174] = 121, 30
	image[205], image[206], image[312] = 203, 105, 0xffff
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
		"storage.control.max_charge_power": 6000, "storage.scale.max_charge_power": 0,
	} {
		point, _, ok := registry.FixedPointLayout(key, field)
		if !ok {
			t.Fatalf("fixture field %s has no offset", field)
		}
		image[95+point.WordOffset] = word
	}
	key = sunspec.DecoderKey{ModelID: 103, ModelLength: 50, SchemaRevision: sunspec.ModelsRevisionV1}
	for field, word := range map[string]uint16{
		"inverter.ac.power.active": 2500, "inverter.ac.frequency": 5001,
		"inverter.ac.current.total": 100, "inverter.ac.voltage.phase_a": 2300,
		"inverter.ac.current.phase_a": 30, "inverter.ac.current.phase_b": 40, "inverter.ac.current.phase_c": 50,
		"inverter.ac.voltage.phase_b": 2310, "inverter.ac.voltage.phase_c": 2320,
		"inverter.operating_state": 4, "inverter.temperature.cabinet": 350,
		"inverter.scale.current": 0xffff, "inverter.scale.voltage": 0xffff,
		"inverter.scale.frequency": 0xfffe, "inverter.scale.temperature": 0xffff,
	} {
		point, _, ok := registry.FixedPointLayout(key, field)
		if !ok {
			t.Fatalf("fixture field %s has no offset", field)
		}
		image[121+point.WordOffset] = word
	}
	energy, _, ok := registry.FixedPointLayout(key, "inverter.ac.energy_lifetime")
	if !ok {
		t.Fatal("fixture energy has no offset")
	}
	copy(image[121+energy.WordOffset:], []uint16{1, 57920})
	settings := sunspec.DecoderKey{ModelID: 121, ModelLength: 30, SchemaRevision: sunspec.ModelsRevisionV1}
	maxPower, _, ok := registry.FixedPointLayout(settings, "der.settings.max_active_power")
	if !ok {
		t.Fatal("fixture maximum active power has no offset")
	}
	image[173+maxPower.WordOffset] = 8000
	meterModel := sunspec.DecoderKey{ModelID: 203, ModelLength: 105, SchemaRevision: sunspec.ModelsRevisionV1}
	for field, word := range map[string]uint16{
		"meter.ac.current.total": 330, "meter.ac.voltage.line_neutral.average": 2310,
		"meter.ac.current.phase_a": 100, "meter.ac.current.phase_b": 110, "meter.ac.current.phase_c": 120,
		"meter.ac.voltage.line_neutral.phase_a": 2300, "meter.ac.voltage.line_neutral.phase_b": 2310, "meter.ac.voltage.line_neutral.phase_c": 2320,
		"meter.ac.voltage.line_line.average": 3990, "meter.ac.voltage.line_line.ab": 3980, "meter.ac.voltage.line_line.bc": 3990, "meter.ac.voltage.line_line.ca": 4000,
		"meter.ac.frequency": 5002, "meter.ac.power.active.total": 150,
		"meter.scale.current": 0xffff, "meter.scale.voltage": 0xffff,
		"meter.scale.frequency": 0xfffe, "meter.scale.active_power": 1,
	} {
		point, _, ok := registry.FixedPointLayout(meterModel, field)
		if !ok {
			t.Fatalf("fixture field %s has no offset", field)
		}
		image[205+point.WordOffset] = word
	}
	for index, field := range []string{"meter.energy.export.total", "meter.energy.import.total"} {
		point, _, ok := registry.FixedPointLayout(meterModel, field)
		if !ok {
			t.Fatalf("fixture field %s has no offset", field)
		}
		image[206+point.WordOffset] = uint16(index + 1)
	}
	return image
}

func (s *recordingTCPTestSession) Native() semdriver.NativeRegistry { return s }
func (*recordingTCPTestSession) Root() semdriver.NodeRef {
	return semdriver.NodeRef{Bridge: "test-bridge", ID: "driver.modbusreg.solar-east"}
}
func (s *recordingTCPTestSession) Method(_ semdriver.NodeRef, spec semdriver.MethodSpec, fn semdriver.NativeMethod) error {
	s.methods[spec.Local] = fn
	return nil
}

func (s *recordingTCPTestSession) Publisher() semdriver.Publisher { return s }
func (s *recordingTCPTestSession) Begin(context.Context) (semdriver.PublicationTransaction, error) {
	return s, nil
}
func (s *recordingTCPTestSession) Stage(batch semreg.PublicationBatch) error {
	s.batches = append(s.batches, batch)
	return s.growattTestSession.Stage(batch)
}

func (s *recordingTCPTestSession) StageLink(link semdriver.LinkClaim) error {
	s.links = append(s.links, link)
	return link.Validate()
}
func (*recordingTCPTestSession) AdmitManufacturerSerial(claim semdriver.ManufacturerSerialClaim) error {
	return claim.Validate()
}

func (*recordingTCPTestSession) DeclareSource(semdriver.Source) error { return nil }
func (s *recordingTCPTestSession) DeclareSettingRoute(route semdriver.SettingRoute) error {
	s.routes = append(s.routes, route)
	return nil
}
func (s *recordingTCPTestSession) RegisterExecutor(route semdriver.SettingRoute, executor semdriver.Executor) (func(), error) {
	path := route.Owner.PathKey
	s.executors[path] = executor
	return func() { delete(s.executors, path) }, nil
}
func (s *recordingTCPTestSession) SemanticInput() semdriver.SemanticInput { return s }
func (s *recordingTCPTestSession) Capture(context.Context, semdriver.Filter) (semdriver.SemanticCut, error) {
	return semdriver.SemanticCut{
		SettingRoutes: s.routes,
		Snapshots:     []semreg.Snapshot{{AssetID: s.batch.AssetID, Capabilities: s.batch.CapabilityUpserts}},
	}, nil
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
