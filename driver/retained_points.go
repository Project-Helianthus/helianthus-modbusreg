package driver

import (
	"context"
	"crypto/sha256"
	"fmt"
	"math"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Project-Helianthus/helianthus-modbusreg/growatt"
	"github.com/Project-Helianthus/helianthus-modbusreg/huawei"
	"github.com/Project-Helianthus/helianthus-modbusreg/sunspec"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// A retained point is one native register value of one device. A host draws it
// from the last poll: reading a point sends no request.
const (
	retainedPointContract          semdriver.SchemaRef = "modbusreg.retained_point"
	retainedPointNumberSchema      semdriver.SchemaRef = "modbusreg.retained_point.number"
	retainedPointTemperatureSchema semdriver.SchemaRef = "modbusreg.retained_point.temperature"

	classInverter = "inverter"
	classBattery  = "battery"
	classMeter    = "meter"
	classCharger  = "charger"

	unitKelvin       semreg.DefinitionID = "unit.kelvin"
	unitJoule        semreg.DefinitionID = "unit.joule"
	unitKilowattHour semreg.DefinitionID = "unit.kilowatt_hour"
)

// pointUnit converts the number of a native unit: value * factor + offset in
// the unit of the point.
type pointUnit struct {
	unit           semreg.DefinitionID
	factor, offset *big.Rat
}

func scaledUnit(unit semreg.DefinitionID, numerator, denominator int64) pointUnit {
	return pointUnit{unit: unit, factor: big.NewRat(numerator, denominator), offset: new(big.Rat)}
}

// pointUnits lists the native units that have a unit of a native family. A
// value in another unit is not a point.
var pointUnits = func() map[string]pointUnit {
	kelvin := pointUnit{unit: unitKelvin, factor: big.NewRat(1, 1), offset: big.NewRat(27315, 100)}
	units := map[string]pointUnit{
		"A": scaledUnit("unit.ampere", 1, 1), "V": scaledUnit("unit.volt", 1, 1), "mV": scaledUnit("unit.volt", 1, 1000),
		"W": scaledUnit("unit.watt", 1, 1), "kW": scaledUnit("unit.watt", 1000, 1),
		"Wh": scaledUnit(unitJoule, 3600, 1), "kWh": scaledUnit(unitKilowattHour, 1, 1),
		"Hz": scaledUnit("unit.hertz", 1, 1),
		"C":  kelvin, "°C": kelvin, "℃": kelvin,
		"s": scaledUnit("unit.second", 1, 1), "Secs": scaledUnit("unit.second", 1, 1),
		"mSecs": scaledUnit("unit.second", 1, 1000), "mins": scaledUnit("unit.second", 60, 1),
		"PF": scaledUnit("unit.ratio", 1, 1), "cos()": scaledUnit("unit.ratio", 1, 1),
		"count": scaledUnit("unit.count", 1, 1),
	}
	// A percentage of a reference stays a percentage. A percentage for each
	// second, minute, volt or hertz is a rate, which no family holds.
	for _, unit := range []string{"%", "percent", "Pct", "% WMax", "% VRef", "% WRef", "%WHRtg", "% AhrRtg",
		"% VArMax", "% VArAval", "% WChaMax", "% WDisChaMax", "% WGra"} {
		units[unit] = scaledUnit("unit.percent", 1, 1)
	}
	return units
}()

type pointKey struct {
	class, name, channel string
}

// retainedSample is the last observation of a point. A nil number is an
// observation whose words hold no usable number.
type retainedSample struct {
	number   []byte
	received time.Time
	fresh    time.Duration
}

// pointWindow is how long the values of one device class stay fresh.
type pointWindow struct{ telemetry, accumulator time.Duration }

// retainedPoints declares the points of one instance and holds their last
// samples. A nil value holds nothing, for a session without observed members.
type retainedPoints struct {
	registry semdriver.ObservedNativeRegistry
	windows  map[string]pointWindow

	declaring sync.Mutex
	declared  map[pointKey]bool

	mu      sync.Mutex
	samples map[pointKey]retainedSample
}

// newRetainedPoints takes the registry of the session itself: the retained
// registry of a polled session does not carry observed members.
func newRetainedPoints(session semdriver.Session, windows map[string]pointWindow) *retainedPoints {
	registry, ok := session.Native().(semdriver.ObservedNativeRegistry)
	if !ok {
		return nil
	}
	return &retainedPoints{registry: registry, windows: windows,
		declared: make(map[pointKey]bool), samples: make(map[pointKey]retainedSample)}
}

// bothKinds keeps one window for every value of a device class.
func bothKinds(policy semreg.FreshnessPolicy) pointWindow {
	// A planned policy is validated, so its duration parses.
	fresh, _ := strconv.ParseInt(string(policy.FreshForNS), 10, 64)
	return pointWindow{telemetry: time.Duration(fresh), accumulator: time.Duration(fresh)}
}

// pvWindow is the window of the inverter values: the policy of the PV options
// or, without one, the defaults of the family for each kind of value.
func pvWindow(options *pvOptions, family string) pointWindow {
	if options != nil && options.Freshness != (semreg.FreshnessPolicy{}) {
		return bothKinds(options.Freshness)
	}
	defaults, _ := defaultPVFreshness(family)
	return pointWindow{telemetry: bothKinds(defaults.Telemetry).telemetry, accumulator: bothKinds(defaults.Accumulator).accumulator}
}

// tcpPointWindows takes the windows under which the endpoint publishes the
// values of each device class.
func tcpPointWindows(options tcpOptions) map[string]pointWindow {
	var battery, meters semreg.FreshnessPolicy
	switch {
	case options.Storage != nil:
		battery = options.Storage.Freshness
	case options.HuaweiStorage != nil:
		battery = options.HuaweiStorage.Freshness
	}
	switch {
	case options.Meter != nil:
		meters = options.Meter.Freshness
	case options.HuaweiMeter != nil:
		meters = options.HuaweiMeter.Freshness
	}
	return map[string]pointWindow{
		classInverter: pvWindow(options.PV, options.Family),
		classBattery:  bothKinds(withDefaultBatteryFreshness(battery)),
		classMeter:    bothKinds(withDefaultMeterFreshness(options.Family, meters)),
	}
}

// declare declares a point that takes the samples of hold and absent.
func (p *retainedPoints) declare(key pointKey, unit semreg.DefinitionID) error {
	return p.declareHeld(key, unit, func() (retainedSample, bool) {
		p.mu.Lock()
		defer p.mu.Unlock()
		sample, ok := p.samples[key]
		return sample, ok
	})
}

// declareHeld is the one place that declares a point: one node of its device
// class with one member. A channel is an index the protocol pages define. Held
// returns the last sample from retained state and sends no request.
func (p *retainedPoints) declareHeld(key pointKey, unit semreg.DefinitionID, held func() (retainedSample, bool)) error {
	p.declaring.Lock()
	defer p.declaring.Unlock()
	if p.declared[key] {
		return nil
	}
	identity := fmt.Sprintf("%q/%q/%q", key.class, key.name, key.channel)
	node, err := p.registry.Node(semdriver.NodeSpec{
		Kind:     semreg.DefinitionID("native.device." + key.class),
		Local:    semdriver.NodeID(fmt.Sprintf("point.%x", sha256.Sum256([]byte(identity)))),
		Contract: retainedPointContract,
	})
	if err != nil {
		return err
	}
	schema := retainedPointNumberSchema
	if unit == unitKelvin {
		schema = retainedPointTemperatureSchema
	}
	spec := semdriver.MemberSpec{Local: semdriver.MemberID(key.name), Schema: schema, Units: unit,
		Mode: "retained", Channel: key.channel, Scope: "diagnostic"}
	if err := p.registry.ObserveMember(node, spec, func(context.Context) (semdriver.NativeObservation, error) {
		sample, ok := held()
		if !ok {
			return semdriver.NativeObservation{Absent: true}, nil
		}
		return sample.observation(time.Now()), nil
	}); err != nil {
		return err
	}
	p.declared[key] = true
	return nil
}

// hold declares a point and takes the observation of a poll. A nil value is an
// observation without a usable number.
func (p *retainedPoints) hold(key pointKey, unit pointUnit, value *big.Rat, received time.Time) error {
	if err := p.declare(key, unit.unit); err != nil {
		return err
	}
	sample := p.sample(key, unit, value, received)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.samples[key] = sample
	return nil
}

// sample converts an observation to the unit of its point.
func (p *retainedPoints) sample(key pointKey, unit pointUnit, value *big.Rat, received time.Time) retainedSample {
	window := p.windows[key.class]
	sample := retainedSample{received: received, fresh: window.telemetry}
	if unit.unit == unitJoule || unit.unit == unitKilowattHour {
		sample.fresh = window.accumulator
	}
	if value != nil {
		converted := new(big.Rat).Mul(value, unit.factor)
		number, _ := converted.Add(converted, unit.offset).Float64()
		sample.number = strconv.AppendFloat(nil, number, 'g', -1, 64)
	}
	return sample
}

// absent declares a point of which no observation is held: the device marks it
// as not implemented or states no value.
func (p *retainedPoints) absent(key pointKey, unit pointUnit) error {
	if err := p.declare(key, unit.unit); err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.samples, key)
	return nil
}

