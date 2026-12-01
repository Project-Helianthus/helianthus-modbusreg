package pv

import (
	"fmt"
	"math"
	"math/big"
	"math/bits"
	"strconv"

	wire "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-modbusreg/sunspec"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/roweval"
)

// SunSpecSelector identifies a point within a model occurrence. Word zero is the model ID.
type SunSpecSelector struct {
	Function              wire.FunctionCode
	ModelID               uint16
	Occurrence            uint32
	WordOffset, WordCount uint16
}

const (
	pvPackID    = "helianthus.pack.pv"
	infraPackID = "helianthus.pack.infrastructure"
)

type inverterPoint struct {
	native     string
	fact       semreg.DefinitionID
	role       string
	unit       semreg.DefinitionID
	conversion roweval.Convert
}

var inverterPoints = []inverterPoint{
	{"inverter.ac.power.active", "pv.ac.aggregate_active_power", "inverter", "unit.watt", roweval.Convert{}},
	{"inverter.ac.current.total", "pv.ac.aggregate_current", "inverter", "unit.ampere", roweval.Convert{}},
	{"inverter.ac.power.apparent", "pv.ac.aggregate_apparent_power", "inverter", "unit.volt_ampere", roweval.Convert{}},
	{"inverter.ac.power.reactive", "pv.ac.aggregate_reactive_power", "inverter", "unit.volt_ampere_reactive", roweval.Convert{}},
	{"inverter.ac.frequency", "pv.ac.frequency", "inverter", "unit.hertz", roweval.Convert{}},
	{"inverter.ac.power_factor", "pv.ac.power_factor", "inverter", "unit.ratio", roweval.Convert{Numeric: &roweval.Affine{Num: 1, Den: 100}}},
	{"inverter.dc.current", "pv.dc.aggregate_current", "inverter", "unit.ampere", roweval.Convert{}},
	{"inverter.dc.voltage", "pv.dc.aggregate_voltage", "inverter", "unit.volt", roweval.Convert{}},
	{"inverter.dc.power", "pv.dc.aggregate_power", "inverter", "unit.watt", roweval.Convert{}},
	{"inverter.ac.energy_lifetime", "pv.energy.generated", "system", "unit.joule", roweval.Convert{Numeric: &roweval.Affine{Num: 3600, Den: 1}}},
	{"inverter.temperature.cabinet", "pv.temperature.inverter", "inverter", "unit.kelvin", roweval.Convert{Numeric: &roweval.Affine{Num: 1, Den: 1, Add: semreg.Decimal{Coefficient: "27315", Exponent10: -2}}}},
}

var nativeInverterPoints = []string{
	"inverter.temperature.heatsink", "inverter.temperature.transformer", "inverter.temperature.other",
	"inverter.operating_state", "inverter.vendor_state", "inverter.events.1", "inverter.events.2",
	"inverter.vendor_events.1", "inverter.vendor_events.2", "inverter.vendor_events.3", "inverter.vendor_events.4",
}

// SunSpecInverterRows returns the row batch for one cataloged inverter
// occurrence. Evaluate its selectors against the words of that occurrence.
func SunSpecInverterRows(registry sunspec.DecoderRegistry, key sunspec.DecoderKey, occurrence uint32, policy semreg.PolicyID) (roweval.Table[SunSpecSelector], error) {
	var phases, pairs []string
	switch key.ModelID {
	case 101, 111:
		phases = []string{"a"}
	case 102, 112:
		phases, pairs = []string{"a", "b"}, []string{"ab"}
	case 103, 113:
		phases, pairs = []string{"a", "b", "c"}, []string{"ab", "bc", "ca"}
	default:
		return roweval.Table[SunSpecSelector]{}, fmt.Errorf("SunSpec model %d is outside the inverter row batch", key.ModelID)
	}

	points := append([]inverterPoint(nil), inverterPoints...)
	for _, phase := range phases {
		points = append(points,
			inverterPoint{"inverter.ac.current.phase_" + phase, "pv.ac.current", "phase", "unit.ampere", roweval.Convert{}},
			inverterPoint{"inverter.ac.voltage.phase_" + phase, "pv.ac.voltage", "phase", "unit.volt", roweval.Convert{}},
		)
	}
	for _, pair := range pairs {
		points = append(points, inverterPoint{"inverter.ac.voltage.line_" + pair, "infrastructure.ac.voltage_line_line", "line_pair", "unit.volt", roweval.Convert{}})
	}
	for _, field := range nativeInverterPoints {
		points = append(points, inverterPoint{native: field})
	}

	return sunSpecFixedRows(registry, key, occurrence, points, policy)
}

