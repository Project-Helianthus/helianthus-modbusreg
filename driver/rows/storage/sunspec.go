package storage

import (
	"encoding/binary"
	"errors"
	"slices"
	"strconv"

	wire "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/rows/pv"
	"github.com/Project-Helianthus/helianthus-modbusreg/sunspec"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/roweval"
)

// SunSpecSelector identifies a point within a decoded model occurrence.
type SunSpecSelector struct {
	Function              wire.FunctionCode
	ModelID               uint16
	Occurrence            uint32
	WordOffset, WordCount uint16
}

// SunSpecPoint keeps the exact native value, including sentinel and scale
// information, and the coordinates of its enclosing subject.
type SunSpecPoint struct {
	Selector    SunSpecSelector
	Point       sunspec.Fact
	Role        string
	Index       uint16
	StringIndex uint16
	CellIndex   uint16
}

// SunSpecPoints enumerates the points in an admitted occurrence in wire order.
func SunSpecPoints(model sunspec.DecodedModel) []SunSpecPoint {
	id := model.Key().ModelID
	switch id {
	case 713, 714, 802, 803, 804, 805:
	default:
		return nil
	}
	if model.Key().SchemaRevision != sunspec.ModelsRevisionV2 || !model.GeometryValid() || !model.Qualifies() {
		return nil
	}
	var points []SunSpecPoint
	offset := uint16(2)
	var stringIndex, moduleIndex uint16
	facts := model.Facts()
	for _, fact := range facts {
		if !fact.Repeated && (id == 804 || id == 805) {
			number, ok := fact.Value.Unsigned()
			if fact.Value.State() == sunspec.ValueValid && ok {
				switch fact.PointName {
				case "Idx", "StrIdx":
					stringIndex = uint16(number)
				case "ModIdx":
					moduleIndex = uint16(number)
				}
			}
		}
	}
	for i, fact := range facts {
		count := uint16(len(fact.Value.RawWords()))
		point := SunSpecPoint{Selector: SunSpecSelector{wire.FunctionReadHoldingRegisters, id, model.Ordinal(), offset, count}, Point: fact, Role: "pack"}
		offset += count
		switch {
		case id == 714 && fact.Repeated:
			point.Role, point.Index = "port", fact.RepeatIndex
		case id == 803 && fact.Repeated:
			point.Role, point.Index, point.StringIndex = "string", fact.RepeatIndex, fact.RepeatIndex
		case id == 804 && fact.Repeated:
			point.Role, point.Index, point.StringIndex = "module", fact.RepeatIndex, stringIndex
		case id == 804:
			point.Role, point.Index, point.StringIndex = "string", stringIndex, stringIndex
		case id == 805:
			point.Role, point.Index, point.StringIndex = "module", moduleIndex, stringIndex
		}
		if point.Role == "module" && sunSpecModuleCellPoints[fact.PointName].element != "" && i+1 < len(facts) {
			index := facts[i+1]
			if index.PointName == fact.PointName+"Cell" && index.RepeatIndex == fact.RepeatIndex &&
				index.Value.State() == sunspec.ValueValid {
				if number, ok := index.Value.Unsigned(); ok {
					point.CellIndex = uint16(number)
				}
			}
		}
		points = append(points, point)
	}
	return points
}

type pointBinding struct {
	element, unit semreg.DefinitionID
	role          string
	convert       roweval.Convert
}

func affine(num, den int64) roweval.Convert {
	return roweval.Convert{Numeric: &roweval.Affine{Num: num, Den: den}}
}

var sunSpecPackPoints = map[uint16]map[string]pointBinding{
	713: {
		"WHRtg":   {"storage.energy.nominal_capacity", "unit.joule", "pack", affine(3600, 1)},
		"WHAvail": {"storage.energy.remaining", "unit.joule", "pack", affine(3600, 1)},
		"SoC":     {"storage.state.soc", "unit.ratio", "pack", affine(1, 100)},
		"SoH":     {"storage.state.soh", "unit.ratio", "pack", affine(1, 100)},
	},
	802: {
		"AHRtg":         {"storage.capacity.charge", "unit.ampere_hour", "pack", roweval.Convert{}},
		"WHRtg":         {"storage.energy.nominal_capacity", "unit.joule", "pack", affine(3600, 1)},
		"WChaRteMax":    {"storage.nameplate.dc_charge_power_maximum", "unit.watt", "pack", roweval.Convert{}},
		"WDisChaRteMax": {"storage.nameplate.dc_discharge_power_maximum", "unit.watt", "pack", roweval.Convert{}},
		"SoC":           {"storage.state.soc", "unit.ratio", "pack", affine(1, 100)},
		"SoH":           {"storage.state.soh", "unit.ratio", "pack", affine(1, 100)},
		"CellVMax":      {"storage.cell.voltage_maximum", "unit.volt", "cell", roweval.Convert{}},
		"CellVMin":      {"storage.cell.voltage_minimum", "unit.volt", "cell", roweval.Convert{}},
		"NCyc":          {"storage.state.cycle_count", "unit.one", "pack", roweval.Convert{}},
		"A":             {"storage.pack.current", "unit.ampere", "pack", roweval.Convert{}},
		"V":             {"storage.pack.voltage", "unit.volt", "pack", roweval.Convert{}},
		"W":             {"storage.pack.power", "unit.watt", "pack", roweval.Convert{}},
		"AChaMax":       {"storage.limit.charge_current", "unit.ampere", "pack", roweval.Convert{}},
		"ADisChaMax":    {"storage.limit.discharge_current", "unit.ampere", "pack", roweval.Convert{}},
	},
}

