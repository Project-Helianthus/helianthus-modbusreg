package driver

import (
	"context"
	"encoding/json"
	"maps"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-modbusreg/driver/storage"
	"github.com/Project-Helianthus/helianthus-modbusreg/huawei"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/life"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func TestManagedHuaweiPVChildIdentityLoss(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	config := semdriver.Config{Instance: "logger", Enabled: true,
		Transport: json.RawMessage(`{"endpoint":"tcp://localhost:502","dial_timeout":1000000000}`),
		Options: json.RawMessage(`{"label":"logger","family":"huawei.smartlogger","units":[1,2],
		  "pv":{"system":"solar","freshness":{"policy_id":"test.solar","version":"1.0.0",
		  "fresh_for_ns":"60000000000","retain_for_ns":"120000000000","max_wall_uncertainty_ns":"0"}}}`)}
	factory := huaweiPVReplayFactory{Factory: new(Factory), publishers: make(chan huaweiPublishers, 1)}
	host, err := runtime.OpenHost(ctx, life.Installation{Key: "installation.test", Bridge: "bridge.test", StateDir: t.TempDir(),
		Instances: []life.InstanceConfig{{Driver: modbusKind, Instance: semdriver.InstanceKey(config.Instance), Enabled: true, Config: config}},
	}, runtime.HostOptions{RetainedObservationCapacity: 118}, factory)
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
	var owners huaweiPublishers
	select {
	case owners = <-factory.publishers:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	cycle := activeHuaweiObservationForUnit(t, 1)
	sibling := cycle.Children[0]
	victim := huaweiPVReceiptChild(t, activeHuaweiObservationForUnit(t, 2).Children[0], 1, false)
	run := func(outcome huawei.ProviderCycleOutcome, children ...huawei.ProviderChildObservation) semreg.Snapshot {
		t.Helper()
		cycle.Outcome, cycle.Children = outcome, children
		elapsed := time.Duration(cycle.Cycle) * time.Second
		receipt := storage.Receipt{Wall: time.Now(), Mono: elapsed, ClockEpoch: "clock:huawei:test", Evidence: []string{"test"}}
		cycle.Cycle++
		if _, err := publishHuaweiPV(ctx, owners.session, owners.pv, "huawei.smartlogger", cycle, receipt); err != nil {
			t.Fatal(err)
		}
		cut, err := owners.session.SemanticInput().Capture(ctx, semdriver.Filter{Assets: []semreg.AssetID{owners.stamp.AssetID}})
		if err != nil || len(cut.Snapshots) != 1 {
			t.Fatalf("capture: %v, %d snapshots", err, len(cut.Snapshots))
		}
		return cut.Snapshots[0]
	}
	siblingOnly := run(huawei.ProviderCycleComplete, sibling)
	initial := run(huawei.ProviderCycleComplete, sibling, victim)
	siblingLinks := huaweiPVReplayLinks(siblingOnly, nil)
	old := huaweiPVReplayLinks(initial, siblingLinks)
	if len(old) == 0 || len(siblingLinks) == 0 {
		t.Fatal("expected qualified bindings for both units")
	}
	siblingCount := huaweiPVReplayFactCount(initial, siblingLinks)
	victimCount := huaweiPVReplayFactCount(initial, old)
	if siblingCount == 0 || victimCount == 0 {
		t.Fatal("expected current facts for both units")
	}
	assertFacts := func(snapshot semreg.Snapshot, victimLinks map[semreg.NativeBindingID]semreg.IdentityLink, wantVictim int) {
		t.Helper()
		healthy := huaweiPVReplayFactCount(snapshot, siblingLinks)
		affected := huaweiPVReplayFactCount(snapshot, victimLinks)
		if healthy != siblingCount || affected != wantVictim {
			t.Fatalf("public facts: sibling=%d (want %d), affected=%d (want %d)", healthy, siblingCount, affected, wantVictim)
		}
	}
	stale := huaweiPVReceiptChild(t, victim, cycle.Cycle, true)
	assertFacts(run(huawei.ProviderCycleComplete, sibling, stale), old, victimCount)
	assertFacts(run(huawei.ProviderCycleIncomplete, sibling), old, victimCount)
	loss := huawei.ProviderChildObservation{UnitID: 2, Evidence: huawei.ProviderEvidenceWithheld, Reason: huawei.ProviderReasonIdentityMismatch}
	assertWithdrawn := func(snapshot semreg.Snapshot) {
		t.Helper()
		assertFacts(snapshot, old, 0)
		links := huaweiPVReplayLinks(snapshot, nil)
		for id, before := range old {
			if after := links[id]; after.State != semreg.LinkWithdrawn || after.Revision == before.Revision {
				t.Fatalf("binding %s did not advance to withdrawn: %+v", id, after)
			}
		}
		for id := range siblingLinks {
			if links[id].State != semreg.LinkQualified {
				t.Fatalf("sibling binding %s lost qualification", id)
			}
		}
		for _, record := range snapshot.Retained {
			if id := record.Candidate.BindingID; id != nil {
				if _, ok := old[*id]; ok {
					t.Fatalf("withdrawn binding %s retained a fact", *id)
				}
			}
		}
	}
	assertWithdrawn(run(huawei.ProviderCycleComplete, sibling, loss))
	for _, snapshot := range []semreg.Snapshot{
		run(huawei.ProviderCycleIncomplete),
		run(huawei.ProviderCycleIncomplete, sibling, victim),
		run(huawei.ProviderCycleComplete, sibling, stale),
	} {
		assertWithdrawn(snapshot)
		if len(snapshot.IdentityLinks) != len(initial.IdentityLinks) {
			t.Fatal("incomplete or stale input created replacement bindings")
		}
	}
	restored := run(huawei.ProviderCycleComplete, sibling, victim)
	assertWithdrawn(restored)
	existing := maps.Clone(siblingLinks)
	maps.Copy(existing, old)
	replacement := huaweiPVReplayLinks(restored, existing)
	if !maps.Equal(huaweiPVReplayResources(old), huaweiPVReplayResources(replacement)) {
		t.Fatalf("requalification resources: got %v, want %v", huaweiPVReplayResources(replacement), huaweiPVReplayResources(old))
	}
	for id, link := range replacement {
		if link.State != semreg.LinkQualified {
			t.Fatalf("replacement binding %s did not qualify", id)
		}
	}
	assertFacts(restored, replacement, victimCount)
}