func (s retainedSample) observation(now time.Time) semdriver.NativeObservation {
	age := max(now.Sub(s.received), 0)
	elapsed := semreg.Uint64(strconv.FormatInt(int64(age), 10))
	observation := semdriver.NativeObservation{
		Age: &elapsed, Freshness: semreg.FreshnessStale,
		ReceivedAt: &semreg.TimePoint{ClockID: "clock.utc", UncertaintyNS: "0",
			UnixNanoseconds: semreg.Int64(strconv.FormatInt(s.received.UnixNano(), 10))},
	}
	if s.number != nil && age < s.fresh {
		observation.Encoded = slices.Clone(s.number)
		observation.Freshness = semreg.FreshnessFresh
	}
	return observation
}

// shortestRat returns the shortest decimal of a float as an exact number.
func shortestRat(value float64, bits int) *big.Rat {
	number, ok := new(big.Rat).SetString(strconv.FormatFloat(value, 'g', -1, bits))
	if !ok {
		return nil
	}
	return number
}

// growattPoints is the table of the Growatt battery on RS-485. The names are the
// field names of the protocol page. Ampere-hour values, the state and the
// status words are not points.
var growattPoints = []struct {
	name, unit string
	value      func(growatt.BMSTypedReadOnlyStatus) float64
}{
	{"soc", "%", func(s growatt.BMSTypedReadOnlyStatus) float64 { return float64(s.SOCPercent) }},
	{"voltage", "V", func(s growatt.BMSTypedReadOnlyStatus) float64 { return s.PackVoltageVolts }},
	{"current", "A", func(s growatt.BMSTypedReadOnlyStatus) float64 { return s.PackCurrentAmps }},
	{"temperature", "C", func(s growatt.BMSTypedReadOnlyStatus) float64 { return float64(s.TemperatureCelsius) }},
	{"cycle_count", "count", func(s growatt.BMSTypedReadOnlyStatus) float64 { return float64(s.CycleCount) }},
	{"charge_time", "s", func(s growatt.BMSTypedReadOnlyStatus) float64 { return float64(s.ContinuousChargeSeconds) }},
	{"average_cell_voltage", "V", func(s growatt.BMSTypedReadOnlyStatus) float64 { return s.AverageCellVoltageVolts }},
	{"floating_pack_voltage", "V", func(s growatt.BMSTypedReadOnlyStatus) float64 { return s.FloatingPackVoltageVolts }},
}

