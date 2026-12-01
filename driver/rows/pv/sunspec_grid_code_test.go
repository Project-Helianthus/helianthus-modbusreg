package pv

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/Project-Helianthus/helianthus-modbusreg/sunspec"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/roweval"
)

func TestSunSpecGridCodeNativeAccess(t *testing.T) {
	var vectors struct {
		Read []struct {
			Name, Point, Group, NativeCoefficient, NativeUnit string
			Model, Offset, Count, ScaleOffset, Repeat         uint16
			Occurrence                                        uint32
			NativeExponent10                                  int32
			WriteCoefficient                                  int64
			WriteExponent                                     int16
			Words                                             map[uint16]uint16
			WriteWords                                        []uint16
		}
	}
	data, err := os.ReadFile("sunspec_grid_code_vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &vectors); err != nil {
		t.Fatal(err)
	}
	common := make([]uint16, 68)
	common[0], common[1] = 1, 66
	for _, v := range vectors.Read {
		t.Run(v.Name, func(t *testing.T) {
			block := make([]uint16, int(v.Words[1])+2)
			for offset, word := range v.Words {
				block[offset] = word
			}
			snapshot := replayDER(t, common, block)
			registry, err := sunspec.NewStandardSunSpecDecoderRegistry(snapshot.Occurrences()[v.Occurrence-1].SchemaRevision)
			if err != nil {
				t.Fatal(err)
			}
			table, writes, err := SunSpecGridCodeRows(registry, snapshot, v.Occurrence)
			if err != nil {
				t.Fatal(err)
			}
			if len(table.Bindings) != 0 {
				t.Fatal("grid-code read gained a semantic binding")
			}
			desc := SunSpecDescriptors()
			if err := roweval.ValidateTable(table, desc, roweval.Roles{}); err != nil {
				t.Fatal(err)
			}
			var payload []byte
			for _, word := range block {
				payload = binary.BigEndian.AppendUint16(payload, word)
			}
			a := roweval.Acquired[SunSpecSelector]{
				Selector: SunSpecSelector{3, v.Model, v.Occurrence, v.Offset, v.Count},
				Payload:  payload, Descriptors: desc,
			}
			got, err := roweval.Evaluate(table, a)
			if err != nil || got.Reason != roweval.ReasonNoBinding || got.Native == nil || got.Native.Value == nil {
				t.Fatalf("reading = %+v, %v", got, err)
			}
			q := got.Native.Value.Quantity
			if q == nil || q.Number.Coefficient != v.NativeCoefficient || q.Number.Exponent10 != v.NativeExponent10 || got.Native.Unit != v.NativeUnit {
				t.Fatalf("native quantity = %+v", q)
			}
			for _, row := range table.Native {
				if row.At == a.Selector {
					scaleAt := SunSpecSelector{3, v.Model, v.Occurrence, v.ScaleOffset, 1}
					checkGridScale(t, table.Native, row, v.Point, scaleAt)
				}
			}
			for field, selector := range map[string]SunSpecSelector{
				"function":   {4, v.Model, v.Occurrence, v.Offset, v.Count},
				"model":      {3, 702, v.Occurrence, v.Offset, v.Count},
				"occurrence": {3, v.Model, 1, v.Offset, v.Count},
				"offset":     {3, v.Model, v.Occurrence, v.Offset + uint16(len(block)), v.Count},
				"count":      {3, v.Model, v.Occurrence, v.Offset, v.Count + 1},
			} {
				a.Selector = selector
				result, err := roweval.Evaluate(table, a)
				if err != nil || result.Native != nil || result.Reason != roweval.ReasonNoMatch {
					t.Fatalf("%s mismatch returned %+v, %v", field, result, err)
				}
			}
			number := 0
			for _, w := range writes {
				field, group, repeat := w.Point()
				if field == "sunspec.der.v2.703.ESDlyRemTms" {
					t.Fatal("read-only point gained a write")
				}
				if field != strings.TrimSuffix(got.Native.RowID, fmt.Sprintf(".%d", v.Offset)) || group != v.Group || repeat != v.Repeat {
					continue
				}
				number++
				request, err := w.Encode(sunspec.Decimal{Coefficient: v.WriteCoefficient, Exponent: v.WriteExponent})
				address := snapshot.Occurrences()[v.Occurrence-1].HeaderOffset + v.Offset
				if err != nil || request.Address != address || request.Function != 16 || request.WordCount != v.Count || !reflect.DeepEqual(request.Words, v.WriteWords) {
					t.Fatalf("write request = %+v,%v", request, err)
				}
			}
			if number != 1 {
				t.Fatalf("manual write count = %d", number)
			}
		})
	}
}

