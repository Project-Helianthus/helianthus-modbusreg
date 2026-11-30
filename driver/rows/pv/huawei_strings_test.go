package pv

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"testing"

	"github.com/Project-Helianthus/helianthus-modbusreg/huawei"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/graph"
	pvpack "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/packs/pv"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/roweval"
)

func TestHuaweiStringsUseSameRead(t *testing.T) {
	var vectors struct {
		Read []struct {
			Name, Coefficient string
			Index             int
			Offset            uint16
			Words             [2]uint16
			Exponent10        int32
		}
	}
	data, err := os.ReadFile("huawei_strings_vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &vectors); err != nil {
		t.Fatal(err)
	}
	profiles, err := huawei.CatalogMonitoringProfiles()
	if err != nil {
		t.Fatal(err)
	}
	var profile huawei.CatalogMonitoringProfile
	for _, p := range profiles {
		if p.StringCount() >= 2 {
			profile = p
			break
		}
	}
	const policy = "pv.telemetry.fast.v1"
	roles := roweval.Roles{
		Subjects: map[string]roweval.RoleBinding{"string": {ServiceInstance: "service.synthetic.string"}},
		Catalog:  []semreg.DefinitionIndex{pvpack.New().Definitions()},
	}
	desc := RegisterReadDescriptors[HuaweiSelector]()
	payload := make([]byte, 8)
	for _, v := range vectors.Read {
		binary.BigEndian.PutUint16(payload[2*v.Offset:], v.Words[0])
		binary.BigEndian.PutUint16(payload[2*v.Offset+2:], v.Words[1])
	}
	for _, v := range vectors.Read {
		t.Run(v.Name, func(t *testing.T) {
			table, err := HuaweiStringRows(profile, v.Index, policy)
			if err != nil {
				t.Fatal(err)
			}
			if err := roweval.ValidateTable(table, desc, roles); err != nil {
				t.Fatal(err)
			}
			template := testCandidate(policy, payload)
			setDerivedTemplate(&template)
			a := roweval.Acquired[HuaweiSelector]{
				Selector: HuaweiSelector{3, 32016, v.Offset, 2}, Payload: payload, Roles: roles,
				Descriptors: desc, Template: template,
				Coordinates: map[string]string{"string-resource": "resource:synthetic-" + v.Name},
				Inputs:      []roweval.Input{{Payload: make([]byte, len(payload))}},
			}
			got, err := roweval.Evaluate(table, a)
			if err != nil || got.Native == nil || got.Candidate == nil {
				t.Fatalf("reading = %+v,%v", got, err)
			}
			q := got.Candidate.Value.Quantity
			if got.Candidate.Key.FactID != "pv.string.power" || got.Candidate.Key.Dimensions[0].ID != "pv.dimension.string" ||
				got.Candidate.Derivation == nil || got.Candidate.Quality.Assertion != semreg.AssertionInferred ||
				q == nil || q.Unit != "unit.watt" || q.Number.Coefficient != v.Coefficient || q.Number.Exponent10 != v.Exponent10 {
				t.Fatalf("string fact = %+v, quantity = %+v", got.Candidate, q)
			}
		})
	}
}
func setDerivedTemplate(tpl *semreg.FactCandidate) {
	path := semreg.SourcePathRef{BindingID: *tpl.BindingID, SourceID: *tpl.Origin.SourceID, SourceEpochID: *tpl.SourceEpochID, DriverGeneration: *tpl.DriverGeneration}
	tpl.BindingID, tpl.SourceEpochID, tpl.DriverGeneration = nil, nil, nil
	tpl.Quality.Assertion = semreg.AssertionInferred
	tpl.Origin = semreg.OriginRef{OriginID: "origin.synthetic.derived", Kind: semreg.OriginDerived, Evidence: tpl.Evidence}
	tpl.Derivation = &semreg.Derivation{Algorithm: "derivation.synthetic", Version: "2.0.0", Evidence: tpl.Evidence, Inputs: []semreg.DerivationInput{{CandidateID: "candidate.synthetic.input", CandidateRevision: "4", SourcePaths: []semreg.SourcePathRef{path}}}}
}

func TestHuaweiStringCatalogEndpoints(t *testing.T) {
	catalog, err := graph.Embedded()
	if err != nil {
		t.Fatal(err)
	}
	var arrayToString, inverterToString bool
	for _, e := range catalog.Elements() {
		if e.Relation == nil || !slices.Contains(e.Relation.ToKinds, semreg.DefinitionID("resource.pv_string")) {
			continue
		}
		if e.Ref.ID == "pv.relation.array_string" {
			arrayToString = slices.Contains(e.Relation.FromKinds, semreg.DefinitionID("resource.pv_array"))
		}
		inverterToString = inverterToString || slices.Contains(e.Relation.FromKinds, semreg.DefinitionID("resource.inverter"))
	}
	if inverterToString {
		t.Fatal("the catalog now has an inverter-to-string relation; verify its publication and stable graph identities")
	}
	if !arrayToString {
		t.Fatal("expected the array-to-string relation with its array parent")
	}
	t.Log("missing typed relation with endpoints resource.inverter → resource.pv_string")
}

