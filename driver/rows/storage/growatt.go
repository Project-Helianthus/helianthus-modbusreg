package storage

import (
	"slices"
	"strconv"

	wire "github.com/Project-Helianthus/helianthus-modbus"
	producer "github.com/Project-Helianthus/helianthus-modbusreg/driver/storage"
	"github.com/Project-Helianthus/helianthus-modbusreg/growatt"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"

	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/roweval"
)

// RegisterSelector identifies the addressed slice of a register table.
type RegisterSelector struct {
	Table         wire.LogicalTable
	Offset, Count uint16
}

// GrowattStatusWords returns the producer's named conditions and raw words.
func GrowattStatusWords(status producer.NativeStatus) growatt.BMSStatusWords {
	return status.Status.StatusWords
}

// GrowattCell retains the 1-based cell index, native value and register selector.
type GrowattCell struct {
	Index      int
	Millivolts uint16
	Selector   RegisterSelector
}

// GrowattCells retains the already acquired diagnostic and its valid extrema.
// SpreadMillivolts is valid only when both extrema have a nonzero index.
type GrowattCells struct {
	Diagnostic       *growatt.BMSMultiGroupDiagnostic
	Minimum, Maximum GrowattCell
	SpreadMillivolts uint16
}

// GrowattCellRows consumes the diagnostic attached to the base observation.
func GrowattCellRows(status producer.NativeStatus) GrowattCells {
	if status.Diagnostic == nil {
		return GrowattCells{}
	}
	diagnostic := status.Diagnostic.Typed
	slices := diagnostic.RawSlices()
	if len(slices) != 5 {
		return GrowattCells{}
	}
	result := GrowattCells{Diagnostic: &diagnostic}
	for group, block := range slices[2:4] {
		for i, mv := range block.Words {
			if mv == 0 {
				continue
			}
			cell := GrowattCell{Index: group*len(block.Words) + i + 1, Millivolts: mv, Selector: RegisterSelector{wire.HoldingRegisters, block.Offset + uint16(i), 1}}
			if result.Minimum.Index == 0 || mv < result.Minimum.Millivolts {
				result.Minimum = cell
			}
			if result.Maximum.Index == 0 || mv > result.Maximum.Millivolts {
				result.Maximum = cell
			}
		}
	}
	result.SpreadMillivolts = result.Maximum.Millivolts - result.Minimum.Millivolts
	return result
}

// EvaluateGrowattExtrema evaluates one extrema row selected by its physical
// register. The caller resolves the cell subject from the returned index.
func EvaluateGrowattExtrema(cells GrowattCells, maximum bool, a roweval.Acquired[RegisterSelector]) (GrowattCell, roweval.Evaluation, error) {
	cell, id, element := cells.Minimum, "cell_voltage_minimum_millivolts", "storage.cell.voltage_minimum"
	if maximum {
		cell, id, element = cells.Maximum, "cell_voltage_maximum_millivolts", "storage.cell.voltage_maximum"
	}
	if cell.Index == 0 || a.Selector != cell.Selector {
		return GrowattCell{}, roweval.Evaluation{Reason: roweval.ReasonNoMatch}, nil
	}
	n := normalizedDecimal(strconv.Itoa(int(cell.Millivolts)), 0)
	result, err := evaluateWords(a, id, "mV", []uint16{cell.Millivolts}, n, pointBinding{semreg.DefinitionID(element), "unit.volt", "cell", affine(1, 1000)})
	return cell, result, err
}

// EvaluateGrowattSpread evaluates the derived native spread from the two
// adjacent diagnostic cell blocks. Raw retains the minimum and maximum words
// in that order; cells retains their individual selectors and indices.
func EvaluateGrowattSpread(cells GrowattCells, a roweval.Acquired[RegisterSelector]) (roweval.Evaluation, error) {
	at := RegisterSelector{wire.HoldingRegisters, 0x0071, 32}
	if a.Selector != at || cells.Minimum.Index == 0 || cells.Maximum.Index == 0 ||
		cells.Maximum.Millivolts < cells.Minimum.Millivolts {
		return roweval.Evaluation{Reason: roweval.ReasonNoMatch}, nil
	}
	number := normalizedDecimal(strconv.Itoa(int(cells.Maximum.Millivolts-cells.Minimum.Millivolts)), 0)
	words := []uint16{cells.Minimum.Millivolts, cells.Maximum.Millivolts}
	const id = "cell_voltage_spread_millivolts"
	if a.Template.Quality.Assertion != semreg.AssertionInferred || a.Template.Origin.Kind != semreg.OriginDerived || a.Template.Derivation == nil {
		return evaluateWords(a, id, "mV", words, number, pointBinding{})
	}
	spread := pointBinding{"storage.cell.voltage_spread", "unit.volt", "pack", affine(1, 1000)}
	ref := storageBinding(id, id, spread, a.Template.FreshnessPolicy.PolicyID).Read.Fact
	for _, index := range a.Roles.Catalog {
		if index.Pack == ref.Pack && slices.Contains(index.Fields, ref) {
			return evaluateWords(a, id, "mV", words, number, spread)
		}
	}
	return evaluateWords(a, id, "mV", words, number, pointBinding{})
}

var growattConditionBindings = map[RegisterSelector]struct {
	name    string
	element semreg.DefinitionID
	active  string
}{
	{wire.HoldingRegisters, 0x0022, 1}: {"cell_overvoltage_warning", "storage.status.warning", "storage.status.warning.present"},
	{wire.HoldingRegisters, 0x0108, 1}: {"mosfet_overtemperature_protection", "storage.status.protection", "storage.status.protection.active"},
}

// EvaluateGrowattCondition projects one applicable DD06 condition on the pack.
// A clear symbol requires the selected word to have no named or opaque
// condition bits set.
func EvaluateGrowattCondition(status producer.NativeStatus, a roweval.Acquired[RegisterSelector]) (roweval.Evaluation, error) {
	binding, ok := growattConditionBindings[a.Selector]
	if !ok {
		return roweval.Evaluation{Reason: roweval.ReasonNoMatch}, nil
	}
	words := GrowattStatusWords(status)
	condition := slices.IndexFunc(words.Conditions, func(bit growatt.BMSNamedBit) bool {
		return bit.Offset == a.Selector.Offset && bit.Name == binding.name
	})
	if condition < 0 {
		return roweval.Evaluation{Reason: roweval.ReasonNoMatch}, nil
	}
	index := slices.IndexFunc(words.RawWords, func(word growatt.BMSRawWord) bool {
		return word.Offset == a.Selector.Offset
	})
	if index < 0 {
		return roweval.Evaluation{Reason: roweval.ReasonNoMatch}, nil
	}
	value := semreg.Decimal{Coefficient: "0"}
	raw := []uint16{words.RawWords[index].Word}
	if words.Conditions[condition].Set {
		value.Coefficient = "1"
	} else if slices.ContainsFunc(words.Conditions, func(bit growatt.BMSNamedBit) bool {
		return bit.Offset == a.Selector.Offset && bit.Set
	}) || slices.ContainsFunc(words.RawBits, func(bit growatt.BMSRawBit) bool {
		return bit.Offset == a.Selector.Offset
	}) {
		return evaluateWords(a, binding.name, "unit.one", raw, value, pointBinding{})
	}
	projection := pointBinding{binding.element, binding.element, "pack", roweval.Convert{Symbols: map[string]string{
		"0": string(binding.element) + ".clear",
		"1": binding.active,
	}}}
	return evaluateWords(a, binding.name, "unit.one", raw, value, projection)
}
