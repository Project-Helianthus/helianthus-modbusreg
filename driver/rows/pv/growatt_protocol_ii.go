// Package pv defines Modbus PV row batches.
package pv

import (
	"encoding/binary"
	"fmt"

	wire "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-modbusreg/growatt"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/roweval"
)

// ProtocolIISelector identifies a point in an admitted FC04 observation.
// Input is the one-based PV input index, or zero for a non-input point.
type ProtocolIISelector struct {
	Function              wire.FunctionCode
	WordOffset, WordCount uint16
	Input                 uint16
}

type protocolIIPoint struct {
	name, unit       string
	at, width, input uint16
	gain             int64
	binding          inverterPoint
}

// ProtocolIIRows returns the PV bindings and their payload from one typed
// observation. The decoder owns applicability for the observation.
func ProtocolIIRows(telemetry growatt.ProtocolIIFC04Telemetry, policy semreg.PolicyID) (roweval.Table[ProtocolIISelector], []byte, error) {
	raw := telemetry.RawSlice()
	if len(raw.Words) == 0 {
		return roweval.Table[ProtocolIISelector]{}, nil, fmt.Errorf("missing Protocol II observation")
	}
	payload := make([]byte, 0, 2*len(raw.Words))
	for _, word := range raw.Words {
		payload = binary.BigEndian.AppendUint16(payload, word)
	}
	energy := roweval.Convert{Numeric: &roweval.Affine{Num: 3600000, Den: 1}}
	kelvin := roweval.Convert{Numeric: &roweval.Affine{Num: 1, Den: 1, Add: semreg.Decimal{Coefficient: "27315", Exponent10: -2}}}
	points := []protocolIIPoint{
		{"aggregate_pv_input_power", "W", 1, 2, 0, 10, inverterPoint{fact: "pv.dc.aggregate_power", role: "inverter", unit: "unit.watt"}},
		{"aggregate_output_power", "W", 35, 2, 0, 10, inverterPoint{fact: "pv.ac.aggregate_active_power", role: "inverter", unit: "unit.watt"}},
		{"grid_frequency", "Hz", 37, 1, 0, 100, inverterPoint{fact: "pv.ac.frequency", role: "inverter", unit: "unit.hertz"}},
		{"generated_energy_today", "kWh", 53, 2, 0, 10, inverterPoint{fact: "pv.energy.yield_day", role: "system", unit: "unit.joule", conversion: energy}},
		{"generated_energy_total", "kWh", 55, 2, 0, 10, inverterPoint{fact: "pv.energy.generated", role: "system", unit: "unit.joule", conversion: energy}},
		{"inverter_temperature", "C", 93, 1, 0, 10, inverterPoint{fact: "pv.temperature.inverter", role: "inverter", unit: "unit.kelvin", conversion: kelvin}},
		{"total_work_time", "s", 57, 2, 0, 2, inverterPoint{}},
	}
	state := inverterPoint{fact: "pv.status.operating", role: "inverter", unit: "pv.status.operating",
		conversion: roweval.Convert{Symbols: map[string]string{"0": "pv.status.operating.idle", "1": "pv.status.operating.generating"}}}
	if telemetry.InverterState == growatt.ProtocolIIStateFault {
		state.fact, state.unit = "pv.status.fault", "pv.status.fault"
		state.conversion.Symbols = map[string]string{"3": "pv.status.fault.present"}
	}
	points = append(points, protocolIIPoint{"inverter_run_state", "", 0, 1, 0, 1, state})
	for i, base := range []uint16{38, 42, 46} {
		points = append(points,
			protocolIIPoint{fmt.Sprintf("phase_%d_voltage", i+1), "V", base, 1, 0, 10, inverterPoint{fact: "pv.ac.voltage", role: "phase", unit: "unit.volt"}},
			protocolIIPoint{fmt.Sprintf("phase_%d_current", i+1), "A", base + 1, 1, 0, 10, inverterPoint{fact: "pv.ac.current", role: "phase", unit: "unit.ampere"}},
		)
	}
	for i := range telemetry.PVInputs {
		input := uint16(i + 1)
		base := uint16(3 + 4*i)
		points = append(points,
			protocolIIPoint{fmt.Sprintf("pv_input_%d_voltage", input), "V", base, 1, input, 10, inverterPoint{fact: "pv.dc.voltage", role: "input", unit: "unit.volt"}},
			protocolIIPoint{fmt.Sprintf("pv_input_%d_current", input), "A", base + 1, 1, input, 10, inverterPoint{fact: "pv.dc.current", role: "input", unit: "unit.ampere"}},
			protocolIIPoint{fmt.Sprintf("pv_input_%d_power", input), "W", base + 2, 2, input, 10, inverterPoint{fact: "pv.dc.power", role: "input", unit: "unit.watt"}},
		)
	}
	var table roweval.Table[ProtocolIISelector]
	for _, p := range points {
		table.Native = append(table.Native, roweval.NativeRow[ProtocolIISelector]{
			ID: p.name, Unit: p.unit, SpecRef: p.name,
			At:     ProtocolIISelector{wire.FunctionReadInputRegisters, p.at, p.width, p.input},
			Wire:   roweval.Layout{BitOffset: p.at * 16, Width: p.width * 16, Codec: "uint", ByteOrder: "big", WordOrder: "high-first", BitOrder: "lsb"},
			Decode: roweval.Convert{Numeric: &roweval.Affine{Num: 1, Den: p.gain}},
		})
		if p.binding.fact != "" {
			table.Bindings = append(table.Bindings, inverterBinding(p.name, p.name, p.binding, policy))
		}
	}
	return table, payload, nil
}
