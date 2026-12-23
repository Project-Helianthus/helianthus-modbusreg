package write

import (
	"context"

	"github.com/Project-Helianthus/helianthus-modbusreg/tesla"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/operation"
)

// release ends the limit in the form of the firmware's layout, then stops the
// renewal. It is the typed release case of the operation and is reached only
// from the executor. The release is acknowledged and its t28 kept beside the
// request; it is not a readback confirmation.
//
// With the layout of 26.34.0 it is the removal form, current 0 and timeout 0,
// which needs no configured current. With the layout of 26.42.0 the configured
// current is maxOutputCurrentAmps of the installation settings, which the setter
// reads in the reservation of its t25. With the layout of 24.44.3 it is the
// configured current of the latest t28. Both send it for 900 seconds with
// inhibit false. Without a usable configured current on these two, no t25 is
// sent, the renewal ends and the limit in force runs out by itself.
func (w *Writer) release(ctx context.Context, guard operation.GuardClaims) Result {
	if ctx == nil {
		return refused(ReasonCancelled)
	}
	if reason := w.lockFor(ctx); reason != "" {
		return Result{Level: LevelFailedNoContact, Reason: reason, Release: true}
	}
	defer w.mu.Unlock()
	return w.releaseLocked(tesla.WithTeslaLineWaitEnd(ctx, w.runCtx), guard, nil, confirmNone)
}

// releaseLocked is the release for a caller that holds the lifecycle lock. A
// minimum current must not be above the current that is sent. With the layouts
// of 26.34.0 and 26.42.0 no station current is known before the send, so only a
// minimum up to the floor is known to be satisfied.
func (w *Writer) releaseLocked(ctx context.Context, guard operation.GuardClaims, minimum *semreg.Quantity, confirm confirmation) Result {
	if reason := w.admit(ctx, guard); reason != "" {
		return Result{Level: LevelFailedNoContact, Reason: reason, Release: true}
	}
	request, pre := tesla.ProvisionalCurrentLimitRequest{Release: true}, Result{}
	switch {
	case w.acq.UsesDocumentedProvisionalReadback():
		if above(minimum, FloorAmps) {
			return Result{Level: LevelFailedNoContact, Reason: ReasonMinimumUnbounded, Release: true}
		}
	default:
		configured, read, missing := w.configuredCurrent(ctx, guard)
		pre = read
		switch {
		case missing:
			return w.runsOut(pre)
		case pre.Reason != "":
			pre.Release = true
			return pre
		case above(minimum, configured):
			pre.Level, pre.Reason, pre.Release = LevelFailedNoContact, ReasonMinimumCurrent, true
			return pre
		}
		request = tesla.ProvisionalCurrentLimitRequest{LimitCurrentMaxAmps: configured, LimitTimeoutSeconds: LimitTimeoutSeconds}
	}
	r := w.send(ctx, guard, request, 0, pre, confirm)
	r.Release = true
	if r.Native.NoConfiguredCurrent {
		return w.runsOut(r)
	}
	if r.LimitRequestSent() {
		w.disarm()
		w.replaceEnd(r)
	}
	return r
}

// runsOut is the release that has no configured current to send: the renewal
// ends and the result says that the limit runs out by itself. The caller holds
// the lifecycle lock.
func (w *Writer) runsOut(r Result) Result {
	w.disarm()
	r.Level, r.Release = LevelFailedNoContact, true
	r.Reason += "; " + ReasonRunsOut
	return r
}

// configuredCurrent is the configured current of the latest t28 of the
// generation; with none, the t27 → t28 read that learns it. A refusal carries
// its reason in the returned result; the read, when made, is in it either way.
// missing reports that the station was asked and gave no configured current that
// a release can carry, as opposed to a read that never reached it.
func (w *Writer) configuredCurrent(ctx context.Context, guard operation.GuardClaims) (amps uint32, pre Result, missing bool) {
	var record tesla.Gen3ReadRecord
	if retained, ok := w.acq.Retained(tesla.FC100OperationWCGetProvisional); ok && retained.HasLastGood && retained.Current {
		record = retained.LastGood
	} else {
		if reason := w.admit(ctx, guard); reason != "" {
			return 0, refused(reason), false
		}
		read, err := w.acq.Acquire(ctx, tesla.FC100OperationWCGetProvisional)
		if err != nil {
			return 0, refused(ReasonPrerequisite + ": " + err.Error()), false
		}
		pre.Prerequisite, pre.HasPrerequisite = read, true
		pre.PublicationErr = w.cfg.Reader.IngestPolled(ctx, read)
		record = read
	}
	readback, ok := record.ProvisionalReadback()
	switch {
	case !ok:
		pre.Level, pre.Reason = LevelFailedNoContact, ReasonPrerequisite
		return 0, pre, record.RequestID != 0
	case !readback.HasConfiguredCurrent || readback.ConfiguredCurrentAmps < FloorAmps:
		pre.Level, pre.Reason = LevelFailedNoContact, ReasonNoConfigured
		return 0, pre, true
	}
	pre.Configured, pre.HasConfigured = readback.ConfiguredCurrentAmps, true
	return readback.ConfiguredCurrentAmps, pre, false
}
