package pv

import (
	"slices"
	"testing"

	"github.com/Project-Helianthus/helianthus-modbusreg/huawei"
	"github.com/Project-Helianthus/helianthus-modbusreg/sunspec"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
)

const nameplateElement semreg.DefinitionID = "pv.nameplate.production_nominal_maximum"

var (
	ratingKey   = sunspec.DecoderKey{ModelID: 120, ModelLength: 26, SchemaRevision: sunspec.ModelsRevisionV1}
	settingsKey = sunspec.DecoderKey{ModelID: 121, ModelLength: 30, SchemaRevision: sunspec.ModelsRevisionV1}
)

// ratingBlock is a model 120 block of a PV device with the given active power
// rating words.
func ratingBlock(t *testing.T, rating, scale uint16) []uint16 {
	t.Helper()
	b := zeros(120, 26)
	for field, value := range map[string]uint16{"der.type": 4, "der.rating.active_power": rating, "der.scale.active_power_rating": scale} {
		p, _, ok := registry(t).FixedPointLayout(ratingKey, field)
		if !ok {
			t.Fatalf("model 120 has no %s", field)
		}
		b[p.WordOffset] = value
	}
	return b
}

// capacityBlock is a model 702 block with the given rating; its maximum power
// setting differs from the rating, so that a setting cannot pass for it.
func capacityBlock(t *testing.T, rating, scale uint16) []uint16 {
	t.Helper()
	return derBlock(t, 702, 50, map[string][]uint16{"WMaxRtg": {rating}, "W_SF": {scale}, "WMax": {7}})
}

func integerInverter(t *testing.T) []uint16 {
	t.Helper()
	return inverterBlock(t, 103, integerValues(103, nil))
}

func sunSpecPublication(t *testing.T, blocks ...[]uint16) Publication {
	t.Helper()
	return publish(t, testConfig(), Input{SunSpec: []SunSpecUnit{{Unit: 1, Snapshot: chain(t, 1, blocks...)}}})
}

// otherFacts lists every published fact except the two nameplate ratings,
// without the resource ids.
func otherFacts(t *testing.T, p Publication) []string {
	t.Helper()
	var out []string
	for _, f := range p.Facts {
		if f.Candidate.Key.FactID != nameplateElement && f.Candidate.Key.FactID != apparentElement {
			out = append(out, describe(t, f))
		}
	}
	slices.Sort(out)
	return out
}

func requireNameplate(t *testing.T, p Publication, watts string) {
	t.Helper()
	inverters := p.inverters()
	if len(inverters) != 1 || len(p.factsOf(nameplateElement)) != 1 {
		t.Fatalf("%d inverters, %d nameplate facts", len(inverters), len(p.factsOf(nameplateElement)))
	}
	requireQuantity(t, p, nameplateElement, string(inverters[0].Ref.ID), "unit.watt", watts)
	f := p.factsOf(nameplateElement)[0]
	if f.Candidate.Key.Dimensions[0].ID != "pv.dimension.inverter" {
		t.Fatalf("dimension %s", f.Candidate.Key.Dimensions[0].ID)
	}
}

func TestTheNameplateRatingIsPublishedWithItsScale(t *testing.T) {
	common := commonBlock("Maker", "Model", "SN-1")
	for _, tc := range []struct {
		rating, scale uint16
		watts         string
	}{{1234, 1, "12340"}, {50000, 0, "50000"}, {12345, 0xffff, "1234.5"}} {
		requireNameplate(t, sunSpecPublication(t, common, integerInverter(t), ratingBlock(t, tc.rating, tc.scale)), tc.watts)
	}
	capacity := derCommonBlock("Maker", "Model", "SN-2")
	requireNameplate(t, sunSpecPublication(t, capacity, integerInverter(t), capacityBlock(t, 500, 1)), "5000")
	requireNameplate(t, sunSpecPublication(t, capacity, integerInverter(t), capacityBlock(t, 12345, 0xffff)), "1234.5")
}

func TestAChainWithBothRatingModelsPublishesOneValue(t *testing.T) {
	pub := sunSpecPublication(t, derCommonBlock("Maker", "Model", "SN-1"), integerInverter(t), ratingBlock(t, 600, 1), capacityBlock(t, 500, 1))
	requireNameplate(t, pub, "6000")
	// the first model that states a rating supplies it
	pub = sunSpecPublication(t, derCommonBlock("Maker", "Model", "SN-1"), integerInverter(t), ratingBlock(t, 0xffff, 1), capacityBlock(t, 500, 1))
	requireNameplate(t, pub, "5000")
}

