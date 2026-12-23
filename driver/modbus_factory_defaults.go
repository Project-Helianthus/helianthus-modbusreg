package driver

import (
	"encoding/json"
	"errors"
	"strings"

	"github.com/Project-Helianthus/helianthus-modbusreg/driver/pv"
	"github.com/Project-Helianthus/helianthus-modbusreg/sunspec"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
)

const (
	familySunSpec     = "sunspec"
	familySmartLogger = "huawei.smartlogger"
	familySDongle     = "huawei.sdongle"
	familyEMMA        = "huawei.emma"
)

func defaultPolicy(id semreg.PolicyID, fresh, retain semreg.Uint64) semreg.FreshnessPolicy {
	return semreg.FreshnessPolicy{PolicyID: id, Version: "1.0.0", FreshForNS: fresh, RetainForNS: retain, MaxWallUncertaintyNS: "0"}
}

// defaultPVFreshness returns the policies of the PV values of a family.
// helianthus-gateway holds SunSpec values to a policy per value kind and every
// Huawei value to one telemetry policy; the values of an EMMA take that
// telemetry policy too. Another family has no default.
func defaultPVFreshness(family string) (pv.FreshnessByKind, bool) {
	switch family {
	case familySunSpec:
		return pv.FreshnessByKind{
			Telemetry:   defaultPolicy("pv.telemetry.fast.v1", "30000000000", "300000000000"),
			Accumulator: defaultPolicy("pv.accumulator.v1", "900000000000", "86400000000000"),
			Status:      defaultPolicy("pv.status.v1", "60000000000", "600000000000"),
		}, true
	case familySmartLogger, familySDongle, familyEMMA:
		telemetry := defaultPolicy("pv.telemetry.fast.v1", "60000000000", "300000000000")
		return pv.FreshnessByKind{Telemetry: telemetry, Accumulator: telemetry, Status: telemetry}, true
	}
	return pv.FreshnessByKind{}, false
}

// withDefaultBatteryFreshness fills an absent policy with the one
// helianthus-gateway publishes battery values under.
func withDefaultBatteryFreshness(policy semreg.FreshnessPolicy) semreg.FreshnessPolicy {
	if policy == (semreg.FreshnessPolicy{}) {
		return defaultPolicy("policy:gateway-storage-native-receipt", "60000000000", "300000000000")
	}
	return policy
}

// validateHeldFreshness refuses an incomplete policy that the options hold,
// the empty object included. The decoded blocks cannot tell an empty policy
// from an absent one, and only an absent one takes the default.
func validateHeldFreshness(options json.RawMessage) error {
	type block struct {
		Freshness *semreg.FreshnessPolicy `json:"freshness"`
	}
	var held struct {
		PV            block `json:"pv"`
		Storage       block `json:"storage"`
		Meter         block `json:"meter"`
		ProtocolII    block `json:"protocol_ii"`
		HuaweiStorage block `json:"huawei_storage"`
		HuaweiMeter   block `json:"huawei_meter"`
		Growatt       block `json:"growatt_bms_rs485"`
		SunSpecRTU    struct {
			PV block `json:"pv"`
		} `json:"sunspec_rtu"`
	}
	if err := json.Unmarshal(options, &held); err != nil {
		return errors.New("invalid Modbus configuration object")
	}
	for _, operand := range []block{held.PV, held.Storage, held.Meter, held.ProtocolII, held.HuaweiStorage, held.HuaweiMeter, held.Growatt, held.SunSpecRTU.PV} {
		if operand.Freshness != nil {
			if err := operand.Freshness.Validate(); err != nil {
				return err
			}
		}
	}
	return nil
}

func (o tcpOptions) withDefaults() tcpOptions {
	if _, publishes := defaultPVFreshness(o.Family); publishes && o.PV == nil {
		o.PV = &pvOptions{formed: true}
	}
	if o.Storage != nil {
		block := *o.Storage
		block.Freshness = withDefaultBatteryFreshness(block.Freshness)
		o.Storage = &block
	}
	if o.Meter != nil {
		block := *o.Meter
		block.Freshness = withDefaultMeterFreshness(familySunSpec, block.Freshness)
		o.Meter = &block
	}
	if o.HuaweiStorage != nil {
		block := *o.HuaweiStorage
		block.Freshness = withDefaultBatteryFreshness(block.Freshness)
		o.HuaweiStorage = &block
	}
	if o.HuaweiMeter != nil {
		block := *o.HuaweiMeter
		block.Freshness = withDefaultMeterFreshness(o.Family, block.Freshness)
		o.HuaweiMeter = &block
	}
	return o.withFormedSunSpecBlocks().withFormedHuaweiBlocks()
}

// withFormedSunSpecBlocks forms the battery and meter blocks of a SunSpec
// endpoint whose options hold no PV, storage or meter block. A formed block
// names no resource: the publishers take each storage and meter model of the
// chain and anchor it on the unit and its position. An endpoint that holds a
// block publishes what its blocks state.
func (o tcpOptions) withFormedSunSpecBlocks() tcpOptions {
	if o.Family != familySunSpec || !o.PV.formed || o.Storage != nil || o.Meter != nil {
		return o
	}
	o.Storage = &sunSpecStorageOptions{Freshness: withDefaultBatteryFreshness(semreg.FreshnessPolicy{}), formed: true}
	o.Meter = &sunSpecMeterOptions{Freshness: withDefaultMeterFreshness(o.Family, semreg.FreshnessPolicy{}), formed: true}
	return o
}

