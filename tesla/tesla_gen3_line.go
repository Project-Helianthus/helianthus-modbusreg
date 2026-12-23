package tesla

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"
)

// The line is the single reservation of the acquisition: one exchange sequence
// runs at a time. A periodic read and a lifecycle start take it only when it is
// free. A command waits for it, in the order of arrival, for as long as its own
// context allows. A polling cycle gives way to the waiting commands between two
// operations.

var (
	// ErrTeslaLineWait reports that the deadline or context
	// of a call ended while it waited for the line. Nothing was sent. The error
	// also matches the context's error.
	ErrTeslaLineWait = errors.New("tesla Gen3 read acquisition: the time ran out while the line was in use")
	// ErrTeslaLineWaitRestarted reports that Restart ended the wait
	// of a command. Nothing was sent.
	ErrTeslaLineWaitRestarted = errors.New("tesla Gen3 read acquisition restarted while the command waited for the line")
)

type teslaLineBoundsKey struct{}

// teslaLineBounds is what a caller adds to the context of a command for the
// time it waits for the line.
type teslaLineBounds struct {
	end      context.Context
	limitEnd time.Time
}

func teslaLineBoundsOf(ctx context.Context) teslaLineBounds {
	bounds, _ := ctx.Value(teslaLineBoundsKey{}).(teslaLineBounds)
	return bounds
}

// WithTeslaLineWaitEnd returns a context whose command also stops waiting for
// the line when end is done: it sends nothing and returns context.Cause(end).
// end does not bound an exchange.
func WithTeslaLineWaitEnd(parent, end context.Context) context.Context {
	bounds := teslaLineBoundsOf(parent)
	bounds.end = end
	return context.WithValue(parent, teslaLineBoundsKey{}, bounds)
}

// WithTeslaLimitEnd returns a context that states when the limit or pause of a
// SetProvisionalCurrentLimit call ends. A call that waited for the line sends
// the seconds that are then left, a started second counted as one, where they
// are fewer than the requested lifetime, and sends nothing when none are left.
func WithTeslaLimitEnd(parent context.Context, end time.Time) context.Context {
	bounds := teslaLineBoundsOf(parent)
	bounds.limitEnd = end
	return context.WithValue(parent, teslaLineBoundsKey{}, bounds)
}

// reserve takes a free line and never waits.
func (acquisition *Gen3ReadAcquisition) reserve() error {
	if acquisition == nil {
		return ErrTeslaGen3ReadAcquisitionClosed
	}
	acquisition.mu.Lock()
	defer acquisition.mu.Unlock()
	if acquisition.closed {
		return ErrTeslaGen3ReadAcquisitionClosed
	}
	if acquisition.busy {
		return ErrTeslaGen3ReadAcquisitionBusy
	}
	acquisition.busy = true
	return nil
}

// reserveCommand takes the line for a command, behind the commands that already
// wait. waited reports that the line was taken by another call.
func (acquisition *Gen3ReadAcquisition) reserveCommand(ctx context.Context) (waited bool, err error) {
	if acquisition == nil {
		return false, ErrTeslaGen3ReadAcquisitionClosed
	}
	acquisition.mu.Lock()
	switch {
	case acquisition.closed:
		err = ErrTeslaGen3ReadAcquisitionClosed
	case acquisition.withdrawn != nil:
		err = acquisition.withdrawn
	case !acquisition.busy:
		acquisition.busy = true
		acquisition.mu.Unlock()
		return false, nil
	case acquisition.restarting:
		err = ErrTeslaLineWaitRestarted
	}
	if err != nil {
		acquisition.mu.Unlock()
		return false, err
	}
	ready := acquisition.joinLocked()
	acquisition.mu.Unlock()
	return true, acquisition.await(ctx, teslaLineBoundsOf(ctx).end, ready)
}

// reserveRestart takes the line for Restart. With no command waiting a taken
// line refuses it. Otherwise Restart ends the waits and follows the running
// exchange.
func (acquisition *Gen3ReadAcquisition) reserveRestart(ctx context.Context) error {
	if acquisition == nil {
		return ErrTeslaGen3ReadAcquisitionClosed
	}
	acquisition.mu.Lock()
	switch {
	case acquisition.closed:
		acquisition.mu.Unlock()
		return ErrTeslaGen3ReadAcquisitionClosed
	case !acquisition.busy:
		acquisition.busy, acquisition.restarting = true, true
		acquisition.mu.Unlock()
		return nil
	case acquisition.restarting || len(acquisition.waiters) == 0:
		acquisition.mu.Unlock()
		return ErrTeslaGen3ReadAcquisitionBusy
	}
	acquisition.endWaitsLocked(ErrTeslaLineWaitRestarted)
	acquisition.restarting = true
	ready := acquisition.joinLocked()
	acquisition.mu.Unlock()
	err := acquisition.await(ctx, nil, ready)
	if err != nil {
		acquisition.mu.Lock()
		acquisition.restarting = false
		acquisition.mu.Unlock()
	}
	return err
}

