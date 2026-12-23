package driver

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-modbusreg/driver/storage"
	"github.com/Project-Helianthus/helianthus-modbusreg/huawei"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func TestHuaweiPVTimeoutPreservesCommittedObservationReceipt(t *testing.T) {
	ctx := context.Background()
	base := &huaweiPVReceiptTestSession{}
	base.instance = "site-east"
	base.members = map[string]semdriver.NativeReader{}
	instance := &huaweiInstance{
		plan: semdriver.InstancePlan{Instance: base.instance, Transports: []semdriver.TransportClaim{{LinkNodeSlot: "logger"}}},
		config: resolvedTCP{options: tcpOptions{Family: "huawei.smartlogger", PV: &pvOptions{System: "plant",
			Freshness: semreg.FreshnessPolicy{PolicyID: "test.huawei", Version: "1.0.0", FreshForNS: "1000000000", RetainForNS: "10000000000", MaxWallUncertaintyNS: "0"},
		}}},
	}
	owners, err := instance.makePublishers(base)
	if err != nil {
		t.Fatal(err)
	}
	first, second := activeHuaweiObservationForUnit(t, 1), activeHuaweiObservationForUnit(t, 2)
	run := func(t *testing.T, step, generation uint64, retained bool, failed error) semreg.PublicationBatch {
		t.Helper()
		cycle := first
		cycle.Cycle, cycle.Generation = step, generation
		cycle.Reason = huawei.ProviderReasonGuardHeld
		cycle.Children = []huawei.ProviderChildObservation{
			huaweiPVReceiptChild(t, first.Children[0], step, false),
			huaweiPVReceiptChild(t, second.Children[0], step, retained),
		}
		cycle.Plant = []huawei.ProviderPlantGroup{{
			ProviderGroupEvidence: huawei.ProviderGroupEvidence{Retained: retained},
			Facts: []huawei.ProviderPlantFact{{Key: "plant_ac_power", Offset: 40525, Unit: "kW",
				Availability: huawei.FactValue, Value: huawei.Decimal{Coefficient: int64(step)}}},
		}}
		base.commitErr = failed
		elapsed := time.Duration(step) * time.Second
		receipt := storage.Receipt{Wall: time.Unix(1_800_000_000, 0).Add(elapsed), Mono: elapsed,
			ClockEpoch: "clock:huawei:test", Evidence: []string{strconv.FormatUint(step, 10)}}
		_, err := publishHuaweiPV(ctx, owners.session, owners.pv, instance.config.options.Family, cycle, receipt)
		if !errors.Is(err, failed) {
			t.Fatalf("cycle %d returned %v, want %v", step, err, failed)
		}
		return base.batch
	}

	original := run(t, 1, 1, false, nil)
	assertTimeout := func(batch, committed semreg.PublicationBatch) {
		t.Helper()
		if len(batch.FactUpserts) != len(committed.FactUpserts) {
			t.Fatalf("retention changed fact count from %d to %d", len(committed.FactUpserts), len(batch.FactUpserts))
		}
		var healthyValueChanged, child, plant bool
		for _, got := range batch.FactUpserts {
			prev := huaweiPVFact(t, committed, got.CandidateID)
			switch {
			case got.Key.FactID == "pv.system.active_power":
				plant = true
				assertHuaweiPVRetained(t, got, prev, "native.huawei.retained_observation")
			case slices.Contains(got.Quality.Reasons, "native.huawei.child_stale"):
				child = true
				assertHuaweiPVRetained(t, got, prev, "native.huawei.child_stale")
			default:
				healthyValueChanged = healthyValueChanged || !reflect.DeepEqual(got.Value, prev.Value)
				if got.Quality.Availability != semreg.AvailabilityAvailable ||
					got.Times.ReceivedAt == prev.Times.ReceivedAt || got.Times.ReceiptMonotonic == prev.Times.ReceiptMonotonic ||
					got.Times.ReceivedAt != got.Times.EvaluatedAt || got.Times.ReceiptMonotonic != got.Times.EvaluateMonotonic ||
					slices.Equal(got.Origin.Evidence, prev.Origin.Evidence) {
					t.Fatalf("healthy sibling did not receive a new observation: %s", got.Key.FactID)
				}
			}
		}
		if !healthyValueChanged || !child || !plant {
			t.Fatalf("got changed healthy sibling value %t, retained child %t, retained plant %t", healthyValueChanged, child, plant)
		}
	}
	assertTimeout(run(t, 2, 1, true, nil), original)
	assertTimeout(run(t, 3, 1, true, nil), original)
	run(t, 4, 1, false, errors.New("publication commit rejected"))
	assertTimeout(run(t, 5, 1, true, nil), original)
	recovery := run(t, 6, 1, false, nil)
	for _, got := range recovery.FactUpserts {
		prev := huaweiPVFact(t, original, got.CandidateID)
		// The plant power states no direction, retained or not.
		want := []semreg.DefinitionID{}
		if got.Key.FactID == "pv.system.active_power" {
			want = append(want, semreg.ReasonDirectionUnstated)
		}
		if got.Quality.Availability != semreg.AvailabilityAvailable || !slices.Equal(got.Quality.Reasons, want) ||
			got.Times.ReceivedAt == prev.Times.ReceivedAt || got.Times.ReceiptMonotonic == prev.Times.ReceiptMonotonic {
			t.Fatalf("recovered fact has no new receipt: %s", got.Key.FactID)
		}
	}
	assertTimeout(run(t, 7, 1, true, nil), recovery)

	for _, name := range []string{"native generation", "source epoch"} {
		t.Run(name, func(t *testing.T) {
			var generation uint64 = 2
			if name == "source epoch" {
				base.epoch = "epoch:replacement"
				generation = 1
			}
			batch := run(t, 8, generation, true, nil)
			for _, got := range batch.FactUpserts {
				if got.Key.FactID == "pv.system.active_power" || got.Quality.Availability != semreg.AvailabilityAvailable ||
					slices.Contains(got.Quality.Reasons, "native.huawei.child_stale") {
					t.Fatalf("retained input crossed %s: %s", name, got.Key.FactID)
				}
			}
			if len(batch.FactUpserts) == 0 || len(batch.FactUpserts) >= len(original.FactUpserts) {
				t.Fatalf("expected only healthy sibling updates across %s", name)
			}
		})
	}
}

