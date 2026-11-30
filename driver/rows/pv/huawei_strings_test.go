package pv

import (
	"encoding/binary"
	"encoding/json"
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
