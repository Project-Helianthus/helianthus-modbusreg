package driver

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/evse/reader"
	"github.com/Project-Helianthus/helianthus-modbusreg/tesla"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// startPersistentCharger starts a managed charger of this version with the
// persistent setting on a scripted station that answers through response.
func startPersistentCharger(t *testing.T, ctx context.Context, version string,
	response func(modbus.PrivateFunctionRequest) ([]byte, bool)) (*gen3Instance, *gen3CurrentReplay, *persistentMethodSession) {
	t.Helper()
	cfg := gen3CurrentTestConfig(t)
	var opts factoryOptions
	if err := json.Unmarshal(cfg.Options, &opts); err != nil {
		t.Fatal(err)
	}
	hsc := opts.TeslaHSC
	hsc.Graph = reader.GraphConfig{}
	hsc.Charger.Version = version
	hsc.Charger.PollInterval = 30 * time.Second
	hsc.Charger.PersistentIdentityCapacity = 8
	hsc.Charger.PersistentSettingsQualified = true
	hsc.Charger.AcquisitionDeadline = managedHostTestTimeout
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
	var replay *gen3CurrentReplay
	charger.open = func(cfg modbus.RTUProductionConfig) (tesla.Gen3ReadEndpoint, error) {
		endpoint, err := openChargerCurrentReplay(cfg)
		replay = endpoint.(*gen3CurrentReplay)
		replay.response = response
		return replay, err
	}
	session := &persistentMethodSession{growattTestSession: growattTestSession{instance: "evse-east", members: map[string]semdriver.NativeReader{}}}
	if err := instance.Start(ctx, session); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { instance.Stop(context.Background()) })
	if session.method == nil {
		t.Fatal("configured method was not registered")
	}
	return charger, replay, session
}

