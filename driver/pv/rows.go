package pv

import (
	"math/big"
	"strings"

	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
)

// element is one element of a pack with the dimension and the unit the pinned
// pack declares for it.
type element struct {
	pack semreg.DefinitionID
	id   semreg.DefinitionID
	dim  semreg.DefinitionID
	unit semreg.DefinitionID
}

func pvEl(id, dim, unit semreg.DefinitionID) element { return element{pvID, id, dim, unit} }

type scope int

const (
	onInverter scope = iota
	onPhase
	onLinePair
	onSystem
	onInput
	onString
)

// convert turns the unit of a native value into the unit of the element.
type convert func(*big.Rat) *big.Rat

func by(f factor) convert { return f.apply }

// row maps one native field to an element. native is the unit the source states
// for it. Every conversion happens once, here, at the source boundary.
type row struct {
	el      element
	scope   scope
	suffix  string
	native  string
	convert convert
}

var asIs = by(one)

// nameplateEl is the rating of an inverter: the most active power it can
// deliver. A setting or an active power limit never supplies it.
var nameplateEl = pvEl("pv.nameplate.production_nominal_maximum", dimInverter, unitWatt)

// ratingField is the active power rating of model 120 (WRtg) or 702 (WMaxRtg).
const ratingField = "der.rating.active_power"

// apparentNameplateEl is the most apparent power an inverter can deliver.
var apparentNameplateEl = pvEl("pv.nameplate.apparent_production_nominal_maximum", dimInverter, unitVA)

// apparentRatingField is the apparent power rating of model 120 (VARtg) or 702
// (VAMaxRtg). The capability decision of model 702 does not carry it, so
// capacityApparentPoint is read from the occurrence.
const (
	apparentRatingField   = "der.rating.apparent_power"
	capacityApparentPoint = "VAMaxRtg"
)

// Identification elements of the equipment pack, on the inverter resource.
func equipmentEl(id semreg.DefinitionID) element {
	return element{equipmentID, id, dimEquipmentUnit, ""}
}

// identificationRows are the Common model texts that identify an inverter.
var identificationRows = []struct {
	field string
	el    element
}{
	{"device.manufacturer", equipmentEl("equipment.identification.vendor_name")},
	{"device.model", equipmentEl("equipment.identification.product_name")},
	{"device.serial", equipmentEl("equipment.identification.serial_number")},
	{"device.version", equipmentEl("equipment.identification.software_revision")},
}

// The dongle-family ratings, keyed like huaweiRows. The maximum active power is
// the nameplate; the rated power is, where the first is absent.
const (
	huaweiMaxActivePower = "active_limit"
	huaweiRatedPower     = "rated_power"
)

// directionUnstated lists the signed elements whose sources state no direction:
// no gateway path documents a sign for its plant AC power. Every other signed
// row of this package is positive for generated power that leaves the inverter,
// the direction of the element, so its value is kept: model 701 states injection,
// the inverter models share its sign, and the dongle-family active power is
// positive while producing. Reactive power and power factor follow it.
var directionUnstated = map[semreg.DefinitionID]bool{"pv.system.active_power": true}

// sunSpecRows is the table of SunSpec capability fields. A field of a model the
// table does not list stays native, readable in the namespace. The integer
// models carry the scale in the decoded value; models 111 to 113 carry the valid
// decoded Float32 reading itself, so the same rows convert both.
var sunSpecRows = buildSunSpecRows()

