package pv

import (
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"testing"

	"github.com/Project-Helianthus/helianthus-modbusreg/huawei"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/roweval"
)

func TestHuaweiGridCodeNativeAccess(t *testing.T) {
	var vectors struct {
		Cases []struct {
			Card, Key, Type, Access, Gain, Coefficient, Hex string
			Address, Count, Occurrence                      uint16
			Exponent                                        int32
			Write                                           int64
			Words                                           []uint16
			RegisterAddressed, GeometryOpen                 bool
		}
		AbsentCards []string
	}
	raw, err := os.ReadFile("huawei_grid_code_vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &vectors); err != nil {
		t.Fatal(err)
	}

	for _, v := range vectors.Cases {
		t.Run(fmt.Sprintf("%s/%d/%d", v.Card, v.Address, v.Occurrence), func(t *testing.T) {
			table, settings := HuaweiGridCodeRows(v.Card)
			desc := RegisterReadDescriptors[HuaweiGridCodeSelector]()
			if err := roweval.ValidateTable(table, desc, roweval.Roles{}); err != nil {
				t.Fatal(err)
			}
			if len(table.Bindings) != 0 {
				t.Fatal("grid-code semantic binding")
			}
			want := HuaweiGridCodeSelector{3, v.Address, v.Count, v.Occurrence, v.Type}
			var setting huawei.GridCodeSetting
			for _, s := range settings {
				if s.Card != v.Card {
					t.Fatalf("another card returned: %s", s.Card)
				}
				if s.Key == v.Key && s.Address == v.Address && s.Type == v.Type && s.Occurrence == v.Occurrence {
					setting = s
				}
			}
			canRead := !v.GeometryOpen && v.Access != "WO"
			canWrite := !v.GeometryOpen && v.Access != "RO"
			if setting.Key == "" || setting.Quantity != v.Count || setting.Gain != v.Gain || string(setting.Access) != v.Access ||
				setting.Readable() != canRead || setting.Writable() != canWrite || setting.RegisterAddressed != v.RegisterAddressed {
				t.Fatalf("setting = %+v", setting)
			}
			wantName := v.Key
			if v.RegisterAddressed {
				wantName = ""
			}
			if setting.CallName() != wantName {
				t.Fatalf("call name = %q, want %q", setting.CallName(), wantName)
			}
			fn, address, width, err := setting.ReadSpan()
			if (err == nil) != canRead || canRead && (fn != 3 || address != v.Address || width != v.Count) {
				t.Fatalf("read span = %d/%d/%d, %v", fn, address, width, err)
			}
			assertHuaweiGridWrite(t, setting, v.Hex != "", canWrite, v.Write, v.Words)
			acquired := roweval.Acquired[HuaweiGridCodeSelector]{Selector: want, Payload: gridCodePayload(v.Words), Descriptors: desc}
			if !canRead {
				assertNoHuaweiRead(t, table, acquired)
				return
			}
			if v.Hex != "" {
				assertGridText(t, table, acquired, v.Hex)
				short := acquired
				short.Payload = short.Payload[:len(short.Payload)-2]
				result, err := roweval.Evaluate(table, short)
				if err != nil || result.Reason != roweval.ReasonShortPayload || result.Native == nil || result.Native.Value != nil {
					t.Fatalf("short block returned %+v, %v", result, err)
				}
			} else {
				result, err := roweval.Evaluate(table, acquired)
				if err != nil || result.Reason != roweval.ReasonNoBinding || result.Native == nil || result.Native.Value == nil || result.Native.Value.Quantity == nil {
					t.Fatalf("scalar read = %+v, %v", result, err)
				}
				q := result.Native.Value.Quantity
				if result.Native.Unit != setting.Unit || q.Number.Coefficient != v.Coefficient || q.Number.Exponent10 != v.Exponent {
					t.Fatalf("quantity = %+v, unit = %q", q, result.Native.Unit)
				}
			}
			for _, other := range []HuaweiGridCodeSelector{
				{4, v.Address, v.Count, v.Occurrence, v.Type},
				{3, 0, v.Count, v.Occurrence, v.Type},
				{3, v.Address, v.Count + 1, v.Occurrence, v.Type},
				{3, v.Address, v.Count, v.Occurrence + 2, v.Type},
				{3, v.Address, v.Count, v.Occurrence, "wrong-type"},
			} {
				acquired.Selector = other
				assertNoHuaweiRead(t, table, acquired)
			}
		})
	}
	for _, card := range vectors.AbsentCards {
		t.Run(card, func(t *testing.T) {
			table, settings := HuaweiGridCodeRows(card)
			if len(table.Native) != 0 || len(settings) != 0 {
				t.Fatalf("unexpected rows for %s", card)
			}
		})
	}
}

func assertNoHuaweiRead(t *testing.T, table roweval.Table[HuaweiGridCodeSelector], acquired roweval.Acquired[HuaweiGridCodeSelector]) {
	t.Helper()
	result, err := roweval.Evaluate(table, acquired)
	if err != nil || result.Native != nil || result.Reason != roweval.ReasonNoMatch {
		t.Fatalf("unexpected read at %+v: %+v, %v", acquired.Selector, result, err)
	}
}

func assertHuaweiGridWrite(t *testing.T, setting huawei.GridCodeSetting, block, allowed bool, value int64, words []uint16) {
	t.Helper()
	if block {
		decoded, err := setting.DecodeBlock(words)
		if err != nil || !reflect.DeepEqual(decoded, words) {
			t.Fatalf("block read = %v, %v", decoded, err)
		}
		encoded, err := setting.EncodeBlock(words)
		if err != nil || !reflect.DeepEqual(encoded, words) {
			t.Fatalf("block write = %v, %v", encoded, err)
		}
		if encoded, err := setting.EncodeBlock(words[:len(words)-1]); err == nil || encoded != nil {
			t.Fatalf("partial block write = %v, %v", encoded, err)
		}
		return
	}
	encoded, err := setting.EncodeWrite(value)
	if allowed && (err != nil || !reflect.DeepEqual(encoded, words)) || !allowed && (err == nil || encoded != nil) {
		t.Fatalf("scalar write = %v, %v", encoded, err)
	}
}
