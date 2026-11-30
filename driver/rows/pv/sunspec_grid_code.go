package pv

import (
	"fmt"

	"github.com/Project-Helianthus/helianthus-modbusreg/sunspec"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/roweval"
)

var gridCodeFixedFields = map[uint16][]string{
	125: {"ModEna", "SigType", "Sig", "WinTms", "RvtTms", "RmpTms"},
	703: {"ES", "ESVHi", "ESVLo", "ESHzHi", "ESHzLo", "ESDlyTms", "ESRndTms", "ESRmpTms", "ESDlyRemTms"},
}

// SunSpecGridCodeRows returns the fixed pricing and enter-service register
// tables and the manual write encoders for their admitted occurrence.
func SunSpecGridCodeRows(registry sunspec.DecoderRegistry, snapshot sunspec.ChainSnapshot, ordinal uint32) (roweval.Table[SunSpecSelector], []sunspec.PointWrite, error) {
	var table roweval.Table[SunSpecSelector]
	occurrences := snapshot.Occurrences()
	if ordinal == 0 || uint64(ordinal) > uint64(len(occurrences)) {
		return table, nil, fmt.Errorf("grid-code occurrence is absent")
	}
	model, err := registry.DecodeOccurrence(occurrences[ordinal-1])
	if err != nil {
		return table, nil, err
	}
	key := model.Key()
	fields, ok := gridCodeFixedFields[key.ModelID]
	if !ok {
		return table, nil, fmt.Errorf("model %d is outside the fixed grid-code row batch", key.ModelID)
	}
	byName := make(map[string]string)
	for _, f := range model.Facts() {
		byName[f.PointName] = f.FieldID
	}
	points := make([]inverterPoint, 0, len(fields))
	for _, name := range fields {
		points = append(points, inverterPoint{native: byName[name]})
	}
	table, err = sunSpecFixedRows(registry, key, ordinal, points, "")
	if err != nil {
		return table, nil, err
	}
	writes, err := sunspec.PointWrites(registry, snapshot, ordinal)
	if err != nil {
		return roweval.Table[SunSpecSelector]{}, nil, err
	}
	return table, writes, nil
}
