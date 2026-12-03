package driver

import semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"

type huaweiPVReceipt struct {
	value            *semreg.Value
	receivedAt       semreg.TimePoint
	receiptMonotonic semreg.MonotonicPoint
	evidence         []semreg.EvidenceRef
	originEvidence   []semreg.EvidenceRef
}

// Retained PV values keep the receipt and evidence of the committed
// observation that produced the value.
func preserveHuaweiPVReceipts(facts []semreg.FactCandidate, receipts map[semreg.CandidateID]huaweiPVReceipt) []semreg.FactCandidate {
	kept := facts[:0]
	for _, fact := range facts {
		if huaweiPVRetained(fact) {
			receipt, ok := receipts[fact.CandidateID]
			if !ok {
				continue
			}
			fact.Value = receipt.value
			fact.Times.ReceivedAt = receipt.receivedAt
			fact.Times.ReceiptMonotonic = receipt.receiptMonotonic
			fact.Evidence = receipt.evidence
			fact.Origin.Evidence = receipt.originEvidence
			if fact.Quality.Availability == semreg.AvailabilityDegraded {
				fact.Quality.Reasons = []semreg.DefinitionID{"native.huawei.retained_observation"}
			}
		}
		kept = append(kept, fact)
	}
	return kept
}

// Called after the publication commits. The session belongs to one source
// epoch, so a replacement cannot borrow the previous epoch's receipts.
func (s *endpointPublicationSession) rememberHuaweiPVReceipts(facts []semreg.FactCandidate) {
	if s.huaweiPVReceipts == nil {
		s.huaweiPVReceipts = make(map[semreg.CandidateID]huaweiPVReceipt)
	}
	for _, fact := range facts {
		if !huaweiPVRetained(fact) {
			s.huaweiPVReceipts[fact.CandidateID] = huaweiPVReceipt{
				value: fact.Value, receivedAt: fact.Times.ReceivedAt, receiptMonotonic: fact.Times.ReceiptMonotonic,
				evidence: fact.Evidence, originEvidence: fact.Origin.Evidence,
			}
		}
	}
}

func huaweiPVRetained(fact semreg.FactCandidate) bool {
	return fact.Quality.Freshness == semreg.FreshnessStale || fact.Quality.Availability == semreg.AvailabilityDegraded
}