func sunSpecFixedRows(registry sunspec.DecoderRegistry, key sunspec.DecoderKey, occurrence uint32, points []inverterPoint, policy semreg.PolicyID) (roweval.Table[SunSpecSelector], error) {
	var table roweval.Table[SunSpecSelector]
	scales := make(map[string]bool)
	for _, mapping := range points {
		point, scale, ok := registry.FixedPointLayout(key, mapping.native)
		if !ok {
			return roweval.Table[SunSpecSelector]{}, fmt.Errorf("missing SunSpec model %d layout for %s", key.ModelID, mapping.native)
		}
		row := SunSpecNativeRow(key.ModelID, occurrence, point)
		if scale.FieldID != "" {
			row.Decode.Numeric = &roweval.Affine{Num: 1, Den: 1, ExponentRow: scale.FieldID}
			if !scales[scale.FieldID] {
				table.Native = append(table.Native, SunSpecNativeRow(key.ModelID, occurrence, scale))
				scales[scale.FieldID] = true
			}
		}
		table.Native = append(table.Native, row)
		if mapping.fact != "" {
			table.Bindings = append(table.Bindings, inverterBinding(point.FieldID, point.Name, mapping, policy))
		}
	}
	return table, nil
}

func inverterBinding(nativeID, nativeName string, mapping inverterPoint, policy semreg.PolicyID) roweval.BindingRow {
	role := mapping.role
	pack, dimension := pvPackID, semreg.DefinitionID("pv.dimension."+role)
	service := semreg.DefinitionID("pv.service." + role)
	capability := definition(pvPackID, semreg.DefinitionID("pv.capability.read."+role))
	if role == "line_pair" {
		pack, dimension, service = infraPackID, "infrastructure.dimension.line_pair", "infrastructure.service.line_pair"
		capability = semreg.DefinitionRef{}
	}
	return roweval.BindingRow{
		NativeID: nativeID, SpecRef: nativeName, SubjectRole: role,
		Service: definition(pack, service), Capability: capability,
		Read: &roweval.ReadRow{
			Fact: definition(pack, mapping.fact), Unit: mapping.unit, Policy: policy,
			Dimensions: map[semreg.DefinitionID]string{dimension: role + "-resource"}, ToRegistry: mapping.conversion,
		},
	}
}

func definition(pack string, id semreg.DefinitionID) semreg.DefinitionRef {
	return semreg.DefinitionRef{Pack: semreg.PackRef{ID: semreg.DefinitionID(pack), Version: "1.0.0"}, ID: id, Version: "1.0.0"}
}

// SunSpecNativeRow builds the readable wire row of a catalog point.
func SunSpecNativeRow(model uint16, occurrence uint32, p sunspec.FixedPoint) roweval.NativeRow[SunSpecSelector] {
	var codec string
	var sentinel uint64
	disposition := string(sunspec.ValueNotImplemented)
	var domain roweval.Bounds
	switch p.Type {
	case sunspec.TypeInt16:
		codec, sentinel = "int", 0x8000
	case sunspec.TypeInt32:
		codec, sentinel = "int", 0x80000000
	case sunspec.TypeScaleFactor:
		codec, sentinel = "int", 0x8000
		lo := semreg.Decimal{Coefficient: "-1", Exponent10: 1}
		hi := semreg.Decimal{Coefficient: "1", Exponent10: 1}
		domain = roweval.Bounds{Min: &lo, Max: &hi}
	case sunspec.TypeFloat32:
		codec, sentinel = "float32", 0x7fc00000
	case sunspec.TypeAccumulator32:
		codec, sentinel, disposition = "uint", 0, string(sunspec.ValueNotAccumulated)
	case sunspec.TypeBitfield32, sunspec.TypeUint32:
		codec, sentinel = "uint", 0xffffffff
	case sunspec.TypeUint64:
		codec, sentinel = "uint", math.MaxUint64
	case sunspec.TypeUint16, sunspec.TypeEnum16, sunspec.TypeBitfield16, sunspec.TypeCount:
		codec, sentinel = "uint", 0xffff
	}
	return roweval.NativeRow[SunSpecSelector]{
		ID: p.FieldID, Unit: p.Unit, SpecRef: p.Name, Domain: domain,
		At: SunSpecSelector{wire.FunctionReadHoldingRegisters, model, occurrence, p.WordOffset, p.WordWidth},
		Wire: roweval.Layout{
			BitOffset: p.WordOffset * 16, Width: p.WordWidth * 16, Codec: codec,
			ByteOrder: "big", WordOrder: "high-first", BitOrder: "lsb",
			Sentinels: map[uint64]string{sentinel: disposition},
		},
	}
}

