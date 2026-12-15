package fronius

import (
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/Project-Helianthus/helianthus-modbusreg/sunspec"
)

const (
	batteryVoltage = "mppt.module.dc_voltage"
	batteryEnergy  = "mppt.module.dc_energy"
)

// SunSpecBatteryReading qualifies a Model 160 DCV or DCWH observation for
// the inverter battery port. A nil Value leaves the battery meaning open;
// Validity always describes the original SunSpec decoding.
type SunSpecBatteryReading struct {
	Occurrence uint32               `json:"occurrence"`
	Group      uint16               `json:"group"`
	Point      string               `json:"point"`
	Field      string               `json:"field"`
	Unit       string               `json:"unit"`
	Raw        []uint16             `json:"raw"`
	ScaleRaw   []uint16             `json:"scale_raw"`
	Scale      *int16               `json:"scale,omitempty"`
	Validity   sunspec.ValueState   `json:"validity"`
	Role       string               `json:"role,omitempty"`
	Software   string               `json:"software,omitempty"`
	Direction  string               `json:"direction,omitempty"`
	Sources    []sunspec.SourceSpan `json:"sources"`
	Native     *sunspec.Decimal     `json:"native,omitempty"`
	Value      *sunspec.Decimal     `json:"value,omitempty"`
	Reason     string               `json:"reason,omitempty"`
}

// SunSpecBatteryReadings interprets battery groups over the decisions of a
// single terminal chain. It leaves the standard decisions and their facts intact.
func SunSpecBatteryReadings(decisions []sunspec.CapabilityDecision) []SunSpecBatteryReading {
	var readings []SunSpecBatteryReading
	for _, d := range decisions {
		if d.ProfileID() != sunspec.MPPTMonitoringCapabilityID || !d.Admitted() {
			continue
		}
		src, hasSource := d.SourceOccurrence()
		common, hasCommon := d.CommonOccurrence()
		if !hasSource || !hasCommon {
			continue
		}
		registry, err := sunspec.NewStandardSunSpecDecoderRegistry(src.SchemaRevision)
		if err != nil {
			continue
		}
		identity, err := registry.DecodeOccurrence(common)
		if err != nil {
			continue
		}
		manufacturer, _ := identity.TextFact("device.manufacturer")
		if manufacturer != sunSpecManufacturer {
			continue
		}
		model, err := registry.DecodeOccurrence(src)
		if err != nil || !model.GeometryValid() {
			continue
		}
		readings = append(readings, batteryReadings(d, decisions, identity, model)...)
	}
	return readings
}

func batteryReadings(d sunspec.CapabilityDecision, decisions []sunspec.CapabilityDecision, identity, model sunspec.DecodedModel) []SunSpecBatteryReading {
	software, _ := identity.TextFact("device.version")
	mode := batteryReportingMode(software)
	modelName, _ := identity.TextFact("device.model")
	chargeGroup := batteryChargeGroup(modelName, model.Key().ModelLength)
	direction, layoutOK := batterySegment(d, decisions, identity.Ordinal(), chargeGroup)
	entries := d.RepeatedEntries()
	byGroup := make(map[uint16]sunspec.CapabilityEntry, len(entries))
	idCount := make(map[string]int, len(entries))
	for _, e := range entries {
		byGroup[e.Index] = e
		id, _, _ := SunSpecMPPTIdentity(e)
		idCount[id]++
	}
	var readings []SunSpecBatteryReading
	for _, f := range model.Facts() {
		if f.FieldID != batteryVoltage && f.FieldID != batteryEnergy {
			continue
		}
		group := f.RepeatIndex
		entry := byGroup[group]
		id, role, _ := SunSpecMPPTIdentity(entry)
		possibleBattery := chargeGroup != 0 && (group == chargeGroup || group == chargeGroup+1)
		if role == "pv" || (!possibleBattery && role != "storage") {
			continue
		}
		reading := SunSpecBatteryReading{Occurrence: model.Ordinal(), Group: group, Point: f.PointName, Field: f.FieldID, Unit: f.Unit,
			Raw: f.Value.RawWords(), Validity: f.Value.State(), Sources: model.SourceSpans(), Software: software, Direction: direction}
		scaleID := "mppt.scale.dc_voltage"
		if f.FieldID == batteryEnergy {
			scaleID = "mppt.scale.dc_energy"
		}
		scale, _ := model.Fact(scaleID)
		reading.ScaleRaw = scale.Value.RawWords()
		if exponent, ok := scale.Value.Signed(); ok && scale.Value.State() == sunspec.ValueValid {
			sf := int16(exponent)
			reading.Scale = &sf
		}
		if layoutOK && possibleBattery && idCount[id] == 1 && id == strconv.Itoa(int(group)) {
			label := "StCha " + id
			directionalRole := "charging"
			if group == chargeGroup+1 {
				label, directionalRole = "StDisCha "+id, "discharging"
			}
			for _, fact := range entry.Facts {
				if fact.FieldID() == "mppt.module.label" {
					if text, _ := fact.Value().Text(); strings.TrimSpace(text) == label {
						reading.Role = directionalRole
					}
				}
			}
		}
		if native, ok := f.Value.Decimal(); ok && reading.Validity == sunspec.ValueValid {
			reading.Native = &native
		}
		reading.interpret(mode)
		readings = append(readings, reading)
	}
	return readings
}

