package huawei

import (
	"errors"
	"strconv"
	"strings"

	modbusreg "github.com/Project-Helianthus/helianthus-modbusreg"
)

// The two SUN2000 monitoring profiles of the docs-modbus Huawei read-only
// monitoring contract: the M3 series behind the observed SmartLogger and the M1
// series behind the observed S-Dongle. Each profile serves one family behind
// one observed gateway identity and is routed by the catalog row of that
// family (see SelectHuaweiSUN2000MonitoringProfile); its read plan and decoder
// follow the consulted edition the contract checked. The MAP0 series behind
// the EMMA has a catalog row and no profile.
const (
	SUN2000M3MonitoringProfileID = "huawei.sun2000.m3.monitoring-readonly@1.0.0"
	SUN2000M1MonitoringProfileID = "huawei.sun2000.m1.monitoring-readonly@1.0.0"

	huaweiSUN2000M3Family = "SUN2000 M3 series"
	huaweiSUN2000M1Family = "SUN2000 M1 series"

	huaweiSUN2000M3Model = "SUN2000-50KTL-M3"

	huaweiSUN2000ModelOffset   = 30000
	huaweiSUN2000ModelQuantity = 15
	huaweiSUN2000MaxReadWords  = 125
	huaweiSUN2000StringCount   = 8
	huaweiSUN2000MaxUnit       = 247
	huaweiSUN2000RefusalCode   = 3
)

// VendorDocumentIdentity is the identity of one consulted vendor
// document edition: the title, the version and the date, each as the document
// states it. It carries no excerpt, link, locator or digest.
type VendorDocumentIdentity struct {
	Title   string
	Version string
	Date    string
}

// huaweiSUN2000MCEdition is the one consulted edition that binds the SUN2000
// monitoring groups. Its supported-model table lists the M3 series model; the
// monitoring contract checked its layout against the M1 series child reading.
var huaweiSUN2000MCEdition = VendorDocumentIdentity{
	Title:   "SUN2000MC V200R023C00 Modbus Interface Definitions",
	Version: "Issue 01",
	Date:    "2023-03-17",
}

// EditionBinding states how the consulted edition binds a family.
type EditionBinding string

const (
	// EditionBindingSupportedModelTable means the edition's
	// supported-model table names the routed model string.
	EditionBindingSupportedModelTable EditionBinding = "EDITION_SUPPORTED_MODEL_TABLE"
	// EditionBindingLiveCheckedLayout means the edition does not list
	// the model; the monitoring contract checked the edition's layout against
	// an independent reading of the observed unit.
	EditionBindingLiveCheckedLayout EditionBinding = "EDITION_LAYOUT_LIVE_CHECKED"
)

// EvidenceGrade is the grade of a fact. It is separate from admission,
// qualification and support.
type EvidenceGrade string

// Evidence grades, from strongest to weakest.
const (
	// GradeProven is a live reading that an independent check confirmed;
	// it holds for the observed units or builds only. A documentary fact is
	// never Proven.
	GradeProven EvidenceGrade = "PROVEN"
	// GradeHypothesis is a documented, inherited or plausible fact that
	// no independent live check has confirmed.
	GradeHypothesis EvidenceGrade = "HYPOTHESIS"
	// GradeUnknown means neither documents nor observations settle the
	// statement.
	GradeUnknown EvidenceGrade = "UNKNOWN"
)

// SUN2000RefusedGroup is a group that the family answered with an
// exception. It is never part of the family's read plan.
type SUN2000RefusedGroup struct {
	Offset        uint16
	Quantity      uint16
	ExceptionCode uint8
	// Cause is the grade of any statement about why the group is refused.
	Cause EvidenceGrade
}

type huaweiSUN2000Group struct {
	offset, quantity uint16
}

var (
	huaweiSUN2000StatusGroup  = huaweiSUN2000Group{offset: 32000, quantity: 16}
	huaweiSUN2000StringsGroup = huaweiSUN2000Group{offset: 32016, quantity: 24}
	huaweiSUN2000PowerGroup   = huaweiSUN2000Group{offset: 32064, quantity: 32}
	huaweiSUN2000EnergyGroup  = huaweiSUN2000Group{offset: 32106, quantity: 14}
)

