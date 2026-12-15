package driver

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"math"
	goruntime "runtime"
	"strings"
	"time"

	"encoding/json"
	modbus "github.com/Project-Helianthus/helianthus-modbus"
	modbusreg "github.com/Project-Helianthus/helianthus-modbusreg"
	"github.com/Project-Helianthus/helianthus-modbusreg/internal/sunspecfixture"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/life"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	"testing"

	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func sunSpecRTUTestConfig(path string) semdriver.Config {
	transport, _ := json.Marshal(map[string]any{
		"serial_path": path, "baud": 19200, "parity": "none", "stop_bits": 1,
		"response_timeout": 300000000, "max_response_delay": 200000000, "max_quiescence": 250000000,
	})
	return semdriver.Config{
		Instance: "solar-east", Enabled: true, Transport: transport,
		Options: json.RawMessage(`{"sunspec_rtu":{"unit_id":7,"pv":{"system":"solar-array",
			"freshness":{"policy_id":"test.pv","version":"1.0.0","fresh_for_ns":"60000000000",
			"retain_for_ns":"120000000000","max_wall_uncertainty_ns":"0"}}}}`),
	}
}

func TestManagedSunSpecRTUPlan(t *testing.T) {
	factory := new(Factory)
	config := sunSpecRTUTestConfig("/dev/synthetic-sunspec")
	plans, err := factory.Plan(config)
	if err != nil {
		t.Fatal(err)
	}
	want := semdriver.TransportClaim{Provider: "helianthus-modbus", ConfigKey: "/dev/synthetic-sunspec", AccessDomain: "serial", Share: semdriver.ShareExclusive}
	if len(plans) != 1 || len(plans[0].Transports) != 1 || plans[0].Transports[0] != want {
		t.Fatalf("plan = %+v, want exclusive serial claim %+v", plans, want)
	}
	if _, err := factory.Construct(context.Background(), plans[0]); err != nil {
		t.Fatal(err)
	}
}

func TestManagedSunSpecRTURefusesInvalidPlans(t *testing.T) {
	base := sunSpecRTUTestConfig("/dev/synthetic-sunspec")
	for _, tc := range []struct {
		name, from, to string
		transport      bool
	}{
		{name: "missing unit", from: `"unit_id":7,`},
		{name: "broadcast", from: `"unit_id":7`, to: `"unit_id":0`},
		{name: "reserved", from: `"unit_id":7`, to: `"unit_id":248`},
		{name: "missing PV slot", from: `"system":"solar-array",`},
		{name: "missing freshness period", from: `"fresh_for_ns":"60000000000",`},
		{name: "TCP selection", from: `{"sunspec_rtu":`, to: `{"family":"sunspec","sunspec_rtu":`},
		{name: "Growatt BMS selection", from: `{"sunspec_rtu":`, to: `{"growatt_bms_rs485":{},"sunspec_rtu":`},
		{name: "Growatt protocol II selection", from: `{"sunspec_rtu":`, to: `{"protocol_ii":{},"sunspec_rtu":`},
		{name: "legacy Wall Connector selection", from: `{"sunspec_rtu":`, to: `{"legacy_wall_connector":{},"sunspec_rtu":`},
		{name: "Gen3 selection", from: `{"sunspec_rtu":`, to: `{"tesla_gen3_hsc":{},"sunspec_rtu":`},
		{name: "meter selection", from: `"unit_id":7`, to: `"unit_id":7,"meter":{}`},
		{name: "storage selection", from: `"unit_id":7`, to: `"unit_id":7,"storage":{}`},
		{name: "negative cycle", from: `"unit_id":7`, to: `"unit_id":7,"pacing":{"cycle":-1}`},
		{name: "unsupported baud", from: `"baud":19200`, to: `"baud":600`, transport: true},
		{name: "invalid timing", from: `"max_quiescence":250000000`, to: `"max_quiescence":100000000`, transport: true},
		{name: "invalid parity", from: `"parity":"none"`, to: `"parity":"mark"`, transport: true},
		{name: "missing serial path", from: `"serial_path":"/dev/synthetic-sunspec",`, transport: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base
			input := &cfg.Options
			if tc.transport {
				input = &cfg.Transport
			}
			edited := strings.Replace(string(*input), tc.from, tc.to, 1)
			if edited == string(*input) {
				t.Fatal("configuration mutation made no change")
			}
			*input = json.RawMessage(edited)
			if _, err := (*new(Factory)).Plan(cfg); err == nil {
				t.Fatal("invalid configuration was accepted")
			}
		})
	}
}

