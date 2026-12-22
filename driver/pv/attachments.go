package pv

import (
	"sort"

	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

const (
	kindArray semreg.DefinitionID = "resource.pv_array"

	relInverterArray   semreg.DefinitionID = "pv.relation.inverter_array"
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

// Relations returns the graph relations of the publication's inverter
// attachments. A storage coupling is a core relation that ends with the binding
// of its inverter; an array relation is operator configuration.
func (p Publication) Relations(source semreg.SourceID, epoch semreg.SourceEpochID, binding func(semreg.ResourceID) semreg.NativeBindingID) []semreg.RelationInstance {
	var out []semreg.RelationInstance
	for _, links := range [][]driver.LinkClaim{p.Links, p.DongleLinks} {
		for _, claim := range links {
			relation := semreg.RelationInstance{From: claim.Key.From.ID, To: claim.Key.To.ID, State: semreg.LinkQualified, Basis: claim.Basis, Revision: "1"}
			relation.Origin.Evidence = claim.Basis
			switch claim.Key.Type {
			case storageCouplingRef():
				relation.Definition = semreg.CoreElement(relStorageCoupling, packVer)
				relation.BasisClass, relation.Origin.Kind = semreg.RelationGateRule, semreg.OriginNativeObservation
				bound := binding(relation.From)
				relation.Origin.SourceID, relation.Origin.SourceEpochID, relation.Origin.BindingID = &source, &epoch, &bound
			case pvDef(relInverterArray):
				relation.Definition = semreg.PackElement(claim.Key.Type)
				relation.BasisClass, relation.Origin.Kind = semreg.RelationConfiguration, semreg.OriginOperator
			default:
				continue
			}
			digest := digestOf(string(claim.Key.Type.ID), string(relation.From), string(relation.To))
			relation.Origin.OriginID = semreg.OriginID("origin:pv-attachment:" + string(digest)[len("sha256:"):])
			out = append(out, relation)
		}
	}
	sort.Slice(out, func(i, j int) bool { return relationOrder(out[i]) < relationOrder(out[j]) })
	return out
}

func relationOrder(r semreg.RelationInstance) string {
	return string(r.Definition.ID) + "\x00" + string(r.From) + "\x00" + string(r.To)
}
