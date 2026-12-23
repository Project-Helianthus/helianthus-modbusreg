package write

import (
	"context"
	"math/big"
	"strconv"
	"time"

	"github.com/Project-Helianthus/helianthus-modbusreg/driver/evse/reader"
	"github.com/Project-Helianthus/helianthus-modbusreg/tesla"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/operation"
)

// The reasons a command of the supply operation is answered before anything is
// sent, beside those of the allocated current.
const (
	ReasonSupplyArguments   = "the request does not carry one evse.status.supply with its declared parameters"
	ReasonSupplyState       = "only evse.status.supply.disabled and evse.status.supply.charging_enabled are set"
	ReasonDischarging       = "evse.status.supply.discharging_enabled is not offered: the charger does not discharge"
	ReasonDischargingUntil  = "evse.limit.discharging_enabled_until is not offered: the charger does not discharge"
	ReasonMaximumDischarge  = "evse.limit.maximum_discharge_current is not offered: the charger does not discharge"
	ReasonDisabledParameter = "evse.status.supply.disabled takes no parameter"
	ReasonMinimumCurrent    = "evse.limit.minimum_charge_current is above the current that would be sent"
	ReasonMinimumUnbounded  = "evse.limit.minimum_charge_current above 6 A cannot be held to the station maximum, which is read only with the send"
	ReasonMinimumUnit       = "evse.limit.minimum_charge_current is not in amperes"
	ReasonEndTime           = "evse.limit.charging_enabled_until is not a UTC time"
	ReasonEndPassed         = "evse.limit.charging_enabled_until is not after the present time"
)

// SupplyRequest is one command of the supply operation.
type SupplyRequest struct {
	// Disabled asks for the pause; otherwise charging is enabled.
	Disabled bool
	// Current is the maximum current of an enabled supply; nil releases the
	// limit.
	Current *semreg.Quantity
	// Minimum is the lowest current the caller accepts; nil states none.
	Minimum *semreg.Quantity
	// Until is the end of the permission; the zero time states none.
	Until time.Time
}

// ApplySupply performs one command of the supply operation with the native
// requests of the allocated current: disabled pauses, an enabled supply with a
// current sets that current rounded down to whole amperes, and one without a
// current releases the limit. A rounded current below 6 A, a minimum above the
// current that would be sent and an end time that has passed are answered before
// anything is sent. No bound is read for the current; the station decides about
// it.
//
// At the end time the writer sends the pause. A later request of either
// operation that hands the peer a t25 replaces the end time. The end time is not
// kept across a restart of the host; the native timeout of 900 seconds then ends
// the limit.
func (w *Writer) ApplySupply(ctx context.Context, guard operation.GuardClaims, request SupplyRequest) Result {
	if ctx == nil {
		return refused(ReasonCancelled)
	}
	if reason := w.lockFor(ctx); reason != "" {
		return refused(reason)
	}
	defer w.mu.Unlock()
	if reason := w.admit(ctx, guard); reason != "" {
		return refused(reason)
	}
	if request.Disabled {
		if request.Current != nil || request.Minimum != nil || !request.Until.IsZero() {
			return refused(ReasonDisabledParameter)
		}
		ctx = tesla.WithTeslaLineWaitEnd(ctx, w.runCtx)
		return w.held(guard, pauseRequest(), w.send(ctx, guard, pauseRequest(), 0, Result{}, confirmSupply), driverLifetime)
	}
	if !request.Until.IsZero() && !request.Until.After(w.clock.Now()) {
		return refused(ReasonEndPassed)
	}
	if request.Minimum != nil && request.Minimum.Unit != UnitAmpere {
		return refused(ReasonMinimumUnit)
	}
	// A permission whose end passes while the command waits for the line is not
	// sent.
	ctx, _, stop := w.waitUntil(ctx, request.Until, ReasonEndPassed)
	defer stop()
	var result Result
	if request.Current == nil {
		result = w.releaseLocked(ctx, guard, request.Minimum, confirmSupply)
	} else {
		n, reason := roundedDownAmps(*request.Current)
		switch {
		case reason != "":
			return refused(reason)
		case n < FloorAmps:
			return refused(ReasonBelowFloor)
		case above(request.Minimum, n):
			return refused(ReasonMinimumCurrent)
		}
		result = w.set(ctx, guard, n, confirmSupply)
	}
	// A permission that may be in force is ended at its time, confirmed or not.
	if result.LimitRequestSent() && result.Level != LevelNoEffect && !request.Until.IsZero() {
		w.armEnd(guard, request.Until)
	}
	return result
}