const sunSpecStoragePortRole = "storage-port"

var sunSpecStoragePortPoints = map[string]pointBinding{
	"DCA": {"storage.pack.current", "unit.ampere", sunSpecStoragePortRole, roweval.Convert{}},
	"DCV": {"storage.pack.voltage", "unit.volt", sunSpecStoragePortRole, roweval.Convert{}},
	"DCW": {"storage.pack.power", "unit.watt", sunSpecStoragePortRole, roweval.Convert{}},
	"Tmp": {"storage.temperature.pack", "unit.kelvin", sunSpecStoragePortRole, roweval.Convert{
		Numeric: &roweval.Affine{Num: 1, Den: 1, Add: normalizedDecimal("27315", -2)},
	}},
	"DCWhInj": {"storage.energy.discharged", "unit.joule", sunSpecStoragePortRole, affine(3600, 1)},
	"DCWhAbs": {"storage.energy.charged", "unit.joule", sunSpecStoragePortRole, affine(3600, 1)},
}

var sunSpecCellTemperature = pointBinding{"storage.temperature.cell", "unit.kelvin", "cell", roweval.Convert{
	Numeric: &roweval.Affine{Num: 1, Den: 1, Add: normalizedDecimal("27315", -2)},
}}

var sunSpecModuleCellPoints = map[string]pointBinding{
	"ModCellTmpMax": sunSpecCellTemperature,
	"ModCellTmpMin": sunSpecCellTemperature,
	"CellTmpMax":    sunSpecCellTemperature,
	"CellTmpMin":    sunSpecCellTemperature,
	"ModCellVMax":   {"storage.cell.voltage_maximum", "unit.volt", "cell", roweval.Convert{}},
	"ModCellVMin":   {"storage.cell.voltage_minimum", "unit.volt", "cell", roweval.Convert{}},
	"CellVMax":      {"storage.cell.voltage_maximum", "unit.volt", "cell", roweval.Convert{}},
	"CellVMin":      {"storage.cell.voltage_minimum", "unit.volt", "cell", roweval.Convert{}},
}

func storageBinding(id, spec string, b pointBinding, policy semreg.PolicyID) roweval.BindingRow {
	pack := semreg.PackRef{ID: "helianthus.pack.storage", Version: "1.1.0"}
	ref := func(id semreg.DefinitionID) semreg.DefinitionRef {
		return semreg.DefinitionRef{Pack: pack, ID: id, Version: "1.1.0"}
	}
	dimension := b.role
	if b.role == sunSpecStoragePortRole {
		dimension = "pack"
	}
	return roweval.BindingRow{
		NativeID: id, SpecRef: spec, SubjectRole: b.role,
		Service:    ref(semreg.DefinitionID("storage.service." + dimension)),
		Capability: ref(semreg.DefinitionID("storage.capability.read." + dimension)),
		Read: &roweval.ReadRow{Fact: ref(b.element), Unit: b.unit, Policy: policy, ToRegistry: b.convert,
			Dimensions: map[semreg.DefinitionID]string{semreg.DefinitionID("storage.dimension." + dimension): b.role + "-resource"}},
	}
}

