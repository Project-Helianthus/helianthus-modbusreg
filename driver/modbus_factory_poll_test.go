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

func TestManagedSunSpecRefreshesEveryPublishedObservation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	listener := mixedReplayListener(t)
	config := sunSpecTestConfig(mixedReplayTransport(t, listener))
	var options tcpOptions
	if err := json.Unmarshal(extendTestRetention(t, config.Options), &options); err != nil {
		t.Fatal(err)
	}
	options.Pacing = &tcpPacing{Cycle: time.Second, BackoffFloor: time.Second, BackoffCeiling: 30 * time.Second}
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
	host, err := runtime.OpenHost(ctx, life.Installation{Key: "installation.test", Bridge: "bridge.test", StateDir: t.TempDir(),
		Instances: []life.InstanceConfig{{Driver: modbusKind, Instance: semdriver.InstanceKey(config.Instance), Enabled: true, Config: config}},
	}, runtime.HostOptions{RetainedObservationCapacity: 118}, inspectedFactory{Factory: new(Factory), started: started})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = host.Close(context.Background()) }()
	if err := host.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := host.WaitInitial(ctx); err != nil {
		t.Fatal(err)
	}
	var start startObservation
	select {
	case start = <-started:
		if start.err != nil {
			t.Fatal(start.err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	stamp, err := start.session.Prepare(nil)
	if err != nil {
		t.Fatal(err)
	}
	first, err := start.session.SemanticInput().Capture(ctx, semdriver.Filter{Assets: []semreg.AssetID{stamp.AssetID}})
	if err != nil || len(first.Snapshots) != 1 {
		t.Fatalf("initial SunSpec cut: %v, %d snapshots", err, len(first.Snapshots))
	}
	before := count.Load()
	initial := observationRevisions(first.Snapshots[0])
	if len(initial) != 59 {
		t.Fatalf("initial observation set has %d candidates", len(initial))
	}
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			t.Fatalf("no refreshed SunSpec observations after %d requests (initial %d)", count.Load(), before)
		case <-tick.C:
			current, err := start.session.SemanticInput().Capture(ctx, semdriver.Filter{Assets: []semreg.AssetID{stamp.AssetID}})
			if err == nil && len(current.Snapshots) == 1 && observationsRefreshed(initial, current.Snapshots[0]) {
				if count.Load() <= before || len(current.Snapshots[0].Resources) != len(first.Snapshots[0].Resources) {
					t.Fatalf("refresh replaced resource identity or missed the wire: requests %d, resources %d", count.Load(), len(current.Snapshots[0].Resources))
				}
				return
			}
		}
	}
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
