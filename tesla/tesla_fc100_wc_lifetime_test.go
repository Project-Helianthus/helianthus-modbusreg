package tesla

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"

	"testing"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
	modbusreg "github.com/Project-Helianthus/helianthus-modbusreg"
	"github.com/Project-Helianthus/helianthus-modbusreg/internal/qualifiedfunctiontest"
)

func TestTeslaFC100WCLifetimeIsVersionQualifiedAndNoSendWhenUngated(t *testing.T) {
	profile, err := NewHSCProfile(HSCProfileConfig{
		Enabled: true, Node: 0x10, PassiveCompatible: true, CompatibilityVersion: HSCCompatibilityV1,
		WCLifetimeOperationVersion: HSCWCLifetimeCompatibilityV1,
	})
	if err != nil {
		t.Fatal(err)
	}
	request, policy, err := profile.EncodeQualifiedFunction(TEDAPIOperationWCLifetimeV1)
	if err != nil || request.FunctionCode() != modbus.PrivateFunctionCode(100) ||
		!bytes.Equal(request.Payload(), []byte{0x04, 0x32, 0x02, 0x1a, 0x00}) || policy.MaxAttempts() != 1 {
		t.Fatalf("request/policy/error = %#v/%#v/%v", request, policy, err)
	}
	blocked, err := NewHSCProfile(HSCProfileConfig{
		Enabled: true, Node: 0x10, PassiveCompatible: true, CompatibilityVersion: HSCCompatibilityV1,
	})
	if err != nil {
		t.Fatal(err)
	}
	registry, err := modbusreg.NewQualifiedFunctionRegistry([]modbusreg.QualifiedFunctionProfile{{
		Endpoint: "rtu-a", UnitID: blocked.Node(), VendorProfile: HSCProfileName, Codec: blocked,
	}})
	if err != nil {
		t.Fatal(err)
	}
	transport := &qualifiedfunctiontest.Exchange{}
	if _, err := registry.Dispatch(context.Background(), transport, modbusreg.QualifiedFunctionSelector{
		Endpoint: "rtu-a", UnitID: blocked.Node(), VendorProfile: HSCProfileName, Operation: TEDAPIOperationWCLifetimeV1,
	}); err == nil || transport.Calls != 0 {
		t.Fatalf("ungated dispatch = %v, calls = %d", err, transport.Calls)
	}
}

func TestTeslaFC100WCLifetimeReplaySequenceIsBoundedAndOpaque(t *testing.T) {
	results, err := DecodeTeslaFC100WCLifetimeReplaySequence([][]byte{
		{0x04, 0x32, 0x02, 0x1a, 0x00},
		{0x06, 0x32, 0x04, 0x22, 0x02, 0x08, 0x01},
	})
	if err != nil || len(results) != 2 || results[0].Kind != FC100WCLifetimeIntermediate ||
		results[1].Kind != FC100WCLifetimeTerminal || results[1].SnapshotLength != 2 || results[1].SnapshotDigest == "" {
		t.Fatalf("sequence = %#v, %v", results, err)
	}
	for _, invalid := range [][][]byte{
		{{0x04, 0x32, 0x02, 0x1a, 0x00}, {0x04, 0x32, 0x02, 0x1a, 0x00}},
		{{0x06, 0x32, 0x04, 0x22, 0x02, 0x08, 0x01}, {0x06, 0x32, 0x04, 0x22, 0x02, 0x08, 0x01}},
		{{0x06, 0x32, 0x04, 0x22, 0x02, 0x08, 0x01}, {0x04, 0x32, 0x02, 0x1a, 0x00}},
		{{0x06, 0x32, 0x04, 0x1a, 0x02, 0x08, 0x01}},
	} {
		if _, err := DecodeTeslaFC100WCLifetimeReplaySequence(invalid); err == nil {
			t.Fatalf("invalid sequence accepted: %x", invalid)
		}
	}
}

