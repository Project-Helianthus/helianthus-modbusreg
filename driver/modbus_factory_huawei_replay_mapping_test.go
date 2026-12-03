package driver

import (
	"fmt"
	"math/big"
	"reflect"
	"strconv"
	"testing"

	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

type huaweiReplayMapping struct {
	Unit       uint8
	Quantities map[string]semreg.Quantity
}

// The donor mapping and first public view use recorded graph IDs. Match the
// managed graph by its routed unit, resource kind, and native DC input slot.
func assertHuaweiReplayMapping(t *testing.T, step string, cut semdriver.SemanticCut, want huaweiReplayMapping, wantQuality semreg.Quality) {
	t.Helper()
	if want.Unit == 0 || len(want.Quantities) == 0 || wantQuality.Availability == "" {
		t.Fatal("recorded mapping evidence is missing")
	}
	compared := make(map[string]bool)
	unit := strconv.Itoa(int(want.Unit))
	for _, snapshot := range cut.Snapshots {
		nodes := huaweiReplayNodes(snapshot)
		for _, fact := range snapshot.Facts {
			if len(fact.Key.Dimensions) != 1 || fact.Key.Dimensions[0].Value.Text == nil {
				continue
			}
			subject := semreg.ResourceID(*fact.Key.Dimensions[0].Value.Text)
			if huaweiReplayChildSlot(nodes, subject) != unit {
				continue
			}
			resource := nodes[subject]
			scope := string(resource.Kind)
			if scope == "resource.dc_input" && resource.Anchor.Slot != nil {
				scope += ":" + *resource.Anchor.Slot
			}
			key := string(fact.Key.FactID) + "/" + scope
			frozen, found := want.Quantities[key]
			if !found {
				continue
			}
			if compared[key] || len(fact.Candidates) != 1 || fact.Candidates[0].Value == nil || fact.Candidates[0].Value.Quantity == nil {
				t.Fatalf("%s: ambiguous quantity %s: %+v", step, key, fact.Candidates)
			}
			candidate := fact.Candidates[0]
			if !reflect.DeepEqual(candidate.Quality, wantQuality) {
				t.Errorf("%s: %s quality = %+v, donor %+v", step, key, candidate.Quality, wantQuality)
			}
			got := *candidate.Value.Quantity
			gotNumber, gotUnit := huaweiReplayPhysicalQuantity(t, got)
			wantNumber, wantUnit := huaweiReplayPhysicalQuantity(t, frozen)
			if gotUnit != wantUnit || gotNumber.Cmp(wantNumber) != 0 {
				t.Errorf("%s: %s = %s %s, donor %s %s", step, key, gotNumber, gotUnit, wantNumber, wantUnit)
			}
			compared[key] = true
		}
	}
	for key := range want.Quantities {
		if !compared[key] {
			t.Errorf("%s: managed snapshot missing %s", step, key)
		}
	}
}

func huaweiReplayPhysicalQuantity(t *testing.T, quantity semreg.Quantity) (*big.Rat, semreg.DefinitionID) {
	t.Helper()
	n, ok := new(big.Rat).SetString(fmt.Sprintf("%se%d", quantity.Number.Coefficient, quantity.Number.Exponent10))
	if !ok {
		t.Fatalf("invalid quantity decimal: %+v", quantity)
	}
	if quantity.Unit == "unit.kilowatt_hour" {
		return n.Mul(n, big.NewRat(3600000, 1)), "unit.joule"
	}
	return n, quantity.Unit
}
