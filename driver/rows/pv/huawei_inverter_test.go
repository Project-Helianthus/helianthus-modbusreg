package pv

import (
	"encoding/binary"
	"encoding/json"
	"os"
	"strings"
	"testing"

	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/graph"
	infra "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/packs/infrastructure"
	pvpack "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/packs/pv"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/roweval"
)

func TestHuaweiInverterDistinctNativePoints(t *testing.T) {
	var vectors struct {
		Read []struct {
			Name, Row, Coefficient string
			Fact, Dimension, Unit  semreg.DefinitionID
			Group, Offset          uint16
			Words                  []uint16
			Exponent10             int32
		}
	}
	data, err := os.ReadFile("huawei_inverter_vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &vectors); err != nil {
		t.Fatal(err)
	}
	payloads := map[uint16][]byte{32064: make([]byte, 66), 32106: make([]byte, 28), 40521: make([]byte, 12)}
	fields := map[string]bool{}
	for _, v := range vectors.Read {
		fields[v.Row] = true
		for i, word := range v.Words {
			binary.BigEndian.PutUint16(payloads[v.Group][2*(int(v.Offset)+i):], word)
		}
	}
	roles := roweval.Roles{Subjects: map[string]roweval.RoleBinding{}, Catalog: []semreg.DefinitionIndex{pvpack.New().Definitions(), infra.New().Definitions()}}
	slots := map[string]string{}
	for _, r := range []string{"system", "inverter", "line_pair", "phase"} {
		roles.Subjects[r] = roweval.RoleBinding{ServiceInstance: semreg.ServiceInstanceID("service.synthetic." + r)}
		slots[r+"-resource"] = "resource:synthetic-" + r
	}
	const policy = "pv.telemetry.fast.v1"
	desc := RegisterReadDescriptors[HuaweiSelector]()
	for _, v := range vectors.Read {
		t.Run(v.Name, func(t *testing.T) {
			table := HuaweiInverterRows(v.Group, fields, policy, payloads[v.Group])
			if v.Group == 40521 {
				table = HuaweiPlantRows(v.Group, policy)
			}
			if err := roweval.ValidateTable(table, desc, roles); err != nil {
				t.Fatal(err)
			}
			payload := payloads[v.Group]
			a := roweval.Acquired[HuaweiSelector]{
				Selector: HuaweiSelector{3, v.Group, v.Offset, uint16(len(v.Words))}, Payload: payload,
				Template: testCandidate(policy, payload), Coordinates: slots, Roles: roles, Descriptors: desc,
			}
			got, err := roweval.Evaluate(table, a)
			if err != nil || got.Native == nil || got.Native.RowID != v.Row || got.Native.Value == nil {
				t.Fatalf("reading = %+v,%v", got, err)
			}
			value := got.Native.Value
			if v.Fact == "" {
				if got.Candidate != nil || got.Reason != roweval.ReasonNoBinding || got.Native.Raw != 0x80000015 {
					t.Fatalf("plant DC was not retained as native-only: %+v", got)
				}
			} else {
				if got.Candidate == nil {
					t.Fatalf("missing candidate for %s: %+v", v.Row, got)
				}
				key := got.Candidate.Key
				role := string(v.Dimension)[strings.LastIndexByte(string(v.Dimension), '.')+1:]
				if key.FactID != v.Fact || len(key.Dimensions) != 1 || key.Dimensions[0].ID != v.Dimension ||
					key.Dimensions[0].Value.Text == nil || *key.Dimensions[0].Value.Text != slots[role+"-resource"] {
					t.Fatalf("candidate key = %+v", key)
				}
				value = got.Candidate.Value
			}
			q := value.Quantity
			if q == nil || q.Unit != v.Unit || q.Number.Coefficient != v.Coefficient || q.Number.Exponent10 != v.Exponent10 {
				t.Fatalf("quantity = %+v", q)
			}
		})
	}
}

func TestHuaweiInverterStatus(t *testing.T) {
	var vectors struct {
		Status []struct {
			Code        uint16
			Fact, Token string
		}
	}
	raw, err := os.ReadFile("huawei_inverter_vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &vectors); err != nil {
		t.Fatal(err)
	}
	const policy = "pv.telemetry.fast.v1"
	roles := roweval.Roles{
		Subjects: map[string]roweval.RoleBinding{"inverter": {ServiceInstance: "service.synthetic.inverter"}},
		Catalog:  []semreg.DefinitionIndex{pvpack.New().Definitions()},
	}
	for _, v := range vectors.Status {
		t.Run(v.Token, func(t *testing.T) {
			payload := make([]byte, 52)
			binary.BigEndian.PutUint16(payload[50:], v.Code)
			table := HuaweiInverterRows(32064, map[string]bool{"status": true}, policy, payload)
			desc := RegisterReadDescriptors[HuaweiSelector]()
			if err := roweval.ValidateTable(table, desc, roles); err != nil {
				t.Fatal(err)
			}
			got, err := roweval.Evaluate(table, roweval.Acquired[HuaweiSelector]{
				Selector: HuaweiSelector{3, 32064, 25, 1}, Payload: payload, Roles: roles, Descriptors: desc,
				Template: testCandidate(policy, payload), Coordinates: map[string]string{"inverter-resource": "resource:synthetic-inverter"},
			})
			if err != nil || got.Native == nil || got.Native.Raw != uint64(v.Code) {
				t.Fatalf("native status = %+v, %v", got, err)
			}
			if v.Fact == "" {
				if got.Candidate != nil || got.Reason != "state_code_not_documented" {
					t.Fatalf("unmapped state = %+v", got)
				}
				return
			}
			if got.Candidate == nil || string(got.Candidate.Key.FactID) != v.Fact || got.Candidate.Value.Symbol == nil || got.Candidate.Value.Symbol.Token != v.Fact+"."+v.Token {
				t.Fatalf("status = %+v", got)
			}
		})
	}
}

func TestHuaweiPlantDCCatalogScope(t *testing.T) {
	catalog, err := graph.Embedded()
	if err != nil {
		t.Fatal(err)
	}
	var inverterDC, systemAC bool
	for _, e := range catalog.Elements() {
		if e.Fact == nil || e.Fact.Subject.Dimension == nil {
			continue
		}
		subject := e.Fact.Subject
		switch e.Ref.ID {
		case "pv.dc.aggregate_power":
			inverterDC = subject.Kind == "resource.inverter" && subject.Dimension.ID == "pv.dimension.inverter"
		case "pv.system.active_power":
			systemAC = subject.Kind == "resource.pv_system" && subject.Dimension.ID == "pv.dimension.system"
		}
		if subject.Kind == "resource.pv_system" && (strings.HasPrefix(string(e.Ref.ID), "pv.dc.") ||
			strings.HasPrefix(string(e.Ref.ID), "pv.system.dc_")) && strings.HasSuffix(string(e.Ref.ID), "power") {
			t.Fatalf("system DC power is now defined by %s; revisit the native-only row", e.Ref.ID)
		}
	}
	if !inverterDC || !systemAC {
		t.Fatalf("catalog scope: inverter DC %t, system AC %t", inverterDC, systemAC)
	}
}