type huaweiSUN2000WordType uint8

const (
	huaweiSUN2000I16 huaweiSUN2000WordType = iota + 1
	huaweiSUN2000U16
	huaweiSUN2000I32
	huaweiSUN2000U32
)

type huaweiSUN2000FieldKind uint8

const (
	huaweiSUN2000Measurement huaweiSUN2000FieldKind = iota + 1
	// huaweiSUN2000PositiveOnly decodes only a value of zero or more; a negative
	// value is outside the observed range and stays Unknown.
	huaweiSUN2000PositiveOnly
	// huaweiSUN2000StateCode publishes only the observed code.
	huaweiSUN2000StateCode
)

type huaweiSUN2000Field struct {
	name     string
	index    int
	group    huaweiSUN2000Group
	offset   uint16
	wordType huaweiSUN2000WordType
	exponent int16
	unit     string
	kind     huaweiSUN2000FieldKind
	// grade applies at the units the contract checked; elsewhere a fact is at
	// most Hypothesis.
	grade EvidenceGrade
}

// huaweiSUN2000ObservedState is the one device status code observed on the
// M1 series child, with the neutral name of the state that the consulted
// edition assigns to it. Every other code is Unknown and withheld.
const (
	huaweiSUN2000ObservedStateCode = 0x0200
	huaweiSUN2000ObservedStateName = "grid_connected"
)

// SUN2000MonitoringProfile is an inert, exact monitoring profile for
// one SUN2000 family behind one observed gateway identity. It sends nothing and
// grants no authority.
type SUN2000MonitoringProfile struct {
	id            string
	family        string
	gatewayClass  string
	identityCard  string
	model         string
	document      VendorDocumentIdentity
	binding       EditionBinding
	groups        []huaweiSUN2000Group
	refused       []SUN2000RefusedGroup
	observedUnits []uint8
	fields        []huaweiSUN2000Field
	battery       huaweiBatteryPlan
	catalog       *CatalogMonitoringProfile
}

// ID returns the versioned profile identifier.
func (p SUN2000MonitoringProfile) ID() string { return p.id }

// Family returns the SUN2000 series name the profile serves.
func (p SUN2000MonitoringProfile) Family() string { return p.family }

// GatewayClass returns the class of the observed gateway the profile sits
// behind.
func (p SUN2000MonitoringProfile) GatewayClass() string { return p.gatewayClass }

// IdentityCard is the observed gateway qualification card whose exact tuple
// the profile requires.
func (p SUN2000MonitoringProfile) IdentityCard() string { return p.identityCard }

// Model returns the catalog row token that routes to the profile.
func (p SUN2000MonitoringProfile) Model() string { return p.model }

// Document returns the identity of the consulted edition that binds the read
// plan and the decoder.
func (p SUN2000MonitoringProfile) Document() VendorDocumentIdentity {
	return p.document
}

// EditionBinding returns how the consulted edition binds the family.
func (p SUN2000MonitoringProfile) EditionBinding() EditionBinding { return p.binding }

// ObservedUnits returns a copy of the units an observation checked. A Proven
// field read at any other unit is downgraded to Hypothesis.
func (p SUN2000MonitoringProfile) ObservedUnits() []uint8 {
	return append([]uint8(nil), p.observedUnits...)
}

// RefusedGroups returns a copy of the groups the family answered with an
// exception; they are kept as evidence and never read.
func (p SUN2000MonitoringProfile) RefusedGroups() []SUN2000RefusedGroup {
	return append([]SUN2000RefusedGroup(nil), p.refused...)
}

// DecoderKeys lists the keys of the fields this profile decodes, once each.
func (p SUN2000MonitoringProfile) DecoderKeys() []string {
	var keys []string
	seen := make(map[string]bool, len(p.fields))
	for _, field := range p.fields {
		key := p.decoderKey(field)
		if !seen[key] {
			seen[key] = true
			keys = append(keys, key)
		}
	}
	return keys
}

