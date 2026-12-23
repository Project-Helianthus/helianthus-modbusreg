package limits

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-modbusreg/driver/storage"
	"github.com/Project-Helianthus/helianthus-modbusreg/sunspec"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/life"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/operation"
)

const interleaveControlHeader = storageModel + 67

type interleaveStorageInstance struct {
	*SunSpecStorage
	store      *storage.Publisher
	startErr   error
	completion driver.Completion
}

func (i *interleaveStorageInstance) Start(ctx context.Context, session driver.Session) (err error) {
	defer func() { i.startErr = err }()
	identity := session.(driver.ResourceIdentitySession).ResourceIdentity()
	stamp, err := session.Prepare(nil)
	if err != nil {
		return err
	}
	session = interleaveStorageSession{Session: session, completion: &i.completion, source: semreg.SourceDescriptor{
		SourceID: stamp.SourceID, SourceEpochID: stamp.SourceEpochID, StartedAt: stamp.ObservedAt,
		ProtocolID: "modbus.sunspec", ProfileID: "sunspec.endpoint", ProfileVersion: "1", State: semreg.SourceCurrent, Revision: "1",
		RegistryEvidence: Evidence(semreg.ContractKernelV1, "registry.sunspec.models", string(sunspec.ModelsRevisionV1)),
	}}
	i.store, err = storage.New(storage.Config{
		Installation: "installation.sunspec-storage", Driver: limitsKind, Instance: "limits.storage", Bridge: "bridge.test",
		Battery: "battery-a", SunSpec: []storage.SunSpecStorage{{Position: 1, Pack: "pack-a"}},
		Freshness: semreg.FreshnessPolicy{PolicyID: "policy:sunspec-storage", Version: "1.0.0", FreshForNS: "3600000000000", RetainForNS: "7200000000000", MaxWallUncertaintyNS: "0"},
	}, identity, session)
	if err != nil {
		return err
	}
	battery := storageBattery()
	if err := i.poll(ctx, battery, interleaveReceipt(time.Second)); err != nil {
		return err
	}
	interfaces := i.store.SunSpecInterfaces()
	if len(interfaces) != 1 {
		return fmt.Errorf("published %d SunSpec interfaces, want one", len(interfaces))
	}
	battery.Interface, battery.Binding, battery.Service = interfaces[0].Resource, interfaces[0].Binding, interfaces[0].Service
	i.cfg.Batteries = []Battery{battery}
	return i.SunSpecStorage.Start(ctx, session)
}

type interleaveStorageSession struct {
	driver.Session
	source     semreg.SourceDescriptor
	completion *driver.Completion
}

func (s interleaveStorageSession) RegisterExecutor(route driver.SettingRoute, executor driver.Executor) (func(), error) {
	return s.Session.RegisterExecutor(route, interleaveStorageExecutor{executor, s.completion})
}

type interleaveStorageExecutor struct {
	driver.Executor
	completion *driver.Completion
}

func (e interleaveStorageExecutor) Execute(ctx context.Context, dispatch driver.Dispatch) (driver.Completion, error) {
	done, err := e.Executor.Execute(ctx, dispatch)
	*e.completion = done
	return done, err
}

// Acquisition and setting share the endpoint's source descriptor.
func (s interleaveStorageSession) Prepare(mutate func(*semreg.PublicationBatch)) (semreg.PublicationBatch, error) {
	if mutate == nil {
		return s.Session.Prepare(nil)
	}
	return s.Session.Prepare(func(batch *semreg.PublicationBatch) {
		mutate(batch)
		if len(batch.SourceUpserts) == 1 {
			batch.SourceUpserts[0] = s.source
		}
	})
}

func (i *interleaveStorageInstance) poll(ctx context.Context, battery Battery, receipt storage.Receipt) error {
	snapshot, err := i.readChain(ctx, battery)
	if err != nil {
		return err
	}
	decisions, err := sunspec.EvaluateCapabilities(snapshot)
	if err != nil {
		return err
	}
	receipt.ObservationID = receipt.Mono.String()
	receipt.Evidence = []string{receipt.ObservationID}
	return i.store.PublishSunSpec(ctx, storage.SunSpecObservation{Decisions: decisions, Receipt: receipt})
}

func interleaveReceipt(tick time.Duration) storage.Receipt {
	return storage.Receipt{Wall: time.Date(2030, 1, 2, 3, 4, 0, 0, time.UTC).Add(tick), Mono: tick, ClockEpoch: "clock:sunspec:synthetic"}
}

type interleaveStorageFactory struct {
	storageFactory
	instance *interleaveStorageInstance
}

func (f interleaveStorageFactory) Construct(context.Context, driver.InstancePlan) (driver.Instance, error) {
	return f.instance, nil
}

