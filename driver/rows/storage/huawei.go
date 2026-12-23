package storage

import (
	"fmt"
	"math/big"
	"slices"
	"strconv"
	"strings"

	wire "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/rows/pv"
	"github.com/Project-Helianthus/helianthus-modbusreg/huawei"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/roweval"
)

type huaweiRow struct {
	offset, count uint16
	unit          string
	binding       pointBinding
}

var (
	huaweiSOC         = pointBinding{"storage.state.soc", "unit.ratio", "pack", affine(1, 100)}
	huaweiVoltage     = pointBinding{"storage.pack.voltage", "unit.volt", "pack", roweval.Convert{}}
	huaweiCurrent     = pointBinding{"storage.pack.current", "unit.ampere", "pack", roweval.Convert{}}
	huaweiTemperature = pointBinding{"storage.temperature.pack", "unit.kelvin", "pack", roweval.Convert{Numeric: &roweval.Affine{Num: 1, Den: 1, Add: normalizedDecimal("27315", -2)}}}
	huaweiCharge      = pointBinding{"storage.energy.charged", "unit.joule", "pack", affine(3600000, 1)}
	huaweiDischarge   = pointBinding{"storage.energy.discharged", "unit.joule", "pack", affine(3600000, 1)}
	huaweiCapacity    = pointBinding{"storage.energy.nominal_capacity", "unit.joule", "pack", affine(3600, 1)}
)

var huaweiBatteryRows = []huaweiRow{
	{37000, 1, "none", pointBinding{}},
	{37001, 2, "W", pointBinding{}},
	{37003, 1, "V", huaweiVoltage}, {37004, 1, "%", huaweiSOC},
	{37006, 1, "none", pointBinding{}}, {37007, 2, "W", pointBinding{}}, {37009, 2, "W", pointBinding{}},
	{37014, 1, "none", pointBinding{}},
	{37015, 2, "kWh", pointBinding{}}, {37017, 2, "kWh", pointBinding{}},
	{37021, 1, "A", huaweiCurrent}, {37022, 1, "℃", huaweiTemperature},
	{37025, 1, "mins", pointBinding{}},
	{37046, 2, "W", pointBinding{"storage.limit.charge_power", "unit.watt", "interface", roweval.Convert{}}},
	{37048, 2, "W", pointBinding{"storage.limit.discharge_power", "unit.watt", "interface", roweval.Convert{}}},
	{37066, 2, "kWh", huaweiCharge}, {37068, 2, "kWh", huaweiDischarge},
	{37741, 1, "none", pointBinding{}}, {37743, 2, "W", pointBinding{}},
	{37746, 2, "kWh", pointBinding{}}, {37748, 2, "kWh", pointBinding{}},
	{37750, 1, "V", huaweiVoltage}, {37751, 1, "A", huaweiCurrent}, {37752, 1, "℃", huaweiTemperature},
	{37753, 2, "kWh", huaweiCharge}, {37755, 2, "kWh", huaweiDischarge},
	{37758, 2, "Wh", huaweiCapacity}, {37760, 1, "%", huaweiSOC}, {37762, 1, "none", pointBinding{}},
	{37763, 1, "V", huaweiVoltage}, {37764, 1, "A", huaweiCurrent}, {37765, 2, "W", pointBinding{}},
	{37780, 2, "kWh", huaweiCharge}, {37782, 2, "kWh", huaweiDischarge},
	{37784, 2, "kWh", pointBinding{}}, {37786, 2, "kWh", pointBinding{}},
}

var huaweiPackRows = []huaweiRow{
	{28, 1, "none", pointBinding{}}, {29, 1, "%", huaweiSOC}, {33, 2, "kW", pointBinding{}},
	{35, 1, "V", huaweiVoltage}, {36, 1, "A", huaweiCurrent},
	{38, 2, "kWh", huaweiCharge}, {40, 2, "kWh", huaweiDischarge},
}

// HuaweiBatteryPoint retains the original reading and group receipt, with
// the storage unit and pack positions the caller resolves to its subjects.
// Fact is empty when the selected row only has raw words.
type HuaweiBatteryPoint struct {
	ChildUnit            uint8
	IdentifiedGeneration uint64
	StorageUnit, Pack    int
	Fact                 huawei.SUN2000Fact
	Group                huawei.ProviderGroupEvidence
}