func (p SUN2000MonitoringProfile) decoderKey(field huaweiSUN2000Field) string {
	switch p.id {
	case SUN2000M3MonitoringProfileID:
		return "huawei.sun2000.m3." + field.name
	case SUN2000M1MonitoringProfileID:
		return "huawei.sun2000.m1." + field.name
	}
	return ""
}

// CatalogRegistered is always false: the profile registers nothing.
func (SUN2000MonitoringProfile) CatalogRegistered() bool { return false }

// AutomaticRuntimeAdmission is always false: the profile admits no runtime
// provider.
func (SUN2000MonitoringProfile) AutomaticRuntimeAdmission() bool { return false }

// LiveQualified is always false: no physical qualification is claimed.
func (SUN2000MonitoringProfile) LiveQualified() bool { return false }

// SupportClaim is always false: the profile is not a support claim.
func (SUN2000MonitoringProfile) SupportClaim() bool { return false }

// WriteAuthority is always false: the plan holds FC03 reads only.
func (SUN2000MonitoringProfile) WriteAuthority() bool { return false }

// BatteryFactsAdmitted reports whether the bound card has battery decoders.
func (p SUN2000MonitoringProfile) BatteryFactsAdmitted() bool { return len(p.battery.fields) != 0 }

// MeterFactsAdmitted is false: no meter register was read on any path.
func (SUN2000MonitoringProfile) MeterFactsAdmitted() bool { return false }

// SUN2000MonitoringProfiles returns the two exact profiles.
func SUN2000MonitoringProfiles() []SUN2000MonitoringProfile {
	return []SUN2000MonitoringProfile{huaweiSUN2000M3Profile(), huaweiSUN2000M1Profile()}
}

func huaweiSUN2000StringFields(voltage, current EvidenceGrade) []huaweiSUN2000Field {
	fields := make([]huaweiSUN2000Field, 0, 2*huaweiSUN2000StringCount)
	for n := 1; n <= huaweiSUN2000StringCount; n++ {
		offset := huaweiSUN2000StringsGroup.offset + uint16(2*(n-1))
		fields = append(fields,
			huaweiSUN2000Field{name: "pv_string_voltage", index: n, group: huaweiSUN2000StringsGroup, offset: offset,
				wordType: huaweiSUN2000I16, exponent: -1, unit: "V", kind: huaweiSUN2000Measurement, grade: voltage},
			huaweiSUN2000Field{name: "pv_string_current", index: n, group: huaweiSUN2000StringsGroup, offset: offset + 1,
				wordType: huaweiSUN2000I16, exponent: -2, unit: "A", kind: huaweiSUN2000Measurement, grade: current},
		)
	}
	return fields
}

func huaweiSUN2000EnergyFields(accumulated, counters EvidenceGrade) []huaweiSUN2000Field {
	group := huaweiSUN2000EnergyGroup
	return []huaweiSUN2000Field{
		{name: "energy_accumulated", group: group, offset: 32106, wordType: huaweiSUN2000U32, exponent: -2, unit: "kWh",
			kind: huaweiSUN2000Measurement, grade: accumulated},
		{name: "energy_current_hour", group: group, offset: 32112, wordType: huaweiSUN2000U32, exponent: -2, unit: "kWh",
			kind: huaweiSUN2000Measurement, grade: counters},
		{name: "energy_current_day", group: group, offset: 32114, wordType: huaweiSUN2000U32, exponent: -2, unit: "kWh",
			kind: huaweiSUN2000Measurement, grade: counters},
		{name: "energy_current_month", group: group, offset: 32116, wordType: huaweiSUN2000U32, exponent: -2, unit: "kWh",
			kind: huaweiSUN2000Measurement, grade: GradeHypothesis},
		{name: "energy_current_year", group: group, offset: 32118, wordType: huaweiSUN2000U32, exponent: -2, unit: "kWh",
			kind: huaweiSUN2000Measurement, grade: GradeHypothesis},
	}
}

