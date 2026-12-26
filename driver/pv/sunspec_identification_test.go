package pv

import (
	"slices"
	"strings"
	"testing"

	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/packs/equipment"
)

const (
	vendorNameElement       semreg.DefinitionID = "equipment.identification.vendor_name"
	productNameElement      semreg.DefinitionID = "equipment.identification.product_name"
	serialNumberElement     semreg.DefinitionID = "equipment.identification.serial_number"
	softwareRevisionElement semreg.DefinitionID = "equipment.identification.software_revision"
	apparentElement         semreg.DefinitionID = "pv.nameplate.apparent_production_nominal_maximum"
	functionalElement       semreg.DefinitionID = "pv.status.functional_states"
	failureElement          semreg.DefinitionID = "pv.status.failure_states"
)

var identificationElements = []semreg.DefinitionID{vendorNameElement, productNameElement, serialNumberElement, softwareRevisionElement}

// identifiedBlock is a V1 Common model with the four identification texts.
func identifiedBlock(maker, model, version, serial string) []uint16 {
	b := commonBlock(maker, model, serial)
	clear(b[42:50])
	copy(b[42:50], stringWords(version, 8))
	return b
}

// textsOf lists the texts of one identification element by its subject, and
// checks each fact against the equipment pack.
func textsOf(t *testing.T, p Publication, element semreg.DefinitionID) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, f := range p.factsOf(element) {
		key, value := f.Candidate.Key, f.Candidate.Value
		if err := equipment.New().ValidateFact(key, value); err != nil {
			t.Fatalf("%s is not a fact of the equipment pack: %v", element, err)
		}
		if len(key.Dimensions) != 1 || key.Dimensions[0].ID != "equipment.dimension.unit" || value.Text == nil {
			t.Fatalf("%s: dimensions %+v, value %+v", element, key.Dimensions, value)
		}
		subject := *key.Dimensions[0].Value.Text
		if subject != string(f.Node.ID) {
			t.Fatalf("%s: subject %s on node %s", element, subject, f.Node.ID)
		}
		out[subject] = *value.Text
	}
	return out
}

func requireIdentity(t *testing.T, p Publication, inverter string, want map[semreg.DefinitionID]string) {
	t.Helper()
	for _, element := range identificationElements {
		got, ok := textsOf(t, p, element)[inverter]
		if expected, stated := want[element]; ok != stated || got != expected {
			t.Fatalf("%s on %s: %q present=%v, want %q present=%v", element, inverter, got, ok, expected, stated)
		}
	}
}

func TestTheCommonModelIdentifiesTheInverter(t *testing.T) {
	for _, model := range []uint16{103, 113} {
		block := inverterBlock(t, 103, integerValues(103, nil))
		if model == 113 {
			block = inverterBlock(t, 113, floatValues(113, nil))
		}
		pub := sunSpecPublication(t, identifiedBlock("Maker", "Product", "2.5.1", "SN-1"), block)
		invs := pub.inverters()
		if len(invs) != 1 {
			t.Fatalf("model %d: %d inverters", model, len(invs))
		}
		requireIdentity(t, pub, string(invs[0].Ref.ID), map[semreg.DefinitionID]string{
			vendorNameElement: "Maker", productNameElement: "Product", serialNumberElement: "SN-1", softwareRevisionElement: "2.5.1",
		})
		for _, element := range identificationElements {
			if len(pub.factsOf(element)) != 1 {
				t.Fatalf("%s: %d facts", element, len(pub.factsOf(element)))
			}
		}
	}
}

// Each text is left out on its own: unimplemented (all zero words), the stated
// empty string, and a string of spaces. The Common model requires its maker,
// product and serial number: with one of them unimplemented the chain is not
// admitted and publishes no text at all.
func TestAnEmptyOrUnimplementedTextPublishesNothing(t *testing.T) {
	fields := []struct {
		element    semreg.DefinitionID
		start, end int
		required   bool
	}{{vendorNameElement, 2, 18, true}, {productNameElement, 18, 34, true}, {softwareRevisionElement, 42, 50, false}, {serialNumberElement, 50, 66, true}}
	for _, field := range fields {
		for name, fill := range map[string]func([]uint16){
			"unimplemented": func(words []uint16) { clear(words) },
			"empty":         func(words []uint16) { clear(words); words[0] = 0x0080 },
			"spaces":        func(words []uint16) { clear(words); words[0], words[1] = 0x2020, 0x2020 },
		} {
			common := identifiedBlock("Maker", "Product", "2.5.1", "SN-1")
			fill(common[field.start:field.end])
			pub := sunSpecPublication(t, common, integerInverter(t))
			invs := pub.inverters()
			if name == "unimplemented" && field.required {
				for _, element := range identificationElements {
					pub.absent(t, element)
				}
				continue
			}
			if len(invs) != 1 {
				t.Fatalf("%s %s: %d inverters", name, field.element, len(invs))
			}
			want := map[semreg.DefinitionID]string{
				vendorNameElement: "Maker", productNameElement: "Product", serialNumberElement: "SN-1", softwareRevisionElement: "2.5.1",
			}
			delete(want, field.element)
			requireIdentity(t, pub, string(invs[0].Ref.ID), want)
		}
	}
}

