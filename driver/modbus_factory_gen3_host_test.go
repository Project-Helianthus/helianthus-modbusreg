package driver

import (
	"context"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-modbusreg/driver/evse/reader"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/life"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func TestManagedChargerPublishesQualifiedCurrentOnHost(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	config := gen3CurrentTestConfig(t)
	factory := gen3ReplayFactory{Factory: new(Factory), started: make(chan gen3ReplayStart, 1)}
	host, err := runtime.OpenHost(ctx, life.Installation{
		Key: "installation.test", Bridge: "bridge.test", StateDir: t.TempDir(),
		Instances: []life.InstanceConfig{{Driver: modbusKind, Instance: semdriver.InstanceKey(config.Instance), Enabled: true, Config: config}},
	}, runtime.HostOptions{}, factory)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := host.Close(context.Background()); err != nil {
			t.Error(err)
		}
	}()
	if err := host.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := host.WaitInitial(ctx); err != nil {
		t.Fatal(err)
	}
	var start gen3ReplayStart
	select {
	case start = <-factory.started:
	case <-ctx.Done():
		t.Fatal("Gen3 factory did not construct")
	}
	if start.err != nil {
		t.Fatal(start.err)
	}
	charger := start.instance.reader.Load()
	waitGen3Current(t, ctx, charger)
	assertGen3HostFacts(t, ctx, start.session.SemanticInput(), charger)
}

func assertGen3HostFacts(t *testing.T, ctx context.Context, source semdriver.SemanticInput, charger *reader.ChargerReader) {
	t.Helper()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		cut, err := source.Capture(ctx, semdriver.Filter{})
		if err != nil {
			t.Fatal(err)
		}
		for _, snapshot := range cut.Snapshots {
			for _, fact := range snapshot.Facts {
				if fact.Key.FactID == semreg.DefinitionID(reader.ElementAllocatedCurrent) {
					if len(snapshot.Resources) != 3 || len(snapshot.IdentityLinks) != 1 || snapshot.IdentityLinks[0].State != semreg.LinkQualified {
						t.Fatalf("the allocated-current fact lacks a qualified configured graph: resources=%d links=%+v", len(snapshot.Resources), snapshot.IdentityLinks)
					}
					return
				}
			}
		}
		select {
		case <-ctx.Done():
			t.Fatalf("semantic observations were not admitted: %v", charger.PublicationError())
		case <-ticker.C:
		}
	}
}

type gen3ReplayFactory struct {
	*Factory
	started chan gen3ReplayStart
}

func (f gen3ReplayFactory) Construct(ctx context.Context, plan semdriver.InstancePlan) (semdriver.Instance, error) {
	instance, err := f.Factory.Construct(ctx, plan)
	if err != nil {
		return nil, err
	}
	charger := instance.(*gen3Instance)
	charger.open = openGen3CurrentReplay
	return gen3ReplayInstance{gen3Instance: charger, started: f.started}, nil
}

type gen3ReplayInstance struct {
	*gen3Instance
	started chan gen3ReplayStart
}
type gen3ReplayStart struct {
	instance *gen3Instance
	session  semdriver.Session
	err      error
}

func (i gen3ReplayInstance) Start(ctx context.Context, session semdriver.Session) error {
	err := i.gen3Instance.Start(ctx, session)
	i.started <- gen3ReplayStart{instance: i.gen3Instance, session: session, err: err}
	return err
}
