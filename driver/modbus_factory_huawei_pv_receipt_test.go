package driver

import (
	"slices"
	"testing"

	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
)

func TestHuaweiPVTimeoutPreservesCommittedObservationReceipt(t *testing.T) {
	original := huaweiPVReceiptCandidate("timed-out", "10", semreg.FreshnessFresh)
	sibling := huaweiPVReceiptCandidate("healthy", "10", semreg.FreshnessFresh)
	session := new(endpointPublicationSession)
	session.rememberHuaweiPVReceipts([]semreg.FactCandidate{original, sibling})

	for _, evaluation := range []semreg.Uint64{"30", "60"} {
		timeout := huaweiPVReceiptCandidate("timed-out", evaluation, semreg.FreshnessStale)
		healthy := huaweiPVReceiptCandidate("healthy", evaluation, semreg.FreshnessFresh)
		unobserved := huaweiPVReceiptCandidate("unobserved", evaluation, semreg.FreshnessStale)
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
		if retained.Quality.Freshness != semreg.FreshnessStale ||
			!slices.Contains(retained.Quality.Reasons, "native.huawei.child_stale") ||
			!slices.Equal(retained.Evidence, original.Evidence) ||
			!slices.Equal(retained.Origin.Evidence, original.Origin.Evidence) {
			t.Fatalf("retained candidate lost availability or original evidence: %+v", retained)
		}
		if got[1].Times != healthy.Times || !slices.Equal(got[1].Evidence, healthy.Evidence) {
			t.Fatalf("healthy sibling lost its new read: %+v", got[1])
		}
		session.rememberHuaweiPVReceipts(got)
	}

	recovery := huaweiPVReceiptCandidate("timed-out", "80", semreg.FreshnessFresh)
	failed := huaweiPVReceiptCandidate("timed-out", "90", semreg.FreshnessFresh)
	timeout := huaweiPVReceiptCandidate("timed-out", "100", semreg.FreshnessStale)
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

func TestHuaweiPVTimeoutPreservesCommittedPlantReceipt(t *testing.T) {
	original := huaweiPVReceiptCandidate("plant", "10", semreg.FreshnessFresh)
	timeout := huaweiPVReceiptCandidate("plant", "30", semreg.FreshnessFresh)
	timeout.Quality.Availability = semreg.AvailabilityDegraded
	session := new(endpointPublicationSession)
	session.rememberHuaweiPVReceipts([]semreg.FactCandidate{original})
	result := preserveHuaweiPVReceipts([]semreg.FactCandidate{timeout}, session.huaweiPVReceipts)
	if len(result) != 1 {
		t.Fatalf("expected one retained plant candidate, got %d", len(result))
	}
	got := result[0]
	if got.Quality.Availability != semreg.AvailabilityDegraded || got.Quality.Freshness != semreg.FreshnessFresh ||
		!slices.Equal(got.Quality.Reasons, []semreg.DefinitionID{"native.huawei.retained_observation"}) {
		t.Fatalf("retained plant quality changed: %+v", got.Quality)
	}
	if got.Times.ReceivedAt != original.Times.ReceivedAt || got.Times.ReceiptMonotonic != original.Times.ReceiptMonotonic ||
		got.Times.EvaluatedAt != timeout.Times.EvaluatedAt || got.Times.EvaluateMonotonic != timeout.Times.EvaluateMonotonic ||
		got.Value != original.Value || !slices.Equal(got.Evidence, original.Evidence) || !slices.Equal(got.Origin.Evidence, original.Origin.Evidence) {
		t.Fatalf("retained plant lost the committed sample: %+v", got)
	}
}

func huaweiPVReceiptCandidate(id semreg.CandidateID, when semreg.Uint64, freshness semreg.Freshness) semreg.FactCandidate {
	wall := semreg.TimePoint{UnixNanoseconds: semreg.Int64(when), ClockID: "wall.utc", UncertaintyNS: "0"}
	monotonic := semreg.MonotonicPoint{ClockEpochID: "clock:huawei:test", Nanoseconds: when}
	evidence := []semreg.EvidenceRef{{Kind: semreg.DefinitionID("evidence:" + string(when))}}
	observed := false
	quality := semreg.Quality{Availability: semreg.AvailabilityAvailable, Freshness: freshness}
	if freshness == semreg.FreshnessStale {
		quality.Reasons = []semreg.DefinitionID{"native.huawei.child_stale"}
	}
	return semreg.FactCandidate{
		CandidateID: id,
		Value:       &semreg.Value{Kind: semreg.ValueBoolean, Boolean: &observed},
		Times: semreg.Times{
			ReceivedAt: wall, ReceiptMonotonic: monotonic,
			EvaluatedAt: wall, EvaluateMonotonic: monotonic,
		},
		Quality:  quality,
		Evidence: evidence,
		Origin:   semreg.OriginRef{Evidence: evidence},
	}
}
