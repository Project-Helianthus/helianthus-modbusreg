package write

import (
	"time"

	"github.com/Project-Helianthus/helianthus-modbusreg/tesla"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
)

// Level is the route outcome of one command.
type Level string

// The levels of a command. A refusal before the send is failed_no_contact with
// its reason; a mismatch between the returned t28 and the request stays a
// conflict or an acknowledgement and is never readback_confirmed.
const (
	LevelFailedNoContact   Level = "failed_no_contact"
	LevelProtocolAck       Level = "protocol_ack"
	LevelReadbackConfirmed Level = "readback_confirmed"
	LevelConflict          Level = "conflict"
	LevelNoEffect          Level = "no_effect"
	LevelUnknown           Level = "unknown"
)

// Result is the evidence of one command. The native request that was sent and
// the t28 that was returned are kept apart; neither stands for the other.
type Result struct {
	Level   Level
	Reason  string
	Release bool

	// Sent is the t25 request as encoded; HasSent is false when no t25 was sent.
	Sent    tesla.ProvisionalCurrentLimitRequest
	HasSent bool
	// Returned is the t28 read back after the t26; HasReturned is false when
	// none was.
	Returned    tesla.ProvisionalCurrentLimitReadback
	HasReturned bool
	// Matches reports that the returned current, timeout and inhibit equal the
	// request as the native comparison states.
	Matches bool
	// Published is the allocated current the returned t28 gives when the
	// firmware's field rules resolve a provisional allocation.
	Published    uint32
	HasPublished bool

	Native tesla.ProvisionalCurrentLimitResult
	// Prerequisite is the t27 → t28 read this release made to learn the
	// configured current; HasPrerequisite is false when the latest t28 of the
	// generation was used and on a set, which reads nothing first.
	Prerequisite    tesla.Gen3ReadRecord
	HasPrerequisite bool
	// Configured is the t28 configured current of a release with the layout of
	// 24.44.3.
	Configured    uint32
	HasConfigured bool

	Started    time.Time
	Dispatched time.Time
	AckAt      time.Time

	// Snapshot and Candidate are the exact later snapshot and the candidate of
	// this readback: the allocated current or, for the supply operation, the
	// supply state. Absent for a release of the allocated current.
	Snapshot  *semreg.Snapshot
	Candidate *semreg.FactCandidate

	PublicationErr error
}

// LimitRequestSent reports that a t25 request was encoded and possibly transmitted. A
// native release that failed in its installation query encoded no t25.
func (r Result) LimitRequestSent() bool { return r.HasSent && r.Native.PossiblyTransmitted }

func refused(reason string) Result { return Result{Level: LevelFailedNoContact, Reason: reason} }

func publishedOf(rb tesla.ProvisionalCurrentLimitReadback, documented, pause bool) (uint32, bool) {
	inhibit, known := rb.EffectiveInhibit(documented, pause)
	switch {
	case !known:
		return 0, false
	case inhibit:
		return 0, true
	case rb.HasLimitCurrent && rb.LimitCurrentMaxAmps != 0 && (!documented || rb.HasLimitTimeout):
		return rb.LimitCurrentMaxAmps, true
	}
	return 0, false
}