func TestManagedSunSpecRTUUnsupportedPlatform(t *testing.T) {
	if goruntime.GOOS == "linux" {
		t.Skip("the non-Linux transport stub is unavailable on Linux")
	}
	running := constructSunSpecRTU(t, sunSpecRTUTestConfig("/dev/synthetic-sunspec"))
	session := newSunSpecRTUTestSession("1")
	err := running.Start(context.Background(), session)
	if err == nil || err.Error() != "rtu serial is supported only on linux" || len(session.batches) != 0 {
		t.Fatalf("unsupported startup = %v, batches = %d", err, len(session.batches))
	}
}

func TestManagedSunSpecRTUEvidence(t *testing.T) {
	want := modbus.RTUReadAdmissionRequest{
		Endpoint: "solar-east", Generation: 2, UnitID: 7, Function: modbus.FunctionReadHoldingRegisters, Offset: 40000, Quantity: 2,
	}
	base := modbus.RTUReadEvidence{
		Endpoint: want.Endpoint, Generation: want.Generation, UnitID: want.UnitID, Function: want.Function, Offset: want.Offset, Quantity: want.Quantity,
		RequestID: 11, RequestADU: sunSpecRTURequest(want.Offset, want.Quantity), ResponseADU: sunSpecRTUResponse(7, []uint16{0x5375, 0x6e53}),
		Words: []uint16{0x5375, 0x6e53}, ReceiptWall: time.Now(), ClockEpoch: "test-clock", SentAt: time.Second, ReceivedAt: 2 * time.Second,
		Current: true, IntegrityValid: true, TerminalOutcome: "success",
	}
	view, err := sunSpecRTUView(want, base, 3)
	if err != nil {
		t.Fatal(err)
	}
	got := view.Record()
	if got.Transport != modbusreg.TransportRTU || got.ConnectionID != 0 || got.LogicalViewID != 11 || got.WireResponseID != 11 ||
		got.PhysicalRequestID != 11 || got.Endpoint != "solar-east" || got.TransportGeneration != 2 || got.UnitID != 7 ||
		got.RequestedFunction != modbus.FunctionReadHoldingRegisters || got.ReceivedFunction != modbus.FunctionReadHoldingRegisters ||
		got.PhysicalOffset != 40000 || got.LogicalOffset != 40000 || got.PhysicalWordCount != 2 || got.LogicalWordCount != 2 ||
		got.SliceWordCount != 2 || got.SliceOffset != 0 || got.PollGeneration != 3 || got.DeadlineIdentity != 3 ||
		!bytes.Equal(got.WireResponseBytes, base.ResponseADU) {
		t.Fatalf("RTU view = %+v", got)
	}
	for name, mutate := range map[string]func(*modbus.RTUReadEvidence){
		"endpoint":          func(e *modbus.RTUReadEvidence) { e.Endpoint = "other" },
		"generation":        func(e *modbus.RTUReadEvidence) { e.Generation++ },
		"unit":              func(e *modbus.RTUReadEvidence) { e.UnitID++ },
		"function":          func(e *modbus.RTUReadEvidence) { e.Function = modbus.FunctionReadInputRegisters },
		"offset":            func(e *modbus.RTUReadEvidence) { e.Offset++ },
		"quantity":          func(e *modbus.RTUReadEvidence) { e.Quantity++ },
		"request ID":        func(e *modbus.RTUReadEvidence) { e.RequestID = 0 },
		"retired":           func(e *modbus.RTUReadEvidence) { e.Current = false },
		"integrity":         func(e *modbus.RTUReadEvidence) { e.IntegrityValid = false },
		"outcome":           func(e *modbus.RTUReadEvidence) { e.TerminalOutcome = "exception" },
		"clock":             func(e *modbus.RTUReadEvidence) { e.ClockEpoch = "" },
		"wall receipt":      func(e *modbus.RTUReadEvidence) { e.ReceiptWall = time.Time{} },
		"monotonic receipt": func(e *modbus.RTUReadEvidence) { e.ReceivedAt = e.SentAt - 1 },
		"request ADU":       func(e *modbus.RTUReadEvidence) { e.RequestADU = nil },
		"response ADU":      func(e *modbus.RTUReadEvidence) { e.ResponseADU = nil },
		"words":             func(e *modbus.RTUReadEvidence) { e.Words = e.Words[:1] },
	} {
		t.Run(name, func(t *testing.T) {
			changed := base
			mutate(&changed)
			if _, err := sunSpecRTUView(want, changed, 3); err == nil {
				t.Fatal("contradictory exchange was admitted")
			}
		})
	}
}

