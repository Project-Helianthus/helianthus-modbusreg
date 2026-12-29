package driver

import (
	"math/big"
	"slices"
	"time"

	"github.com/Project-Helianthus/helianthus-modbusreg/driver/evse/reader"
	"github.com/Project-Helianthus/helianthus-modbusreg/tesla"
)

// chargerPoint is one member of a charger message. Value reports whether the
// message states the member; a nil number is a stated member without a usable
// number.
type chargerPoint[M any] struct {
	name, unit string
	value      func(M) (*big.Rat, bool)
}

// chargerVitalsPoints is the table of the vitals. Flags, codes, the vehicle
// identification number, the ground resistance and the line current, whose unit
// is provisional, are not points.
var chargerVitalsPoints = []chargerPoint[tesla.WCVitals]{
	{"uptime", "s", func(v tesla.WCVitals) (*big.Rat, bool) { return chargerCount(v.UptimeSeconds) }},
	{"session_duration", "s", func(v tesla.WCVitals) (*big.Rat, bool) { return chargerCount(v.SessionDurationSeconds) }},
	{"pcba_temperature", "C", func(v tesla.WCVitals) (*big.Rat, bool) { return chargerNumber(v.PCBATempC) }},
	{"handle_temperature", "C", func(v tesla.WCVitals) (*big.Rat, bool) { return chargerNumber(v.HandleTempC) }},
	{"mcu_temperature", "C", func(v tesla.WCVitals) (*big.Rat, bool) { return chargerNumber(v.MCUTempC) }},
	{"input_thermopile_voltage", "V", func(v tesla.WCVitals) (*big.Rat, bool) { return chargerNumber(v.InputThermopileV) }},
	{"prox_voltage", "V", func(v tesla.WCVitals) (*big.Rat, bool) { return chargerNumber(v.ProxV) }},
	{"pilot_high_voltage", "V", func(v tesla.WCVitals) (*big.Rat, bool) { return chargerNumber(v.PilotHighV) }},
	{"pilot_low_voltage", "V", func(v tesla.WCVitals) (*big.Rat, bool) { return chargerNumber(v.PilotLowV) }},
	{"vehicle_voltage", "V", func(v tesla.WCVitals) (*big.Rat, bool) { return chargerNumber(v.VehicleAC.Value.VoltageVrms) }},
	{"line_earth_voltage", "V", func(v tesla.WCVitals) (*big.Rat, bool) { return chargerNumber(v.LineEarthVrms) }},
	{"neutral_earth_voltage", "V", func(v tesla.WCVitals) (*big.Rat, bool) { return chargerNumber(v.NeutralEarthVrms) }},
	{"instantaneous_power", "W", func(v tesla.WCVitals) (*big.Rat, bool) {
		// The wrapper states the value; a wrapper without its scalar is a zero.
		return shortestRat(float64(v.InstantaneousPowerWatts.Value.Value), 32), v.InstantaneousPowerWatts.Present
	}},
}

// chargerLifetimePoints is the table of the lifetime statistics. The connector
// cycles, which the specification leaves undescribed, are not a point.
var chargerLifetimePoints = []chargerPoint[tesla.WCLifetimeStats]{
	{"uptime", "s", func(s tesla.WCLifetimeStats) (*big.Rat, bool) { return chargerCount(s.UptimeSeconds) }},
	{"charging_time", "s", func(s tesla.WCLifetimeStats) (*big.Rat, bool) { return chargerCount(s.ChargingTimeSeconds) }},
	{"alert_count", "count", func(s tesla.WCLifetimeStats) (*big.Rat, bool) { return chargerCount(s.AlertCount) }},
	{"contactor_cycles", "count", func(s tesla.WCLifetimeStats) (*big.Rat, bool) { return chargerCount(s.ContactorCycles) }},
	{"contactor_cycles_loaded", "count", func(s tesla.WCLifetimeStats) (*big.Rat, bool) { return chargerCount(s.ContactorCyclesLoaded) }},
	{"thermal_foldbacks", "count", func(s tesla.WCLifetimeStats) (*big.Rat, bool) { return chargerCount(s.ThermalFoldbacks) }},
	{"charge_starts", "count", func(s tesla.WCLifetimeStats) (*big.Rat, bool) { return chargerCount(s.ChargeStarts) }},
	{"average_startup_temperature", "C", func(s tesla.WCLifetimeStats) (*big.Rat, bool) { return chargerNumber(s.AvgStartupTempC) }},
	{"charging_energy", "Wh", func(s tesla.WCLifetimeStats) (*big.Rat, bool) { return chargerEnergyNumber(s.ChargingEnergy) }},
	{"discharging_energy", "Wh", func(s tesla.WCLifetimeStats) (*big.Rat, bool) { return chargerEnergyNumber(s.DischargingEnergy) }},
}