func huaweiSUN2000M3Profile() SUN2000MonitoringProfile {
	fields := huaweiSUN2000StringFields(GradeProven, GradeHypothesis)
	fields = append(fields, huaweiSUN2000EnergyFields(GradeProven, GradeHypothesis)...)
	return SUN2000MonitoringProfile{
		id:           SUN2000M3MonitoringProfileID,
		family:       huaweiSUN2000M3Family,
		gatewayClass: SmartLoggerCanonicalClass,
		identityCard: SmartLoggerObservedQualificationCardID,
		model:        huaweiSUN2000M3Model,
		document:     huaweiSUN2000MCEdition,
		binding:      EditionBindingSupportedModelTable,
		groups:       []huaweiSUN2000Group{huaweiSUN2000StatusGroup, huaweiSUN2000StringsGroup, huaweiSUN2000EnergyGroup},
		refused: []SUN2000RefusedGroup{
			{Offset: 32064, Quantity: 32, ExceptionCode: huaweiSUN2000RefusalCode, Cause: GradeUnknown},
			{Offset: 37100, Quantity: 38, ExceptionCode: huaweiSUN2000RefusalCode, Cause: GradeHypothesis},
		},
		observedUnits: []uint8{1, 2},
		fields:        fields,
	}
}

func huaweiSUN2000M1Profile() SUN2000MonitoringProfile {
	power := huaweiSUN2000PowerGroup
	fields := huaweiSUN2000StringFields(GradeProven, GradeProven)
	fields = append(fields,
		huaweiSUN2000Field{name: "input_power", group: power, offset: 32064, wordType: huaweiSUN2000I32, exponent: -3, unit: "kW",
			kind: huaweiSUN2000Measurement, grade: GradeProven},
		huaweiSUN2000Field{name: "active_power", group: power, offset: 32080, wordType: huaweiSUN2000I32, exponent: -3, unit: "kW",
			kind: huaweiSUN2000PositiveOnly, grade: GradeProven},
		huaweiSUN2000Field{name: "status", group: power, offset: 32089, wordType: huaweiSUN2000U16,
			kind: huaweiSUN2000StateCode, grade: GradeHypothesis},
	)
	fields = append(fields, huaweiSUN2000EnergyFields(GradeHypothesis, GradeHypothesis)...)
	return SUN2000MonitoringProfile{
		id:            SUN2000M1MonitoringProfileID,
		family:        huaweiSUN2000M1Family,
		gatewayClass:  SDongleCanonicalClass,
		identityCard:  SDongleObservedQualificationCardID,
		model:         huaweiSDongleObservedChildModel,
		document:      huaweiSUN2000MCEdition,
		binding:       EditionBindingLiveCheckedLayout,
		groups:        []huaweiSUN2000Group{huaweiSUN2000StatusGroup, huaweiSUN2000StringsGroup, huaweiSUN2000PowerGroup, huaweiSUN2000EnergyGroup},
		observedUnits: []uint8{huaweiSDongleObservedChildUnit},
		fields:        fields,
	}
}

// SUN2000ReadStep is one bounded FC03 read of a monitoring group.
type SUN2000ReadStep struct {
	Function uint8
	UnitID   uint8
	Offset   uint16
	Quantity uint16
}

// Plan returns the bounded read plan at one unit, in the order of the
// monitoring contract. A refused group is never part of it.
func (p SUN2000MonitoringProfile) Plan(unit uint8) []SUN2000ReadStep {
	if p.catalog != nil {
		return p.catalog.Plan(unit)
	}
	steps := make([]SUN2000ReadStep, 0, len(p.groups))
	for _, group := range p.groups {
		steps = append(steps, SUN2000ReadStep{Function: uint8(modbusreg.FunctionReadHoldingRegisters), UnitID: unit, Offset: group.offset, Quantity: group.quantity})
	}
	return p.battery.appendSteps(steps, unit)
}

// SUN2000GroupOutcome is the outcome of one group read.
type SUN2000GroupOutcome string

