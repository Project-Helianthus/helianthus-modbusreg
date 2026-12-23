package storage

import (
	"context"
	"slices"
	"testing"

	"github.com/Project-Helianthus/helianthus-modbusreg/sunspec"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
)

// requireDirectionMarks checks the facts of an element against the direction
// mark: it is carried by all of them or by none.
func requireDirectionMarks(t *testing.T, k *kernel, element semreg.DefinitionID, marked bool) {
	t.Helper()
	facts := factsOf(k, element)
	if len(facts) == 0 {
		t.Fatalf("no %s fact", element)
	}
	for _, c := range facts {
		if slices.Contains(c.Quality.Reasons, semreg.ReasonDirectionUnstated) != marked || c.Quality.Validity != semreg.ValidityGood {
			t.Errorf("%s: quality %+v, want marked %v", element, c.Quality, marked)
		}
	}
}

func TestHuaweiBatteryCurrentIsMarkedAndTheStatedPowerIsNot(t *testing.T) {
	s := newSession("asset:inverter-a", "source-a", "epoch-1", 1)
	p := newPublisher(t, huaweiConfig(), s, nil)
	publishHuawei(t, p, HuaweiObservation{Children: []HuaweiChild{childOf(t, "LB-C00", 1, withWords(map[uint16]uint16{37001: 0, 37002: 1500}))}, Receipt: receipt(1)})
	requireDirectionMarks(t, s.k, "storage.pack.current", true)
	requireDirectionMarks(t, s.k, "storage.pack.power", false)
	requireDirectionMarks(t, s.k, "storage.pack.voltage", false)
}

func TestSunSpecPackCurrentAndPowerAreMarked(t *testing.T) {
	snap := batteryChain(t, func(r sunspec.DecoderRegistry) [][]uint16 {
		return [][]uint16{packBlock713(t, r), base802(t, r)}
	})
	s := newSession("asset:sunspec-b", "source-b", "epoch-1", 1)
	p := newPublisher(t, sunConfig(), s, nil)
	if err := p.PublishSunSpec(context.Background(), SunSpecObservation{Decisions: decisions(t, snap), Receipt: receipt(1)}); err != nil {
		t.Fatal(err)
	}
	requireDirectionMarks(t, s.k, "storage.pack.current", true)
	requireDirectionMarks(t, s.k, "storage.pack.power", true)
	requireDirectionMarks(t, s.k, "storage.pack.voltage", false)
}

func TestGrowattPackCurrentIsMarked(t *testing.T) {
	f := loadFixture(t)
	s := f.session()
	p := newPublisher(t, f.config(), s, f.packAllocator(t))
	if err := p.PublishGrowatt(context.Background(), f.observe(t, f.Cases[0].Raw, 1, false)); err != nil {
		t.Fatal(err)
	}
	requireDirectionMarks(t, s.k, "storage.pack.current", true)
	requireDirectionMarks(t, s.k, "storage.pack.voltage", false)
}