// withDefaultMeterFreshness fills an absent meter policy with the telemetry
// policy of the family, so that the values of one read cycle age together.
func withDefaultMeterFreshness(family string, policy semreg.FreshnessPolicy) semreg.FreshnessPolicy {
	if policy != (semreg.FreshnessPolicy{}) {
		return policy
	}
	defaults, _ := defaultPVFreshness(family)
	return defaults.Telemetry
}

// siteSlot is the slot of the site battery and of the grid point of an EMMA
// endpoint whose options name none.
func siteSlot(label string) string { return label + "/site" }

// withFormedHuaweiBlocks forms the battery and meter blocks a Huawei endpoint
// does not hold. A formed block names no resource: the publishers take each
// battery and meter of the read cycle and anchor it on the endpoint label and
// its unit. An EMMA also takes its site battery and grid point.
func (o tcpOptions) withFormedHuaweiBlocks() tcpOptions {
	switch o.Family {
	case familySmartLogger, familySDongle, familyEMMA:
	default:
		return o
	}
	if o.HuaweiStorage == nil {
		o.HuaweiStorage = &huaweiStorageOptions{Freshness: withDefaultBatteryFreshness(semreg.FreshnessPolicy{}), formed: true}
		if o.Family == familyEMMA {
			o.HuaweiStorage.EMMASite = siteSlot(o.Label)
		}
	}
	if o.HuaweiMeter == nil {
		o.HuaweiMeter = &huaweiMeterOptions{Freshness: withDefaultMeterFreshness(o.Family, semreg.FreshnessPolicy{}), formed: true}
		if o.Family == familyEMMA {
			o.HuaweiMeter.GridPoints = []huaweiGridPointOption{{Slot: siteSlot(o.Label)}}
		}
	}
	return o
}

// connectionOnlySunSpec reports a SunSpec endpoint whose options hold no PV,
// storage or meter block. A formed block is not one the options hold.
func (o tcpOptions) connectionOnlySunSpec() bool {
	return o.Family == familySunSpec && o.PV != nil && o.PV.formed &&
		(o.Storage == nil || o.Storage.formed) && (o.Meter == nil || o.Meter.formed)
}

// sunSpecAcquisitionPlan returns the plan of the endpoint's chain walk. A
// connection-only endpoint starts its native settings from the same walk, so
// the walk takes the word bound of the native settings owner.
func (o tcpOptions) sunSpecAcquisitionPlan() (sunspec.ChainPlan, error) {
	plan, err := sunSpecAcquisitionPlan(o.SunSpecModels)
	if err != nil || !o.connectionOnlySunSpec() {
		return plan, err
	}
	bounds := plan.Limits()
	bounds.MaxTotalWords = 4096
	return sunspec.NewListedChainPlan(o.SunSpecModels, []uint16{sunSpecBase}, bounds)
}

// withDefaults leaves an absent battery and system absent: helianthus-gateway
// publishes the RS-485 pack alone.
func (o growattOptions) withDefaults() growattOptions {
	o.Freshness = withDefaultBatteryFreshness(o.Freshness)
	return o
}

// takesDefaults reports whether absent PV operands take the defaults of the
// family. An EMMA takes them only without a PV block: a block it holds states
// its own freshness, and without a system its children stay on the instance key.
func (o pvOptions) takesDefaults(family string) bool {
	_, publishes := defaultPVFreshness(family)
	return publishes && (family != familyEMMA || o.formed)
}

func (o pvOptions) validateFreshness(family string) error {
	if o.takesDefaults(family) && o.Freshness == (semreg.FreshnessPolicy{}) {
		return nil
	}
	return o.Freshness.Validate()
}

// configure completes a producer configuration with the PV operands. Without a
// system operand the resources take the default slots, which an installation
// keeps across restarts: a SunSpec system shares the slot of its inverter's
// Common identity, and a Huawei child is anchored on the endpoint label and its
// unit.
func (o pvOptions) configure(family, label string, config pv.Config) pv.Config {
	config.System, config.Freshness = o.System, o.Freshness
	config.FreshnessByKind, _ = defaultPVFreshness(family)
	if o.takesDefaults(family) && family != familySunSpec && o.System == "" {
		config.ChildSlot = label
	}
	return config
}

// settingNodes returns the PV nodes under the plant and child slots the setting
// owners look up, which name the instance key. The resource references are
// unchanged.
func (i *huaweiInstance) settingNodes(nodes []pv.Node) []pv.Node {
	config := i.config.options.PV.configure(i.config.options.Family, i.config.options.Label, pv.Config{Instance: i.plan.Instance})
	if config.ChildSlot == "" {
		return nodes
	}
	named := append([]pv.Node(nil), nodes...)
	for index := range named {
		slot := &named[index].Key.Anchor.Slot
		if *slot == config.PlantSlot() {
			*slot = string(i.plan.Instance)
		} else if unit, ok := strings.CutPrefix(*slot, config.ChildSlot+"/"); ok {
			*slot = string(i.plan.Instance) + "/" + unit
		}
	}
	return named
}