// Group outcomes. Only an answered group carries words.
const (
	// SUN2000GroupAnswered means the reply carried exactly Quantity
	// words for the requested range.
	SUN2000GroupAnswered SUN2000GroupOutcome = "ANSWERED"
	// SUN2000GroupException means the unit replied with a nonzero
	// Modbus exception code; the next group is still read.
	SUN2000GroupException SUN2000GroupOutcome = "EXCEPTION"
	// SUN2000GroupFailed means a timeout, transport error or mismatched
	// reply; the remaining groups of the cycle are not read.
	SUN2000GroupFailed SUN2000GroupOutcome = "FAILED"
	// SUN2000GroupNotRead marks a planned group that the cycle did not
	// reach.
	SUN2000GroupNotRead SUN2000GroupOutcome = "NOT_READ"
)

// SUN2000GroupReading is the native evidence of one group: every word
// of an answered group is retained, including the words that are not facts.
type SUN2000GroupReading struct {
	Offset        uint16
	Quantity      uint16
	Outcome       SUN2000GroupOutcome
	ExceptionCode uint8
	Words         []uint16
	// Cycle is the caller's cycle number of the read that carried the words.
	Cycle uint64
	// Retained is true when the words are a last complete reading kept after
	// a later read of the group failed.
	Retained bool
}

func (reading SUN2000GroupReading) clone() SUN2000GroupReading {
	reading.Words = append([]uint16(nil), reading.Words...)
	return reading
}

// Decimal is an exact decimal: Coefficient times ten to the Exponent.
type Decimal struct {
	Coefficient int64
	Exponent    int16
}

// String renders the exact decimal with as many fractional digits as the
// exponent states.
func (d Decimal) String() string {
	if d.Exponent >= 0 {
		return strconv.FormatInt(d.Coefficient, 10) + strings.Repeat("0", int(d.Exponent))
	}
	negative := d.Coefficient < 0
	digits := strings.TrimPrefix(strconv.FormatInt(d.Coefficient, 10), "-")
	places := int(-d.Exponent)
	if len(digits) <= places {
		digits = strings.Repeat("0", places-len(digits)+1) + digits
	}
	text := digits[:len(digits)-places] + "." + digits[len(digits)-places:]
	if negative {
		text = "-" + text
	}
	return text
}

// FactAvailability states whether a fact carries a value.
type FactAvailability string

// Fact availabilities.
const (
	// FactValue means the fact carries a decoded value or state.
	FactValue FactAvailability = "VALUE"
	// FactUnknown means the group did not answer or the raw value is
	// outside what the profile decodes; Value and State are empty.
	FactUnknown FactAvailability = "UNKNOWN"
)

// PowerSign is the documented sign convention of a power word.
// The zero value means that the catalogue does not establish a convention.
type PowerSign string

// PowerPositiveCharging preserves positive charging and negative discharging.
const PowerPositiveCharging PowerSign = "positive:charging,negative:discharging"

// SUN2000Fact is one typed monitoring fact. An Unknown fact carries no
// value, never a zero.
type SUN2000Fact struct {
	Key          string
	Index        int
	Unit         string
	Availability FactAvailability
	Value        Decimal
	// State is the neutral name of an observed state code.
	State string
	// PowerSign is set only when the exact catalogue defines the power direction.
	PowerSign PowerSign `json:",omitempty"`
	Grade     EvidenceGrade
	Cycle     uint64
	// Retained is true when the fact comes from a retained group reading.
	Retained bool
}

// SUN2000MonitoringReading is the decoded monitoring state of one unit.
type SUN2000MonitoringReading struct {
	catalog   *CatalogMonitoringProfile
	profileID string
	unitID    uint8
	groups    []SUN2000GroupReading
	facts     []SUN2000Fact
}

// ProfileID returns the identifier of the profile that decoded the reading.
func (r SUN2000MonitoringReading) ProfileID() string { return r.profileID }

