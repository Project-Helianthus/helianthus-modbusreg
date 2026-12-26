package pv

import (
	"strconv"
	"strings"

	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

const (
	pvID      semreg.DefinitionID    = "helianthus.pack.pv"
	infraID   semreg.DefinitionID    = "helianthus.pack.infrastructure"
	packVer   semreg.SemanticVersion = "1.0.0"
	coreOwner semreg.DefinitionID    = "helianthus.semantic.kernel"

	equipmentID semreg.DefinitionID = "helianthus.pack.equipment"

	kindSystem    semreg.DefinitionID = "resource.pv_system"
	kindInverter  semreg.DefinitionID = "resource.inverter"
	kindPhase     semreg.DefinitionID = "resource.phase"
	kindLinePair  semreg.DefinitionID = "resource.line_pair"
	kindInput     semreg.DefinitionID = "resource.dc_input"
	kindString    semreg.DefinitionID = "resource.pv_string"
	kindEquipment semreg.DefinitionID = "resource.equipment"

	dimSystem   semreg.DefinitionID = "pv.dimension.system"
	dimInverter semreg.DefinitionID = "pv.dimension.inverter"
	dimPhase    semreg.DefinitionID = "pv.dimension.phase"
	dimInput    semreg.DefinitionID = "pv.dimension.input"
	dimString   semreg.DefinitionID = "pv.dimension.string"
	dimLinePair semreg.DefinitionID = "infrastructure.dimension.line_pair"

	dimEquipmentUnit semreg.DefinitionID = "equipment.dimension.unit"

	unitWatt   semreg.DefinitionID = "unit.watt"
	unitJoule  semreg.DefinitionID = "unit.joule"
	unitRatio  semreg.DefinitionID = "unit.ratio"
	unitHertz  semreg.DefinitionID = "unit.hertz"
	unitVolt   semreg.DefinitionID = "unit.volt"
	unitAmpere semreg.DefinitionID = "unit.ampere"
	unitVA     semreg.DefinitionID = "unit.volt_ampere"
	unitVar    semreg.DefinitionID = "unit.volt_ampere_reactive"
	unitKelvin semreg.DefinitionID = "unit.kelvin"
)

var (
	pvPack    = semreg.PackRef{ID: pvID, Version: packVer}
	infraPack = semreg.PackRef{ID: infraID, Version: packVer}

	equipmentPack = semreg.PackRef{ID: equipmentID, Version: packVer}
)

func pvDef(id semreg.DefinitionID) semreg.DefinitionRef {
	return semreg.DefinitionRef{Pack: pvPack, ID: id, Version: packVer}
}

func infraDef(id semreg.DefinitionID) semreg.DefinitionRef {
	return semreg.DefinitionRef{Pack: infraPack, ID: id, Version: packVer}
}

func equipmentDef(id semreg.DefinitionID) semreg.DefinitionRef {
	return semreg.DefinitionRef{Pack: equipmentPack, ID: id, Version: packVer}
}

func coreDef(id semreg.DefinitionID) semreg.DefinitionRef {
	return semreg.DefinitionRef{Pack: semreg.PackRef{ID: coreOwner, Version: packVer}, ID: id, Version: packVer}
}

// Config is the configuration of one producer instance.
//
// System is the configured PV system slot that groups every SunSpec device of
// the instance; empty, each device is its own PV system, anchored on the slot
// of its inverter. Endpoint is the slot of the endpoint equipment that relays
// every device of a SunSpec chain; empty, the relation stays unknown.
// LoggerSlot is the immutable link node slot of the logger that owns the link
// equipment, reserved before any exchange; empty, the logger relation stays
// unknown. The Huawei children are anchored on ChildSlot and the routed unit;
// empty, on the instance key. UnitSlot adds the unit to the identity slot of a
// SunSpec device read on a unit other than 1, so that the units of one endpoint
// keep separate devices. Freshness applies to every value; when it is the zero
// policy, each value takes the policy of its kind from FreshnessByKind.
type Config struct {
	Installation string
	Driver       driver.DriverKind
	Instance     driver.InstanceKey
	Bridge       driver.BridgeID
	System       string
	Endpoint     string
	LoggerSlot   string
	ChildSlot    string
	UnitSlot     bool
	Freshness    semreg.FreshnessPolicy

	FreshnessByKind FreshnessByKind
}

// PlantSlot is the slot of the PV system that carries the plant values of a
// Huawei gateway: the configured system, or the instance key. An instance key
// that is also a possible child slot takes a suffix, so that a plant total and
// a child total keep separate subjects.
func (c Config) PlantSlot() string {
	if c.System != "" {
		return c.System
	}
	slot := string(c.Instance)
	if unit, ok := strings.CutPrefix(slot, c.ChildSlot+"/"); ok && c.ChildSlot != "" {
		if number, err := strconv.ParseUint(unit, 10, 8); err == nil && strconv.FormatUint(number, 10) == unit {
			return slot + "/plant"
		}
	}
	return slot
}

// FreshnessByKind holds one policy for each kind of PV value: energy counters,
// status symbols, and every other reading.
type FreshnessByKind struct {
	Telemetry   semreg.FreshnessPolicy
	Accumulator semreg.FreshnessPolicy
	Status      semreg.FreshnessPolicy
}

func (c Config) validateFreshness() error {
	if c.Freshness != (semreg.FreshnessPolicy{}) {
		return c.Freshness.Validate()
	}
	for _, policy := range []semreg.FreshnessPolicy{c.FreshnessByKind.Telemetry, c.FreshnessByKind.Accumulator, c.FreshnessByKind.Status} {
		if err := policy.Validate(); err != nil {
			return err
		}
	}
	return nil
}

func (c Config) freshnessOf(el element) semreg.FreshnessPolicy {
	switch {
	case c.Freshness != (semreg.FreshnessPolicy{}):
		return c.Freshness
	case el.unit == unitJoule:
		return c.FreshnessByKind.Accumulator
	case el == operatingEl || el == deratingEl || el == faultEl || el == functionalStatesEl || el == failureStatesEl:
		return c.FreshnessByKind.Status
	}
	return c.FreshnessByKind.Telemetry
}

// Allocator turns a node key into its resource id.
type Allocator interface {
	Allocate(driver.NodeKey) (semreg.ResourceID, error)
}
