package driver

import (
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/roweval"
)

// publicationRowDefinitions indexes the pack references carried by these
// validated read rows. Each family test validates the rows against the actual
// owning pack; the factory stays on the driver's public contract packages.
func publicationRowDefinitions(bindings []roweval.BindingRow) []semreg.DefinitionIndex {
	definitions := make([]semreg.DefinitionIndex, 0, len(bindings))
	for _, binding := range bindings {
		if binding.Read == nil {
			continue
		}
		definitions = append(definitions, semreg.DefinitionIndex{
			Pack:         binding.Read.Fact.Pack,
			Fields:       []semreg.DefinitionRef{binding.Read.Fact},
			Services:     []semreg.DefinitionRef{binding.Service},
			Capabilities: []semreg.DefinitionRef{binding.Capability},
		})
	}
	return definitions
}