// holdGrowatt takes one observation of the pack. The cell words come from the
// diagnostic reads; a poll without them leaves the cells to age. A zero cell
// word is a placeholder, not a voltage.
func (p *retainedPoints) holdGrowatt(status growatt.BMSTypedReadOnlyStatus, diagnostic *growatt.BMSMultiGroupDiagnostic, received time.Time) error {
	if p == nil {
		return nil
	}
	for _, row := range growattPoints {
		if err := p.hold(pointKey{class: classBattery, name: row.name}, pointUnits[row.unit], shortestRat(row.value(status), 64), received); err != nil {
			return err
		}
	}
	if diagnostic == nil {
		return nil
	}
	for group, cells := range diagnostic.CellVoltageGroups {
		for index, millivolts := range cells.Millivolts {
			key := pointKey{class: classBattery, name: "cell_voltage", channel: strconv.Itoa(group*len(cells.Millivolts) + index + 1)}
			var err error
			if millivolts == 0 {
				err = p.absent(key, pointUnits["mV"])
			} else {
				err = p.hold(key, pointUnits["mV"], new(big.Rat).SetInt64(int64(millivolts)), received)
			}
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// sunSpecPointClasses is the table of the SunSpec models that hold points, with
// the device class of each. The common model, the curve and schedule models and
// the environmental models are not listed.
var sunSpecPointClasses = map[uint16]string{
	101: classInverter, 102: classInverter, 103: classInverter, 111: classInverter, 112: classInverter, 113: classInverter,
	120: classInverter, 121: classInverter, 122: classInverter, 123: classInverter, 125: classInverter, 145: classInverter,
	160: classInverter, 701: classInverter, 702: classInverter, 703: classInverter, 704: classInverter, 714: classInverter,
	201: classMeter, 202: classMeter, 203: classMeter, 204: classMeter,
	211: classMeter, 212: classMeter, 213: classMeter, 214: classMeter,
	124: classBattery, 713: classBattery, 802: classBattery, 803: classBattery, 804: classBattery, 805: classBattery, 807: classBattery,
}

// sunSpecPointUnits states the unit of the points for which the decoder states
// none, by point name for the counts and by model and point otherwise.
var sunSpecPointUnits = map[string]string{
	"N": "count", "NPrt": "count", "NStr": "count", "NStrCon": "count", "NMod": "count", "NModCon": "count",
	"NCell": "count", "NCellBal": "count", "NCyc": "count", "StrNMod": "count", "ModNCell": "count",
	"701.PF": "Pct", "701.PFL1": "Pct", "701.PFL2": "Pct", "701.PFL3": "Pct", "701.ThrotPct": "Pct",
	"703.ESDlyTms": "Secs", "703.ESRndTms": "Secs", "703.ESRmpTms": "Secs", "703.ESDlyRemTms": "Secs",
}

// sunSpecTimestamps are points in seconds that state a date, not a duration.
var sunSpecTimestamps = map[string]bool{"122.Tms": true, "160.Tms": true}

// sunSpecPointNumber returns the exact number of a valid numeric value.
func sunSpecPointNumber(value sunspec.Value) *big.Rat {
	if decimal, ok := value.Decimal(); ok {
		return decimalRat(big.NewInt(decimal.Coefficient), decimal.Exponent)
	}
	if decimal, ok := value.UnsignedDecimal(); ok {
		return decimalRat(new(big.Int).SetUint64(decimal.Coefficient), decimal.Exponent)
	}
	if number, ok := value.Float32(); ok {
		return shortestRat(float64(number), 32)
	}
	if number, ok := value.Signed(); ok {
		return new(big.Rat).SetInt64(number)
	}
	if number, ok := value.Unsigned(); ok {
		return new(big.Rat).SetInt(new(big.Int).SetUint64(number))
	}
	return nil
}

func decimalRat(coefficient *big.Int, exponent int16) *big.Rat {
	magnitude := int64(exponent)
	if magnitude < 0 {
		magnitude = -magnitude
	}
	power := new(big.Int).Exp(big.NewInt(10), big.NewInt(magnitude), nil)
	if exponent < 0 {
		return new(big.Rat).SetFrac(coefficient, power)
	}
	return new(big.Rat).SetInt(power.Mul(power, coefficient))
}

// holdSunSpec takes the chain of one unit. A point is named by its model and
// register. A second unit of the endpoint adds its place among the configured
// units, and a second occurrence of a model in a chain its place among them, so
// that no name carries a unit number or an address.
func (p *retainedPoints) holdSunSpec(snapshot sunspec.ChainSnapshot, place int, received time.Time) error {
	if p == nil || place < 1 {
		return nil
	}
	registries := make(map[sunspec.SchemaRevision]sunspec.DecoderRegistry)
	occurrences := make(map[uint16]int)
	for _, occurrence := range snapshot.Occurrences() {
		model := occurrence.ModelID()
		occurrences[model]++
		class := sunSpecPointClasses[model]
		key, ok := occurrence.DecoderKey()
		if class == "" || !ok || occurrence.Disposition != sunspec.ChainDispositionAdmitted {
			continue
		}
		registry, ok := registries[key.SchemaRevision]
		if !ok {
			var err error
			if registry, err = sunspec.NewStandardSunSpecDecoderRegistry(key.SchemaRevision); err != nil {
				return err
			}
			registries[key.SchemaRevision] = registry
		}
		decoded, err := registry.DecodeOccurrence(occurrence)
		if err != nil {
			return err
		}
		prefix := "m" + strconv.Itoa(int(model)) + "."
		if place > 1 {
			prefix += "p" + strconv.Itoa(place) + "."
		}
		if occurrences[model] > 1 {
			prefix += "o" + strconv.Itoa(occurrences[model]) + "."
		}
		if err := p.holdSunSpecModel(class, prefix, model, decoded.Facts(), received); err != nil {
			return err
		}
	}
	return nil
}

func (p *retainedPoints) holdSunSpecModel(class, prefix string, model uint16, facts []sunspec.Fact, received time.Time) error {
	var portClasses map[uint16]string
	if model == 714 {
		portClasses = sunSpecDCPortClasses(facts)
	}
	for _, fact := range facts {
		switch fact.Value.PointType() {
		case sunspec.TypeInt16, sunspec.TypeInt32, sunspec.TypeUint16, sunspec.TypeUint32, sunspec.TypeUint64,
			sunspec.TypeAccumulator32, sunspec.TypeAccumulator64, sunspec.TypeCount, sunspec.TypeFloat32:
		default:
			continue
		}
		qualified := strconv.Itoa(int(model)) + "." + fact.PointName
		native := fact.Unit
		if native == "" {
			if native = sunSpecPointUnits[qualified]; native == "" {
				native = sunSpecPointUnits[fact.PointName]
			}
		}
		// The catalog spells one unit with a leading space.
		unit, ok := pointUnits[strings.TrimSpace(native)]
		if !ok || sunSpecTimestamps[qualified] {
			continue
		}
		key := pointKey{class: class, name: prefix + fact.PointName}
		if fact.Repeated {
			key.channel = strconv.Itoa(int(fact.RepeatIndex))
			if model == 714 {
				key.class = portClasses[fact.RepeatIndex]
				if key.class == "" {
					continue
				}
			}
		}
		var err error
		switch fact.Value.State() {
		case sunspec.ValueValid:
			err = p.hold(key, unit, sunSpecPointNumber(fact.Value), received)
		case sunspec.ValueInvalidEncoding:
			err = p.hold(key, unit, nil, received)
		default:
			err = p.absent(key, unit)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// sunSpecDCPortClasses uses the model 714 PrtTyp of each repeated port.
func sunSpecDCPortClasses(facts []sunspec.Fact) map[uint16]string {
	classes := make(map[uint16]string)
	for _, fact := range facts {
		if !fact.Repeated || fact.PointName != "PrtTyp" {
			continue
		}
		kind, _, ok := fact.Value.Enum()
		if !ok {
			continue
		}
		switch kind {
		case 0: // PV
			classes[fact.RepeatIndex] = classInverter
		case 1: // Storage
			classes[fact.RepeatIndex] = classBattery
		}
	}
	return classes
}

// huaweiInverterPoints is the table of the inverter readings. An indexed name is
// a PV string or an MPPT tracker. A register the catalog does not name is left
// out, as are states, words and values without a native family.
var huaweiInverterPoints = map[string]bool{
	"active_power": false, "input_power": false, "peak_active_power": false, "power_factor": false,
	"frequency": false, "efficiency": false, "internal_temperature": false,
	"line_voltage_ab": false, "line_voltage_bc": false, "line_voltage_ca": false,
	"phase_voltage_a": false, "phase_voltage_b": false, "phase_voltage_c": false,
	"phase_current_a": false, "phase_current_b": false, "phase_current_c": false,
	"pv_string_voltage": true, "pv_string_current": true, "mppt_power": true, "mppt_energy": true,
	"energy_accumulated": false, "energy_current_hour": false, "energy_current_day": false,
	"energy_current_month": false, "energy_current_year": false, "energy_dc_input": false,
	"rated_power": false, "active_limit": false, "nameplate_active_capacity": false,
}

var huaweiMeterPoints = map[string]bool{
	"phase_a_voltage": true, "phase_b_voltage": true, "phase_c_voltage": true,
	"phase_a_current": true, "phase_b_current": true, "phase_c_current": true,
	"active_power": true, "power_factor": true,
	"phase_a_active_power": true, "phase_b_active_power": true, "phase_c_active_power": true,
	"total_active_energy": true, "negative_active_energy": true, "positive_active_energy": true,
	"export_active_energy": true, "import_active_energy": true,
}

var huaweiPlantPoints = map[string]string{
	"plant_dc_input_power": classInverter, "plant_ac_power": classInverter,
	"plant_total_energy": classInverter, "plant_daily_energy": classInverter,
	"plant_consumption_power": classMeter, "plant_grid_exchange_power": classMeter,
	"plant_battery_power": classBattery,
}

// huaweiSitePoints names the site values of an EMMA by their offset.
var huaweiSitePoints = map[uint16]struct{ class, name string }{
	30306: {classBattery, "site_battery_charge_energy_today"}, 30308: {classBattery, "site_battery_charge_energy_total"},
	30312: {classBattery, "site_battery_discharge_energy_today"}, 30314: {classBattery, "site_battery_discharge_energy_total"},
	30322: {classBattery, "site_battery_rated_capacity"},
	30324: {classMeter, "site_consumption_energy_today"}, 30326: {classMeter, "site_consumption_energy_total"},
	30330: {classMeter, "site_grid_export_energy_today"}, 30332: {classMeter, "site_grid_export_energy_total"},
	30336: {classMeter, "site_grid_import_energy_today"}, 30338: {classMeter, "site_grid_import_energy_total"},
	30346: {classInverter, "site_pv_energy_today"}, 30348: {classInverter, "site_pv_energy_total"},
	30354: {classInverter, "site_pv_power"}, 30356: {classMeter, "site_consumption_power"},
	30358: {classMeter, "site_grid_exchange_power"}, 30360: {classBattery, "site_battery_power"},
	30364: {classInverter, "site_inverter_ac_power"}, 30368: {classBattery, "site_battery_state_of_charge"},
}

type huaweiBatteryPoint struct{ name, channel string }

// huaweiBatteryPoints is the table of the battery registers by offset. The
// channel is the storage unit, or the pack of the storage unit that the name
// states. States, fault identifiers and texts are not points.
var huaweiBatteryPoints = func() map[uint16]huaweiBatteryPoint {
	points := make(map[uint16]huaweiBatteryPoint)
	for channel, offsets := range map[string]map[uint16]string{
		"1": {37001: "power", 37003: "bus_voltage", 37004: "state_of_charge", 37007: "charge_rating", 37009: "discharge_rating",
			37015: "charge_energy_today", 37017: "discharge_energy_today", 37021: "bus_current", 37022: "pack_temperature",
			37025: "remaining_time", 37066: "charge_energy_total", 37068: "discharge_energy_total"},
		"2": {37743: "power", 37746: "charge_energy_today", 37748: "discharge_energy_today", 37750: "bus_voltage",
			37751: "bus_current", 37752: "pack_temperature", 37753: "charge_energy_total", 37755: "discharge_energy_total"},
	} {
		for offset, name := range offsets {
			points[offset] = huaweiBatteryPoint{"storage_unit_" + name, channel}
		}
	}
	for offset, name := range map[uint16]string{37046: "max_charge_power", 37048: "max_discharge_power", 37758: "rated_capacity",
		37760: "state_of_charge", 37763: "bus_voltage", 37764: "bus_current", 37765: "power", 37780: "charge_energy_total",
		37782: "discharge_energy_total", 37784: "charge_energy_today", 37786: "discharge_energy_today"} {
		points[offset] = huaweiBatteryPoint{name: "storage_system_" + name}
	}
	for unit := range uint16(2) {
		prefix := "storage_unit_" + strconv.Itoa(int(unit+1)) + "_pack_"
		for pack := range uint16(3) {
			channel := strconv.Itoa(int(pack + 1))
			origin := 38200 + 126*unit + 42*pack
			for offset, name := range map[uint16]string{29: "state_of_charge", 33: "power", 35: "voltage", 36: "current",
				38: "charge_energy_total", 40: "discharge_energy_total"} {
				points[origin+offset] = huaweiBatteryPoint{prefix + name, channel}
			}
			temperature := 38452 + 2*(unit*3+pack)
			points[temperature] = huaweiBatteryPoint{prefix + "max_temperature", channel}
			points[temperature+1] = huaweiBatteryPoint{prefix + "min_temperature", channel}
		}
	}
	return points
}()

// huaweiReading is one value of a read cycle. A retained value belongs to an
// earlier cycle, whose sample stays and ages.
type huaweiReading struct {
	key      pointKey
	unit     string
	decimal  huawei.Decimal
	known    bool
	retained bool
	received time.Time
}

func (p *retainedPoints) holdHuaweiReading(reading huaweiReading) error {
	native := reading.unit
	if strings.HasSuffix(reading.key.name, "power_factor") {
		native = "PF"
	}
	unit, ok := pointUnits[native]
	switch {
	case !ok || reading.retained:
		return nil
	case !reading.known:
		return p.absent(reading.key, unit)
	}
	number := decimalRat(big.NewInt(reading.decimal.Coefficient), reading.decimal.Exponent)
	return p.hold(reading.key, unit, number, reading.received)
}

// holdHuawei takes one read cycle. A point of a second or later configured unit
// carries its place among them.
func (p *retainedPoints) holdHuawei(cycle huawei.ProviderCycle, units []uint8) error {
	if p == nil {
		return nil
	}
	var readings []huaweiReading
	for _, child := range cycle.Children {
		place := slices.Index(units, child.UnitID) + 1
		if place == 0 {
			continue
		}
		facts := child.Reading.Facts()
		for _, rating := range child.Ratings {
			// A monitoring group can answer while the admission rating is
			// carried over with Retained false.
			if rating.Cycle == cycle.Cycle {
				facts = append(facts, rating)
			}
		}
		for _, fact := range facts {
			if reading, ok := huaweiChildReading(fact, huaweiPlace(place)); ok {
				readings = append(readings, reading)
			}
		}
	}
	readings = append(readings, huaweiMeterReadings(cycle, units)...)
	readings = append(readings, huaweiPlantReadings(cycle)...)
	readings = append(readings, huaweiSiteReadings(cycle)...)
	for _, reading := range readings {
		// Every value is received when its cycle completes, as in the semantic
		// publication: a paced cycle outlasts the freshness window, so the time
		// of the group read would hold its first values as stale.
		reading.received = cycle.CompletedAt
		if err := p.holdHuaweiReading(reading); err != nil {
			return err
		}
	}
	return nil
}

func huaweiPlace(place int) string {
	if place == 1 {
		return ""
	}
	return "p" + strconv.Itoa(place) + "."
}

func huaweiChildReading(fact huawei.SUN2000Fact, place string) (huaweiReading, bool) {
	reading := huaweiReading{unit: fact.Unit, decimal: fact.Value,
		known: fact.Availability == huawei.FactValue, retained: fact.Retained}
	if at := strings.LastIndex(fact.Key, ".storage."); at >= 0 {
		offset, err := strconv.ParseUint(fact.Key[at+len(".storage."):], 10, 16)
		point, ok := huaweiBatteryPoints[uint16(offset)]
		reading.key = pointKey{class: classBattery, name: place + point.name, channel: point.channel}
		return reading, err == nil && ok
	}
	name := fact.Key[strings.LastIndex(fact.Key, ".")+1:]
	indexed, ok := huaweiInverterPoints[name]
	reading.key = pointKey{class: classInverter, name: place + name}
	// The all-ones U32 word of a rating register is a register the inverter
	// does not implement.
	if (name == "rated_power" || name == "active_limit") && fact.Value.Coefficient == math.MaxUint32 {
		reading.known = false
	}
	if indexed {
		reading.key.channel = strconv.Itoa(fact.Index)
	}
	return reading, ok && indexed == (fact.Index > 0)
}

// huaweiGroupReading places a value of one register group. A refused group is
// never read again, and a group without an answer keeps its earlier sample.
func huaweiGroupReading(group huawei.ProviderGroupEvidence, reading huaweiReading) huaweiReading {
	reading.retained = group.Retained || group.Outcome != huawei.SUN2000GroupAnswered && !group.Refused
	reading.known = reading.known && !group.Refused
	return reading
}

func huaweiMeterReadings(cycle huawei.ProviderCycle, units []uint8) []huaweiReading {
	var readings []huaweiReading
	for _, group := range cycle.Meter {
		place := slices.Index(units, group.UnitID) + 1
		// Unit 0 is the built-in meter of the gateway itself, an EMMA. No
		// configured list holds it, and its points take no place.
		if group.UnitID == 0 {
			place = 1
		}
		if place == 0 {
			continue
		}
		for _, fact := range group.Facts {
			if !huaweiMeterPoints[fact.Key] {
				continue
			}
			readings = append(readings, huaweiGroupReading(group.ProviderGroupEvidence, huaweiReading{
				key: pointKey{class: classMeter, name: huaweiPlace(place) + fact.Key}, unit: fact.Unit,
				decimal: fact.Value, known: fact.Availability == huawei.FactValue,
			}))
		}
	}
	return readings
}

func huaweiPlantReadings(cycle huawei.ProviderCycle) []huaweiReading {
	var readings []huaweiReading
	for _, group := range cycle.Plant {
		for _, fact := range group.Facts {
			class := huaweiPlantPoints[fact.Key]
			if class == "" {
				continue
			}
			readings = append(readings, huaweiGroupReading(group.ProviderGroupEvidence, huaweiReading{
				key: pointKey{class: class, name: fact.Key}, unit: fact.Unit,
				decimal: fact.Value, known: fact.Availability == huawei.FactValue,
			}))
		}
	}
	return readings
}

func huaweiSiteReadings(cycle huawei.ProviderCycle) []huaweiReading {
	var readings []huaweiReading
	for _, group := range cycle.EMMASite {
		for _, fact := range group.Facts {
			point, ok := huaweiSitePoints[fact.Offset]
			if !ok {
				continue
			}
			coefficient := int64(fact.Signed)
			if strings.HasPrefix(fact.Type, "U") {
				coefficient = int64(fact.Unsigned) //nolint:gosec // A site counter stays far below the int64 range.
			}
			known := fact.Availability == huawei.FactValue && (!strings.HasPrefix(fact.Type, "U") || coefficient >= 0)
			readings = append(readings, huaweiGroupReading(group.ProviderGroupEvidence, huaweiReading{
				key: pointKey{class: point.class, name: point.name}, unit: fact.Unit,
				decimal: huawei.Decimal{Coefficient: coefficient, Exponent: fact.Exponent}, known: known,
			}))
		}
	}
	return readings
}
