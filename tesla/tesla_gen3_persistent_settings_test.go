package tesla

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// teslaPushSettings scripts the t6 reply that carries these settings members.
func teslaPushSettings(h *teslaGen3ReadHarness, members ...byte) {
	body := append([]byte{10, byte(len(members))}, members...)
	h.endpoint().push(teslaGen3FakeStep{terminal: teslaSerialMessage(6, 6, body...)})
}

func teslaPersistentHarness(t *testing.T, mutate func(*Gen3HSCProfileConfig)) *teslaGen3ReadHarness {
	t.Helper()
	return newTeslaGen3ReadHarness(t, func(config *Gen3ReadAcquisitionConfig) {
		gen3 := config.Gen3.config
		gen3.Version = "26.34.0"
		gen3.PersistentSettingsOperationVersion = HSCFC100OperationCompatibilityV1
		gen3.PersistentCurrentOnlyQualified = true
		if mutate != nil {
			mutate(&gen3)
		}
		config.Gen3 = mustTeslaGen3Profile(t, gen3)
		config.PersistentIdentityCapacity = 3
		config.Windows[FC100OperationWCConfigureSettings] = Gen3ReadWindow{Freshness: time.Second, Retention: 2 * time.Second}
	})
}

func TestTeslaPersistentSettingsRetainsOriginalReceipt(t *testing.T) {
	h := teslaPersistentHarness(t, nil)
	ctx := context.Background()
	input := PersistentSettingsRequest{MaxOutputCurrentAmps: 16, OperationIdentity: "persistent-a", Deadline: time.Now().Add(time.Second)}
	returned := []byte{0x0a, 0x04, 0x08, 0x0c, 0x68, 0x01}
	teslaPushSettings(h, 8, 32)
	teslaPushTerminal(t, h, FC100OperationWCConfigureSettings, returned)
	var result PersistentSettingsResult
	result, err := h.acquisition.ConfigurePersistentCurrent(ctx, input)
	if err != nil || result.Outcome != Gen3ReadEvidenceAck || result.Comparison != CurrentLimitMismatch || result.Requested != input || result.ReturnedMaxOutputCurrentAmps != 12 || !result.HasReturnedCurrent || !result.Current || !result.Executed || result.Duplicate {
		t.Fatalf("result=%+v, err=%v", result, err)
	}
	receipt := result.Receipt
	expectedRequest := []byte{14, 0x32, 12, 0x3a, 10, 0x0a, 8, 0x08, 16, 0x10, 0, 0x1a, 0, 0x20, 0}
	if receipt.RequestTag != 7 || receipt.TerminalTag != 8 || receipt.Generation == 0 || receipt.RequestID == 0 || !bytes.Equal(privateFunctionPayload(receipt.RequestADU()), expectedRequest) || !bytes.Equal(receipt.TerminalBody(), returned) || !bytes.Equal(receipt.terminalPayload(), teslaGen3ReadTerminal(t, FC100OperationWCConfigureSettings, returned)) {
		t.Fatalf("receipt=%+v", receipt)
	}
	mutated := receipt.ResponseADUs()
	mutated[0][2] ^= 1
	for _, change := range []func(*PersistentSettingsRequest){
		func(r *PersistentSettingsRequest) { r.MaxOutputCurrentAmps++ },
		func(r *PersistentSettingsRequest) { r.Deadline = r.Deadline.Add(time.Millisecond) },
	} {
		other := input
		change(&other)
		result, err := h.acquisition.ConfigurePersistentCurrent(ctx, other)
		if err == nil || !result.NoSend || h.endpoint().exchanges() != 2 {
			t.Fatalf("conflicting intent=%+v, %v", result, err)
		}
	}
	if err := h.acquisition.Restart(ctx); err != nil {
		t.Fatal(err)
	}
	duplicate, err := h.acquisition.ConfigurePersistentCurrent(ctx, input)
	if err != nil || !duplicate.Duplicate || duplicate.Executed || duplicate.Current || duplicate.Receipt.RequestID != receipt.RequestID || duplicate.Receipt.EndpointInstance != receipt.EndpointInstance || !bytes.Equal(duplicate.Receipt.ResponseADUs()[0], receipt.ResponseADUs()[0]) || h.endpoint().exchanges() != 0 {
		t.Fatalf("duplicate=%+v, %v", duplicate, err)
	}
	other := input
	other.OperationIdentity = "persistent-b"
	teslaPushSettings(h, 8, 12)
	teslaPushTerminal(t, h, FC100OperationWCConfigureSettings, EncodeTeslaPersistentSettingsBody(16))
	next, err := h.acquisition.ConfigurePersistentCurrent(ctx, other)
	if err != nil || next.Comparison != CurrentLimitMatch || next.Receipt.EndpointInstance == receipt.EndpointInstance || h.endpoint().exchanges() != 2 {
		t.Fatalf("new intent=%+v, %v", next, err)
	}
	h.clock.advance(3 * time.Second)
	expired, err := h.acquisition.ConfigurePersistentCurrent(ctx, input)
	if err != nil || !expired.Duplicate || expired.Executed || len(expired.Receipt.ResponseADUs()) != 0 || h.endpoint().exchanges() != 2 {
		t.Fatalf("expired duplicate=%+v, %v", expired, err)
	}
}

