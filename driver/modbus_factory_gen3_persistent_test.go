package driver

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"os"
	"testing"
	"time"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/evse/reader"
	"github.com/Project-Helianthus/helianthus-modbusreg/tesla"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func TestManagedChargerRejectsUnprovenPersistentQualification(t *testing.T) {
	cfg := gen3CurrentTestConfig(t)
	var opts factoryOptions
	if err := json.Unmarshal(cfg.Options, &opts); err != nil {
		t.Fatal(err)
	}
	opts.TeslaHSC.Charger.Version = "26.34.0"
	opts.TeslaHSC.Charger.PersistentSettingsQualified = true
	opts.TeslaHSC.Charger.PersistentIdentityCapacity = 3
	opts.TeslaHSC.Charger.Windows[tesla.FC100OperationWCConfigureSettings] = tesla.Gen3ReadWindow{Freshness: time.Second, Retention: 2 * time.Second}
	var err error
	cfg.Options, err = json.Marshal(opts)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := new(Factory).Plan(cfg); err == nil {
		t.Fatal("configured firmware and window enabled unproven persistent settings")
	}
}

func TestManagedChargerPublishesPersistentCurrentReadback(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	cfg := gen3CurrentTestConfig(t)
	var opts factoryOptions
	if err := json.Unmarshal(cfg.Options, &opts); err != nil {
		t.Fatal(err)
	}
	hsc := opts.TeslaHSC
	hsc.Graph = reader.GraphConfig{}
	hsc.Charger.Version = "26.34.0"
	hsc.Charger.PollInterval = 30 * time.Second
	hsc.Charger.PersistentIdentityCapacity = 3
	hsc.Charger.Windows[tesla.FC100OperationWCConfigureSettings] = tesla.Gen3ReadWindow{Freshness: time.Second, Retention: 2 * time.Second}
	var err error
	cfg.Options, err = json.Marshal(opts)
	if err != nil {
		t.Fatal(err)
	}
	factory := new(Factory)
	plans, err := factory.Plan(cfg)
	if err != nil {
		t.Fatal(err)
	}
	instance, err := factory.Construct(ctx, plans[0])
	if err != nil {
		t.Fatal(err)
	}
	charger := instance.(*gen3Instance)
	// This fixture proves composition with owner qualification enabled; the
	// production Plan rejects that qualifier until the owner establishes it.
	charger.options.Charger.PersistentSettingsQualified = true
	cases := readPersistentReplay(t)
	var replay *gen3CurrentReplay
	charger.open = func(cfg modbus.RTUProductionConfig) (tesla.Gen3ReadEndpoint, error) {
		endpoint, err := openChargerCurrentReplay(cfg)
		replay = endpoint.(*gen3CurrentReplay)
		replay.response = persistentReplayResponse(t, cases)
		return replay, err
	}
	session := &persistentMethodSession{growattTestSession: growattTestSession{instance: "evse-east", members: map[string]semdriver.NativeReader{}}}
	if err := instance.Start(ctx, session); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { instance.Stop(context.Background()) })
	active := charger.reader.Load()
	initial := waitPersistentReplayAllocation(t, ctx, active)
	if prior, ok := initial.Fact(reader.ElementConfiguredCurrent); ok {
		t.Fatalf("configured current before settings reply = %+v", prior)
	}
	native, ok := active.Feed().LastProvisional()
	if !ok || !native.Readback.HasConfiguredCurrent || native.Readback.ConfiguredCurrentAmps != 32 {
		t.Fatalf("initial native 6/28 member 2 = %+v, want 32 A", native)
	}
	if session.method == nil {
		t.Fatal("configured method was not registered")
	}

	for _, tc := range cases {
		input := persistentCurrentInput{MaxOutputCurrentAmps: &tc.Requested, OperationIdentity: tc.Identity, Deadline: time.Now().Add(700 * time.Millisecond)}
		reply := invokePersistent(t, ctx, session.method, input)
		if !reply.Native.Executed || !reply.Native.HasReturnedCurrent || reply.Native.Comparison != tc.Comparison ||
			reply.Native.ReturnedMaxOutputCurrentAmps != tc.Returned || reply.PublicationError != "" || len(reply.RequestADU) == 0 || len(reply.ResponseADUs) != 2 {
			t.Fatalf("%s result: %+v", tc.Identity, reply)
		}
		current, ok := active.View().Fact(reader.ElementConfiguredCurrent)
		if !ok || current.Amps != uint32(tc.Returned) {
			t.Fatalf("configured current = %+v, want returned %d A", current, tc.Returned)
		}
		sends := replay.requests.Load()
		duplicate := invokePersistent(t, ctx, session.method, input)
		if !duplicate.Native.Duplicate || duplicate.Native.Current || replay.requests.Load() != sends {
			t.Fatalf("historical invocation = %+v, sends = %d", duplicate, replay.requests.Load())
		}
	}
	sends := replay.requests.Load()
	amps := int32(20)
	reply := invokePersistent(t, ctx, session.method, persistentCurrentInput{MaxOutputCurrentAmps: &amps, OperationIdentity: "missing-deadline"})
	if !reply.Native.NoSend || replay.requests.Load() != sends {
		t.Fatalf("unbounded invocation = %+v, sends = %d", reply, replay.requests.Load())
	}
	instance.FenceWithdrawal()
	raw, _ := json.Marshal(persistentCurrentInput{MaxOutputCurrentAmps: &amps, OperationIdentity: "fenced", Deadline: time.Now().Add(time.Second)})
	if _, err := session.method(ctx, raw); err == nil || replay.requests.Load() != sends {
		t.Fatalf("fenced invocation = %v, sends = %d", err, replay.requests.Load())
	}
}

