package write

import (
	"context"
	"time"

	"github.com/Project-Helianthus/helianthus-modbusreg/driver/evse/reader"
	"github.com/Project-Helianthus/helianthus-modbusreg/tesla"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/operation"
)

// The reasons a set with an expiry is answered before anything is sent, beside
// those of the allocated current.
const (
	ReasonExpiryArguments = "the request does not carry one amperes value and one evse.limit.allocated_current_expiry"
	ReasonExpiryTime      = "evse.limit.allocated_current_expiry is not a UTC time"
	ReasonExpiryPassed    = "evse.limit.allocated_current_expiry is not after the present time"
	ReasonExpiryBound     = "evse.limit.allocated_current_expiry is more than 86399 s ahead, the bound of the t25 limitTimeoutS field"
)

// maxLifetimeSeconds is the bound of the t25 limitTimeoutS field (TEDAPI
// Specification 6.4.10).
const maxLifetimeSeconds = 86399

// ApplyAllocatedCurrentWithExpiry is ApplyAllocatedCurrent for a limit, or a
// pause, that ends at the given time. The t25 carries the whole seconds from the
// present time to that time, a started second counted as one, and the request is
// not renewed: the station ends it. It ends the renewal of the request before it
// once it was sent and the station did not reject it, and replaces the end time
// of a charging permission as any other request does.
func (w *Writer) ApplyAllocatedCurrentWithExpiry(ctx context.Context, guard operation.GuardClaims, amps semreg.Quantity, expiry time.Time) Result {
	w.mu.Lock()
	defer w.mu.Unlock()
	if ctx == nil {
		return refused(ReasonCancelled)
	}
	if reason := w.admit(ctx, guard); reason != "" {
		return refused(reason)
	}
	n, reason := wholeAmps(amps)
	switch {
	case reason != "":
		return refused(reason)
	case n > 0 && n < FloorAmps:
		return refused(ReasonBelowFloor)
	}
	lifetime, reason := lifetimeUntil(expiry, w.clock.Now())
	if reason != "" {
		return refused(reason)
	}
	request := tesla.ProvisionalCurrentLimitRequest{LimitCurrentMaxAmps: n, LimitTimeoutSeconds: lifetime, InhibitCharging: n == 0}
	return w.held(guard, request, w.send(ctx, guard, request, n, Result{}, confirmCurrent), statedLifetime)
}

// lifetimeUntil is the lifetime of a t25 that ends at the expiry.
func lifetimeUntil(expiry, now time.Time) (uint32, string) {
	left := expiry.Sub(now)
	if left <= 0 {
		return 0, ReasonExpiryPassed
	}
	seconds := left / time.Second
	if left%time.Second != 0 {
		seconds++
	}
	if seconds > maxLifetimeSeconds {
		return 0, ReasonExpiryBound
	}
	return uint32(seconds), ""
}

// decodeExpiry reads the arguments of a dispatch of the set with an expiry.
func (w *Writer) decodeExpiry(d driver.Dispatch) (amps semreg.Quantity, expiry time.Time, reason string) {
	capability := w.cfg.Publication.CapabilityInstanceIdentifier(reader.SetAllocatedWithExpiry)
	if !scopedAs(capability, d.Request.CapabilityInstanceID) || !scopedAs(capability, d.Route.CapabilityInstance) || !w.connectorMatches(d.ExpectedEffect.Fact) {
		return amps, expiry, ReasonForeignRoute
	}
	var haveAmps, haveExpiry bool
	for _, argument := range d.Request.Arguments {
		value := argument.Value
		switch {
		case argument.ID == ArgumentID && !haveAmps && value.Kind == semreg.ValueQuantity && value.Quantity != nil:
			amps, haveAmps = *value.Quantity, true
		case argument.ID == ExpiryArgumentID && !haveExpiry:
			if expiry, haveExpiry = utcTime(value); !haveExpiry {
				return amps, expiry, ReasonExpiryTime
			}
		default:
			return amps, expiry, ReasonExpiryArguments
		}
	}
	if !haveAmps || !haveExpiry {
		return amps, expiry, ReasonExpiryArguments
	}
	return amps, expiry, ""
}
