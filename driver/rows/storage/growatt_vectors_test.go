package storage

import (
	"context"
	"reflect"
	"testing"

	wire "github.com/Project-Helianthus/helianthus-modbus"
	producer "github.com/Project-Helianthus/helianthus-modbusreg/driver/storage"
	"github.com/Project-Helianthus/helianthus-modbusreg/growatt"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/roweval"
)

type diagnosticBus struct {
	reads []RegisterSelector
	words map[uint16][]uint16
}

func (b *diagnosticBus) ReadHolding(_ context.Context, _ byte, r wire.ReadRegistersRequest) (wire.ReadRegistersResponse, error) {
	offset, count := r.Offset(), r.Quantity()
	b.reads = append(b.reads, RegisterSelector{wire.HoldingRegisters, offset, count})
	return wire.ReadRegistersResponse{Provenance: wire.ReadProvenance{Function: wire.FunctionReadHoldingRegisters, Table: wire.HoldingRegisters, Offset: offset, Quantity: count}, Words: b.words[offset]}, nil
}

func TestGrowattUsesAcquiredDiagnosticSlicesAndRawStatus(t *testing.T) {
	base := []uint16{0x0204, 0x0301, 0, 0, 0, 0x80, 2, 0, 75, 5200, 0xff9c, 25, 0, 3200, 5000, 0, 0, 110, 0x0300, 0, 0, 0, 0, 0, 0, 0, 0, 0, 32}
	one, two := make([]uint16, 16), make([]uint16, 16)
	one[2], two[13] = 3111, 3472
	bus := &diagnosticBus{words: map[uint16][]uint16{
		0x0001: {0x0102, 0x0304, 0, 0, 0, 0, 0}, 0x000d: base,
		0x0100: {100, 123, 3300, 0, 512, 5, 6, 0, 0, 0x8001, 0, 0}, 0x010d: {0, 0},
		0x0070: {2}, 0x0071: one, 0x0081: two,
	}}
	rd := producer.GrowattReader{Session: bus, Unit: 1, Revision: growatt.BMSRevisionTuple{Family: "1xSxxP ESS", FileRevision: "Rev2.01", HeaderVersion: "V2.0", CumulativeRevision: "2.02"}, Receipt: func() producer.Receipt { return producer.Receipt{} }}
	s, err := rd.Acquire(context.Background())
	if err != nil || s.Diagnostic == nil {
		t.Fatalf("acquisition: %v %+v", err, s)
	}
	status := GrowattStatusWords(s)
	if len(status.Conditions) != 0 || status.RawWords[5].Word != 0x80 {
		t.Fatalf("opaque status lost: %+v", status)
	}
	cells := GrowattCellRows(s)
	if cells.Minimum.Index != 3 || cells.Maximum.Index != 30 || cells.SpreadMillivolts != 361 ||
		!cells.Diagnostic.NativeBalanceStates[0] || !cells.Diagnostic.NativeBalanceStates[15] {
		t.Fatalf("diagnostic: %+v", cells)
	}
	for _, tc := range []struct {
		maximum   bool
		cell      GrowattCell
		id, value string
	}{
		{false, cells.Minimum, "storage.cell.voltage_minimum", "3111"}, {true, cells.Maximum, "storage.cell.voltage_maximum", "3472"},
	} {
		a := storageInput(tc.cell.Selector, "cell", "resource:synthetic-cell")
		cell, result, err := EvaluateGrowattExtrema(cells, tc.maximum, a)
		if err != nil || cell != tc.cell {
			t.Fatalf("extrema evaluation: %v, %+v", err, result)
		}
		if result.Candidate == nil || string(result.Candidate.Key.FactID) != tc.id ||
			result.Candidate.Value.Quantity.Number.Coefficient != tc.value || result.Candidate.Value.Quantity.Number.Exponent10 != -3 {
			t.Fatalf("extrema quantity: %+v", result)
		}
	}
	original := cells.Minimum.Selector
	for _, rejected := range []RegisterSelector{
		{wire.InputRegisters, original.Offset, original.Count},
		{wire.HoldingRegisters, original.Offset + 1, original.Count},
		{wire.HoldingRegisters, original.Offset, original.Count + 1},
	} {
		_, result, err := EvaluateGrowattExtrema(cells, false, storageInput(rejected, "cell", "resource:synthetic-cell"))
		if err != nil || result.Reason != roweval.ReasonNoMatch {
			t.Fatalf("diagnostic selector %+v matched: %+v %v", rejected, result, err)
		}
	}
	if absent := GrowattCellRows(producer.NativeStatus{}); absent.Diagnostic != nil || absent.Minimum.Index != 0 || absent.Maximum.Index != 0 {
		t.Fatalf("absent diagnostic yielded an extrema row: %+v", absent)
	}

	want := []RegisterSelector{}
	for _, r := range [][2]uint16{{1, 7}, {13, 29}, {256, 12}, {269, 2}, {112, 1}, {113, 16}, {129, 16}} {
		want = append(want, RegisterSelector{wire.HoldingRegisters, r[0], r[1]})
	}
	if !reflect.DeepEqual(bus.reads, want) {
		t.Fatalf("requests: want %v, got %v", want, bus.reads)
	}
}