func TestSunSpecGridCodeModelCoverage(t *testing.T) {
	var vectors struct {
		Models []struct{ Model, Length, WritableOffset, ReadOnlyOffset uint16 }
	}
	raw, err := os.ReadFile("sunspec_grid_code_vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &vectors); err != nil {
		t.Fatal(err)
	}
	common := make([]uint16, 68)
	common[0], common[1] = 1, 66
	for _, v := range vectors.Models {
		t.Run(fmt.Sprint(v.Model), func(t *testing.T) {
			revision := sunspec.ModelsRevisionV1
			if v.Model >= 700 {
				revision = sunspec.ModelsRevisionV2
			}
			registry, err := sunspec.NewStandardSunSpecDecoderRegistry(revision)
			if err != nil {
				t.Fatal(err)
			}
			block := make([]uint16, v.Length+2)
			block[0], block[1] = v.Model, v.Length
			snapshot := replayDER(t, common, block)
			table, writes, err := SunSpecGridCodeRows(registry, snapshot, 2)
			if err != nil {
				t.Fatal(err)
			}
			if err := roweval.ValidateTable(table, SunSpecDescriptors(), roweval.Roles{}); err != nil {
				t.Fatal(err)
			}
			if len(table.Bindings) != 0 {
				t.Fatal("grid-code semantic binding")
			}
			for _, offset := range []uint16{v.WritableOffset, v.ReadOnlyOffset} {
				found := false
				for _, row := range table.Native {
					found = found || row.At.WordOffset == offset
				}
				if !found {
					t.Errorf("missing read at word %d", offset)
				}
			}
			writable := false
			for _, w := range writes {
				var request sunspec.PointWriteRequest
				var err error
				for _, value := range []any{uint16(1), uint32(1), int16(1), int32(1), sunspec.Decimal{Coefficient: 1}} {
					request, err = w.Encode(value)
					if err == nil {
						break
					}
				}
				if err != nil {
					continue
				}
				offset := request.Address - snapshot.Occurrences()[1].HeaderOffset
				if offset == v.ReadOnlyOffset {
					t.Error("read-only point exposes a write")
				}
				writable = writable || offset == v.WritableOffset
			}
			if !writable {
				t.Error("manual write missing")
			}
		})
	}
}