func TestTeslaPersistentSettingsDeniesUnqualifiedOrExpired(t *testing.T) {
	for _, tc := range []struct {
		name     string
		mutate   func(*Gen3HSCProfileConfig)
		deadline time.Duration
	}{
		{"schema", func(c *Gen3HSCProfileConfig) { c.PersistentSettingsOperationVersion = "" }, time.Second},
		{"scope", func(c *Gen3HSCProfileConfig) { c.PersistentCurrentOnlyQualified = false }, time.Second},
		{"expired", nil, -time.Second},
		{"too far", nil, time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := teslaPersistentHarness(t, tc.mutate)
			ctx := context.Background()
			result, err := h.acquisition.ConfigurePersistentCurrent(ctx, PersistentSettingsRequest{16, "persistent", time.Now().Add(tc.deadline)})
			if err == nil || !result.NoSend || h.endpoint().exchanges() != 0 {
				t.Fatalf("result=%+v, %v", result, err)
			}
		})
	}
}

func TestTeslaPersistentSettingsDeadlineAndReservation(t *testing.T) {
	h := teslaPersistentHarness(t, nil)
	ctx := context.Background()
	started, release := make(chan struct{}), make(chan struct{})
	input := PersistentSettingsRequest{16, "persistent", time.Now().Add(time.Second)}
	h.endpoint().push(teslaGen3FakeStep{started: started, release: release, terminal: teslaGen3ReadTerminal(t, FC100OperationWCGetVitals, nil)})
	done := make(chan error, 1)
	go func() { _, err := h.acquisition.Acquire(ctx, FC100OperationWCGetVitals); done <- err }()
	<-started
	input.Deadline = time.Now().Add(20 * time.Millisecond)
	expired, err := h.acquisition.ConfigurePersistentCurrent(ctx, input)
	close(release)
	if pollErr := <-done; pollErr != nil {
		t.Fatal(pollErr)
	}
	if !errors.Is(err, ErrTeslaLineWait) || !expired.NoSend {
		t.Fatalf("expired while waiting=%+v, %v", expired, err)
	}
	input.Deadline = time.Now().Add(40 * time.Millisecond)
	teslaPushSettings(h, 8, 32)
	h.endpoint().push(teslaGen3FakeStep{outcome: "block"})
	result, err := h.acquisition.ConfigurePersistentCurrent(ctx, input)
	if err != nil || result.Outcome != Gen3ReadEvidenceTimeout || !result.PossiblyTransmitted || result.NoSend || result.Current || result.HasReturnedCurrent || h.endpoint().exchanges() != 3 {
		t.Fatalf("timeout=%+v, %v", result, err)
	}
	duplicate, err := h.acquisition.ConfigurePersistentCurrent(ctx, input)
	if err != nil || !duplicate.Duplicate || duplicate.Current || duplicate.Outcome != Gen3ReadEvidenceTimeout || h.endpoint().exchanges() != 3 {
		t.Fatalf("duplicate timeout=%+v, %v", duplicate, err)
	}
}

func TestTeslaPersistentSettingsLateReceiptDoesNotComplete(t *testing.T) {
	h := teslaPersistentHarness(t, nil)
	ctx := context.Background()
	input := PersistentSettingsRequest{16, "late-settings", time.Now().Add(40 * time.Millisecond)}
	terminal := teslaGen3ReadTerminal(t, FC100OperationWCConfigureSettings, EncodeTeslaPersistentSettingsBody(16))
	teslaPushSettings(h, 8, 32)
	h.endpoint().push(teslaGen3FakeStep{release: make(chan struct{}), terminal: terminal})
	result, err := h.acquisition.ConfigurePersistentCurrent(ctx, input)
	if err != nil || result.Outcome != Gen3ReadEvidenceTimeout || result.HasReturnedCurrent || result.Current || !result.PossiblyTransmitted || !bytes.Equal(result.Receipt.terminalPayload(), terminal) {
		t.Fatalf("late t8: %+v, %v", result, err)
	}
	if err := h.acquisition.Restart(ctx); err != nil {
		t.Fatal(err)
	}
	old, err := h.acquisition.ConfigurePersistentCurrent(ctx, input)
	if err != nil || !old.Duplicate || old.Current || old.Receipt.EndpointInstance != result.Receipt.EndpointInstance || h.endpoint().exchanges() != 0 {
		t.Fatalf("old t8: %+v, %v", old, err)
	}
}