func huaweiPVReplayFactCount(snapshot semreg.Snapshot, links map[semreg.NativeBindingID]semreg.IdentityLink) int {
	count := 0
	for _, fact := range snapshot.Facts {
		for _, candidate := range fact.Candidates {
			if candidate.BindingID != nil {
				if _, ok := links[*candidate.BindingID]; ok {
					count++
				}
			}
		}
	}
	return count
}

func huaweiPVReplayLinks(snapshot semreg.Snapshot, omit map[semreg.NativeBindingID]semreg.IdentityLink) map[semreg.NativeBindingID]semreg.IdentityLink {
	out := make(map[semreg.NativeBindingID]semreg.IdentityLink)
	for _, link := range snapshot.IdentityLinks {
		if _, ok := omit[link.BindingID]; !ok {
			out[link.BindingID] = link
		}
	}
	return out
}

func huaweiPVReplayResources(links map[semreg.NativeBindingID]semreg.IdentityLink) map[semreg.ResourceID]int {
	out := make(map[semreg.ResourceID]int)
	for _, link := range links {
		if link.Resource != nil {
			out[*link.Resource]++
		}
	}
	return out
}

type huaweiPVReplayFactory struct {
	*Factory
	publishers chan huaweiPublishers
}

func (f huaweiPVReplayFactory) Construct(ctx context.Context, plan semdriver.InstancePlan) (semdriver.Instance, error) {
	instance, err := f.Factory.Construct(ctx, plan)
	if err != nil {
		return nil, err
	}
	return huaweiPVReplayInstance{instance.(*huaweiInstance), f.publishers}, nil
}

type huaweiPVReplayInstance struct {
	*huaweiInstance
	publishers chan huaweiPublishers
}

func (i huaweiPVReplayInstance) Start(_ context.Context, session semdriver.Session) error {
	owners, err := i.makePublishers(session)
	if err == nil {
		owners.session.Session = newRetainedNativeSession(session)
		i.publishers <- owners
	}
	return err
}
