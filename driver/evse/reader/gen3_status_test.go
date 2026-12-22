package reader

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-modbusreg/tesla"
)

func retained(t *testing.T, reader *ChargerReader, slot Slot) Payload {
	t.Helper()
	payload, ok := reader.Payload(slot)
	if !ok || !payload.Present {
		t.Fatalf("no retained payload %s", slot)
	}
	return payload
}

func receiptPointer(payload Payload) *NamespaceReceipt {
	at := payload.Receipt
	return &NamespaceReceipt{ReceivedAt: at.Wall.UTC(), ClockEpoch: at.ClockEpoch, MonotonicNS: int64(at.Mono),
		Lifecycle: at.Lifecycle, Instance: at.Instance, Generation: at.Generation, RequestID: at.RequestID}
}

func currentLimits(t *testing.T, reader *ChargerReader) CurrentLimits {
	t.Helper()
	limits, err := reader.CurrentLimits()
	if err != nil {
		t.Fatal(err)
	}
	return limits
}

// status reads the charger status and checks every record against the one the
// tesla package builds from the same payload.
func status(t *testing.T, reader *ChargerReader, cfg ChargerConfig, want ...Slot) {
	t.Helper()
	got, err := reader.Status()
	if err != nil {
		t.Fatal(err)
	}
	profile, err := tesla.NewHSCProfile(tesla.HSCProfileConfig{Enabled: true, Node: cfg.Node, PassiveCompatible: true, CompatibilityVersion: tesla.HSCCompatibilityV1})
	if err != nil {
		t.Fatal(err)
	}
	if got.Disposition != string(profile.Disposition()) || got.Version != cfg.Version || got.Compatibility != tesla.HSCCompatibilityV1 ||
		got.OutboundAllowed != profile.OutboundAllowed() || len(got.NativeRecords) != len(want) {
		t.Fatalf("status = %+v, want %d records", got, len(want))
	}
	for index, slot := range want {
		payload := retained(t, reader, slot)
		direction := tesla.Gen3HSCResponseDirection
		if strings.HasSuffix(string(slot), ".request") {
			direction = tesla.Gen3HSCRequestDirection
		}
		record, err := tesla.NewGen3HSCNativeOperationRecord(tesla.Gen3HSCNativeOperationRecordConfig{
			Profile: tesla.HSCProfileName, ProfileVersion: tesla.HSCCompatibilityV1, OperationVersion: tesla.HSCFC100OperationCompatibilityV1,
			Operation: payload.Operation, Function: 100, Direction: direction, Outcome: tesla.Gen3HSCNormalOutcome, Payload: payload.Bytes,
		})
		if err != nil {
			t.Fatal(err)
		}
		names, ok := tesla.FC100RecoveredNames(payload.Operation)
		if !ok {
			t.Fatalf("no recovered names for %s", payload.Operation)
		}
		expected := NativeRecord{
			Slot: string(slot), Function: byte(record.Function()), Payload: record.Payload(), Compatibility: record.ProfileVersion(),
			Provenance: "sha256:" + tesla.NewHSCProvenance(tesla.HSCCompatibilityV1, cfg.Node, 100, payload.Bytes).PayloadDigest(),
			Operation:  string(record.Operation()), OperationVersion: record.OperationVersion(), Direction: string(record.Direction()),
			Outcome: string(record.Outcome()), RequestName: names.Request, ResponseName: names.Response, FieldNames: names.Fields,
			Receipt: *receiptPointer(payload),
		}
		if !reflect.DeepEqual(got.NativeRecords[index], expected) {
			t.Fatalf("record %d = %+v, want %+v", index, got.NativeRecords[index], expected)
		}
	}
}

func TestLimitsAndStatusStateWhatWasNeverReceived(t *testing.T) {
	cfg := syntheticConfig(fiveOperations...)
	reader, _, c := run(t, cfg, nil)
	before, _ := stopAndCount(t, reader, c)
	got := currentLimits(t, reader)
	want := CurrentLimits{OperationVersion: tesla.Gen3CurrentLimitOperationVersion24443,
		Persistent: PersistentLimit{Reason: ReasonNeverReceived}, Provisional: ProvisionalLimit{Reason: ReasonNeverReceived}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("limits = %+v, want %+v", got, want)
	}
	raw, err := json.Marshal(got)
	if err != nil || strings.Contains(string(raw), "amps") || strings.Count(string(raw), `"reason":"never_received"`) != 2 {
		t.Fatalf("limits without a payload = %s, %v", raw, err)
	}
	status(t, reader, cfg)
	if after := len(c.endpoint.sent()); after != before {
		t.Fatalf("the retained reads sent %d frames", after-before)
	}
}

