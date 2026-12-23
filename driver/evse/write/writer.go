package write

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Project-Helianthus/helianthus-modbusreg/driver/evse/reader"
	"github.com/Project-Helianthus/helianthus-modbusreg/tesla"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/operation"
)

// Config is what the host supplies for the writer of one configured charger.
type Config struct {
	// Reader is the configured charger reader the writer wraps: its native
	// lifecycle, its feed and its publication.
	Reader *reader.ChargerReader
	// Publication is the publication the reader was built with.
	Publication reader.ChargerPublication
	// ClockEpoch identifies the monotonic axis of the writer's own evidence. It
	// is not the epoch of the endpoint's receipts and not the reader's.
	ClockEpoch semreg.ClockEpochID
	// Clock is the clock of the writer; nil is the system clock.
	Clock Clock
}

// Writer is the executor of the allocated current operation and of the supply
// operation of one charger. The two share one request in force.
type Writer struct {
	cfg    Config
	acq    *tesla.Gen3ReadAcquisition
	clock  Clock
	origin time.Time
	fenced atomic.Bool
	wg     sync.WaitGroup
	runCtx context.Context
	// runCancel ends the renewals; it is safe to call from any goroutine.
	runCancel context.CancelFunc

	// mu is the lifecycle lock: one exchange runs at a time, and the guard is
	// checked under it immediately before each first send.
	mu         turn
	session    driver.Session
	running    bool
	unregister func()
	attempts   uint64
	renewal    *renewal
	end        *ending
	// id is the ownership of the session; before Start it is the one the reader
	// was configured with.
	id identity
}

var _ driver.Instance = (*Writer)(nil)

// NewWriter admits the configuration of a writer.
func NewWriter(cfg Config) (*Writer, error) {
	switch {
	case cfg.Reader == nil:
		return nil, errors.New("writer requires a configured charger reader")
	case cfg.Publication.Asset.Validate() != nil, cfg.Publication.Source.Validate() != nil, cfg.Publication.Epoch.Validate() != nil,
		cfg.Publication.Generation == 0, cfg.Publication.Connector == "":
		return nil, errors.New("writer requires the publication of its reader")
	case cfg.ClockEpoch.Validate() != nil:
		return nil, errors.New("writer requires a clock epoch")
	}
	clock := cfg.Clock
	if clock == nil {
		clock = systemClock{}
	}
	runCtx, cancelRun := context.WithCancelCause(context.Background())
	// The cause is what a command that waits for the line is answered with.
	runCancel := func() { cancelRun(errors.New(ReasonStopped)) }
	p := cfg.Publication
	id := identity{asset: p.Asset, source: p.Source, epoch: p.Epoch, generation: semreg.Uint64(strconv.FormatUint(p.Generation, 10))}
	return &Writer{cfg: cfg, acq: cfg.Reader.Acquisition(), clock: clock, origin: clock.Now(), runCtx: runCtx, runCancel: runCancel, id: id,
		mu: make(turn, 1)}, nil
}

// turn is a lock whose waiting callers are served in the order they arrived, as
// the blocked senders of a channel are.
type turn chan struct{}

// Lock takes the turn.
func (t turn) Lock() { t <- struct{}{} }

// Unlock passes the turn on.
func (t turn) Unlock() { <-t }

// lockFor takes the lifecycle lock for a command. Where another call holds it,
// the wait ends with the context of the command or with the writer; the reason
// is then returned and the lock is not held.
func (w *Writer) lockFor(ctx context.Context) string {
	select {
	case w.mu <- struct{}{}:
		return ""
	default:
	}
	select {
	case w.mu <- struct{}{}:
		if ctx.Err() == nil && w.runCtx.Err() == nil {
			return ""
		}
		w.mu.Unlock()
	case <-ctx.Done():
	case <-w.runCtx.Done():
	}
	if w.runCtx.Err() != nil {
		return ReasonStopped
	}
	return ReasonLineWait
}

func (w *Writer) capability() reader.Capability { return reader.SetAllocated }

// generation is the generation the reader was configured with; the session
// stamps its own on the route.
func (w *Writer) generation() semreg.Uint64 {
	return semreg.Uint64(strconv.FormatUint(w.cfg.Publication.Generation, 10))
}

