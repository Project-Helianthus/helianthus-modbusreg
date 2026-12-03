package reader

import (
	"context"
	"math"
	"strconv"
	"testing"
	"time"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-modbusreg/tesla"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/graph"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/packs/evse"
)

func TestLifetimeReadPublishesOnTheConfiguredStation(t *testing.T) {
	const operation = tesla.FC100OperationWCGetLifetimeStats
	ctx := context.Background()
	cfg := syntheticConfig(operation)
	cfg.Version = "26.42.0"
	c := newCharger(t)
	clk := &clock{at: time.Unix(25, 0)}
	c.deps.Now = clk.now
	open := c.deps.Open
	c.deps.Open = func(config modbus.RTUProductionConfig) (tesla.Gen3ReadEndpoint, error) {
		endpoint, err := open(config)
		if err == nil {
			pushStationEnergy(c.endpoint, lifetimeEnergyMember(10, 1.25, 1), lifetimeEnergyMember(11, 0, 1))
		}
		return endpoint, err
	}
	pub := graphPublication()
	reader, err := NewChargerReader(cfg, pub, c.deps)
	if err != nil {
		t.Fatal(err)
	}
	session := &fakeSession{}
	if err := reader.Start(ctx, session); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { reader.Stop(ctx) })
	waitFor(t, "the first lifetime publication", func() bool {
		for _, batch := range session.committed() {
			if len(batch.FactUpserts) != 0 {
				return true
			}
		}
		return false
	})
	first := session.committed()
	var station semreg.ResourceID
	for _, resource := range first[0].ResourceUpserts {
		if resource.Kind == KindStation {
			station = resource.ResourceID
		}
	}
	if station == "" {
		t.Fatal("configured station resource was not published")
	}
	charge := candidateOf(t, first, elementStationCharged)
	discharge := candidateOf(t, first, elementStationDischarged)
	assertStationEnergy(t, charge, station, semreg.Decimal{Coefficient: "45", Exponent10: 2})
	assertStationEnergy(t, discharge, station, semreg.Decimal{Coefficient: "0"})
	services := 0
	for _, batch := range first {
		for _, service := range batch.ServiceUpserts {
			if service.Definition.ID != "evse.service.station" {
				continue
			}
			services++
			if service.Resource == nil || *service.Resource != station {
				t.Fatalf("station service has the wrong resource: %+v", service)
			}
		}
	}
	if services != 1 {
		t.Fatalf("station service publications = %d, want 1", services)
	}

	previous, _ := reader.Acquisition().Retained(operation)
	pushStationEnergy(c.endpoint, lifetimeEnergyMember(10, 0.5, 1), lifetimeEnergyMember(11, 7, 2))
	clk.set(time.Unix(65, 0))
	records, err := reader.Acquisition().PollOnce(ctx)
	if err != nil || len(records) != 1 {
		t.Fatalf("second lifetime read: %v, %d records", err, len(records))
	}
	if err := reader.IngestPolled(ctx, records[0]); err != nil {
		t.Fatal(err)
	}
	batches := session.committed()
	second := batches[len(batches)-1]
	if len(batches) != len(first)+1 || len(second.FactUpserts) != 1 || len(second.FactWithdrawals) != 0 || len(second.ServiceUpserts) != 0 {
		t.Fatalf("partial second result altered the other direction: %+v", second)
	}
	newCharge := second.FactUpserts[0]
	assertStationEnergy(t, newCharge, station, semreg.Decimal{Coefficient: "18", Exponent10: 2})
	if newCharge.CandidateID != charge.CandidateID || newCharge.Times.ReceivedAt == charge.Times.ReceivedAt ||
		newCharge.Times.ReceiptMonotonic == charge.Times.ReceiptMonotonic {
		t.Fatalf("new total did not preserve the candidate with its own receipt: %+v", newCharge)
	}
	snapshot := applyStationBatches(t, pub, batches)
	retained := candidateByID(snapshot)
	assertStationEnergy(t, retained[charge.CandidateID], station, semreg.Decimal{Coefficient: "18", Exponent10: 2})
	assertStationEnergy(t, retained[discharge.CandidateID], station, semreg.Decimal{Coefficient: "0"})
	assertStationEnergyAtTime(t, snapshot, newCharge, retained[discharge.CandidateID])

	if err := reader.IngestPolled(ctx, previous.LastGood); err != nil || len(session.committed()) != len(batches) {
		t.Fatalf("older lifetime read changed publication: %v", err)
	}
}