func waitPersistentReplayAllocation(t *testing.T, ctx context.Context, charger *reader.ChargerReader) reader.View {
	t.Helper()
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		view := charger.View()
		if allocated, ok := view.Fact(reader.ElementAllocatedCurrent); ok && allocated.Amps == 12 {
			if err := charger.PublicationError(); err != nil {
				t.Fatalf("allocated current could not publish: %v", err)
			}
			return view
		}
		select {
		case <-ctx.Done():
			t.Fatalf("no initial 12 A allocation: %+v (%v)", view, charger.PublicationError())
		case <-tick.C:
		}
	}
}

type persistentReplayCase struct {
	Identity    string                       `json:"identity"`
	Requested   int32                        `json:"requested_amps"`
	Returned    int32                        `json:"returned_amps"`
	Comparison  tesla.CurrentLimitComparison `json:"comparison"`
	RequestHex  string                       `json:"request_payload_hex"`
	TerminalHex string                       `json:"terminal_payload_hex"`
}

func readPersistentReplay(t *testing.T) []persistentReplayCase {
	t.Helper()
	raw, err := os.ReadFile("replay/testdata/gen3-persistent-setting.json")
	if err != nil {
		t.Fatal(err)
	}
	var script struct {
		Cases []persistentReplayCase `json:"cases"`
	}
	if err := json.Unmarshal(raw, &script); err != nil {
		t.Fatal(err)
	}
	if len(script.Cases) != 2 {
		t.Fatalf("want two persistent cases, got %d", len(script.Cases))
	}
	return script.Cases
}

func persistentReplayResponse(t *testing.T, cases []persistentReplayCase) func(modbus.PrivateFunctionRequest) ([]byte, bool) {
	t.Helper()
	read, err := tesla.BuildTeslaFC100OperationRequest(tesla.HSCFC100OperationCompatibilityV1, tesla.FC100OperationWCGetProvisional, nil)
	if err != nil {
		t.Fatal(err)
	}
	payloads := map[string][]byte{string(read.Payload()): provisionalReadbackPayload(12)}
	for _, tc := range cases {
		request, err := hex.DecodeString(tc.RequestHex)
		if err != nil {
			t.Fatal(err)
		}
		terminal, err := hex.DecodeString(tc.TerminalHex)
		if err != nil {
			t.Fatal(err)
		}
		payloads[string(request)] = terminal
	}
	return func(request modbus.PrivateFunctionRequest) ([]byte, bool) {
		payload, ok := payloads[string(request.Payload())]
		return bytes.Clone(payload), ok
	}
}

func invokePersistent(t *testing.T, ctx context.Context, call semdriver.NativeMethod, input persistentCurrentInput) persistentCurrentReply {
	t.Helper()
	raw, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	result, err := call(ctx, raw)
	if err != nil {
		t.Fatal(err)
	}
	var reply persistentCurrentReply
	if err := json.Unmarshal(result, &reply); err != nil {
		t.Fatal(err)
	}
	return reply
}

type persistentMethodSession struct {
	growattTestSession
	method semdriver.NativeMethod
}

func (s *persistentMethodSession) Native() semdriver.NativeRegistry { return s }
func (*persistentMethodSession) Root() semdriver.NodeRef {
	return semdriver.NodeRef{Bridge: "test-bridge", ID: "resource:evse-east"}
}
func (s *persistentMethodSession) Method(_ semdriver.NodeRef, spec semdriver.MethodSpec, fn semdriver.NativeMethod) error {
	if err := spec.Validate(); err != nil {
		return err
	}
	if spec.Local == "configure_persistent_current" {
		s.method = fn
	}
	return nil
}