// roundedDownAmps is the whole number of amperes at or below a maximum.
func roundedDownAmps(q semreg.Quantity) (uint32, string) {
	if q.Unit != UnitAmpere {
		return 0, ReasonUnit
	}
	n, ok := new(big.Int).SetString(q.Number.Coefficient, 10)
	if !ok {
		return 0, ReasonNotWhole
	}
	exp := int64(q.Number.Exponent10)
	switch {
	case n.Sign() < 0:
		return 0, ReasonNegative
	case n.Sign() == 0:
		return 0, ""
	case exp > 10:
		return 0, ReasonOutOfRange
	case exp >= 0:
		n.Mul(n, new(big.Int).Exp(big.NewInt(10), big.NewInt(exp), nil))
	case -exp > int64(len(n.String())):
		return 0, ""
	default:
		n.Quo(n, new(big.Int).Exp(big.NewInt(10), big.NewInt(-exp), nil))
	}
	if !n.IsUint64() || n.Uint64() > 1<<32-1 {
		return 0, ReasonOutOfRange
	}
	return uint32(n.Uint64()), ""
}

// above reports that a current in amperes is above a whole number of amperes,
// compared exactly. No value is above none.
func above(q *semreg.Quantity, amps uint32) bool {
	if q == nil {
		return false
	}
	n, ok := new(big.Int).SetString(q.Number.Coefficient, 10)
	if !ok || n.Sign() <= 0 {
		return false
	}
	limit, exp := new(big.Int).SetUint64(uint64(amps)), int64(q.Number.Exponent10)
	digits := int64(len(n.String()))
	switch {
	case exp+digits > 20:
		return true
	case exp >= 0:
		n.Mul(n, new(big.Int).Exp(big.NewInt(10), big.NewInt(exp), nil))
	case -exp > digits:
		return amps == 0
	default:
		limit.Mul(limit, new(big.Int).Exp(big.NewInt(10), big.NewInt(-exp), nil))
	}
	return n.Cmp(limit) > 0
}

// decodeSupply reads the arguments of a dispatch of the supply operation.
func (w *Writer) decodeSupply(d driver.Dispatch) (SupplyRequest, string) {
	var request SupplyRequest
	capability := w.cfg.Publication.CapabilityInstanceIdentifier(reader.SetSupply)
	if !scopedAs(capability, d.Request.CapabilityInstanceID) || !scopedAs(capability, d.Route.CapabilityInstance) || !w.chargerMatches(d.ExpectedEffect.Fact) {
		return request, ReasonForeignRoute
	}
	var state *semreg.Symbol
	seen := map[semreg.DefinitionID]bool{}
	for _, argument := range d.Request.Arguments {
		if seen[argument.ID] {
			return request, ReasonSupplyArguments
		}
		seen[argument.ID] = true
		value := argument.Value
		switch argument.ID {
		case SupplyArgumentID:
			if value.Kind != semreg.ValueSymbol || value.Symbol == nil {
				return request, ReasonSupplyArguments
			}
			state = value.Symbol
		case ArgumentID, MinimumCurrentID:
			if value.Kind != semreg.ValueQuantity || value.Quantity == nil {
				return request, ReasonSupplyArguments
			}
			if argument.ID == ArgumentID {
				request.Current = value.Quantity
			} else {
				request.Minimum = value.Quantity
			}
		case ChargingUntilID:
			until, ok := utcTime(value)
			if !ok {
				return request, ReasonEndTime
			}
			request.Until = until
		case DischargingUntilID:
			return request, ReasonDischargingUntil
		case MaximumDischargeID:
			return request, ReasonMaximumDischarge
		default:
			return request, ReasonSupplyArguments
		}
	}
	if state == nil {
		return request, ReasonSupplyArguments
	}
	switch string(state.Namespace) + "." + state.Token {
	case reader.SymbolSupplyDisabled:
		request.Disabled = true
	case reader.SymbolSupplyChargingEnabled:
	case SymbolDischargingEnabled:
		return request, ReasonDischarging
	default:
		return request, ReasonSupplyState
	}
	return request, ""
}

// utcTime reads a time on one of the UTC clocks.
func utcTime(value semreg.Value) (time.Time, bool) {
	if value.Kind != semreg.ValueTime || value.Time == nil || (value.Time.ClockID != "clock.utc" && value.Time.ClockID != "wall.utc") {
		return time.Time{}, false
	}
	ns, err := strconv.ParseInt(string(value.Time.UnixNanoseconds), 10, 64)
	if err != nil {
		return time.Time{}, false
	}
	return time.Unix(0, ns).UTC(), true
}

// chargerMatches accepts an expected effect with no fact key and one whose
// charger dimension is this writer's charger.
func (w *Writer) chargerMatches(key semreg.FactKey) bool {
	if key.FactID == "" {
		return true
	}
	for _, dimension := range key.Dimensions {
		if dimension.ID == SupplyDimensionID {
			return dimension.Value.Kind == semreg.ValueText && dimension.Value.Text != nil && *dimension.Value.Text == w.cfg.Publication.EVSESettingSubject()
		}
	}
	return false
}
