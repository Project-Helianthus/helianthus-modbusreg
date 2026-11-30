package infrastructure

import (
	"encoding/binary"
	"fmt"

	"github.com/Project-Helianthus/helianthus-modbusreg/driver/rows/pv"
	"github.com/Project-Helianthus/helianthus-modbusreg/sunspec"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/roweval"
)

type meterPoint struct {
	native string
	fact   semreg.DefinitionID
	role   string
	unit   semreg.DefinitionID
	ratio  int64
}

var meterTotals = []meterPoint{
	{"meter.ac.frequency", "infrastructure.ac.frequency", "grid_connection", "unit.hertz", 1},
	{"meter.ac.power.active.total", "infrastructure.power.pcc", "grid_connection", "unit.watt", 1},
	{"meter.ac.power.apparent.total", "infrastructure.power.apparent", "grid_connection", "unit.volt_ampere", 1},
	{"meter.ac.power_factor.total", "infrastructure.ac.power_factor", "grid_connection", "unit.ratio", 1},
	{"meter.energy.import.total", "infrastructure.energy.import", "meter", "unit.joule", 3600},
	{"meter.energy.export.total", "infrastructure.energy.export", "meter", "unit.joule", 3600},
	{"meter.energy.apparent_import.total", "infrastructure.energy.apparent_import", "meter", "unit.volt_ampere_second", 3600},
	{"meter.energy.apparent_export.total", "infrastructure.energy.apparent_export", "meter", "unit.volt_ampere_second", 3600},
	{"meter.ac.current.total", "", "", "", 1},
	{"meter.ac.voltage.line_neutral.average", "", "", "", 1},
	{"meter.ac.voltage.line_line.average", "", "", "", 1},
	{"meter.ac.power.reactive.total", "", "", "", 1},
	{"meter.events", "infrastructure.status.fault", "site", "", 1},
}

var meterPhase = []meterPoint{
	{"meter.ac.current.phase_", "infrastructure.ac.current", "phase", "unit.ampere", 1},
	{"meter.ac.voltage.line_neutral.phase_", "infrastructure.ac.voltage", "phase", "unit.volt", 1},
	{"meter.ac.power.active.phase_", "infrastructure.ac.active_power", "phase", "unit.watt", 1},
	{"meter.ac.power.apparent.phase_", "infrastructure.ac.apparent_power", "phase", "unit.volt_ampere", 1},
	{"meter.ac.power.reactive.phase_", "infrastructure.ac.reactive_power", "phase", "unit.volt_ampere_reactive", 1},
	{"meter.ac.power_factor.phase_", "infrastructure.ac.phase_power_factor", "phase", "unit.ratio", 1},
	{"meter.energy.import.phase_", "infrastructure.energy.phase_import", "phase", "unit.joule", 3600},
	{"meter.energy.export.phase_", "infrastructure.energy.phase_export", "phase", "unit.joule", 3600},
	{"meter.energy.apparent_import.phase_", "", "", "", 1},
	{"meter.energy.apparent_export.phase_", "", "", "", 1},
}

var meterReactive = []string{
	"meter.energy.reactive_import.q1.", "meter.energy.reactive_import.q2.",
	"meter.energy.reactive_export.q3.", "meter.energy.reactive_export.q4.",
}

