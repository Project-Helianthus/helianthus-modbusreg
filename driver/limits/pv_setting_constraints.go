package limits

import semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"

// An allocated managed subject uses the native owner's admissibility checks.
// Existing callers that do not supply a managed graph retain their exact setting.
func pvSettingConstraints(resource semreg.ResourceID, argument semreg.DefinitionID, fixed semreg.Decimal) []semreg.TypedField {
	if resource != "" {
		return []semreg.TypedField{}
	}
	return []semreg.TypedField{{ID: argument, Value: pvWattsValue(fixed)}}
}
