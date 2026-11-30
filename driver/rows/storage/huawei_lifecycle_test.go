package storage

import (
	"context"
	"crypto/sha256"
	"fmt"
	"reflect"
	"testing"
	"time"

	producer "github.com/Project-Helianthus/helianthus-modbusreg/driver/storage"
	"github.com/Project-Helianthus/helianthus-modbusreg/huawei"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/life"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

type huaweiGraphFactory struct {
	driver.Instance
}

func (huaweiGraphFactory) Descriptor() driver.Descriptor { return driver.Descriptor{} }

func (huaweiGraphFactory) Plan(c driver.Config) ([]driver.InstancePlan, error) {
	return []driver.InstancePlan{{Driver: "modbus", Instance: driver.InstanceKey(c.Instance)}}, nil
}

func (f huaweiGraphFactory) Construct(context.Context, driver.InstancePlan) (driver.Instance, error) {
	return f.Instance, nil
}

type huaweiGraphInstance struct {
	start func(context.Context, driver.Session) error
	err   error
}

func (i *huaweiGraphInstance) Start(ctx context.Context, s driver.Session) error {
	i.err = i.start(ctx, s)
	return nil
}

func (*huaweiGraphInstance) FenceWithdrawal() {}

func (*huaweiGraphInstance) Stop(context.Context) driver.CloseReport {
	return driver.CloseReport{Confirmed: true}
}

type huaweiGraphAllocator struct{}

func (huaweiGraphAllocator) Allocate(key driver.NodeKey) (semreg.ResourceID, error) {
	if err := key.Validate(); err != nil {
		return "", err
	}
	hash := sha256.Sum256(fmt.Appendf(nil, "%s|%s|%s", key.Kind, key.Anchor.Parent, key.Anchor.Slot))
	return semreg.ResourceID(fmt.Sprintf("resource:%x", hash[:12])), nil
}

func huaweiGraphChildren(t *testing.T) []producer.HuaweiChild {
	t.Helper()
	profiles, err := huawei.CatalogMonitoringProfiles()
	if err != nil {
		t.Fatal(err)
	}
	var children []producer.HuaweiChild
	for _, profile := range profiles {
		if profile.Card() != "LB-C00" {
			continue
		}
		values := map[uint16]uint16{37000: 2, 37003: 5120, 37046: 0, 37047: 3000, 38235: 3000, 38277: 3100}
		var groups []huawei.SUN2000GroupReading
		for _, step := range profile.Plan(1) {
			words := make([]uint16, step.Quantity)
			for n := range words {
				words[n] = values[step.Offset+uint16(n)]
			}
			groups = append(groups, huawei.SUN2000GroupReading{Offset: step.Offset, Quantity: step.Quantity, Outcome: huawei.SUN2000GroupAnswered, Words: words})
		}
		reading, err := profile.Decode(1, groups)
		if err != nil {
			t.Fatal(err)
		}
		children = append(children, producer.HuaweiChild{Unit: 1, Facts: reading.Facts(), BatteryAdmitted: true})
	}
	if len(children) != 1 {
		t.Fatalf("expected one decoded child, got %d", len(children))
	}

	return children
}

func TestHuaweiPackGraphSurvivesProducerRestart(t *testing.T) {
	children := huaweiGraphChildren(t)
	stateDir := t.TempDir()
	type edge struct {
		kind     semreg.DefinitionID
		from, to semreg.ResourceID
	}
	type topology struct {
		nodes map[semreg.ResourceID]semreg.DefinitionID
		edges map[edge]bool
	}
	ctx := context.Background()
	run := func() topology {
		t.Helper()
		g := topology{nodes: make(map[semreg.ResourceID]semreg.DefinitionID), edges: make(map[edge]bool)}
		inst := &huaweiGraphInstance{start: func(ctx context.Context, session driver.Session) error {
			p, err := producer.New(producer.Config{
				Installation: "installation.test", Driver: "modbus", Instance: "storage.one", Bridge: "bridge.test",
				System: "system", Huawei: []producer.HuaweiBattery{{Unit: 1, Battery: "battery"}},
				Freshness: candidate("storage.telemetry.synthetic.v1", "100", []byte{1}).FreshnessPolicy,
			}, huaweiGraphAllocator{}, session)
			if err != nil {
				return err
			}
			obs := producer.HuaweiObservation{Children: children, Receipt: producer.Receipt{
				ObservationID: "observation.fixture", Wall: time.Unix(1800000000, 1), ClockEpoch: "clock.fixture", Evidence: []string{"observation.fixture"},
			}}
			if err := p.PublishHuawei(ctx, obs); err != nil {
				return err
			}
			cut, err := session.SemanticInput().Capture(ctx, driver.Filter{})
			if err != nil {
				return err
			}
			for _, snap := range cut.Snapshots {
				for _, r := range snap.Resources {
					g.nodes[r.ResourceID] = r.Kind
				}
				for _, r := range snap.Relations {
					g.edges[edge{r.Definition.ID, r.From, r.To}] = true
				}
			}
			return nil
		}}
		cfg := life.InstanceConfig{Driver: "modbus", Instance: "storage.one", Enabled: true, Config: driver.Config{Instance: "storage.one", Enabled: true}}
		rt, err := runtime.OpenHost(ctx, life.Installation{Key: "installation.test", Bridge: "bridge.test", StateDir: stateDir, Instances: []life.InstanceConfig{cfg}},
			runtime.HostOptions{}, huaweiGraphFactory{Instance: inst})
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := rt.Close(ctx); err != nil {
				t.Error(err)
			}
		}()
		if err := rt.Start(ctx); err != nil {
			t.Fatal(err)
		}
		if err := rt.WaitInitial(ctx); err != nil {
			t.Fatal(err)
		}
		if inst.err != nil {
			t.Fatal(inst.err)
		}
		return g
	}
	before, after := run(), run()
	var packs, packLinks int
	for _, kind := range before.nodes {
		if kind == "resource.battery_pack" {
			packs++
		}
	}
	for link := range before.edges {
		if link.kind == "storage.relation.battery_pack" {
			packLinks++
		}
	}
	if packs != 4 || packLinks != 4 || !reflect.DeepEqual(before, after) {
		t.Fatalf("pack graph changed or was incomplete: %d packs, %d pack links\nbefore: %+v\nafter: %+v", packs, packLinks, before, after)
	}
	t.Logf("both lifecycles published %d resources and %d relations, including %d packs and %d pack links", len(before.nodes), len(before.edges), packs, packLinks)
}
