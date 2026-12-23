package storage

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"testing"
	"time"

	producer "github.com/Project-Helianthus/helianthus-modbusreg/driver/storage"
	"github.com/Project-Helianthus/helianthus-modbusreg/growatt"
	"github.com/Project-Helianthus/helianthus-modbusreg/internal/manifestresult"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

type growattThroughputInput struct {
	Replies    map[uint16][]uint16 `json:"native_replies"`
	RawCounter uint16              `json:"raw_counter_word"`
	Sequence   int                 `json:"sequence"`
}

const growattThroughputAsset = "asset:growatt-bms-a"

func TestGrowattThroughputPriorComparison(t *testing.T) {
	raw, err := os.ReadFile("testdata/growatt_throughput_comparison.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases map[string]growattThroughputInput
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	requested := os.Getenv("MANIFEST_CASE")
	if _, ok := cases[requested]; requested != "" && !ok {
		t.Fatalf("unknown Growatt throughput comparison case %q", requested)
	}

	session := &growattThroughputSession{current: make(map[semreg.CandidateID]semreg.FactCandidate)}
	publisher, err := producer.New(producer.Config{
		Installation: "installation.test", Driver: "modbus", Instance: "storage.one", Bridge: "bridge.test",
		Battery: "battery-a", System: "system-a", First: true,
		Freshness: semreg.FreshnessPolicy{PolicyID: "policy:gateway-storage-native-receipt", Version: "1.0.0",
			FreshForNS: "60000000000", RetainForNS: "300000000000", MaxWallUncertaintyNS: "0"},
	}, growattThroughputAllocator{}, session)
	if err != nil {
		t.Fatal(err)
	}

	for i, caseID := range []string{"bb04-growatt-prior-throughput-1", "bb04-growatt-prior-throughput-2"} {
		input := cases[caseID]
		resultFile := manifestresult.New(t, caseID, manifestresult.Retained)
		passed := t.Run(caseID, func(t *testing.T) {
			if input.Sequence != i+1 {
				t.Fatalf("fixture sequence = %d, want %d", input.Sequence, i+1)
			}
			bus := &diagnosticBus{words: input.Replies}
			mono := time.Duration(input.Sequence) * time.Millisecond
			sample := string(rune('a' + input.Sequence))
			reader := producer.GrowattReader{
				Session: bus, Unit: 1,
				Revision: growatt.BMSRevisionTuple{Family: "1xSxxP ESS", FileRevision: "Rev2.01", HeaderVersion: "V2.0", CumulativeRevision: "2.02"},
				Receipt: func() producer.Receipt {
					return producer.Receipt{ObservationID: "observation-" + sample, Wall: time.Unix(1800000000, int64(mono)),
						Mono: mono, ClockEpoch: "system-monotonic-v1", Evidence: []string{"observation", sample}}
				},
			}
			if err := publisher.ObserveGrowatt(context.Background(), reader); err != nil {
				t.Fatal(err)
			}
			if len(session.batches) != input.Sequence {
				t.Fatalf("cycle %d committed %d total batches", input.Sequence, len(session.batches))
			}
			batch := session.batches[len(session.batches)-1]
			replies := make(map[uint16][]uint16)
			for _, read := range bus.reads {
				replies[read.Offset] = bus.words[read.Offset]
			}
			if len(bus.reads) != len(input.Replies) || len(replies) != len(input.Replies) || len(replies[0x0100]) <= 5 {
				t.Fatalf("unexpected read sequence: %+v", bus.reads)
			}
			observed := growattThroughputInput{Replies: replies, RawCounter: replies[0x0100][5], Sequence: len(session.batches)}
			if observed.RawCounter != input.RawCounter {
				t.Fatalf("counter word = %d, want %d", observed.RawCounter, input.RawCounter)
			}
			current := session.capacityCandidates(t)
			for fact, candidate := range current {
				if candidate.Revision != batch.Sequence {
					t.Fatalf("%s did not retain its identity and take the new revision: %s", fact, candidate.Revision)
				}
			}
			if requested == caseID {
				t.Logf("source=%s epoch=%s generation=%s unit=%d reads=%+v writes=0", batch.SourceID, batch.SourceEpochID, batch.DriverGeneration, reader.Unit, bus.reads)
				logGrowattPrior(t, caseID, observed, map[string]any{
					"producer.commit_count": len(session.batches), "producer.upserts": len(batch.FactUpserts),
					"producer.withdrawals": batch.FactWithdrawals, "producer.current": current,
				}, resultFile)
			}
		})
		if !passed || requested == caseID {
			return
		}
	}
}

type growattThroughputCandidate struct {
	ID       semreg.CandidateID `json:"candidate_id"`
	Key      semreg.FactKey     `json:"key"`
	Value    *semreg.Value      `json:"value"`
	Revision semreg.Uint64      `json:"revision"`
	Times    semreg.Times       `json:"times"`
	Quality  semreg.Quality     `json:"quality"`
}

type growattThroughputSession struct {
	driver.Session
	batches []semreg.PublicationBatch
	current map[semreg.CandidateID]semreg.FactCandidate
}

func (s *growattThroughputSession) capacityCandidates(t *testing.T) map[semreg.DefinitionID]growattThroughputCandidate {
	t.Helper()
	current := make(map[semreg.DefinitionID]growattThroughputCandidate)
	for _, candidate := range s.current {
		switch candidate.Key.FactID {
		case "storage.capacity.charge", "storage.capacity.remaining", "storage.capacity.full_charge":
			if _, present := current[candidate.Key.FactID]; present {
				t.Fatalf("multiple current candidates for %s", candidate.Key.FactID)
			}
			current[candidate.Key.FactID] = growattThroughputCandidate{
				ID: candidate.CandidateID, Key: candidate.Key, Value: candidate.Value,
				Revision: candidate.Revision, Times: candidate.Times, Quality: candidate.Quality,
			}
		}
	}
	if len(current) != 3 {
		t.Fatalf("missing current capacity candidates: %+v", current)
	}
	return current
}

func (s *growattThroughputSession) Publisher() driver.Publisher { return s }
func (*growattThroughputSession) SemanticInput() driver.SemanticInput {
	return growattEmptyCut{}
}

type growattEmptyCut struct{ driver.SemanticInput }

func (growattEmptyCut) Capture(context.Context, driver.Filter) (driver.SemanticCut, error) {
	return driver.SemanticCut{}, nil
}

func (s *growattThroughputSession) Prepare(mutate func(*semreg.PublicationBatch)) (semreg.PublicationBatch, error) {
	sequence := len(s.batches) + 1
	batch := semreg.PublicationBatch{
		Contract: semreg.ContractKernelV1, BatchID: semreg.BatchID(fmt.Sprintf("batch:growatt-bms-a:1:%d", sequence)),
		AssetID: growattThroughputAsset, SourceID: "growatt-bms-a", SourceEpochID: "source-epoch-1", DriverGeneration: "1",
		Sequence: semreg.Uint64(strconv.Itoa(sequence)), ExpectedSemanticRevision: semreg.Uint64(strconv.Itoa(sequence - 1)),
		ObservedAt:    semreg.TimePoint{UnixNanoseconds: "1800000000000000000", ClockID: "clock.utc", UncertaintyNS: "0"},
		SourceUpserts: []semreg.SourceDescriptor{}, SourceRetirements: []semreg.SourceEpochID{}, BindingUpserts: []semreg.NativeBinding{},
		IdentityLinkUpserts: []semreg.IdentityLink{}, FactUpserts: []semreg.FactCandidate{}, FactWithdrawals: []semreg.CandidateID{},
		ServiceUpserts: []semreg.ServiceInstance{}, ServiceWithdrawals: []semreg.ServiceInstanceID{},
		CapabilityUpserts: []semreg.CapabilityInstance{}, CapabilityWithdrawals: []semreg.CapabilityInstanceID{}, GenerationFences: []semreg.GenerationFence{},
	}
	if mutate != nil {
		mutate(&batch)
	}
	var err error
	batch.BatchDigest, err = batch.ComputedDigest()
	return batch, err
}

func (s *growattThroughputSession) Begin(context.Context) (driver.PublicationTransaction, error) {
	return &growattThroughputTransaction{session: s}, nil
}

type growattThroughputTransaction struct {
	driver.PublicationTransaction
	session *growattThroughputSession
	staged  *semreg.PublicationBatch
}

func (*growattThroughputTransaction) OperatorLinks([]semreg.NativeBinding) []semreg.IdentityLink {
	return nil
}

func (tx *growattThroughputTransaction) Stage(batch semreg.PublicationBatch) error {
	if err := batch.Validate(); err != nil {
		return err
	}
	tx.staged = &batch
	return nil
}

func (*growattThroughputTransaction) StageLink(claim driver.LinkClaim) error { return claim.Validate() }

func (tx *growattThroughputTransaction) Abort(context.Context) error {
	tx.staged = nil
	return nil
}

func (tx *growattThroughputTransaction) Commit(context.Context) error {
	if tx.staged == nil {
		return fmt.Errorf("no staged Growatt publication")
	}
	for _, id := range tx.staged.FactWithdrawals {
		delete(tx.session.current, id)
	}
	for _, candidate := range tx.staged.FactUpserts {
		tx.session.current[candidate.CandidateID] = candidate
	}
	tx.session.batches = append(tx.session.batches, *tx.staged)
	tx.staged = nil
	return nil
}

type growattThroughputAllocator struct{}

func (growattThroughputAllocator) Allocate(key driver.NodeKey) (semreg.ResourceID, error) {
	if err := key.Validate(); err != nil {
		return "", err
	}
	slot := sha256.Sum256([]byte("helianthus.gateway.storage.pack_slot/v1\x00" + growattThroughputAsset))
	if key.Kind == "resource.battery_pack" && key.Anchor.Slot == fmt.Sprintf("%x", slot[:16]) && key.Anchor.Parent == "" {
		return growattThroughputAsset, nil
	}
	return (huaweiGraphAllocator{}).Allocate(key)
}
