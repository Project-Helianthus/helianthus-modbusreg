package driver

import (
	"context"
	"errors"
	"math"
	"time"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
	modbussession "github.com/Project-Helianthus/helianthus-modbus/session"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// StartupRequirement returns the startup time to allow for one attempt of an
// enabled S-Dongle or SmartLogger instance. It uses the same configuration as
// Plan, without registering a plan or opening a connection. Disabled instances
// and other families return zero. The caller supplies its positive allowance
// for local publication and cleanup. Persistent host retries each get their
// own startup budget.
func (*Factory) StartupRequirement(config semdriver.Config, cleanup time.Duration) (time.Duration, error) {
	record, err := resolveFactoryPlan(config)
	if err != nil {
		return 0, rejectedConfiguration(err)
	}
	if !record.enabled || record.tcp == nil {
		return 0, nil
	}
	switch record.tcp.options.Family {
	case familySDongle, familySmartLogger:
		budget, err := huaweiStartupRequirement(*record.tcp, cleanup)
		return budget, rejectedConfiguration(err)
	default:
		return 0, nil
	}
}

func huaweiStartupRequirement(config resolvedTCP, cleanup time.Duration) (time.Duration, error) {
	if cleanup <= 0 {
		return 0, errors.New("positive cleanup allowance required for Huawei startup")
	}
	var settle, gap time.Duration
	if p := config.options.Pacing; p != nil {
		settle, gap = p.Settle, p.Gap
		if settle < 0 || gap < 0 || p.Cycle < 0 || p.BackoffFloor < 0 || p.BackoffCeiling < 0 {
			return 0, errors.New("negative pacing duration for Huawei startup")
		}
	}
	transport, err := config.endpointConfig()
	if err != nil {
		return 0, err
	}
	if _, err := modbus.NewTCPEndpoint(transport); err != nil {
		return 0, err
	}
	provider, err := newPacedHuaweiReadProvider(config)
	if err != nil {
		return 0, err
	}
	acquisition, err := provider.StartupReadBudget(settle, gap)
	if err != nil {
		return 0, err
	}
	budget := acquisition
	add := func(duration time.Duration) bool {
		if duration > math.MaxInt64-budget {
			return false
		}
		budget += duration
		return true
	}
	overflow := errors.New("computed Huawei startup requirement overflows time.Duration")
	if !add(config.tcp.DialTimeout) || !add(cleanup) {
		return 0, overflow
	}
	if config.options.PV != nil && !config.options.PV.formed {
		// With explicit PV, each admitted inverter can start an active-power
		// owner and an export owner. The gateway can also own export. Each
		// owner reads one setting with ordinary TCP pacing and no retry.
		limitReads := 2*len(config.options.Units) + 1
		attempt := modbussession.SessionTimeout(context.Background())
		for range limitReads {
			if !add(gap) || !add(attempt) {
				return 0, overflow
			}
		}
	}
	return budget, nil
}