func startInterleaveStorage(t *testing.T, instance *interleaveStorageInstance, clock *limitClock) {
	t.Helper()
	ctx := context.Background()
	cfg := life.InstanceConfig{Driver: limitsKind, Instance: "limits.storage", Enabled: true, Config: driver.Config{Instance: "limits.storage", Enabled: true}}
	host, err := runtime.OpenHost(ctx, life.Installation{Key: "installation.sunspec-storage", Bridge: "bridge.test", StateDir: t.TempDir(), Clock: clock, Instances: []life.InstanceConfig{cfg}}, runtime.HostOptions{}, interleaveStorageFactory{instance: instance})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = host.Close(ctx) })
	if err := host.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := host.WaitInitial(ctx); err != nil {
		t.Fatal(err)
	}
	if instance.startErr != nil {
		t.Fatal(instance.startErr)
	}
}

func invokeInterleaveSetting(t *testing.T, family *SunSpecStorage) driver.OperationResult {
	t.Helper()
	ctx := context.Background()
	own := ownerForOperation(t, family, opChargeLimit)
	cut, err := family.session.SemanticInput().Capture(ctx, driver.Filter{Assets: []semreg.AssetID{own.asset}})
	if err != nil {
		t.Fatal(err)
	}
	snapshot, ok := snapshotWithBinding(cut, own.route.Route.BindingID)
	if !ok {
		t.Fatal("storage binding missing from the admission cut")
	}
	for _, capability := range snapshot.Capabilities {
		if capability.InstanceID != own.route.Route.CapabilityInstance {
			continue
		}
		result, err := family.session.ScopedOperations().Invoke(ctx, driver.OperationRequest{
			AssetID: snapshot.AssetID, BindingID: own.route.Route.BindingID, CapabilityInstanceID: capability.InstanceID,
			Operation: own.route.Operation, Arguments: []semreg.TypedField{{ID: argChargeLimit, Value: wattsValue(semreg.Decimal{Coefficient: "8", Exponent10: 3})}},
			Preconditions: []operation.Precondition{}, Timeout: 5 * time.Second,
			ExpectedSemanticRevision: snapshot.Revisions.Semantic, ExpectedCapabilityRevision: snapshot.Revisions.Capabilities,
			ExpectedCapabilityInstanceRevision: capability.Revision, ExpectedDriverGeneration: own.route.Route.DriverGeneration,
			ExpectedSourceEpochID: own.route.Route.SourceEpochID,
		})
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	t.Fatal("charge limit capability missing from the admission cut")
	return driver.OperationResult{}
}

func TestSunSpecSettingUsesLaterPeriodicReadback(t *testing.T) {
	t.Parallel()
	requested := semreg.Decimal{Coefficient: "8", Exponent10: 3}
	differentPoll := semreg.Decimal{Coefficient: "4", Exponent10: 3}
	differentRead := semreg.Decimal{Coefficient: "0"}
	for _, tc := range []struct {
		name, mode string
		pollRate   uint16
		pollMode   uint16
		pollWatts  semreg.Decimal
		readback   semreg.Decimal
		status     driver.OperationStatus
		outcome    operation.Outcome
		relation   operation.ReadbackRelation
		atDispatch bool
	}{
		{"own-match/poll-match", "", 1000, 0, requested, requested, "readback_confirmed", operation.OutcomeApplied, operation.ReadbackConfirms, false},
		{"own-differs/poll-match", "conflict", 1000, 0, requested, differentRead, "readback_confirmed", operation.OutcomeApplied, operation.ReadbackConfirms, false},
		{"own-match/poll-differs", "", 500, 0, differentPoll, requested, "failed", operation.OutcomeConflict, operation.ReadbackContradicts, false},
		{"own-differs/poll-differs", "conflict", 500, 0, differentPoll, differentRead, "failed", operation.OutcomeConflict, operation.ReadbackContradicts, false},
		{"own-mode-clear/poll-mode-clear", "conflict-mode", 1000, storageUnrelated | storageDisBit, requested, differentRead, "readback_confirmed", operation.OutcomeApplied, operation.ReadbackConfirms, false},
		{"own-match/poll-mode-clear", "", 1000, storageUnrelated | storageDisBit, requested, requested, "readback_confirmed", operation.OutcomeApplied, operation.ReadbackConfirms, false},
		{"own-mode-clear/poll-mode-set", "conflict-mode", 1000, storageUnrelated | storageChargeBit, requested, differentRead, "readback_confirmed", operation.OutcomeApplied, operation.ReadbackConfirms, false},
		{"own-match/poll-match-at-dispatch", "", 1000, 0, requested, requested, "protocol_ack", operation.OutcomeAcknowledgedUnverified, "", true},
		{"own-match/poll-differs-at-dispatch", "", 500, 0, differentPoll, requested, "protocol_ack", operation.OutcomeAcknowledgedUnverified, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			const end = interleaveControlHeader + 26
			const rate = interleaveControlHeader + 13
			const mode = interleaveControlHeader + 5
			cells := make([]uint16, 42000)
			cells[storageSunS], cells[storageSunS+1] = 0x5375, 0x6e53
			cells[storageModel], cells[storageModel+1] = 1, 65
			for offset, value := range map[int]string{4: "Synthetic maker", 20: "Storage family", 44: "1.0", 52: "sanitized"} {
				for index, b := range []byte(value) {
					cells[storageSunS+offset+index/2] |= uint16(b) << (8 * (1 - uint(index%2)))
				}
			}
			putStorageControls(cells, interleaveControlHeader, 8000, storageUnrelated, 111, 222)
			cells[end], cells[end+1] = 0xffff, 0
			bank := &storageBank{units: map[uint8][]uint16{1: cells}, mode: tc.mode}
			instance := &interleaveStorageInstance{SunSpecStorage: NewSunSpecStorage(StorageConfig{Access: bank})}
			clock := &limitClock{now: interleaveReceipt(time.Second).Wall}
			var interleaved map[semreg.CandidateID]semreg.FactCandidate
			var publicationErr error
			var ownEvidence semreg.EvidenceRef
			var pollCandidate semreg.FactCandidate
			instance.cfg.PublishReadback = func(ctx context.Context, iface semreg.ResourceID, element semreg.DefinitionID, value semreg.Value, _ time.Time, ev semreg.EvidenceRef) (driver.SemanticCut, semreg.CandidateID, error) {
				if element != argChargeLimit || value.Quantity == nil || !sameDecimal(value.Quantity.Number, tc.readback) {
					publicationErr = fmt.Errorf("setting readback for %s: %+v, want %v watts", element, value.Quantity, tc.readback)
					return driver.SemanticCut{}, "", publicationErr
				}
				ownEvidence = ev
				// The next acquisition reads and commits after the setting's read
				// and before its readback publication.
				bank.mu.Lock()
				cells[rate] = tc.pollRate
				if tc.pollMode != 0 {
					cells[mode] = tc.pollMode
				}
				bank.mu.Unlock()
				clock.mu.Lock()
				clock.now = interleaveReceipt(3 * time.Second).Wall
				clock.mu.Unlock()
				pollReceipt := interleaveReceipt(3 * time.Second)
				if tc.atDispatch {
					// The publisher can order its receipts by its own clock. Across
					// clock epochs this wall time cannot prove post-dispatch receipt.
					pollReceipt.Wall = interleaveReceipt(time.Second).Wall
				}
				if publicationErr = instance.poll(ctx, storageBattery(), pollReceipt); publicationErr != nil {
					return driver.SemanticCut{}, "", publicationErr
				}
				interleaved, publicationErr = interleaveObservations(ctx, instance.session)
				if publicationErr != nil {
					return driver.SemanticCut{}, "", publicationErr
				}
				pollCandidate = interleaveLimitCandidate(interleaved, iface)
				cut, id, err := instance.store.PublishSunSpecReadback(ctx, iface, element, value, interleaveReceipt(2*time.Second), ev)
				publicationErr = err
				return cut, id, err
			}
			startInterleaveStorage(t, instance, clock)
			initial, err := interleaveObservations(context.Background(), instance.session)
			if err != nil {
				t.Fatal(err)
			}
			result := invokeInterleaveSetting(t, instance.SunSpecStorage)
			requireRateThenMode(t, bank.written(), rate, mode, 1000)
			if publicationErr != nil {
				t.Fatal(publicationErr)
			}
			checkInterleaveObservations(t, initial, interleaved, "3000000000")
			checkPeriodicLimitEvidence(t, pollCandidate, ownEvidence)
			if got := storageObserved(t, instance.SunSpecStorage, argChargeLimit); !sameDecimal(got, tc.pollWatts) {
				t.Errorf("current charge limit is %v, want the periodic observation %v", got, tc.pollWatts)
			}
			t.Logf("delivered=%s acknowledgement=%s status=%s outcome=%s relation=%s", result.Delivery, result.Acknowledgement, result.Status, result.KernelOutcome, result.ReadbackRelation)
			// A finite Invoke returning applied or conflict requires Kernel.Record
			// to accept the completion. Check the submitted candidate as well.
			if result.Delivery != operation.DeliverySent || result.Acknowledgement != operation.AckAccepted ||
				result.Status != tc.status || result.KernelOutcome != tc.outcome || result.ReadbackRelation != tc.relation {
				t.Errorf("want status=%s outcome=%s relation=%s", tc.status, tc.outcome, tc.relation)
			} else if tc.relation != "" {
				checkInterleaveReadback(t, instance.completion, tc.relation, pollCandidate, ownEvidence)
			} else {
				checkUnverifiedInterleave(t, instance.completion, ownEvidence)
			}
			clock.mu.Lock()
			clock.now = interleaveReceipt(4 * time.Second).Wall
			clock.mu.Unlock()
			if err := instance.poll(context.Background(), storageBattery(), interleaveReceipt(4*time.Second)); err != nil {
				t.Fatal(err)
			}
			following, err := interleaveObservations(context.Background(), instance.session)
			if err != nil {
				t.Fatal(err)
			}
			checkInterleaveObservations(t, interleaved, following, "4000000000")
		})
	}
}

