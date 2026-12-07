package storage

import (
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	wire "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-modbusreg/internal/manifestresult"
	"github.com/Project-Helianthus/helianthus-modbusreg/sunspec"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/roweval"
)

type sunSpecComparison struct {
	Name, Chain, Point, Role, Subject string
	Selector                          [5]uint16
	Index, String, Cell               uint16
	PointType                         sunspec.PointType
	ScaleFactor                       int16
	Words                             []string
	Native, Unit, Absence             string
	Binding                           *struct {
		Key, Subject, Value, Dimension, Unit string
	}
}

func TestSunSpecStorageNativeAndBindingComparison(t *testing.T) {
	raw, err := os.ReadFile("testdata/sunspec_comparison.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixtures struct {
		Chains map[string]string
		Cases  []sunSpecComparison
	}
	if err := json.Unmarshal(raw, &fixtures); err != nil {
		t.Fatal(err)
	}
	requested := os.Getenv("MANIFEST_CASE")
	matched := false
	for _, tc := range fixtures.Cases {
		caseID := "bb04-sunspec-" + tc.Name
		if requested != "" && requested != caseID {
			continue
		}
		matched = true
		resultFile := manifestresult.New(t, caseID, manifestresult.Specification)
		t.Run(tc.Name, func(t *testing.T) {
			selector := tc.Selector
			at := SunSpecSelector{wire.FunctionCode(selector[0]), selector[1], uint32(selector[2]), selector[3], selector[4]}
			input := storageInput(at, tc.Role, tc.Subject)
			model := comparisonStorageModel(t, fixtures.Chains[tc.Chain], at)
			point, result, err := EvaluateSunSpec(model, input)
			reason := result.Reason
			if err != nil {
				var inputErr *roweval.InputError
				if tc.Absence != "cell-subject-unresolved" || !errors.As(err, &inputErr) || inputErr.Kind != roweval.InputUnresolvedRole {
					t.Fatal(err)
				}
				reason = roweval.Reason(inputErr.Kind)
			}
			if result.Native == nil || result.Native.Value == nil || result.Native.Value.Quantity == nil {
				t.Fatalf("native evaluation=%+v err=%v", result, err)
			}
			if point.Selector != at || point.Point.PointName != tc.Point ||
				point.Index != tc.Index || point.StringIndex != tc.String || point.CellIndex != tc.Cell {
				t.Fatalf("selected point %+v, want selector %+v point %s indexes %d/%d/%d", point, at, tc.Point, tc.Index, tc.String, tc.Cell)
			}
			var words []string
			for _, word := range point.Point.Value.RawWords() {
				words = append(words, fmt.Sprintf("%04x", word))
			}
			value := comparisonDecimal(t, result.Native.Value.Quantity.Number)
			unit := result.Native.Unit
			if unit == "" {
				unit = "none"
			}
			if !reflect.DeepEqual(words, tc.Words) || value != tc.Native || unit != tc.Unit ||
				!reflect.DeepEqual(result.Native.Evidence, input.Template.Evidence) {
				t.Fatalf("native words=%v value=%s unit=%s evidence=%v, want %v %s %s", words, value, unit, result.Native.Evidence, tc.Words, tc.Native, tc.Unit)
			}
			if tc.PointType != "" {
				assertSunSpecPercentCoordinates(t, model, input, point, result.Native, tc)
			}
			fields := []storageComparisonField{
				{"native.raw_words", tc.Words, words},
				{"native.value", tc.Native, value},
				{"native.unit", tc.Unit, unit},
			}
			assertion := "native"
			if tc.Binding != nil {
				assertion = "binding"
				fact := result.Candidate
				want := tc.Binding
				if fact == nil || fact.Value == nil || fact.Value.Quantity == nil || len(fact.Key.Dimensions) != 1 || fact.Key.Dimensions[0].Value.Text == nil {
					t.Fatalf("missing quantity binding: %+v", result)
				}
				dim := fact.Key.Dimensions[0]
				got := comparisonDecimal(t, fact.Value.Quantity.Number)
				if string(dim.ID) != want.Dimension || string(fact.Value.Quantity.Unit) != want.Unit ||
					string(fact.Key.FactID) != want.Key || *dim.Value.Text != want.Subject || got != want.Value {
					t.Fatalf("binding key=%+v unit=%s value=%s, want %+v", fact.Key, fact.Value.Quantity.Unit, got, *want)
				}
				fields = append(fields,
					storageComparisonField{"binding.key", want.Key, fact.Key.FactID},
					storageComparisonField{"binding.subject", want.Subject, *dim.Value.Text},
					storageComparisonField{"binding.value", want.Value, got})
			} else {
				absence := comparisonSunSpecAbsence(point, reason)
				if result.Candidate != nil || absence != tc.Absence {
					t.Fatalf("absence=%q evaluation=%+v, want %q", absence, result, tc.Absence)
				}
				fields = append(fields, storageComparisonField{"semantic.absence", tc.Absence, absence})
			}
			if requested != "" {
				logStorageComparison(t, resultFile, caseID, "sunspec-"+tc.Name, assertion, strings.Join(words, ""), input.Template, result.Candidate, fields)
				t.Logf("observed selector=%+v point=%s index=%d string=%d cell=%d native-source=%s provenance=%s",
					point.Selector, point.Point.PointName, point.Index, point.StringIndex, point.CellIndex, *input.Template.Origin.SourceID, result.Native.Evidence[0].Kind)
			}
		})
	}
	if !matched {
		t.Fatalf("unknown SunSpec storage comparison case %q", requested)
	}
}