func TestTeslaPersistentSettingsSignedCurrent(t *testing.T) {
	for _, current := range []int32{-2147483648, -1, 0, 2147483647} {
		payload := EncodeTeslaPersistentSettingsBody(current)
		if current < 0 && (len(payload) != 13 || payload[11] != 255 || payload[12] != 1) {
			t.Fatalf("noncanonical signed int32: %x", payload)
		}
		decoded, present, err := decodeTeslaPersistentSettingsBody(payload)
		if err != nil || !present || decoded != current {
			t.Fatalf("signed current %d decoded as %d, %t, %v", current, decoded, present, err)
		}
	}
}

// Each of the four members is varied on its own: the write replaces the current
// and keeps the other three, a member absent from t6 goes out with its default
// value, and nothing else of the reply is sent.
func TestTeslaPersistentSettingsKeepsTheOtherThreeMembers(t *testing.T) {
	negative := []byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x01}
	join := func(parts ...[]byte) []byte { return bytes.Join(parts, nil) }
	for _, tc := range []struct {
		name          string
		present, sent []byte
	}{
		{"all absent", nil, []byte{0x08, 20, 0x10, 0, 0x1a, 0, 0x20, 0}},
		{"current only", []byte{0x08, 32}, []byte{0x08, 20, 0x10, 0, 0x1a, 0, 0x20, 0}},
		{"gmi mode", []byte{0x08, 32, 0x10, 3}, []byte{0x08, 20, 0x10, 3, 0x1a, 0, 0x20, 0}},
		{"country", []byte{0x08, 32, 0x1a, 2, 'R', 'O'}, []byte{0x08, 20, 0x10, 0, 0x1a, 2, 'R', 'O', 0x20, 0}},
		{"vehicle mode", []byte{0x08, 32, 0x20, 2}, []byte{0x08, 20, 0x10, 0, 0x1a, 0, 0x20, 2}},
		{"negative members", join([]byte{0x10}, negative, []byte{0x20}, negative), join([]byte{0x08, 20, 0x10}, negative, []byte{0x1a, 0, 0x20}, negative)},
		{"further members", []byte{0x20, 1, 0x1a, 2, 'D', 'E', 0x2a, 0, 0x32, 2, 0x08, 0, 0x3a, 0}, []byte{0x08, 20, 0x10, 0, 0x1a, 2, 'D', 'E', 0x20, 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := teslaPersistentHarness(t, nil)
			teslaPushSettings(h, tc.present...)
			teslaPushTerminal(t, h, FC100OperationWCConfigureSettings, EncodeTeslaPersistentSettingsBody(20))
			result, err := h.acquisition.ConfigurePersistentCurrent(context.Background(), PersistentSettingsRequest{20, "keep", time.Now().Add(time.Second)})
			requests := h.endpoint().requests
			if err != nil || len(requests) != 2 || result.Comparison != CurrentLimitMatch {
				t.Fatalf("result=%+v, %v, %d requests", result, err, len(requests))
			}
			read := teslaSerialMessage(6, 5)
			write := teslaSerialMessage(6, 7, join([]byte{0x0a, byte(len(tc.sent))}, tc.sent)...)
			if !bytes.Equal(requests[0].Payload(), read) || !bytes.Equal(requests[1].Payload(), write) {
				t.Fatalf("requests %x, %x; want %x, %x", requests[0].Payload(), requests[1].Payload(), read, write)
			}
			if result.Prerequisite.State != Gen3ReadEvidenceAck || result.Prerequisite.RequestTag != 5 || result.Prerequisite.Generation != result.Receipt.Generation {
				t.Fatalf("read record %+v", result.Prerequisite)
			}
		})
	}
}

