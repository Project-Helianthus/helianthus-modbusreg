package huawei

import (
	"sort"
	"strconv"
	"strings"

	modbusreg "github.com/Project-Helianthus/helianthus-modbusreg"
)

const huaweiBatteryFieldKey = "storage."

type huaweiBatteryPlan struct {
	prefix string
	groups []catalogGroup
	fields []catalogField
	states map[uint16]map[uint16]string
	signs  map[uint16]PowerSign
}

func huaweiBatteryOffset(offset int) bool {
	return offset >= 37000 && offset <= 37068 || offset >= 37741 && offset <= 37786 ||
		offset >= 37920 && offset <= 37925 || offset >= 38200 && offset <= 38463
}

// Numeric and native-only words come from the selected card. Packing only
// touches contiguous documented words; text, including identity, is not read.
func huaweiBuildBatteryPlan(file catalogRegisterFile, prefix string) huaweiBatteryPlan {
	source := batterySignSource{file.Card, file.Edition}
	plan := huaweiBatteryPlan{prefix: prefix, states: huaweiBatteryLabels(file.Card), signs: huaweiInverterBatteryUnitSigns[source]}
	extents := map[uint16]catalogField{}
	for _, row := range file.Rows {
		if row.Offset == nil || !huaweiBatteryOffset(*row.Offset) || row.Endpoint != "inverter" || row.Access != "RO" {
			continue
		}
		if row.Class != "conditional" && row.Class != "reviewed" && row.Class != "raw-only" {
			continue
		}
		width, signed, ok := catalogWordShape(row.Type)
		if !ok || width != row.Quantity {
			continue
		}
		offset := uint16(*row.Offset)
		field := catalogField{offset: offset, width: uint16(width), signed: signed}
		extents[offset] = field
		if row.Decode == nil || row.Class == "raw-only" || (offset == 37006 && len(plan.states[offset]) == 0) {
			continue
		}
		field.exponent, ok = catalogScale(row.Decode.Gain)
		if ok {
			field.name = huaweiBatteryFieldKey + strconv.Itoa(*row.Offset)
			field.unit = catalogPhysicalUnit(row.Decode.Unit)
			plan.fields = append(plan.fields, field)
		}
	}
	words := make([]catalogField, 0, len(extents))
	for _, field := range extents {
		if field.offset < 38452 {
			words = append(words, field)
		}
	}
	plan.groups = catalogPack(words)
	// A temperature refusal for one pack must not hide the other packs’ rows.
	for offset := uint16(38452); offset <= 38463; offset += 2 {
		words = words[:0]
		for _, address := range []uint16{offset, offset + 1} {
			if field, ok := extents[address]; ok {
				words = append(words, field)
			}
		}
		plan.groups = append(plan.groups, catalogPack(words)...)
	}
	sort.Slice(plan.fields, func(i, j int) bool { return plan.fields[i].offset < plan.fields[j].offset })
	return plan
}

func huaweiBatteryLabels(card string) map[uint16]map[uint16]string {
	idle := map[uint16]string{0: "offline", 1: "idle", 2: "running", 3: "fault", 4: "sleep"}
	switch card {
	case "L-V200", "LB-C00", "LB-C10", "LC", "MA-C00":
		mode := map[uint16]string{0: "inactive_or_not_applicable", 7: "remote_self_consumption"}
		if card != "LB-C10" {
			mode[3] = "fixed_charge_discharge"
		}
		return map[uint16]map[uint16]string{37000: idle, 37006: mode, 37741: idle, 37762: idle}
	case "MA-V200":
		idle[1] = "standby"
		return map[uint16]map[uint16]string{37000: idle, 37741: idle, 37762: idle}
	case "SUN-V300":
		return map[uint16]map[uint16]string{37000: idle}
	}
	return nil
}

func (p huaweiBatteryPlan) appendSteps(steps []SUN2000ReadStep, unit uint8) []SUN2000ReadStep {
	for _, group := range p.groups {
		steps = append(steps, SUN2000ReadStep{Function: uint8(modbusreg.FunctionReadHoldingRegisters), UnitID: unit,
			Offset: group.offset, Quantity: group.quantity})
	}
	return steps
}