func assertSunSpecPercentCoordinates(t *testing.T, model sunspec.DecodedModel, input roweval.Acquired[SunSpecSelector], point SunSpecPoint, native *roweval.Native, tc sunSpecComparison) {
	t.Helper()
	fact := point.Point
	scaled, ok := fact.Value.Decimal()
	if !ok || scaled.Exponent != tc.ScaleFactor || fact.Value.PointType() != tc.PointType ||
		fact.Unit != tc.Unit || point.Role != tc.Role || fact.RepeatIndex != tc.Index || fact.Repeated != (tc.Index != 0) {
		t.Fatalf("native point metadata: role=%s fact=%+v scale=%+v, want role=%s repeat=%d type=%s unit=%s scale=%d",
			point.Role, fact, scaled, tc.Role, tc.Index, tc.PointType, tc.Unit, tc.ScaleFactor)
	}
	if native.RowID != tc.Point || string(native.Value.Quantity.Unit) != tc.Unit ||
		fmt.Sprintf("%04x", native.Raw) != tc.Words[0] {
		t.Fatalf("native row=%+v quantity=%+v, want %s %s raw=%s", native, native.Value.Quantity, tc.Point, tc.Unit, tc.Words[0])
	}
	for _, mutation := range []struct {
		field string
		apply func(*SunSpecSelector)
	}{
		{"function", func(s *SunSpecSelector) { s.Function = wire.FunctionReadInputRegisters }},
		{"model", func(s *SunSpecSelector) { s.ModelID++ }},
		{"occurrence", func(s *SunSpecSelector) { s.Occurrence++ }},
		{"word-offset", func(s *SunSpecSelector) { s.WordOffset = 0 }},
		{"word-count", func(s *SunSpecSelector) { s.WordCount++ }},
	} {
		changed := input
		mutation.apply(&changed.Selector)
		_, rejected, err := EvaluateSunSpec(model, changed)
		if err != nil || rejected.Reason != roweval.ReasonNoMatch || rejected.Native != nil || rejected.Candidate != nil {
			t.Errorf("%s mutation matched: selector=%+v result=%+v err=%v", mutation.field, changed.Selector, rejected, err)
		}
	}
	if tc.Binding != nil {
		const otherPack = "resource:synthetic-other-pack"
		changed := storageInput(input.Selector, tc.Role, otherPack)
		_, rebound, err := EvaluateSunSpec(model, changed)
		if err != nil || !reflect.DeepEqual(rebound.Native, native) {
			t.Fatalf("pack coordinate mutation changed native result: %+v %v", rebound, err)
		}
		candidate := rebound.Candidate
		if candidate == nil || len(candidate.Key.Dimensions) != 1 {
			t.Fatalf("pack coordinate mutation did not rebind: %+v", candidate)
		}
		dimension := candidate.Key.Dimensions[0]
		if string(dimension.ID) != tc.Binding.Dimension || dimension.Value.Text == nil || *dimension.Value.Text != otherPack {
			t.Fatalf("pack coordinate mutation did not rebind: %+v", dimension)
		}
	}
	t.Logf("native metadata row=%s role=%s repeat=%d type=%s scale=%d unit=%s raw=%04x source=%s provenance=%s",
		native.RowID, point.Role, fact.RepeatIndex, fact.Value.PointType(), scaled.Exponent, native.Unit, native.Raw,
		*input.Template.Origin.SourceID, native.Evidence[0].Kind)
}

