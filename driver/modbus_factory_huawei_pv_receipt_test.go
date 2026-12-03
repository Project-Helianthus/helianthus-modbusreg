package driver

import (
	"slices"
	"testing"

	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
)

func TestHuaweiPVTimeoutPreservesCommittedObservationReceipt(t *testing.T) {
	original := huaweiPVReceiptCandidate("timed-out", "10", semreg.AvailabilityAvailable)
	sibling := huaweiPVReceiptCandidate("healthy", "10", semreg.AvailabilityAvailable)
	session := new(endpointPublicationSession)
	session.rememberHuaweiPVReceipts([]semreg.FactCandidate{original, sibling})

	for _, evaluation := range []semreg.Uint64{"30", "60"} {
		timeout := huaweiPVReceiptCandidate("timed-out", evaluation, semreg.AvailabilityDegraded)
		healthy := huaweiPVReceiptCandidate("healthy", evaluation, semreg.AvailabilityAvailable)
		unobserved := huaweiPVReceiptCandidate("unobserved", evaluation, semreg.AvailabilityDegraded)
		got := preserveHuaweiPVReceipts([]semreg.FactCandidate{timeout, healthy, unobserved}, session.huaweiPVReceipts)
		if len(got) != 2 {
			t.Fatalf("got %d updates, want only timed-out and healthy child", len(got))
		}
		retained := got[0]
		if retained.Times.ReceivedAt != original.Times.ReceivedAt ||
			retained.Times.ReceiptMonotonic != original.Times.ReceiptMonotonic ||
			retained.Times.EvaluatedAt != timeout.Times.EvaluatedAt ||
			retained.Times.EvaluateMonotonic != timeout.Times.EvaluateMonotonic {
			t.Fatalf("timeout changed the receipt or lost the new evaluation: %+v", retained.Times)
		}
		if retained.Quality.Availability != semreg.AvailabilityDegraded ||
			!slices.Contains(retained.Quality.Reasons, "native.huawei.retained_observation") ||
			!slices.Equal(retained.Evidence, original.Evidence) ||
			!slices.Equal(retained.Origin.Evidence, original.Origin.Evidence) {
			t.Fatalf("retained candidate lost availability or original evidence: %+v", retained)
		}
		if got[1].Times != healthy.Times || !slices.Equal(got[1].Evidence, healthy.Evidence) {
			t.Fatalf("healthy sibling lost its new read: %+v", got[1])
		}
		session.rememberHuaweiPVReceipts(got)
	}

	recovery := huaweiPVReceiptCandidate("timed-out", "80", semreg.AvailabilityAvailable)
	failed := huaweiPVReceiptCandidate("timed-out", "90", semreg.AvailabilityAvailable)
	timeout := huaweiPVReceiptCandidate("timed-out", "100", semreg.AvailabilityDegraded)
	// The provider did see the failed publication's value and may reoffer
	// it as retained. It has no matching receipt in committed state.
	staleUncommitted := true
	failed.Value = &semreg.Value{Kind: semreg.ValueBoolean, Boolean: &staleUncommitted}
	timeout.Value = failed.Value
	// Preparing another read without committing it does not change the cache.
	session.rememberHuaweiPVReceipts([]semreg.FactCandidate{recovery})
	preserveHuaweiPVReceipts([]semreg.FactCandidate{failed}, session.huaweiPVReceipts)
	result := preserveHuaweiPVReceipts([]semreg.FactCandidate{timeout}, session.huaweiPVReceipts)
	if len(result) != 1 || result[0].Times.ReceivedAt != recovery.Times.ReceivedAt ||
		result[0].Value == nil || *result[0].Value.Boolean != *recovery.Value.Boolean ||
		!slices.Equal(result[0].Evidence, recovery.Evidence) {
		t.Fatalf("timeout did not use last successful recovery: %+v", result)
	}
	if got := preserveHuaweiPVReceipts([]semreg.FactCandidate{timeout}, nil); len(got) != 0 {
		t.Fatalf("replacement epoch accepted a borrowed receipt: %+v", got)
	}
}

func huaweiPVReceiptCandidate(id semreg.CandidateID, when semreg.Uint64, availability semreg.Availability) semreg.FactCandidate {
	wall := semreg.TimePoint{UnixNanoseconds: semreg.Int64(when), ClockID: "wall.utc", UncertaintyNS: "0"}
	monotonic := semreg.MonotonicPoint{ClockEpochID: "clock:huawei:test", Nanoseconds: when}
	evidence := []semreg.EvidenceRef{{Kind: semreg.DefinitionID("evidence:" + string(when))}}
	observed := false
	return semreg.FactCandidate{
		CandidateID: id,
		Value:       &semreg.Value{Kind: semreg.ValueBoolean, Boolean: &observed},
		Times: semreg.Times{
			ReceivedAt: wall, ReceiptMonotonic: monotonic,
			EvaluatedAt: wall, EvaluateMonotonic: monotonic,
		},
		Quality:  semreg.Quality{Availability: availability},
		Evidence: evidence,
		Origin:   semreg.OriginRef{Evidence: evidence},
	}
}