func TestManagedSunSpecRTUReadAdmission(t *testing.T) {
	i := constructSunSpecRTU(t, sunSpecRTUTestConfig("/dev/synthetic-sunspec"))
	want := modbus.RTUReadAdmissionRequest{
		Endpoint: "solar-east", Generation: 2, UnitID: 7, Function: modbus.FunctionReadHoldingRegisters, Offset: 40000, Quantity: 2,
	}
	if i.AdmitRTURead(want) {
		t.Fatal("unplanned read was admitted")
	}
	i.pending.Store(&want)
	if !i.AdmitRTURead(want) {
		t.Fatal("planned read was refused")
	}
	for name, mutate := range map[string]func(*modbus.RTUReadAdmissionRequest){
		"endpoint":   func(r *modbus.RTUReadAdmissionRequest) { r.Endpoint = "other" },
		"generation": func(r *modbus.RTUReadAdmissionRequest) { r.Generation++ },
		"unit":       func(r *modbus.RTUReadAdmissionRequest) { r.UnitID++ },
		"function":   func(r *modbus.RTUReadAdmissionRequest) { r.Function = modbus.FunctionReadInputRegisters },
		"offset":     func(r *modbus.RTUReadAdmissionRequest) { r.Offset++ },
		"quantity":   func(r *modbus.RTUReadAdmissionRequest) { r.Quantity++ },
	} {
		t.Run(name, func(t *testing.T) {
			actual := want
			mutate(&actual)
			if i.AdmitRTURead(actual) {
				t.Fatal("unplanned candidate was admitted")
			}
		})
	}
	i.FenceWithdrawal()
	if i.AdmitRTURead(want) {
		t.Fatal("fenced read was admitted")
	}
}

type sunSpecRTUTestSession struct {
	recordingTCPTestSession
	generation semreg.Uint64
}

func newSunSpecRTUTestSession(generation semreg.Uint64) *sunSpecRTUTestSession {
	return &sunSpecRTUTestSession{
		recordingTCPTestSession: recordingTCPTestSession{
			growattTestSession: growattTestSession{instance: "solar-east", members: map[string]semdriver.NativeReader{}},
			methods:            map[semdriver.MemberID]semdriver.NativeMethod{}, executors: map[string]semdriver.Executor{},
		},
		generation: generation,
	}
}

func (s *sunSpecRTUTestSession) Prepare(mutate func(*semreg.PublicationBatch)) (semreg.PublicationBatch, error) {
	return s.growattTestSession.Prepare(func(batch *semreg.PublicationBatch) {
		batch.SourceID = "source:solar-east"
		batch.SourceEpochID = semreg.SourceEpochID("epoch:solar-east:" + string(s.generation))
		batch.DriverGeneration = s.generation
		if mutate != nil {
			mutate(batch)
		}
	})
}

func constructSunSpecRTU(t *testing.T, cfg semdriver.Config) *sunSpecRTUInstance {
	t.Helper()
	factory := new(Factory)
	plans, err := factory.Plan(cfg)
	if err != nil {
		t.Fatal(err)
	}
	instance, err := factory.Construct(context.Background(), plans[0])
	if err != nil {
		t.Fatal(err)
	}
	i := instance.(*sunSpecRTUInstance)
	t.Cleanup(func() { i.Stop(context.Background()) })
	return i
}