// guardMatches compares the guard with a route of the provider as the session
// names it: the session's own ownership and the identifiers it scoped. The
// caller holds the lifecycle lock.
func (w *Writer) guardMatches(g operation.GuardClaims) bool {
	p, id := w.cfg.Publication, w.id
	if g.AssetID != id.asset || !scopedAs(p.BindingIdentifier(), g.BindingID) || g.SourceID != id.source || g.SourceEpochID != id.epoch ||
		g.DriverGeneration != id.generation {
		return false
	}
	for _, capability := range []reader.Capability{w.capability(), reader.SetAllocatedWithExpiry, reader.SetSupply} {
		if scopedAs(p.ServiceInstanceIdentifier(capability), g.ServiceInstance) && scopedAs(p.CapabilityInstanceIdentifier(capability), g.CapabilityInstance) {
			return true
		}
	}
	return false
}

// admit answers, before any send, whether the writer may send for the guard. The
// caller holds the lifecycle lock.
func (w *Writer) admit(ctx context.Context, guard operation.GuardClaims) string {
	state := w.acq.State()
	switch {
	case !w.running || w.fenced.Load():
		return ReasonStopped
	case !w.guardMatches(guard):
		return ReasonGuard
	case !w.cfg.Reader.CurrentLimitWritable():
		return ReasonNotWritable
	// A lifecycle is recovering only inside a running exchange, which a command
	// waits for; the setter checks the state again once it has the line.
	case state != tesla.Gen3ReadLifecycleReady && state != tesla.Gen3ReadLifecycleRecovering:
		return ReasonNotReady
	case ctx.Err() != nil:
		return ReasonCancelled
	}
	return ""
}

// ApplyAllocatedCurrent performs one native provisional set for an amperes
// value: 0 A pauses, a whole number from 6 A sets a limit. No bound is read
// before the set; the station decides about the value and its refusal is the
// result. The request is sent with 900 seconds and renewed. Any other value, a
// guard of another epoch or generation and a lifecycle that is not ready are
// answered before anything is sent. Release is never selected from a number.
func (w *Writer) ApplyAllocatedCurrent(ctx context.Context, guard operation.GuardClaims, amps semreg.Quantity) Result {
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
	ctx = tesla.WithTeslaLineWaitEnd(ctx, w.runCtx)
	n, reason := wholeAmps(amps)
	switch {
	case reason != "":
		return refused(reason)
	case n > 0 && n < FloorAmps:
		return refused(ReasonBelowFloor)
	case n == 0:
		return w.held(guard, pauseRequest(), w.send(ctx, guard, pauseRequest(), 0, Result{}, confirmCurrent), driverLifetime)
	}
	return w.set(ctx, guard, n, confirmCurrent)
}

// pauseRequest is the request of a pause without a stated lifetime, as the
// native setter takes it.
func pauseRequest() tesla.ProvisionalCurrentLimitRequest {
	return tesla.ProvisionalCurrentLimitRequest{LimitCurrentMaxAmps: 0, LimitTimeoutSeconds: LimitTimeoutSeconds, InhibitCharging: true}
}

// set sends a limit of at least the floor without a stated lifetime. The caller
// holds the lifecycle lock.
func (w *Writer) set(ctx context.Context, guard operation.GuardClaims, n uint32, confirm confirmation) Result {
	request := tesla.ProvisionalCurrentLimitRequest{LimitCurrentMaxAmps: n, LimitTimeoutSeconds: LimitTimeoutSeconds}
	return w.held(guard, request, w.send(ctx, guard, request, n, Result{}, confirm), driverLifetime)
}

// confirmation names the fact whose later candidate confirms a command.
type confirmation int

const (
	confirmNone confirmation = iota
	confirmCurrent
	confirmSupply
)

