package pv

import (
	"sort"

	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

const (
	kindArray semreg.DefinitionID = "resource.pv_array"

	relInverterArray   semreg.DefinitionID = "pv.relation.inverter_array"
	relInverterInput   semreg.DefinitionID = "pv.relation.inverter_input"
	relInverterPhase   semreg.DefinitionID = "pv.relation.inverter_phase"
	relInverterString  semreg.DefinitionID = "pv.relation.inverter_string"
	relSystemInverter  semreg.DefinitionID = "pv.relation.system_inverter"
	relStorageCoupling semreg.DefinitionID = "relation.storage_coupling"

	configured basisClass = "configuration"
)

func storageCouplingRef() semreg.DefinitionRef { return coreDef(relStorageCoupling) }

// Attachment is a published battery or storage interface with the place it is
// read at: the routed unit and, on a SunSpec chain, the native position of the
// Common model of its device. A dongle-family child has position zero.
type Attachment struct {
	Unit     uint8
	Position uint32
	Node     driver.NodeRef
}

// placedInverter is a published inverter with the place it is read at.
type placedInverter struct {
	node     driver.NodeRef
	slot     string
	unit     uint8
	position uint32
	dongle   bool
}

// Attach adds to a publication the storage coupling of each inverter to every
// attachment read at the same place and, when a PV system is configured, the
// PV array behind each inverter. An attachment at another place is not
// coupled.
func (p *Publisher) Attach(pub *Publication, attached ...Attachment) error {
	r := &run{p: p, out: *pub, nodes: map[string]Node{}, linked: map[string]bool{}}
	for _, inverter := range pub.placed {
		if p.cfg.System != "" {
			array, err := r.node(kindArray, p.cfg.System+"/"+inverter.slot, nil)
			if err != nil {
				return err
			}
			if inverter.dongle {
				r.out.huaweiChildUnits[array.ID] = inverter.unit
			}
			r.link(inverter.dongle, pvDef(relInverterArray), inverter.node, array, configured, "one_pv_array_of_the_configured_pv_system_behind_each_inverter")
		}
		for _, a := range attached {
			if a.Unit == inverter.unit && a.Position == inverter.position {
				r.link(inverter.dongle, storageCouplingRef(), inverter.node, a.Node, gateRule, "the_inverter_and_the_storage_are_read_as_one_device")
			}
		}
	}
	r.sort()
	*pub = r.out
	return nil
}

// Relate adds to a publication a relation of the PV pack between two published
// resources, with the rule that states it.
func (p *Publication) Relate(relation semreg.DefinitionID, from, to driver.NodeRef, rule string) {
	r := &run{out: *p, linked: map[string]bool{}}
	r.link(false, pvDef(relation), from, to, gateRule, rule)
	*p = r.out
}

// Relations returns the graph relations of the publication's inverter
// attachments. A storage coupling is a core relation that ends with the binding
// of its inverter; an array relation is operator configuration.
func (p Publication) Relations(source semreg.SourceID, epoch semreg.SourceEpochID, binding func(semreg.ResourceID) semreg.NativeBindingID) []semreg.RelationInstance {
	return p.records("origin:pv-attachment:", func(claim driver.LinkClaim, relation *semreg.RelationInstance) bool {
		switch claim.Key.Type {
		case storageCouplingRef():
			relation.Definition = semreg.CoreElement(relStorageCoupling, packVer)
			endsWithInverter(relation, source, epoch, binding(relation.From))
		case pvDef(relInverterArray):
			relation.Definition = semreg.PackElement(claim.Key.Type)
			relation.BasisClass, relation.Origin.Kind = semreg.RelationConfiguration, semreg.OriginOperator
		default:
			return false
		}
		return true
	})
}

// TopologyRelations returns the graph relations from the PV system of each
// inverter to it, and from each inverter to its inputs, strings and phases.
// Each is a gate rule that ends with the binding of its inverter.
func (p Publication) TopologyRelations(source semreg.SourceID, epoch semreg.SourceEpochID, binding func(semreg.ResourceID) semreg.NativeBindingID) []semreg.RelationInstance {
	return p.records("origin:pv-topology:", func(claim driver.LinkClaim, relation *semreg.RelationInstance) bool {
		inverter := relation.From
		switch claim.Key.Type {
		case pvDef(relSystemInverter):
			inverter = relation.To
		case pvDef(relInverterInput), pvDef(relInverterString), pvDef(relInverterPhase):
		default:
			return false
		}
		relation.Definition = semreg.PackElement(claim.Key.Type)
		endsWithInverter(relation, source, epoch, binding(inverter))
		return true
	})
}

// endsWithInverter states a relation as a gate rule observed on the binding of
// its inverter.
func endsWithInverter(relation *semreg.RelationInstance, source semreg.SourceID, epoch semreg.SourceEpochID, binding semreg.NativeBindingID) {
	relation.BasisClass, relation.Origin.Kind = semreg.RelationGateRule, semreg.OriginNativeObservation
	relation.Origin.SourceID, relation.Origin.SourceEpochID, relation.Origin.BindingID = &source, &epoch, &binding
}

// records returns the relation records of the claims that state accepts, in the
// order of their definitions and ends.
func (p Publication) records(origin string, state func(driver.LinkClaim, *semreg.RelationInstance) bool) []semreg.RelationInstance {
	var out []semreg.RelationInstance
	for _, links := range [][]driver.LinkClaim{p.Links, p.DongleLinks} {
		for _, claim := range links {
			relation := semreg.RelationInstance{From: claim.Key.From.ID, To: claim.Key.To.ID, State: semreg.LinkQualified, Basis: claim.Basis, Revision: "1"}
			relation.Origin.Evidence = claim.Basis
			if !state(claim, &relation) {
				continue
			}
			digest := digestOf(string(claim.Key.Type.ID), string(relation.From), string(relation.To))
			relation.Origin.OriginID = semreg.OriginID(origin + string(digest)[len("sha256:"):])
			out = append(out, relation)
		}
	}
	sort.Slice(out, func(i, j int) bool { return relationOrder(out[i]) < relationOrder(out[j]) })
	return out
}

func relationOrder(r semreg.RelationInstance) string {
	return string(r.Definition.ID) + "\x00" + string(r.From) + "\x00" + string(r.To)
}
