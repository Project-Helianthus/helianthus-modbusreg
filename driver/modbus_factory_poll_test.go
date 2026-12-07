package driver

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/life"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func TestManagedSunSpecRefreshesEveryPublishedObservationAfterSetting(t *testing.T) {
	startup, cancelStartup := context.WithTimeout(context.Background(), managedHostTestTimeout)
	defer cancelStartup()
	listener := mixedReplayListener(t)
	config := sunSpecTestConfig(mixedReplayTransport(t, listener))
	var options tcpOptions
	if err := json.Unmarshal(extendTestRetention(t, config.Options), &options); err != nil {
		t.Fatal(err)
	}
	// The setting runs with no periodic acquisition in flight: an acquisition
	// that publishes between the test's cut and the setting's admission makes
	// the cut's revisions stale, and one that publishes between the setting's
	// confirming read and its readback supersedes the readback. The test starts
	// the periodic acquisition itself, with the cycle below, once the setting
	// has been verified.
	const refreshCycle = 40 * time.Second
	options.Pacing = &tcpPacing{Cycle: time.Hour, BackoffFloor: time.Second, BackoffCeiling: 30 * time.Second}
	var err error
	config.Options, err = json.Marshal(options)
	if err != nil {
		t.Fatal(err)
	}
	image := sunSpecStorageTestImage(t)
	var count atomic.Int32
	go func() {
		peer, err := listener.Accept()
		if err != nil {
			return
		}
		defer func() { _ = peer.Close() }()
		serveSunSpecRegisters(peer, image, &count)
	}()
	started := make(chan startObservation, 1)
	committed := make(chan struct{}, 1)
	host, err := runtime.OpenHost(startup, life.Installation{Key: "installation.test", Bridge: "bridge.test", StateDir: t.TempDir(),
		Instances: []life.InstanceConfig{{Driver: modbusKind, Instance: semdriver.InstanceKey(config.Instance), Enabled: true, Config: config}},
	}, managedHostOptions(startup, 118), inspectedFactory{Factory: new(Factory), started: started, committed: committed})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = host.Close(context.Background()) }()
	if err := host.Start(startup); err != nil {
		t.Fatal(err)
	}
	if err := host.WaitInitial(startup); err != nil {
		t.Fatal(err)
	}
	var start startObservation
	select {
	case start = <-started:
		if start.err != nil {
			t.Fatal(start.err)
		}
	case <-startup.Done():
		t.Fatal(startup.Err())
	}
	cancelStartup()
	sun, ok := start.instance.(*sunSpecInstance)
	if !ok {
		t.Fatalf("started instance is %T, want *sunSpecInstance", start.instance)
	}
	// Bound the initial cut and the verified setting independently of startup.
	ctx, cancel := context.WithTimeout(context.Background(), managedHostTestTimeout)
	defer cancel()
	stamp, err := start.session.Prepare(nil)
	if err != nil {
		t.Fatal(err)
	}
	filter := semdriver.Filter{Assets: []semreg.AssetID{stamp.AssetID}}
	first, err := start.session.SemanticInput().Capture(ctx, filter)
	if err != nil || len(first.Snapshots) != 1 {
		t.Fatalf("initial SunSpec cut: %v, %d snapshots", err, len(first.Snapshots))
	}
	before := count.Load()
	initial := observationRevisions(first.Snapshots[0])
	if len(initial) != 59 {
		t.Fatalf("initial observation set has %d candidates", len(initial))
	}
	assertManagedWattSetting(t, ctx, start.session, "storage.operation.set_charge_limit")
	written, err := start.session.SemanticInput().Capture(ctx, filter)
	if err != nil || len(written.Snapshots) != 1 {
		t.Fatalf("SunSpec cut after setting: %v, %d snapshots", err, len(written.Snapshots))
	}
	charge := storageChargeLimitObservation(t, first.Snapshots[0])
	readback := storageChargeLimitObservation(t, written.Snapshots[0])
	if readback.CandidateID != charge.CandidateID || readback.Revision == charge.Revision {
		t.Fatalf("storage setting replaced the observation: initial %s/%s, readback %s/%s", charge.CandidateID, charge.Revision, readback.CandidateID, readback.Revision)
	}
	cancel()
	// Allow periodic acquisitions and their owner commits after the verified readback.
	refresh, cancelRefresh := context.WithTimeout(context.Background(), managedHostTestTimeout)
	defer cancelRefresh()
	sun.mu.Lock()
	if err := sun.poll.stop(refresh); err != nil {
		sun.mu.Unlock()
		t.Fatal(err)
	}
	sun.poll = startTCPPoll(refreshCycle, time.Now(), &sun.fenced, nil, sun.refresh)
	sun.mu.Unlock()
	for {
		select {
		case <-refresh.Done():
			t.Fatalf("no refreshed SunSpec observations after %d requests (initial %d): %v", count.Load(), before, refresh.Err())
		case <-committed:
			current, err := start.session.SemanticInput().Capture(refresh, filter)
			if err == nil && len(current.Snapshots) == 1 && observationsRefreshed(initial, current.Snapshots[0]) {
				if count.Load() <= before || len(current.Snapshots[0].Resources) != len(first.Snapshots[0].Resources) {
					t.Fatalf("refresh replaced resource identity or missed the wire: requests %d, resources %d", count.Load(), len(current.Snapshots[0].Resources))
				}
				if candidate := storageChargeLimitObservation(t, current.Snapshots[0]); candidate.Revision == readback.Revision {
					continue
				}
				return
			}
		}
	}
}

