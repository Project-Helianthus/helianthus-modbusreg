package growatt

import (
	"reflect"
	"testing"
)

func TestGrowattBMSStatusWordsNamedConditions(t *testing.T) {
	for _, row := range growattBMSConditionRows {
		input := validGrowattBMSTypedReadOnlyInput()
		word := uint16(1) << row.Bit
		growattBMSSetWord(&input, row.Offset, word)
		status, err := DecodeGrowattBMSTypedReadOnlyStatus(input)
		if err != nil {
			t.Fatalf("bit %s: %v", row.Name, err)
		}
		found := false
		for _, condition := range status.StatusWords.Conditions {
			if condition.Offset == row.Offset && condition.Bit == row.Bit && condition.Name == row.Name && condition.Set {
				found = true
			}
			if condition.Set && (condition.Offset != row.Offset || condition.Bit != row.Bit) {
				t.Fatalf("bit %s also set %#v", row.Name, condition)
			}
		}
		if !found {
			t.Fatalf("bit %s was not named", row.Name)
		}
	}
}

func TestGrowattBMSStatusWordsFlagsExtensionAndRawBit(t *testing.T) {
	input := validGrowattBMSTypedReadOnlyInput()
	input.Slices[1].Words[0x001f-0x000d] = 0x4000
	input.Slices[2].Words[0x0109-0x0100] = 0x0008
	status, err := DecodeGrowattBMSTypedReadOnlyStatus(input)
	if err != nil {
		t.Fatal(err)
	}
	if !status.StatusWords.BatteryIDOK || status.StatusWords.BatteryID != 0 {
		t.Fatalf("battery id %#v", status.StatusWords)
	}
	if !bmsFlagSet(status.StatusWords.Flags, 0x001F, 14, "reserved") || bmsFlagSet(status.StatusWords.Flags, 0x001F, 15, "reserved") {
		t.Fatalf("reserved flags %#v", status.StatusWords.Flags)
	}
	if !bmsFlagSet(status.StatusWords.Flags, 0x0109, 3, "cell_balance") || bmsFlagSet(status.StatusWords.Flags, 0x0109, 0, "cell_balance") {
		t.Fatalf("balance flags %#v", status.StatusWords.Flags)
	}
	want := map[uint16]struct {
		name, unit string
		value      float64
	}{
		0x0100: {"continuous_charge_time", "s", 100},
		0x0101: {"current_cycle_charge_capacity", "Ah", 12.3},
		0x0102: {"average_cell_voltage", "mV", 3300},
		0x0104: {"floating_pack_voltage", "V", 51.2},
		0x0105: {"cumulative_charge_capacity", "Ah", 0.5},
		0x0106: {"cumulative_discharge_capacity", "Ah", 0.6},
	}
	for _, word := range status.StatusWords.ExtensionWords {
		expected, ok := want[word.Offset]
		if !ok {
			t.Fatalf("unexpected extension %#v", word)
		}
		if word.Name != expected.name || word.Unit != expected.unit || word.Value != expected.value {
			t.Fatalf("extension %#v want %#v", word, expected)
		}
		delete(want, word.Offset)
	}
	if len(want) != 0 {
		t.Fatalf("missing extensions %#v", want)
	}
	input = validGrowattBMSTypedReadOnlyInput()
	input.Slices[1].Words[0x0012-0x000d] = 0x0001
	status, err = DecodeGrowattBMSTypedReadOnlyStatus(input)
	if err != nil {
		t.Fatal(err)
	}
	if len(status.StatusWords.Conditions) != len(growattBMSConditionRows) {
		t.Fatal("undefined bit became a condition")
	}
	raw, ok := bmsRawWord(status.StatusWords.RawWords, 0x0012)
	if !ok || raw.Word != 1 {
		t.Fatalf("undefined bit raw=%#v", status.StatusWords.RawWords)
	}
	if status.OperatingState != BMSStateCharging || status.SOCPercent != 75 {
		t.Fatal("status words replaced the typed observation")
	}
}

func TestGrowattBMSStatusWordsRejectMalformedBase(t *testing.T) {
	input := validGrowattBMSTypedReadOnlyInput()
	input.UnitID = 0
	status, err := DecodeGrowattBMSTypedReadOnlyStatus(input)
	if err == nil || !reflect.DeepEqual(status, BMSTypedReadOnlyStatus{}) {
		t.Fatalf("status=%#v err=%v", status, err)
	}
}

func growattBMSSetWord(input *BMSReadOnlyInput, offset, word uint16) {
	switch {
	case offset >= 0x000d && int(offset-0x000d) < len(input.Slices[1].Words):
		input.Slices[1].Words[offset-0x000d] = word
	case offset >= 0x0100 && int(offset-0x0100) < len(input.Slices[2].Words):
		input.Slices[2].Words[offset-0x0100] = word
	case offset >= 0x010d && int(offset-0x010d) < len(input.Slices[3].Words):
		input.Slices[3].Words[offset-0x010d] = word
	}
}

func bmsFlagSet(flags []BMSNamedBit, offset uint16, bit uint8, name string) bool {
	for _, flag := range flags {
		if flag.Offset == offset && flag.Bit == bit && flag.Name == name {
			return flag.Set
		}
	}
	return false
}