// SunSpecDescriptors supplies the wire codecs for the inverter tables.
func SunSpecDescriptors() roweval.Descriptors[SunSpecSelector] {
	return RegisterReadDescriptors[SunSpecSelector]()
}

// RegisterReadDescriptors supplies the codecs for read-only big-endian register rows.
func RegisterReadDescriptors[S any]() roweval.Descriptors[S] {
	identity := func(n uint64, _ uint16) (uint64, error) { return n, nil }
	bigEndian := func(n uint64, width uint16) (uint64, error) {
		return bits.ReverseBytes64(n) >> (64 - width), nil
	}
	readOnly := func(semreg.Decimal, uint16) (uint64, error) { return 0, fmt.Errorf("read-only point codec") }
	return roweval.Descriptors[S]{
		Codecs: map[string]roweval.Codec{
			"int": {Decode: func(raw uint64, width uint16) (semreg.Decimal, error) {
				shift := 64 - width
				return exactDecimal(new(big.Rat).SetInt64(int64(raw<<shift) >> shift))
			}, Encode: readOnly},
			"uint": {Decode: func(raw uint64, _ uint16) (semreg.Decimal, error) {
				return exactDecimal(new(big.Rat).SetInt(new(big.Int).SetUint64(raw)))
			}, Encode: readOnly},
			"float32": {Decode: func(raw uint64, _ uint16) (semreg.Decimal, error) {
				// Match the SunSpec capability's shortest float32 round-trip decimal.
				value := float64(math.Float32frombits(uint32(raw)))
				x, ok := new(big.Rat).SetString(strconv.FormatFloat(value, 'g', -1, 32))
				if !ok {
					return semreg.Decimal{}, fmt.Errorf("invalid IEEE FLOAT")
				}
				if decimal, err := exactDecimal(x); err == nil {
					return decimal, nil
				}
				// The shortest form can exceed SemReg's exponent range
				// even when the exact binary value fits.
				return exactDecimal(x.SetFloat64(value))
			}, Encode: readOnly},
		},
		ByteOrders: map[string]roweval.Order{"big": {Decode: bigEndian, Encode: bigEndian}},
		WordOrders: map[string]roweval.Order{"high-first": {Decode: identity, Encode: identity}},
		BitOrders:  map[string]roweval.Order{"lsb": {Decode: identity, Encode: identity}},
	}
}

func exactDecimal(value *big.Rat) (semreg.Decimal, error) {
	if value.Sign() == 0 {
		return semreg.Decimal{Coefficient: "0"}, nil
	}
	// Use the SemReg decimal domain without rounding the native measurement.
	scaled := new(big.Rat).Mul(value, big.NewRat(1_000_000_000_000_000_000, 1))
	if !scaled.IsInt() {
		return semreg.Decimal{}, fmt.Errorf("value is outside exact decimal precision")
	}
	n := scaled.Num()
	exp := int32(-18)
	for exp < 18 {
		q, r := new(big.Int).QuoRem(n, big.NewInt(10), new(big.Int))
		if r.Sign() != 0 {
			break
		}
		n, exp = q, exp+1
	}
	result := semreg.Decimal{Coefficient: n.String(), Exponent10: exp}
	return result, result.Validate()
}