func TestTeslaFC100WCLifetimeDispatchRejectsInvalidCompleteSequence(t *testing.T) {
	profile, err := NewHSCProfile(HSCProfileConfig{Enabled: true, Node: 0x10, PassiveCompatible: true, CompatibilityVersion: HSCCompatibilityV1, WCLifetimeOperationVersion: HSCWCLifetimeCompatibilityV1})
	if err != nil {
		t.Fatal(err)
	}
	registry, err := modbusreg.NewQualifiedFunctionRegistry([]modbusreg.QualifiedFunctionProfile{{Endpoint: "rtu-a", UnitID: profile.Node(), VendorProfile: HSCProfileName, Codec: profile}})
	if err != nil {
		t.Fatal(err)
	}
	for _, payloads := range [][][]byte{{{0x06, 0x32, 0x04, 0x22, 0x02, 0x08, 0x01}, {0x04, 0x32, 0x02, 0x1a, 0x00}}, {{0x06, 0x32, 0x04, 0x1a, 0x02, 0x08, 0x01}}} {
		transport := &qualifiedfunctiontest.Exchange{ResponsePayloads: payloads}
		results, err := registry.Dispatch(context.Background(), transport, modbusreg.QualifiedFunctionSelector{Endpoint: "rtu-a", UnitID: profile.Node(), VendorProfile: HSCProfileName, Operation: TEDAPIOperationWCLifetimeV1})
		if err == nil || len(results) != 0 {
			t.Fatalf("invalid dispatch = %#v, %v", results, err)
		}
	}
	transport := &qualifiedfunctiontest.Exchange{ResponsePayloads: [][]byte{{0x04, 0x32, 0x02, 0x1a, 0x00}}}
	results, err := registry.Dispatch(context.Background(), transport, modbusreg.QualifiedFunctionSelector{Endpoint: "rtu-a", UnitID: profile.Node(), VendorProfile: HSCProfileName, Operation: TEDAPIOperationWCLifetimeV1})
	if err == nil || len(results) != 0 {
		t.Fatalf("echo-only dispatch = %#v, %v", results, err)
	}
}

func TestWCLifetimeReplayPreservesQualifiedCounterPresence(t *testing.T) {
	stats := appendTeslaFC100Varint([]byte{0x08}, 1<<32)
	stats = append(stats,
		0x10, 0, // a present zero alert count
		0x48, 37, // charging time
		0x52, 7, 0x0d, 0, 0, 0x80, 0x43, 0x10, 1, // charging energy in Wh
		0x5a, 4, 0x10, 1, 0x1a, 0, // discharging wrapper present; energy absent
	)
	body := append([]byte{0x1a, byte(len(stats))}, stats...)
	payload := wallConnectorTerminalPayload(0x22, body)
	for _, firmware := range []string{"26.34.0", "wc3_26_42_0", "", "26.34.1", "26.42.1", "27.42.0"} {
		replay, err := DecodeWCLifetimeReplayForFirmware(payload, firmware)
		if err != nil {
			t.Fatal(err)
		}
		counters, ok := replay.LifetimeStats()
		want := firmware == "26.34.0" || firmware == "wc3_26_42_0"
		if ok != want || (replay.TypedValueDisposition() == "typed") != want {
			t.Fatalf("firmware %q: typed %v and disposition %s", firmware, ok, replay.TypedValueDisposition())
		}
		digest := sha256.Sum256(body)
		if replay.SnapshotLength != len(body) || replay.SnapshotDigest != hex.EncodeToString(digest[:]) {
			t.Fatal("terminal diagnostics omitted bytes")
		}
		if !ok {
			continue
		}
		if counters.UptimeSeconds != (WCVitalsField[uint64]{Value: 1 << 32, Present: true}) ||
			counters.AlertCount != (WCVitalsField[uint32]{Present: true}) || counters.ConnectorCycles.Present ||
			counters.ChargingTimeSeconds != (WCVitalsField[uint64]{Value: 37, Present: true}) ||
			!counters.ChargingEnergy.Present || !counters.DischargingEnergy.Present ||
			counters.ChargingEnergy.Value.EnergyWh != (WCVitalsField[float32]{Value: 256, Present: true}) ||
			counters.ChargingEnergy.Value.AccumulationType != (WCVitalsField[int32]{Value: 1, Present: true}) ||
			counters.DischargingEnergy.Value.EnergyWh.Present || !counters.DischargingEnergy.Value.PeriodSeconds.Present ||
			counters.DischargingEnergy.Value.PeriodSeconds.Value.Present {
			t.Fatalf("firmware %q counters: %+v", firmware, counters)
		}
	}
}

