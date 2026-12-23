package storage

import (
	"context"
	"encoding/json"
	"os"
	"slices"
	"testing"

	producer "github.com/Project-Helianthus/helianthus-modbusreg/driver/storage"
	"github.com/Project-Helianthus/helianthus-modbusreg/internal/manifestresult"
	"github.com/Project-Helianthus/helianthus-modbusreg/sunspec"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

type sunSpecPriorInput struct {
	Words   []uint16         `json:"chain_words"`
	Receipt producer.Receipt `json:"received_at"`
}

func TestSunSpecPriorChainComparison(t *testing.T) {
	raw, err := os.ReadFile("testdata/sunspec_prior_comparison.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases map[string]sunSpecPriorInput
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	requested := os.Getenv("MANIFEST_CASE")
	if _, ok := cases[requested]; requested != "" && !ok {
		t.Fatalf("unknown SunSpec prior case %q", requested)
	}
	for _, name := range []string{"sunspec-prior-chain-with-805", "sunspec-prior-chain-without-805"} {
		caseID := "bb04-" + name
		if requested != "" && requested != caseID {
			continue
		}
		resultFile := manifestresult.New(t, caseID, manifestresult.Retained)
		t.Run(name, func(t *testing.T) {
			input := cases[caseID]
			snapshot := replaySunSpecPriorChain(t, input.Words)
			decisions, err := sunspec.EvaluateCapabilities(snapshot)
			if err != nil {
				t.Fatal(err)
			}
			session := &sunSpecPriorSession{growattThroughputSession: growattThroughputSession{current: make(map[semreg.CandidateID]semreg.FactCandidate)}}
			publisher, err := producer.New(producer.Config{
				Installation: "installation.test", Driver: "modbus", Instance: "storage.one", Bridge: "bridge.test",
				Battery: "battery-a", System: "system-a", First: true,
				SunSpec: []producer.SunSpecStorage{{Position: 1, Pack: "pack-1"}},
				Freshness: semreg.FreshnessPolicy{PolicyID: "policy:gateway-storage-native-receipt", Version: "1.0.0",
					FreshForNS: "60000000000", RetainForNS: "300000000000", MaxWallUncertaintyNS: "0"},
			}, huaweiGraphAllocator{}, session)
			if err != nil {
				t.Fatal(err)
			}
			observation := producer.SunSpecObservation{Decisions: decisions, Receipt: input.Receipt}
			if err := publisher.PublishSunSpec(context.Background(), observation); err != nil {
				t.Fatal(err)
			}
			if len(session.batches) != 1 {
				t.Fatalf("SunSpec observation committed %d batches, want 1", len(session.batches))
			}
			fields := map[string]any{
				"native.members": sunSpecPriorMembers(t, publisher),
				"producer.facts": sunSpecPriorFacts(t, session.current),
			}
			batch := session.batches[0]
			wireChain, _ := snapshot.WireChain()
			t.Logf("observation=%s source=%s epoch=%s generation=%s FC03 holding chain=%+v views=%d commits=1 upserts=%d withdrawals=%d write_sends=0",
				observation.Receipt.ObservationID, batch.SourceID, batch.SourceEpochID, batch.DriverGeneration,
				wireChain, snapshot.SourceViewCount(), len(batch.FactUpserts), len(batch.FactWithdrawals))
			if requested != "" {
				logSunSpecPriorComparison(t, caseID, name, sunSpecPriorInput{Words: snapshot.RawWords(), Receipt: observation.Receipt}, fields, resultFile)
			}
		})
	}
}

func replaySunSpecPriorChain(t *testing.T, words []uint16) sunspec.ChainSnapshot {
	t.Helper()
	if len(words) < 4 {
		t.Fatal("incomplete chain image")
	}
	var blocks [][]uint16
	for remaining := words[2:]; len(remaining) > 2; {
		length := int(remaining[1]) + 2
		if length > len(remaining) {
			t.Fatalf("model %d overruns the chain", remaining[0])
		}
		blocks = append(blocks, remaining[:length])
		remaining = remaining[length:]
	}
	registry, err := sunspec.NewStandardSunSpecDecoderRegistry(sunspec.ModelsRevisionV2)
	if err != nil {
		t.Fatal(err)
	}
	snapshot := chain(t, sunspec.ModelsRevisionV2, registry.DecoderKeys(), blocks...)
	if !slices.Equal(snapshot.RawWords(), words) {
		t.Fatal("terminal chain does not retain the complete replay image")
	}
	return snapshot
}

type sunSpecPriorSession struct {
	growattThroughputSession
}

func (s *sunSpecPriorSession) Publisher() driver.Publisher { return s }

func (s *sunSpecPriorSession) Prepare(mutate func(*semreg.PublicationBatch)) (semreg.PublicationBatch, error) {
	return s.growattThroughputSession.Prepare(func(batch *semreg.PublicationBatch) {
		batch.AssetID, batch.SourceID, batch.SourceEpochID = "asset:sunspec-b", "source-b", "epoch-1"
		batch.BatchID = semreg.BatchID("batch:source-b:1:" + string(batch.Sequence))
		if mutate != nil {
			mutate(batch)
		}
	})
}

func sunSpecPriorMembers(t *testing.T, publisher *producer.Publisher) map[string]producer.Native {
	t.Helper()
	members := make(map[string]producer.Native)
	for _, member := range publisher.Members() {
		key := string(member.Key.Local)
		switch member.Native.Source {
		case "storage.status.state_of_charge", "battery.string.state_of_charge", "battery.module.state_of_charge", "raw_span":
			if _, duplicate := members[key]; duplicate {
				t.Fatalf("duplicate native member %s", key)
			}
			members[key] = member.Native
		}
	}
	return members
}

func sunSpecPriorFacts(t *testing.T, candidates map[semreg.CandidateID]semreg.FactCandidate) map[string]any {
	t.Helper()
	facts := make(map[string]any)
	for _, candidate := range candidates {
		if len(candidate.Key.Dimensions) != 1 || candidate.Key.Dimensions[0].Value.Text == nil ||
			(candidate.Key.Dimensions[0].ID != "storage.dimension.pack" && candidate.Key.Dimensions[0].ID != "storage.dimension.cell") {
			t.Fatalf("expected a pack or cell subject for %s: %+v", candidate.Key.FactID, candidate.Key.Dimensions)
		}
		key := string(candidate.Key.FactID) + "@" + *candidate.Key.Dimensions[0].Value.Text
		if _, duplicate := facts[key]; duplicate {
			t.Fatalf("duplicate fact for %s", key)
		}
		facts[key] = map[string]any{
			"binding": candidate.BindingID, "generation": candidate.DriverGeneration, "revision": candidate.Revision,
			"original_received_at_ns": candidate.Times.ReceivedAt.UnixNanoseconds, "value": candidate.Value,
		}
		t.Logf("fact=%s origin=%s evidence=%v received_at_ns=%s receipt_monotonic=%s/%s", key, candidate.Origin.OriginID,
			candidate.Evidence, candidate.Times.ReceivedAt.UnixNanoseconds, candidate.Times.ReceiptMonotonic.ClockEpochID,
			candidate.Times.ReceiptMonotonic.Nanoseconds)
	}
	return facts
}

func logSunSpecPriorComparison(t *testing.T, caseID, row string, input sunSpecPriorInput, fields map[string]any, resultFile *manifestresult.Result) {
	t.Helper()
	if os.Getenv("MANIFEST_ROW") != row || os.Getenv("MANIFEST_ASSERTION") != "native" {
		t.Fatalf("unexpected SunSpec prior comparison identity for %s", caseID)
	}
	// The pinned fields are strings containing canonical JSON.
	var pinned map[string]string
	if err := json.Unmarshal([]byte(os.Getenv("MANIFEST_PINNED_FIELDS")), &pinned); err != nil {
		t.Fatalf("SunSpec prior comparison requires independent expected fields: %v", err)
	}
	key, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("MANIFEST_RESULT case=%s row=%s assertion=native", caseID, row)
	t.Logf("MANIFEST_INPUT raw=%s", key)
	for _, field := range []string{"native.members", "producer.facts"} {
		payload, err := json.Marshal(map[string]any{"field": field, "expected": json.RawMessage(pinned[field]), "observed": fields[field]})
		if err != nil {
			t.Fatal(err)
		}
		resultFile.Logf(t, "MANIFEST_FIELD %s", payload)
	}
}
