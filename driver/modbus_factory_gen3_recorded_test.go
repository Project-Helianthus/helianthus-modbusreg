package driver

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"os"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-modbusreg/tesla"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/life"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

type activeOperand struct {
	Ordinary struct {
		Body       string `json:"terminal_body_hex"`
		Operations []struct {
			Name    tesla.FC100Operation `json:"operation"`
			Request string               `json:"request_payload_hex"`
		} `json:"operations"`
	} `json:"ordinary_reads"`
	Current struct {
		Request  string `json:"t27_readback_request_payload_hex"`
		Terminal string `json:"t28_readback_terminal_payload_hex"`
	} `json:"configured_current_arm"`
}

type replayWireResult struct {
	request, terminal string
	receipt           modbus.RTUPrivateFunctionEvidence
	err               error
}
type recordingOperandEndpoint struct {
	*gen3CurrentReplay
	results chan replayWireResult
}

func (e recordingOperandEndpoint) ExchangePrivateFunction(ctx context.Context, unit byte, request modbus.PrivateFunctionRequest, policy modbus.PrivateFunctionResponsePolicy, classifier modbus.RTUPrivateFunctionResponseClassifier) ([]modbus.RTUPrivateFunctionResponseADU, modbus.RTUPrivateFunctionEvidence, error) {
	responses, receipt, err := e.gen3CurrentReplay.ExchangePrivateFunction(ctx, unit, request, policy, classifier)
	terminal := ""
	if len(receipt.ResponseADUs) == 2 {
		terminal = hex.EncodeToString(receipt.ResponseADUs[1])
	}
	select {
	case e.results <- replayWireResult{hex.EncodeToString(request.Payload()), terminal, receipt, err}:
	case <-ctx.Done():
	}
	return responses, receipt, err
}

