package reader

import (
	"math/big"
	"strings"
	"sync"

	"github.com/Project-Helianthus/helianthus-modbusreg/tesla"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
)

const (
	elementStationCharged    = "evse.energy.station_lifetime_charged"
	elementStationDischarged = "evse.energy.station_lifetime_discharged"
	roleStation              = Role("station")
)

type stationEnergyFeed struct {
	mu       sync.Mutex
	latest   Receipt
	observed [2]Fact
}

func (f *stationEnergyFeed) ingest(stats tesla.WCLifetimeStats, at Receipt) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.latest.RequestID != 0 && !at.After(f.latest) {
		return false
	}
	f.latest = at
	changed := false
	for i, member := range [2]tesla.WCVitalsField[tesla.WCLifetimeAccumulatedEnergy]{stats.ChargingEnergy, stats.DischargingEnergy} {
		number, ok := stationEnergyJoules(member)
		if !ok {
			continue
		}
		element := [2]string{elementStationCharged, elementStationDischarged}[i]
		f.observed[i] = Fact{Element: element, Role: roleStation, Receipt: at, joules: number}
		changed = true
	}
	return changed
}

func (f *stationEnergyFeed) appendFacts(facts []Fact) []Fact {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, fact := range f.observed {
		if fact.Element != "" {
			facts = append(facts, fact)
		}
	}
	return facts
}

// The documented lifetime reply reports accumulation type 1. Period-bearing
// values have no established lifetime interpretation. Use the exact binary32
// value, with no rounding into the canonical decimal's representation.
func stationEnergyJoules(member tesla.WCVitalsField[tesla.WCLifetimeAccumulatedEnergy]) (semreg.Decimal, bool) {
	energy := member.Value
	if !member.Present || !energy.EnergyWh.Present || !energy.AccumulationType.Present ||
		energy.AccumulationType.Value != 1 || energy.PeriodSeconds.Present {
		return semreg.Decimal{}, false
	}
	number := new(big.Rat).SetFloat64(float64(energy.EnergyWh.Value))
	if number == nil || number.Sign() < 0 {
		return semreg.Decimal{}, false
	}
	number.Mul(number, big.NewRat(3600, 1))
	if number.Sign() == 0 {
		return semreg.Decimal{Coefficient: "0"}, true
	}
	// The reduced denominator is a power of two, so this many decimal
	// places is sufficient for its terminating expansion.
	places := number.Denom().BitLen() - 1
	coefficient := strings.TrimLeft(strings.ReplaceAll(number.FloatString(places), ".", ""), "0")
	canonical := strings.TrimRight(coefficient, "0")
	trimmed := len(coefficient) - len(canonical)
	decimal := semreg.Decimal{Coefficient: canonical, Exponent10: int32(trimmed - places)}
	return decimal, decimal.Validate() == nil
}

func (r *ChargerReader) ingestStationEnergy(record tesla.Gen3ReadRecord) bool {
	const operation = tesla.FC100OperationWCGetLifetimeStats
	if r.pub.stationResource == "" || !r.correlated(record, operation) {
		return false
	}
	latest, ok := r.acq.Retained(operation)
	if !ok || !latest.Current || receiptOf(latest.LastGood) != receiptOf(record) {
		return false
	}
	stats, typed := latest.LastGood.LifetimeStats()
	return typed && r.stationEnergy.ingest(stats, receiptOf(latest.LastGood))
}
