package limits

import semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"

// The native owner of a setting admits the value: the present value is not a
// limit of the next one.
func pvSettingConstraints() []semreg.TypedField {
	return []semreg.TypedField{}
}