func TestRecordedWallConnectorActiveTransport(t *testing.T) {
	data, err := os.ReadFile("replay/testdata/gen3-active.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases map[string]json.RawMessage
	if err := json.Unmarshal(data, &cases); err != nil {
		t.Fatalf("indexed cases: %v", err)
	}
	for _, name := range []string{"gen3-managed-first-incarnation", "gen3-managed-generation-replacement"} {
		t.Run(name, func(t *testing.T) {
			var source activeOperand
			if err := json.Unmarshal(cases[name], &source); err != nil {
				t.Fatal(err)
			}
			t.Run("ordinary", func(t *testing.T) {
				body, err := hex.DecodeString(source.Ordinary.Body)
				if err != nil {
					t.Fatal(err)
				}
				tags := map[tesla.FC100Operation][2]uint64{tesla.FC100OperationCommonSystemInfo: {4, 3}, tesla.FC100OperationWCGetVitals: {6, 2}, tesla.FC100OperationWCGetLifetimeStats: {6, 4}, tesla.FC100OperationWCGetSystemInfo: {6, 10}, tesla.FC100OperationWCGetLoadSharingState: {6, 12}}
				ops := make([]tesla.FC100Operation, 0, len(source.Ordinary.Operations))
				replies := make(map[string]string, len(source.Ordinary.Operations))
				requests := make([]string, 0, len(source.Ordinary.Operations))
				for _, op := range source.Ordinary.Operations {
					tag, ok := tags[op.Name]
					if !ok {
						t.Fatalf("ordinary op %s unsupported", op.Name)
					}
					inner := binary.AppendUvarint(nil, tag[1]<<3|2)
					inner = append(inner, byte(len(body)))
					inner = append(inner, body...)
					message := append([]byte{byte(len(inner) + 2), byte(tag[0]<<3 | 2), byte(len(inner))}, inner...)
					replies[op.Request] = hex.EncodeToString(message)
					ops = append(ops, op.Name)
					requests = append(requests, op.Request)
				}
				replayWallConnectorActiveOperand(t, ops, requests, replies)
			})
			t.Run("configured-current", func(t *testing.T) {
				replayWallConnectorActiveOperand(t, []tesla.FC100Operation{tesla.FC100OperationWCGetProvisional}, []string{source.Current.Request}, map[string]string{source.Current.Request: source.Current.Terminal})
			})
		})
	}
}

func replayWallConnectorActiveOperand(t *testing.T, ops []tesla.FC100Operation, requests []string, replies map[string]string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	config := gen3CurrentTestConfig(t)
	var options factoryOptions
	if err := json.Unmarshal(config.Options, &options); err != nil {
		t.Fatal(err)
	}
	hsc := options.TeslaHSC
	hsc.Charger.Operations = ops
	hsc.Charger.PollInterval = time.Hour
	for _, op := range ops {
		hsc.Charger.Windows[op] = tesla.Gen3ReadWindow{Freshness: time.Minute, Retention: time.Hour}
	}
	var err error
	config.Options, err = json.Marshal(map[string]*gen3Options{"tesla_gen3_hsc": hsc})
	if err != nil {
		t.Fatal(err)
	}
	factory := new(Factory)
	plans, err := factory.Plan(config)
	if err != nil {
		t.Fatal(err)
	}
	instance, err := factory.Construct(ctx, plans[0])
	if err != nil {
		t.Fatal(err)
	}
	results := make(chan replayWireResult, len(ops))
	instance.(*gen3Instance).open = func(cfg modbus.RTUProductionConfig) (tesla.Gen3ReadEndpoint, error) {
		base, err := openChargerCurrentReplay(cfg)
		if err != nil {
			return nil, err
		}
		ep := base.(*gen3CurrentReplay)
		ep.response = func(req modbus.PrivateFunctionRequest) ([]byte, bool) {
			value, ok := replies[hex.EncodeToString(req.Payload())]
			data, _ := hex.DecodeString(value)
			return data, ok
		}
		return recordingOperandEndpoint{ep, results}, nil
	}
	session := &growattTestSession{instance: "evse-east", members: map[string]semdriver.NativeReader{}}
	if err := instance.Start(ctx, session); err != nil {
		t.Fatal(err)
	}
	defer instance.Stop(context.Background())
	var previousReceipt uint64
	for _, request := range requests {
		select {
		case observed := <-results:
			reply := replies[request]
			if observed.request != request || observed.err != nil || !observed.receipt.IntegrityValid ||
				len(observed.terminal) < 8 || observed.terminal[4:len(observed.terminal)-4] != reply ||
				observed.receipt.ReceiptWall.IsZero() || observed.receipt.RequestID <= previousReceipt {
				t.Fatalf("expected request %s and terminal %s, observed %+v", request, reply, observed)
			}
			previousReceipt = observed.receipt.RequestID
			t.Logf("accepted request=%s terminal=%s evidence generation=%d id=%d", request, reply, observed.receipt.Generation, previousReceipt)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	if len(ops) == 1 && ops[0] == tesla.FC100OperationWCGetProvisional {
		waitChargerCurrent(t, ctx, instance.(*gen3Instance).reader.Load())
	}
}

type gen3RecordedReplacementFactory struct {
	gen3ReplayFactory
	arms    []activeOperand
	opened  *atomic.Uint32
	results chan replayWireResult
}

func (f gen3RecordedReplacementFactory) Construct(ctx context.Context, plan semdriver.InstancePlan) (semdriver.Instance, error) {
	instance, err := f.Factory.Construct(ctx, plan)
	if err != nil {
		return nil, err
	}
	charger := instance.(*gen3Instance)
	charger.open = func(cfg modbus.RTUProductionConfig) (tesla.Gen3ReadEndpoint, error) {
		ep, err := openChargerCurrentReplay(cfg)
		if err != nil {
			return nil, err
		}
		index := int(f.opened.Add(1)) - 1
		if index >= len(f.arms) {
			t := ep.Close()
			if t != nil {
				return nil, t
			}
			return nil, os.ErrInvalid
		}
		arm := f.arms[index].Current
		base := ep.(*gen3CurrentReplay)
		base.response = func(req modbus.PrivateFunctionRequest) ([]byte, bool) {
			if hex.EncodeToString(req.Payload()) != arm.Request {
				return nil, false
			}
			decoded, err := hex.DecodeString(arm.Terminal)
			return decoded, err == nil
		}
		f.endpoints <- base
		return recordingOperandEndpoint{base, f.results}, nil
	}
	return gen3ReplayInstance{gen3Instance: charger, started: f.started}, nil
}

func TestRecordedWallConnectorActiveReplacement(t *testing.T) {
	data, err := os.ReadFile("replay/testdata/gen3-active.json")
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}
	arms := make([]activeOperand, 2)
	for i, name := range []string{"gen3-managed-first-incarnation", "gen3-managed-generation-replacement"} {
		if err := json.Unmarshal(raw[name], &arms[i]); err != nil {
			t.Fatal(err)
		}
	}
	cfg := gen3CurrentTestConfig(t)
	var options factoryOptions
	if err := json.Unmarshal(cfg.Options, &options); err != nil {
		t.Fatal(err)
	}
	options.TeslaHSC.Charger.PollInterval = time.Hour
	cfg.Options, err = json.Marshal(map[string]*gen3Options{"tesla_gen3_hsc": options.TeslaHSC})
	if err != nil {
		t.Fatal(err)
	}
	base := gen3ReplayFactory{Factory: new(Factory), started: make(chan gen3ReplayStart, 2), endpoints: make(chan *gen3CurrentReplay, 2)}
	factory := gen3RecordedReplacementFactory{gen3ReplayFactory: base, arms: arms, opened: new(atomic.Uint32), results: make(chan replayWireResult, 4)}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	ref := life.Ref{Driver: modbusKind, Instance: semdriver.InstanceKey(cfg.Instance)}
	host, err := runtime.OpenHost(ctx, life.Installation{Key: "installation.test", Bridge: "bridge.test", StateDir: t.TempDir(), Instances: []life.InstanceConfig{{Driver: modbusKind, Instance: ref.Instance, Enabled: true, Config: cfg}}}, runtime.HostOptions{}, factory)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := host.Close(context.Background()); err != nil {
			t.Error(err)
		}
	}()
	if err := host.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := host.WaitInitial(ctx); err != nil {
		t.Fatal(err)
	}
	first := awaitChargerReplay(t, ctx, base)
	assertWallConnectorReplacementWire(t, ctx, factory.results, arms[0])
	before := gen3ReplayCurrentBinding(t, first.cut)
	status, err := host.Snapshot(ref)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := host.SetDesired(ctx, ref, life.MethodRestart, status.DesiredRevision); err != nil {
		t.Fatal(err)
	}
	next := awaitChargerReplay(t, ctx, base)
	assertWallConnectorReplacementWire(t, ctx, factory.results, arms[1])
	after := gen3ReplayCurrentBinding(t, next.cut)
	if !first.endpoint.closed.Load() || !first.start.instance.fenced.Load() || next.endpoint == first.endpoint {
		t.Fatal("replacement left the prior endpoint available")
	}
	if before.BindingID == after.BindingID || before.SourceEpochID == after.SourceEpochID || !slices.Equal(first.resources, next.resources) {
		t.Fatalf("unexpected current identity before=%+v after=%+v", before, after)
	}
	retired := false
	for _, snap := range next.cut.Snapshots {
		for _, source := range snap.Sources {
			retired = retired || (source.SourceID == before.SourceID && source.SourceEpochID == before.SourceEpochID && source.State == semreg.SourceRetired)
		}
		for _, binding := range snap.Bindings {
			if binding.BindingID == before.BindingID && binding.State == semreg.BindingCurrent {
				t.Fatal("replacement left the previous binding current")
			}
		}
	}
	if !retired {
		t.Fatal("replacement did not retire the previous source epoch")
	}
	t.Logf("old binding=%s epoch=%s generation=%s fenced; successor binding=%s epoch=%s generation=%s; stable resources=%d", before.BindingID, before.SourceEpochID, before.DriverGeneration, after.BindingID, after.SourceEpochID, after.DriverGeneration, len(next.resources))
}

func gen3ReplayCurrentBinding(t *testing.T, cut semdriver.SemanticCut) semreg.NativeBinding {
	t.Helper()
	for _, snapshot := range cut.Snapshots {
		current := wallConnectorReplayCurrentFacts(t, snapshot)
		if len(current) == 0 {
			continue
		}
		allocated := current["evse.limit.allocated_current"]
		configured := current["evse.limit.configured_current"]
		expiry := current["evse.limit.allocated_current_expiry"]
		checkWallConnectorReplayAmps(t, allocated, "12")
		checkWallConnectorReplayAmps(t, configured, "32")
		if expiry.Value == nil || expiry.Value.Time == nil {
			t.Fatal("missing allocation expiry")
		}
		receipt := expiry.Times.ReceivedAt
		at := *expiry.Value.Time
		if at.ClockID != receipt.ClockID || wallConnectorReplayTime(t, at)-wallConnectorReplayTime(t, receipt) != int64(600*time.Second) {
			t.Fatalf("allocation expiry %v does not preserve the 600-second readback duration after %v", at, receipt)
		}
		if allocated.BindingID == nil || configured.BindingID == nil || expiry.BindingID == nil ||
			*allocated.BindingID != *configured.BindingID || *allocated.BindingID != *expiry.BindingID {
			t.Fatal("current readback publications do not share the live endpoint binding")
		}
		for _, binding := range snapshot.Bindings {
			if binding.BindingID == *allocated.BindingID {
				return binding
			}
		}
		t.Fatal("current allocation binding is absent")
	}
	t.Fatal("current readback facts are absent")
	return semreg.NativeBinding{}
}

func wallConnectorReplayCurrentFacts(t *testing.T, snapshot semreg.Snapshot) map[semreg.DefinitionID]semreg.FactCandidate {
	t.Helper()
	current := make(map[semreg.DefinitionID]semreg.FactCandidate)
	for _, fact := range snapshot.Facts {
		switch fact.Key.FactID {
		case "evse.limit.allocated_current", "evse.limit.allocated_current_expiry", "evse.limit.configured_current":
			if len(fact.Candidates) != 1 {
				t.Fatalf("unexpected %s candidate count: %d", fact.Key.FactID, len(fact.Candidates))
			}
			current[fact.Key.FactID] = fact.Candidates[0]
		}
	}
	return current
}

func checkWallConnectorReplayAmps(t *testing.T, candidate semreg.FactCandidate, amps string) {
	t.Helper()
	if candidate.Value == nil || candidate.Value.Quantity == nil || candidate.Value.Quantity.Unit != "unit.ampere" ||
		candidate.Value.Quantity.Number != (semreg.Decimal{Coefficient: amps}) {
		t.Fatalf("expected qualified %s A readback, got %+v", amps, candidate.Value)
	}
}

func wallConnectorReplayTime(t *testing.T, point semreg.TimePoint) int64 {
	t.Helper()
	nanos, err := strconv.ParseInt(string(point.UnixNanoseconds), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	return nanos
}

func assertWallConnectorReplacementWire(t *testing.T, ctx context.Context, observations <-chan replayWireResult, arm activeOperand) {
	t.Helper()
	select {
	case got := <-observations:
		if got.err != nil || got.request != arm.Current.Request || len(got.terminal) < 8 || got.terminal[4:len(got.terminal)-4] != arm.Current.Terminal || !got.receipt.IntegrityValid {
			t.Fatalf("indexed native evidence %+v", got)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}
