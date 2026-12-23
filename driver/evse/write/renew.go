package write

import (
	"time"

	"github.com/Project-Helianthus/helianthus-modbusreg/tesla"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/operation"
)

type renewal struct{ stop chan struct{} }

// ending is the wait for the end time of a charging permission.
type ending struct {
	at   time.Time
	stop chan struct{}
}

// lifetime says who chose the lifetime of a request.
type lifetime int

const (
	// driverLifetime is renewed while the limit is in force.
	driverLifetime lifetime = iota
	// statedLifetime is the caller's and ends the limit: it is not renewed.
	statedLifetime
)

// held follows a command that sent a t25. A limit without a stated lifetime that
// the native comparison establishes to be in force is sent again at the renewal
// period with the same request; another sent request ends the renewal. A command
// that sent nothing, and a request the station rejected, which had no effect,
// leave the renewal as it was. A sent request that was not rejected also
// replaces the end time of the request before it. The caller holds the lifecycle
// lock.
func (w *Writer) held(guard operation.GuardClaims, request tesla.ProvisionalCurrentLimitRequest, r Result, chosen lifetime) Result {
	switch {
	case !r.LimitRequestSent() || r.Level == LevelNoEffect:
	case r.Matches && chosen == driverLifetime:
		w.disarm()
		w.renewal = &renewal{stop: make(chan struct{})}
		w.wg.Add(1)
		go w.renew(w.renewal, guard, request)
	default:
		w.disarm()
	}
	if r.LimitRequestSent() {
		w.replaceEnd(r)
	}
	return r
}

// replaceEnd drops the end time of the request before a sent one. A request the
// station rejected had no effect and leaves it. The caller holds the lifecycle
// lock.
func (w *Writer) replaceEnd(r Result) {
	if r.Level != LevelNoEffect {
		w.cancelEnd()
	}
}

func (w *Writer) cancelEnd() {
	if w.end != nil {
		close(w.end.stop)
		w.end = nil
	}
}

// armEnd waits for the end time of the permission just requested. The caller
// holds the lifecycle lock.
func (w *Writer) armEnd(guard operation.GuardClaims, at time.Time) {
	w.cancelEnd()
	w.end = &ending{at: at, stop: make(chan struct{})}
	w.wg.Add(1)
	go w.awaitEnd(w.end, guard)
}

func (w *Writer) awaitEnd(e *ending, guard operation.GuardClaims) {
	defer w.wg.Done()
	for {
		wait := e.at.Sub(w.clock.Now())
		if wait <= 0 {
			if w.endOnce(e, guard) {
				return
			}
			wait = EndRetryPeriod
		}
		select {
		case <-e.stop:
			return
		case <-w.runCtx.Done():
			return
		case <-w.clock.After(wait):
		}
	}
}

// endOnce ends the renewal of the current of the permission and sends the
// pause. It reports false while no t25 of the pause was handed to the peer. A
// pause in force is then renewed like the pause of a command.
func (w *Writer) endOnce(e *ending, guard operation.GuardClaims) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.end != e {
		return true
	}
	w.disarm()
	switch w.admit(w.runCtx, guard) {
	case "":
	case ReasonNotReady, ReasonNotWritable:
		return false
	default:
		w.cancelEnd()
		return true
	}
	result := w.send(w.runCtx, guard, pauseRequest(), 0, Result{}, confirmNone)
	if !result.LimitRequestSent() {
		return false
	}
	w.cancelEnd()
	w.held(guard, pauseRequest(), result, driverLifetime)
	return true
}

func (w *Writer) disarm() {
	if w.renewal != nil {
		close(w.renewal.stop)
		w.renewal = nil
	}
}

func (w *Writer) renew(r *renewal, guard operation.GuardClaims, request tesla.ProvisionalCurrentLimitRequest) {
	defer w.wg.Done()
	for {
		select {
		case <-r.stop:
			return
		case <-w.runCtx.Done():
			return
		case <-w.clock.After(RenewPeriod):
		}
		if !w.renewOnce(r, guard, request) {
			return
		}
	}
}

// renewOnce sends the request of the limit again. The exchange is the one of a
// command and is never repeated: a renewal whose t25 was possibly transmitted
// and is not acknowledged and read back as the request ends the renewal and
// keeps its result. A tick that sent no t25 leaves the renewal armed.
func (w *Writer) renewOnce(r *renewal, guard operation.GuardClaims, request tesla.ProvisionalCurrentLimitRequest) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.renewal != r {
		return false
	}
	if w.end != nil && !w.clock.Now().Before(w.end.at) {
		// The permission of this limit has ended; only the pause follows.
		w.disarm()
		return false
	}
	switch w.admit(w.runCtx, guard) {
	case "":
	case ReasonNotReady, ReasonNotWritable:
		return true
	default:
		w.disarm()
		return false
	}
	// A permission that ends while the tick waits for the line ends the wait:
	// the limit is not sent and only the pause follows.
	var until time.Time
	if w.end != nil {
		until = w.end.at
	}
	ctx, _, stop := w.waitUntil(w.runCtx, until, ReasonEndPassed)
	defer stop()
	result := w.send(ctx, guard, request, 0, Result{}, confirmNone)
	switch {
	case !result.LimitRequestSent():
		// Nothing was handed to the peer, for example the lifecycle was
		// restarted while the tick waited for the line: the limit is as it was
		// and the next tick sends again, unless the permission has ended.
		return true
	case !result.Matches:
		w.disarm()
		return false
	}
	return true
}