func batteryChargeGroup(model string, length uint16) uint16 {
	tokens := strings.Fields(strings.ToLower(model))
	gen24, verto := slices.Contains(tokens, "gen24"), slices.Contains(tokens, "verto")
	switch {
	case gen24 && !verto && length == 88:
		return 3
	case verto && !gen24 && length == 108:
		return 4
	}
	return 0
}

func batterySegment(mppt sunspec.CapabilityDecision, decisions []sunspec.CapabilityDecision, common uint32, chargeGroup uint16) (direction string, layoutOK bool) {
	views := mppt.SourceViews()
	if chargeGroup == 0 || !singleSunSpecSource(views) {
		return "", false
	}
	var inverters, groups, storage int
	var inverter uint16
	for _, d := range decisions {
		c, ok := d.CommonOccurrence()
		if !ok || c.Ordinal != common {
			continue
		}
		source, ok := d.SourceOccurrence()
		if !ok {
			continue
		}
		switch {
		case d.ProfileID() == sunspec.InverterMonitoringCapabilityID:
			inverters++
			inverter = source.ModelID()
		case d.ProfileID() == sunspec.MPPTMonitoringCapabilityID:
			groups++
		case d.ProfileID() == sunspec.StorageMonitoringCapabilityID && source.ModelID() == 124:
			storage++
			if d.Admitted() && reflect.DeepEqual(views, d.SourceViews()) {
				for _, fact := range d.Facts() {
					if fact.FieldID() == "storage.status.charge_state" {
						if _, symbol, _ := fact.Value().Enum(); symbol == "CHARGING" || symbol == "DISCHARGING" {
							direction = strings.ToLower(symbol)
						}
					}
				}
			}
		}
	}
	// The corresponding Model 124 supplies direction for the battery on this
	// layout. Multiple candidates cannot establish which battery it describes.
	if storage != 1 {
		direction = ""
	}
	if inverters != 1 || groups != 1 || storage > 1 {
		return "", false
	}
	switch inverter {
	case 103, 113:
		return direction, true
	case 101, 111:
		return direction, chargeGroup == 3
	}
	return "", false
}

var batterySoftwareVersion = regexp.MustCompile(`^([1-9][0-9]*)\.(0|[1-9][0-9]*)(\.(0|[1-9][0-9]*)(-(0|[1-9][0-9]*))?)?$`)

func batteryReportingMode(software string) string {
	match := batterySoftwareVersion.FindStringSubmatch(software)
	if match == nil {
		return ""
	}
	major, majorErr := strconv.Atoi(match[1])
	minor, minorErr := strconv.Atoi(match[2])
	if majorErr != nil || minorErr != nil {
		return ""
	}
	if major == 1 && minor <= 30 {
		return "directional"
	}
	return "continuous"
}

func (r *SunSpecBatteryReading) interpret(mode string) {
	zero := slices.Equal(r.Raw, []uint16{0}) || slices.Equal(r.Raw, []uint16{0, 0})
	counterZero := r.Field == batteryEnergy && zero && r.Validity == sunspec.ValueNotAccumulated
	switch {
	case r.Role == "":
		r.Reason = "unknown_group"
	case r.Scale == nil || (r.Validity != sunspec.ValueValid && !counterZero):
		r.Reason = "invalid_reading"
	case mode == "":
		r.Reason = "unknown_software"
	case r.Direction == "" && (zero || mode == "directional"):
		r.Reason = "unknown_direction"
	case mode == "directional" && r.Direction != r.Role:
		r.Reason = "inactive_direction"
	case counterZero && mode == "continuous":
		r.Value = &sunspec.Decimal{Exponent: *r.Scale}
	case r.Native != nil:
		value := *r.Native
		r.Value = &value
	default:
		r.Reason = string(r.Validity)
	}
}
