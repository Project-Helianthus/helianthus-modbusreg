package pv

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"testing"

	"github.com/Project-Helianthus/helianthus-modbusreg/huawei"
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
	for _, v := range []struct{ id, length, offset, count uint16 }{{707, 20, 11, 1}, {708, 20, 11, 1}, {709, 23, 11, 2}} {
		t.Run(fmt.Sprint(v.id), func(t *testing.T) {
			registry, err := sunspec.NewStandardSunSpecDecoderRegistry(sunspec.ModelsRevisionV2)
			if err != nil {
				t.Fatal(err)
			}
			for _, access := range []uint16{0, 1} {
				block := make([]uint16, v.length+2)
				block[0], block[1], block[5], block[6], block[7], block[9] = v.id, v.length, 1, 1, 65535, access
				block[v.offset+v.count-1] = 123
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
				if err != nil || got.Native == nil || got.Native.Value == nil || got.Native.Value.Quantity == nil || got.Native.Value.Quantity.Number.Coefficient != "123" || got.Native.Value.Quantity.Number.Exponent10 != -1 {
					t.Fatalf("curve read = %+v, %v", got, err)
				}
				writable := false
				for _, w := range writes {
					req, err := w.Encode(sunspec.Decimal{Coefficient: 123, Exponent: -1})
					if err == nil && req.Address == snapshot.Occurrences()[1].HeaderOffset+v.offset {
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

func TestHuaweiGridCodeNativeAccess(t *testing.T) {
	const card = "HA"
	table, settings := HuaweiGridCodeRows(card)
	if len(table.Bindings) != 0 {
		t.Fatal("vendor grid-code semantic binding")
	}
	desc := RegisterReadDescriptors[HuaweiGridCodeSelector]()
	if err := roweval.ValidateTable(table, desc, roweval.Roles{}); err != nil {
		t.Fatal(err)
	}
	for _, v := range []struct {
		address            uint16
		key                string
		readable, writable bool
	}{
		{40122, "ha.control.dispatch.40122", true, true},
		{40200, "ha.control.dispatch.40200", false, true},
	} {
		var setting huawei.GridCodeSetting
		for _, s := range settings {
			if s.Key == v.key {
				setting = s
				break
			}
		}
		if setting.Address != v.address || setting.Readable() != v.readable || setting.Writable() != v.writable {
			t.Fatalf("setting = %+v", setting)
		}
		words, err := setting.EncodeWrite(1)
		if err != nil || !reflect.DeepEqual(words, []uint16{1}) {
			t.Fatalf("write = %v, %v", words, err)
		}
		got, err := roweval.Evaluate(table, roweval.Acquired[HuaweiGridCodeSelector]{
			Selector: HuaweiGridCodeSelector{Function: 3, Address: v.address, WordCount: 1, WireType: setting.Type}, Payload: []byte{0, 1}, Descriptors: desc,
		})
		if err != nil || (got.Native != nil) != v.readable || got.Candidate != nil {
			t.Fatalf("read = %+v, %v", got, err)
		}
	}
}