// A text with a control character, or one that is not NFC, is withheld with its
// reason. Every other fact of that inverter and of its sibling stays.
func TestARefusedTextIsWithheldAndRemovesNoOtherFact(t *testing.T) {
	publish := func(t *testing.T, first []uint16) Publication {
		return sunSpecPublication(t, first, integerInverter(t),
			identifiedBlock("Maker B", "Product B", "2.0", "SN-B"), integerInverter(t))
	}
	clean := publish(t, identifiedBlock("Maker", "Product", "2.5.1", "SN-1"))
	for name, tc := range map[string]struct {
		common  []uint16
		element semreg.DefinitionID
		field   string
	}{
		"control in optional version": {identifiedBlock("Maker", "Product", "2.5\x01", "SN-1"), softwareRevisionElement, "device.version"},
		"non-NFC optional version":    {identifiedBlock("Maker", "Product", "e\u0301", "SN-1"), softwareRevisionElement, "device.version"},
		"control in required maker":   {identifiedBlock("Mak\x01r", "Product", "2.5.1", "SN-1"), vendorNameElement, "device.manufacturer"},
		"control in required model":   {identifiedBlock("Maker", "Prod\x01ct", "2.5.1", "SN-1"), productNameElement, "device.model"},
		"control in required serial":  {identifiedBlock("Maker", "Product", "2.5.1", "SN\x011"), serialNumberElement, "device.serial"},
	} {
		t.Run(name, func(t *testing.T) {
			pub := publish(t, tc.common)
			if len(pub.inverters()) != 2 || len(pub.Facts) != len(clean.Facts)-1 {
				t.Fatalf("%d inverters, %d facts, want 2 and %d", len(pub.inverters()), len(pub.Facts), len(clean.Facts)-1)
			}
			if got := len(pub.factsOf(tc.element)); got != 1 {
				t.Fatalf("%d facts of %s, want only the sibling's", got, tc.element)
			}
			var listed []string
			for _, w := range pub.Withheld {
				if w.Reason == reasonTextRefused {
					listed = append(listed, w.Path)
				}
			}
			if len(listed) != 1 || !strings.HasSuffix(listed[0], "."+tc.field) {
				t.Fatalf("withheld texts %v, want one for %s", listed, tc.field)
			}
		})
	}
}

func TestTwoInvertersOfOneChainHaveTheirOwnIdentification(t *testing.T) {
	pub := sunSpecPublication(t,
		identifiedBlock("Maker A", "Product A", "1.0", "SN-A"), integerInverter(t),
		identifiedBlock("Maker B", "Product B", "2.0", "SN-B"), integerInverter(t))
	if len(pub.inverters()) != 2 {
		t.Fatalf("%d inverters", len(pub.inverters()))
	}
	serials := textsOf(t, pub, serialNumberElement)
	seen := map[string]bool{}
	for _, inverter := range pub.inverters() {
		id := string(inverter.Ref.ID)
		letter := strings.TrimPrefix(serials[id], "SN-")
		version := map[string]string{"A": "1.0", "B": "2.0"}[letter]
		requireIdentity(t, pub, id, map[semreg.DefinitionID]string{
			vendorNameElement: "Maker " + letter, productNameElement: "Product " + letter,
			serialNumberElement: "SN-" + letter, softwareRevisionElement: version,
		})
		seen[letter] = true
	}
	if !seen["A"] || !seen["B"] {
		t.Fatalf("serials %v", serials)
	}
}

// apparentRatingBlock is a model 120 block with both ratings.
func apparentRatingBlock(t *testing.T, rating, scale uint16) []uint16 {
	t.Helper()
	b := ratingBlock(t, 700, 1)
	for field, value := range map[string]uint16{"der.rating.apparent_power": rating, "der.scale.apparent_power_rating": scale} {
		p, _, ok := registry(t).FixedPointLayout(ratingKey, field)
		if !ok {
			t.Fatalf("model 120 has no %s", field)
		}
		b[p.WordOffset] = value
	}
	return b
}

