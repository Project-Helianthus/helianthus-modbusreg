package driver

import (
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/pv"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// protocolIITopology relates the published resources of one endpoint. The
// endpoint has one PV system and one inverter. An input or a phase belongs to
// the inverter when the record gives it a value; its slot alone relates nothing.
func protocolIITopology(graph tcpPublicationGraph) pv.Publication {
	valued := make(map[semreg.ResourceID]bool, len(graph.nodes))
	for _, fact := range graph.facts {
		valued[fact.resource] = true
	}
	var systems, inverters, inputs, phases []semdriver.NodeRef
	for _, node := range graph.nodes {
		switch {
		case node.Key.Kind == "resource.pv_system":
			systems = append(systems, node.Ref)
		case node.Key.Kind == "resource.inverter":
			inverters = append(inverters, node.Ref)
		case node.Key.Kind == "resource.dc_input" && valued[node.Ref.ID]:
			inputs = append(inputs, node.Ref)
		case node.Key.Kind == "resource.phase" && valued[node.Ref.ID]:
			phases = append(phases, node.Ref)
		}
	}
	var topology pv.Publication
	for _, inverter := range inverters {
		for _, system := range systems {
			topology.Relate("pv.relation.system_inverter", system, inverter, "one_configured_endpoint_is_one_pv_system_with_one_inverter")
		}
		for _, input := range inputs {
			topology.Relate("pv.relation.inverter_input", inverter, input, "each_pv_input_of_the_input_table_with_a_value_is_a_dc_input_of_the_inverter")
		}
		for _, phase := range phases {
			topology.Relate("pv.relation.inverter_phase", inverter, phase, "each_phase_of_the_input_table_with_a_value_is_a_phase_of_the_inverter")
		}
	}
	return topology
}
