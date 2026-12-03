package replay

import (
	"encoding/json"
	"fmt"
	"math/big"
	"testing"

	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

type sunSpecRecordedPublication struct {
	Step       string
	PhaseSlots map[semreg.ResourceID]string `json:"phase_slots"`
	Facts      []semreg.FactEnvelope
}

func compareSunSpecPublication(t *testing.T, name string, frozen sunSpecRecordedPublication, cut semdriver.SemanticCut) {
	t.Helper()
	var observed []semreg.FactEnvelope
	slots := make(map[semreg.ResourceID]string)
	for _, snapshot := range cut.Snapshots {
		for _, resource := range snapshot.Resources {
			if resource.Kind == "resource.phase" && resource.Anchor.Slot != nil {
				slots[resource.ResourceID] = *resource.Anchor.Slot
			}
		}
		observed = append(observed, snapshot.Facts...)
	}
	classes := []string{"publications"}
	want := sunSpecPublicationOutput(t, frozen.Facts, frozen.PhaseSlots)
	got := sunSpecPublicationOutput(t, observed, slots)
	if len(want) != 11 || len(got) != 11 {
		t.Fatalf("%s/%s: expected eleven published facts, donor=%d actual=%d: %v", name, frozen.Step, len(want), len(got), got)
	}
	if err := compareSessionOutputs(name+"/"+frozen.Step, classes, publicationClass(t, want), publicationClass(t, got), nil); err != nil {
		t.Fatal(err)
	}
}

func publicationClass(t *testing.T, values map[string]string) map[string]json.RawMessage {
	t.Helper()
	wire, err := json.Marshal(values)
	if err != nil {
		t.Fatal(err)
	}
	return map[string]json.RawMessage{"publications": wire}
}

func sunSpecPublicationOutput(t *testing.T, facts []semreg.FactEnvelope, slots map[semreg.ResourceID]string) map[string]string {
	t.Helper()
	values := make(map[string]string)
	for _, fact := range facts {
		if !isRecordedSunSpecFact(fact.Key.FactID) {
			continue
		}
		key := string(fact.Key.FactID)
		for _, dimension := range fact.Key.Dimensions {
			if dimension.ID != "pv.dimension.phase" {
				continue
			}
			if dimension.Value.Text == nil || slots[semreg.ResourceID(*dimension.Value.Text)] == "" {
				t.Fatalf("no native phase slot for %s", key)
			}
			key += "/" + slots[semreg.ResourceID(*dimension.Value.Text)]
		}
		for _, candidate := range fact.Candidates {
			if candidate.Value == nil {
				continue
			}
			value := sunSpecPhysicalValue(t, *candidate.Value)
			if previous, found := values[key]; found && previous != value {
				t.Fatalf("conflicting values %q and %q for published %s", previous, value, key)
			}
			values[key] = value
		}
	}
	return values
}

func sunSpecPhysicalValue(t *testing.T, value semreg.Value) string {
	t.Helper()
	if value.Kind == semreg.ValueSymbol && value.Symbol != nil {
		return string(value.Symbol.Namespace) + "/" + value.Symbol.Token
	}
	if value.Kind != semreg.ValueQuantity || value.Quantity == nil {
		t.Fatalf("unexpected SunSpec value shape: %v", value.Kind)
	}
	number := value.Quantity.Number
	physical, ok := new(big.Rat).SetString(fmt.Sprintf("%se%d", number.Coefficient, number.Exponent10))
	if !ok {
		t.Fatalf("invalid decimal: %v", number)
	}
	unit := value.Quantity.Unit
	switch unit {
	case "unit.celsius":
		physical.Add(physical, big.NewRat(27315, 100))
		unit = "unit.kelvin"
	case "unit.kilowatt_hour":
		physical.Mul(physical, big.NewRat(3600000, 1))
		unit = "unit.joule"
	}
	return physical.RatString() + " " + string(unit)
}

func isRecordedSunSpecFact(id semreg.DefinitionID) bool {
	switch id {
	case "pv.ac.current", "pv.ac.voltage", "pv.ac.aggregate_active_power", "pv.ac.frequency",
		"pv.status.operating", "pv.temperature.inverter", "pv.energy.generated":
		return true
	default:
		return false
	}
}
