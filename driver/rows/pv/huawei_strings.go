package pv

import (
	"encoding/binary"
	"fmt"
	"math/big"

	"github.com/Project-Helianthus/helianthus-modbusreg/huawei"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/roweval"
)

// HuaweiStringRows maps one string from an admitted inverter profile. The
// two-word power operand spans both measurements from the same read.
func HuaweiStringRows(profile huawei.CatalogMonitoringProfile, index int, policy semreg.PolicyID) (roweval.Table[HuaweiSelector], error) {
	const group = 32016
	if index < 1 || index > profile.StringCount() {
		return roweval.Table[HuaweiSelector]{}, fmt.Errorf("string index %d is outside the admitted profile", index)
	}
	offset := uint16(2 * (index - 1))
	points := []huaweiPoint{
		{"pv_string_voltage", "V", "int", group + offset, 1, 10, 1, "pv.string.voltage", "string", "unit.volt"},
		{"pv_string_current", "A", "int", group + offset + 1, 1, 100, 1, "pv.string.current", "string", "unit.ampere"},
		{"pv_string_power", "W", "uint", group + offset, 2, 1, 1, "pv.string.power", "string", "unit.watt"},
	}
	table := huaweiRows(group, points, map[string]bool{
		"pv_string_voltage": true, "pv_string_current": true, "pv_string_power": true,
	}, policy)
	table.Native[2].Decode = roweval.Convert{Hook: "string_power"}
	table.Hooks = map[string]roweval.RowHook{"string_power": func(inputs roweval.DetachedInputs, _ roweval.RowID, _ roweval.Direction, _ roweval.TypedValue) (roweval.DerivedValue, roweval.Reason) {
		payload := inputs.Inputs()[0].Payload
		start := int(offset) * 2
		voltage := int64(int16(binary.BigEndian.Uint16(payload[start:])))
		current := int64(int16(binary.BigEndian.Uint16(payload[start+2:])))
		number, err := exactDecimal(big.NewRat(voltage*current, 1000))
		if err != nil {
			return roweval.DerivedValue{}, roweval.ReasonConversion
		}
		return roweval.DerivedValue{Value: semreg.Value{
			Kind: semreg.ValueQuantity, Quantity: &semreg.Quantity{Number: number, Unit: "W"},
		}}, ""
	}}
	return table, nil
}
