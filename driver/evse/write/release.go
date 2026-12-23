package write

import (
	"context"

	"github.com/Project-Helianthus/helianthus-modbusreg/tesla"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/operation"
)

// release sends the t25 that returns the limit to the configured current with
// the lifetime of the operation and inhibit false, then stops the renewal. It is
// the typed release case of the operation and is reached only from the
// executor. The release is acknowledged and its t28 kept beside the request; it
// is not a readback confirmation.
//
// On 26.34.0 and 26.42.0 the configured current is maxOutputCurrentAmps of the
// installation settings, which the setter reads in the reservation of its t25;
// the current member of the t28 is not used. On 24.44.3 it is the configured
// current of the latest t28. Without a usable value on either, no t25 is sent
// and the renewal of a limit in force is left as it was.
func (w *Writer) release(ctx context.Context, guard operation.GuardClaims) Result {
	w.mu.Lock()
	defer w.mu.Unlock()
	if ctx == nil {
		return refused(ReasonCancelled)
	}
	if reason := w.admit(ctx, guard); reason != "" {
		return Result{Level: LevelFailedNoContact, Reason: reason, Release: true}
	}
	configured, pre := tesla.ProvisionalCurrentAtInstallationMaximum, Result{}
	if !w.acq.UsesDocumentedProvisionalReadback() {
		if configured, pre = w.configuredCurrent(ctx, guard); pre.Reason != "" {
			pre.Release = true
			return pre
		}
	}
	r := w.send(ctx, guard, tesla.ProvisionalCurrentLimitRequest{LimitCurrentMaxAmps: configured, LimitTimeoutSeconds: LimitTimeoutSeconds}, configured, pre, false)
	r.Release = true
	if r.LimitRequestSent() {
		w.disarm()
	}
	return r
}