func chargerNumber(field tesla.WCVitalsField[float32]) (*big.Rat, bool) {
	return shortestRat(float64(field.Value), 32), field.Present
}

func chargerCount[T uint32 | uint64](field tesla.WCVitalsField[T]) (*big.Rat, bool) {
	return new(big.Rat).SetUint64(uint64(field.Value)), field.Present
}

// chargerEnergyNumber takes a lifetime energy: accumulation type 1 without a
// period, and not negative. Another energy is no usable number.
func chargerEnergyNumber(field tesla.WCVitalsField[tesla.WCLifetimeAccumulatedEnergy]) (*big.Rat, bool) {
	energy := field.Value
	if !field.Present || !energy.EnergyWh.Present {
		return nil, false
	}
	if !energy.AccumulationType.Present || energy.AccumulationType.Value != 1 || energy.PeriodSeconds.Present || energy.EnergyWh.Value < 0 {
		return nil, true
	}
	return chargerNumber(energy.EnergyWh)
}

// declareCharger declares the points of each message that the charger is
// configured to read. A point answers from the reply the reader retains.
func (p *retainedPoints) declareCharger(config reader.ChargerConfig, charger *reader.ChargerReader) error {
	if p == nil {
		return nil
	}
	if slices.Contains(config.Operations, tesla.FC100OperationWCGetVitals) {
		if err := declareChargerPoints(p, "vitals.", chargerVitalsPoints, func() (tesla.WCVitals, time.Time, bool) {
			last, ok := charger.Vitals().Last()
			return last.Vitals, last.Receipt.Wall, ok
		}); err != nil {
			return err
		}
	}
	if !slices.Contains(config.Operations, tesla.FC100OperationWCGetLifetimeStats) {
		return nil
	}
	return declareChargerPoints(p, "lifetime.", chargerLifetimePoints, func() (tesla.WCLifetimeStats, time.Time, bool) {
		payload, _ := charger.Payload(reader.SlotLifetimeStatistics)
		if !payload.Present {
			return tesla.WCLifetimeStats{}, time.Time{}, false
		}
		reply, err := tesla.DecodeWCLifetimeReplayForFirmware(payload.Bytes, config.Version)
		if err != nil {
			return tesla.WCLifetimeStats{}, time.Time{}, false
		}
		stats, ok := reply.LifetimeStats()
		return stats, payload.Receipt.Wall, ok
	})
}

func declareChargerPoints[M any](p *retainedPoints, prefix string, rows []chargerPoint[M], last func() (M, time.Time, bool)) error {
	for _, row := range rows {
		key, unit := pointKey{class: classCharger, name: prefix + row.name}, pointUnits[row.unit]
		if err := p.declareHeld(key, unit.unit, func() (retainedSample, bool) {
			message, received, ok := last()
			if !ok {
				return retainedSample{}, false
			}
			value, stated := row.value(message)
			return p.sample(key, unit, value, received), stated
		}); err != nil {
			return err
		}
	}
	return nil
}