func buildSunSpecRows() map[string]row {
	t := map[string]row{
		"inverter.ac.power.active":     {pvEl("pv.ac.aggregate_active_power", dimInverter, unitWatt), onInverter, "", "W", asIs},
		"inverter.ac.current.total":    {pvEl("pv.ac.aggregate_current", dimInverter, unitAmpere), onInverter, "", "A", asIs},
		"inverter.ac.power_factor":     {pvEl("pv.ac.power_factor", dimInverter, unitRatio), onInverter, "", "Pct", by(perHundred)},
		"inverter.ac.power.apparent":   {pvEl("pv.ac.aggregate_apparent_power", dimInverter, unitVA), onInverter, "", "VA", asIs},
		"inverter.ac.power.reactive":   {pvEl("pv.ac.aggregate_reactive_power", dimInverter, unitVar), onInverter, "", "var", asIs},
		"inverter.ac.frequency":        {pvEl("pv.ac.frequency", dimInverter, unitHertz), onInverter, "", "Hz", asIs},
		"inverter.dc.current":          {pvEl("pv.dc.aggregate_current", dimInverter, unitAmpere), onInverter, "", "A", asIs},
		"inverter.dc.voltage":          {pvEl("pv.dc.aggregate_voltage", dimInverter, unitVolt), onInverter, "", "V", asIs},
		"inverter.dc.power":            {pvEl("pv.dc.aggregate_power", dimInverter, unitWatt), onInverter, "", "W", asIs},
		"inverter.temperature.cabinet": {pvEl("pv.temperature.inverter", dimInverter, unitKelvin), onInverter, "", "C", celsiusToKelvin},
		"inverter.ac.energy_lifetime":  {pvEl("pv.energy.generated", dimSystem, unitJoule), onSystem, "", "Wh", by(whToJoule)},
		"der.ac.current":               {pvEl("pv.ac.aggregate_current", dimInverter, unitAmpere), onInverter, "", "A", asIs},
		"der.dc.current":               {pvEl("pv.dc.aggregate_current", dimInverter, unitAmpere), onInverter, "", "A", asIs},
		"der.dc.power":                 {pvEl("pv.dc.aggregate_power", dimInverter, unitWatt), onInverter, "", "W", asIs},
		ratingField:                    {nameplateEl, onInverter, "", "W", asIs},
		apparentRatingField:            {apparentNameplateEl, onInverter, "", "VA", asIs},
	}
	for _, p := range []string{"a", "b", "c"} {
		t["inverter.ac.current.phase_"+p] = row{pvEl("pv.ac.current", dimPhase, unitAmpere), onPhase, p, "A", asIs}
		t["inverter.ac.voltage.phase_"+p] = row{pvEl("pv.ac.voltage", dimPhase, unitVolt), onPhase, p, "V", asIs}
		t["der.ac.current.phase_"+p] = row{pvEl("pv.ac.current", dimPhase, unitAmpere), onPhase, p, "A", asIs}
		t["der.ac.power.active.phase_"+p] = row{pvEl("pv.ac.active_power", dimPhase, unitWatt), onPhase, p, "W", asIs}
		t["der.ac.power.apparent.phase_"+p] = row{pvEl("pv.ac.apparent_power", dimPhase, unitVA), onPhase, p, "VA", asIs}
		t["der.ac.power.reactive.phase_"+p] = row{pvEl("pv.ac.reactive_power", dimPhase, unitVar), onPhase, p, "var", asIs}
	}
	for _, p := range []string{"ab", "bc", "ca"} {
		t["inverter.ac.voltage.line_"+p] = row{element{infraID, "infrastructure.ac.voltage_line_line", dimLinePair, unitVolt}, onLinePair, p, "V", asIs}
	}
	return t
}

// mpptRows are the per-module values of model 160, published on one
// pv.service.input resource per module.
var mpptRows = map[string]row{
	"mppt.module.dc_current": {pvEl("pv.dc.current", dimInput, unitAmpere), onInput, "", "A", asIs},
	"mppt.module.dc_voltage": {pvEl("pv.dc.voltage", dimInput, unitVolt), onInput, "", "V", asIs},
	"mppt.module.dc_power":   {pvEl("pv.dc.power", dimInput, unitWatt), onInput, "", "W", asIs},
}

// portRows are the per-port values of a model 714 DC port of type PV.
var portRows = map[string]row{
	"der.dc.port.current": {pvEl("pv.dc.current", dimInput, unitAmpere), onInput, "", "A", asIs},
	"der.dc.port.voltage": {pvEl("pv.dc.voltage", dimInput, unitVolt), onInput, "", "V", asIs},
	"der.dc.port.power":   {pvEl("pv.dc.power", dimInput, unitWatt), onInput, "", "W", asIs},
}

// Status elements. Their symbols are the tokens the pack declares.
var (
	operatingEl = pvEl("pv.status.operating", dimInverter, "")
	deratingEl  = pvEl("pv.status.derating", dimInverter, "")
	faultEl     = pvEl("pv.status.fault", dimInverter, "")
	// The two sets are published with no member when no state is active, so
	// that a state that ended does not stay.
	functionalStatesEl = pvEl("pv.status.functional_states", dimInverter, "")
	failureStatesEl    = pvEl("pv.status.failure_states", dimInverter, "")
	limitRatio         = pvEl("pv.limit.active_power_ratio", dimInverter, unitRatio)
	limitPower         = pvEl("pv.limit.active_power", dimInverter, unitWatt)
)

type operatingRow struct {
	token string
	// loss is declared when the native symbol is reduced to the token.
	loss string
}

// sunSpecStates is the table of the documented SunSpec operating states
// (models 101 to 103 and 111 to 113; the names of model 111 carry the prefix gg
// that is stripped before the lookup). FAULT has no operating token: it is
// published on pv.status.fault.
var sunSpecStates = map[string]operatingRow{
	"MPPT":          {"generating", "native MPPT mapped to generating"},
	"THROTTLED":     {"generating", "native THROTTLED mapped to generating; derating carries it"},
	"SLEEPING":      {"idle", "native SLEEPING mapped to idle"},
	"STARTING":      {"idle", "native STARTING mapped to idle"},
	"SHUTTING_DOWN": {"idle", "native SHUTTING_DOWN mapped to idle"},
	"OFF":           {"idle", "native OFF mapped to idle"},
	"STANDBY":       {"standby", ""},
}