// send makes the one native exchange of a command and answers with its
// evidence. The caller holds the lifecycle lock and has admitted the guard.
func (w *Writer) send(ctx context.Context, guard operation.GuardClaims, request tesla.ProvisionalCurrentLimitRequest, want uint32, pre Result, confirm confirmation) Result {
	if reason := w.admit(ctx, guard); reason != "" {
		pre.Level, pre.Reason = LevelFailedNoContact, reason
		return pre
	}
	started := w.clock.Now()
	native, err, publicationErr := w.cfg.Reader.SetProvisionalCurrentLimit(ctx, request)
	r := pre
	r.Native, r.Started = native, started
	r.PublicationErr = errors.Join(r.PublicationErr, publicationErr)
	r.Sent, r.HasSent = native.Encoded, native.HasEncoded
	switch {
	case !native.PossiblyTransmitted:
		r.Level, r.Reason = LevelFailedNoContact, ReasonSetRefused
		if err != nil {
			r.Reason += ": " + err.Error()
		}
		return r
	case native.Set.State == tesla.Gen3ReadEvidenceRejected:
		r.Level, r.Reason = LevelNoEffect, rejectedReason(native.Set)
		return r
	case !native.Acknowledged:
		r.Level, r.Reason = LevelUnknown, ReasonNoAcknowledge
		return r
	}
	r.AckAt = native.Set.ReceiptWall
	r.Dispatched = sentWall(native.Set)
	readback, ok := native.Readback.ProvisionalReadback()
	if !ok || native.Outcome != tesla.Gen3ReadEvidenceAck {
		r.Level, r.Reason = LevelProtocolAck, ReasonNoReadback
		return r
	}
	r.Returned, r.HasReturned = readback, true
	r.Matches = native.Comparison == tesla.CurrentLimitMatch
	r.Published, r.HasPublished = publishedOf(readback, w.acq.UsesDocumentedProvisionalReadback(), native.Encoded.InhibitCharging)
	r.Level = LevelProtocolAck
	var candidateID semreg.CandidateID
	contradicted := false
	switch confirm {
	case confirmCurrent:
		candidateID = w.cfg.Publication.ConnectorCandidateIdentifier(reader.ElementAllocatedCurrent)
		contradicted = r.HasPublished && r.Published != want
	case confirmSupply:
		// A current other than the requested one is neither a confirmation nor
		// a contradiction of the supply state.
		candidateID = w.cfg.Publication.EVSECandidateIdentifier(reader.ElementSupply)
		inhibit, known := readback.EffectiveInhibit(w.acq.UsesDocumentedProvisionalReadback(), native.Encoded.InhibitCharging)
		contradicted = known && inhibit != native.Encoded.InhibitCharging
	}
	if confirm != confirmNone && (r.Matches || contradicted) {
		if snapshot, candidate, ok := w.later(ctx, native.Set, candidateID); ok {
			r.Snapshot, r.Candidate = &snapshot, &candidate
			r.Level = LevelConflict
			if r.Matches {
				r.Level = LevelReadbackConfirmed
			}
		}
	}
	return r
}

// rejectedReason carries the code of the station's refusal.
func rejectedReason(set tesla.Gen3ReadRecord) string {
	switch {
	case set.HasApplicationStatus:
		return ReasonRejected + " with status " + strconv.FormatUint(uint64(set.ApplicationStatus), 10)
	case set.HasExceptionStatus:
		return ReasonRejected + " with Modbus exception " + strconv.FormatUint(uint64(set.ExceptionStatus), 10)
	}
	return ReasonRejected
}

// sentWall is the wall time at which the t25 request was written: its
// acknowledgement's wall receipt less the exchange's own duration.
func sentWall(set tesla.Gen3ReadRecord) time.Time {
	if set.ReceivedAt >= set.SentAt {
		return set.ReceiptWall.Add(-(set.ReceivedAt - set.SentAt))
	}
	return set.ReceiptWall
}

// later is the exact later snapshot that carries the named candidate published
// from this exchange's acknowledgement.
func (w *Writer) later(ctx context.Context, set tesla.Gen3ReadRecord, id semreg.CandidateID) (semreg.Snapshot, semreg.FactCandidate, bool) {
	input := w.session.SemanticInput()
	if input == nil {
		return semreg.Snapshot{}, semreg.FactCandidate{}, false
	}
	cut, err := input.Capture(ctx, driver.Filter{Assets: []semreg.AssetID{w.id.asset}})
	if err != nil || len(cut.Snapshots) == 0 {
		return semreg.Snapshot{}, semreg.FactCandidate{}, false
	}
	want := semreg.Int64(strconv.FormatInt(set.ReceiptWall.UTC().UnixNano(), 10))
	for _, snapshot := range cut.Snapshots {
		for _, envelope := range snapshot.Facts {
			for _, candidate := range envelope.Candidates {
				if scopedAs(id, candidate.CandidateID) && candidate.Times.ReceivedAt.UnixNanoseconds == want {
					return snapshot, candidate, true
				}
			}
		}
	}
	return semreg.Snapshot{}, semreg.FactCandidate{}, false
}
