package driver

import (
	"context"
	"fmt"
	"slices"
	"time"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/meter"
	"github.com/Project-Helianthus/helianthus-modbusreg/sunspec"
)

func (s sunSpecMeterSegment) addressedUnit(inverter uint8) uint8 {
	if s.Unit != nil {
		return *s.Unit
	}
	return inverter
}

// planSunSpecMeterUnits returns the units that are read for meters alone. A
// meter without a unit is in the chain of the first inverter unit.
func planSunSpecMeterUnits(inverters []uint8, options *sunSpecMeterOptions) ([]sunspec.AllowlistedUnit, error) {
	if options == nil {
		return nil, nil
	}
	type meterPosition struct {
		unit     uint8
		position uint32
	}
	positions := make(map[meterPosition]bool)
	grid := make(map[string]bool)
	addressed := make(map[uint8]bool)
	var units []sunspec.AllowlistedUnit
	for _, segment := range options.Meters {
		unit := segment.addressedUnit(inverters[0])
		if unit < 1 || unit > 247 || segment.Position < 2 {
			return nil, fmt.Errorf("invalid SunSpec meter unit %d or model position %d", unit, segment.Position)
		}
		position := meterPosition{unit, segment.Position}
		if positions[position] {
			return nil, fmt.Errorf("duplicate SunSpec meter assignment at unit %d position %d", unit, segment.Position)
		}
		positions[position] = true
		switch meter.Role(segment.Role) {
		case meter.RoleGridConnection:
			slot := segment.GridConnection
			if slot == "" || options.Site == "" || !slices.Contains(options.GridConnections, slot) || grid[slot] {
				return nil, fmt.Errorf("invalid or duplicate SunSpec meter grid connection %q", slot)
			}
			grid[slot] = true
		case "", meter.RoleFeeder:
			if segment.GridConnection != "" {
				return nil, fmt.Errorf("SunSpec meter role %q cannot select a grid connection", segment.Role)
			}
		default:
			return nil, fmt.Errorf("invalid SunSpec meter role %q", segment.Role)
		}
		if !slices.Contains(inverters, unit) && !addressed[unit] {
			addr := sunspec.AllowlistedUnit{UnitID: unit, Kind: sunspec.ChainUnitMeter}
			units = append(units, addr)
			addressed[unit] = true
		}
	}
	return units, nil
}

func (i *sunSpecInstance) publishExternalSunSpecMeters(ctx context.Context, session *endpointPublicationSession, publisher *meter.Publisher, sourceEpoch string) error {
	if len(i.config.meterUnits) == 0 {
		return nil
	}
	plan, err := sunspec.PlanAllowlistedUnits(sunspec.UnitAllowlist{
		Endpoint: i.config.tcp.Endpoint, Units: i.config.meterUnits,
		BaseCandidates: []uint16{sunSpecBase}, Limits: sunspec.ChainLimits{MaxTotalWords: 1024, MaxOccurrences: 32},
	})
	if err != nil {
		return err
	}
	for _, unit := range plan.Units() {
		snapshot, ok := i.access.readSunSpecMeter(ctx, unit)
		if !ok {
			// Leave the prior observation and its receipt in place to age normally.
			continue
		}
		actual := snapshot.SourceViews()[0].Record().UnitID
		receipt := sunSpecReceipt(snapshot, sourceEpoch, time.Now(), i.access.connectedAt)
		// A meter unit takes its place after the inverter units.
		place := len(i.config.options.Units) + 1 + slices.IndexFunc(i.config.meterUnits, func(configured sunspec.AllowlistedUnit) bool {
			return configured.UnitID == actual
		})
		if err := i.points.holdSunSpec(snapshot, place, receipt.Wall); err != nil {
			return fmt.Errorf("hold SunSpec meter unit %d points: %w", actual, err)
		}
		if err := i.publishSunSpecMeter(ctx, session, publisher, actual, snapshot, receipt, unit.Plan().SchemaRevision()); err != nil {
			return fmt.Errorf("publish SunSpec meter unit %d: %w", actual, err)
		}
	}
	return nil
}

func (a *tcpRegisterAccess) readSunSpecMeter(ctx context.Context, unit sunspec.UnitChain) (sunspec.ChainSnapshot, bool) {
	for requests := unit.NextRequests(); len(requests) != 0; requests = unit.NextRequests() {
		for _, request := range requests {
			read, err := modbus.NewReadRegistersRequest(request.Function(), request.Address(), request.WordCount())
			if err != nil {
				return sunspec.ChainSnapshot{}, false
			}
			view, err := a.read(ctx, unit.UnitID(), read, 1, 2*time.Second)
			if err != nil {
				return sunspec.ChainSnapshot{}, false
			}
			snapshot, err := unit.AdmitReplay(request, view)
			if err != nil {
				return sunspec.ChainSnapshot{}, false
			}
			if snapshot.RawWordCount() > 0 {
				_, complete := snapshot.WireChain()
				return snapshot, complete
			}
		}
	}
	return sunspec.ChainSnapshot{}, false
}
