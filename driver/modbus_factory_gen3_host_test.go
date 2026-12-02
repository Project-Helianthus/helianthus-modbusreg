package driver

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/evse/reader"
	"github.com/Project-Helianthus/helianthus-modbusreg/tesla"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/life"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/operation"
)

func TestManagedChargerPublishesQualifiedCurrentOnHost(t *testing.T) {
	state := t.TempDir()
	first := testManagedChargerHost(t, state, false)
	second := testManagedChargerHost(t, state, false)
	if !slices.Equal(first, second) {
		t.Fatalf("allocated Gen3 resources changed across restart: %v vs %v", first, second)
	}
}

func TestManagedChargerRegistersTheQualifiedSetting(t *testing.T) {
	testManagedChargerHost(t, t.TempDir(), true)
}

func testManagedChargerHost(t *testing.T, state string, setting bool) []semreg.ResourceID {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	config := gen3CurrentTestConfig(t)
	if setting {
		var options factoryOptions
		if err := json.Unmarshal(config.Options, &options); err != nil {
			t.Fatal(err)
		}
		options.TeslaHSC.Charger.ProvisionalSetQualified = true
		var err error
		config.Options, err = json.Marshal(map[string]*gen3Options{"tesla_gen3_hsc": options.TeslaHSC})
		if err != nil {
			t.Fatal(err)
		}
	}
	factory := gen3ReplayFactory{Factory: new(Factory), started: make(chan gen3ReplayStart, 1), endpoints: make(chan *gen3CurrentReplay, 1)}
	host, err := runtime.OpenHost(ctx, life.Installation{
		Key: "installation.test", Bridge: "bridge.test", StateDir: state,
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
	waitChargerCurrent(t, ctx, charger)
	resources := managedChargerResources(t, ctx, start.session.SemanticInput(), charger)
	cut, err := start.session.SemanticInput().Capture(ctx, semdriver.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	if setting {
		if len(cut.SettingRoutes) != 1 || string(cut.SettingRoutes[0].Operation.ID) != "evse.operation.set_allocated_current" {
			t.Fatalf("managed setting route missing: %+v", cut.SettingRoutes)
		}
		replay := <-factory.endpoints
		result := invokeChargerSetting(t, ctx, start.session, cut, "8")
		if result.KernelOutcome != operation.OutcomeApplied {
			t.Fatalf("qualified 8 A current setting: %+v, execution %+v", result, result.CompoundExecution)
		}
		if replay.writes.Load() != 1 || replay.allocated.Load() != 8 {
			t.Fatalf("expected one matching 8 A write, got %d at %d A", replay.writes.Load(), replay.allocated.Load())
		}
		start.instance.FenceWithdrawal()
		cut, err = start.session.SemanticInput().Capture(ctx, semdriver.Filter{})
		if err != nil {
			t.Fatal(err)
		}
		before := replay.requests.Load()
		result = invokeChargerSetting(t, ctx, start.session, cut, "16")
		if result.Delivery != operation.DeliveryNotSent || replay.requests.Load() != before || replay.writes.Load() != 1 {
			t.Fatalf("fenced operation touched the endpoint: %+v", result)
		}

	} else if len(cut.SettingRoutes) != 0 {
		t.Fatalf("unqualified build exposed setting routes: %+v", cut.SettingRoutes)
	}
	return resources
}

func managedChargerResources(t *testing.T, ctx context.Context, source semdriver.SemanticInput, charger *reader.ChargerReader) []semreg.ResourceID {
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
					qualified := 0
					for _, link := range snapshot.IdentityLinks {
						if link.State == semreg.LinkQualified {
							qualified++
						}
					}
					if len(snapshot.Resources) != 3 || qualified != 1 {
						t.Fatalf("allocated current lacks a current qualified graph: resources=%d qualified links=%d", len(snapshot.Resources), qualified)
					}
					ids := make([]semreg.ResourceID, 0, len(snapshot.Resources))
					for _, node := range snapshot.Resources {
						ids = append(ids, node.ResourceID)
					}
					slices.Sort(ids)
					return ids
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
	started   chan gen3ReplayStart
	endpoints chan *gen3CurrentReplay
}

func (f gen3ReplayFactory) Construct(ctx context.Context, plan semdriver.InstancePlan) (semdriver.Instance, error) {
	instance, err := f.Factory.Construct(ctx, plan)
	if err != nil {
		return nil, err
	}
	charger := instance.(*gen3Instance)
	charger.open = func(cfg modbus.RTUProductionConfig) (tesla.Gen3ReadEndpoint, error) {
		endpoint, err := openChargerCurrentReplay(cfg)
		if err == nil {
			f.endpoints <- endpoint.(*gen3CurrentReplay)
		}
		return endpoint, err
	}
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

func invokeChargerSetting(t *testing.T, ctx context.Context, session semdriver.Session, cut semdriver.SemanticCut, amps string) semdriver.OperationResult {
	t.Helper()
	route := cut.SettingRoutes[0]
	for _, snapshot := range cut.Snapshots {
		for _, capability := range snapshot.Capabilities {
			if capability.InstanceID != route.Route.CapabilityInstance {
				continue
			}
			arg := semreg.TypedField{ID: route.For.Key.FactID, Value: semreg.Value{Kind: semreg.ValueQuantity, Quantity: &semreg.Quantity{Number: semreg.Decimal{Coefficient: amps}, Unit: "unit.ampere"}}}
			result, err := session.ScopedOperations().Invoke(ctx, semdriver.OperationRequest{
				AssetID: snapshot.AssetID, BindingID: route.Route.BindingID, CapabilityInstanceID: capability.InstanceID,
				Operation: route.Operation, Arguments: []semreg.TypedField{arg}, Preconditions: []operation.Precondition{},
				Timeout: 5 * time.Second, ExpectedSemanticRevision: snapshot.Revisions.Semantic, ExpectedCapabilityRevision: snapshot.Revisions.Capabilities,
				ExpectedCapabilityInstanceRevision: capability.Revision, ExpectedDriverGeneration: route.Route.DriverGeneration, ExpectedSourceEpochID: route.Route.SourceEpochID,
			})
			if err != nil {
				t.Fatal(err)
			}
			return result
		}
	}
	t.Fatal("qualified capability missing")
	return semdriver.OperationResult{}
}