func TestManagedChargerPublishesPersistentCurrentReadback(t *testing.T) {
	ctx := managedStepContext(t)
	script := readPersistentReplay(t)
	cases := script.Cases
	charger, replay, session := startPersistentCharger(t, ctx, "26.34.0", persistentReplayResponse(t, script.replies()))
	instance := semdriver.Instance(charger)
	active := charger.reader.Load()
	initial := waitPersistentReplayAllocation(t, ctx, active)
	if prior, ok := initial.Fact(reader.ElementConfiguredCurrent); ok {
		t.Fatalf("configured current before settings reply = %+v", prior)
	}
	native, ok := active.Feed().LastProvisional()
	if !ok || !native.Readback.HasConfiguredCurrent || native.Readback.ConfiguredCurrentAmps != 32 {
		t.Fatalf("initial native 6/28 member 2 = %+v, want 32 A", native)
	}

	deadline, _ := ctx.Deadline()
	for _, tc := range cases {
		input := persistentCurrentInput{MaxOutputCurrentAmps: &tc.Requested, OperationIdentity: tc.Identity, Deadline: deadline}
		reply := invokePersistent(t, ctx, session.method, input)
		if !reply.Native.Executed || !reply.Native.HasReturnedCurrent || reply.Native.Comparison != tc.Comparison ||
			reply.Native.ReturnedMaxOutputCurrentAmps != tc.Returned || reply.PublicationError != "" || len(reply.RequestADU) == 0 || len(reply.ResponseADUs) != 2 ||
			len(reply.ReadRequestADU) == 0 || len(reply.ReadResponseADUs) != 2 {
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

type persistentReplayScript struct {
	Read struct {
		RequestHex  string `json:"request_payload_hex"`
		TerminalHex string `json:"response_payload_hex"`
	} `json:"read"`
	Cases []persistentReplayCase `json:"cases"`
}

func (s persistentReplayScript) replies() map[string]string {
	replies := map[string]string{s.Read.RequestHex: s.Read.TerminalHex}
	for _, tc := range s.Cases {
		replies[tc.RequestHex] = tc.TerminalHex
	}
	return replies
}

func readPersistentReplay(t *testing.T) persistentReplayScript {
	t.Helper()
	raw, err := os.ReadFile("replay/testdata/gen3-persistent-setting.json")
	if err != nil {
		t.Fatal(err)
	}
	var script persistentReplayScript
	if err := json.Unmarshal(raw, &script); err != nil {
		t.Fatal(err)
	}
	if len(script.Cases) != 2 {
		t.Fatalf("want two persistent cases, got %d", len(script.Cases))
	}
	return script
}

// persistentReplayResponse answers the scripted payloads; an empty reply is a
// request that gets no answer.
func persistentReplayResponse(t *testing.T, replies map[string]string) func(modbus.PrivateFunctionRequest) ([]byte, bool) {
	t.Helper()
	read, err := tesla.BuildTeslaFC100OperationRequest(tesla.HSCFC100OperationCompatibilityV1, tesla.FC100OperationWCGetProvisional, nil)
	if err != nil {
		t.Fatal(err)
	}
	payloads := map[string][]byte{string(read.Payload()): provisionalReadbackPayload(12)}
	for request, terminal := range replies {
		decodedRequest, err := hex.DecodeString(request)
		if err != nil {
			t.Fatal(err)
		}
		decodedTerminal, err := hex.DecodeString(terminal)
		if err != nil {
			t.Fatal(err)
		}
		payloads[string(decodedRequest)] = decodedTerminal
	}
	return func(request modbus.PrivateFunctionRequest) ([]byte, bool) {
		payload, ok := payloads[string(request.Payload())]
		return bytes.Clone(payload), ok
	}
}

// A settings read that gets no usable reply sends no write and reports why.
func TestManagedChargerSendsNoWriteWithoutTheSettingsRead(t *testing.T) {
	ctx := managedStepContext(t)
	script := readPersistentReplay(t)
	replies := script.replies()
	// The reply of a station in factory state carries no settings.
	replies[script.Read.RequestHex] = "0432023200"
	var writes atomic.Uint64
	written, answer := script.Cases[0].RequestHex, persistentReplayResponse(t, replies)
	_, _, session := startPersistentCharger(t, ctx, "24.44.3", func(request modbus.PrivateFunctionRequest) ([]byte, bool) {
		if hex.EncodeToString(request.Payload()) == written {
			writes.Add(1)
		}
		return answer(request)
	})
	deadline, _ := ctx.Deadline()
	input := persistentCurrentInput{MaxOutputCurrentAmps: &script.Cases[0].Requested, OperationIdentity: "unread", Deadline: deadline}
	reply := invokePersistent(t, ctx, session.method, input)
	if !reply.Native.NoSend || reply.Native.Executed || !strings.Contains(reply.Native.Reason, "no stored settings") ||
		len(reply.RequestADU) != 0 || len(reply.ReadRequestADU) == 0 || writes.Load() != 0 {
		t.Fatalf("write without settings = %+v", reply)
	}
}

// A t28 acquired before the write and fed after its t8 does not replace the
// current of that reply.
func TestManagedChargerKeepsTheNewerSettingsReply(t *testing.T) {
	ctx := managedStepContext(t)
	script := readPersistentReplay(t)
	// On 24.44.3 the t28 and the t8 both carry the configured current.
	charger, _, session := startPersistentCharger(t, ctx, "24.44.3", persistentReplayResponse(t, script.replies()))
	active := charger.reader.Load()
	before, ok := waitPersistentReplayAllocation(t, ctx, active).Fact(reader.ElementConfiguredCurrent)
	if !ok || before.Amps != 32 {
		t.Fatalf("configured current before the write = %+v", before)
	}
	older, err := active.Acquisition().Acquire(ctx, tesla.FC100OperationWCGetProvisional)
	if err != nil || older.State != tesla.Gen3ReadEvidenceAck {
		t.Fatalf("older t28: %s, %v", older.State, err)
	}
	deadline, _ := ctx.Deadline()
	tc := script.Cases[0]
	reply := invokePersistent(t, ctx, session.method, persistentCurrentInput{MaxOutputCurrentAmps: &tc.Requested, OperationIdentity: "newer", Deadline: deadline})
	if reply.Native.Comparison != tesla.CurrentLimitMatch {
		t.Fatalf("write = %+v", reply)
	}
	if err := active.IngestPolled(ctx, older); err != nil {
		t.Fatal(err)
	}
	current, ok := active.View().Fact(reader.ElementConfiguredCurrent)
	if !ok || current.Amps != uint32(tc.Returned) {
		t.Fatalf("configured current = %+v, want %d A", current, tc.Returned)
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