func comparisonStorageModel(t *testing.T, encoded string, at SunSpecSelector) sunspec.DecodedModel {
	t.Helper()
	raw, err := hex.DecodeString(encoded)
	if err != nil || len(raw)%2 != 0 {
		t.Fatalf("invalid replay chain: %v", err)
	}
	var words []uint16
	for off := 0; off < len(raw); off += 2 {
		words = append(words, binary.BigEndian.Uint16(raw[off:off+2]))
	}
	if len(words) < 4 || !slices.Equal(words[:2], []uint16{0x5375, 0x6e53}) ||
		!slices.Equal(words[len(words)-2:], []uint16{0xffff, 0}) {
		t.Fatal("invalid replay chain header or terminator")
	}
	var blocks [][]uint16
	var keys []sunspec.DecoderKey
	for rest := words[2 : len(words)-2]; len(rest) != 0; {
		if len(rest) < 2 || int(rest[1])+2 > len(rest) {
			t.Fatal("invalid replay model length")
		}
		size := int(rest[1]) + 2
		blocks = append(blocks, rest[:size])
		keys = append(keys, sunspec.DecoderKey{ModelID: rest[0], ModelLength: rest[1], SchemaRevision: sunspec.ModelsRevisionV2})
		rest = rest[size:]
	}
	registry, err := sunspec.NewStandardSunSpecDecoderRegistry(sunspec.ModelsRevisionV2)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := registry.DecodeChain(chain(t, sunspec.ModelsRevisionV2, keys, blocks...))
	if err != nil {
		t.Fatal(err)
	}
	for _, model := range decoded.Models() {
		if model.Ordinal() == at.Occurrence && model.Key().ModelID == at.ModelID {
			return model
		}
	}
	t.Fatalf("model %d occurrence %d missing", at.ModelID, at.Occurrence)
	return sunspec.DecodedModel{}
}

func comparisonSunSpecAbsence(point SunSpecPoint, reason roweval.Reason) string {
	switch {
	case reason == roweval.ReasonNoBinding && point.Selector.ModelID == 713 && point.Point.PointName == "Sta":
		return "charge-state-interpretation-unresolved"
	case point.CellIndex == 0 && (reason == roweval.ReasonUnresolvedRole ||
		(reason == roweval.ReasonNoBinding && point.Point.PointName == "ModCellVMin")):
		return "cell-subject-unresolved"
	case reason == roweval.ReasonNoBinding:
		return "native-only"
	default:
		return string(reason)
	}
}

func comparisonDecimal(t *testing.T, decimal semreg.Decimal) string {
	t.Helper()
	number, ok := new(big.Rat).SetString(fmt.Sprintf("%se%d", decimal.Coefficient, decimal.Exponent10))
	if !ok {
		t.Fatalf("invalid decimal %+v", decimal)
	}
	places := max(0, -int(decimal.Exponent10))
	text := number.FloatString(places)
	if places != 0 {
		text = strings.TrimRight(strings.TrimRight(text, "0"), ".")
	}
	return text
}

type storageComparisonField struct {
	name           string
	want, observed any
}

func logStorageComparison(t *testing.T, resultFile *manifestresult.Result, caseID, row, assertion, raw string, template semreg.FactCandidate, candidate *semreg.FactCandidate, fields []storageComparisonField) {
	t.Helper()
	if os.Getenv("MANIFEST_ROW") != row || os.Getenv("MANIFEST_ASSERTION") != assertion {
		t.Fatalf("unexpected comparison identity for %s", caseID)
	}
	t.Logf("MANIFEST_RESULT case=%s row=%s assertion=%s", caseID, row, assertion)
	t.Logf("MANIFEST_INPUT raw=%s qualifiers=%s clock=%s state=%s", raw, template.Quality.Qualification, template.Times.ReceivedAt.ClockID, template.Quality.Assertion)
	if candidate != nil {
		quality := string(candidate.Quality.Validity)
		var source semreg.SourceID
		if candidate.Origin.SourceID != nil {
			source = *candidate.Origin.SourceID
		} else if candidate.Quality.Assertion == semreg.AssertionInferred && candidate.Derivation != nil {
			quality = string(candidate.Quality.Assertion)
			for _, input := range candidate.Derivation.Inputs {
				for _, path := range input.SourcePaths {
					if source != "" && source != path.SourceID {
						t.Fatalf("comparison candidate has multiple lineage sources: %+v", candidate.Derivation)
					}
					source = path.SourceID
				}
			}
		}
		if source == "" || len(candidate.Evidence) == 0 {
			t.Fatalf("missing candidate provenance: %+v", candidate)
		}
		resultFile.Logf(t, "MANIFEST_META origin=%s quality=%s source=%s timing=%s:%s provenance=%s",
			candidate.Origin.OriginID, quality, source,
			candidate.Times.EvaluateMonotonic.ClockEpochID, candidate.Times.EvaluateMonotonic.Nanoseconds, candidate.Evidence[0].Kind)
	}
	for _, field := range fields {
		logStorageComparisonField(t, resultFile, field)
	}
}

func logStorageComparisonField(t *testing.T, resultFile *manifestresult.Result, field storageComparisonField) {
	t.Helper()
	payload, err := json.Marshal(map[string]any{"field": field.name, "expected": field.want, "observed": field.observed})
	if err != nil {
		t.Fatal(err)
	}
	resultFile.Logf(t, "MANIFEST_FIELD %s", payload)
}