func sunSpecRTUImage(t *testing.T, model uint16, power float32, tracker bool) []uint16 {
	t.Helper()
	registry := sunspecfixture.Registry(t)
	common := sunspecfixture.CommonWords(t, registry, "Fronius", "Symo", "synthetic-next")
	values := map[string][]uint16{"W": {uint16(math.Round(float64(power) * 10))}, "W_SF": {0xffff}, "TmpCab": {0x8000}}
	if model == 113 {
		values = map[string][]uint16{"W": sunspecfixture.Float32Words(power), "TmpCab": {0x7fc0, 0}}
	}
	image := append([]uint16{0x5375, 0x6e53}, common...)
	image = append(image, sunspecfixture.InverterWords(t, registry, model, values)...)
	if tracker {
		image = append(image, 64999, 1, 0xa215)
		model160 := make([]uint16, 50)
		model160[0], model160[1], model160[8] = 160, 48, 2
		model160[10], model160[21], model160[30], model160[41] = 1, 42, 2, 84
		copy(model160[11:19], sunspecfixture.StringWords("MPPT 1", 8))
		copy(model160[31:39], sunspecfixture.StringWords("MPPT 2", 8))
		image = append(image, model160...)
	}
	return append(image, 0xffff, 0)
}

func sunSpecRTUCRC(frame []byte) []byte {
	crc := uint16(0xffff)
	for _, b := range frame {
		crc ^= uint16(b)
		for range 8 {
			if crc&1 == 1 {
				crc = (crc >> 1) ^ 0xa001
			} else {
				crc >>= 1
			}
		}
	}
	return binary.LittleEndian.AppendUint16(frame, crc)
}

func sunSpecRTURequest(offset, words uint16) []byte {
	frame := binary.BigEndian.AppendUint16([]byte{7, 3}, offset)
	return sunSpecRTUCRC(binary.BigEndian.AppendUint16(frame, words))
}

func sunSpecRTUResponse(unit byte, words []uint16) []byte {
	frame := []byte{unit, 3, byte(2 * len(words))}
	for _, word := range words {
		frame = binary.BigEndian.AppendUint16(frame, word)
	}
	return sunSpecRTUCRC(frame)
}

type sunSpecRTUTestEndpoint struct {
	admission  modbus.RTUReadAdmission
	image      []uint16
	requestID  uint64
	generation uint64
	failAt     uint16
	mixedAt    uint16
	block      chan struct{}
	blockAfter uint64
	closed     bool
}

func (e *sunSpecRTUTestEndpoint) Read(ctx context.Context, unit byte, request modbus.ReadRegistersRequest) (modbus.ReadRegistersResponse, modbus.RTUReadEvidence, error) {
	offset, quantity := request.Offset(), request.Quantity()
	candidate := modbus.RTUReadAdmissionRequest{Endpoint: "solar-east", Generation: e.generation, UnitID: unit, Function: request.Function(), Offset: offset, Quantity: quantity}
	if !e.admission.AdmitRTURead(candidate) {
		return modbus.ReadRegistersResponse{}, modbus.RTUReadEvidence{}, errors.New("fixture endpoint rejected the read")
	}
	if e.block != nil && e.requestID >= e.blockAfter {
		close(e.block)
		<-ctx.Done()
		return modbus.ReadRegistersResponse{}, modbus.RTUReadEvidence{}, ctx.Err()
	}
	e.requestID++
	receipt := modbus.RTUReadEvidence{
		Endpoint: candidate.Endpoint, Generation: candidate.Generation, UnitID: unit, Function: request.Function(),
		Offset: offset, Quantity: quantity, RequestID: e.requestID, RequestADU: sunSpecRTURequest(offset, quantity),
	}
	if offset == e.failAt {
		receipt.TerminalOutcome = "transport_fault"
		return modbus.ReadRegistersResponse{}, receipt, context.DeadlineExceeded
	}
	start := int(offset - 40000)
	receipt.Words = e.image[start : start+int(quantity)]
	receipt.ResponseADU = sunSpecRTUResponse(unit, receipt.Words)
	receipt.SentAt, receipt.ReceivedAt = time.Duration(e.requestID)*time.Millisecond, time.Duration(e.requestID+1)*time.Millisecond
	receipt.ReceiptWall, receipt.ClockEpoch = time.Now(), "test-clock"
	receipt.IntegrityValid, receipt.Current, receipt.TerminalOutcome = true, true, "success"
	if offset == e.mixedAt {
		receipt.Generation++
	}
	return modbus.ReadRegistersResponse{Words: receipt.Words}, receipt, nil
}