// UnitID returns the unit the reading belongs to.
func (r SUN2000MonitoringReading) UnitID() uint8 { return r.unitID }

// Groups returns deep copies of the native group readings in plan order, one
// per planned group, retained readings included.
func (r SUN2000MonitoringReading) Groups() []SUN2000GroupReading {
	out := make([]SUN2000GroupReading, len(r.groups))
	for index, group := range r.groups {
		out[index] = group.clone()
	}
	return out
}

// Facts returns a copy of every decoded field in profile order, Unknown facts
// included.
func (r SUN2000MonitoringReading) Facts() []SUN2000Fact {
	return append([]SUN2000Fact(nil), r.facts...)
}

// Fact returns the fact with the decoder key and string index (0 for a
// field that is not per string).
func (r SUN2000MonitoringReading) Fact(key string, index int) (SUN2000Fact, bool) {
	for _, fact := range r.facts {
		if fact.Key == key && fact.Index == index {
			return fact, true
		}
	}
	return SUN2000Fact{}, false
}

// BatteryFactsAdmitted reports whether this reading carries any decoded
// battery values, including retained ones. It says nothing about presence.
func (r SUN2000MonitoringReading) BatteryFactsAdmitted() bool { return huaweiHasBatteryFacts(r.facts) }

// MeterFactsAdmitted is always false: a reading holds no meter fact.
func (SUN2000MonitoringReading) MeterFactsAdmitted() bool { return false }

// SupportClaim is always false: a reading is not a support claim.
func (SUN2000MonitoringReading) SupportClaim() bool { return false }

// WriteAuthority is always false: a reading grants no authority.
func (SUN2000MonitoringReading) WriteAuthority() bool { return false }

var errHuaweiSUN2000ReadingInvalid = errors.New("invalid SUN2000 monitoring reading")

// Decode validates the group readings of one unit against the read plan and
// decodes the consumed fields. A group outside the plan, a repeated group, or
// words that do not fill the group are refused as a whole. A group that did
// not answer contributes no fact: its fields stay Unknown.
func (p SUN2000MonitoringProfile) Decode(unit uint8, readings []SUN2000GroupReading) (SUN2000MonitoringReading, error) {
	if p.id == "" || unit == 0 || unit > huaweiSUN2000MaxUnit {
		return SUN2000MonitoringReading{}, errHuaweiSUN2000ReadingInvalid
	}
	plan := p.Plan(unit)
	groups := make([]SUN2000GroupReading, len(plan))
	for index, step := range plan {
		groups[index] = SUN2000GroupReading{Offset: step.Offset, Quantity: step.Quantity, Outcome: SUN2000GroupNotRead}
	}
	seen := make([]bool, len(plan))
	for _, reading := range readings {
		position := -1
		for index, step := range plan {
			if reading.Offset == step.Offset && reading.Quantity == step.Quantity {
				position = index
			}
		}
		if position < 0 || seen[position] || !validHuaweiSUN2000GroupReading(reading) {
			return SUN2000MonitoringReading{}, errHuaweiSUN2000ReadingInvalid
		}
		seen[position] = true
		groups[position] = reading.clone()
	}
	return SUN2000MonitoringReading{catalog: p.catalog, profileID: p.id, unitID: unit, groups: groups, facts: p.decodeFacts(unit, groups)}, nil
}

func validHuaweiSUN2000GroupReading(reading SUN2000GroupReading) bool {
	switch reading.Outcome {
	case SUN2000GroupAnswered:
		return len(reading.Words) == int(reading.Quantity) && reading.ExceptionCode == 0
	case SUN2000GroupException:
		return len(reading.Words) == 0 && reading.ExceptionCode != 0 && !reading.Retained
	case SUN2000GroupFailed, SUN2000GroupNotRead:
		return len(reading.Words) == 0 && reading.ExceptionCode == 0 && !reading.Retained
	}
	return false
}

func (p SUN2000MonitoringProfile) observedUnit(unit uint8) bool {
	for _, observed := range p.observedUnits {
		if observed == unit {
			return true
		}
	}
	return false
}

