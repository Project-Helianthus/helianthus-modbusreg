package driver

import (
	"math/big"
	"strconv"
	"time"

	"github.com/Project-Helianthus/helianthus-modbusreg/growatt"
)

// protocolIIPoints is the table of the Growatt Protocol II inverter. The names
// are the native reading names and first is the word of the reading. A reading
// with a step repeats for each PV input or string, and its index counts from
// one. A reading whose native unit is not that of its quantity, as the watts of
// an apparent power, is not a point.
var protocolIIPoints = map[string]struct{ first, step uint16 }{
	"aggregate_pv_input_power": {first: 1}, "aggregate_output_power": {first: 35}, "output_power_limit": {first: 102},
	"real_output_power_percent": {first: 101}, "grid_frequency": {first: 37},
	"phase_1_voltage": {first: 38}, "phase_2_voltage": {first: 42}, "phase_3_voltage": {first: 46},
	"phase_1_current": {first: 39}, "phase_2_current": {first: 43}, "phase_3_current": {first: 47},
	"line_voltage_rs": {first: 50}, "line_voltage_st": {first: 51}, "line_voltage_tr": {first: 52},
	"generated_energy_today": {first: 53}, "generated_energy_total": {first: 55}, "pv_energy_total": {first: 91},
	"total_work_time": {first: 57}, "inverter_temperature": {first: 93},
	"battery_voltage": {first: 97}, "positive_bus_voltage": {first: 98}, "negative_bus_voltage": {first: 99}, "pid_bus_voltage": {first: 204},
	"phase_r_load_current": {first: 207}, "phase_s_load_current": {first: 208}, "phase_t_load_current": {first: 209},
	"phase_r_load_harmonic_current": {first: 216}, "phase_s_load_harmonic_current": {first: 217}, "phase_t_load_harmonic_current": {first: 218},
	"phase_r_compensated_harmonic_current": {first: 225}, "phase_s_compensated_harmonic_current": {first: 226},
	"phase_t_compensated_harmonic_current": {first: 227},

	"pv_input_voltage": {first: 3, step: 4}, "pv_input_current": {first: 4, step: 4}, "pv_input_power": {first: 5, step: 4},
	"pv_input_energy_today": {first: 59, step: 4}, "pv_input_energy_total": {first: 61, step: 4},
	"string_voltage": {first: 142, step: 2}, "string_current": {first: 143, step: 2},
}

// holdProtocolII takes one decoded FC04 image. The register map states no
// sentinel, so a zero is a value.
func (p *retainedPoints) holdProtocolII(telemetry growatt.ProtocolIIFC04Telemetry, received time.Time) error {
	if p == nil {
		return nil
	}
	for _, reading := range telemetry.Readings {
		row, ok := protocolIIPoints[reading.Name]
		key := pointKey{class: classInverter, name: reading.Name}
		switch {
		case !ok:
			continue
		case row.step != 0:
			key.channel = strconv.Itoa(int((reading.Offset-row.first)/row.step) + 1)
		case reading.Offset != row.first:
			// A second word with the same name has nothing to tell it apart.
			continue
		}
		// Every scale of the register map has at most two decimals, so two
		// decimals hold the exact value of the register.
		value, _ := new(big.Rat).SetString(strconv.FormatFloat(reading.Value, 'f', 2, 64))
		if err := p.hold(key, pointUnits[reading.Unit], value, received); err != nil {
			return err
		}
	}
	return nil
}