func (e *sunSpecRTUTestEndpoint) Close() error {
	e.closed = true
	return nil
}

func (e *sunSpecRTUTestEndpoint) Recover(context.Context) error {
	e.generation++
	return nil
}

func assertSunSpecRTUPower(t *testing.T, session *sunSpecRTUTestSession, want string, exponent int) semreg.FactCandidate {
	t.Helper()
	if len(session.batches) == 0 {
		t.Fatal("startup had no batches")
	}
	fact := meterUnitFact(t, session.batches[len(session.batches)-1:], "pv.ac.aggregate_active_power")
	if fact.Value.Quantity == nil || string(fact.Value.Quantity.Number.Coefficient) != want ||
		int(fact.Value.Quantity.Number.Exponent10) != exponent || fact.Value.Quantity.Unit != "unit.watt" ||
		fact.SourceEpochID == nil || *fact.SourceEpochID != semreg.SourceEpochID("epoch:solar-east:"+string(session.generation)) ||
		fact.DriverGeneration == nil || *fact.DriverGeneration != session.generation ||
		fact.FreshnessPolicy.PolicyID != "test.pv" {
		t.Fatalf("power candidate = %+v, want %s × 10^%d W for the configured source and freshness", fact, want, exponent)
	}
	if len(session.methods)+len(session.routes)+len(session.executors) != 0 {
		t.Fatal("SunSpec RTU registered a control")
	}
	return fact
}

