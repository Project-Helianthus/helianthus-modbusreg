package growatt

// BMSNamedBit is one documented bit of a BMS status word.
type BMSNamedBit struct {
	Offset uint16
	Bit    uint8
	Name   string
	Set    bool
}

// BMSRawBit is a set bit whose meaning or applicability is unresolved.
// Offset and Bit keep its position in the original register word.
type BMSRawBit struct {
	Offset uint16
	Bit    uint8
	Word   uint16
}

// BMSScaledWord is one extension word the BMS contract gives a scale and unit.
type BMSScaledWord struct {
	Offset uint16
	Name   string
	Unit   string
	Scale  float64
	Raw    uint16
	Value  float64
}

// BMSRawWord is one native word kept by offset. Name is empty when the
// contract does not name the word.
type BMSRawWord struct {
	Offset uint16
	Name   string
	Word   uint16
}

// BMSStatusWords is the warning, protection, error, status, capability,
// topology and extension view of one typed BMS observation.
// Conditions holds observed, applicable warnings, protection and extension
// faults with documented state encodings. Flags includes Error byte validity.
// RawWords keeps the original condition, status and error words.
type BMSStatusWords struct {
	Conditions     []BMSNamedBit
	Flags          []BMSNamedBit
	BatteryID      uint16
	BatteryIDOK    bool
	ExtensionWords []BMSScaledWord
	RawBits        []BMSRawBit
	RawWords       []BMSRawWord
}

// The Growatt 1xSxxP ESS V2.02 Warning Code and FaultCodeTab1/2 tables
// define clear at 0 and the named condition at 1 for these bits.
var growattBMSConditionWords = []struct {
	offset uint16
	names  []string
}{
	{0x0022, []string{
		"cell_overvoltage_warning", "cell_undervoltage_warning",
		"pack_overvoltage_warning", "pack_undervoltage_warning",
		"discharge_overcurrent_warning", "charge_overcurrent_warning",
		"discharge_overtemperature_warning", "discharge_undertemperature_warning",
		"charge_overtemperature_warning", "charge_undertemperature_warning",
		"mosfet_overtemperature_warning", "ambient_overtemperature_warning",
		"ambient_undertemperature_warning", "low_pack_voltage_shutdown_warning",
	}},
	{0x0107, []string{
		"external_can_communication_fault", "internal_can_communication_fault",
		"low_state_of_charge_level_one_fault", "low_state_of_charge_level_two_fault",
		"short_circuit_fault", "precharge_fault",
		"external_rs485_communication_fault", "internal_serial_communication_fault",
		"leakage_current_fault", "frontend_chip_fault",
		"main_power_supply_fault", "sensor_power_supply_fault",
		"eeprom_fault", "real_time_clock_fault", "cell_missing_fault", "temperature_sample_missing_fault",
	}},
	{0x0108, []string{
		"pack_voltage_sample_fault", "pack_current_sample_fault", "load_voltage_sample_fault",
		"external_flash_fault", "calibration_parameter_load_fault",
		"charge_mosfet_close_fault", "charge_mosfet_open_fault",
		"discharge_mosfet_close_fault", "discharge_mosfet_open_fault",
		"mosfet_overtemperature_protection", "mosfet_overtemperature_warning",
	}},
}

// bmsExtensionRow is one extension word. Num and Den are the scale as a
// rational multiplier. Opaque rows have no scale.
type bmsExtensionRow struct {
	Offset uint16
	Name   string
	Unit   string
	Num    uint16
	Den    uint16
	Opaque bool
}

// growattBMSExtensionRows publishes the extension words the BMS page defines.
// Scaled rows are the typed extension meanings. Opaque rows stay native.
var growattBMSExtensionRows = []bmsExtensionRow{
	{0x0100, "continuous_charge_time", "s", 1, 1, false},
	{0x0101, "current_cycle_charge_capacity", "Ah", 1, 10, false},
	{0x0102, "average_cell_voltage", "mV", 1, 1, false},
	{0x0103, "", "", 0, 0, true},
	{0x0104, "floating_pack_voltage", "V", 1, 10, false},
	{0x0105, "cumulative_charge_capacity", "Ah", 1, 10, false},
	{0x0106, "cumulative_discharge_capacity", "Ah", 1, 10, false},
	{0x0107, "", "", 0, 0, true},
	{0x0108, "", "", 0, 0, true},
	{0x0109, "cell_balance", "", 0, 0, true},
	{0x010A, "", "", 0, 0, true},
	{0x010B, "", "", 0, 0, true},
	{0x010D, "", "", 0, 0, true},
	{0x010E, "", "", 0, 0, true},
}

