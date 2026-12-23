package driver

import (
	"slices"

	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
)

type huaweiPVReceipt struct {
	generation       uint64
	value            *semreg.Value
	receivedAt       semreg.TimePoint
	receiptMonotonic semreg.MonotonicPoint
	evidence         []semreg.EvidenceRef
	originEvidence   []semreg.EvidenceRef
}

// The PV projector marks retained plant and child values differently.
func huaweiPVRetentionReason(fact semreg.FactCandidate) semreg.DefinitionID {
	if slices.Contains(fact.Quality.Reasons, "native.huawei.child_stale") {
		return "native.huawei.child_stale"
	}
	if fact.Quality.Availability == semreg.AvailabilityDegraded {
		return "native.huawei.retained_observation"
	}
	return ""
}

// A retained value comes from the same committed observation as its receipt and evidence.
func preserveHuaweiPVReceipts(facts []semreg.FactCandidate, receipts map[semreg.CandidateID]huaweiPVReceipt, generation uint64) []semreg.FactCandidate {
	kept := facts[:0]
	for _, fact := range facts {
		if reason := huaweiPVRetentionReason(fact); reason != "" {
			receipt, ok := receipts[fact.CandidateID]
			if !ok || receipt.generation != generation {
				continue
			}
			fact.Value = receipt.value
			fact.Times.ReceivedAt = receipt.receivedAt
			fact.Times.ReceiptMonotonic = receipt.receiptMonotonic
			fact.Evidence = receipt.evidence
			fact.Origin.Evidence = receipt.originEvidence
			fact.Quality.Availability = semreg.AvailabilityDegraded
			if !slices.Contains(fact.Quality.Reasons, reason) {
				fact.Quality.Reasons = append(slices.Clone(fact.Quality.Reasons), reason)
				slices.Sort(fact.Quality.Reasons)
			}
		}
		kept = append(kept, fact)
	}
	return kept
}

// Called after the publication commits. Candidate IDs scope the receipts to
// the bound resource and source epoch. Native reconnects also require a new receipt.
func (s *endpointPublicationSession) rememberHuaweiPVReceipts(facts []semreg.FactCandidate, generation uint64) {
	if s.huaweiPVReceipts == nil {
		s.huaweiPVReceipts = make(map[semreg.CandidateID]huaweiPVReceipt)
	}
	for _, fact := range facts {
		if huaweiPVRetentionReason(fact) == "" {
			s.huaweiPVReceipts[fact.CandidateID] = huaweiPVReceipt{
				generation: generation, value: fact.Value, receivedAt: fact.Times.ReceivedAt, receiptMonotonic: fact.Times.ReceiptMonotonic,
				evidence: fact.Evidence, originEvidence: fact.Origin.Evidence,
			}
		}
	}
}
