package pv

import (
	wire "github.com/Project-Helianthus/helianthus-modbus"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/roweval"
)

// HuaweiSelector identifies an FC03 point in the returned group.
type HuaweiSelector struct {
	Function                           wire.FunctionCode
	GroupOffset, WordOffset, WordCount uint16
}

type huaweiPoint struct {
	name, unit, codec string
	register, width   uint16
	gain, factor      int64
	fact              semreg.DefinitionID
	role              string
	si                semreg.DefinitionID
}

var huaweiEnergyPoints = []huaweiPoint{
	{"energy_accumulated", "kWh", "uint", 32106, 2, 100, 3600000, "pv.energy.generated", "system", "unit.joule"},
	{"energy_dc_input", "kWh", "uint", 32108, 2, 100, 3600000, "pv.dc.aggregate_energy", "inverter", "unit.joule"},
	{"energy_current_hour", "kWh", "uint", 32112, 2, 100, 1, "", "", ""},
	{"energy_current_day", "kWh", "uint", 32114, 2, 100, 3600000, "pv.energy.yield_day", "system", "unit.joule"},
	{"energy_current_month", "kWh", "uint", 32116, 2, 100, 3600000, "pv.energy.yield_month", "system", "unit.joule"},
	{"energy_current_year", "kWh", "uint", 32118, 2, 100, 3600000, "pv.energy.yield_year", "system", "unit.joule"},
}

var huaweiPowerPoints = []huaweiPoint{
	{"input_power", "kW", "int", 32064, 2, 1000, 1000, "pv.dc.aggregate_power", "inverter", "unit.watt"},
	{"line_voltage_ab", "V", "uint", 32066, 1, 10, 1, "infrastructure.ac.voltage_line_line", "line_pair", "unit.volt"},
	{"line_voltage_bc", "V", "uint", 32067, 1, 10, 1, "infrastructure.ac.voltage_line_line", "line_pair", "unit.volt"},
	{"line_voltage_ca", "V", "uint", 32068, 1, 10, 1, "infrastructure.ac.voltage_line_line", "line_pair", "unit.volt"},
	{"phase_voltage_a", "V", "uint", 32069, 1, 10, 1, "pv.ac.voltage", "phase", "unit.volt"},
	{"phase_voltage_b", "V", "uint", 32070, 1, 10, 1, "pv.ac.voltage", "phase", "unit.volt"},
	{"phase_voltage_c", "V", "uint", 32071, 1, 10, 1, "pv.ac.voltage", "phase", "unit.volt"},
	{"phase_current_a", "A", "int", 32072, 2, 1000, 1, "pv.ac.current", "phase", "unit.ampere"},
	{"phase_current_b", "A", "int", 32074, 2, 1000, 1, "pv.ac.current", "phase", "unit.ampere"},
	{"phase_current_c", "A", "int", 32076, 2, 1000, 1, "pv.ac.current", "phase", "unit.ampere"},
	{"peak_active_power", "kW", "int", 32078, 2, 1000, 1, "", "", ""},
	{"active_power", "kW", "int", 32080, 2, 1000, 1000, "pv.ac.aggregate_active_power", "inverter", "unit.watt"},
	{"reactive_power", "kVar", "int", 32082, 2, 1000, 1000, "pv.ac.aggregate_reactive_power", "inverter", "unit.volt_ampere_reactive"},
	{"power_factor", "", "int", 32084, 1, 1000, 1, "pv.ac.power_factor", "inverter", "unit.ratio"},
	{"frequency", "Hz", "uint", 32085, 1, 100, 1, "pv.ac.frequency", "inverter", "unit.hertz"},
	{"efficiency", "Pct", "uint", 32086, 1, 100, 1, "", "", ""},
	{"internal_temperature", "C", "int", 32087, 1, 10, 1, "pv.temperature.inverter", "inverter", "unit.kelvin"},
	{"insulation_resistance", "MOhm", "uint", 32088, 1, 1000, 1, "", "", ""},
	{"status", "", "uint", 32089, 1, 1, 1, "", "", ""},
}

// HuaweiInverterRows builds the rows for one documented energy or power
// group. Fields lists the points the selected profile and wiring admit.
func HuaweiInverterRows(group uint16, fields map[string]bool, policy semreg.PolicyID) roweval.Table[HuaweiSelector] {
	var points []huaweiPoint
	switch group {
	case 32064:
		points = huaweiPowerPoints
	case 32106:
		points = huaweiEnergyPoints
	}
	return huaweiRows(group, points, fields, policy)
}

var loggerPlantPower = []huaweiPoint{
	{"plant_dc_input_power", "kW", "uint", 40521, 2, 1000, 1, "", "", ""},
	{"plant_active_power", "kW", "int", 40525, 2, 1000, 1000, "pv.system.active_power", "system", "unit.watt"},
}

var loggerPlantEnergy = []huaweiPoint{
	{"plant_energy_total", "kWh", "uint", 40560, 2, 10, 3600000, "pv.energy.generated", "system", "unit.joule"},
	{"plant_energy_today", "kWh", "uint", 40562, 2, 10, 3600000, "pv.energy.yield_day", "system", "unit.joule"},
}

var donglePlantPower = []huaweiPoint{
	{"plant_active_power", "kW", "int", 37516, 2, 1000, 1000, "pv.system.active_power", "system", "unit.watt"},
}

// HuaweiPlantRows returns the plant PV rows for the documented FC03 group.
// The plant DC total is a native point while its semantic system scope is open.
func HuaweiPlantRows(group uint16, policy semreg.PolicyID) roweval.Table[HuaweiSelector] {
	var points []huaweiPoint
	switch group {
	case 40521:
		points = loggerPlantPower
	case 40560:
		points = loggerPlantEnergy
	case 37516:
		points = donglePlantPower
	}
	fields := make(map[string]bool, len(points))
	for _, point := range points {
		fields[point.name] = true
	}
	return huaweiRows(group, points, fields, policy)
}

func huaweiRows(group uint16, points []huaweiPoint, fields map[string]bool, policy semreg.PolicyID) roweval.Table[HuaweiSelector] {
	var table roweval.Table[HuaweiSelector]
	for _, p := range points {
		if !fields[p.name] {
			continue
		}
		offset := p.register - group
		table.Native = append(table.Native, roweval.NativeRow[HuaweiSelector]{
			ID: p.name, Unit: p.unit, SpecRef: p.name,
			At:     HuaweiSelector{wire.FunctionReadHoldingRegisters, group, offset, p.width},
			Wire:   roweval.Layout{BitOffset: offset * 16, Width: p.width * 16, Codec: p.codec, ByteOrder: "big", WordOrder: "high-first", BitOrder: "lsb"},
			Decode: roweval.Convert{Numeric: &roweval.Affine{Num: 1, Den: p.gain}},
		})
		if p.fact == "" {
			continue
		}
		conversion := &roweval.Affine{Num: p.factor, Den: 1}
		if p.si == "unit.kelvin" {
			conversion.Add = semreg.Decimal{Coefficient: "27315", Exponent10: -2}
		}
		table.Bindings = append(table.Bindings, inverterBinding(p.name, p.name, inverterPoint{
			fact: p.fact, role: p.role, unit: p.si, conversion: roweval.Convert{Numeric: conversion},
		}, policy))
	}
	return table
}
