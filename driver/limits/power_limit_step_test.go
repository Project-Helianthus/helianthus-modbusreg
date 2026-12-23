package limits

import (
	"context"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-modbusreg/sunspec"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/operation"
)

func watts(coefficient string, exponent int32) semreg.Decimal {
	return semreg.Decimal{Coefficient: coefficient, Exponent10: exponent}
}

func TestPowerGridStep(t *testing.T) {
	for _, tc := range []struct {
		name     string
		grid     powerGrid
		step     semreg.Decimal
		known    bool
		on, off  semreg.Decimal
		neverOff bool
	}{
		{name: "tenths of a percent", grid: powerGrid{sunspec.Decimal{Coefficient: 8000}, -1, true}, step: watts("8", 0), known: true, on: watts("3328", 0), off: watts("3333", 0)},
		{name: "fractional watts", grid: powerGrid{sunspec.Decimal{Coefficient: 4600}, -1, true}, step: watts("46", -1), known: true, on: watts("23046", -1), off: watts("2304", 0)},
		{name: "scaled rating", grid: powerGrid{sunspec.Decimal{Coefficient: 46, Exponent: 2}, -2, true}, step: watts("46", -2), known: true, on: watts("230506", -2), off: watts("23051", -1)},
		{name: "whole percent", grid: powerGrid{sunspec.Decimal{Coefficient: 8000}, 0, true}, step: watts("8", 1), known: true, on: watts("328", 1), off: watts("3328", 0)},
		{name: "tens of percent", grid: powerGrid{sunspec.Decimal{Coefficient: 8000}, 1, true}, step: watts("8", 2), known: true, on: watts("32", 2), off: watts("328", 1)},
		{name: "finer than a decimal", grid: powerGrid{sunspec.Decimal{Coefficient: 1, Exponent: -10}, -10, true}, on: watts("0", 0), off: watts("1", -18), neverOff: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			step, known := tc.grid.step()
			if step != tc.step || known != tc.known {
				t.Fatalf("step %+v known %t, want %+v known %t", step, known, tc.step, tc.known)
			}
			limits := tc.grid.limits("wmax")
			if err := limits.Validate(); err != nil || (limits.Step != nil) != tc.known || tc.known && limits.Step.Number != tc.step {
				t.Fatalf("limits %+v: %v", limits, err)
			}
			if !tc.grid.holds(tc.on) || tc.grid.holds(tc.off) != tc.neverOff {
				t.Fatalf("holds %+v %t, %+v %t", tc.on, tc.grid.holds(tc.on), tc.off, tc.grid.holds(tc.off))
			}
		})
	}
	unscaled := powerGrid{bound: sunspec.Decimal{Coefficient: 8000}}
	if limits := unscaled.limits("wmax"); limits.Step != nil || limits.Max.Number != watts("8", 3) || unscaled.holds(watts("8", 3)) {
		t.Fatalf("a grid without a scale states %+v", limits)
	}
}

func pvDirect(own owner, number semreg.Decimal) driver.Dispatch {
	route := own.route.Route
	return driver.Dispatch{
		Request: driver.OperationRequest{Arguments: []semreg.TypedField{{ID: argID, Value: pvWattsValue(number)}}, Timeout: time.Second},
		Route:   route,
		Guard: operation.GuardClaims{
			AssetID: own.asset, BindingID: route.BindingID, SourceID: route.SourceID, SourceEpochID: route.SourceEpochID,
			DriverGeneration: route.DriverGeneration, CapabilityInstance: route.CapabilityInstance, ServiceInstance: route.ServiceInstance,
		},
		AdmittedAt: wallNow(time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)),
	}
}

func setLimit(t *testing.T, executor driver.Executor, dispatch driver.Dispatch) driver.Completion {
	t.Helper()
	done, err := executor.Execute(context.Background(), dispatch)
	if err != nil {
		t.Fatal(err)
	}
	return done
}