// SunSpecMeterRows builds meter rows for one occurrence. Grid bindings apply
// only when a caller supplies the operator-configured grid connection role.
func SunSpecMeterRows(registry sunspec.DecoderRegistry, key sunspec.DecoderKey, occurrence uint32, policy semreg.PolicyID) (roweval.Table[pv.SunSpecSelector], error) {
	switch key.ModelID {
	case 201, 202, 203, 204, 211, 212, 213, 214:
	default:
		return roweval.Table[pv.SunSpecSelector]{}, fmt.Errorf("SunSpec model %d is outside the meter row batch", key.ModelID)
	}
	points := append([]meterPoint(nil), meterTotals...)
	for _, phase := range []string{"a", "b", "c"} {
		for _, p := range meterPhase {
			p.native += phase
			points = append(points, p)
		}
	}
	for _, prefix := range meterReactive {
		for _, suffix := range []string{"total", "phase_a", "phase_b", "phase_c"} {
			points = append(points, meterPoint{native: prefix + suffix})
		}
	}
	for _, pair := range []string{"ab", "bc", "ca"} {
		points = append(points, meterPoint{"meter.ac.voltage.line_line." + pair, "infrastructure.ac.voltage_line_line", "line_pair", "unit.volt", 1})
	}
	var table roweval.Table[pv.SunSpecSelector]
	scales := make(map[string]bool)
	for _, p := range points {
		point, scale, ok := registry.FixedPointLayout(key, p.native)
		if !ok {
			return roweval.Table[pv.SunSpecSelector]{}, fmt.Errorf("missing meter layout for %s", p.native)
		}
		row := pv.SunSpecNativeRow(key.ModelID, occurrence, point)
		if scale.FieldID != "" {
			row.Decode.Numeric = &roweval.Affine{Num: 1, Den: 1, ExponentRow: scale.FieldID}
			if !scales[scale.FieldID] {
				table.Native = append(table.Native, pv.SunSpecNativeRow(key.ModelID, occurrence, scale))
				scales[scale.FieldID] = true
			}
		}
		table.Native = append(table.Native, row)
		if p.fact != "" {
			binding := infrastructureBinding(p.native, point.Name, p.fact, p.role, p.unit, policy)
			switch {
			case point.Unit == "Pct":
				binding.Read.ToRegistry.Numeric = &roweval.Affine{Num: 1, Den: 100}
			case p.ratio != 1:
				binding.Read.ToRegistry.Numeric = &roweval.Affine{Num: p.ratio, Den: 1}
			}
			if p.native == "meter.events" {
				binding.Read.ToRegistry.Hook = "meter_fault"
				table.Hooks = map[string]roweval.RowHook{"meter_fault": meterFaultHook(key.ModelID, point.WordOffset)}
			}
			if p.role == "grid_connection" {
				binding.When.Requires = []string{"grid_connection_configured"}
			}
			table.Bindings = append(table.Bindings, binding)
		}
	}
	return table, nil
}

func infrastructureBinding(id, name string, fact semreg.DefinitionID, role string, unit semreg.DefinitionID, policy semreg.PolicyID) roweval.BindingRow {
	pack := semreg.PackRef{ID: "helianthus.pack.infrastructure", Version: "1.0.0"}
	capability := semreg.DefinitionRef{}
	if role != "line_pair" && role != "load" {
		capability = semreg.DefinitionRef{Pack: pack, ID: semreg.DefinitionID("infrastructure.capability.read." + role), Version: "1.0.0"}
	}
	return roweval.BindingRow{
		NativeID: id, SpecRef: name, SubjectRole: role, Capability: capability,
		Service: semreg.DefinitionRef{Pack: pack, ID: semreg.DefinitionID("infrastructure.service." + role), Version: "1.0.0"},
		Read: &roweval.ReadRow{
			Fact: semreg.DefinitionRef{Pack: pack, ID: fact, Version: "1.0.0"},
			Unit: unit, Policy: policy,
			Dimensions: map[semreg.DefinitionID]string{semreg.DefinitionID("infrastructure.dimension." + role): role + "-resource"},
		},
	}
}

func meterFaultHook(model, offset uint16) roweval.RowHook {
	// Evt defines fault bits 2–7 and OEM bits 16–30 on every meter.
	// The other meter layouts also name bits 8–15 as reserved.
	const faultMask uint32 = 0x000000fc
	knownMask := faultMask | 0x7fff0000
	if model != 201 {
		knownMask |= 0x0000ff00
	}
	return func(in roweval.DetachedInputs, _ roweval.RowID, _ roweval.Direction, _ roweval.TypedValue) (roweval.DerivedValue, roweval.Reason) {
		word := binary.BigEndian.Uint32(in.Inputs()[0].Payload[int(offset)*2:])
		if word&^knownMask != 0 {
			return roweval.DerivedValue{}, roweval.ReasonConversion
		}
		token := "infrastructure.status.fault.clear"
		if word&faultMask != 0 {
			token = "infrastructure.status.fault.present"
		}
		return roweval.DerivedValue{Value: semreg.Value{
			Kind: semreg.ValueSymbol, Symbol: &semreg.Symbol{Namespace: "infrastructure.status.fault", Token: token, Known: true},
		}}, ""
	}
}