func (p SUN2000MonitoringProfile) decodeFacts(unit uint8, groups []SUN2000GroupReading) []SUN2000Fact {
	if p.catalog != nil {
		return p.catalog.catalogFacts(groups)
	}
	facts := make([]SUN2000Fact, 0, len(p.fields))
	for _, field := range p.fields {
		fact := SUN2000Fact{Key: p.decoderKey(field), Index: field.index, Unit: field.unit, Availability: FactUnknown, Grade: GradeUnknown}
		for _, group := range groups {
			if group.Offset != field.group.offset || group.Outcome != SUN2000GroupAnswered {
				continue
			}
			value, state, ok := decodeHuaweiSUN2000Field(field, group.Words[field.offset-group.Offset:])
			if !ok {
				break
			}
			fact.Availability, fact.Value, fact.State = FactValue, value, state
			fact.Grade = field.grade
			if !p.observedUnit(unit) && fact.Grade == GradeProven {
				fact.Grade = GradeHypothesis
			}
			fact.Cycle, fact.Retained = group.Cycle, group.Retained
		}
		facts = append(facts, fact)
	}
	return p.battery.appendFacts(facts, groups)
}

func decodeHuaweiSUN2000Field(field huaweiSUN2000Field, words []uint16) (Decimal, string, bool) {
	var raw int64
	switch field.wordType {
	case huaweiSUN2000I16:
		raw = int64(int16(words[0]))
	case huaweiSUN2000U16:
		raw = int64(words[0])
	case huaweiSUN2000I32:
		raw = int64(int32(uint32(words[0])<<16 | uint32(words[1])))
	case huaweiSUN2000U32:
		raw = int64(uint32(words[0])<<16 | uint32(words[1]))
	default:
		return Decimal{}, "", false
	}
	switch field.kind {
	case huaweiSUN2000Measurement:
		return Decimal{Coefficient: raw, Exponent: field.exponent}, "", true
	case huaweiSUN2000PositiveOnly:
		if raw < 0 {
			return Decimal{}, "", false
		}
		return Decimal{Coefficient: raw, Exponent: field.exponent}, "", true
	case huaweiSUN2000StateCode:
		if raw != huaweiSUN2000ObservedStateCode {
			return Decimal{}, "", false
		}
		return Decimal{Coefficient: raw}, huaweiSUN2000ObservedStateName, true
	}
	return Decimal{}, "", false
}

// RetainHuaweiSUN2000Monitoring keeps, for each group that did not answer in
// the current reading, the last complete reading of that group from the
// previous state, with its original cycle. A reading of another profile or
// unit is fenced: nothing migrates from it.
func RetainHuaweiSUN2000Monitoring(previous, current SUN2000MonitoringReading) SUN2000MonitoringReading {
	if previous.profileID != current.profileID || previous.unitID != current.unitID || current.profileID == "" {
		return current
	}
	if current.catalog != nil {
		profile := SUN2000MonitoringProfile{id: current.catalog.ID(), catalog: current.catalog}
		return profile.retain(previous, current)
	}
	profile, _ := huaweiProfileByID(current.profileID)
	return profile.retain(previous, current)
}

func (p SUN2000MonitoringProfile) retain(previous, current SUN2000MonitoringReading) SUN2000MonitoringReading {
	if p.id == "" || p.id != current.profileID || previous.profileID != current.profileID ||
		previous.unitID != current.unitID || len(previous.groups) != len(current.groups) {
		return current
	}
	groups := current.Groups()
	for index := range groups {
		before := previous.groups[index]
		if groups[index].Outcome != SUN2000GroupAnswered && before.Outcome == SUN2000GroupAnswered &&
			before.Offset == groups[index].Offset && before.Quantity == groups[index].Quantity {
			kept := before.clone()
			kept.Retained = true
			groups[index] = kept
		}
	}
	return SUN2000MonitoringReading{catalog: current.catalog, profileID: current.profileID, unitID: current.unitID, groups: groups, facts: p.decodeFacts(current.unitID, groups)}
}