// requireRestated checks that one available capability of the operation has a
// route with the step, and that the executor of that route is registered.
func requireRestated(t *testing.T, session driver.Session, op semreg.DefinitionID, step semreg.Decimal) {
	t.Helper()
	cut, err := session.SemanticInput().Capture(context.Background(), driver.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	available := map[semreg.CapabilityInstanceID]bool{}
	for _, snap := range cut.Snapshots {
		for _, capability := range snap.Capabilities {
			available[capability.InstanceID] = capability.Availability == semreg.AvailabilityAvailable
		}
	}
	var current []driver.SettingRoute
	for _, route := range cut.SettingRoutes {
		if route.Operation.ID == op && available[route.Route.CapabilityInstance] {
			current = append(current, route)
		}
	}
	if len(current) != 1 || current[0].Limits == nil || current[0].Limits.Step == nil || current[0].Limits.Step.Number != step {
		t.Fatalf("%s current routes %+v, want one with step %+v", op, current, step)
	}
}

// A direct dispatch reaches the owner without the host's rounding.
func TestOffStepLimitSendsNothing(t *testing.T) {
	link := listenPair(t, "")
	_, solar := openSunSpecPv(t, link)
	done := setLimit(t, solar, pvDirect(solar.owners[0], watts("3333", 0)))
	if done.CompoundExecution.Steps[0].Reason != reasonOffStep || done.Dispatch.Delivery != operation.DeliveryNotSent || link.calls != 0 {
		t.Fatalf("active power %+v after %d writes", done.CompoundExecution, link.calls)
	}
	bank := &storageBank{units: map[uint8][]uint16{1: storageCells("controls")}}
	battery := openStorage(t, bank, []Battery{storageBattery()})
	for _, op := range []semreg.DefinitionID{opChargeLimit, opDischargeLimit} {
		done := setLimit(t, battery, storageDirect(ownerForOperation(t, battery, op), watts("3333", 0)))
		if done.CompoundExecution.Steps[0].Reason != reasonOffStep || done.Dispatch.Delivery != operation.DeliveryNotSent || len(bank.written()) != 0 {
			t.Fatalf("%s %+v after %d writes", op, done.CompoundExecution, len(bank.written()))
		}
	}
}

// The value stays on the step after the rating halves, so it is written at the
// new rating, confirmed, and the route then states the new step.
func TestLimitStillOnTheChangedStepIsConfirmed(t *testing.T) {
	t.Parallel()
	link := listenPair(t, "")
	_, solar := openSunSpecPv(t, link)
	link.peer.units[1][model121At+2] = 4000
	done := setLimit(t, solar, pvDirect(solar.owners[0], watts("3328", 0)))
	if done.Outcome != operation.OutcomeApplied || link.peer.units[1][setAddress] != 832 {
		t.Fatalf("active power outcome %s register %d", done.Outcome, link.peer.units[1][setAddress])
	}
	requireRestated(t, solar.session, opID, watts("4", 0))
	again := setLimit(t, solar, pvDirect(solar.owners[0], watts("3332", 0)))
	if again.Outcome != operation.OutcomeApplied || link.peer.units[1][setAddress] != 833 || solar.owners[0].replaced != 1 {
		t.Fatalf("active power outcome %s register %d after %d replacements", again.Outcome, link.peer.units[1][setAddress], solar.owners[0].replaced)
	}

	bank := &storageBank{units: map[uint8][]uint16{1: storageCells("controls")}}
	battery := openStorage(t, bank, []Battery{storageBattery()})
	bank.units[1][storageModel+2] = 4000
	stored := setLimit(t, battery, storageDirect(ownerForOperation(t, battery, opChargeLimit), watts("3328", 0)))
	if stored.Outcome != operation.OutcomeApplied || bank.word(1, storageInReg) != 832 {
		t.Fatalf("charge outcome %s register %d", stored.Outcome, bank.word(1, storageInReg))
	}
	requireRestated(t, battery.session, opChargeLimit, watts("4", 0))
	requireRestated(t, battery.session, opDischargeLimit, watts("4", 0))
}

// Each change of the scale or the rating is found before the first write. The
// owner sends nothing, states the current step, and accepts a value on it.
func TestChangedStepIsRefusedThenRestated(t *testing.T) {
	t.Parallel()
	changes := []struct {
		name                 string
		rating, scale        uint16
		refused, step, value semreg.Decimal
		word                 uint16
	}{
		{"scale", 8000, 0, watts("3328", 0), watts("8", 1), watts("328", 1), 41},
		{"rating", 4600, 0, watts("328", 1), watts("46", 0), watts("3312", 0), 72},
		{"both", 5000, 0xffff, watts("3312", 0), watts("5", 0), watts("3335", 0), 667},
	}
	t.Run("active power", func(t *testing.T) {
		link := listenPair(t, "")
		_, solar := openSunSpecPv(t, link)
		cells := link.peer.units[1]
		for index, tc := range changes {
			cells[model121At+2], cells[model123At+23] = tc.rating, tc.scale
			before := cells[setAddress]
			done := setLimit(t, solar, pvDirect(solar.owners[0], tc.refused))
			if done.CompoundExecution.Steps[0].Reason != reasonOffStep || done.Dispatch.Delivery != operation.DeliveryNotSent || link.calls != index || cells[setAddress] != before {
				t.Fatalf("%s: %+v after %d writes", tc.name, done.CompoundExecution, link.calls)
			}
			requireRestated(t, solar.session, opID, tc.step)
			done = setLimit(t, solar, pvDirect(solar.owners[0], tc.value))
			if done.Outcome != operation.OutcomeApplied || cells[setAddress] != tc.word {
				t.Fatalf("%s: outcome %s register %d", tc.name, done.Outcome, cells[setAddress])
			}
		}
	})
	for _, direction := range []struct {
		op       semreg.DefinitionID
		register uint16
	}{{opChargeLimit, storageInReg}, {opDischargeLimit, storageOutReg}} {
		t.Run(string(direction.op), func(t *testing.T) {
			bank := &storageBank{units: map[uint8][]uint16{1: storageCells("controls")}}
			battery := openStorage(t, bank, []Battery{storageBattery()})
			for index, tc := range changes {
				bank.units[1][storageModel+2], bank.units[1][storageModel+25] = tc.rating, tc.scale
				done := setLimit(t, battery, storageDirect(ownerForOperation(t, battery, direction.op), tc.refused))
				if done.CompoundExecution.Steps[0].Reason != reasonOffStep || done.Dispatch.Delivery != operation.DeliveryNotSent || len(bank.written()) != 2*index {
					t.Fatalf("%s: %+v after %d writes", tc.name, done.CompoundExecution, len(bank.written()))
				}
				requireRestated(t, battery.session, opChargeLimit, tc.step)
				requireRestated(t, battery.session, opDischargeLimit, tc.step)
				done = setLimit(t, battery, storageDirect(ownerForOperation(t, battery, direction.op), tc.value))
				if done.Outcome != operation.OutcomeApplied || bank.word(1, direction.register) != tc.word {
					t.Fatalf("%s: outcome %s register %d", tc.name, done.Outcome, bank.word(1, direction.register))
				}
			}
		})
	}
}

// The registers read back as written while the rating changed after the write.
// The limit in watts is another one now, which contradicts nothing written.
func TestMatchingRegistersAreNeverAContradiction(t *testing.T) {
	t.Parallel()
	link := listenPair(t, "rating-after-write")
	_, solar := openSunSpecPv(t, link)
	done := setLimit(t, solar, pvDirect(solar.owners[0], watts("4", 3)))
	if done.Outcome != operation.OutcomeAcknowledgedUnverified || done.Readback != nil || link.peer.units[1][setAddress] != 500 {
		t.Fatalf("active power outcome %s readback %+v", done.Outcome, done.Readback)
	}
	requireRestated(t, solar.session, opID, watts("5", 0))

	bank := &storageBank{units: map[uint8][]uint16{1: storageCells("controls")}}
	bank.onWrite = func(n int) {
		if n == 2 {
			bank.mu.Lock()
			defer bank.mu.Unlock()
			bank.units[1][storageModel+2] = 5000
		}
	}
	battery := openStorage(t, bank, []Battery{storageBattery()})
	stored := setLimit(t, battery, storageDirect(ownerForOperation(t, battery, opChargeLimit), watts("4", 3)))
	if stored.Outcome != operation.OutcomeAcknowledgedUnverified || stored.Readback != nil || bank.word(1, storageInReg) != 500 {
		t.Fatalf("charge outcome %s readback %+v", stored.Outcome, stored.Readback)
	}
	requireRestated(t, battery.session, opChargeLimit, watts("5", 0))
}

// The percent reads back as written but the limit is not enabled.
func TestDisabledLimitIsNotConfirmed(t *testing.T) {
	link := listenPair(t, "enable-ignored")
	_, solar := openSunSpecPv(t, link)
	link.peer.units[1][enaAddress] = 0
	done := setLimit(t, solar, pvDirect(solar.owners[0], watts("4", 3)))
	if done.Outcome != operation.OutcomeAcknowledgedUnverified || done.Readback != nil {
		t.Fatalf("outcome %s readback %+v", done.Outcome, done.Readback)
	}
}