// growattBMSScaledValue is declared beside growattBMSExtensionRows. A row
// stores the scale as Num/Den so a tenth is division by ten, matching the
// existing typed BMS fields.
func growattBMSScaledValue(word uint16, row bmsExtensionRow) float64 {
	return float64(word) * float64(row.Num) / float64(row.Den)
}

// growattBMSBatteryID is declared beside the 0x001F bits 8 through 13 row.
// Those bits are one battery-id field, which a single bit row cannot express.
func growattBMSBatteryID(word uint16) uint16 {
	return (word >> 8) & 0x3f
}

// growattBMSCellBalanceSet is declared beside the 0x0109 row. Each bit is the
// documented per-cell off/on state in native bit order.
func growattBMSCellBalanceSet(word uint16, bit uint8) bool {
	return word&(1<<bit) != 0
}

func growattBMSStatusWords(wordsByOffset map[uint16][]uint16) BMSStatusWords {
	status := wordsByOffset[0x000d]
	extension := wordsByOffset[0x0100]
	tail := wordsByOffset[0x010d]
	var out BMSStatusWords
	for index, word := range status {
		out.RawWords = append(out.RawWords, BMSRawWord{Offset: 0x000d + uint16(index), Word: word})
	}
	if len(status) > 0x001f-0x000d {
		word := status[0x001f-0x000d]
		out.BatteryID = growattBMSBatteryID(word)
		out.BatteryIDOK = true
		for _, bit := range []uint8{14, 15} {
			out.Flags = append(out.Flags, BMSNamedBit{Offset: 0x001F, Bit: bit, Name: "reserved", Set: word&(1<<bit) != 0})
		}
		for bit := uint8(0); bit <= 7; bit++ {
			if word&(1<<bit) != 0 {
				out.RawBits = append(out.RawBits, BMSRawBit{Offset: 0x001F, Bit: bit, Word: word})
			}
		}
	}
	if word, observed := growattBMSWordAt(status, extension, tail, 0x0013); observed {
		out.Flags = append(out.Flags, BMSNamedBit{Offset: 0x0013, Bit: 2, Name: "error_byte_valid", Set: word&(1<<2) != 0})
	}
	for _, entry := range growattBMSConditionWords {
		if word, observed := growattBMSWordAt(status, extension, tail, entry.offset); observed {
			out.appendConditionWord(entry.offset, word, entry.names)
		}
	}
	if len(extension) > 0x0109-0x0100 {
		word := extension[0x0109-0x0100]
		for bit := uint8(0); bit < 16; bit++ {
			out.Flags = append(out.Flags, BMSNamedBit{Offset: 0x0109, Bit: bit, Name: "cell_balance", Set: growattBMSCellBalanceSet(word, bit)})
		}
	}
	for _, row := range growattBMSExtensionRows {
		word, _ := growattBMSWordAt(status, extension, tail, row.Offset)
		if row.Opaque {
			out.RawWords = append(out.RawWords, BMSRawWord{Offset: row.Offset, Name: row.Name, Word: word})
			continue
		}
		out.ExtensionWords = append(out.ExtensionWords, BMSScaledWord{
			Offset: row.Offset, Name: row.Name, Unit: row.Unit, Scale: float64(row.Num) / float64(row.Den), Raw: word, Value: growattBMSScaledValue(word, row),
		})
	}
	return out
}

func (out *BMSStatusWords) appendConditionWord(offset, word uint16, names []string) {
	raw := word
	firstBit := 0
	if offset == 0x0022 {
		// Voltage warnings use the qualified LFP and ternary-lithium
		// branch. Later warnings have no individual chemistry qualifier.
		chemistry := word >> 14
		if chemistry >= 2 {
			firstBit = 4
		}
		if chemistry < 3 {
			raw &^= 0xc000
		}
	}
	for index, name := range names[firstBit:] {
		bit := uint8(firstBit + index)
		out.Conditions = append(out.Conditions, BMSNamedBit{Offset: offset, Bit: bit, Name: name, Set: word&(1<<bit) != 0})
		raw &^= 1 << bit
	}
	for bit := uint8(0); bit < 16; bit++ {
		if raw&(1<<bit) != 0 {
			out.RawBits = append(out.RawBits, BMSRawBit{Offset: offset, Bit: bit, Word: word})
		}
	}
}

func growattBMSWordAt(status, extension, tail []uint16, offset uint16) (uint16, bool) {
	switch {
	case offset >= 0x000d && int(offset-0x000d) < len(status):
		return status[offset-0x000d], true
	case offset >= 0x0100 && int(offset-0x0100) < len(extension):
		return extension[offset-0x0100], true
	case offset >= 0x010d && int(offset-0x010d) < len(tail):
		return tail[offset-0x010d], true
	default:
		return 0, false
	}
}