// Without the settings of t6 no t7 is sent, the reason is reported, and the
// identity keeps that result without a second request.
func TestTeslaPersistentSettingsSendsNothingWhenTheReadFails(t *testing.T) {
	for _, tc := range []struct {
		name   string
		step   teslaGen3FakeStep
		reason string
	}{
		{"status reply", teslaGen3FakeStep{terminal: []byte{8, 0x22, 6, 0x0a, 4, 0x0a, 2, 0x08, 7}}, "answered with status 7"},
		{"Modbus exception", teslaGen3FakeStep{outcome: "exception", status: 4}, "Modbus exception 4"},
		{"no reply", teslaGen3FakeStep{outcome: "timeout"}, "timeout"},
		{"other reply tag", teslaGen3FakeStep{terminal: teslaSerialMessage(6, 8, 0x0a, 0)}, "indeterminate"},
		{"invalid settings", teslaGen3FakeStep{terminal: teslaSerialMessage(6, 6, 0x08, 1)}, "reply is invalid"},
		{"invalid member", teslaGen3FakeStep{terminal: teslaSerialMessage(6, 6, 0x0a, 2, 0x18, 1)}, "reply is invalid"},
		{"factory state", teslaGen3FakeStep{terminal: teslaSerialMessage(6, 6)}, "no stored settings"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := teslaPersistentHarness(t, nil)
			ctx := context.Background()
			h.endpoint().push(tc.step)
			input := PersistentSettingsRequest{20, "unread", time.Now().Add(time.Second)}
			result, err := h.acquisition.ConfigurePersistentCurrent(ctx, input)
			if err == nil || !result.NoSend || result.Executed || result.PossiblyTransmitted || result.Current || result.HasReturnedCurrent ||
				result.Outcome != Gen3ReadEvidenceRejected || result.Comparison != CurrentLimitUnknown || !strings.Contains(result.Reason, tc.reason) ||
				result.Prerequisite.RequestID == 0 || len(result.Receipt.RequestADU()) != 0 || h.endpoint().exchanges() != 1 {
				t.Fatalf("result=%+v, %v", result, err)
			}
			again, err := h.acquisition.ConfigurePersistentCurrent(ctx, input)
			if err != nil || !again.Duplicate || !again.NoSend || again.Reason != result.Reason || h.endpoint().exchanges() != 1 {
				t.Fatalf("repeated identity=%+v, %v", again, err)
			}
		})
	}
}

func TestTeslaPersistentSettingsReplyDecidesTheResult(t *testing.T) {
	write := func(t *testing.T, reply teslaGen3FakeStep) PersistentSettingsResult {
		t.Helper()
		h := teslaPersistentHarness(t, nil)
		teslaPushSettings(h, 8, 32)
		h.endpoint().push(reply)
		result, err := h.acquisition.ConfigurePersistentCurrent(context.Background(), PersistentSettingsRequest{20, "decided", time.Now().Add(time.Second)})
		if err != nil || result.NoSend || !result.PossiblyTransmitted || h.endpoint().exchanges() != 2 {
			t.Fatalf("result=%+v, %v", result, err)
		}
		return result
	}
	reply := func(amps int32) teslaGen3FakeStep {
		return teslaGen3FakeStep{terminal: teslaGen3ReadTerminal(t, FC100OperationWCConfigureSettings, EncodeTeslaPersistentSettingsBody(amps))}
	}
	if got := write(t, reply(20)); got.Outcome != Gen3ReadEvidenceAck || got.Comparison != CurrentLimitMatch || got.ReturnedMaxOutputCurrentAmps != 20 {
		t.Fatalf("matching reply=%+v", got)
	}
	if got := write(t, reply(18)); got.Outcome != Gen3ReadEvidenceAck || got.Comparison != CurrentLimitMismatch || got.ReturnedMaxOutputCurrentAmps != 18 {
		t.Fatalf("other reply=%+v", got)
	}
	if got := write(t, teslaGen3FakeStep{outcome: "timeout"}); got.Outcome != Gen3ReadEvidenceTimeout || got.Comparison != CurrentLimitUnknown || got.HasReturnedCurrent || got.Current {
		t.Fatalf("no reply=%+v", got)
	}
	status := teslaGen3FakeStep{terminal: []byte{8, 0x22, 6, 0x0a, 4, 0x0a, 2, 0x08, 9}}
	if got := write(t, status); got.Outcome != Gen3ReadEvidenceRejected || got.Comparison != CurrentLimitUnknown || got.Receipt.ApplicationStatus != 9 || got.HasReturnedCurrent {
		t.Fatalf("status reply=%+v", got)
	}
}

// The write is admitted on 24.44.3 and every later version, as the current
// limit is.
func TestTeslaPersistentSettingsVersionRule(t *testing.T) {
	for version, want := range map[string]bool{
		"24.28.3": false, "24.44.2": false, "24.44.3": true, "wc3_24_44_3": true, "MID 25.2.2": true,
		"26.18.0": true, "26.34.0": true, "26.34.1": true, "26.42.0": true, "27.0.0": true, "unidentified": false,
	} {
		profile := mustTeslaGen3Profile(t, Gen3HSCProfileConfig{
			Enabled: true, Version: version, ActivationCapable: true, PrivateFunctionCapable: true, OperationCapable: true,
			PersistentSettingsOperationVersion: HSCFC100OperationCompatibilityV1, PersistentCurrentOnlyQualified: true,
		})
		if got := profile.persistentCurrentQualified(); got != want {
			t.Errorf("%s admitted=%t, want %t", version, got, want)
		}
	}
}
