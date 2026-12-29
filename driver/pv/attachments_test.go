package pv

import (
	"reflect"
	"testing"

	"github.com/Project-Helianthus/helianthus-modbusreg/huawei"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func storageNode(id semreg.ResourceID) driver.NodeRef {
	return driver.NodeRef{Bridge: "bridge.synthetic", ID: id}
}

// attach publishes the input and attaches the given storage to it.
func attach(t *testing.T, cfg Config, in Input, attached ...Attachment) Publication {
	t.Helper()
	p := testPublisher(t, cfg)
	in.Template = template()
	pub, err := p.Publish(in)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Attach(&pub, attached...); err != nil {
		t.Fatal(err)
	}
	return pub
}

func linksOf(links []driver.LinkClaim, typ semreg.DefinitionRef) map[driver.NodeRef][]driver.NodeRef {
	out := map[driver.NodeRef][]driver.NodeRef{}
	for _, link := range links {
		if link.Key.Type == typ {
			out[link.Key.From] = append(out[link.Key.From], link.Key.To)
		}
	}
	return out
}

func twoInverterChain(t *testing.T, unit uint8) Input {
	t.Helper()
	return Input{SunSpec: []SunSpecUnit{{Unit: unit, Snapshot: chain(t, unit,
		commonBlock(" ", "Model", "SN-A"), inverterBlock(t, 103, integerValues(103, nil)),
		commonBlock(" ", "Model", "SN-B"), inverterBlock(t, 103, integerValues(103, nil)))}}}
}

// An attachment names its place by unit and position. Each inverter takes only
// the attachments of its own place, and a storage at any other place takes none.
func TestAttachCouplesStorageToTheInverterOfItsPlace(t *testing.T) {
	pub := publish(t, testConfig(), twoInverterChain(t, 1))
	if len(pub.placed) != 2 || pub.placed[0].position == pub.placed[1].position {
		t.Fatalf("placed inverters %+v", pub.placed)
	}
	first, second := pub.placed[0].position, pub.placed[1].position
	pub = attach(t, testConfig(), twoInverterChain(t, 1),
		Attachment{Unit: 1, Position: first, Node: storageNode("battery-a")},
		Attachment{Unit: 1, Position: first, Node: storageNode("interface-a")},
		Attachment{Unit: 1, Position: second, Node: storageNode("battery-b")},
		Attachment{Unit: 1, Position: second + 1, Node: storageNode("other-position")},
		Attachment{Unit: 2, Position: first, Node: storageNode("other-unit")},
	)
	got := linksOf(pub.Links, storageCouplingRef())
	want := map[driver.NodeRef][]driver.NodeRef{
		pub.placed[0].node: {storageNode("battery-a"), storageNode("interface-a")},
		pub.placed[1].node: {storageNode("battery-b")},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("couplings %v, want %v", got, want)
	}
	arrays := linksOf(pub.Links, pvDef(relInverterArray))
	a, b := arrays[pub.placed[0].node], arrays[pub.placed[1].node]
	if len(a) != 1 || len(b) != 1 || a[0] == b[0] {
		t.Fatalf("arrays %v, want one of its own for each inverter", arrays)
	}
}

func TestAttachWithoutASystemOrStorageAddsNothing(t *testing.T) {
	cfg := testConfig()
	cfg.System = ""
	in := twoInverterChain(t, 1)
	if plain, attached := publish(t, cfg, in), attach(t, cfg, in); !reflect.DeepEqual(plain, attached) {
		t.Fatal("a publication without a configured system or storage changed")
	}
}

func TestAttachKeepsDongleFamilyClaimsApart(t *testing.T) {
	in := Input{Huawei: []huawei.ProviderCycle{dongleCycle(huawei.ProviderPathSmartLogger, dongleChild(t, 1, nil), dongleChild(t, 2, nil))}}
	pub := attach(t, testConfig(), in, Attachment{Unit: 2, Node: storageNode("battery-b")}, Attachment{Unit: 1, Node: storageNode("battery-a")})
	if len(pub.Links) != 0 {
		t.Fatalf("SunSpec links %v", pub.Links)
	}
	one, two := pub.node(t, kindInverter, "instance.synthetic/1#1"), pub.node(t, kindInverter, "instance.synthetic/2#1")
	want := map[driver.NodeRef][]driver.NodeRef{one: {storageNode("battery-a")}, two: {storageNode("battery-b")}}
	if got := linksOf(pub.DongleLinks, storageCouplingRef()); !reflect.DeepEqual(got, want) {
		t.Fatalf("couplings %v, want %v", got, want)
	}
	for inverter, arrays := range linksOf(pub.DongleLinks, pvDef(relInverterArray)) {
		if len(arrays) != 1 || pub.HuaweiChildUnit(arrays[0].ID) != pub.HuaweiChildUnit(inverter.ID) {
			t.Fatalf("the array of unit %d has unit %d", pub.HuaweiChildUnit(inverter.ID), pub.HuaweiChildUnit(arrays[0].ID))
		}
	}
}

// The core relation carries the core owner; the pack relation its pack.
func TestRelationsCarryTheirOwnerAndBasis(t *testing.T) {
	in := Input{SunSpec: []SunSpecUnit{{Unit: 1, Snapshot: chain(t, 1, commonBlock("Maker", "Model", "SN-1"), inverterBlock(t, 103, integerValues(103, nil)))}}}
	position := publish(t, testConfig(), in).placed[0].position
	pub := attach(t, testConfig(), in, Attachment{Unit: 1, Position: position, Node: storageNode("battery-a")})
	inverter := pub.placed[0].node.ID
	relations := pub.Relations("source.a", "epoch.a", func(id semreg.ResourceID) semreg.NativeBindingID { return semreg.NativeBindingID("binding." + id) })
	if len(relations) != 2 {
		t.Fatalf("relations %+v", relations)
	}
	array, coupling := relations[0], relations[1]
	if array.Definition != semreg.PackElement(pvDef("pv.relation.inverter_array")) || array.BasisClass != semreg.RelationConfiguration ||
		array.Origin.Kind != semreg.OriginOperator || array.Origin.BindingID != nil || array.Basis[0].Kind != "evidence.configuration" ||
		array.To != pub.node(t, kindArray, "plant-1/"+pub.placed[0].slot).ID {
		t.Fatalf("array relation %+v", array)
	}
	if coupling.Definition != semreg.CoreElement("relation.storage_coupling", "1.0.0") || coupling.BasisClass != semreg.RelationGateRule ||
		coupling.Origin.Kind != semreg.OriginNativeObservation || *coupling.Origin.SourceID != "source.a" || *coupling.Origin.SourceEpochID != "epoch.a" ||
		*coupling.Origin.BindingID != semreg.NativeBindingID("binding."+inverter) || coupling.Basis[0].Kind != "evidence.gate_rule" || coupling.To != "battery-a" {
		t.Fatalf("coupling %+v", coupling)
	}
	for _, relation := range relations {
		if relation.From != inverter || relation.State != semreg.LinkQualified {
			t.Fatalf("relation %+v", relation)
		}
		if err := relation.Validate(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRelateStatesAGateRuleOnTheInverter(t *testing.T) {
	for _, tc := range []struct {
		relation semreg.DefinitionID
		inverter semreg.ResourceID
	}{
		{"pv.relation.system_inverter", "to"},
		{"pv.relation.inverter_input", "from"},
		{"pv.relation.inverter_phase", "from"},
	} {
		var pub Publication
		pub.Relate(tc.relation, storageNode("from"), storageNode("to"), "a_rule")
		relations := pub.TopologyRelations("source.a", "epoch.a", func(id semreg.ResourceID) semreg.NativeBindingID { return semreg.NativeBindingID("binding." + id) })
		if len(relations) != 1 {
			t.Fatalf("%s: relations %+v", tc.relation, relations)
		}
		got := relations[0]
		if err := got.Validate(); err != nil {
			t.Fatal(err)
		}
		if got.Definition != semreg.PackElement(pvDef(tc.relation)) || got.From != "from" || got.To != "to" || got.BasisClass != semreg.RelationGateRule ||
			*got.Origin.BindingID != semreg.NativeBindingID("binding."+tc.inverter) ||
			!reflect.DeepEqual(got.Basis, []semreg.EvidenceRef{evidence("evidence.gate_rule", string(tc.relation), "a_rule")}) {
			t.Fatalf("%s: relation %+v", tc.relation, got)
		}
	}
}