// apparentCapacityBlock is a model 702 block whose maximum apparent power
// setting differs from its rating.
func apparentCapacityBlock(t *testing.T, rating, scale uint16) []uint16 {
	t.Helper()
	return derBlock(t, 702, 50, map[string][]uint16{"WMaxRtg": {600}, "W_SF": {1}, "VAMaxRtg": {rating}, "VA_SF": {scale}, "VAMax": {7}})
}

func requireApparent(t *testing.T, p Publication, voltAmpere string) {
	t.Helper()
	inverters := p.inverters()
	if len(inverters) != 1 || len(p.factsOf(apparentElement)) != 1 {
		t.Fatalf("%d inverters, %d apparent ratings", len(inverters), len(p.factsOf(apparentElement)))
	}
	requireQuantity(t, p, apparentElement, string(inverters[0].Ref.ID), "unit.volt_ampere", voltAmpere)
}

func TestTheApparentRatingIsPublishedWithItsScale(t *testing.T) {
	common := commonBlock("Maker", "Model", "SN-1")
	capacity := derCommonBlock("Maker", "Model", "SN-2")
	for _, tc := range []struct {
		rating, scale uint16
		voltAmpere    string
	}{{1234, 1, "12340"}, {50000, 0, "50000"}, {12345, 0xffff, "1234.5"}} {
		requireApparent(t, sunSpecPublication(t, common, integerInverter(t), apparentRatingBlock(t, tc.rating, tc.scale)), tc.voltAmpere)
		requireApparent(t, sunSpecPublication(t, capacity, integerInverter(t), apparentCapacityBlock(t, tc.rating, tc.scale)), tc.voltAmpere)
	}
}

func TestTheFirstModelThatStatesAnApparentRatingSuppliesIt(t *testing.T) {
	common := derCommonBlock("Maker", "Model", "SN-1")
	requireApparent(t, sunSpecPublication(t, common, integerInverter(t), apparentRatingBlock(t, 800, 1), apparentCapacityBlock(t, 500, 1)), "8000")
	requireApparent(t, sunSpecPublication(t, common, integerInverter(t), apparentCapacityBlock(t, 500, 1), apparentRatingBlock(t, 800, 1)), "5000")
	requireApparent(t, sunSpecPublication(t, common, integerInverter(t), apparentRatingBlock(t, 0xffff, 1), apparentCapacityBlock(t, 500, 1)), "5000")
}

// A model 702 that states no active power rating still states its apparent one.
func TestTheCapacityModelStatesTheApparentRatingWithoutAnActiveOne(t *testing.T) {
	block := derBlock(t, 702, 50, map[string][]uint16{"WMaxRtg": {0xffff}, "W_SF": {1}, "VAMaxRtg": {500}, "VA_SF": {1}})
	pub := sunSpecPublication(t, derCommonBlock("Maker", "Model", "SN-1"), integerInverter(t), block)
	requireApparent(t, pub, "5000")
	pub.absent(t, nameplateElement)
}

func TestAnUnstatedApparentRatingPublishesNoValue(t *testing.T) {
	common := commonBlock("Maker", "Model", "SN-1")
	capacity := derCommonBlock("Maker", "Model", "SN-2")
	for name, blocks := range map[string][][]uint16{
		"no rating model":        {common, integerInverter(t)},
		"120 not implemented":    {common, integerInverter(t), apparentRatingBlock(t, 0xffff, 1)},
		"120 scale not provided": {common, integerInverter(t), apparentRatingBlock(t, 1234, 0x8000)},
		"702 not implemented":    {capacity, integerInverter(t), apparentCapacityBlock(t, 0xffff, 1)},
		"702 scale not provided": {capacity, integerInverter(t), apparentCapacityBlock(t, 500, 0x8000)},
	} {
		pub := sunSpecPublication(t, blocks...)
		if got := pub.factsOf(apparentElement); len(got) != 0 {
			t.Fatalf("%s: %d apparent ratings %+v", name, len(got), got[0].Candidate.Value.Quantity)
		}
	}
}