// sunSpecFaultEvents are the bits of event word 1 that mean a fault: ground
// fault, DC and AC over voltage, AC under voltage, over and under frequency,
// over temperature and hardware test failure.
const sunSpecFaultEvents uint64 = 1<<0 | 1<<1 | 1<<7 | 1<<8 | 1<<9 | 1<<10 | 1<<11 | 1<<15

// sunSpecFunctionalStates is the functional state of each operating state that
// has one of the same name. OFF, STANDBY and FAULT have none.
var sunSpecFunctionalStates = map[string]string{
	"SLEEPING":      "functional_8",
	"STARTING":      "functional_9",
	"MPPT":          "functional_10",
	"THROTTLED":     "functional_11",
	"SHUTTING_DOWN": "functional_12",
}

// Event word 1 bits that are not failure states: a manual shutdown is a
// functional state, and a grid disconnect states no fault of the grid.
const (
	manualShutdownEvent uint64 = 1 << 6
	gridDisconnectEvent uint64 = 1 << 4

	manualShutdownState  = "functional_13"
	gridDisconnectReason = "grid_disconnect_states_no_fault_of_the_grid"
)

// sunSpecFailureStates is the failure state of each event word 1 bit that
// names a failure.
var sunSpecFailureStates = []struct {
	event uint64
	state string
}{
	{1 << 0, "failure_5"},   // ground fault
	{1 << 1, "failure_15"},  // DC over voltage
	{1 << 2, "failure_6"},   // AC disconnect
	{1 << 3, "failure_7"},   // DC disconnect
	{1 << 5, "failure_8"},   // cabinet open
	{1 << 7, "failure_9"},   // over temperature
	{1 << 8, "failure_11"},  // over frequency
	{1 << 9, "failure_12"},  // under frequency
	{1 << 10, "failure_13"}, // AC over voltage
	{1 << 11, "failure_14"}, // AC under voltage
	{1 << 12, "failure_3"},  // blown string fuse
	{1 << 13, "failure_10"}, // under temperature
	{1 << 14, "failure_18"}, // memory loss
	{1 << 15, "failure_17"}, // hardware test failure
}

func stripVendorPrefix(symbol string) string { return strings.TrimPrefix(symbol, "gg") }

type huaweiState struct {
	operating string
	derating  bool
	fault     bool
}

// The words of one string of a dongle-family child. The native index names a
// string, not a DC input. Its power is the product of the two values of one
// read, so it has an element and no native row.
const (
	huaweiStringVoltage = "pv_string_voltage"
	huaweiStringCurrent = "pv_string_current"
	huaweiStringPower   = "pv_string_power"
)

var stringPowerEl = pvEl("pv.string.power", dimString, unitWatt)

// huaweiStates is the table of the registry's state dictionary names. A name
// absent from it is published raw in the driver namespace with a named reason.
var huaweiStates = map[string]huaweiState{
	"grid_connected":                     {"generating", false, false},
	"running_mode_dependent":             {"generating", false, false},
	"running_power_limited":              {"generating", true, false},
	"running_self_derated":               {"generating", true, false},
	"standby_initializing":               {"standby", false, false},
	"standby_insulation_check":           {"standby", false, false},
	"standby_irradiance_check":           {"standby", false, false},
	"standby_grid_check":                 {"standby", false, false},
	"standby_no_irradiance":              {"standby", false, false},
	"standby_no_dc_input":                {"standby", false, false},
	"starting":                           {"idle", false, false},
	"idle_init":                          {"idle", false, false},
	"idle_griddetection":                 {"idle", false, false},
	"idle_insulationresistancedetection": {"idle", false, false},
	"idle_irradiancedetection":           {"idle", false, false},
	"idle_noirradiance":                  {"idle", false, false},
	"command_shutdown":                   {"idle", false, false},
	"communication_shutdown":             {"idle", false, false},
	"dc_switch_off":                      {"idle", false, false},
	"manual_start_required":              {"idle", false, false},
	"input_underpower":                   {"idle", false, false},
	"fault_shutdown":                     {"idle", false, true},
	"ovgr_shutdown":                      {"idle", false, true},
	"power_limit_shutdown":               {"idle", true, false},
	"rapid_shutdown":                     {"idle", false, false},
	"command_rapid_shutdown":             {"idle", false, false},
	"ns_protection_shutdown":             {"idle", false, true},

	// The same status codes under the spellings of the other cards (MC and HD).
	"standby_irradiation_check": {"standby", false, false},
	"standby_no_irradiation":    {"standby", false, false},
	"grid_operation":            {"generating", false, false},
	"grid_power_limited":        {"generating", true, false},
	"grid_derated":              {"generating", true, false},
	"shutdown_fault":            {"idle", false, true},
	"shutdown_command":          {"idle", false, false},
	"shutdown_ovgr":             {"idle", false, true},
	"shutdown_communication":    {"idle", false, false},
	"shutdown_power_limit":      {"idle", true, false},
	"on_grid_off_gridmode_run":  {"generating", false, false},
	"on_grid_powerlimited_off_gridmode_operatingatlimitedpower":       {"generating", true, false},
	"on_grid_self_derating_off_gridmode_operatingatself_deratedpower": {"generating", true, false},
	"stopped_onfault":               {"idle", false, true},
	"stopped_oncommand":             {"idle", false, false},
	"stopped_ovgr":                  {"idle", false, true},
	"stopped_linkinterrupted":       {"idle", false, false},
	"stopped_powerlimited":          {"idle", true, false},
	"stopped_manualstartuprequired": {"idle", false, false},
	"stopped_dcswitchdislinked":     {"idle", false, false},
	"stopped_rapidstopped":          {"idle", false, false},
	"stopped_inputunderpower":       {"idle", false, false},
	"stopped_nsprotection":          {"idle", false, true},
	"stopped_rapidstoppedoncommand": {"idle", false, false},
}

