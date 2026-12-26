package driver

import (
	"slices"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-modbusreg/sunspec"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
)

// identifiedInverterImage is a synthetic chain of a Common model, an inverter
// model 103 with the given state and event word 1, and a nameplate model 120.
func identifiedInverterImage(t *testing.T, state, events uint16) []uint16 {
	t.Helper()
	registry, err := sunspec.NewStandardSunSpecDecoderRegistry(sunspec.ModelsRevisionV1)
	if err != nil {
		t.Fatal(err)
	}
	block := func(model, length uint16, values map[string]uint16) []uint16 {
		words := make([]uint16, int(length)+2)
		words[0], words[1] = model, length
		key := sunspec.DecoderKey{ModelID: model, ModelLength: length, SchemaRevision: sunspec.ModelsRevisionV1}
		for field, value := range values {
			point, _, ok := registry.FixedPointLayout(key, field)
			if !ok {
				t.Fatalf("model %d has no %s", model, field)
			}
			// The low word of a two-word point is its last one.
			words[point.WordOffset+point.WordWidth-1] = value
		}
		return words
	}
	common := make([]uint16, 67)
	common[0], common[1] = 1, 65
	setSunSpecText(common, 2, 16, "Synthetic maker")
	setSunSpecText(common, 18, 16, "Synthetic product")
	setSunSpecText(common, 42, 8, "3.1.4")
	setSunSpecText(common, 50, 16, "synthetic-a")
	image := append([]uint16{0x5375, 0x6e53}, common...)
	image = append(image, block(103, 50, map[string]uint16{
		"inverter.ac.current.total": 100, "inverter.ac.voltage.phase_a": 230, "inverter.ac.voltage.phase_b": 231,
		"inverter.ac.voltage.phase_c": 232, "inverter.ac.current.phase_a": 3, "inverter.ac.current.phase_b": 4,
		"inverter.ac.current.phase_c": 5, "inverter.ac.power.active": 2500, "inverter.ac.frequency": 50,
		"inverter.operating_state": state, "inverter.events.1": events,
		// An accumulator of zero states no energy and the model requires it.
		"inverter.ac.energy_lifetime": 1234,
	})...)
	image = append(image, block(120, 26, map[string]uint16{
		"der.type": 4, "der.rating.active_power": 1000, "der.scale.active_power_rating": 1,
		"der.rating.apparent_power": 1100, "der.scale.apparent_power_rating": 1,
	})...)
	return append(image, 0xffff, 0)
}

// inverterValues returns the value of each element that names the only inverter
// of a snapshot as its subject.
func inverterValues(t *testing.T, snapshot semreg.Snapshot) map[semreg.DefinitionID]semreg.Value {
	t.Helper()
	var inverter semreg.ResourceID
	for _, resource := range snapshot.Resources {
		if resource.Kind == "resource.inverter" {
			if inverter != "" {
				t.Fatal("two inverters")
			}
			inverter = resource.ResourceID
		}
	}
	values := map[semreg.DefinitionID]semreg.Value{}
	for _, fact := range snapshot.Facts {
		if len(fact.Key.Dimensions) == 1 && fact.Key.Dimensions[0].Value.Text != nil &&
			semreg.ResourceID(*fact.Key.Dimensions[0].Value.Text) == inverter && len(fact.Candidates) == 1 {
			values[fact.Key.FactID] = *fact.Candidates[0].Value
		}
	}
	return values
}

func stateTokens(t *testing.T, values map[semreg.DefinitionID]semreg.Value, element semreg.DefinitionID) []string {
	t.Helper()
	value, ok := values[element]
	if !ok || value.Kind != semreg.ValueSymbols || value.Symbols == nil {
		t.Fatalf("%s = %+v", element, value)
	}
	tokens := []string{}
	for _, symbol := range value.Symbols {
		tokens = append(tokens, symbol.Token)
	}
	return tokens
}

func TestASunSpecInverterShowsItsIdentificationRatingAndStates(t *testing.T) {
	// MPPT with a manual shutdown (bit 6) and an over temperature (bit 7).
	peer := startNativePeer(t, identifiedInverterImage(t, 4, 1<<6|1<<7))
	host := openNativeTestHost(t, t.TempDir(), nativeSunSpecConfig(t, peer, 200*time.Millisecond), nil)
	before := host.snapshot(t)
	values := inverterValues(t, before)
	for element, want := range map[semreg.DefinitionID]string{
		"equipment.identification.vendor_name":       "Synthetic maker",
		"equipment.identification.product_name":      "Synthetic product",
		"equipment.identification.serial_number":     "synthetic-a",
		"equipment.identification.software_revision": "3.1.4",
	} {
		if value := values[element]; value.Text == nil || *value.Text != want {
			t.Fatalf("%s = %+v, want %q", element, value, want)
		}
	}
	rating := values["pv.nameplate.apparent_production_nominal_maximum"].Quantity
	if rating == nil || rating.Unit != "unit.volt_ampere" || rating.Number != (semreg.Decimal{Coefficient: "11", Exponent10: 3}) {
		t.Fatalf("apparent rating = %+v", rating)
	}
	if got := stateTokens(t, values, "pv.status.functional_states"); !slices.Equal(got, []string{"functional_10", "functional_13"}) {
		t.Fatalf("functional states %v", got)
	}
	if got := stateTokens(t, values, "pv.status.failure_states"); !slices.Equal(got, []string{"failure_9"}) {
		t.Fatalf("failure states %v", got)
	}

	// The fault ends and the inverter sleeps: the later sets replace the earlier.
	peer.setImage(identifiedInverterImage(t, 2, 0))
	ctx := managedStepContext(t)
	for {
		values = inverterValues(t, host.snapshot(t))
		if slices.Equal(stateTokens(t, values, "pv.status.failure_states"), []string{}) &&
			slices.Equal(stateTokens(t, values, "pv.status.functional_states"), []string{"functional_8"}) {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("the states stayed: %+v", values)
		case <-time.After(5 * time.Millisecond):
		}
	}
}