func bmsRawWord(words []BMSRawWord, offset uint16) (BMSRawWord, bool) {
	for _, word := range words {
		if word.Offset == offset {
			return word, true
		}
	}
	return BMSRawWord{}, false
}

func TestGrowattBMSStatusWordsQualifiedWarningAndProtection(t *testing.T) {
	for _, tc := range []struct {
		name            string
		base, extension uint16
		want            []BMSNamedBit
	}{
		{"base warning", 0x0001, 0, []BMSNamedBit{
			{0x0022, 0, "cell_overvoltage_warning", true},
			{0x0108, 9, "mosfet_overtemperature_protection", false},
		}},
		{"extension protection", 0, 0x0200, []BMSNamedBit{
			{0x0022, 0, "cell_overvoltage_warning", false},
			{0x0108, 9, "mosfet_overtemperature_protection", true},
		}},
		{"simultaneous with opaque bits", 0x0001, 0x8200, []BMSNamedBit{
			{0x0022, 0, "cell_overvoltage_warning", true},
			{0x0108, 9, "mosfet_overtemperature_protection", true},
		}},
		{"ternary lithium warning", 0x4001, 0, []BMSNamedBit{
			{0x0022, 0, "cell_overvoltage_warning", true},
			{0x0108, 9, "mosfet_overtemperature_protection", false},
		}},
		{"unqualified chemistry with zero warning bit", 0x8000, 0, []BMSNamedBit{
			{0x0108, 9, "mosfet_overtemperature_protection", false},
		}},
		{"reserved chemistry with set warning bit", 0xc001, 0x0200, []BMSNamedBit{
			{0x0108, 9, "mosfet_overtemperature_protection", true},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := validGrowattBMSTypedReadOnlyInput()
			growattBMSSetWord(&input, 0x0022, tc.base)
			growattBMSSetWord(&input, 0x0108, tc.extension)
			status, err := DecodeGrowattBMSTypedReadOnlyStatus(input)
			if err != nil || !reflect.DeepEqual(status.StatusWords.Conditions, tc.want) {
				t.Fatalf("conditions expected=%+v observed=%+v error=%v", tc.want, status.StatusWords.Conditions, err)
			}
			for offset, want := range map[uint16]uint16{0x0022: tc.base, 0x0108: tc.extension} {
				got, ok := bmsRawWord(status.StatusWords.RawWords, offset)
				if !ok || got.Word != want {
					t.Fatalf("raw word at %#04x expected=%#04x observed=%+v", offset, want, got)
				}
				t.Logf("raw word at %#04x expected=%#04x observed=%#04x", offset, want, got.Word)
			}
			t.Logf("conditions expected=%+v observed=%+v", tc.want, status.StatusWords.Conditions)
		})
	}
}

func TestGrowattBMSStatusWordsRequireObservedConditionWord(t *testing.T) {
	for _, tc := range []struct {
		name            string
		base, extension int
		want            []BMSNamedBit
	}{
		{"absent", 0, 0, nil},
		{"short words", 0x0022 - 0x000d, 0x0108 - 0x0100, nil},
		{"base only", 29, 0, []BMSNamedBit{{0x0022, 0, "cell_overvoltage_warning", false}}},
		{"extension only", 0, 12, []BMSNamedBit{{0x0108, 9, "mosfet_overtemperature_protection", false}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			words := map[uint16][]uint16{0x000d: make([]uint16, tc.base), 0x0100: make([]uint16, tc.extension)}
			if got := growattBMSStatusWords(words).Conditions; !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("conditions expected=%+v observed=%+v", tc.want, got)
			}
		})
	}
}

func TestGrowattBMSStatusWordsRejectMissingOrInvalidSlices(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*BMSReadOnlyInput)
	}{
		{"missing extension", func(input *BMSReadOnlyInput) { input.Slices = append(input.Slices[:2], input.Slices[3]) }},
		{"short warning slice", func(input *BMSReadOnlyInput) { input.Slices[1].Words = input.Slices[1].Words[:21] }},
		{"short extension slice", func(input *BMSReadOnlyInput) { input.Slices[2].Words = input.Slices[2].Words[:8] }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := validGrowattBMSTypedReadOnlyInput()
			tc.mutate(&input)
			status, err := DecodeGrowattBMSTypedReadOnlyStatus(input)
			if err == nil || !reflect.DeepEqual(status, BMSTypedReadOnlyStatus{}) {
				t.Fatalf("invalid slices yielded status=%+v error=%v", status, err)
			}
		})
	}
}

func TestGrowattStatusConditionsRetainUndecodedSetBits(t *testing.T) {
	input := validGrowattBMSTypedReadOnlyInput()
	growattBMSSetWord(&input, 0x0022, 0x0005)
	growattBMSSetWord(&input, 0x0108, 0x8200)
	status, err := DecodeGrowattBMSTypedReadOnlyStatus(input)
	if err != nil {
		t.Fatal(err)
	}
	want := []BMSRawBit{
		{Offset: 0x0022, Bit: 2, Word: 0x0005},
		{Offset: 0x0108, Bit: 15, Word: 0x8200},
	}
	var got []BMSRawBit
	for _, bit := range status.StatusWords.RawBits {
		if bit.Offset == 0x0022 || bit.Offset == 0x0108 {
			got = append(got, bit)
		}
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("raw condition bits = %+v, want %+v", got, want)
	}
}
