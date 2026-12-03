package replay

import (
	"fmt"
	"strconv"
	"testing"

	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

type sunSpecRecordedTime struct {
	Read           string
	WallAgeNS      int64  `json:"wall_age_ns"`
	MonotonicAgeNS uint64 `json:"monotonic_age_ns"`
	Freshness      semreg.Freshness
	Availability   semreg.Availability
}

func compareSunSpecPublicTime(t *testing.T, name string, frozen sunSpecRecordedTime, cut semdriver.SemanticCut) {
	t.Helper()
	matched := 0
	for _, snapshot := range cut.Snapshots {
		candidates := make(map[semreg.CandidateID]semreg.FactCandidate)
		var anchor semreg.FactCandidate
		for _, fact := range snapshot.Facts {
			if !isRecordedSunSpecFact(fact.Key.FactID) {
				continue
			}
			for _, candidate := range fact.Candidates {
				if candidate.Value == nil {
					continue
				}
				if len(candidates) == 0 {
					anchor = candidate
				}
				if candidate.Times.ReceivedAt != anchor.Times.ReceivedAt || candidate.Times.ReceiptMonotonic != anchor.Times.ReceiptMonotonic {
					t.Fatalf("%s: selected facts have different acquisition clocks", name)
				}
				candidates[candidate.CandidateID] = candidate
			}
		}
		if len(candidates) == 0 {
			continue
		}
		evaluated, err := semreg.EvaluateSnapshot(snapshot, sunSpecPublicTimeContext(t, anchor.Times, frozen))
		if err != nil {
			t.Fatalf("%s %s: %v", name, frozen.Read, err)
		}
		for _, fact := range evaluated.Facts {
			candidate, selected := candidates[fact.CandidateID]
			if !selected {
				continue
			}
			if fact.CandidateRevision != candidate.Revision || fact.Freshness != frozen.Freshness || fact.EffectiveAvailability != frozen.Availability {
				t.Errorf("%s %s %s: got revision %s, freshness %s, availability %s", name, frozen.Read, candidate.Key.FactID, fact.CandidateRevision, fact.Freshness, fact.EffectiveAvailability)
			}
			matched++
		}
	}
	if matched != 11 {
		t.Fatalf("%s %s: matched %d timed facts, want 11", name, frozen.Read, matched)
	}
}

func sunSpecPublicTimeContext(t *testing.T, times semreg.Times, frozen sunSpecRecordedTime) semreg.EvaluationContext {
	t.Helper()
	wall := times.ReceivedAt
	monotonic := times.ReceiptMonotonic
	wallNS, wallErr := strconv.ParseInt(string(wall.UnixNanoseconds), 10, 64)
	monoNS, monoErr := strconv.ParseUint(string(monotonic.Nanoseconds), 10, 64)
	if wallErr != nil || monoErr != nil {
		t.Fatal(fmt.Errorf("invalid receipt clocks: wall=%v monotonic=%v", wallErr, monoErr))
	}
	wall.UnixNanoseconds = semreg.Int64(strconv.FormatInt(wallNS+frozen.WallAgeNS, 10))
	monotonic.Nanoseconds = semreg.Uint64(strconv.FormatUint(monoNS+frozen.MonotonicAgeNS, 10))
	return semreg.EvaluationContext{EvaluatedAt: wall, EvaluateMonotonic: monotonic}
}
