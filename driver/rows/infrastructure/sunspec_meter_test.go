package infrastructure

import (
	"encoding/binary"
	"encoding/json"
	"os"
	"testing"

	"github.com/Project-Helianthus/helianthus-modbusreg/driver/rows/pv"
	"github.com/Project-Helianthus/helianthus-modbusreg/sunspec"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	infra "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/packs/infrastructure"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/roweval"
)

func TestSunSpecMeterSignedPower(t *testing.T) {
	var vectors struct {
		Read []struct {
			Name, Coefficient                         string
			Model, Length, Offset, ScaleOffset, Scale uint16
			Words                                     []uint16
			Fact                                      semreg.DefinitionID
			Exponent10                                int32
		}
	}
	data, err := os.ReadFile("sunspec_meter_vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &vectors); err != nil {
		t.Fatal(err)
	}
	registry, err := sunspec.NewStandardSunSpecDecoderRegistry(sunspec.ModelsRevisionV1)
	if err != nil {
		t.Fatal(err)
	}
	const policy = "infrastructure.telemetry.v1"
	roles := roweval.Roles{Subjects: map[string]roweval.RoleBinding{}, Catalog: []semreg.DefinitionIndex{infra.New().Definitions()}}
	for _, role := range []string{"grid_connection", "meter", "phase", "line_pair", "site"} {
		roles.Subjects[role] = roweval.RoleBinding{ServiceInstance: semreg.ServiceInstanceID("service.synthetic." + role)}
	}
	for _, model := range []uint16{201, 202, 203, 204, 211, 212, 213, 214} {
		length := uint16(105)
		if model >= 211 {
			length = 124
		}
		table, err := SunSpecMeterRows(registry, sunspec.DecoderKey{ModelID: model, ModelLength: length, SchemaRevision: sunspec.ModelsRevisionV1}, 2, policy)
		if err != nil {
			t.Fatalf("model %d: %v", model, err)
		}
		if err := roweval.ValidateTable(table, pv.SunSpecDescriptors(), roles); err != nil {
			t.Fatalf("model %d: %v", model, err)
		}
	}
	for _, v := range vectors.Read {
		t.Run(v.Name, func(t *testing.T) {
			table, err := SunSpecMeterRows(registry, sunspec.DecoderKey{ModelID: v.Model, ModelLength: v.Length, SchemaRevision: sunspec.ModelsRevisionV1}, 2, policy)
			if err != nil {
				t.Fatal(err)
			}
			payload := make([]byte, 2*(int(v.Length)+2))
			for i, word := range v.Words {
				binary.BigEndian.PutUint16(payload[2*(int(v.Offset)+i):], word)
			}
			if v.ScaleOffset != 0 {
				binary.BigEndian.PutUint16(payload[2*v.ScaleOffset:], v.Scale)
			}
			a := roweval.Acquired[pv.SunSpecSelector]{
				Selector: pv.SunSpecSelector{Function: 3, ModelID: v.Model, Occurrence: 2, WordOffset: v.Offset, WordCount: uint16(len(v.Words))},
				Payload:  payload, Roles: roles, Descriptors: pv.SunSpecDescriptors(), Template: testCandidate(policy, payload),
				Coordinates: map[string]string{"grid_connection-resource": "resource:synthetic-grid"},
				Qualifiers:  roweval.Qualifiers{Features: map[string]bool{"grid_connection_configured": true}},
			}
			got, err := roweval.Evaluate(table, a)
			if err != nil || got.Candidate == nil || got.Candidate.Key.FactID != v.Fact {
				t.Fatalf("reading = %+v, %v", got, err)
			}
			q := got.Candidate.Value.Quantity
			if q == nil || q.Unit != "unit.watt" || q.Number.Coefficient != v.Coefficient || q.Number.Exponent10 != v.Exponent10 {
				t.Fatalf("signed power = %+v", q)
			}
			a.Qualifiers.Features = nil
			got, err = roweval.Evaluate(table, a)
			if err != nil || got.Native == nil || got.Candidate != nil || got.Reason != roweval.ReasonNoBinding {
				t.Fatalf("unconfigured meter = %+v, %v", got, err)
			}
		})
	}
}

func TestSunSpecMeterFaultEvents(t *testing.T) {
	registry, err := sunspec.NewStandardSunSpecDecoderRegistry(sunspec.ModelsRevisionV1)
	if err != nil {
		t.Fatal(err)
	}
	const policy = "infrastructure.telemetry.v1"
	for _, tc := range []struct {
		name          string
		model, length uint16
		word          uint32
		token         string
	}{
		{"no-events", 201, 105, 0, "infrastructure.status.fault.clear"},
		{"known-fault", 201, 105, 1 << 2, "infrastructure.status.fault.present"},
		{"unknown-high-bit", 201, 105, 1 << 31, ""},
		{"unknown-low-bit-with-fault", 201, 105, 1<<2 | 1, ""},
		{"undefined-on-model-201", 201, 105, 1 << 8, ""},
		{"defined-on-float-meter", 213, 124, 1 << 8, "infrastructure.status.fault.clear"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key := sunspec.DecoderKey{ModelID: tc.model, ModelLength: tc.length, SchemaRevision: sunspec.ModelsRevisionV1}
			table, err := SunSpecMeterRows(registry, key, 2, policy)
			if err != nil {
				t.Fatal(err)
			}
			payload := make([]byte, 2*(int(tc.length)+2))
			offset := tc.length
			binary.BigEndian.PutUint32(payload[2*offset:], tc.word)
			got, err := roweval.Evaluate(table, roweval.Acquired[pv.SunSpecSelector]{
				Selector: pv.SunSpecSelector{Function: 3, ModelID: tc.model, Occurrence: 2, WordOffset: offset, WordCount: 2},
				Payload:  payload, Descriptors: pv.SunSpecDescriptors(), Template: testCandidate(policy, payload),
				Roles: roweval.Roles{
					Subjects: map[string]roweval.RoleBinding{"site": {ServiceInstance: "service.synthetic.site"}},
					Catalog:  []semreg.DefinitionIndex{infra.New().Definitions()},
				},
				Coordinates: map[string]string{"site-resource": "resource:synthetic-site"},
			})
			if err != nil || got.Native == nil || got.Native.Raw != uint64(tc.word) {
				t.Fatalf("native event word: %+v, %v", got, err)
			}
			if tc.token == "" {
				if got.Candidate != nil || got.Reason != roweval.ReasonConversion {
					t.Fatalf("unknown event projection: %+v", got)
				}
				return
			}
			if got.Candidate == nil || got.Candidate.Value.Symbol == nil || !got.Candidate.Value.Symbol.Known || got.Candidate.Value.Symbol.Token != tc.token {
				t.Fatalf("fault projection: %+v", got)
			}
		})
	}
}