func readSunSpecRTUEvidence(t *testing.T, session *sunSpecRTUTestSession) ([]byte, []modbus.RTUReadEvidence) {
	t.Helper()
	reader := session.members["sunspec-rtu:registers"]
	if reader == nil {
		t.Fatal("RTU receipt member was not registered")
	}
	payload, err := reader(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var record struct {
		Reads []modbus.RTUReadEvidence `json:"reads"`
	}
	if err := json.Unmarshal(payload, &record); err != nil {
		t.Fatal(err)
	}
	return payload, record.Reads
}

func TestManagedSunSpecRTULifecycle(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cfg := sunSpecRTUTestConfig("/dev/synthetic-sunspec")
	running := constructSunSpecRTU(t, cfg)
	ep := &sunSpecRTUTestEndpoint{generation: 1, image: sunSpecRTUImage(t, 103, 123.4, true)}
	running.open = func(cfg modbus.RTUProductionConfig) (sunSpecRTUEndpoint, error) {
		ep.admission = cfg.Admission
		return ep, nil
	}
	session := newSunSpecRTUTestSession("1")
	if err := running.Start(ctx, session); err != nil {
		t.Fatal(err)
	}
	first := assertSunSpecRTUPower(t, session, "1234", -1)
	prior, receipts := readSunSpecRTUEvidence(t, session)
	if len(receipts) != 10 || receipts[0].UnitID != 7 || receipts[0].Offset != 40000 || receipts[9].Offset != 40174 {
		t.Fatalf("startup exchange count/spans = %d: %+v", len(receipts), receipts)
	}
	ep.image = sunSpecRTUImage(t, 103, 234.5, false)
	ep.failAt = 40121
	if err := running.refresh(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("partial refresh = %v", err)
	}
	afterFailed, _ := readSunSpecRTUEvidence(t, session)
	if !bytes.Equal(prior, afterFailed) || len(session.batches) != 1 {
		t.Fatal("incomplete chain advanced the retained observation")
	}
	ep.failAt, ep.mixedAt = 0, 40002
	if err := running.refresh(ctx); err == nil {
		t.Fatal("mixed generations advanced the chain")
	}
	if len(session.batches) != 1 {
		t.Fatal("mixed generations supplied a new observation")
	}
	ep.mixedAt = 0
	if err := running.refresh(ctx); err != nil {
		t.Fatal(err)
	}
	second := assertSunSpecRTUPower(t, session, "2345", -1)
	_, receipts = readSunSpecRTUEvidence(t, session)
	if second.CandidateID != first.CandidateID || second.Revision == first.Revision || second.Times == first.Times || receipts[0].Generation != 2 {
		t.Fatal("recovered walk did not advance a reading of the same inverter")
	}
	for _, fact := range session.batches[0].FactUpserts {
		if fact.Key.FactID == "pv.dc.power" {
			for _, next := range session.batches[1].FactUpserts {
				if next.CandidateID == fact.CandidateID {
					t.Fatal("absent tracker received a replacement observation")
				}
			}
		}
	}
	if len(session.batches[1].FactWithdrawals) != 0 {
		t.Fatal("the absent optional model withdrew retained observations")
	}
	ep.block = make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- running.refresh(ctx) }()
	select {
	case <-ep.block:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	running.FenceWithdrawal()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("withdrawal refresh = %v", err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if report := running.Stop(ctx); !report.Confirmed || !ep.closed || len(session.batches) != 2 {
		t.Fatalf("fenced close = %+v, closed = %v, batches = %d", report, ep.closed, len(session.batches))
	}
	startNext := constructSunSpecRTU(t, cfg)
	nextEndpoint := &sunSpecRTUTestEndpoint{generation: 1, image: sunSpecRTUImage(t, 113, 12.5, false)}
	startNext.open = func(cfg modbus.RTUProductionConfig) (sunSpecRTUEndpoint, error) {
		nextEndpoint.admission = cfg.Admission
		return nextEndpoint, nil
	}
	nextSession := newSunSpecRTUTestSession("2")
	if err := startNext.Start(ctx, nextSession); err != nil {
		t.Fatal(err)
	}
	third := assertSunSpecRTUPower(t, nextSession, "125", -1)
	if *third.SourceEpochID == *second.SourceEpochID || third.Times.ReceiptMonotonic.ClockEpochID == second.Times.ReceiptMonotonic.ClockEpochID {
		t.Fatal("new instance generation inherited the retired epoch")
	}
}

type sunSpecRTUHostFactory struct {
	*Factory
	endpoint *sunSpecRTUTestEndpoint
	started  chan startObservation
}

func (f sunSpecRTUHostFactory) Construct(ctx context.Context, plan semdriver.InstancePlan) (semdriver.Instance, error) {
	instance, err := f.Factory.Construct(ctx, plan)
	if err != nil {
		return nil, err
	}
	rtu := instance.(*sunSpecRTUInstance)
	rtu.open = func(cfg modbus.RTUProductionConfig) (sunSpecRTUEndpoint, error) {
		f.endpoint.admission = cfg.Admission
		return f.endpoint, nil
	}
	return inspectedInstance{Instance: instance, started: f.started}, nil
}

func TestManagedSunSpecRTUHostPublication(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cfg := sunSpecRTUTestConfig("/dev/synthetic-sunspec")
	ep := &sunSpecRTUTestEndpoint{generation: 1, image: sunSpecRTUImage(t, 103, 123.4, true)}
	started := make(chan startObservation, 1)
	host, err := runtime.OpenHost(ctx, life.Installation{
		Key: "installation.test", Bridge: "bridge.test", StateDir: t.TempDir(),
		Instances: []life.InstanceConfig{{Driver: modbusKind, Instance: "solar-east", Enabled: true, Config: cfg}},
	}, managedHostOptions(ctx, 32), sunSpecRTUHostFactory{Factory: new(Factory), endpoint: ep, started: started})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := host.Close(ctx); err != nil {
			t.Error(err)
		}
	}()
	if err := host.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := host.WaitInitial(ctx); err != nil {
		t.Fatal(err)
	}
	var start startObservation
	select {
	case start = <-started:
		if start.err != nil {
			t.Fatal(start.err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	capture := func() (semreg.FactCandidate, map[semreg.CandidateID]semreg.FactCandidate) {
		t.Helper()
		cut, err := start.session.SemanticInput().Capture(ctx, semdriver.Filter{})
		if err != nil {
			t.Fatal(err)
		}
		var power semreg.FactCandidate
		trackers := map[semreg.CandidateID]semreg.FactCandidate{}
		for _, snapshot := range cut.Snapshots {
			for _, fact := range snapshot.Facts {
				for _, c := range fact.Candidates {
					switch fact.Key.FactID {
					case "pv.ac.aggregate_active_power":
						power = c
					case "pv.dc.power":
						trackers[c.CandidateID] = c
					}
				}
			}
		}
		if power.CandidateID == "" || len(trackers) != 2 || len(cut.SettingRoutes) != 0 {
			t.Fatalf("committed PV cut: power %q, trackers %d, routes %d", power.CandidateID, len(trackers), len(cut.SettingRoutes))
		}
		return power, trackers
	}
	first, before := capture()
	ep.image = sunSpecRTUImage(t, 103, 234.5, false)
	if err := start.instance.(*sunSpecRTUInstance).refresh(ctx); err != nil {
		t.Fatal(err)
	}
	second, after := capture()
	if first.CandidateID != second.CandidateID || first.Times == second.Times ||
		second.Value.Quantity == nil || second.Value.Quantity.Number.Coefficient != "2345" {
		t.Fatalf("power did not advance on the same candidate: %+v -> %+v", first, second)
	}
	for id, tracker := range before {
		if after[id].Revision != tracker.Revision || after[id].Times != tracker.Times || after[id].FreshnessPolicy != tracker.FreshnessPolicy {
			t.Fatalf("retained tracker %s changed revision, origin receipt or freshness policy", id)
		}
	}
}

func TestManagedSunSpecRTUPacing(t *testing.T) {
	cfg := sunSpecRTUTestConfig("/dev/synthetic-sunspec")
	cfg.Options = json.RawMessage(strings.Replace(string(cfg.Options), `"unit_id":7`, `"unit_id":7,"pacing":{"cycle":20000000}`, 1))
	i := constructSunSpecRTU(t, cfg)
	ep := &sunSpecRTUTestEndpoint{
		image: sunSpecRTUImage(t, 103, 123.4, false), generation: 1, block: make(chan struct{}), blockAfter: 6,
	}
	i.open = func(cfg modbus.RTUProductionConfig) (sunSpecRTUEndpoint, error) {
		ep.admission = cfg.Admission
		return ep, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	session := newSunSpecRTUTestSession("1")
	if err := i.Start(ctx, session); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ep.block:
	case <-ctx.Done():
		t.Fatal("configured cadence did not start a refresh")
	}
	if report := i.Stop(ctx); !report.Confirmed || len(session.batches) != 1 || !ep.closed {
		t.Fatalf("stop during automatic refresh: %+v, %d batches, closed %v", report, len(session.batches), ep.closed)
	}
}

func TestManagedSunSpecRTURefusesUnidentifiedInverter(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		alter        func([]uint16) []uint16
	}{
		{"missing Common identity", "valid Common identity", func(words []uint16) []uint16 {
			clear(words[4:20])
			return words
		}},
		{"missing inverter block", "inverter monitoring data", func(words []uint16) []uint16 {
			return append(words[:69], 0xffff, 0)
		}},
		{"second Common block", "one opening Common", func(words []uint16) []uint16 {
			chain := append([]uint16(nil), words[:len(words)-2]...)
			chain = append(chain, words[2:69]...)
			return append(chain, 0xffff, 0)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			i := constructSunSpecRTU(t, sunSpecRTUTestConfig("/dev/synthetic-sunspec"))
			ep := &sunSpecRTUTestEndpoint{generation: 1, image: tc.alter(sunSpecRTUImage(t, 103, 123.4, false))}
			i.open = func(cfg modbus.RTUProductionConfig) (sunSpecRTUEndpoint, error) {
				ep.admission = cfg.Admission
				return ep, nil
			}
			session := newSunSpecRTUTestSession("1")
			if err := i.Start(context.Background(), session); err == nil || !strings.Contains(err.Error(), tc.reason) ||
				len(session.batches) != 0 || !ep.closed {
				t.Fatalf("identity startup = %v, %d batches, closed = %v", err, len(session.batches), ep.closed)
			}
		})
	}
}
