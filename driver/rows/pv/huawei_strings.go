package pv

import (
	"encoding/binary"
	"fmt"
	"math/big"

	huaweiprofile "github.com/Project-Helianthus/helianthus-modbusreg/huawei"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/roweval"
)

// HuaweiStringRows maps one string from an admitted inverter profile. The
// two-word power operand spans both measurements from the same read.
func HuaweiStringRows(profile huaweiprofile.CatalogMonitoringProfile, index int, policy semreg.PolicyID) (roweval.Table[HuaweiSelector], error) {
	voltage, current, err := huaweiStringLayout(profile, index)
	if err != nil {
		return roweval.Table[HuaweiSelector]{}, err
	}
	group, offset := voltage.group, voltage.offset
	points := []huaweiPoint{
		{"pv_string_voltage", "V", voltage.codec, group + offset, 1, voltage.gain, 1, "pv.string.voltage", "string", "unit.volt"},
	}
	fields := map[string]bool{"pv_string_voltage": true}
	if current.gain == 0 {
		return huaweiRows(group, points, fields, policy), nil
	}
	points = append(points,
		huaweiPoint{"pv_string_current", "A", current.codec, group + current.offset, 1, current.gain, 1, "pv.string.current", "string", "unit.ampere"},
		huaweiPoint{"pv_string_power", "W", "uint", group + offset, 2, 1, 1, "pv.string.power", "string", "unit.watt"},
	)
	fields["pv_string_current"], fields["pv_string_power"] = true, true
	table := huaweiRows(group, points, fields, policy)
	table.Native[2].Decode = roweval.Convert{Hook: "string_power"}
	table.Hooks = map[string]roweval.RowHook{"string_power": func(inputs roweval.DetachedInputs, _ roweval.RowID, _ roweval.Direction, _ roweval.TypedValue) (roweval.DerivedValue, roweval.Reason) {
		payload := inputs.Inputs()[0].Payload
		v := voltage.word(payload)
		a := current.word(payload)
		number, err := exactDecimal(big.NewRat(v*a, voltage.gain*current.gain))
		if err != nil {
			return roweval.DerivedValue{}, roweval.ReasonConversion
		}
		return roweval.DerivedValue{Value: semreg.Value{
			Kind: semreg.ValueQuantity, Quantity: &semreg.Quantity{Number: number, Unit: "W"},
		}}, ""
	}}
	return table, nil
}

type huaweiStringRegister struct {
	group, offset uint16
	codec         string
	gain          int64
}

func (r huaweiStringRegister) word(payload []byte) int64 {
	word := binary.BigEndian.Uint16(payload[2*int(r.offset):])
	if r.codec == "int" {
		return int64(int16(word))
	}
	return int64(word)
}

func huaweiStringLayout(profile huaweiprofile.CatalogMonitoringProfile, index int) (voltage, current huaweiStringRegister, err error) {
	const unit = 1
	plan := profile.Plan(unit)
	groups := make([]huaweiprofile.SUN2000GroupReading, 0, len(plan))
	// The profile exposes the read plan and decoded facts. Use synthetic
	// observations to recover the layout through that same decoder. Cycle
	// identifies the group and each word encodes its offset and signedness.
	for _, step := range plan {
		words := make([]uint16, step.Quantity)
		for offset := range words {
			words[offset] = 0x8000 | uint16(offset)
		}
		groups = append(groups, huaweiprofile.SUN2000GroupReading{
			Offset: step.Offset, Quantity: step.Quantity, Outcome: huaweiprofile.SUN2000GroupAnswered,
			Words: words, Cycle: uint64(step.Offset),
		})
	}
	reading, err := profile.Decode(unit, groups)
	if err != nil {
		return voltage, current, err
	}
	v, vok := reading.Fact(profile.IDPrefix()+"pv_string_voltage", index)
	if !vok || v.Availability != huaweiprofile.FactValue {
		return voltage, current, fmt.Errorf("string index %d is outside the admitted profile", index)
	}
	voltage = huaweiStringRegisterOf(v)
	a, aok := reading.Fact(profile.IDPrefix()+"pv_string_current", index)
	if !aok || a.Availability != huaweiprofile.FactValue {
		return voltage, current, nil
	}
	current = huaweiStringRegisterOf(a)
	if voltage.group != current.group || current.offset != voltage.offset+1 {
		return voltage, current, fmt.Errorf("string index %d lacks a contiguous voltage and current pair in one read group", index)
	}
	return voltage, current, nil
}

func huaweiStringRegisterOf(fact huaweiprofile.SUN2000Fact) huaweiStringRegister {
	codec := "uint"
	if fact.Value.Coefficient < 0 {
		codec = "int"
	}
	gain := int64(1)
	for exponent := fact.Value.Exponent; exponent < 0; exponent++ {
		gain *= 10
	}
	return huaweiStringRegister{
		group: uint16(fact.Cycle), offset: uint16(fact.Value.Coefficient & 0x7fff),
		codec: codec, gain: gain,
	}
}