func TestEachInverterKeepsItsOwnApparentRating(t *testing.T) {
	pub := sunSpecPublication(t, commonBlock("Maker", "Model", "SN-A"), integerInverter(t), apparentRatingBlock(t, 100, 1),
		commonBlock("Maker", "Model", "SN-B"), integerInverter(t), apparentRatingBlock(t, 200, 1))
	serials := textsOf(t, pub, serialNumberElement)
	for _, inverter := range pub.inverters() {
		id := string(inverter.Ref.ID)
		want := map[string]string{"SN-A": "1000", "SN-B": "2000"}[serials[id]]
		requireQuantity(t, pub, apparentElement, id, "unit.volt_ampere", want)
	}
	if len(pub.factsOf(apparentElement)) != 2 {
		t.Fatalf("%d apparent ratings", len(pub.factsOf(apparentElement)))
	}
}

// requireStates checks that a symbol set is published once on the only
// inverter, with exactly the given tokens. No token is the empty set.
func requireStates(t *testing.T, p Publication, element semreg.DefinitionID, tokens ...string) {
	t.Helper()
	inverters := p.inverters()
	if len(inverters) != 1 || len(p.factsOf(element)) != 1 {
		t.Fatalf("%d inverters, %d facts of %s", len(inverters), len(p.factsOf(element)), element)
	}
	f, ok := p.find(element, string(inverters[0].Ref.ID))
	if !ok {
		t.Fatalf("no %s on the inverter", element)
	}
	value := f.Candidate.Value
	if value.Kind != semreg.ValueSymbols || value.Symbols == nil {
		t.Fatalf("%s is not a symbol set: %+v", element, value)
	}
	var got []string
	for _, s := range value.Symbols {
		if s.Namespace != element || !s.Known {
			t.Fatalf("%s: symbol %+v", element, s)
		}
		got = append(got, s.Token)
	}
	slices.Sort(tokens)
	if !slices.Equal(got, tokens) {
		t.Fatalf("%s: %v, want %v", element, got, tokens)
	}
	requireInPack(t, f)
}

func stateBlock(t *testing.T, model uint16, state uint16, events uint32) []uint16 {
	t.Helper()
	extra := map[string][]uint16{"inverter.operating_state": {state}, "inverter.events.1": accumulator(events)}
	if model >= 111 {
		return inverterBlock(t, model, floatValues(model, extra))
	}
	return inverterBlock(t, model, integerValues(model, extra))
}

func TestEachOperatingStateGivesItsFunctionalState(t *testing.T) {
	for _, tc := range []struct {
		name       string
		state      uint16
		functional []string
	}{
		{"OFF", 1, nil}, {"SLEEPING", 2, []string{"functional_8"}}, {"STARTING", 3, []string{"functional_9"}},
		{"MPPT", 4, []string{"functional_10"}}, {"THROTTLED", 5, []string{"functional_11"}},
		{"SHUTTING_DOWN", 6, []string{"functional_12"}}, {"FAULT", 7, nil}, {"STANDBY", 8, nil},
	} {
		for _, model := range []uint16{101, 102, 103, 111, 112, 113} {
			pub := sunSpecPublication(t, commonBlock("Maker", "Model", "SN-1"), stateBlock(t, model, tc.state, 0))
			t.Run(tc.name, func(t *testing.T) {
				requireStates(t, pub, functionalElement, tc.functional...)
				requireStates(t, pub, failureElement)
			})
		}
	}
}

