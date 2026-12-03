package storage

import (
	"context"
	"slices"
	"testing"

	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
)

func TestGrowattCounterDecreasePublishesTheNewRawCapacity(t *testing.T) {
	f := loadFixture(t)
	session := f.session()
	publisher := newPublisher(t, f.config(), session, f.packAllocator(t))
	ctx := context.Background()

	observe := func(raw uint16, sequence int, coefficient string, revision semreg.Uint64) map[semreg.DefinitionID]semreg.FactCandidate {
		t.Helper()
		native := f.rtu(2)
		native.replies[0x0100][5] = raw
		batchesBefore := len(session.k.batches)
		if err := publisher.ObserveGrowatt(ctx, readerFor(f, native, sequence)); err != nil {
			t.Fatal(err)
		}
		if len(session.k.batches) != batchesBefore+1 {
			t.Fatal("counter sample did not commit exactly one publication")
		}
		batch := session.k.batches[batchesBefore]
		requireQuantity(t, session.k, "storage.capacity.charge", coefficient, 1, unitAmpereHour)
		requireQuantity(t, session.k, "storage.capacity.remaining", "415", -1, unitAmpereHour)
		requireQuantity(t, session.k, "storage.capacity.full_charge", "1", 2, unitAmpereHour)
		current := make(map[semreg.DefinitionID]semreg.FactCandidate)
		for _, element := range []semreg.DefinitionID{"storage.capacity.charge", "storage.capacity.remaining", "storage.capacity.full_charge"} {
			candidate := only(t, session.k, element)
			if candidate.Revision != revision || candidate.Quality.Assertion != semreg.AssertionObserved ||
				candidate.Quality.Availability != semreg.AvailabilityAvailable ||
				!slices.ContainsFunc(batch.FactUpserts, func(c semreg.FactCandidate) bool { return c.CandidateID == candidate.CandidateID }) ||
				slices.Contains(batch.FactWithdrawals, candidate.CandidateID) {
				t.Fatalf("%s was not freshly published as an observed quantity: %+v", element, candidate)
			}
			current[element] = candidate
		}
		return current
	}

	first := observe(500, 1, "5", "1")
	second := observe(400, 2, "4", "2")
	for element, before := range first {
		after := second[element]
		if after.CandidateID != before.CandidateID || after.Times.ReceivedAt == before.Times.ReceivedAt ||
			after.Times.ReceiptMonotonic == before.Times.ReceiptMonotonic {
			t.Errorf("%s did not retain the native identity with a new receipt: %+v", element, after)
		}
	}
}
