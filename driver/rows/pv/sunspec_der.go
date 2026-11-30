package pv

import (
	"fmt"

	"github.com/Project-Helianthus/helianthus-modbusreg/sunspec"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/roweval"
)

var derACPoints = []inverterPoint{
	{"W", "pv.ac.aggregate_active_power", "inverter", "unit.watt", roweval.Convert{}},
	{"VA", "pv.ac.aggregate_apparent_power", "inverter", "unit.volt_ampere", roweval.Convert{}},
	{"Var", "pv.ac.aggregate_reactive_power", "inverter", "unit.volt_ampere_reactive", roweval.Convert{}},
	{"PF", "pv.ac.power_factor", "inverter", "unit.ratio", roweval.Convert{Numeric: &roweval.Affine{Num: 1, Den: 100}}},
	{"A", "pv.ac.aggregate_current", "inverter", "unit.ampere", roweval.Convert{}},
	{"Hz", "pv.ac.frequency", "inverter", "unit.hertz", roweval.Convert{}},
	{"TotWhInj", "pv.energy.generated", "system", "unit.joule", roweval.Convert{Numeric: &roweval.Affine{Num: 3600, Den: 1}}},
	{"TmpCab", "pv.temperature.inverter", "inverter", "unit.kelvin", roweval.Convert{Numeric: &roweval.Affine{Num: 1, Den: 1, Add: semreg.Decimal{Coefficient: "27315", Exponent10: -2}}}},
}

var derPhasePoints = []inverterPoint{
	{"W", "pv.ac.active_power", "phase", "unit.watt", roweval.Convert{}},
	{"VA", "pv.ac.apparent_power", "phase", "unit.volt_ampere", roweval.Convert{}},
	{"Var", "pv.ac.reactive_power", "phase", "unit.volt_ampere_reactive", roweval.Convert{}},
	{"A", "pv.ac.current", "phase", "unit.ampere", roweval.Convert{}},
	{"V", "pv.ac.voltage", "phase", "unit.volt", roweval.Convert{}},
	{native: "PF"}, {native: "TotWhInj"}, {native: "TotWhAbs"}, {native: "TotVarhInj"}, {native: "TotVarhAbs"},
}

// SunSpecDERACRows returns the numeric and categorical Model 701 measurement rows.
func SunSpecDERACRows(registry sunspec.DecoderRegistry, occurrence uint32, policy semreg.PolicyID) (roweval.Table[SunSpecSelector], error) {
	key := sunspec.DecoderKey{ModelID: 701, ModelLength: 153, SchemaRevision: sunspec.ModelsRevisionV2}
	points := append([]inverterPoint(nil), derACPoints...)
	for _, name := range []string{"ACType", "St", "InvSt", "ConnSt", "Alrm", "DERMode", "LLV", "LNV", "TotWhAbs", "TotVarhInj", "TotVarhAbs", "TmpAmb", "TmpSnk", "TmpTrns", "TmpSw", "TmpOt", "ThrotPct", "ThrotSrc"} {
		points = append(points, inverterPoint{native: name})
	}
	for _, phase := range []string{"L1", "L2", "L3"} {
		for _, p := range derPhasePoints {
			p.native += phase
			points = append(points, p)
		}
	}
	for _, pair := range []string{"VL1L2", "VL2L3", "VL3L1"} {
		points = append(points, inverterPoint{pair, "infrastructure.ac.voltage_line_line", "line_pair", "unit.volt", roweval.Convert{}})
	}
	for i := range points {
		points[i].native = "sunspec.der.v2.701." + points[i].native
	}
	return sunSpecFixedRows(registry, key, occurrence, points, policy)
}

// SunSpecDERPVPortRows returns the rows and compact payload for a single PV
// port. The port index is the one-based index in the decoded model.
func SunSpecDERPVPortRows(model sunspec.DecodedModel, port uint16, policy semreg.PolicyID) (roweval.Table[SunSpecSelector], []uint16, error) {
	var table roweval.Table[SunSpecSelector]
	if model.Key().ModelID != 714 || model.Key().SchemaRevision != sunspec.ModelsRevisionV2 || !model.GeometryValid() || port == 0 {
		return table, nil, fmt.Errorf("invalid Model 714 PV port observation")
	}
	for _, fact := range model.Facts() {
		if fact.PointName != "PrtTyp" || fact.RepeatIndex != port || !fact.Repeated {
			continue
		}
		kind, _, ok := fact.Value.Enum()
		if ok && kind == 0 {
			return derPVPortRows(model.RawWords(), model.Ordinal(), port, policy)
		}
		break
	}
	return table, nil, fmt.Errorf("port %d of model 714 is not typed as PV", port)
}

func derPVPortRows(words []uint16, occurrence uint32, port uint16, policy semreg.PolicyID) (roweval.Table[SunSpecSelector], []uint16, error) {
	base := uint16(20 + (uint32(port)-1)*25)
	var table roweval.Table[SunSpecSelector]
	typeRow := SunSpecNativeRow(714, occurrence, sunspec.FixedPoint{Name: "PrtTyp", FieldID: "der.dc.port.type", Type: sunspec.TypeEnum16, WordOffset: base, WordWidth: 1})
	typeRow.Wire.BitOffset = 0
	table.Native = append(table.Native, typeRow)
	payload := []uint16{words[base]}
	for _, p := range []struct {
		point, scale, native, unit, fact, si string
		at, sf                               uint16
		kind                                 sunspec.PointType
	}{
		{"DCA", "DCA_SF", "der.dc.port.current", "A", "pv.dc.current", "unit.ampere", base + 10, 15, sunspec.TypeInt16},
		{"DCV", "DCV_SF", "der.dc.port.voltage", "V", "pv.dc.voltage", "unit.volt", base + 11, 16, sunspec.TypeUint16},
		{"DCW", "DCW_SF", "der.dc.port.power", "W", "pv.dc.power", "unit.watt", base + 12, 17, sunspec.TypeInt16},
	} {
		sfID := "sunspec.der.v2.714." + p.scale
		row := SunSpecNativeRow(714, occurrence, sunspec.FixedPoint{Name: p.point, FieldID: p.native, Type: p.kind, Unit: p.unit, WordOffset: p.at, WordWidth: 1})
		scale := SunSpecNativeRow(714, occurrence, sunspec.FixedPoint{Name: p.scale, FieldID: sfID, Type: sunspec.TypeScaleFactor, WordOffset: p.sf, WordWidth: 1})
		row.Wire.BitOffset, scale.Wire.BitOffset = uint16(len(payload))*16, uint16(len(payload)+1)*16
		row.Decode.Numeric = &roweval.Affine{Num: 1, Den: 1, ExponentRow: sfID}
		payload = append(payload, words[p.at], words[p.sf])
		table.Native = append(table.Native, row, scale)
		table.Bindings = append(table.Bindings, inverterBinding(p.native, p.point, inverterPoint{
			fact: semreg.DefinitionID(p.fact), role: "input", unit: semreg.DefinitionID(p.si),
		}, policy))
	}
	return table, payload, nil
}
