package growatt

import (
	"maps"
	"reflect"
	"slices"
	"testing"
)

func TestGrowattBMSStatusWordsNamedConditions(t *testing.T) {
	for _, entry := range growattBMSConditionWords {
		for index, name := range entry.names {
			t.Run(name, func(t *testing.T) {
				input := validGrowattBMSTypedReadOnlyInput()
				bit := uint8(index)
				growattBMSSetWord(&input, entry.offset, uint16(1)<<bit)
				status, err := DecodeGrowattBMSTypedReadOnlyStatus(input)
				if err != nil {
					t.Fatal(err)
				}
				var set []BMSNamedBit
				for _, condition := range status.StatusWords.Conditions {
					if condition.Set {
						set = append(set, condition)
					}
				}
				want := []BMSNamedBit{{entry.offset, bit, name, true}}
				if !slices.Equal(set, want) {
					t.Fatalf("set conditions = %+v, want %+v", set, want)
				}
			})
		}
	}
}

func TestGrowattBMSErrorValidityFlagIsSeparateFromOperatingState(t *testing.T) {
	for _, test := range []struct {
		name string
		word uint16
		set  bool
	}{
		{"valid", 0x0006, true},
		{"invalid", 0x0002, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			input := validGrowattBMSTypedReadOnlyInput()
			growattBMSSetWord(&input, 0x0013, test.word)
			const rawError = 0x8731
			growattBMSSetWord(&input, 0x0014, rawError)
			status, err := DecodeGrowattBMSTypedReadOnlyStatus(input)
			if err != nil {
				t.Fatal(err)
			}
			if status.OperatingState != BMSStateCharging {
				t.Fatalf("operating state = %q, want charging", status.OperatingState)
			}
			want := BMSNamedBit{Offset: 0x0013, Bit: 2, Name: "error_byte_valid", Set: test.set}
			errorCondition := slices.ContainsFunc(status.StatusWords.Conditions, func(condition BMSNamedBit) bool {
				return condition.Offset == 0x0014
			})
			if !slices.Contains(status.StatusWords.Flags, want) || errorCondition {
				t.Fatalf("flags %#v, conditions %#v, want flag %#v and no error interpretation", status.StatusWords.Flags, status.StatusWords.Conditions, want)
			}
			if raw, ok := bmsRawWord(status.StatusWords.RawWords, 0x0014); !ok || raw.Word != rawError {
				t.Fatalf("raw error word %#v, want %#04x", raw, rawError)
			}
		})
	}
	withoutStatus := make([]uint16, 0x0013-0x000d)
	if got := growattBMSStatusWords(map[uint16][]uint16{0x000d: withoutStatus}); len(got.Flags) != 0 {
		t.Fatalf("missing status word produced %#v", got.Flags)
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
	if len(status.StatusWords.Conditions) != 14+16+11 {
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
			if err != nil || !slices.Equal(growattIndependentConditions(status.StatusWords.Conditions), tc.want) {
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
			if got := growattIndependentConditions(growattBMSStatusWords(words).Conditions); !slices.Equal(got, tc.want) {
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
	growattBMSSetWord(&input, 0x0022, 0x8005)
	growattBMSSetWord(&input, 0x0108, 0x8200)
	status, err := DecodeGrowattBMSTypedReadOnlyStatus(input)
	if err != nil {
		t.Fatal(err)
	}
	want := []BMSRawBit{
		{Offset: 0x0022, Bit: 0, Word: 0x8005},
		{Offset: 0x0022, Bit: 2, Word: 0x8005},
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

func TestGrowattBMSStatusWordsDocumentedWarningAndFaultCoverage(t *testing.T) {
	input := validGrowattBMSTypedReadOnlyInput()
	growattBMSSetWord(&input, 0x0022, 0x4000|1<<1|1<<5|1<<13)
	growattBMSSetWord(&input, 0x0107, 1<<15)
	growattBMSSetWord(&input, 0x0108, 1<<8|1<<10|1<<15)
	growattBMSSetWord(&input, 0x0013, 0x0006)
	growattBMSSetWord(&input, 0x0014, 0x8101)
	growattBMSSetWord(&input, 0x0024, 0x8001)
	status, err := DecodeGrowattBMSTypedReadOnlyStatus(input)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []BMSNamedBit{
		{0x0022, 1, "cell_undervoltage_warning", true},
		{0x0022, 2, "pack_overvoltage_warning", false},
		{0x0022, 5, "charge_overcurrent_warning", true},
		{0x0022, 13, "low_pack_voltage_shutdown_warning", true},
		{0x0107, 0, "external_can_communication_fault", false},
		{0x0107, 15, "temperature_sample_missing_fault", true},
		{0x0108, 8, "discharge_mosfet_open_fault", true},
		{0x0108, 9, "mosfet_overtemperature_protection", false},
		{0x0108, 10, "mosfet_overtemperature_warning", true},
	} {
		if !slices.Contains(status.StatusWords.Conditions, want) {
			t.Errorf("missing condition %+v", want)
		}
	}
	if status.OperatingState != BMSStateCharging || !bmsFlagSet(status.StatusWords.Flags, 0x0013, 2, "error_byte_valid") {
		t.Errorf("valid error byte changed the charging observation: %s %+v", status.OperatingState, status.StatusWords.Flags)
	}
	counts := make(map[uint16]int)
	for _, condition := range status.StatusWords.Conditions {
		counts[condition.Offset]++
	}
	if want := map[uint16]int{0x0022: 14, 0x0107: 16, 0x0108: 11}; !maps.Equal(counts, want) {
		t.Errorf("conditions by offset = %#v, want %#v", counts, want)
	}
	for offset, expected := range map[uint16]uint16{0x0014: 0x8101, 0x0024: 0x8001} {
		word, ok := bmsRawWord(status.StatusWords.RawWords, offset)
		if !ok || word.Word != expected {
			t.Errorf("raw error at %#04x = %#04x, want %#04x", offset, word.Word, expected)
		}
	}
}

func TestGrowattBMSStatusWordsKeepsUnqualifiedVoltageBitsNative(t *testing.T) {
	for _, chemistry := range []uint16{0x8000, 0xc000} {
		words := make([]uint16, 0x0022-0x000d+1)
		words[len(words)-1] = chemistry | 1<<1 | 1<<10
		status := growattBMSStatusWords(map[uint16][]uint16{0x000d: words})
		if len(status.Conditions) != 10 || !slices.Contains(status.Conditions, BMSNamedBit{0x0022, 10, "mosfet_overtemperature_warning", true}) {
			t.Errorf("chemistry %#04x gave conditions %+v", chemistry, status.Conditions)
		}
		if !slices.Contains(status.RawBits, BMSRawBit{0x0022, 1, chemistry | 1<<1 | 1<<10}) {
			t.Errorf("chemistry %#04x lost the unqualified voltage bit %+v", chemistry, status.RawBits)
		}
	}
}

func growattIndependentConditions(conditions []BMSNamedBit) []BMSNamedBit {
	var independent []BMSNamedBit
	for _, condition := range conditions {
		switch condition.Name {
		case "cell_overvoltage_warning", "mosfet_overtemperature_protection":
			independent = append(independent, condition)
		}
	}
	return independent
}
