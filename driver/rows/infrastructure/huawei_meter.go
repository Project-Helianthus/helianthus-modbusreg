package infrastructure

import (
	"slices"

	wire "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/rows/pv"
	"github.com/Project-Helianthus/helianthus-modbusreg/huawei"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/roweval"
)

type huaweiMeterPoint struct {
	id, unit, codec  string
	address, words   uint16
	gain, multiplier int64
	fact             semreg.DefinitionID
	role             string
	si               semreg.DefinitionID
}

var huaweiMeterGroups = map[uint16][]huaweiMeterPoint{
	32260: {
		{"phase_a_voltage", "V", "uint", 32260, 2, 100, 1, "infrastructure.ac.voltage", "phase", "unit.volt"},
		{"phase_b_voltage", "V", "uint", 32262, 2, 100, 1, "infrastructure.ac.voltage", "phase", "unit.volt"},
		{"phase_c_voltage", "V", "uint", 32264, 2, 100, 1, "infrastructure.ac.voltage", "phase", "unit.volt"},
		{"line_voltage_ab", "V", "uint", 32266, 2, 100, 1, "infrastructure.ac.voltage_line_line", "line_pair", "unit.volt"},
		{"line_voltage_bc", "V", "uint", 32268, 2, 100, 1, "infrastructure.ac.voltage_line_line", "line_pair", "unit.volt"},
		{"line_voltage_ca", "V", "uint", 32270, 2, 100, 1, "infrastructure.ac.voltage_line_line", "line_pair", "unit.volt"},
		{"phase_a_current", "A", "int", 32272, 2, 10, 1, "infrastructure.ac.current", "phase", "unit.ampere"},
		{"phase_b_current", "A", "int", 32274, 2, 10, 1, "infrastructure.ac.current", "phase", "unit.ampere"},
		{"phase_c_current", "A", "int", 32276, 2, 10, 1, "infrastructure.ac.current", "phase", "unit.ampere"},
		{"active_power", "kW", "int", 32278, 2, 1000, 1000, "infrastructure.power.pcc", "grid_connection", "unit.watt"},
		{"reactive_power", "kVar", "int", 32280, 2, 1000, 1, "", "", ""},
		{"power_factor", "", "int", 32284, 1, 1000, 1, "infrastructure.ac.power_factor", "grid_connection", "unit.ratio"},
		{"apparent_power", "kVA", "int", 32287, 2, 1000, 1000, "infrastructure.power.apparent", "grid_connection", "unit.volt_ampere"},
	},
	32335: {
		{"phase_a_active_power", "kW", "int", 32335, 2, 1000, 1000, "infrastructure.ac.active_power", "phase", "unit.watt"},
		{"phase_b_active_power", "kW", "int", 32337, 2, 1000, 1000, "infrastructure.ac.active_power", "phase", "unit.watt"},
		{"phase_c_active_power", "kW", "int", 32339, 2, 1000, 1000, "infrastructure.ac.active_power", "phase", "unit.watt"},
		{"total_active_energy", "kWh", "int", 32341, 4, 100, 1, "", "", ""},
		{"negative_active_energy", "kWh", "int", 32349, 4, 100, 1, "", "", ""},
		{"total_reactive_energy", "kvarh", "int", 32345, 4, 100, 1, "", "", ""},
		{"negative_reactive_energy", "kvarh", "int", 32353, 4, 100, 1, "", "", ""},
		{"positive_active_energy", "kWh", "int", 32357, 4, 100, 1, "", "", ""},
		{"positive_reactive_energy", "kvarh", "int", 32361, 4, 100, 1, "", "", ""},
	},
	31639: {
		{"phase_a_voltage", "V", "uint", 31639, 2, 100, 1, "infrastructure.ac.voltage", "phase", "unit.volt"},
		{"phase_b_voltage", "V", "uint", 31641, 2, 100, 1, "infrastructure.ac.voltage", "phase", "unit.volt"},
		{"phase_c_voltage", "V", "uint", 31643, 2, 100, 1, "infrastructure.ac.voltage", "phase", "unit.volt"},
		{"line_voltage_ab", "V", "uint", 31645, 2, 100, 1, "infrastructure.ac.voltage_line_line", "line_pair", "unit.volt"},
		{"line_voltage_bc", "V", "uint", 31647, 2, 100, 1, "infrastructure.ac.voltage_line_line", "line_pair", "unit.volt"},
		{"line_voltage_ca", "V", "uint", 31649, 2, 100, 1, "infrastructure.ac.voltage_line_line", "line_pair", "unit.volt"},
		{"phase_a_current", "A", "int", 31651, 2, 10, 1, "infrastructure.ac.current", "phase", "unit.ampere"},
		{"phase_b_current", "A", "int", 31653, 2, 10, 1, "infrastructure.ac.current", "phase", "unit.ampere"},
		{"phase_c_current", "A", "int", 31655, 2, 10, 1, "infrastructure.ac.current", "phase", "unit.ampere"},
		{"active_power", "kW", "int", 31657, 2, 1000, 1000, "infrastructure.power.pcc", "grid_connection", "unit.watt"},
	},
	31661: {
		{"power_factor", "", "int", 31661, 2, 1000, 1, "infrastructure.ac.power_factor", "grid_connection", "unit.ratio"},
		{"apparent_power", "kVA", "int", 31663, 2, 1000, 1000, "infrastructure.power.apparent", "grid_connection", "unit.volt_ampere"},
		{"phase_a_active_power", "kW", "int", 31665, 2, 1000, 1000, "infrastructure.ac.active_power", "phase", "unit.watt"},
		{"phase_b_active_power", "kW", "int", 31667, 2, 1000, 1000, "infrastructure.ac.active_power", "phase", "unit.watt"},
		{"phase_c_active_power", "kW", "int", 31669, 2, 1000, 1000, "infrastructure.ac.active_power", "phase", "unit.watt"},
	},
	31671: {
		{"total_active_energy", "kWh", "int", 31671, 4, 100, 1, "", "", ""},
	},
	31679: {
		{"negative_active_energy", "kWh", "int", 31679, 4, 100, 1, "", "", ""},
	},
	31687: {
		{"positive_active_energy", "kWh", "int", 31687, 4, 100, 1, "", "", ""},
	},
	37100: {
		{"meter_status", "", "uint", 37100, 1, 1, 1, "", "", ""},
	},
	37101: {
		{"phase_a_voltage", "V", "int", 37101, 2, 10, 1, "infrastructure.ac.voltage", "phase", "unit.volt"},
		{"phase_b_voltage", "V", "int", 37103, 2, 10, 1, "infrastructure.ac.voltage", "phase", "unit.volt"},
		{"phase_c_voltage", "V", "int", 37105, 2, 10, 1, "infrastructure.ac.voltage", "phase", "unit.volt"},
		{"phase_a_current", "A", "int", 37107, 2, 100, 1, "infrastructure.ac.current", "phase", "unit.ampere"},
		{"phase_b_current", "A", "int", 37109, 2, 100, 1, "infrastructure.ac.current", "phase", "unit.ampere"},
		{"phase_c_current", "A", "int", 37111, 2, 100, 1, "infrastructure.ac.current", "phase", "unit.ampere"},
		{"active_power", "W", "int", 37113, 2, 1, 1, "infrastructure.power.pcc", "grid_connection", "unit.watt"},
		{"reactive_power", "Var", "int", 37115, 2, 1, 1, "", "", ""},
		{"power_factor", "", "int", 37117, 1, 1000, 1, "infrastructure.ac.power_factor", "grid_connection", "unit.ratio"},
		{"frequency", "Hz", "int", 37118, 1, 100, 1, "infrastructure.ac.frequency", "grid_connection", "unit.hertz"},
		{"export_active_energy", "kWh", "int", 37119, 2, 100, 3600000, "infrastructure.energy.export", "meter", "unit.joule"},
		{"import_active_energy", "kWh", "int", 37121, 2, 100, 3600000, "infrastructure.energy.import", "meter", "unit.joule"},
		{"reactive_energy", "kVarh", "int", 37123, 2, 100, 1, "", "", ""},
	},
	37125: {
		{"meter_type", "", "uint", 37125, 1, 1, 1, "", "", ""},
	},
	37126: {
		{"line_voltage_ab", "V", "int", 37126, 2, 10, 1, "infrastructure.ac.voltage_line_line", "line_pair", "unit.volt"},
		{"line_voltage_bc", "V", "int", 37128, 2, 10, 1, "infrastructure.ac.voltage_line_line", "line_pair", "unit.volt"},
		{"line_voltage_ca", "V", "int", 37130, 2, 10, 1, "infrastructure.ac.voltage_line_line", "line_pair", "unit.volt"},
		{"phase_a_active_power", "W", "int", 37132, 2, 1, 1, "infrastructure.ac.active_power", "phase", "unit.watt"},
		{"phase_b_active_power", "W", "int", 37134, 2, 1, 1, "infrastructure.ac.active_power", "phase", "unit.watt"},
		{"phase_c_active_power", "W", "int", 37136, 2, 1, 1, "infrastructure.ac.active_power", "phase", "unit.watt"},
		{"meter_model_check", "", "uint", 37138, 1, 1, 1, "", "", ""},
	},
}