type sunSpecCommitSession struct {
	semdriver.ResourceIdentitySession
	committed chan<- struct{}
}

func (s sunSpecCommitSession) Publisher() semdriver.Publisher {
	return sunSpecCommitPublisher{Publisher: s.ResourceIdentitySession.Publisher(), committed: s.committed}
}

type sunSpecCommitPublisher struct {
	semdriver.Publisher
	committed chan<- struct{}
}

func (p sunSpecCommitPublisher) Begin(ctx context.Context) (semdriver.PublicationTransaction, error) {
	tx, err := p.Publisher.Begin(ctx)
	if err != nil {
		return nil, err
	}
	return sunSpecCommitTransaction{PublicationTransaction: tx, committed: p.committed}, nil
}

type sunSpecCommitTransaction struct {
	semdriver.PublicationTransaction
	committed chan<- struct{}
}

func (t sunSpecCommitTransaction) Commit(ctx context.Context) error {
	if err := t.PublicationTransaction.Commit(ctx); err != nil {
		return err
	}
	// A pending notification covers any additional commits before the next capture.
	select {
	case t.committed <- struct{}{}:
	default:
	}
	return nil
}

func storageChargeLimitObservation(t *testing.T, snapshot semreg.Snapshot) semreg.FactCandidate {
	t.Helper()
	for _, fact := range snapshot.Facts {
		if fact.Key.FactID != "storage.limit.charge_power" {
			continue
		}
		if len(fact.Candidates) != 1 {
			t.Fatalf("storage charge limit has %d candidates, want one", len(fact.Candidates))
		}
		return fact.Candidates[0]
	}
	t.Fatal("storage charge limit is absent")
	return semreg.FactCandidate{}
}

func observationRevisions(snapshot semreg.Snapshot) map[semreg.CandidateID]semreg.Uint64 {
	revisions := make(map[semreg.CandidateID]semreg.Uint64)
	for _, fact := range snapshot.Facts {
		for _, candidate := range fact.Candidates {
			revisions[candidate.CandidateID] = candidate.Revision
		}
	}
	return revisions
}

func observationsRefreshed(initial map[semreg.CandidateID]semreg.Uint64, snapshot semreg.Snapshot) bool {
	current := observationRevisions(snapshot)
	if len(initial) != len(current) {
		return false
	}
	for id, revision := range initial {
		if current[id] == "" || current[id] == revision {
			return false
		}
	}
	return true
}
