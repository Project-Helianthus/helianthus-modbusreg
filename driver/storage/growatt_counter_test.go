package storage

import (
	"context"
	"testing"

	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
)

func TestGrowattCounterDecreaseKeepsTheNewNativeThroughput(t *testing.T) {
	f := loadFixture(t)
	session := f.session()
	publisher := newPublisher(t, f.config(), session, f.packAllocator(t))
	ctx := context.Background()

	var original semreg.FactCandidate
	for i, raw := range []uint16{65534, 1} {
		native := f.rtu(2)
		native.replies[0x0100][5] = raw
		reader := readerFor(f, native, i+1)
		if err := publisher.ObserveGrowatt(ctx, reader); err != nil {
			t.Fatal(err)
		}
		candidate := only(t, session.k, "storage.capacity.charge")
		requireQuantity(t, session.k, "storage.capacity.remaining", "415", -1, unitAmpereHour)
		requireQuantity(t, session.k, "storage.capacity.full_charge", "1", 2, unitAmpereHour)
		if i == 0 {
			requireQuantity(t, session.k, "storage.capacity.charge", "65534", -1, unitAmpereHour)
			original = candidate
			continue
		}
		requireQuantity(t, session.k, "storage.capacity.charge", "1", -1, unitAmpereHour)
		if candidate.CandidateID != original.CandidateID || candidate.Revision == original.Revision ||
			candidate.Times.ReceivedAt == original.Times.ReceivedAt || candidate.Quality.Assertion != semreg.AssertionObserved {
			t.Fatalf("current counter did not retain the native identity and new receipt: %+v", candidate)
		}
	}
}