func (p huaweiBatteryPlan) appendFacts(facts []SUN2000Fact, groups []SUN2000GroupReading) []SUN2000Fact {
	for _, field := range p.fields {
		facts = append(facts, p.fact(field, groups))
	}
	return facts
}

func (p huaweiBatteryPlan) fact(field catalogField, groups []SUN2000GroupReading) SUN2000Fact {
	fact := SUN2000Fact{Key: p.prefix + field.name, Unit: field.unit, Availability: FactUnknown, Grade: GradeUnknown}
	group, words, ok := catalogFieldWords(field, groups)
	if !ok {
		return fact
	}
	fact.Cycle, fact.Retained = group.Cycle, group.Retained
	raw, ok := catalogDecodeWord(field, words)
	// The battery offsets also answer zero where there is no battery.
	if !ok || raw == 0 && !huaweiBatteryZeroIsValue(field.offset, group.Cycle, groups) {
		return fact
	}
	if labels := p.states[field.offset]; labels != nil {
		fact.State = labels[uint16(raw)]
		if fact.State == "" {
			return fact
		}
	}
	fact.Value = Decimal{Coefficient: raw, Exponent: field.exponent}
	if field.unit == "W" && field.signed {
		fact.PowerSign = p.signs[field.offset]
	}
	fact.Availability, fact.Grade = FactValue, GradeHypothesis
	return fact
}

// huaweiBatteryZeroIsValue reports whether a zero word at a battery offset is
// a value: the running state of its storage unit, read in the same cycle, says
// that a battery is there. A system word needs one of the two units, and a pack
// word also needs a word of that pack that is not zero.
func huaweiBatteryZeroIsValue(offset uint16, cycle uint64, groups []SUN2000GroupReading) bool {
	unit, pack := huaweiBatteryPosition(offset)
	switch {
	case unit == 0:
		return huaweiStorageUnitRunning(1, cycle, groups) || huaweiStorageUnitRunning(2, cycle, groups)
	case !huaweiStorageUnitRunning(unit, cycle, groups):
		return false
	case pack == 0:
		return true
	}
	for _, group := range groups {
		if group.Outcome != SUN2000GroupAnswered || group.Cycle != cycle {
			continue
		}
		for index, word := range group.Words {
			u, p := huaweiBatteryPosition(group.Offset + uint16(index))
			if word != 0 && u == unit && p == pack {
				return true
			}
		}
	}
	return false
}

// huaweiBatteryPosition returns the storage unit of a battery offset, 0 for a
// system word, and the pack of the unit, 0 for a word of no pack.
func huaweiBatteryPosition(offset uint16) (unit, pack int) {
	var index int
	switch {
	case offset >= 38452:
		index = int(offset-38452) / 2
	case offset >= 38200:
		index = int(offset-38200) / 42
	case offset >= 37920:
		index = int(offset - 37920)
	case offset >= 37758 || offset >= 37046 && offset <= 37065:
		return 0, 0
	case offset >= 37741:
		return 2, 0
	default:
		return 1, 0
	}
	return index/3 + 1, index%3 + 1
}

// huaweiStorageUnitRunning reports whether the running-state word of a storage
// unit was read in the cycle and is not zero, which is offline.
func huaweiStorageUnitRunning(unit int, cycle uint64, groups []SUN2000GroupReading) bool {
	state := catalogField{offset: 37000}
	if unit == 2 {
		state.offset = 37741
	}
	group, words, ok := catalogFieldWords(state, groups)
	return ok && group.Cycle == cycle && words[0] != 0
}

func huaweiBatteryPlanFor(decision *SUN2000CatalogDecision) huaweiBatteryPlan {
	row, selected := decision.Row()
	if !selected {
		return huaweiBatteryPlan{}
	}
	profiles, _ := CatalogMonitoringProfiles()
	for _, profile := range profiles {
		if profile.Card() == row.Card && len(profile.battery.fields) != 0 {
			return profile.battery
		}
	}
	return huaweiBatteryPlan{}
}

func huaweiHasBatteryFacts(facts []SUN2000Fact) bool {
	for _, fact := range facts {
		if fact.Availability == FactValue && strings.Contains(fact.Key, "."+huaweiBatteryFieldKey) {
			return true
		}
	}
	return false
}