func checkPeriodicLimitEvidence(t *testing.T, poll semreg.FactCandidate, own semreg.EvidenceRef) {
	t.Helper()
	want := []semreg.DefinitionID{"evidence.native", "native.sunspec.storage.observation"}
	var kinds []semreg.DefinitionID
	for _, ref := range poll.Evidence {
		kinds = append(kinds, ref.Kind)
	}
	if !slices.Equal(kinds, want) || !slices.Equal(poll.Origin.Evidence, poll.Evidence) || slices.Contains(poll.Evidence, own) {
		t.Errorf("periodic candidate evidence kinds = %v, want %v on the candidate and its origin", kinds, want)
	}
}

func checkUnverifiedInterleave(t *testing.T, done driver.Completion, own semreg.EvidenceRef) {
	t.Helper()
	if done.Readback != nil || done.ReadbackSnapshot != nil {
		t.Error("unverified completion submitted a readback")
	}
	if !slices.Contains(done.OutcomeEvidence, own) {
		t.Error("outcome is missing the setting's own read evidence")
	}
	if done.CompoundExecution == nil || len(done.CompoundExecution.Steps) != 2 {
		t.Fatalf("want two compound steps, got %+v", done.CompoundExecution)
	}
	for _, step := range done.CompoundExecution.Steps {
		if step.ReadbackRelation != "" {
			t.Errorf("unverified step %s has relation %s", step.Point, step.ReadbackRelation)
		}
	}
}

