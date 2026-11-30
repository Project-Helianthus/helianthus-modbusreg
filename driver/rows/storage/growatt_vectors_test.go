package storage

import (
	"context"
	"errors"
	"reflect"
	"testing"

	wire "github.com/Project-Helianthus/helianthus-modbus"
	producer "github.com/Project-Helianthus/helianthus-modbusreg/driver/storage"
	"github.com/Project-Helianthus/helianthus-modbusreg/growatt"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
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

func TestGrowattReaderWithoutConfiguredUnitDoesNotRead(t *testing.T) {
	bus := &diagnosticBus{}
	reader := producer.GrowattReader{
		Session: bus,
		Receipt: func() producer.Receipt { return producer.Receipt{} },
	}
	status, err := reader.Acquire(context.Background())
	if !errors.Is(err, producer.ErrNativeReaderInvalid) || status.Diagnostic != nil || len(bus.reads) != 0 {
		t.Fatalf("unconfigured reader returned diagnostic %v, error %v, requests %v", status.Diagnostic, err, bus.reads)
	}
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
	if len(status.Conditions) != 0 {
		t.Fatalf("undefined status bits became named conditions: %+v", status.Conditions)
	}
	if !reflect.DeepEqual(status, s.Status.StatusWords) {
		t.Fatalf("row changed the producer's status words: got %+v, want %+v", status, s.Status.StatusWords)
	}
	if len(status.RawWords) < len(base) {
		t.Fatalf("retained %d raw words, want at least the %d base words", len(status.RawWords), len(base))
	}
	for index, word := range base {
		offset := 0x000d + uint16(index)
		if got := status.RawWords[index]; got.Offset != offset || got.Word != word {
			t.Fatalf("raw base word at %#04x: got %+v, want %#04x", offset, got, word)
		}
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

	t.Run("spread", func(t *testing.T) {
		assertGrowattSpreadKeepsBothDiagnosticExtrema(t, cells)
	})

	want := []RegisterSelector{}
	for _, r := range [][2]uint16{{1, 7}, {13, 29}, {256, 12}, {269, 2}, {112, 1}, {113, 16}, {129, 16}} {
		want = append(want, RegisterSelector{wire.HoldingRegisters, r[0], r[1]})
	}
	if !reflect.DeepEqual(bus.reads, want) {
		t.Fatalf("requests: want %v, got %v", want, bus.reads)
	}
}

func assertGrowattSpreadKeepsBothDiagnosticExtrema(t *testing.T, cells GrowattCells) {
	t.Helper()
	selector := RegisterSelector{wire.HoldingRegisters, 0x0071, 32}
	a := storageInput(selector, "pack", "resource:synthetic-pack")
	setDerivedTemplate(&a.Template)
	got, err := EvaluateGrowattSpread(cells, a)
	if err != nil || got.Native == nil || got.Native.Raw != uint64(3111)<<16|3472 || got.Native.Unit != "mV" ||
		got.Native.Value == nil || got.Native.Value.Quantity == nil ||
		got.Native.Value.Quantity.Number.Coefficient != "361" || got.Native.Value.Quantity.Number.Exponent10 != 0 || got.Candidate != nil {
		t.Fatalf("diagnostic spread: %+v %v", got, err)
	}
	// Exercise the ticket's pack field with an explicit catalog operand.
	const spread = "storage.cell.voltage_spread"
	ref := semreg.DefinitionRef{Pack: a.Roles.Catalog[0].Pack, ID: spread, Version: "1.1.0"}
	a.Roles.Catalog[0].Fields = append(a.Roles.Catalog[0].Fields, ref)
	projected, err := EvaluateGrowattSpread(cells, a)
	if err != nil || !reflect.DeepEqual(projected.Native, got.Native) {
		t.Fatalf("spread binding changed native evidence: %+v %v", projected, err)
	}
	assertStorageQuantity(t, projected.Candidate, spread, "storage.dimension.pack", "resource:synthetic-pack", "unit.volt", "361", -3)
	tied := cells
	tied.Maximum = tied.Minimum
	tied.SpreadMillivolts = 0
	got, err = EvaluateGrowattSpread(tied, a)
	if err != nil || got.Native == nil || got.Native.Value == nil || got.Native.Value.Quantity == nil ||
		got.Native.Value.Quantity.Number.Coefficient != "0" {
		t.Fatalf("equal cells: %+v %v", got, err)
	}
	assertStorageQuantity(t, got.Candidate, spread, "storage.dimension.pack", "resource:synthetic-pack", "unit.volt", "0", 0)
	for _, missing := range []GrowattCells{{Minimum: cells.Minimum}, {Maximum: cells.Maximum}} {
		got, err := EvaluateGrowattSpread(missing, a)
		if err != nil || got.Native != nil || got.Reason != roweval.ReasonNoMatch {
			t.Fatalf("incomplete diagnostic: %+v %v", got, err)
		}
	}
	a.Selector.Count--
	got, err = EvaluateGrowattSpread(cells, a)
	if err != nil || got.Reason != roweval.ReasonNoMatch {
		t.Fatalf("wrong diagnostic selector: %+v %v", got, err)
	}
}