func assertStationEnergyAtTime(t *testing.T, snapshot semreg.Snapshot, charge, discharge semreg.FactCandidate) {
	t.Helper()
	// The scripted acquisition advances one second per response. Immediately
	// before the refreshed charge total reaches its 30-second freshness limit,
	// the retained discharge total is already stale on the same receipt clock.
	for _, cut := range []struct {
		age               time.Duration
		charge, discharge semreg.Freshness
	}{
		{29*time.Second + 500*time.Millisecond, semreg.FreshnessFresh, semreg.FreshnessStale},
		{601 * time.Second, semreg.FreshnessExpired, semreg.FreshnessExpired},
	} {
		clock := charge.Times.ReceiptMonotonic
		clock.Nanoseconds = semreg.Uint64(strconv.FormatInt(nanos(t, clock.Nanoseconds)+int64(cut.age), 10))
		current, err := semreg.EvaluateSnapshot(snapshot, semreg.EvaluationContext{
			EvaluatedAt:       snapshot.EvaluatedAt,
			EvaluateMonotonic: clock,
		})
		if err != nil {
			t.Fatal(err)
		}
		want := map[semreg.CandidateID]struct {
			freshness semreg.Freshness
			revision  semreg.Uint64
		}{charge.CandidateID: {cut.charge, charge.Revision}, discharge.CandidateID: {cut.discharge, discharge.Revision}}
		for _, fact := range current.Facts {
			expected, ok := want[fact.CandidateID]
			if !ok {
				continue
			}
			availability := map[semreg.Freshness]semreg.Availability{
				semreg.FreshnessFresh:   semreg.AvailabilityAvailable,
				semreg.FreshnessStale:   semreg.AvailabilityDegraded,
				semreg.FreshnessExpired: semreg.AvailabilityUnavailable,
			}[expected.freshness]
			if fact.Freshness != expected.freshness || fact.EffectiveAvailability != availability || fact.CandidateRevision != expected.revision {
				t.Fatalf("station current evaluation at %v: got %+v, want %s/%s at revision %s", cut.age, fact, expected.freshness, availability, expected.revision)
			}
			delete(want, fact.CandidateID)
		}
		if len(want) != 0 {
			t.Fatalf("station current evaluation at %v omitted %v", cut.age, want)
		}
	}
}

func applyStationBatches(t *testing.T, pub ChargerPublication, batches []semreg.PublicationBatch) semreg.Snapshot {
	t.Helper()
	catalog, err := graph.Embedded()
	if err != nil {
		t.Fatal(err)
	}
	kernel, err := semreg.NewGraphPublicationKernel(pub.Asset, catalog, evse.New())
	if err != nil {
		t.Fatal(err)
	}
	snapshot, _, err := applyKernelBatches(kernel, syntheticSources(t, pub), batches)
	if err != nil {
		t.Fatal(err)
	}
	return snapshot
}

func lifetimeEnergyMember(tag uint64, value float32, accumulation byte) []byte {
	return wrapperMember(tag, append(floatBits(value), 0x10, accumulation))
}

func pushStationEnergy(endpoint *scriptedEndpoint, members ...[]byte) {
	reply := wrapperMember(3, vitalsMessage(members...))
	endpoint.push(step{echo: true, terminal: terminal(6, 4, reply)})
}

func assertStationEnergy(t *testing.T, candidate semreg.FactCandidate, station semreg.ResourceID, number semreg.Decimal) {
	t.Helper()
	dim := candidate.Key.Dimensions[0]
	if dim.ID != "evse.dimension.asset" || dim.Value.Text == nil || *dim.Value.Text != string(station) ||
		candidate.Value == nil || candidate.Value.Quantity == nil ||
		*candidate.Value.Quantity != (semreg.Quantity{Number: number, Unit: "unit.joule"}) ||
		candidate.Evidence[0].Kind != "native.tesla.wc3.lifetime_statistics" {
		t.Fatalf("station energy = %+v", candidate)
	}
}

func TestStationEnergyRequiresExactRepresentableLifetimeOperand(t *testing.T) {
	for name, update := range map[string]func(*tesla.WCLifetimeAccumulatedEnergy){
		"omitted energy": func(e *tesla.WCLifetimeAccumulatedEnergy) { e.EnergyWh.Present = false },
		"omitted type":   func(e *tesla.WCLifetimeAccumulatedEnergy) { e.AccumulationType.Present = false },
		"period":         func(e *tesla.WCLifetimeAccumulatedEnergy) { e.PeriodSeconds.Present = true },
		"negative":       func(e *tesla.WCLifetimeAccumulatedEnergy) { e.EnergyWh.Value = -1 },
		"infinite":       func(e *tesla.WCLifetimeAccumulatedEnergy) { e.EnergyWh.Value = float32(math.Inf(1)) },
		"subnormal":      func(e *tesla.WCLifetimeAccumulatedEnergy) { e.EnergyWh.Value = math.SmallestNonzeroFloat32 },
	} {
		t.Run(name, func(t *testing.T) {
			energy := tesla.WCLifetimeAccumulatedEnergy{
				EnergyWh:         tesla.WCVitalsField[float32]{Value: 1, Present: true},
				AccumulationType: tesla.WCVitalsField[int32]{Value: 1, Present: true},
			}
			update(&energy)
			if _, ok := stationEnergyJoules(tesla.WCVitalsField[tesla.WCLifetimeAccumulatedEnergy]{Value: energy, Present: true}); ok {
				t.Fatal("ineligible lifetime operand was promoted")
			}
		})
	}
}