// huaweiMeterExport reports whether a meter group's source states that positive
// power is exported to the grid. The inverter-side groups 37101 and 37126 are
// documented so. A logger meter is only where the caller passes the direction
// its gateway build documents. The built-in sensor of the energy manager states
// none.
func huaweiMeterExport(group uint16, polarity []huawei.MeterPolarity) bool {
	switch group {
	case 37101, 37126:
		return true
	case 32260, 32335:
		return slices.Contains(polarity, huawei.MeterPolarityExportPositive)
	}
	return false
}

// huaweiMeterSigned reports whether a fact has a positive direction: flow from
// the public grid into the premises. The power factor follows the active power.
func huaweiMeterSigned(fact semreg.DefinitionID) bool {
	switch fact {
	case "infrastructure.power.pcc", "infrastructure.ac.active_power", "infrastructure.ac.power_factor":
		return true
	}
	return false
}

// EvaluateHuaweiMeter evaluates one selector of the meter read of a group. A
// signed value whose source states no direction is published as read with the
// direction mark. polarity is the direction of a logger meter's gateway build.
func EvaluateHuaweiMeter(group uint16, a roweval.Acquired[SiteSelector], polarity ...huawei.MeterPolarity) (roweval.Evaluation, error) {
	evaluation, err := roweval.Evaluate(HuaweiMeterRows(group, a.Template.FreshnessPolicy.PolicyID, polarity...), a)
	if err == nil && evaluation.Candidate != nil && huaweiMeterSigned(evaluation.Candidate.Key.FactID) && !huaweiMeterExport(group, polarity) {
		pv.MarkDirectionUnstated(&evaluation)
	}
	return evaluation, err
}

