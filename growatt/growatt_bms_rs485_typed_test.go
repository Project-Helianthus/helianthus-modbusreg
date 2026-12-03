package growatt

import (
	"testing"
)

func TestDecodeGrowattBMSTypedReadOnlyStatusProjectsOnlyExactV202Fields(t *testing.T) {
	status, err := DecodeGrowattBMSTypedReadOnlyStatus(validGrowattBMSTypedReadOnlyInput())
	if err != nil {
		t.Fatal(err)
	}
	if status.MCUSoftwareVersion != "1.2" || status.GaugeVersion != "3.4" ||
		status.BMSCompany != 4 || status.BMSGeneration != 2 ||
		status.PackCompany != 1 || status.PackGeneration != 3 ||
		status.OperatingState != BMSStateCharging || status.SOCPercent != 75 ||
		status.PackVoltageVolts != 52 || status.PackCurrentAmps != -1 ||
		status.TemperatureCelsius != 25 || status.RemainingCapacityAmpHours != 32 ||
		status.FullChargeCapacityAmpHours != 50 || status.CycleCount != 110 ||
		status.ContinuousChargeSeconds != 100 || status.CurrentCycleChargeAmpHours != 12.3 ||
		status.AverageCellVoltageVolts != 3.3 || status.FloatingPackVoltageVolts != 51.2 ||
		status.CumulativeChargeAmpHours != 0.5 || status.CumulativeDischargeAmpHours != 0.6 ||
		status.OutboundAllowed() {
		t.Fatalf("status=%#v", status)
	}
}

func TestDecodeGrowattBMSTypedReadOnlyStatusRejectsInvalidTypedEncoding(t *testing.T) {
	for name, mutate := range map[string]func(*BMSReadOnlyInput){
		"status high byte": func(input *BMSReadOnlyInput) { input.Slices[1].Words[6] = 0x0102 },
		"SOC high byte":    func(input *BMSReadOnlyInput) { input.Slices[1].Words[8] = 0x0101 },
		"SOC range":        func(input *BMSReadOnlyInput) { input.Slices[1].Words[8] = 101 },
		"temperature":      func(input *BMSReadOnlyInput) { input.Slices[1].Words[11] = 128 },
	} {
		t.Run(name, func(t *testing.T) {
			input := validGrowattBMSTypedReadOnlyInput()
			mutate(&input)
			if _, err := DecodeGrowattBMSTypedReadOnlyStatus(input); err == nil {
				t.Fatal("accepted invalid typed encoding")
			}
		})
	}
}

func TestDecodeGrowattBMSTypedReadOnlyStatusSeparatesStateAndFlags(t *testing.T) {
	states := []struct {
		low  uint16
		want BMSOperatingState
	}{
		{0, BMSStateSoftStarting},
		{1, BMSStateStandby},
		{2, BMSStateCharging},
		{3, BMSStateDischarging},
	}
	for _, state := range states {
		input := validGrowattBMSTypedReadOnlyInput()
		input.Slices[1].Words[6] = state.low
		status, err := DecodeGrowattBMSTypedReadOnlyStatus(input)
		if err != nil {
			t.Fatalf("low byte %d: %v", state.low, err)
		}
		if status.OperatingState != state.want {
			t.Fatalf("low byte %d decoded %q", state.low, status.OperatingState)
		}
	}

	input := validGrowattBMSTypedReadOnlyInput()
	input.Slices[1].Words[6] = 0
	input.Slices[1].Words[13] = 3300
	input.Slices[1].Words[14] = 4400
	input.Slices[2].Words[5] = 70
	input.Slices[2].Words[6] = 80
	status, err := DecodeGrowattBMSTypedReadOnlyStatus(input)
	if err != nil {
		t.Fatal(err)
	}
	if status.OperatingState != BMSStateSoftStarting ||
		status.OperatingState == BMSStateCharging ||
		status.OperatingState == BMSStateStandby ||
		status.RemainingCapacityAmpHours != 33 ||
		status.FullChargeCapacityAmpHours != 44 ||
		status.CumulativeChargeAmpHours != 7 ||
		status.CumulativeDischargeAmpHours != 8 ||
		status.OutboundAllowed() {
		t.Fatalf("status=%#v", status)
	}
	native := status.NativeObservation().Slices()
	if native[1].Words[6] != 0 || native[1].Words[13] != 3300 || native[1].Words[14] != 4400 ||
		native[2].Words[5] != 70 || native[2].Words[6] != 80 {
		t.Fatal("native capacity observation was replaced")
	}

	for _, state := range states {
		withFlags := validGrowattBMSTypedReadOnlyInput()
		withFlags.Slices[1].Words[6] = state.low | 0xfc
		got, err := DecodeGrowattBMSTypedReadOnlyStatus(withFlags)
		if err != nil || got.OperatingState != state.want || !bmsFlagSet(got.StatusWords.Flags, 0x0013, 2, "error_byte_valid") {
			t.Fatalf("word %#x status=%#v err=%v", withFlags.Slices[1].Words[6], got, err)
		}
	}
}

func TestGrowattBMSTypedStatusRetainsNativeObservation(t *testing.T) {
	input := validGrowattBMSTypedReadOnlyInput()
	status, err := DecodeGrowattBMSTypedReadOnlyStatus(input)
	if err != nil {
		t.Fatal(err)
	}
	native := status.NativeObservation()
	if native.UnitID() != input.UnitID || native.Revision() != input.Revision || len(native.Slices()) != len(input.Slices) {
		t.Fatalf("native observation = %#v", native)
	}
	nativeSlices := native.Slices()
	nativeSlices[0].Words[0] ^= 0xffff
	if status.NativeObservation().Slices()[0].Words[0] != input.Slices[0].Words[0] {
		t.Fatal("native observation aliases typed status")
	}
}

func validGrowattBMSTypedReadOnlyInput() BMSReadOnlyInput {
	input := validGrowattBMSReadOnlyInput()
	input.Slices[0].Words = []uint16{0x0102, 0x0304, 0, 0, 0, 0, 0}
	input.Slices[1].Words = []uint16{
		0x0204, 0x0301, 0, 0,
		0, 0, 0x0002, 0,
		75, 5200, 0xff9c, 25,
		0, 3200, 5000, 0,
		0, 110, 0x0300, 0,
		0, 0, 0, 0,
		0, 0, 0, 0, 32,
	}
	input.Slices[2].Words = []uint16{100, 123, 3300, 0, 512, 5, 6, 0, 0, 0x8001, 0, 0}
	return input
}