func TestHuaweiStringRowsUseProfileLayout(t *testing.T) {
	profiles, err := huawei.CatalogMonitoringProfiles()
	if err != nil {
		t.Fatal(err)
	}
	const policy = "pv.telemetry.fast.v1"
	for _, tc := range []struct {
		card           string
		index          int
		group, offset  uint16
		current, power semreg.Decimal
	}{
		{"COMMERCIAL", 24, 32062, 0, semreg.Decimal{Coefficient: "316", Exponent10: -2}, semreg.Decimal{Coefficient: "1131912", Exponent10: -3}},
		{"HA", 14, 32016, 26, semreg.Decimal{}, semreg.Decimal{}},
		{"HA", 15, 32044, 0, semreg.Decimal{}, semreg.Decimal{}},
		{"HA", 24, 32046, 16, semreg.Decimal{Coefficient: "316", Exponent10: -2}, semreg.Decimal{Coefficient: "1131912", Exponent10: -3}},
		{"HA", 25, 32344, 0, semreg.Decimal{Coefficient: "316", Exponent10: -2}, semreg.Decimal{Coefficient: "1131912", Exponent10: -3}},
		{"HD", 25, 32344, 0, semreg.Decimal{Coefficient: "316", Exponent10: -2}, semreg.Decimal{Coefficient: "1131912", Exponent10: -3}},
		{"SUN-C81", 1, 32262, 0, semreg.Decimal{Coefficient: "316", Exponent10: -1}, semreg.Decimal{Coefficient: "1131912", Exponent10: -2}},
	} {
		t.Run(fmt.Sprintf("%s-%d", tc.card, tc.index), func(t *testing.T) {
			i := slices.IndexFunc(profiles, func(p huawei.CatalogMonitoringProfile) bool { return p.Card() == tc.card })
			if i < 0 {
				t.Fatalf("missing profile %s", tc.card)
			}
			table, err := HuaweiStringRows(profiles[i], tc.index, policy)
			if err != nil {
				t.Fatal(err)
			}
			payload := make([]byte, 2*(int(tc.offset)+2))
			binary.BigEndian.PutUint16(payload[2*tc.offset:], 3582)
			binary.BigEndian.PutUint16(payload[2*tc.offset+2:], 316)
			points := []struct {
				fact          semreg.DefinitionID
				offset, width uint16
				raw           uint64
				want          semreg.Decimal
			}{
				{"pv.string.voltage", tc.offset, 1, 3582, semreg.Decimal{Coefficient: "3582", Exponent10: -1}},
				{"pv.string.current", tc.offset + 1, 1, 316, tc.current},
				{"pv.string.power", tc.offset, 2, 3582<<16 | 316, tc.power},
			}
			if tc.current.Coefficient == "" {
				if len(table.Native) != 1 || len(table.Bindings) != 1 {
					t.Fatalf("voltage-only channel has extra rows: %+v", table)
				}
				points = points[:1]
			}
			for _, point := range points {
				template := testCandidate(policy, payload)
				if point.width == 2 {
					setDerivedTemplate(&template)
				}
				got, err := roweval.Evaluate(table, roweval.Acquired[HuaweiSelector]{
					Selector: HuaweiSelector{3, tc.group, point.offset, point.width},
					Payload:  payload, Descriptors: RegisterReadDescriptors[HuaweiSelector](), Template: template,
					Roles: roweval.Roles{
						Subjects: map[string]roweval.RoleBinding{"string": {ServiceInstance: "service.synthetic.string"}},
						Catalog:  []semreg.DefinitionIndex{pvpack.New().Definitions()},
					},
					Coordinates: map[string]string{"string-resource": "resource:synthetic-string"},
				})
				if err != nil || got.Native == nil || got.Native.Raw != point.raw || got.Candidate == nil {
					t.Fatalf("%s reading: %+v, %v", point.fact, got, err)
				}
				q := got.Candidate.Value.Quantity
				if got.Candidate.Key.FactID != point.fact || q == nil || q.Number != point.want {
					t.Fatalf("%s candidate: %+v", point.fact, got.Candidate)
				}
			}
		})
	}
	i := slices.IndexFunc(profiles, func(p huawei.CatalogMonitoringProfile) bool { return p.Card() == "COMMERCIAL" })
	if i < 0 {
		t.Fatal("missing COMMERCIAL profile")
	}
	if _, err := HuaweiStringRows(profiles[i], 3, policy); err == nil {
		t.Fatal("accepted undocumented channel 3")
	}
}
