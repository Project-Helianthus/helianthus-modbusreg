// Package storage maps Modbus storage observations to native rows and SemReg facts.
package storage

import (
	"strconv"

	wire "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-modbusreg/huawei"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/roweval"
)

var emmaRows = []huaweiRow{
	{30308, 4, "kWh", huaweiCharge},
	{30314, 4, "kWh", huaweiDischarge},
	{30360, 2, "kW", pointBinding{"storage.pack.power", "unit.watt", "pack", roweval.Convert{Hook: "derived"}}},
	{30368, 1, "%", huaweiSOC},
}

// EMMABatteryPoint carries the original sample and, for power, DD05's
// separate battery-counter decision and lineage.
type EMMABatteryPoint struct {
	Native huawei.EMMASiteFact
	Group  huawei.ProviderGroupEvidence
	Power  *huawei.EMMASitePowerReading
}

// EvaluateEMMABattery evaluates a site battery point without re-deriving the
// power direction or changing the native signed sample.
func EvaluateEMMABattery(c huawei.ProviderCycle, a roweval.Acquired[RegisterSelector]) (EMMABatteryPoint, roweval.Evaluation, error) {
	for _, row := range emmaRows {
		if a.Selector != (RegisterSelector{wire.HoldingRegisters, row.offset, row.count}) {
			continue
		}
		for _, group := range c.EMMASite {
			if group.UnitID != 0 || !covers(group.Offset, group.Quantity, a.Selector) || len(group.Words) != int(group.Quantity) {
				continue
			}
			for _, fact := range group.Facts {
				if fact.Offset != row.offset || fact.Unit != row.unit {
					continue
				}
				p := EMMABatteryPoint{Native: fact, Group: group.ProviderGroupEvidence}
				if fact.Availability != huawei.FactValue {
					return p, roweval.Evaluation{Reason: roweval.ReasonSentinel}, nil
				}
				raw := strconv.FormatUint(fact.Unsigned, 10)
				if fact.Type == "I32" {
					raw = strconv.FormatInt(int64(fact.Signed), 10)
				}
				n := normalizedDecimal(raw, int32(fact.Exponent))
				start := int(row.offset - group.Offset)
				words := group.Words[start : start+int(row.count)]
				if row.offset == 30360 {
					result, err := evaluateEMMAPower(c, a, &p, row, words, n)
					return p, result, err
				}
				if group.Retained {
					row.binding = pointBinding{}
				}
				result, err := evaluateWords(a, fact.Key, fact.Unit, words, n, row.binding)
				return p, result, err
			}
		}
	}
	return EMMABatteryPoint{}, roweval.Evaluation{Reason: roweval.ReasonNoMatch}, nil
}

func evaluateEMMAPower(c huawei.ProviderCycle, a roweval.Acquired[RegisterSelector], p *EMMABatteryPoint, row huaweiRow, words []uint16, n semreg.Decimal) (roweval.Evaluation, error) {
	for _, reading := range c.EMMASitePower {
		if reading.Offset != row.offset || reading.PowerEvidence != p.Group || reading.CounterOffsets != [2]uint16{30308, 30314} {
			continue
		}
		p.Power = &reading
		break
	}
	if p.Power == nil || !p.Power.Derived || p.Power.Availability != huawei.FactValue || p.Group.Retained ||
		a.Template.Quality.Assertion != semreg.AssertionInferred || a.Template.Derivation == nil {
		result, err := evaluateWords(a, p.Native.Key, p.Native.Unit, words, n, pointBinding{})
		if p.Power != nil && !p.Power.Derived {
			result.Detail = p.Power.Reason
		}
		return result, err
	}
	watts := normalizedDecimal(strconv.FormatInt(p.Power.Value.Coefficient, 10), int32(p.Power.Value.Exponent)+3)
	return evaluateWords(a, p.Native.Key, p.Native.Unit, words, n, row.binding,
		func(_ roweval.DetachedInputs, _ roweval.RowID, _ roweval.Direction, _ roweval.TypedValue) (roweval.DerivedValue, roweval.Reason) {
			return roweval.DerivedValue{Value: semreg.Value{Kind: semreg.ValueQuantity, Quantity: &semreg.Quantity{Number: watts, Unit: "unit.watt"}}}, ""
		})
}