func TestSunSpecGridCodeCurveReadAndWrite(t *testing.T) {
	common := make([]uint16, 68)
	common[0], common[1] = 1, 66
	for _, v := range []struct {
		id, offset, count, high uint16
		point, coefficient      string
		encoded                 int64
	}{
		{707, 11, 1, 0, "V", "123", 123},
		{707, 12, 2, 1, "Tms", "65659", 65659},
		{708, 11, 1, 0, "V", "123", 123},
	} {
		t.Run(fmt.Sprintf("%d/%s", v.id, v.point), func(t *testing.T) {
			registry, err := sunspec.NewStandardSunSpecDecoderRegistry(sunspec.ModelsRevisionV2)
			if err != nil {
				t.Fatal(err)
			}
			for _, access := range []uint16{0, 1} {
				block := make([]uint16, 22)
				block[0], block[1], block[5], block[6], block[7], block[8], block[9] = v.id, 20, 1, 1, 65535, 65535, access
				block[v.offset], block[v.offset+v.count-1] = v.high, 123
				snapshot := replayDER(t, common, block)
				table, writes, err := SunSpecGridCodeRows(registry, snapshot, 2)
				if err != nil {
					t.Fatal(err)
				}
				desc := SunSpecDescriptors()
				if err := roweval.ValidateTable(table, desc, roweval.Roles{}); err != nil {
					t.Fatal(err)
				}
				var payload []byte
				for _, word := range block {
					payload = binary.BigEndian.AppendUint16(payload, word)
				}
				got, err := roweval.Evaluate(table, roweval.Acquired[SunSpecSelector]{Selector: SunSpecSelector{3, v.id, 2, v.offset, v.count}, Payload: payload, Descriptors: desc})
				if err != nil || got.Native == nil || got.Native.Value == nil || got.Native.Value.Quantity == nil || got.Native.Value.Quantity.Number.Coefficient != v.coefficient || got.Native.Value.Quantity.Number.Exponent10 != -1 {
					t.Fatalf("curve read = %+v, %v", got, err)
				}
				if v.id == 707 {
					checkGridStructuralRead(t, snapshot, got.Native.RowID, v.point, v.offset, v.count)
				}
				writable := false
				for _, w := range writes {
					req, err := w.Encode(sunspec.Decimal{Coefficient: v.encoded, Exponent: -1})
					if err == nil && req.Address == snapshot.Occurrences()[1].HeaderOffset+v.offset {
						if req.Function != 16 || req.WordCount != v.count || !reflect.DeepEqual(req.Words, block[v.offset:v.offset+v.count]) {
							t.Fatalf("curve write = %+v", req)
						}
						writable = true
					}
				}
				if writable != (access == 0) {
					t.Fatalf("curve access %d yielded writable=%t", access, writable)
				}
			}
		})
	}
}

func checkGridStructuralRead(t *testing.T, snapshot sunspec.ChainSnapshot, rowID, point string, offset, count uint16) {
	t.Helper()
	for _, projection := range sunspec.ProjectSunSpecStructuralFacts(snapshot) {
		if projection.Ordinal() != 2 {
			continue
		}
		for _, fact := range projection.Facts() {
			span, ok := fact.OccurrenceSourceRange()
			path, nested := fact.NestedPath()
			if !ok || !nested || span.OccurrenceOffset() != uint32(offset) || span.WordCount() != uint32(count) {
				continue
			}
			segments := path.Segments()
			if rowID != fmt.Sprintf("%s.%d", fact.FieldID, offset) || len(segments) != 4 ||
				segments[0].Name != "Crv" || segments[0].Index != 1 ||
				segments[1].Name != "MustTrip" || segments[2].Name != "Pt" ||
				segments[2].Index != 1 || segments[3].Name != point {
				t.Fatalf("structural row = %s, path = %+v", rowID, segments)
			}
			return
		}
	}
	t.Fatal("native selector has no structural fact")
}

func checkGridScale(t *testing.T, rows []roweval.NativeRow[SunSpecSelector], row roweval.NativeRow[SunSpecSelector], point string, scaleAt SunSpecSelector) {
	t.Helper()
	if row.SpecRef != point || row.Decode.Numeric == nil {
		t.Fatalf("native point or scale mismatch: %+v", row)
	}
	for _, scale := range rows {
		if scale.At == scaleAt && row.Decode.Numeric.ExponentRow == scale.ID {
			return
		}
	}
	t.Fatalf("no scale row at %+v for %s", scaleAt, row.ID)
}

