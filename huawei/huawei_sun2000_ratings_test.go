package huawei

import (
	"fmt"
	"slices"
	"testing"
)

// ratingSummary is each rating fact of a child as key, value, cycle and
// retention.
func ratingSummary(t *testing.T, cycle ProviderCycle, unit uint8) []string {
	t.Helper()
	child, ok := cycle.Child(unit)
	if !ok {
		t.Fatalf("no child at unit %d", unit)
	}
	var out []string
	for _, fact := range child.Ratings {
		out = append(out, fmt.Sprintf("%s %d %d %s %s cycle=%d retained=%t", fact.Key, fact.Value.Coefficient, fact.Value.Exponent, fact.Unit, fact.Availability, fact.Cycle, fact.Retained))
	}
	return out
}

func wantRatings(prefix string, cycle uint64, retained bool) []string {
	return []string{
		fmt.Sprintf("%sactive_limit 8800 -3 kW VALUE cycle=%d retained=%t", prefix, cycle, retained),
		fmt.Sprintf("%srated_power 8000 -3 kW VALUE cycle=%d retained=%t", prefix, cycle, retained),
	}
}

func ratingReadCount(cycle ProviderCycle) int {
	count := 0
	for _, exchange := range cycle.Exchanges {
		if exchange.Offset == 30073 || exchange.Offset == 30075 {
			count++
		}
	}
	return count
}

func TestTheRatingsAreReadAtAdmissionAndKeptForEveryCycle(t *testing.T) {
	const prefix = "huawei.sun2000.m1."
	rig, cycles := h06RunFixture(t, "sdongle_provider_cycles.json")
	for index, want := range []struct {
		reads    int
		cycle    uint64
		retained bool
	}{
		{2, 1, false}, // identification
		{0, 1, false}, // guard held
		{0, 1, false}, // the child answers one group, then times out
		{0, 0, false}, // guard changed
		{2, 5, false}, // identification again
	} {
		if got := ratingReadCount(cycles[index]); got != want.reads {
			t.Fatalf("cycle %d: %d rating reads, want %d", index+1, got, want.reads)
		}
		if want.cycle == 0 {
			continue
		}
		if got := ratingSummary(t, cycles[index], 1); !slices.Equal(got, wantRatings(prefix, want.cycle, want.retained)) {
			t.Fatalf("cycle %d: ratings %v", index+1, got)
		}
	}
	// A cycle in which the gateway does not answer reads no child: the ratings
	// are retained like the other values.
	guard := h06FC03(100, 37410, 3, h06Answer{err: h06Timeout()})
	stale := rig.refresh(t, guard, guard, guard, guard)
	if got := ratingSummary(t, stale, 1); !slices.Equal(got, wantRatings(prefix, 5, true)) || ratingReadCount(stale) != 0 {
		t.Fatalf("unread child: ratings %v", got)
	}
}

func TestEachInverterBehindTheLoggerHasItsRatings(t *testing.T) {
	_, cycles := h06RunFixture(t, "smartlogger_provider_cycles.json")
	for _, unit := range []uint8{1, 2} {
		if got := ratingSummary(t, cycles[0], unit); !slices.Equal(got, wantRatings("huawei.sun2000.m3.", 1, false)) {
			t.Fatalf("unit %d: ratings %v", unit, got)
		}
	}
}

// ratingCycle runs one S-Dongle fixture cycle with the given rating reads in
// place of the harness defaults.
func ratingCycle(t *testing.T, rig *h06Rig, step h06Cycle, reads ...h06Expected) ProviderCycle {
	t.Helper()
	script := h06Script(t, rig.sources, "S-Dongle", step)
	status := slices.IndexFunc(script, func(read h06Expected) bool { return read.unit == 1 && read.offset == 32000 })
	if status < 0 {
		t.Fatalf("%s reads no status group", step.Name)
	}
	return rig.refresh(t, slices.Insert(script, status, reads...)...)
}

func requireCurrentChild(t *testing.T, cycle ProviderCycle) {
	t.Helper()
	child, ok := cycle.Child(1)
	if !ok || child.Evidence != ProviderEvidenceCurrent || child.Reason != ProviderReasonRead || len(child.Reading.Facts()) == 0 {
		t.Fatalf("child %+v", h06ChildSummary(cycle))
	}
}

func TestAnUnansweredRatingKeepsEveryOtherValue(t *testing.T) {
	const prefix = "huawei.sun2000.m1."
	rated := h06FC03(1, 30073, 2, h06Answer{words: []uint16{0, 8000}})
	maximum := h06FC03(1, 30075, 2, h06Answer{words: []uint16{0, 8800}})
	timeout := h06FC03(1, 30075, 2, h06Answer{err: h06Timeout()})
	refused := func(code uint8) h06Expected {
		return h06FC03(1, 30075, 2, h06Answer{err: h06Exception(0x03, code)})
	}
	onlyRated := func(cycle uint64) []string { return wantRatings(prefix, cycle, false)[1:] }
	fixture, _ := h06Load(t, "sdongle_provider_cycles.json")
	for name, test := range map[string]struct {
		first, again []h06Expected
		want, after  []string
	}{
		"absent register": {[]h06Expected{refused(2), rated}, []h06Expected{refused(2), rated}, onlyRated(1), onlyRated(5)},
		// a register refused with exception 3 is not sent again
		"refused register": {[]h06Expected{refused(3), rated}, []h06Expected{rated}, onlyRated(1), onlyRated(5)},
		// a failed read ends the rating reads of that admission
		"failed read": {[]h06Expected{timeout, timeout, timeout, timeout}, []h06Expected{maximum, rated}, nil, wantRatings(prefix, 5, false)},
		// and keeps the values of the same identity
		"failed later read": {[]h06Expected{maximum, rated}, []h06Expected{timeout, timeout, timeout, timeout}, wantRatings(prefix, 1, false), wantRatings(prefix, 1, false)},
	} {
		t.Run(name, func(t *testing.T) {
			rig := newH06Rig(t, "S-Dongle", []uint8{1})
			first := ratingCycle(t, rig, fixture.Cycles[0], test.first...)
			requireCurrentChild(t, first)
			if got := ratingSummary(t, first, 1); !slices.Equal(got, test.want) {
				t.Fatalf("first ratings %v, want %v", got, test.want)
			}
			for _, step := range fixture.Cycles[1:4] {
				rig.refresh(t, h06Script(t, rig.sources, "S-Dongle", step)...)
			}
			again := ratingCycle(t, rig, fixture.Cycles[4], test.again...)
			requireCurrentChild(t, again)
			if got := ratingSummary(t, again, 1); !slices.Equal(got, test.after) {
				t.Fatalf("ratings after identification %v, want %v", got, test.after)
			}
		})
	}
}

func TestAFencedIdentityTakesNoRatingAlong(t *testing.T) {
	child := &huaweiChildState{ratings: []SUN2000Fact{{Key: "huawei.sun2000.m1.rated_power"}}}
	copied := child.clone()
	child.fence()
	if len(child.ratings) != 0 || len(copied.ratings) != 1 {
		t.Fatalf("ratings %v, copy %v", child.ratings, copied.ratings)
	}
}
