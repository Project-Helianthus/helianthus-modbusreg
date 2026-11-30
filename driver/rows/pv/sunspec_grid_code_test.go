package pv

import (
	"encoding/binary"
	"encoding/json"
	"os"
	"reflect"
	"testing"

	"github.com/Project-Helianthus/helianthus-modbusreg/sunspec"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/roweval"
)

func TestSunSpecGridCodeNativeAccess(t *testing.T) {
	var vectors struct {
		Read []struct {
			Name, NativeCoefficient, NativeUnit string
			Model, Offset, Count, ScaleOffset   uint16
			Occurrence                          uint32
			NativeExponent10                    int32
			WriteCoefficient                    int64
			WriteExponent                       int16
			Words                               map[uint16]uint16
			WriteWords                          []uint16
		}
	}
	data, err := os.ReadFile("sunspec_grid_code_vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &vectors); err != nil {
		t.Fatal(err)
	}
	registry, err := sunspec.NewStandardSunSpecDecoderRegistry(sunspec.ModelsRevisionV2)
	if err != nil {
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
			number := 0
			for _, w := range writes {
				field, _, _ := w.Point()
				if field == "sunspec.der.v2.703.ESDlyRemTms" {
					t.Fatal("read-only point gained a write")
				}
				if field != got.Native.RowID {
					continue
				}
				number++
				request, err := w.Encode(sunspec.Decimal{Coefficient: v.WriteCoefficient, Exponent: v.WriteExponent})
				address := snapshot.Occurrences()[v.Occurrence-1].HeaderOffset + v.Offset
				if err != nil || request.Function != 16 || request.Address != address || request.WordCount != v.Count || !reflect.DeepEqual(request.Words, v.WriteWords) {
					t.Fatalf("write request = %+v,%v", request, err)
				}
			}
			if number != 1 {
				t.Fatalf("manual write count = %d", number)
			}
		})
	}
}