func TestSunSpecGridCodeTextAndUnresolvedWordOrder(t *testing.T) {
	var vectors struct {
		Text struct {
			Model, Length, CurveCountOffset, NameOffset uint16
			NameWords, WriteWords                       []uint16
			Text, Write                                 string
		}
		Raw []struct {
			Model, Length, Offset uint16
			Point, Text           string
			Words                 []uint16
		}
	}
	data, err := os.ReadFile("sunspec_grid_code_vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &vectors); err != nil {
		t.Fatal(err)
	}
	common := make([]uint16, 68)
	common[0], common[1] = 1, 66
	registry, err := sunspec.NewStandardSunSpecDecoderRegistry(sunspec.ModelsRevisionV2)
	if err != nil {
		t.Fatal(err)
	}
	desc := SunSpecDescriptors()
	v := vectors.Text
	t.Run("second-curve-name", func(t *testing.T) {
		block := make([]uint16, v.Length+2)
		block[0], block[1], block[v.CurveCountOffset] = v.Model, v.Length, 2
		copy(block[v.NameOffset:], v.NameWords)
		snapshot := replayDER(t, common, block)
		legacy, err := sunspec.NewStandardSunSpecDecoderRegistry(sunspec.ModelsRevisionV1)
		if err != nil {
			t.Fatal(err)
		}
		table, writes, err := SunSpecGridCodeRows(legacy, snapshot, 2)
		if err != nil {
			t.Fatal(err)
		}
		acquired := roweval.Acquired[SunSpecSelector]{Selector: SunSpecSelector{3, v.Model, 2, v.NameOffset, uint16(len(v.NameWords))}, Payload: gridCodePayload(block), Descriptors: desc}
		assertGridText(t, table, acquired, v.Text)
		acquired.Payload = acquired.Payload[:int(v.NameOffset)*2+2]
		got, err := roweval.Evaluate(table, acquired)
		if err != nil || got.Native == nil || got.Native.Value != nil {
			t.Fatalf("truncated name = %+v, %v", got, err)
		}
		count := 0
		for _, w := range writes {
			req, err := w.Encode(v.Write)
			if err != nil || req.Address != snapshot.Occurrences()[1].HeaderOffset+v.NameOffset {
				continue
			}
			count++
			if req.Function != 16 || req.WordCount != uint16(len(v.WriteWords)) || !reflect.DeepEqual(req.Words, v.WriteWords) {
				t.Fatalf("text write = %+v", req)
			}
		}
		if count != 1 {
			t.Fatalf("text write count = %d", count)
		}
	})
	for _, v := range vectors.Raw {
		t.Run(fmt.Sprintf("%d/%s", v.Model, v.Point), func(t *testing.T) {
			block := make([]uint16, v.Length+2)
			block[0], block[1], block[5], block[6], block[7], block[8] = v.Model, v.Length, 1, 1, 65535, 65534
			copy(block[v.Offset:], v.Words)
			snapshot := replayDER(t, common, block)
			table, writes, err := SunSpecGridCodeRows(registry, snapshot, 2)
			if err != nil {
				t.Fatal(err)
			}
			assertGridText(t, table, roweval.Acquired[SunSpecSelector]{
				Selector: SunSpecSelector{3, v.Model, 2, v.Offset, uint16(len(v.Words))},
				Payload:  gridCodePayload(block), Descriptors: desc,
			}, v.Text)
			for _, w := range writes {
				field, _, _ := w.Point()
				if strings.HasSuffix(field, "."+v.Point) {
					t.Fatalf("unresolved word order offered an encoder: %s", field)
				}
			}
		})
	}
}

func gridCodePayload(words []uint16) []byte {
	var payload []byte
	for _, word := range words {
		payload = binary.BigEndian.AppendUint16(payload, word)
	}
	return payload
}

func assertGridText[S comparable](t *testing.T, table roweval.Table[S], acquired roweval.Acquired[S], want string) {
	t.Helper()
	if len(table.Bindings) != 0 {
		t.Fatal("grid-code semantic binding")
	}
	if err := roweval.ValidateTable(table, acquired.Descriptors, roweval.Roles{}); err != nil {
		t.Fatal(err)
	}
	got, err := roweval.Evaluate(table, acquired)
	if err != nil || got.Reason != roweval.ReasonNoBinding || got.Native == nil || got.Native.Value == nil || got.Native.Value.Text == nil || *got.Native.Value.Text != want {
		t.Fatalf("native text = %+v, %v; want %q", got, err, want)
	}
}