// EvaluateSunSpec matches one selector and retains the decoded point even when
// its value is unusable or the exact subject role has no pack binding.
// For model 714, the caller supplies the storage-port role and resource
// coordinate only for the selected occurrence and port whose reported type
// establishes a storage role.
func EvaluateSunSpec(model sunspec.DecodedModel, a roweval.Acquired[SunSpecSelector]) (SunSpecPoint, roweval.Evaluation, error) {
	for _, p := range SunSpecPoints(model) {
		if a.Selector != p.Selector {
			continue
		}
		value := p.Point.Value
		if value.State() != sunspec.ValueValid {
			reason := roweval.Reason(string(value.State()))
			result := roweval.Evaluation{Reason: reason}
			words := value.RawWords()
			if len(words) > 0 && len(words) <= 4 {
				var raw uint64
				for _, word := range words {
					raw = raw<<16 | uint64(word)
				}
				result.Native = &roweval.Native{RowID: p.Point.PointName, Unit: p.Point.Unit, Raw: raw,
					Reason: reason, Evidence: slices.Clone(a.Template.Evidence)}
			}
			return p, result, nil
		}
		var number semreg.Decimal
		switch {
		case value.PointType() == sunspec.TypeString:
			return p, roweval.Evaluation{Reason: roweval.ReasonNoBinding}, nil
		default:
			number = sunSpecDecimal(value)
		}
		b := sunSpecPackPoints[p.Selector.ModelID][p.Point.PointName]
		if _, resolved := a.Roles.Subjects[sunSpecStoragePortRole]; resolved && p.Role == "port" {
			b = sunSpecStoragePortPoints[p.Point.PointName]
		}
		if _, resolved := a.Roles.Subjects["cell"]; resolved && p.CellIndex != 0 {
			b = sunSpecModuleCellPoints[p.Point.PointName]
		}
		result, err := evaluateWords(a, p.Point.PointName, p.Point.Unit, value.RawWords(), number, b)
		// Models 802 and 714 state no direction for their current and power.
		if err == nil && result.Candidate != nil && (b.element == "storage.pack.current" || b.element == "storage.pack.power") {
			pv.MarkDirectionUnstated(&result)
		}
		return p, result, err
	}
	return SunSpecPoint{}, roweval.Evaluation{Reason: roweval.ReasonNoMatch}, nil
}

func sunSpecDecimal(value sunspec.Value) semreg.Decimal {
	if d, ok := value.Decimal(); ok {
		return normalizedDecimal(strconv.FormatInt(d.Coefficient, 10), int32(d.Exponent))
	}
	if d, ok := value.UnsignedDecimal(); ok {
		return normalizedDecimal(strconv.FormatUint(d.Coefficient, 10), int32(d.Exponent))
	}
	if n, ok := value.Signed(); ok {
		return normalizedDecimal(strconv.FormatInt(n, 10), 0)
	}
	words := value.RawWords()
	var n uint64
	for _, w := range words {
		n = n<<16 | uint64(w)
	}
	return normalizedDecimal(strconv.FormatUint(n, 10), 0)
}

func normalizedDecimal(coefficient string, exponent int32) semreg.Decimal {
	if coefficient == "0" {
		return semreg.Decimal{Coefficient: "0"}
	}
	for len(coefficient) > 1 && coefficient[len(coefficient)-1] == '0' && exponent < 18 {
		coefficient = coefficient[:len(coefficient)-1]
		exponent++
	}
	return semreg.Decimal{Coefficient: coefficient, Exponent10: exponent}
}

func evaluateWords[S any](a roweval.Acquired[S], id, unit string, words []uint16, number semreg.Decimal, binding pointBinding, hooks ...roweval.RowHook) (roweval.Evaluation, error) {
	const order = "native"
	identity := func(n uint64, _ uint16) (uint64, error) { return n, nil }
	bigEndian := func(n uint64, width uint16) (uint64, error) {
		var out uint64
		for i := uint16(0); i < width; i += 8 {
			out = out<<8 | n&0xff
			n >>= 8
		}
		return out, nil
	}
	decode := func(_ uint64, _ uint16) (semreg.Decimal, error) { return number, nil }
	encode := func(_ semreg.Decimal, _ uint16) (uint64, error) { return 0, errors.New("read-only point") }
	a.Descriptors = roweval.Descriptors[S]{
		Codecs:     map[string]roweval.Codec{"point": {Decode: decode, Encode: encode}},
		ByteOrders: map[string]roweval.Order{order: {Decode: bigEndian, Encode: bigEndian}},
		WordOrders: map[string]roweval.Order{order: {Decode: identity, Encode: identity}},
		BitOrders:  map[string]roweval.Order{order: {Decode: identity, Encode: identity}},
	}
	a.Payload = nil
	for _, word := range words {
		a.Payload = binary.BigEndian.AppendUint16(a.Payload, word)
	}
	t := roweval.Table[S]{Native: []roweval.NativeRow[S]{
		{ID: id, SpecRef: id, At: a.Selector, Unit: unit,
			Wire: roweval.Layout{Width: uint16(len(words)) * 16, Codec: "point", ByteOrder: order, WordOrder: order, BitOrder: order}},
	}}
	if len(hooks) != 0 {
		t.Hooks = map[string]roweval.RowHook{"derived": hooks[0]}
	}
	if binding.element != "" {
		t.Bindings = []roweval.BindingRow{storageBinding(id, id, binding, a.Template.FreshnessPolicy.PolicyID)}
	}
	return roweval.Evaluate(t, a)
}
