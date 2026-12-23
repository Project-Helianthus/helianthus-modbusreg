package driver

import (
	"errors"
	"time"

	"github.com/Project-Helianthus/helianthus-modbusreg/sunspec"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

const modbusKind semdriver.DriverKind = "modbusreg"

// startRetry retries a failed start without end, with the times of the Gen 3
// charger unless the caller names others.
func startRetry(initial, ceiling time.Duration) semdriver.RetryPolicy {
	if initial <= 0 {
		initial = time.Second
	}
	if ceiling <= 0 {
		ceiling = 5 * time.Second
	}
	return semdriver.RetryPolicy{
		Budget:       1,
		InitialDelay: initial,
		MaxDelay:     ceiling,
		JitterRatio:  -1, // The host treats a negative ratio as zero jitter.
		Persistent: semdriver.PersistentRetry{
			Enabled: true, InitialDelay: initial, MaxDelay: ceiling,
		},
	}
}

// tcpStartRetry takes the backoff floor and ceiling of the endpoint's pacing
// when they are set.
func tcpStartRetry(pacing *tcpPacing) semdriver.RetryPolicy {
	if pacing == nil {
		return startRetry(0, 0)
	}
	return startRetry(pacing.BackoffFloor, pacing.BackoffCeiling)
}

type resolvedTCP struct {
	tcp         tcpOperand
	options     tcpOptions
	sunSpecPlan sunspec.ChainPlan
	meterUnits  []sunspec.AllowlistedUnit
	events      *huaweiTransportCounter
}

func planModbus(config semdriver.Config, options tcpOptions) (semdriver.InstancePlan, resolvedTCP, error) {
	options = options.withDefaults()
	resolved := resolvedTCP{options: options}
	if err := decodeOperand(config.Transport, &resolved.tcp); err != nil {
		return semdriver.InstancePlan{}, resolvedTCP{}, err
	}
	if resolved.tcp.Endpoint == "" || resolved.tcp.DialTimeout <= 0 || resolved.options.Label == "" {
		return semdriver.InstancePlan{}, resolvedTCP{}, errors.New("the Modbus TCP endpoint, timeout and label are required")
	}
	if options.SunSpecModels != nil && options.Family != "sunspec" {
		return semdriver.InstancePlan{}, resolvedTCP{}, errors.New("the configured model list requires the SunSpec family")
	}
	if options.Storage != nil {
		if options.Family != "sunspec" {
			return semdriver.InstancePlan{}, resolvedTCP{}, errors.New("the configured storage segments require the SunSpec family")
		}
		if err := options.Storage.Freshness.Validate(); err != nil {
			return semdriver.InstancePlan{}, resolvedTCP{}, err
		}
	}
	if options.PV != nil {
		if err := options.PV.validateFreshness(options.Family); err != nil {
			return semdriver.InstancePlan{}, resolvedTCP{}, err
		}
	}
	if options.Meter != nil {
		if options.Family != "sunspec" {
			return semdriver.InstancePlan{}, resolvedTCP{}, errors.New("the configured meter segments require the SunSpec family")
		}
		if err := options.Meter.Freshness.Validate(); err != nil {
			return semdriver.InstancePlan{}, resolvedTCP{}, err
		}
	}
	if options.HuaweiStorage != nil {
		if options.Family == "sunspec" {
			return semdriver.InstancePlan{}, resolvedTCP{}, errors.New("the configured Huawei battery requires a Huawei family")
		}
		if err := options.HuaweiStorage.Freshness.Validate(); err != nil {
			return semdriver.InstancePlan{}, resolvedTCP{}, err
		}
	}
	if options.HuaweiMeter != nil {
		if options.Family == "sunspec" {
			return semdriver.InstancePlan{}, resolvedTCP{}, errors.New("the configured Huawei meter requires a Huawei family")
		}
		if err := options.HuaweiMeter.Freshness.Validate(); err != nil {
			return semdriver.InstancePlan{}, resolvedTCP{}, err
		}
	}
	claim := semdriver.TransportClaim{
		Provider: "helianthus-modbus", ConfigKey: resolved.tcp.Endpoint,
		AccessDomain: "tcp", Share: semdriver.ShareExclusive,
	}
	switch resolved.options.Family {
	case "huawei.smartlogger":
		claim.LinkNodeSlot = resolved.options.Label
	case "sunspec":
		var err error
		resolved.sunSpecPlan, err = options.sunSpecAcquisitionPlan()
		if err != nil {
			return semdriver.InstancePlan{}, resolvedTCP{}, err
		}
		// Both gateway configuration versions use the established SunSpec unit.
		if resolved.options.Units == nil {
			resolved.options.Units = []uint8{1}
		} else if len(resolved.options.Units) != 1 || resolved.options.Units[0] != 1 {
			return semdriver.InstancePlan{}, resolvedTCP{}, errors.New("the configured SunSpec endpoint uses unit 1")
		}
		if storage := resolved.options.Storage; storage != nil && storage.formed {
			storage.formedUnit = resolved.options.Units[0]
		}
		resolved.meterUnits, err = planSunSpecMeterUnits(resolved.options.Units[0], options.Meter)
		if err != nil {
			return semdriver.InstancePlan{}, resolvedTCP{}, err
		}
	case "huawei.sdongle", "huawei.emma":
	default:
		return semdriver.InstancePlan{}, resolvedTCP{}, errors.New("unrecognized Modbus TCP family")
	}
	plan := semdriver.InstancePlan{
		Driver: modbusKind, Instance: semdriver.InstanceKey(config.Instance),
		Transports:  []semdriver.TransportClaim{claim},
		RetryPolicy: tcpStartRetry(resolved.options.Pacing),
	}
	if err := plan.Validate(); err != nil {
		return semdriver.InstancePlan{}, resolvedTCP{}, err
	}
	return plan, resolved, nil
}

type resolvedGrowatt struct {
	serial  serialOperand
	options growattOptions
}

func planGrowatt(config semdriver.Config, options growattOptions) (semdriver.InstancePlan, resolvedGrowatt, error) {
	resolved := resolvedGrowatt{options: options}
	if err := decodeOperand(config.Transport, &resolved.serial); err != nil {
		return semdriver.InstancePlan{}, resolvedGrowatt{}, err
	}
	if resolved.serial.SerialPath == "" || resolved.serial.ResponseTimeout <= 0 ||
		resolved.options.UnitID < 1 || resolved.options.UnitID > 247 {
		return semdriver.InstancePlan{}, resolvedGrowatt{}, errors.New("the Growatt RS-485 instance requires a serial endpoint, response timeout and valid unit")
	}
	if _, err := resolved.serial.timing(); err != nil {
		return semdriver.InstancePlan{}, resolvedGrowatt{}, err
	}
	if err := resolved.options.Freshness.Validate(); err != nil {
		return semdriver.InstancePlan{}, resolvedGrowatt{}, err
	}
	if resolved.options.Pacing.Cycle < 0 {
		return semdriver.InstancePlan{}, resolvedGrowatt{}, errors.New("the Growatt serial cycle cannot be negative")
	}
	plan := semdriver.InstancePlan{
		Driver: modbusKind, Instance: semdriver.InstanceKey(config.Instance),
		Transports: []semdriver.TransportClaim{{
			Provider: "helianthus-modbus", ConfigKey: resolved.serial.SerialPath,
			AccessDomain: "serial", Share: semdriver.ShareExclusive,
		}},
		RetryPolicy: startRetry(0, 0),
	}
	if err := plan.Validate(); err != nil {
		return semdriver.InstancePlan{}, resolvedGrowatt{}, err
	}
	return plan, resolved, nil
}