// Each bit of event word 1 gives the element the table names, or stays a native
// point with its reason. pv.status.fault keeps its bits.
func TestEachBitOfEventWordOne(t *testing.T) {
	const native = "grid_disconnect_states_no_fault_of_the_grid"
	fault := []uint{0, 1, 7, 8, 9, 10, 11, 15}
	for _, tc := range []struct {
		bit                 uint
		name                string
		failure, functional string
		native              string
	}{
		{0, "GROUND_FAULT", "failure_5", "", ""},
		{1, "DC_OVER_VOLT", "failure_15", "", ""},
		{2, "AC_DISCONNECT", "failure_6", "", ""},
		{3, "DC_DISCONNECT", "failure_7", "", ""},
		{4, "GRID_DISCONNECT", "", "", native},
		{5, "CABINET_OPEN", "failure_8", "", ""},
		{6, "MANUAL_SHUTDOWN", "", "functional_13", ""},
		{7, "OVER_TEMP", "failure_9", "", ""},
		{8, "OVER_FREQUENCY", "failure_11", "", ""},
		{9, "UNDER_FREQUENCY", "failure_12", "", ""},
		{10, "AC_OVER_VOLT", "failure_13", "", ""},
		{11, "AC_UNDER_VOLT", "failure_14", "", ""},
		{12, "BLOWN_STRING_FUSE", "failure_3", "", ""},
		{13, "UNDER_TEMP", "failure_10", "", ""},
		{14, "MEMORY_LOSS", "failure_18", "", ""},
		{15, "HW_TEST_FAILURE", "failure_17", "", ""},
	} {
		for _, model := range []uint16{103, 113} {
			t.Run(tc.name, func(t *testing.T) {
				pub := sunSpecPublication(t, commonBlock("Maker", "Model", "SN-1"), stateBlock(t, model, 4, 1<<tc.bit))
				var failure []string
				if tc.failure != "" {
					failure = []string{tc.failure}
				}
				functional := []string{"functional_10"}
				if tc.functional != "" {
					functional = append(functional, tc.functional)
				}
				requireStates(t, pub, failureElement, failure...)
				requireStates(t, pub, functionalElement, functional...)
				var reasons []string
				for _, w := range pub.Withheld {
					if strings.Contains(w.Path, ".inverter.events.1") {
						reasons = append(reasons, w.Reason)
					}
				}
				var want []string
				if tc.native != "" {
					want = []string{tc.native}
				}
				if !slices.Equal(reasons, want) {
					t.Fatalf("native event reasons %v, want %v", reasons, want)
				}
				inv := string(pub.inverters()[0].Ref.ID)
				token := "clear"
				if slices.Contains(fault, tc.bit) {
					token = "present"
				}
				requireSymbol(t, pub, "pv.status.fault", inv, token)
				requireSymbol(t, pub, "pv.status.operating", inv, "generating")
				requireSymbol(t, pub, "pv.status.derating", inv, "clear")
			})
		}
	}
}

func TestEveryBitOfEventWordOneTogether(t *testing.T) {
	pub := sunSpecPublication(t, commonBlock("Maker", "Model", "SN-1"), stateBlock(t, 103, 7, 0xffff))
	requireStates(t, pub, failureElement, "failure_3", "failure_5", "failure_6", "failure_7", "failure_8", "failure_9", "failure_10",
		"failure_11", "failure_12", "failure_13", "failure_14", "failure_15", "failure_17", "failure_18")
	requireStates(t, pub, functionalElement, "functional_13")
}

// An event word the device does not implement, or that sets a bit the model
// does not define, gives no set. The inverter model is then not admitted; a
// DER measurement of the same device still publishes the inverter.
func TestAnEventWordThatIsNotImplementedGivesNoSet(t *testing.T) {
	for name, events := range map[string]uint32{"not implemented": 0xffffffff, "undefined bit": 1 << 16} {
		measurement := derBlock(t, 701, 153, map[string][]uint16{"ACType": {2}})
		pub := sunSpecPublication(t, derCommonBlock("Maker", "Model", "SN-1"), stateBlock(t, 103, 4, events), measurement)
		if len(pub.inverters()) != 1 {
			t.Fatalf("%s: %d inverters", name, len(pub.inverters()))
		}
		pub.absent(t, failureElement)
		pub.absent(t, functionalElement)
		if len(textsOf(t, pub, serialNumberElement)) != 1 {
			t.Fatalf("%s: the inverter lost its identification", name)
		}
	}
}

func TestEachInverterOfOneChainHasItsOwnStateSets(t *testing.T) {
	pub := sunSpecPublication(t, commonBlock("Maker", "Model", "SN-A"), stateBlock(t, 103, 2, 1<<0),
		commonBlock("Maker", "Model", "SN-B"), stateBlock(t, 103, 3, 1<<1))
	serials := textsOf(t, pub, serialNumberElement)
	want := map[string][2]string{"SN-A": {"functional_8", "failure_5"}, "SN-B": {"functional_9", "failure_15"}}
	for _, inverter := range pub.inverters() {
		id := string(inverter.Ref.ID)
		for element, token := range map[semreg.DefinitionID]string{functionalElement: want[serials[id]][0], failureElement: want[serials[id]][1]} {
			f, ok := pub.find(element, id)
			if !ok || len(f.Candidate.Value.Symbols) != 1 || f.Candidate.Value.Symbols[0].Token != token {
				t.Fatalf("%s on %s: %+v, want %s", element, serials[id], f.Candidate.Value, token)
			}
		}
	}
	if len(pub.factsOf(functionalElement)) != 2 || len(pub.factsOf(failureElement)) != 2 {
		t.Fatalf("%d functional and %d failure sets", len(pub.factsOf(functionalElement)), len(pub.factsOf(failureElement)))
	}
}
