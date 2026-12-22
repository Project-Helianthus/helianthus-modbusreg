package driver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/storage"
	"github.com/Project-Helianthus/helianthus-modbusreg/growatt"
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
	assertGatewayGrowattStatus(t, value, unit, first[:4])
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

// assertGatewayGrowattStatus finds every field of the gateway's RS-485 status
// in the observation, with the value the native decoder gives for the windows.
func assertGatewayGrowattStatus(t *testing.T, value []byte, unit byte, base []recordedGrowattWindow) {
	t.Helper()
	input := growatt.BMSReadOnlyInput{UnitID: unit, Function: modbus.FunctionReadHoldingRegisters,
		Revision: growatt.BMSRevisionTuple{Family: "1xSxxP ESS", FileRevision: "Rev2.01", HeaderVersion: "V2.0", CumulativeRevision: "2.02"}}
	for _, window := range base {
		input.Slices = append(input.Slices, growatt.BMSReadOnlySlice{Offset: window.Offset, Words: window.Words})
	}
	status, err := growatt.DecodeGrowattBMSTypedReadOnlyStatus(input)
	if err != nil {
		t.Fatal(err)
	}
	native := status.NativeObservation()
	for name, field := range map[string]struct {
		path string
		want any
	}{
		"profile":                                  {"Profile", "growatt.bms.rs485.1xsxxp.v2_02.readonly.v1"},
		"qualified":                                {"Qualified", true},
		"revision.family":                          {"Status.Revision.Family", status.Revision.Family},
		"revision.file_revision":                   {"Status.Revision.FileRevision", status.Revision.FileRevision},
		"revision.header_version":                  {"Status.Revision.HeaderVersion", status.Revision.HeaderVersion},
		"revision.cumulative_revision":             {"Status.Revision.CumulativeRevision", status.Revision.CumulativeRevision},
		"native_observation.unit_id":               {"UnitID", native.UnitID()},
		"native_observation.revision":              {"Status.Revision", native.Revision()},
		"native_observation.slices":                {"Slices", native.Slices()},
		"identity.mcu_software_version":            {"Status.MCUSoftwareVersion", status.MCUSoftwareVersion},
		"identity.gauge_version":                   {"Status.GaugeVersion", status.GaugeVersion},
		"identity.bms_company":                     {"Status.BMSCompany", status.BMSCompany},
		"identity.bms_generation":                  {"Status.BMSGeneration", status.BMSGeneration},
		"identity.pack_company":                    {"Status.PackCompany", status.PackCompany},
		"identity.pack_generation":                 {"Status.PackGeneration", status.PackGeneration},
		"status.operating_state":                   {"Status.OperatingState", status.OperatingState},
		"status.soc_percent":                       {"Status.SOCPercent", status.SOCPercent},
		"status.cycle_count":                       {"Status.CycleCount", status.CycleCount},
		"telemetry.pack_voltage_volts":             {"Status.PackVoltageVolts", status.PackVoltageVolts},
		"telemetry.pack_current_amps":              {"Status.PackCurrentAmps", status.PackCurrentAmps},
		"telemetry.temperature_celsius":            {"Status.TemperatureCelsius", status.TemperatureCelsius},
		"telemetry.remaining_capacity_amp_hours":   {"Status.RemainingCapacityAmpHours", status.RemainingCapacityAmpHours},
		"telemetry.full_charge_capacity_amp_hours": {"Status.FullChargeCapacityAmpHours", status.FullChargeCapacityAmpHours},
		"telemetry.continuous_charge_seconds":      {"Status.ContinuousChargeSeconds", status.ContinuousChargeSeconds},
		"telemetry.current_cycle_charge_amp_hours": {"Status.CurrentCycleChargeAmpHours", status.CurrentCycleChargeAmpHours},
		"telemetry.average_cell_voltage_volts":     {"Status.AverageCellVoltageVolts", status.AverageCellVoltageVolts},
		"telemetry.floating_pack_voltage_volts":    {"Status.FloatingPackVoltageVolts", status.FloatingPackVoltageVolts},
		"telemetry.cumulative_charge_amp_hours":    {"Status.CumulativeChargeAmpHours", status.CumulativeChargeAmpHours},
		"telemetry.cumulative_discharge_amp_hours": {"Status.CumulativeDischargeAmpHours", status.CumulativeDischargeAmpHours},
	} {
		got := json.RawMessage(value)
		for _, member := range strings.Split(field.path, ".") {
			var object map[string]json.RawMessage
			if err := json.Unmarshal(got, &object); err != nil {
				t.Fatal(err)
			}
			got = object[member]
		}
		want, err := json.Marshal(field.want)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("%s = %s, want %s", name, got, want)
		}
	}
}
