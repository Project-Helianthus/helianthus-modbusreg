package pv

import (
	"encoding/binary"
	"slices"
	"strconv"
	"testing"

	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	infra "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/packs/infrastructure"
	pvpack "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/packs/pv"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/roweval"
)

func TestEvaluateHuaweiPlantMarksThePlantPower(t *testing.T) {
	const policy = "pv.telemetry.fast.v1"
	roles := roweval.Roles{Subjects: map[string]roweval.RoleBinding{"system": {ServiceInstance: "service.synthetic.system"}},
		Catalog: []semreg.DefinitionIndex{pvpack.New().Definitions(), infra.New().Definitions()}}
	for _, source := range []struct{ group, offset uint16 }{{40521, 4}, {37516, 0}} {
		for _, watts := range []int32{3141, -3141} {
			payload := make([]byte, 2*(int(source.offset)+2))
			binary.BigEndian.PutUint32(payload[2*int(source.offset):], uint32(watts))
			template := testCandidate(policy, payload)
			got, err := EvaluateHuaweiPlant(HuaweiPlantRows(source.group, policy), roweval.Acquired[HuaweiSelector]{
				Selector: HuaweiSelector{3, source.group, source.offset, 2}, Payload: payload, Template: template,
				Coordinates: map[string]string{"system-resource": "resource:synthetic-system"}, Roles: roles, Descriptors: RegisterReadDescriptors[HuaweiSelector](),
			})
			if err != nil || got.Candidate == nil || got.Candidate.Key.FactID != "pv.system.active_power" {
				t.Fatalf("group %d: %+v %v", source.group, got, err)
			}
			if number := got.Candidate.Value.Quantity.Number; number.Coefficient != strconv.Itoa(int(watts)) || number.Exponent10 != 0 {
				t.Fatalf("group %d: value %+v, want %d", source.group, number, watts)
			}
			if !slices.Equal(got.Candidate.Quality.Reasons, []semreg.DefinitionID{semreg.ReasonDirectionUnstated}) || len(template.Quality.Reasons) != 0 {
				t.Fatalf("group %d: reasons %v, template %v", source.group, got.Candidate.Quality.Reasons, template.Quality.Reasons)
			}
		}
	}
}

func TestMarkDirectionUnstatedKeepsTheReasonsSortedAndUnique(t *testing.T) {
	none := roweval.Evaluation{}
	MarkDirectionUnstated(&none)
	if none.Candidate != nil {
		t.Fatal("a candidate appeared")
	}
	reasons := []semreg.DefinitionID{"quality.reason.zz"}
	evaluation := roweval.Evaluation{Candidate: &semreg.FactCandidate{Quality: semreg.Quality{Reasons: reasons}}}
	MarkDirectionUnstated(&evaluation)
	MarkDirectionUnstated(&evaluation)
	if want := []semreg.DefinitionID{semreg.ReasonDirectionUnstated, "quality.reason.zz"}; !slices.Equal(evaluation.Candidate.Quality.Reasons, want) || len(reasons) != 1 {
		t.Fatalf("reasons %v", evaluation.Candidate.Quality.Reasons)
	}
}