func interleaveLimitCandidate(observations map[semreg.CandidateID]semreg.FactCandidate, iface semreg.ResourceID) semreg.FactCandidate {
	key := storageFactKey(argChargeLimit, string(iface))
	for _, candidate := range observations {
		if sameKey(candidate.Key, key) {
			return candidate
		}
	}
	return semreg.FactCandidate{}
}

func checkInterleaveReadback(t *testing.T, done driver.Completion, relation operation.ReadbackRelation, poll semreg.FactCandidate, own semreg.EvidenceRef) {
	t.Helper()
	got := done.Readback
	if poll.CandidateID == "" || got == nil || got.CandidateID != poll.CandidateID || got.CandidateRevision != poll.Revision || got.Relation != relation {
		t.Fatalf("readback = %+v, want %s revision %s with relation %s", got, poll.CandidateID, poll.Revision, relation)
	}
	if !slices.Equal(got.Evidence, poll.Evidence) || slices.Contains(got.Evidence, own) {
		t.Error("readback must carry the periodic candidate's evidence")
	}
	if !slices.Contains(done.OutcomeEvidence, own) {
		t.Error("outcome is missing the setting's own read evidence")
	}
	t.Logf("kernel accepted relation=%s for periodic candidate revision=%s", got.Relation, got.CandidateRevision)
}

func interleaveObservations(ctx context.Context, session driver.Session) (map[semreg.CandidateID]semreg.FactCandidate, error) {
	cut, err := session.SemanticInput().Capture(ctx, driver.Filter{})
	if err != nil {
		return nil, err
	}
	observed := map[semreg.CandidateID]semreg.FactCandidate{}
	for _, snap := range cut.Snapshots {
		for _, fact := range snap.Facts {
			for _, candidate := range fact.Candidates {
				observed[candidate.CandidateID] = candidate
			}
		}
	}
	return observed, nil
}

func checkInterleaveObservations(t *testing.T, prior, next map[semreg.CandidateID]semreg.FactCandidate, received semreg.Uint64) {
	t.Helper()
	if len(prior) < 2 || len(next) != len(prior) {
		t.Fatalf("periodic observation count %d -> %d", len(prior), len(next))
	}
	for id, before := range prior {
		after, ok := next[id]
		if !ok || after.Revision == before.Revision || after.Times.ReceiptMonotonic.Nanoseconds != received {
			t.Errorf("observation %s revision %s -> %s with receipt %s, want %s", id, before.Revision, after.Revision, after.Times.ReceiptMonotonic.Nanoseconds, received)
		}
	}
}