// HuaweiMeterRows describes one documented meter read, including the native
// signed counters whose source supplies no import or export direction. A power
// word documented as positive for export is negated into the direction of the
// element, and the power factor with it. Evaluate a group whose direction is not
// stated with EvaluateHuaweiMeter, which marks its signed values.
func HuaweiMeterRows(group uint16, policy semreg.PolicyID, polarity ...huawei.MeterPolarity) roweval.Table[SiteSelector] {
	var table roweval.Table[SiteSelector]
	for _, p := range huaweiMeterGroups[group] {
		offset := p.address - group
		table.Native = append(table.Native, roweval.NativeRow[SiteSelector]{
			ID: p.id, SpecRef: p.id, Unit: p.unit,
			At: SiteSelector{wire.FunctionReadHoldingRegisters, group, offset, p.words},
			Wire: roweval.Layout{BitOffset: offset * 16, Width: p.words * 16, Codec: p.codec,
				ByteOrder: "big", WordOrder: "high-first", BitOrder: "lsb"},
			Decode: roweval.Convert{Numeric: &roweval.Affine{Num: 1, Den: p.gain}},
		})
		if p.fact != "" {
			binding := infrastructureBinding(p.id, p.id, p.fact, p.role, p.si, policy)
			multiplier := p.multiplier
			if huaweiMeterSigned(p.fact) && huaweiMeterExport(group, polarity) {
				multiplier = -multiplier
			}
			binding.Read.ToRegistry.Numeric = &roweval.Affine{Num: multiplier, Den: 1}
			table.Bindings = append(table.Bindings, binding)
		}
	}
	return table
}