func (acquisition *Gen3ReadAcquisition) releaseRestart() {
	acquisition.mu.Lock()
	defer acquisition.mu.Unlock()
	acquisition.restarting = false
	acquisition.passLocked()
}

func (acquisition *Gen3ReadAcquisition) release() {
	acquisition.mu.Lock()
	defer acquisition.mu.Unlock()
	acquisition.passLocked()
}

func (acquisition *Gen3ReadAcquisition) joinLocked() chan error {
	ready := make(chan error, 1)
	acquisition.waiters = append(acquisition.waiters, ready)
	return ready
}

// passLocked hands the line to the first waiting command, else back to the
// polling cycle that gave way, else frees it.
func (acquisition *Gen3ReadAcquisition) passLocked() {
	switch {
	case len(acquisition.waiters) != 0:
		acquisition.waiters[0] <- nil
		acquisition.waiters = slices.Delete(acquisition.waiters, 0, 1)
	case acquisition.cycle != nil:
		acquisition.cycle <- nil
		acquisition.cycle = nil
	default:
		acquisition.busy = false
	}
}

func (acquisition *Gen3ReadAcquisition) endWaitsLocked(reason error) {
	for _, waiter := range acquisition.waiters {
		waiter <- reason
	}
	acquisition.waiters = nil
}

// await returns nil once the line is handed to the caller, who then holds it.
func (acquisition *Gen3ReadAcquisition) await(ctx, end context.Context, ready chan error) error {
	var ended <-chan struct{}
	if end != nil {
		ended = end.Done()
	}
	var err error
	select {
	case err = <-ready:
	case <-ctx.Done():
		if acquisition.leave(ready) {
			return teslaLineExpired(ctx, end)
		}
		err = <-ready
	case <-ended:
		if acquisition.leave(ready) {
			return teslaLineExpired(ctx, end)
		}
		err = <-ready
	}
	if err != nil {
		return err
	}
	// The time can run out as the line is handed over.
	if err := teslaLineExpired(ctx, end); err != nil {
		acquisition.release()
		return err
	}
	return nil
}

func (acquisition *Gen3ReadAcquisition) leave(ready chan error) bool {
	acquisition.mu.Lock()
	defer acquisition.mu.Unlock()
	index := slices.Index(acquisition.waiters, ready)
	if index < 0 {
		return false
	}
	acquisition.waiters = slices.Delete(acquisition.waiters, index, index+1)
	return true
}

func teslaLineExpired(ctx, end context.Context) error {
	if end != nil && end.Err() != nil {
		return context.Cause(end)
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%w: %w", ErrTeslaLineWait, err)
	}
	return nil
}

// giveWay hands the line of a polling cycle to the waiting commands and takes
// it back after the last of them. On an error the caller no longer holds it.
func (acquisition *Gen3ReadAcquisition) giveWay(ctx context.Context) error {
	acquisition.mu.Lock()
	if len(acquisition.waiters) == 0 {
		acquisition.mu.Unlock()
		return nil
	}
	resume := make(chan error, 1)
	acquisition.cycle = resume
	acquisition.passLocked()
	acquisition.mu.Unlock()
	select {
	case err := <-resume:
		return err
	case <-ctx.Done():
	}
	acquisition.mu.Lock()
	waiting := acquisition.cycle == resume
	if waiting {
		acquisition.cycle = nil
	}
	acquisition.mu.Unlock()
	if !waiting && <-resume == nil {
		acquisition.release()
	}
	return ctx.Err()
}

// Withdraw ends the wait of every command with reason and refuses every later
// command with it. It does not touch the running exchange and does not block.
// The owner of the acquisition calls it when it stops.
func (acquisition *Gen3ReadAcquisition) Withdraw(reason error) {
	if acquisition == nil || reason == nil {
		return
	}
	acquisition.mu.Lock()
	defer acquisition.mu.Unlock()
	if acquisition.withdrawn == nil {
		acquisition.withdrawn = reason
	}
	acquisition.endWaitsLocked(acquisition.withdrawn)
}
