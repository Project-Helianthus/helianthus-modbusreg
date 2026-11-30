package pv

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/Project-Helianthus/helianthus-modbusreg/sunspec"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/roweval"
)

// SunSpecGridCodeRows returns the native reads and manual writes of a grid-code
// occurrence. The chain decoder owns geometry and point write access.
func SunSpecGridCodeRows(registry sunspec.DecoderRegistry, snapshot sunspec.ChainSnapshot, ordinal uint32) (roweval.Table[SunSpecSelector], []sunspec.PointWrite, error) {
	var table roweval.Table[SunSpecSelector]
	occurrences := snapshot.Occurrences()
	if ordinal == 0 || uint64(ordinal) > uint64(len(occurrences)) {
		return table, nil, fmt.Errorf("grid-code occurrence is absent")
	}
	occurrence := occurrences[ordinal-1]
	id := occurrence.ModelID()
	if (id < 125 || id > 145) && id != 703 && id != 707 && id != 708 && id != 709 {
		return table, nil, fmt.Errorf("model %d is outside the grid-code row batch", id)
	}
	writes, err := sunspec.PointWrites(registry, snapshot, ordinal)
	if err != nil {
		return table, nil, err
	}
	facts, err := gridCodeFacts(registry, snapshot, occurrence, ordinal)
	if err != nil {
		return table, nil, err
	}
	table, err = gridCodeReadRows(id, ordinal, facts)
	if err != nil {
		return table, nil, err
	}
	callable := writes[:0]
	for _, point := range writes {
		if !gridCodeWordOrderOpen(id, point.PointType()) {
			callable = append(callable, point)
		}
	}
	return table, callable, nil
}

func gridCodeFacts(registry sunspec.DecoderRegistry, snapshot sunspec.ChainSnapshot, occurrence sunspec.Occurrence, ordinal uint32) ([]sunspec.Fact, error) {
	if occurrence.ModelID() == 707 {
		for _, projection := range sunspec.ProjectSunSpecStructuralFacts(snapshot) {
			if projection.Ordinal() == ordinal {
				return projection.Facts(), nil
			}
		}
		return nil, fmt.Errorf("model 707 structural projection is absent")
	}
	model, err := registry.DecodeOccurrence(occurrence)
	if err != nil {
		return nil, err
	}
	if !model.GeometryValid() {
		return nil, fmt.Errorf("grid-code occurrence has invalid geometry")
	}
	return model.Facts(), nil
}

type gridCodePointKey struct {
	name, group string
	index       uint16
}

func gridCodeReadRows(id uint16, ordinal uint32, facts []sunspec.Fact) (roweval.Table[SunSpecSelector], error) {
	var table roweval.Table[SunSpecSelector]
	scales := make(map[gridCodePointKey]string)
	exponents := make([]gridCodePointKey, 0, len(facts)+2)
	for i, name := range []string{"ID", "L"} {
		table.Native = append(table.Native, SunSpecNativeRow(id, ordinal, sunspec.FixedPoint{
			Name: name, FieldID: fmt.Sprintf("sunspec.grid.%d.%s", id, name), Type: sunspec.TypeUint16, WordOffset: uint16(i), WordWidth: 1,
		}))
		exponents = append(exponents, gridCodePointKey{})
	}
	offset := uint32(2)
	for _, fact := range facts {
		raw := fact.Value.RawWords()
		width := uint32(len(raw))
		if span, ok := fact.OccurrenceSourceRange(); ok {
			offset, width = span.OccurrenceOffset(), span.WordCount()
		}
		start := offset
		offset += width
		if start < 2 || fact.Value.PointType() == sunspec.TypePad {
			continue
		}
		if start*16 > math.MaxUint16 {
			return roweval.Table[SunSpecSelector]{}, fmt.Errorf("grid-code point exceeds row evaluator bit-offset representation")
		}
		point := sunspec.FixedPoint{
			Name: fact.PointName, FieldID: fact.FieldID, Type: fact.Value.PointType(),
			Unit: fact.Unit, WordOffset: uint16(start), WordWidth: uint16(width),
		}
		_, nested := fact.NestedPath()
		if fact.Repeated || (nested && start >= 9) {
			point.FieldID += "." + strconv.FormatUint(uint64(start), 10)
		}
		key := gridCodePointKey{fact.PointName, fact.GroupID, fact.RepeatIndex}
		switch {
		case point.Type == sunspec.TypeString:
			table.Native = append(table.Native, gridCodeTextRow(&table, id, ordinal, point, fact))
			key = gridCodePointKey{}
		case gridCodeWordOrderOpen(id, point.Type):
			point.Type = sunspec.TypeUint16
			row := SunSpecNativeRow(id, ordinal, point)
			addGridCodeRawHook(&table, &row, int(start), int(width))
			table.Native = append(table.Native, row)
			key = gridCodePointKey{}
		default:
			table.Native = append(table.Native, SunSpecNativeRow(id, ordinal, point))
			if point.Type == sunspec.TypeScaleFactor {
				scales[key] = point.FieldID
			}
			key.name = gridCodeScale(id, fact.PointName)
		}
		exponents = append(exponents, key)
	}
	for i, key := range exponents {
		if key.name == "" {
			continue
		}
		scale := scales[key]
		if scale == "" {
			scale = scales[gridCodePointKey{name: key.name}]
		}
		if scale == "" {
			return roweval.Table[SunSpecSelector]{}, fmt.Errorf("grid-code scale %s is absent", key.name)
		}
		table.Native[i].Decode.Numeric = &roweval.Affine{Num: 1, Den: 1, ExponentRow: scale}
	}
	return table, nil
}

