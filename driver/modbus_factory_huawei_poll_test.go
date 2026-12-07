package driver

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-modbusreg/huawei"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/life"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func TestManagedHuaweiRefreshesQualifiedObservations(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), managedHostTestTimeout)
	defer cancel()
	listener := mixedReplayListener(t)
	config := semdriver.Config{Instance: "logger-east", Enabled: true, Transport: mixedReplayTransport(t, listener), Options: json.RawMessage(`{
  "label":"logger-east","family":"huawei.smartlogger","units":[1],
  "pacing":{"cycle":1000000000,"backoff_floor":1000000000,"backoff_ceiling":30000000000},
  "pv":{"system":"solar-east","freshness":{"policy_id":"test.solar","version":"1.0.0","fresh_for_ns":"60000000000","retain_for_ns":"120000000000","max_wall_uncertainty_ns":"0"}}
 }`)}
	served := make(chan error, 1)
	go func() {
		peer, err := listener.Accept()
		if err != nil {
			served <- err
			return
		}
		defer func() { _ = peer.Close() }()
		served <- serveHuaweiExchanges(peer, []huaweiExchange{dongleWords(1, 40126, 0, 5000), dongleWords(1, 47416, 0, 5000)})
	}()
	factory := activeHuaweiFixture{
		Factory: new(Factory), started: make(chan activeHuaweiStart, 1),
		provider: &refreshingHuaweiProvider{cycle: activeHuaweiObservation(t)},
	}
	host, err := runtime.OpenHost(ctx, life.Installation{Key: "installation.test", Bridge: "bridge.test", StateDir: t.TempDir(),
		Instances: []life.InstanceConfig{{Driver: modbusKind, Instance: "logger-east", Enabled: true, Config: config}},
	}, managedHostOptions(ctx, 118), factory)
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
	var start activeHuaweiStart
	select {
	case start = <-factory.started:
		if start.err != nil {
			t.Fatal(start.err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err := <-served; err != nil {
		t.Fatal(err)
	}
	stamp, err := start.session.Prepare(nil)
	if err != nil {
		t.Fatal(err)
	}
	filter := semdriver.Filter{Assets: []semreg.AssetID{stamp.AssetID}}
	first, err := start.session.SemanticInput().Capture(managedStepContext(t), filter)
	if err != nil || len(first.Snapshots) != 1 || len(first.SettingRoutes) != 2 {
		t.Fatalf("initial Huawei cut: %v, %d snapshots and %d routes", err, len(first.Snapshots), len(first.SettingRoutes))
	}
	initial := observationRevisions(first.Snapshots[0])
	if len(initial) == 0 {
		t.Fatal("the initial Huawei cycle published no facts")
	}
	refresh := managedStepContext(t)
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-refresh.Done():
			t.Fatal("no refreshed Huawei observations")
		case <-tick.C:
			current, err := start.session.SemanticInput().Capture(refresh, filter)
			if err == nil && len(current.Snapshots) == 1 && observationsRefreshed(initial, current.Snapshots[0]) {
				if len(current.SettingRoutes) != len(first.SettingRoutes) {
					t.Fatalf("refresh changed the originally registered route count: %d", len(current.SettingRoutes))
				}
				return
			}
		}
	}
}

type refreshingHuaweiProvider struct {
	cycle huawei.ProviderCycle
}

func (*refreshingHuaweiProvider) Start(huawei.ProviderSession) error { return nil }
func (*refreshingHuaweiProvider) Close() error                       { return nil }

func (p *refreshingHuaweiProvider) Refresh(ctx context.Context) (huawei.ProviderCycle, error) {
	out := p.cycle
	out.StartedAt = time.Now()
	out.CompletedAt = out.StartedAt
	p.cycle.Cycle++
	return out, ctx.Err()
}

func TestHuaweiSettingIdentityTracksCurrentRoutedChild(t *testing.T) {
	initial := activeHuaweiObservation(t)
	if !currentHuaweiSettingIdentity(initial, &initial, 1) {
		t.Fatal("admitted child was refused while evidence is current")
	}
	requalified := initial
	requalified.Children = append([]huawei.ProviderChildObservation(nil), initial.Children...)
	requalified.Generation++
	requalified.Gateway.Generation = requalified.Generation
	requalified.Children[0].IdentifiedGeneration = requalified.Generation
	if !currentHuaweiSettingIdentity(initial, &requalified, 1) {
		t.Fatal("the same routed identity was refused after native requalification")
	}
	for _, tc := range []struct {
		name   string
		mutate func(*huawei.ProviderCycle)
	}{
		{name: "lost gateway identity", mutate: func(c *huawei.ProviderCycle) { c.Gateway.State = huawei.ProviderGatewayInsufficient }},
		{name: "new transport generation", mutate: func(c *huawei.ProviderCycle) { c.Generation++; c.Gateway.Generation = c.Generation }},
		{name: "replaced child profile", mutate: func(c *huawei.ProviderCycle) { c.Children[0].ProfileID = "another-profile" }},
		{name: "disappeared child", mutate: func(c *huawei.ProviderCycle) { c.Children = nil }},
		{name: "withheld child identity", mutate: func(c *huawei.ProviderCycle) { c.Children[0].Evidence = huawei.ProviderEvidenceWithheld }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			current := initial
			current.Children = append([]huawei.ProviderChildObservation(nil), initial.Children...)
			tc.mutate(&current)
			if currentHuaweiSettingIdentity(initial, &current, 1) {
				t.Fatal("old setting owner retained authority over the changed route")
			}
		})
	}
}