func TestAnUnstatedRatingPublishesNoValueAndKeepsEveryOtherValue(t *testing.T) {
	common := commonBlock("Maker", "Model", "SN-1")
	settings := zeros(121, 30)
	p, _, ok := registry(t).FixedPointLayout(settingsKey, "der.settings.max_active_power")
	if !ok {
		t.Fatal("model 121 has no maximum power")
	}
	settings[p.WordOffset] = 999
	want := otherFacts(t, sunSpecPublication(t, common, integerInverter(t), settings))
	for name, blocks := range map[string][][]uint16{
		"no rating model":           {common, integerInverter(t), settings},
		"rating not implemented":    {common, integerInverter(t), settings, ratingBlock(t, 0xffff, 1)},
		"rating scale not provided": {common, integerInverter(t), settings, ratingBlock(t, 1234, 0x8000)},
	} {
		pub := sunSpecPublication(t, blocks...)
		pub.absent(t, nameplateElement)
		if got := otherFacts(t, pub); !slices.Equal(got, want) {
			t.Fatalf("%s: facts %v, want %v", name, got, want)
		}
	}
	capacity := derCommonBlock("Maker", "Model", "SN-2")
	want = otherFacts(t, sunSpecPublication(t, capacity, integerInverter(t)))
	for name, block := range map[string][]uint16{"rating not implemented": capacityBlock(t, 0xffff, 1), "rating scale not provided": capacityBlock(t, 500, 0x8000)} {
		pub := sunSpecPublication(t, capacity, integerInverter(t), block)
		pub.absent(t, nameplateElement)
		if got := otherFacts(t, pub); !slices.Equal(got, want) {
			t.Fatalf("%s: facts %v, want %v", name, got, want)
		}
	}
}

func TestEachSunSpecInverterKeepsItsOwnRating(t *testing.T) {
	pub := sunSpecPublication(t, commonBlock("Maker", "Model", "SN-A"), integerInverter(t), ratingBlock(t, 100, 1),
		commonBlock("Maker", "Model", "SN-B"), integerInverter(t), ratingBlock(t, 200, 1))
	values := map[semreg.DefinitionID]bool{}
	subjects := map[string]string{}
	for _, f := range pub.factsOf(nameplateElement) {
		n, err := ratOf(f.Candidate.Value.Quantity.Number)
		if err != nil {
			t.Fatal(err)
		}
		subjects[*f.Candidate.Key.Dimensions[0].Value.Text] = n.RatString()
		values[semreg.DefinitionID(n.RatString())] = true
	}
	if len(subjects) != 2 || !values["1000"] || !values["2000"] {
		t.Fatalf("ratings by inverter %v", subjects)
	}
}

func rating(prefix, name string, coefficient int64) huawei.SUN2000Fact {
	return fact(prefix+name, "kW", "", coefficient, -3)
}

func TestTheHuaweiNameplateIsTheMaximumActivePowerElseTheRatedPower(t *testing.T) {
	const unimplemented = 0xffffffff
	for _, prefix := range []string{"huawei.sun2000.m1.", "huawei.sun2000.m3.", "huawei.sun2000.mc."} {
		for name, tc := range map[string]struct {
			facts []huawei.SUN2000Fact
			watts string
		}{
			"both":                {[]huawei.SUN2000Fact{rating(prefix, "rated_power", 100000), rating(prefix, "active_limit", 110000)}, "110000"},
			"maximum first":       {[]huawei.SUN2000Fact{rating(prefix, "active_limit", 8800), rating(prefix, "rated_power", 8000)}, "8800"},
			"rated only":          {[]huawei.SUN2000Fact{rating(prefix, "rated_power", 8000)}, "8000"},
			"maximum unanswered":  {[]huawei.SUN2000Fact{{Key: prefix + "active_limit", Unit: "kW", Availability: huawei.FactUnknown}, rating(prefix, "rated_power", 8000)}, "8000"},
			"maximum not defined": {[]huawei.SUN2000Fact{rating(prefix, "active_limit", unimplemented), rating(prefix, "rated_power", 8000)}, "8000"},
			"neither defined":     {[]huawei.SUN2000Fact{rating(prefix, "active_limit", unimplemented), rating(prefix, "rated_power", unimplemented)}, ""},
			"neither read":        {nil, ""},
		} {
			pub := childOf(t, append([]huawei.SUN2000Fact{fact(prefix+"frequency", "Hz", "", 5000, -2)}, tc.facts...)...)
			inv := string(pub.node(t, kindInverter, "instance.synthetic/1#1").ID)
			requireQuantity(t, pub, "pv.ac.frequency", inv, "unit.hertz", "50")
			if tc.watts == "" {
				pub.absent(t, nameplateElement)
				continue
			}
			if got := len(pub.factsOf(nameplateElement)); got != 1 {
				t.Fatalf("%s %s: %d nameplate facts", prefix, name, got)
			}
			requireQuantity(t, pub, nameplateElement, inv, "unit.watt", tc.watts)
		}
	}
}

func TestEachInverterOfAHuaweiPlantPublishesItsNameplate(t *testing.T) {
	first := dongleChild(t, 1, map[uint16][]uint16{32064: pairWords(4500)})
	first.Ratings = []huawei.SUN2000Fact{rating("huawei.sun2000.m1.", "active_limit", 8800)}
	second := dongleChild(t, 2, map[uint16][]uint16{32064: pairWords(1500)})
	second.Ratings = []huawei.SUN2000Fact{rating("huawei.sun2000.m1.", "rated_power", 6000)}
	pub := publish(t, testConfig(), Input{Huawei: []huawei.ProviderCycle{dongleCycle(huawei.ProviderPathSDongle, first, second)}})
	for slot, watts := range map[string]string{"instance.synthetic/1#1": "8800", "instance.synthetic/2#1": "6000"} {
		requireQuantity(t, pub, nameplateElement, string(pub.node(t, kindInverter, slot).ID), "unit.watt", watts)
	}
}