func assertHuaweiPVRetained(t *testing.T, got, prev semreg.FactCandidate, reason semreg.DefinitionID) {
	t.Helper()
	if got.Times.ReceivedAt != prev.Times.ReceivedAt || got.Times.ReceiptMonotonic != prev.Times.ReceiptMonotonic ||
		got.Times.EvaluatedAt == prev.Times.EvaluatedAt || got.Times.EvaluateMonotonic == prev.Times.EvaluateMonotonic ||
		got.Quality.Availability != semreg.AvailabilityDegraded || !slices.Contains(got.Quality.Reasons, reason) ||
		!slices.Equal(got.Evidence, prev.Evidence) || !slices.Equal(got.Origin.Evidence, prev.Origin.Evidence) ||
		!reflect.DeepEqual(got.Value, prev.Value) {
		t.Fatalf("%s lost the committed observation on retention", got.Key.FactID)
	}
	if err := got.Validate(); err != nil {
		t.Fatalf("invalid retained candidate: %v", err)
	}
}

func huaweiPVFact(t *testing.T, batch semreg.PublicationBatch, id semreg.CandidateID) semreg.FactCandidate {
	t.Helper()
	for _, fact := range batch.FactUpserts {
		if fact.CandidateID == id {
			return fact
		}
	}
	t.Fatalf("candidate %s was absent from the committed batch", id)
	return semreg.FactCandidate{}
}

func huaweiPVReceiptChild(t *testing.T, child huawei.ProviderChildObservation, step uint64, retained bool) huawei.ProviderChildObservation {
	t.Helper()
	for _, profile := range huawei.SUN2000MonitoringProfiles() {
		if profile.ID() != child.ProfileID {
			continue
		}
		var groups []huawei.SUN2000GroupReading
		for _, request := range profile.Plan(child.UnitID) {
			words := make([]uint16, request.Quantity)
			for i := range words {
				words[i] = uint16(step) + uint16(child.UnitID)
			}
			groups = append(groups, huawei.SUN2000GroupReading{Offset: request.Offset, Quantity: request.Quantity,
				Words: words, Outcome: huawei.SUN2000GroupAnswered, Cycle: step, Retained: retained})
		}
		var err error
		child.Reading, err = profile.Decode(child.UnitID, groups)
		if err != nil {
			t.Fatal(err)
		}
		if retained {
			child.Evidence, child.Reason = huawei.ProviderEvidenceStale, huawei.ProviderReasonChildTimeout
		}
		return child
	}
	t.Fatal("missing child profile")
	return child
}

type huaweiPVReceiptTestSession struct {
	recordingTCPTestSession
	commitErr error
	epoch     semreg.SourceEpochID
}

func (s *huaweiPVReceiptTestSession) Prepare(mutate func(*semreg.PublicationBatch)) (semreg.PublicationBatch, error) {
	return s.recordingTCPTestSession.Prepare(func(batch *semreg.PublicationBatch) {
		if s.epoch != "" {
			batch.SourceEpochID = s.epoch
		}
		if mutate != nil {
			mutate(batch)
		}
	})
}

func (s *huaweiPVReceiptTestSession) Publisher() semdriver.Publisher { return s }

func (s *huaweiPVReceiptTestSession) Begin(context.Context) (semdriver.PublicationTransaction, error) {
	return s, nil
}

func (s *huaweiPVReceiptTestSession) Commit(ctx context.Context) error {
	if s.commitErr != nil {
		return s.commitErr
	}
	return s.recordingTCPTestSession.Commit(ctx)
}