// huaweiRows is the table of the inverter readings of a dongle-family child,
// keyed by the name after the profile prefix.
var huaweiRows = buildHuaweiRows()

func buildHuaweiRows() map[string]row {
	t := map[string]row{
		"input_power":          {pvEl("pv.dc.aggregate_power", dimInverter, unitWatt), onInverter, "", "kW", by(kiloToBase)},
		"active_power":         {pvEl("pv.ac.aggregate_active_power", dimInverter, unitWatt), onInverter, "", "kW", by(kiloToBase)},
		"reactive_power":       {pvEl("pv.ac.aggregate_reactive_power", dimInverter, unitVar), onInverter, "", "kVar", by(kiloToBase)},
		"power_factor":         {pvEl("pv.ac.power_factor", dimInverter, unitRatio), onInverter, "", "", asIs},
		"frequency":            {pvEl("pv.ac.frequency", dimInverter, unitHertz), onInverter, "", "Hz", asIs},
		"internal_temperature": {pvEl("pv.temperature.inverter", dimInverter, unitKelvin), onInverter, "", "℃", celsiusToKelvin},
		"energy_dc_input":      {pvEl("pv.dc.aggregate_energy", dimInverter, unitJoule), onInverter, "", "kWh", by(kwhToJoule)},
		"energy_accumulated":   {pvEl("pv.energy.generated", dimSystem, unitJoule), onSystem, "", "kWh", by(kwhToJoule)},
		"energy_current_day":   {pvEl("pv.energy.yield_day", dimSystem, unitJoule), onSystem, "", "kWh", by(kwhToJoule)},
		"energy_current_month": {pvEl("pv.energy.yield_month", dimSystem, unitJoule), onSystem, "", "kWh", by(kwhToJoule)},
		"energy_current_year":  {pvEl("pv.energy.yield_year", dimSystem, unitJoule), onSystem, "", "kWh", by(kwhToJoule)},
		huaweiStringVoltage:    {pvEl("pv.string.voltage", dimString, unitVolt), onString, "", "V", asIs},
		huaweiStringCurrent:    {pvEl("pv.string.current", dimString, unitAmpere), onString, "", "A", asIs},
		huaweiMaxActivePower:   {nameplateEl, onInverter, "", "kW", by(kiloToBase)},
		huaweiRatedPower:       {nameplateEl, onInverter, "", "kW", by(kiloToBase)},
	}
	for _, p := range []string{"a", "b", "c"} {
		t["phase_voltage_"+p] = row{pvEl("pv.ac.voltage", dimPhase, unitVolt), onPhase, p, "V", asIs}
		t["phase_current_"+p] = row{pvEl("pv.ac.current", dimPhase, unitAmpere), onPhase, p, "A", asIs}
	}
	for _, p := range []string{"ab", "bc", "ca"} {
		t["line_voltage_"+p] = row{element{infraID, "infrastructure.ac.voltage_line_line", dimLinePair, unitVolt}, onLinePair, p, "V", asIs}
	}
	return t
}

// Plant values of the dongle-family paths. The pinned PV pack declares no
// system-scoped element for the plant DC power, so that value is published in
// the driver namespace only.
const (
	plantTotalEnergy = "plant_total_energy"
	plantDailyEnergy = "plant_daily_energy"
	plantACKey       = "plant_ac_power"
)