func TestLimitsAndStatusDecodeTheProvisionalExchange(t *testing.T) {
	for name, tc := range map[string]struct {
		request  tesla.ProvisionalCurrentLimitRequest
		readback scalars
		mismatch bool
	}{
		"allowed":         {tesla.ProvisionalCurrentLimitRequest{LimitCurrentMaxAmps: 16, LimitTimeoutSeconds: 900}, scalars{limit: u(16), timeout: u(900), inhibit: b(false), configured: u(32)}, false},
		"inhibited":       {tesla.ProvisionalCurrentLimitRequest{}, scalars{limit: u(6), timeout: u(900), inhibit: b(true), configured: u(24)}, false},
		"another current": {tesla.ProvisionalCurrentLimitRequest{LimitCurrentMaxAmps: 16, LimitTimeoutSeconds: 900}, scalars{limit: u(12), timeout: u(900), inhibit: b(false), configured: u(32)}, true},
		"another timeout": {tesla.ProvisionalCurrentLimitRequest{LimitCurrentMaxAmps: 16, LimitTimeoutSeconds: 900}, scalars{limit: u(16), timeout: u(60), inhibit: b(false), configured: u(32)}, true},
		"another inhibit": {tesla.ProvisionalCurrentLimitRequest{LimitCurrentMaxAmps: 16, LimitTimeoutSeconds: 900}, scalars{limit: u(16), timeout: u(900), inhibit: b(true), configured: u(32)}, true},
	} {
		t.Run(name, func(t *testing.T) {
			reader, _, c, _ := startMutation(t)
			pushMutation(c, scalars{limit: u(6), timeout: u(900), inhibit: b(false), configured: u(32)}, tc.readback, 1000, 1010)
			if err := reader.IngestSetResult(context.Background(), settle(t, reader, tc.request)); err != nil {
				t.Fatal(err)
			}
			before, _ := stopAndCount(t, reader, c)
			set, ack, readback := retained(t, reader, SlotProvisionalRequest), retained(t, reader, SlotProvisionalAcknowledgement), retained(t, reader, SlotProvisionalReadback)
			readbackRequest := expectedRequest(t, tesla.FC100OperationWCGetProvisional)
			want := ProvisionalLimit{
				SetRequestPayload: set.Bytes, AckPayload: ack.Bytes, ReadbackRequestPayload: readbackRequest, ReadbackTerminalPayload: readback.Bytes,
				SetReceipt: receiptPointer(ack), ReadbackReceipt: receiptPointer(readback),
			}
			sent := tc.request
			if sent.LimitCurrentMaxAmps == 0 { // The acquisition sends this one form of an inhibit.
				sent = tesla.ProvisionalCurrentLimitRequest{LimitCurrentMaxAmps: 6, LimitTimeoutSeconds: 900, InhibitCharging: true}
			}
			record, err := tesla.NewGen3ProvisionalCurrentLimit(tesla.Gen3ProvisionalCurrentLimitSpec{
				OperationVersion: tesla.Gen3CurrentLimitOperationVersion24443, LimitCurrentMaxAmps: sent.LimitCurrentMaxAmps,
				LimitTimeoutSeconds: sent.LimitTimeoutSeconds, InhibitCharging: sent.InhibitCharging, SetRequestPayload: set.Bytes,
				AckPayload: ack.Bytes, ReadbackRequestPayload: readbackRequest, ReadbackTerminalPayload: readback.Bytes,
			})
			if (err != nil) != tc.mismatch {
				t.Fatalf("the tesla record = %+v, %v", record, err)
			}
			if tc.mismatch {
				want.Reason = "payload_mismatch"
			} else {
				want.Present = true
				want.LimitCurrentMaxAmps, want.LimitTimeoutSeconds = u(record.LimitCurrentMaxAmps()), u(record.LimitTimeoutSeconds())
				want.InhibitCharging, want.ConfiguredCurrentAmps = b(record.InhibitCharging()), u(record.ConfiguredCurrentAmps())
			}
			got := currentLimits(t, reader)
			if !reflect.DeepEqual(got.Provisional, want) || got.Persistent.Reason != ReasonNeverReceived || got.OutboundAllowed {
				t.Fatalf("limits = %+v, want %+v", got, want)
			}
			status(t, reader, mutationConfig(), SlotProvisionalRequest, SlotProvisionalAcknowledgement, SlotProvisionalReadback, SlotCommonSystemInfo)
			if after := len(c.endpoint.sent()); after != before {
				t.Fatalf("the retained reads sent %d frames", after-before)
			}
		})
	}
}

