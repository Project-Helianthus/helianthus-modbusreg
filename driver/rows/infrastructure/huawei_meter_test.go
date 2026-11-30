package infrastructure

import (
	"encoding/binary"
	"encoding/json"
	"os"
	"testing"

	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	infra "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/packs/infrastructure"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/roweval"
)

func TestHuaweiMeterGroupVectors(t *testing.T) {
	var vectors struct {
		Read []struct {
			Name, Row, Coefficient string
			Group, Offset          uint16
			Words                  []uint16
			Fact, Unit             semreg.DefinitionID

			Exponent10 int32
		}
	}
	data, err := os.ReadFile("huawei_meter_vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &vectors); err != nil {
		t.Fatal(err)
	}
	const policy = "infrastructure.telemetry.v1"
	roles := roweval.Roles{Subjects: map[string]roweval.RoleBinding{}, Catalog: []semreg.DefinitionIndex{infra.New().Definitions()}}
	coordinates := map[string]string{}
	for _, role := range []string{"grid_connection", "meter", "phase", "line_pair"} {
		roles.Subjects[role] = roweval.RoleBinding{ServiceInstance: semreg.ServiceInstanceID("service.synthetic." + role)}
		coordinates[role+"-resource"] = "resource:synthetic-" + role
	}
	for _, v := range vectors.Read {
		t.Run(v.Name, func(t *testing.T) {
			payload := make([]byte, 2*(int(v.Offset)+len(v.Words)))
			var raw uint64
			for i, word := range v.Words {
				binary.BigEndian.PutUint16(payload[2*(int(v.Offset)+i):], word)
				raw = raw<<16 | uint64(word)
			}
			table := HuaweiMeterRows(v.Group, policy)
			desc := SiteDescriptors()
			if err := roweval.ValidateTable(table, desc, roles); err != nil {
				t.Fatal(err)
			}
			got, err := roweval.Evaluate(table, roweval.Acquired[SiteSelector]{
				Selector: SiteSelector{3, v.Group, v.Offset, uint16(len(v.Words))}, Payload: payload,
				Template: testCandidate(policy, payload), Coordinates: coordinates, Roles: roles, Descriptors: desc,
			})
			if err != nil || got.Native == nil || got.Native.RowID != v.Row || got.Native.Raw != raw || got.Native.Value == nil {
				t.Fatalf("native = %+v, %v", got, err)
			}
			value := got.Native.Value
			if v.Fact == "" {
				if got.Candidate != nil || got.Reason != roweval.ReasonNoBinding {
					t.Fatalf("counter = %+v", got)
				}
			} else {
				if got.Candidate == nil || got.Candidate.Key.FactID != v.Fact {
					t.Fatalf("reading = %+v", got)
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