func TestWCLifetimeReplayRejectsMalformedKnownMembers(t *testing.T) {
	for name, body := range map[string][]byte{
		"duplicate lifetime":          {0x1a, 0, 0x1a, 0},
		"counter overflow":            {0x1a, 6, 0x10, 0x80, 0x80, 0x80, 0x80, 0x10},
		"accumulation overflow":       {0x1a, 8, 0x52, 6, 0x10, 0x81, 0x80, 0x80, 0x80, 0x10},
		"accumulation truncated sign": {0x1a, 8, 0x52, 6, 0x10, 0xff, 0xff, 0xff, 0xff, 0x0f},
		"energy wrong wire":           {0x1a, 4, 0x52, 2, 0x08, 0},
		"duplicate energy":            {0x1a, 4, 0x52, 0, 0x52, 0},
		"malformed unknown":           {0x1a, 2, 0x62, 4},
	} {
		t.Run(name, func(t *testing.T) {
			payload := wallConnectorTerminalPayload(0x22, body)
			if _, err := DecodeWCLifetimeReplayForFirmware(payload, "26.42.0"); err == nil {
				t.Fatal("invalid known-firmware body was accepted")
			}
			replay, err := DecodeTeslaFC100WCLifetimeReplay(payload)
			if err != nil || replay.TypedValueDisposition() != "unknown" {
				t.Fatalf("opaque compatibility path = %+v, %v", replay, err)
			}
		})
	}
}

func TestWCLifetimeReplayPreservesNegativeAccumulationType(t *testing.T) {
	body := []byte{0x1a, 13, 0x52, 11, 0x10, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x01}
	replay, err := DecodeWCLifetimeReplayForFirmware(wallConnectorTerminalPayload(0x22, body), "26.42.0")
	if err != nil {
		t.Fatal(err)
	}
	stats, ok := replay.LifetimeStats()
	if !ok || !stats.ChargingEnergy.Present || stats.ChargingEnergy.Value.AccumulationType != (WCVitalsField[int32]{Value: -1, Present: true}) {
		t.Fatalf("negative accumulation type was not preserved: %+v", stats)
	}
}

func TestLifetimeAcquisitionRetainsLastGoodOnInvalidTerminal(t *testing.T) {
	harness := newTeslaGen3ReadHarness(t, func(config *Gen3ReadAcquisitionConfig) {
		config.Gen3 = mustTeslaGen3Profile(t, Gen3HSCProfileConfig{Enabled: true, Version: "26.42.0", ActivationCapable: true, PrivateFunctionCapable: true, OperationCapable: true})
	})
	ctx := context.Background()
	operation := FC100OperationWCGetLifetimeStats
	endpoint := harness.endpoint()
	endpoint.push(teslaGen3FakeStep{echo: true, terminal: teslaGen3ReadTerminal(t, operation, []byte{0x1a, 2, 0x08, 17})})
	first, err := harness.acquisition.Acquire(ctx, operation)
	counters, typed := first.LifetimeStats()
	if err != nil || first.State != Gen3ReadEvidenceAck || !typed || counters.UptimeSeconds != (WCVitalsField[uint64]{Value: 17, Present: true}) {
		t.Fatalf("first typed read: %+v, %v", first, err)
	}
	endpoint.push(teslaGen3FakeStep{echo: true, terminal: teslaGen3ReadTerminal(t, operation, []byte{0x1a, 4, 0x08, 18, 0x08, 19})})
	invalid, err := harness.acquisition.Acquire(ctx, operation)
	if _, ok := invalid.LifetimeStats(); err != nil || invalid.State != Gen3ReadEvidenceIndeterminate || ok || len(invalid.ResponseADUs()) != 2 {
		t.Fatalf("invalid lifetime attempt: %+v, %v", invalid, err)
	}
	retained, ok := harness.acquisition.Retained(operation)
	again, typed := retained.LastGood.LifetimeStats()
	if !ok || !retained.HasLastGood || !typed || again != counters || retained.LastAttempt.RequestID != invalid.RequestID {
		t.Fatalf("invalid attempt replaced typed last good: %+v", retained)
	}
}