func TestLimitsAndStatusDecodeThePersistentExchange(t *testing.T) {
	for name, tc := range map[string]struct {
		requested, returned byte
	}{"accepted": {20, 20}, "another current": {20, 18}} {
		t.Run(name, func(t *testing.T) {
			cfg := mutationConfig()
			cfg.Version, cfg.PersistentSettingsQualified = "26.34.0", true
			reader, _, c, _ := runWith(t, cfg, syntheticPublication(), nil)
			waitFor(t, "the first poll", func() bool {
				p, _ := reader.Payload(SlotCommonSystemInfo)
				return p.Present
			})
			// A polled readback has no set of its own.
			polled := scalars{limit: u(12), timeout: u(600), inhibit: b(false), configured: u(32)}
			c.endpoint.push(step{echo: true, terminal: terminal(6, 28, readbackBody(polled))})
			waitFor(t, "the polled readback", func() bool {
				record, err := reader.Acquisition().Acquire(context.Background(), tesla.FC100OperationWCGetProvisional)
				return err == nil && record.State == tesla.Gen3ReadEvidenceAck && reader.IngestPolled(context.Background(), record) == nil
			})
			c.endpoint.push(step{terminal: terminal(6, 8, []byte{0x0a, 0x02, 0x08, tc.returned})})
			var result tesla.PersistentSettingsResult
			waitFor(t, "the persistent exchange", func() bool {
				var err error
				result, err = reader.Acquisition().ConfigurePersistentCurrent(context.Background(), tesla.PersistentSettingsRequest{
					MaxOutputCurrentAmps: int32(tc.requested), OperationIdentity: "persistent-a", Deadline: time.Now().Add(5 * time.Second)})
				return err == nil
			})
			if err := reader.IngestPersistent(context.Background(), result); err != nil {
				t.Fatal(err)
			}
			before, _ := stopAndCount(t, reader, c)
			request, reply := retained(t, reader, SlotPersistentRequest), retained(t, reader, SlotPersistentReadback)
			want := PersistentLimit{RequestPayload: request.Bytes, TerminalPayload: reply.Bytes, Receipt: receiptPointer(reply)}
			record, err := tesla.NewGen3PersistentCurrentLimit(tesla.Gen3PersistentCurrentLimitSpec{
				OperationVersion: tesla.Gen3CurrentLimitOperationVersion24443, MaxOutputCurrentAmps: uint32(tc.requested),
				RequestPayload: request.Bytes, TerminalPayload: reply.Bytes,
			})
			if (err != nil) != (tc.requested != tc.returned) {
				t.Fatalf("the tesla record = %+v, %v", record, err)
			}
			if err != nil {
				want.Reason = "payload_mismatch"
			} else {
				want.Present, want.MaxOutputCurrentAmps = true, u(record.MaxOutputCurrentAmps())
			}
			got := currentLimits(t, reader)
			if !reflect.DeepEqual(got.Persistent, want) {
				t.Fatalf("persistent limit = %+v, want %+v", got.Persistent, want)
			}
			readback := retained(t, reader, SlotProvisionalReadback)
			if want := (ProvisionalLimit{Reason: ReasonNeverReceived, ReadbackRequestPayload: expectedRequest(t, tesla.FC100OperationWCGetProvisional),
				ReadbackTerminalPayload: readback.Bytes, ReadbackReceipt: receiptPointer(readback)}); !reflect.DeepEqual(got.Provisional, want) {
				t.Fatalf("provisional limit without a set = %+v, want %+v", got.Provisional, want)
			}
			status(t, reader, cfg, SlotPersistentRequest, SlotPersistentReadback, SlotProvisionalReadback, SlotCommonSystemInfo)
			if after := len(c.endpoint.sent()); after != before {
				t.Fatalf("the retained reads sent %d frames", after-before)
			}
		})
	}
}