func huaweiBatteryRow(a RegisterSelector) (huaweiRow, int, int, bool) {
	if a.Table != wire.HoldingRegisters {
		return huaweiRow{}, 0, 0, false
	}
	for _, row := range huaweiBatteryRows {
		if a.Offset == row.offset && a.Count == row.count {
			unit := 0
			switch {
			case a.Offset < 37046 || a.Offset == 37066 || a.Offset == 37068:
				unit = 1
			case a.Offset >= 37741 && a.Offset <= 37755:
				unit = 2
			}
			return row, unit, 0, true
		}
	}
	for unit := 1; unit <= 2; unit++ {
		for pack := 1; pack <= 3; pack++ {
			packIndex := (unit-1)*3 + pack - 1
			if a.Count == 1 && a.Offset == uint16(37920+packIndex) {
				return huaweiRow{a.Offset, 1, "none", pointBinding{}}, unit, pack, true
			}
			origin := uint16(38200 + 126*(unit-1) + 42*(pack-1))
			for _, row := range huaweiPackRows {
				row.offset += origin
				if a.Offset == row.offset && a.Count == row.count {
					return row, unit, pack, true
				}
			}
			max := uint16(38452 + 2*packIndex)
			if a.Count == 1 && (a.Offset == max || a.Offset == max+1) {
				return huaweiRow{a.Offset, 1, "℃", pointBinding{}}, unit, pack, true
			}
		}
	}
	return huaweiRow{}, 0, 0, false
}

// EvaluateHuaweiBattery maps the selected point in an admitted child reading.
// Retained samples serve native evidence and leave the existing candidate age
// intact. Unavailable samples cannot replace it.
func EvaluateHuaweiBattery(child huawei.ProviderChildObservation, a roweval.Acquired[RegisterSelector]) (HuaweiBatteryPoint, roweval.Evaluation, error) {
	row, unit, pack, ok := huaweiBatteryRow(a.Selector)
	if !ok || child.Reading.UnitID() != child.UnitID || !child.Reading.BatteryFactsAdmitted() {
		return HuaweiBatteryPoint{}, roweval.Evaluation{Reason: roweval.ReasonNoMatch}, nil
	}
	return evaluateHuaweiBatteryPoint(child.UnitID, child.IdentifiedGeneration, child.Reading.Facts(), child.Reading.Groups(), child.Groups, row, unit, pack, a)
}

func evaluateHuaweiBatteryPoint(childUnit uint8, generation uint64, facts []huawei.SUN2000Fact, readings []huawei.SUN2000GroupReading, groups []huawei.ProviderGroupEvidence, row huaweiRow, unit, pack int, a roweval.Acquired[RegisterSelector]) (HuaweiBatteryPoint, roweval.Evaluation, error) {
	suffix := ".storage." + strconv.Itoa(int(row.offset))
	for _, fact := range facts {
		if !strings.HasSuffix(fact.Key, suffix) {
			continue
		}
		p := HuaweiBatteryPoint{ChildUnit: childUnit, IdentifiedGeneration: generation, StorageUnit: unit, Pack: pack, Fact: fact}
		groupIndex := slices.IndexFunc(groups, func(g huawei.ProviderGroupEvidence) bool {
			return covers(g.Offset, g.Quantity, a.Selector) && g.Cycle == fact.Cycle && g.Retained == fact.Retained
		})
		if groupIndex < 0 {
			if fact.Availability != huawei.FactValue {
				return p, roweval.Evaluation{Reason: roweval.ReasonSentinel}, nil
			}
			return HuaweiBatteryPoint{}, roweval.Evaluation{Reason: roweval.ReasonNoMatch}, nil
		}
		p.Group = groups[groupIndex]
		for _, g := range readings {
			if g.Outcome != huawei.SUN2000GroupAnswered || len(g.Words) != int(g.Quantity) ||
				g.Offset != p.Group.Offset || g.Quantity != p.Group.Quantity || g.Cycle != p.Group.Cycle || g.Retained != p.Group.Retained {
				continue
			}
			start := int(row.offset - g.Offset)
			words := g.Words[start : start+int(row.count)]
			nativeUnit := fact.Unit
			if nativeUnit == "" {
				nativeUnit = row.unit
			}
			if fact.Availability != huawei.FactValue {
				native := huaweiRawWords(fact.Key, nativeUnit, words, a.Template.Evidence)
				native.Reason = roweval.ReasonSentinel
				return p, roweval.Evaluation{Native: native, Reason: roweval.ReasonSentinel}, nil
			}
			if row.offset == 37758 && fact.Value.Coefficient == 0 {
				p.Fact.Availability, p.Fact.Grade = huawei.FactUnknown, huawei.GradeUnknown
				const detail = "zero rated capacity placeholder"
				return p, roweval.Evaluation{
					Reason: roweval.ReasonSentinel, Detail: detail,
					Native: &roweval.Native{RowID: fact.Key, Unit: nativeUnit, Raw: 0, Disposition: detail,
						Reason: roweval.ReasonSentinel, Detail: detail, Evidence: slices.Clone(a.Template.Evidence)},
				}, nil
			}
			binding := row.binding
			switch row.offset {
			case 37000, 37741, 37762:
				binding = huaweiOperatingBinding(fact)
			case 37001, 37743:
				if fact.PowerSign == huawei.PowerPositiveCharging && fact.Unit == "W" {
					binding = pointBinding{"storage.pack.power", "unit.watt", "pack", roweval.Convert{}}
				}
			}
			if fact.Retained {
				binding = pointBinding{}
			}
			n := normalizedDecimal(strconv.FormatInt(fact.Value.Coefficient, 10), int32(fact.Value.Exponent))
			if binding.element == huaweiSOC.element {
				binding.convert.Hook = "derived"
				result, err := evaluateWords(a, fact.Key, nativeUnit, words, n, binding, validateHuaweiSOCRatio)
				return p, result, err
			}
			result, err := evaluateWords(a, fact.Key, nativeUnit, words, n, binding)
			// No catalogue card states the direction of a battery current word.
			if err == nil && binding.element == huaweiCurrent.element {
				pv.MarkDirectionUnstated(&result)
			}
			return p, result, err
		}
		if fact.Availability != huawei.FactValue {
			return p, roweval.Evaluation{Reason: roweval.ReasonSentinel}, nil
		}
		return HuaweiBatteryPoint{}, roweval.Evaluation{Reason: roweval.ReasonNoMatch}, nil
	}
	return evaluateHuaweiRawBatteryPoint(childUnit, generation, readings, groups, row, unit, pack, a)
}

