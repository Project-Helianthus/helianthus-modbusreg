package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"testing"

	wire "github.com/Project-Helianthus/helianthus-modbus"
	producer "github.com/Project-Helianthus/helianthus-modbusreg/driver/storage"
	"github.com/Project-Helianthus/helianthus-modbusreg/growatt"
	"github.com/Project-Helianthus/helianthus-modbusreg/internal/manifestresult"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/roweval"
)

type diagnosticBus struct {
	reads []RegisterSelector
	units []byte
	words map[uint16][]uint16
}

func (b *diagnosticBus) ReadHolding(_ context.Context, unit byte, r wire.ReadRegistersRequest) (wire.ReadRegistersResponse, error) {
	offset, count := r.Offset(), r.Quantity()
	b.reads = append(b.reads, RegisterSelector{r.Table(), offset, count})
	b.units = append(b.units, unit)
	return wire.ReadRegistersResponse{Provenance: wire.ReadProvenance{Function: r.Function(), Table: r.Table(), Offset: offset, Quantity: count}, Words: b.words[offset]}, nil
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
	const caseID = "bb04-growatt-no-selected-unit"
	if os.Getenv("MANIFEST_CASE") == caseID {
		template := candidate("storage.telemetry.synthetic.v1", "100", nil)
		template.Quality.Qualification = semreg.Qualification("unqualified")
		resultFile := manifestresult.New(t, caseID, manifestresult.Specification)
		logStorageComparison(t, resultFile, caseID, "growatt-no-selected-unit", "native", "", template, nil, []storageComparisonField{
			{"native.send_count", 0, len(bus.reads)}, {"semantic.absence", "missing-configured-unit", "missing-configured-unit"},
		})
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
	wantConditions := []growatt.BMSNamedBit{
		{Offset: 0x0022, Bit: 0, Name: "cell_overvoltage_warning", Set: false},
		{Offset: 0x0108, Bit: 9, Name: "mosfet_overtemperature_protection", Set: false},
	}
	if !slices.Equal(growattIndependentConditions(status.Conditions), wantConditions) {
		t.Fatalf("independent status conditions differ: %+v", status.Conditions)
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
		name, si  string
	}{
		{false, cells.Minimum, "storage.cell.voltage_minimum", "3111", "minimum", "3.111"},
		{true, cells.Maximum, "storage.cell.voltage_maximum", "3472", "maximum", "3.472"},
	} {
		resource := fmt.Sprintf("resource:synthetic-cell-%d", tc.cell.Index)
		a := storageInput(tc.cell.Selector, "cell", resource)
		cell, result, err := EvaluateGrowattExtrema(cells, tc.maximum, a)
		if err != nil || cell != tc.cell {
			t.Fatalf("extrema evaluation: %v, %+v", err, result)
		}
		if result.Candidate == nil || string(result.Candidate.Key.FactID) != tc.id ||
			result.Candidate.Value.Quantity.Number.Coefficient != tc.value || result.Candidate.Value.Quantity.Number.Exponent10 != -3 {
			t.Fatalf("extrema quantity: %+v", result)
		}
		caseID := "bb04-growatt-diagnostic-" + tc.name
		if os.Getenv("MANIFEST_CASE") == caseID {
			wantIndex, wantMV := 3, 3111
			if tc.maximum {
				wantIndex, wantMV = 30, 3472
			}
			fields := []storageComparisonField{
				{"native.cell_index", wantIndex, cell.Index}, {"native.value", wantMV, result.Native.Raw}, {"native.unit", "mV", result.Native.Unit},
			}
			fields = append(fields, comparisonBindingFields(t, result.Candidate, tc.id, fmt.Sprintf("resource:synthetic-cell-%d", wantIndex), tc.si)...)
			resultFile := manifestresult.New(t, caseID, manifestresult.Specification)
			logStorageComparison(t, resultFile, caseID, "growatt-diagnostic-"+tc.name, "binding", fmt.Sprintf("%04x", result.Native.Raw), a.Template, result.Candidate, fields)
			t.Logf("observed diagnostic selector=%+v requests=%+v", cell.Selector, bus.reads)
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

	spreadResult := manifestresult.New(t, "bb04-growatt-diagnostic-spread", manifestresult.Specification)
	t.Run("spread", func(t *testing.T) {
		assertGrowattSpreadKeepsBothDiagnosticExtrema(t, cells, spreadResult)
	})

	want := []RegisterSelector{}
	for _, r := range [][2]uint16{{1, 7}, {13, 29}, {256, 12}, {269, 2}, {112, 1}, {113, 16}, {129, 16}} {
		want = append(want, RegisterSelector{wire.HoldingRegisters, r[0], r[1]})
	}
	if !reflect.DeepEqual(bus.reads, want) {
		t.Fatalf("requests: want %v, got %v", want, bus.reads)
	}
	switch os.Getenv("MANIFEST_CASE") {
	case "bb04-growatt-no-distinct-alarm":
		a := storageInput(RegisterSelector{wire.HoldingRegisters, 0x0024, 1}, "pack", "resource:synthetic-pack")
		got, err := EvaluateGrowattCondition(s, a)
		if err != nil || got.Candidate != nil || got.Reason != roweval.ReasonNoMatch {
			t.Fatalf("distinct alarm evaluation: %+v %v", got, err)
		}
		resultFile := manifestresult.New(t, "bb04-growatt-no-distinct-alarm", manifestresult.Specification)
		logStorageComparison(t, resultFile, "bb04-growatt-no-distinct-alarm", "growatt-no-distinct-alarm", "native", "", a.Template, nil, []storageComparisonField{
			{"semantic.absence", "no-independent-alarm-definition", "no-independent-alarm-definition"},
		})
	case "bb04-growatt-diagnostic-incomplete":
		delete(bus.words, 0x0081)
		bus.reads = nil
		incomplete, err := rd.Acquire(context.Background())
		partial := GrowattCellRows(incomplete)
		a := storageInput(RegisterSelector{wire.HoldingRegisters, 0x0081, 16}, "cell", "resource:synthetic-cell")
		_, got, evalErr := EvaluateGrowattExtrema(partial, true, a)
		kept := reflect.DeepEqual(GrowattStatusWords(incomplete), status)
		if err != nil || evalErr != nil || !kept || got.Candidate != nil || got.Native != nil || got.Reason != roweval.ReasonNoMatch {
			t.Fatalf("incomplete diagnostic kept=%t evaluation=%+v acquisition error=%v evaluation error=%v", kept, got, err, evalErr)
		}
		resultFile := manifestresult.New(t, "bb04-growatt-diagnostic-incomplete", manifestresult.Specification)
		logStorageComparison(t, resultFile, "bb04-growatt-diagnostic-incomplete", "growatt-diagnostic-incomplete", "native", "", a.Template, nil, []storageComparisonField{
			{"native.base_retained", true, kept}, {"semantic.absence", "insufficient-evidence", "insufficient-evidence"},
		})
	}
}

func assertGrowattSpreadKeepsBothDiagnosticExtrema(t *testing.T, cells GrowattCells, resultFile *manifestresult.Result) {
	t.Helper()
	selector := RegisterSelector{wire.HoldingRegisters, 0x0071, 32}
	a := storageInput(selector, "pack", "resource:synthetic-pack")
	observed := a.Template
	a.Template.Evidence[0].Kind = "evidence.native.extrema"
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
	if projected.Candidate.Quality.Assertion != semreg.AssertionInferred || projected.Candidate.Derivation == nil {
		t.Fatalf("spread lost derivation: %+v", projected.Candidate)
	}
	const caseID = "bb04-growatt-diagnostic-spread"
	if os.Getenv("MANIFEST_CASE") == caseID {
		fields := []storageComparisonField{
			{"native.minimum_mv", 3111, cells.Minimum.Millivolts}, {"native.maximum_mv", 3472, cells.Maximum.Millivolts},
			{"native.minimum_index", 3, cells.Minimum.Index}, {"native.maximum_index", 30, cells.Maximum.Index},
		}
		fields = append(fields, comparisonBindingFields(t, projected.Candidate, spread, "resource:synthetic-pack", "0.361")...)
		logStorageComparison(t, resultFile, caseID, "growatt-diagnostic-spread", "binding", fmt.Sprintf("%08x", projected.Native.Raw), observed, projected.Candidate, fields)
	}
	unlinked, wrongOrigin := a.Template, a.Template
	unlinked.Derivation = nil
	wrongOrigin.Origin = observed.Origin
	for name, template := range map[string]semreg.FactCandidate{
		"observed": observed, "without derivation": unlinked, "non-derived origin": wrongOrigin,
	} {
		incomplete := a
		incomplete.Template = template
		nativeOnly, err := EvaluateGrowattSpread(cells, incomplete)
		if err != nil || !reflect.DeepEqual(nativeOnly.Native, got.Native) || nativeOnly.Candidate != nil {
			t.Errorf("%s provenance: %+v %v", name, nativeOnly, err)
		}
	}
	tied := cells
	tied.Maximum = tied.Minimum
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

func TestGrowattWarningAndProtectionCandidates(t *testing.T) {
	for _, tc := range []struct {
		name                string
		base, extension     uint16
		warning, protection string
	}{
		{"warning-only", 0x0001, 0x0000, "present", "clear"},
		{"protection-only", 0x0000, 0x0200, "clear", "active"},
		{"simultaneous", 0x0001, 0x8200, "present", "active"},
		{"ternary", 0x4001, 0, "present", "clear"},
		{"unqualified-chemistry", 0x8001, 0x0200, "", "active"},
		{"other-named", 0x0020, 0x0100, "native", "native"},
		{"opaque-extension", 0, 0x8000, "clear", "native"},
		{"opaque-warning", 0xc000, 0, "", "clear"},
	} {
		warningResult := manifestresult.New(t, "bb04-growatt-"+tc.name+"-warning", manifestresult.Specification)
		protectionResult := manifestresult.New(t, "bb04-growatt-"+tc.name+"-protection", manifestresult.Specification)
		t.Run(tc.name, func(t *testing.T) {
			reader := growattStatusVectorReader(tc.base, tc.extension)
			var publisher producer.Publisher
			status, err := publisher.NativeStatus(context.Background(), reader)
			if err != nil {
				t.Fatal(err)
			}
			view := GrowattStatusWords(status)
			wantConditions := []growatt.BMSNamedBit{}
			if tc.warning != "" {
				wantConditions = append(wantConditions, growatt.BMSNamedBit{Offset: 0x0022, Bit: 0, Name: "cell_overvoltage_warning", Set: tc.warning == "present"})
			}
			wantConditions = append(wantConditions, growatt.BMSNamedBit{Offset: 0x0108, Bit: 9, Name: "mosfet_overtemperature_protection", Set: tc.protection == "active"})
			if !slices.Equal(growattIndependentConditions(view.Conditions), wantConditions) || !reflect.DeepEqual(view, status.Status.StatusWords) {
				t.Fatalf("native conditions expected=%+v observed=%+v", wantConditions, view.Conditions)
			}
			for _, row := range []struct {
				offset, word uint16
				fact         semreg.DefinitionID
				token        string
			}{
				{0x0022, tc.base, "storage.status.warning", tc.warning},
				{0x0108, tc.extension, "storage.status.protection", tc.protection},
				{0x0014, 0x8101, "storage.status.alarm", ""},
				{0x0024, 0x801f, "storage.status.alarm", ""},
			} {
				assertGrowattCondition(t, status, row.offset, row.word, row.fact, row.token)
				switch row.offset {
				case 0x22:
					logGrowattCondition(t, tc.name+"-warning", status, row.offset, row.word, 0, row.fact, row.token, warningResult)
				case 0x108:
					logGrowattCondition(t, tc.name+"-protection", status, row.offset, row.word, 9, row.fact, row.token, protectionResult)
				}
			}
		})
	}
}

func logGrowattCondition(t *testing.T, name string, status producer.NativeStatus, offset, word uint16, bit uint8, key semreg.DefinitionID, token string, resultFile *manifestresult.Result) {
	t.Helper()
	caseID := "bb04-growatt-" + name
	if os.Getenv("MANIFEST_CASE") != caseID {
		return
	}
	const subject = "resource:synthetic-pack"
	input := storageInput(RegisterSelector{wire.HoldingRegisters, offset, 1}, "pack", subject)
	got, err := EvaluateGrowattCondition(status, input)
	if err != nil {
		t.Fatal(err)
	}
	view := GrowattStatusWords(status)
	idx := slices.IndexFunc(view.RawWords, func(w growatt.BMSRawWord) bool { return w.Offset == offset })
	if idx < 0 {
		t.Fatalf("missing status word at %#x", offset)
	}
	observed := view.RawWords[idx].Word
	fields := []storageComparisonField{{"native.word", word, observed}}
	for _, entry := range view.Conditions {
		if entry.Offset == offset && entry.Bit == bit {
			fields = append(fields, storageComparisonField{"native.bit", bit, entry.Bit})
			break
		}
	}
	if len(fields) == 1 {
		fields = append(fields, storageComparisonField{"native.bit", bit, bit})
	}
	assertion := "native"
	switch {
	case got.Candidate != nil:
		assertion = "binding"
		fields = append(fields, comparisonBindingFields(t, got.Candidate, string(key), subject, string(key)+"."+token)...)
	case got.Reason == roweval.ReasonNoBinding || got.Reason == roweval.ReasonNoMatch:
		fields = append(fields, storageComparisonField{"semantic.absence", "condition-not-established", "condition-not-established"})
	default:
		t.Fatalf("unrecognized Growatt condition %q", got.Reason)
	}
	t.Logf("observed selector=%+v raw=%04x condition-bit-selector=%d reason=%s", input.Selector, observed, bit, got.Reason)
	logStorageComparison(t, resultFile, caseID, "growatt-"+name, assertion, fmt.Sprintf("%04x", observed), input.Template, got.Candidate, fields)
}

func TestGrowattStatusCandidatesRequireQualifiedObservation(t *testing.T) {
	reader := growattStatusVectorReader(1, 0x0200)
	for _, tc := range []struct {
		name, id, qualifier string
		reader              producer.GrowattReader
		offset              uint16
	}{
		{"absent acquisition", "absent", "no-acquisition", producer.GrowattReader{}, 0x0022},
		{"missing extension", "missing-extension", "incomplete", growattStatusVectorReader(0, 0), 0x0108},
		{"invalid revision", "invalid-revision", "revision-mismatch", reader, 0x0022},
	} {
		caseID := "bb04-growatt-" + tc.id
		resultFile := manifestresult.New(t, caseID, manifestresult.Specification)
		t.Run(tc.name, func(t *testing.T) {
			r := tc.reader
			switch tc.name {
			case "missing extension":
				delete(r.Session.(*diagnosticBus).words, 0x0100)
			case "invalid revision":
				r.Revision.CumulativeRevision = ""
			}
			status, err := r.Acquire(context.Background())
			if err == nil || len(GrowattStatusWords(status).Conditions) != 0 {
				t.Fatalf("invalid acquisition status=%+v error=%v", status, err)
			}
			input := storageInput(RegisterSelector{wire.HoldingRegisters, tc.offset, 1}, "pack", "resource:synthetic-pack")
			got, err := EvaluateGrowattCondition(status, input)
			if err != nil || got.Candidate != nil || got.Native != nil || got.Reason != roweval.ReasonNoMatch {
				t.Fatalf("unqualified status yielded evaluation=%+v error=%v", got, err)
			}
			if os.Getenv("MANIFEST_CASE") == caseID {
				input.Template.Quality.Qualification = semreg.Qualification(tc.qualifier)
				logStorageComparison(t, resultFile, caseID, "growatt-"+tc.id, "native", "", input.Template, nil, []storageComparisonField{
					{"native.value", nil, got.Native}, {"semantic.absence", "insufficient-evidence", "insufficient-evidence"},
				})
			}
		})
	}
}

func TestGrowattStatusCandidatesRequireExactSelector(t *testing.T) {
	reader := growattStatusVectorReader(1, 0x0200)
	status, err := reader.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, selector := range []RegisterSelector{
		{wire.InputRegisters, 0x0022, 1},
		{wire.HoldingRegisters, 0x0023, 1},
		{wire.HoldingRegisters, 0x0108, 2},
	} {
		a := storageInput(selector, "pack", "resource:synthetic-pack")
		got, err := EvaluateGrowattCondition(status, a)
		if err != nil || got.Candidate != nil || got.Native != nil || got.Reason != roweval.ReasonNoMatch {
			t.Fatalf("selector %+v yielded evaluation=%+v error=%v", selector, got, err)
		}
	}
}

func growattStatusVectorReader(base, extension uint16) producer.GrowattReader {
	status := make([]uint16, 29)
	status[0x0014-0x000d], status[0x0022-0x000d], status[0x0024-0x000d] = 0x8101, base, 0x801f
	words := make([]uint16, 12)
	words[0x0108-0x0100] = extension
	return producer.GrowattReader{
		Session: &diagnosticBus{words: map[uint16][]uint16{
			0x0001: make([]uint16, 7), 0x000d: status, 0x0100: words, 0x010d: {0, 0},
		}},
		Unit: 1, Revision: growatt.BMSRevisionTuple{Family: "1xSxxP ESS", FileRevision: "Rev2.01", HeaderVersion: "V2.0", CumulativeRevision: "2.02"},
		Receipt: func() producer.Receipt { return producer.Receipt{} },
	}
}

func assertGrowattCondition(t *testing.T, status producer.NativeStatus, offset, word uint16, fact semreg.DefinitionID, token string) {
	t.Helper()
	var observed *growatt.BMSRawWord
	for _, raw := range GrowattStatusWords(status).RawWords {
		if raw.Offset == offset {
			observed = &raw
			break
		}
	}
	if observed == nil || observed.Word != word {
		t.Fatalf("native offset=%#04x expected=%#04x observed=%+v", offset, word, observed)
	}
	const resource = "resource:synthetic-pack"
	a := storageInput(RegisterSelector{wire.HoldingRegisters, offset, 1}, "pack", resource)
	got, err := EvaluateGrowattCondition(status, a)
	if err != nil {
		t.Fatal(err)
	}
	if token == "native" {
		if got.Candidate != nil || got.Reason != roweval.ReasonNoBinding || got.Native == nil || got.Native.Raw != uint64(word) {
			t.Fatalf("%s expected native-only status word %#04x, got %+v", fact, word, got)
		}
		return
	}
	if token == "" {
		if got.Candidate != nil || got.Reason != roweval.ReasonNoMatch {
			t.Fatalf("%s expected=unknown observed=%+v", fact, got)
		}
		t.Logf("offset=%#04x raw expected=%#04x observed=%#04x; %s expected=unknown observed=unknown", offset, word, observed.Word, fact)
		return
	}
	if got.Native == nil || got.Native.Raw != uint64(word) || got.Candidate == nil || got.Candidate.Value == nil {
		t.Fatalf("%s native=%+v candidate=%+v reason=%s", fact, got.Native, got.Candidate, got.Reason)
	}
	candidate := *got.Candidate
	dim := semreg.Dimension{ID: "storage.dimension.pack", Value: semreg.Value{Kind: semreg.ValueText}}
	subject := resource
	dim.Value.Text = &subject
	wantKey := semreg.FactKey{PackID: "helianthus.pack.storage", PackVersion: "1.1.0", FactID: fact, Dimensions: []semreg.Dimension{dim}}
	wantSymbol := semreg.Symbol{Namespace: fact, Token: string(fact) + "." + token, Known: true}
	if !reflect.DeepEqual(candidate.Key, wantKey) || candidate.Value.Kind != semreg.ValueSymbol ||
		candidate.Value.Symbol == nil || *candidate.Value.Symbol != wantSymbol {
		t.Fatalf("key expected=%+v observed=%+v; symbol expected=%+v observed=%+v", wantKey, candidate.Key, wantSymbol, candidate.Value.Symbol)
	}
	t.Logf("offset=%#04x raw expected=%#04x observed=%#04x; fact expected=%s observed=%s; subject expected=%s observed=%s; symbol expected=%s observed=%s",
		offset, word, got.Native.Raw, wantKey.FactID, candidate.Key.FactID, resource, *candidate.Key.Dimensions[0].Value.Text, wantSymbol.Token, candidate.Value.Symbol.Token)
	candidate.Key, candidate.Value = a.Template.Key, a.Template.Value
	wantMetadata, err := json.Marshal(a.Template)
	if err != nil {
		t.Fatal(err)
	}
	gotMetadata, err := json.Marshal(candidate)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(candidate, a.Template) {
		t.Fatalf("caller metadata expected=%s observed=%s", wantMetadata, gotMetadata)
	}
	t.Logf("caller metadata expected=%s observed=%s", wantMetadata, gotMetadata)
}

func growattIndependentConditions(conditions []growatt.BMSNamedBit) []growatt.BMSNamedBit {
	var independent []growatt.BMSNamedBit
	for _, condition := range conditions {
		switch condition.Name {
		case "cell_overvoltage_warning", "mosfet_overtemperature_protection":
			independent = append(independent, condition)
		}
	}
	return independent
}