// Text points use the decoder's full-span value. The evaluator's scalar
// layout anchors the first word and the hook checks the full observation span.
func gridCodeTextRow(table *roweval.Table[SunSpecSelector], id uint16, ordinal uint32, point sunspec.FixedPoint, fact sunspec.Fact) roweval.NativeRow[SunSpecSelector] {
	point.Type = sunspec.TypeUint16
	row := SunSpecNativeRow(id, ordinal, point)
	row.Wire.Width, row.Wire.Sentinels = 16, nil
	row.Decode.Hook = row.ID
	if table.Hooks == nil {
		table.Hooks = make(map[string]roweval.RowHook)
	}
	var raw []byte
	for _, word := range fact.Value.RawWords() {
		raw = binary.BigEndian.AppendUint16(raw, word)
	}
	table.Hooks[row.ID] = func(in roweval.DetachedInputs, _ roweval.RowID, _ roweval.Direction, _ roweval.TypedValue) (roweval.DerivedValue, roweval.Reason) {
		payload := in.Inputs()[0].Payload
		start, end := int(point.WordOffset)*2, int(point.WordOffset)*2+len(raw)
		if end > len(payload) || !bytes.Equal(payload[start:end], raw) {
			return roweval.DerivedValue{}, roweval.ReasonNoMatch
		}
		if value, ok := fact.Value.Text(); ok {
			return roweval.DerivedValue{Value: semreg.Value{Kind: semreg.ValueText, Text: &value}}, ""
		}
		if fact.Value.State() == sunspec.ValueNotImplemented {
			return roweval.DerivedValue{}, roweval.ReasonSentinel
		}
		return roweval.DerivedValue{}, "invalid_text_encoding"
	}
	return row
}

// Model 708 and 709 multi-register curve samples have an established span
// and scale, with unresolved word order.
func gridCodeWordOrderOpen(model uint16, point sunspec.PointType) bool {
	return (model == 708 || model == 709) && point == sunspec.TypeUint32
}

// The scalar layout anchors the first register. The native value retains
// the complete block as wire-order hex.
func addGridCodeRawHook[S any](table *roweval.Table[S], row *roweval.NativeRow[S], offset, count int) {
	row.Wire.Width, row.Wire.Sentinels = 16, nil
	row.Decode.Hook = row.ID
	if table.Hooks == nil {
		table.Hooks = make(map[string]roweval.RowHook)
	}
	start, end := offset*2, (offset+count)*2
	table.Hooks[row.ID] = func(in roweval.DetachedInputs, _ roweval.RowID, _ roweval.Direction, _ roweval.TypedValue) (roweval.DerivedValue, roweval.Reason) {
		payload := in.Inputs()[0].Payload
		if len(payload) < end {
			return roweval.DerivedValue{}, roweval.ReasonShortPayload
		}
		value := hex.EncodeToString(payload[start:end])
		return roweval.DerivedValue{Value: semreg.Value{Kind: semreg.ValueText, Text: &value}}, ""
	}
}

// Scale references from the SunSpec grid-code point tables.
func gridCodeScale(model uint16, name string) string {
	name = strings.TrimRight(name, "0123456789")
	switch model {
	case 125:
		switch name {
		case "Sig":
			return "Sig_SF"
		}
	case 126:
		switch name {
		case "VAr":
			return "DeptRef_SF"
		case "RmpDecTmm", "RmpIncTmm":
			return "RmpIncDec_SF"
		case "V":
			return "V_SF"
		}
	case 127:
		switch name {
		case "HzStop", "HzStr":
			return "HzStrStop_SF"
		case "HzStopWGra":
			return "RmpIncDec_SF"
		case "WGra":
			return "WGra_SF"
		}
	case 128:
		switch name {
		case "ArGraSag", "ArGraSwell":
			return "ArGra_SF"
		case "BlkZnV", "DbVMax", "DbVMin", "HysBlkZnV":
			return "VRefPct_SF"
		}
	case 129, 130, 137, 138, 139, 140:
		switch name {
		case "Tms":
			return "Tms_SF"
		case "V":
			return "V_SF"
		}
	case 131:
		switch name {
		case "PF":
			return "PF_SF"
		case "RmpDecTmm", "RmpIncTmm":
			return "RmpIncDec_SF"
		case "W":
			return "W_SF"
		}
	case 132:
		switch name {
		case "W":
			return "DeptRef_SF"
		case "RmpDecTmm", "RmpIncTmm":
			return "RmpIncDec_SF"
		case "V":
			return "V_SF"
		}
	case 133:
		switch name {
		case "X":
			return "X_SF"
		case "Y":
			return "Y_SF"
		}
	case 134:
		switch name {
		case "Hz", "WRefStopHz", "WRefStrHz":
			return "Hz_SF"
		case "RmpDecTmm", "RmpIncTmm", "RmpRsUp":
			return "RmpIncDec_SF"
		case "W", "WRef":
			return "W_SF"
		}
	case 135, 136, 141, 142, 143, 144:
		switch name {
		case "Hz":
			return "Hz_SF"
		case "Tms":
			return "Tms_SF"
		}
	case 145:
		switch name {
		case "AGra", "ConnRmpDnRte", "ConnRmpUpRte", "EmgRmpDnRte", "EmgRmpUpRte", "NomRmpDnRte", "NomRmpUpRte":
			return "Rmp_SF"
		}
	case 703:
		switch name {
		case "ESHzHi", "ESHzLo":
			return "Hz_SF"
		case "ESVHi", "ESVLo":
			return "V_SF"
		}
	case 707:
		switch name {
		case "Tms":
			return "Tms_SF"
		case "V":
			return "V_SF"
		}
	case 708:
		switch name {
		case "MayTrip.V", "MomCess.V", "MustTrip.V":
			return "V_SF"
		}
	}
	return ""
}