func validateHuaweiSOCRatio(_ roweval.DetachedInputs, _ roweval.RowID, _ roweval.Direction, value roweval.TypedValue) (roweval.DerivedValue, roweval.Reason) {
	n := value.Quantity.Number
	ratio, ok := new(big.Rat).SetString(fmt.Sprintf("%se%d", n.Coefficient, n.Exponent10))
	if !ok {
		return roweval.DerivedValue{}, roweval.ReasonConversion
	}
	if ratio.Sign() < 0 || ratio.Cmp(big.NewRat(1, 1)) > 0 {
		return roweval.DerivedValue{}, roweval.ReasonOutsideDomain
	}
	return roweval.DerivedValue{Value: value}, ""
}

func evaluateHuaweiRawBatteryPoint(childUnit uint8, generation uint64, readings []huawei.SUN2000GroupReading, groups []huawei.ProviderGroupEvidence, row huaweiRow, unit, pack int, a roweval.Acquired[RegisterSelector]) (HuaweiBatteryPoint, roweval.Evaluation, error) {
	for _, reading := range readings {
		if reading.Outcome != huawei.SUN2000GroupAnswered || len(reading.Words) != int(reading.Quantity) || !covers(reading.Offset, reading.Quantity, a.Selector) {
			continue
		}
		groupIndex := slices.IndexFunc(groups, func(g huawei.ProviderGroupEvidence) bool {
			return g.Offset == reading.Offset && g.Quantity == reading.Quantity && g.Cycle == reading.Cycle && g.Retained == reading.Retained
		})
		if groupIndex < 0 {
			continue
		}
		start := int(row.offset - reading.Offset)
		point := HuaweiBatteryPoint{ChildUnit: childUnit, IdentifiedGeneration: generation, StorageUnit: unit, Pack: pack, Group: groups[groupIndex]}
		native := huaweiRawWords("storage."+strconv.Itoa(int(row.offset)), row.unit, reading.Words[start:start+int(row.count)], a.Template.Evidence)
		return point, roweval.Evaluation{Native: native, Reason: roweval.ReasonNoBinding}, nil
	}
	return HuaweiBatteryPoint{}, roweval.Evaluation{Reason: roweval.ReasonNoMatch}, nil
}

func huaweiRawWords(id, unit string, words []uint16, evidence []semreg.EvidenceRef) *roweval.Native {
	var raw uint64
	for _, word := range words {
		raw = raw<<16 | uint64(word)
	}
	return &roweval.Native{RowID: id, Unit: unit, Raw: raw, Evidence: slices.Clone(evidence)}
}

func huaweiOperatingBinding(fact huawei.SUN2000Fact) pointBinding {
	state := map[string]string{"running": "active", "idle": "idle", "sleep": "standby", "standby": "standby"}[fact.State]
	if state == "" {
		return pointBinding{}
	}
	const element = "storage.status.operating"
	return pointBinding{element, element, "pack", roweval.Convert{Symbols: map[string]string{strconv.FormatInt(fact.Value.Coefficient, 10): element + "." + state}}}
}

func covers(offset, count uint16, at RegisterSelector) bool {
	return at.Offset >= offset && uint32(at.Offset)+uint32(at.Count) <= uint32(offset)+uint32(count)
}
