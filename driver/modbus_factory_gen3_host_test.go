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
	first := testManagedChargerHost(t, state, nil)
	second := testManagedChargerHost(t, state, nil)
	if !slices.Equal(first, second) {
		t.Fatalf("allocated Gen3 resources changed across restart: %v vs %v", first, second)
	}
}

func TestManagedChargerRegistersTheQualifiedSetting(t *testing.T) {
	testManagedChargerHost(t, t.TempDir(), func(ctx context.Context, host *runtime.Runtime, factory gen3ReplayFactory, current chargerReplayState) {
		prior := chargerSettingRequest(t, current.cut, "8")
		checkChargerSetting(t, ctx, current.start, current.endpoint, current.cut)

		ref := life.Ref{Driver: modbusKind, Instance: "evse-east"}
		status, err := host.Snapshot(ref)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := host.SetDesired(ctx, ref, life.MethodRestart, status.DesiredRevision); err != nil {
			t.Fatal(err)
		}
		next := awaitChargerReplay(t, ctx, factory)
		if len(next.cut.SettingRoutes) != 1 {
			t.Fatalf("restart did not register the fresh setting route: %+v", next.cut.SettingRoutes)
		}
		before := next.endpoint.requests.Load()
		if route := next.cut.SettingRoutes[0].Route; route.BindingID == prior.BindingID || route.SourceEpochID == prior.ExpectedSourceEpochID {
			t.Fatalf("restart prior binding %s generation %s epoch %s, current route %+v", prior.BindingID, prior.ExpectedDriverGeneration, prior.ExpectedSourceEpochID, route)
		}
		result, err := next.start.session.ScopedOperations().Invoke(ctx, prior)
		if err != nil {
			t.Fatal(err)
		}
		if result.Delivery != operation.DeliveryNotSent || next.endpoint.requests.Load() != before || next.endpoint.writes.Load() != 0 {
			t.Fatalf("old generation reached the restarted endpoint: %+v", result)
		}
		checkChargerSetting(t, ctx, next.start, next.endpoint, next.cut)
	})
}

type checkChargerRoute func(context.Context, *runtime.Runtime, gen3ReplayFactory, chargerReplayState)

type chargerReplayState struct {
	start     gen3ReplayStart
	endpoint  *gen3CurrentReplay
	cut       semdriver.SemanticCut
	resources []semreg.ResourceID
}

func testManagedChargerHost(t *testing.T, state string, setting checkChargerRoute) []semreg.ResourceID {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	config := gen3CurrentTestConfig(t)
	if setting != nil {
		config = enableCurrentSettingForReplay(t, config)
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
	replay := awaitChargerReplay(t, ctx, factory)
	if setting != nil {
		if len(replay.cut.SettingRoutes) != 1 || string(replay.cut.SettingRoutes[0].Operation.ID) != "evse.operation.set_allocated_current" {
			t.Fatalf("managed setting route missing: %+v", replay.cut.SettingRoutes)
		}
		setting(ctx, host, factory, replay)
	} else if len(replay.cut.SettingRoutes) != 0 {
		t.Fatalf("unqualified build exposed setting routes: %+v", replay.cut.SettingRoutes)
	}
	return replay.resources
}

func enableCurrentSettingForReplay(t *testing.T, config semdriver.Config) semdriver.Config {
	t.Helper()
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
	return config
}

func awaitChargerReplay(t *testing.T, ctx context.Context, factory gen3ReplayFactory) chargerReplayState {
	t.Helper()
	var start gen3ReplayStart
	var endpoint *gen3CurrentReplay
	select {
	case start = <-factory.started:
	case <-ctx.Done():
		t.Fatal("Gen3 factory did not start")
	}
	if start.err != nil {
		t.Fatal(start.err)
	}
	select {
	case endpoint = <-factory.endpoints:
	case <-ctx.Done():
		t.Fatal("Gen3 factory did not open the replay")
	}
	charger := start.instance.reader.Load()
	waitChargerCurrent(t, ctx, charger)
	resources := managedChargerResources(t, ctx, start.session.SemanticInput(), charger)
	cut, err := start.session.SemanticInput().Capture(ctx, semdriver.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	return chargerReplayState{start: start, endpoint: endpoint, cut: cut, resources: resources}
}

func checkChargerSetting(t *testing.T, ctx context.Context, start gen3ReplayStart, replay *gen3CurrentReplay, cut semdriver.SemanticCut) {
	t.Helper()
	result := invokeChargerSetting(t, ctx, start.session, cut, "8")
	if result.KernelOutcome != operation.OutcomeApplied {
		t.Fatalf("qualified 8 A current setting: %+v, execution %+v", result, result.CompoundExecution)
	}
	if replay.writes.Load() != 1 || replay.allocated.Load() != 8 {
		t.Fatalf("expected one matching 8 A write, got %d at %d A", replay.writes.Load(), replay.allocated.Load())
	}
	start.instance.FenceWithdrawal()
	cut, err := start.session.SemanticInput().Capture(ctx, semdriver.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	before := replay.requests.Load()
	result = invokeChargerSetting(t, ctx, start.session, cut, "16")
	if result.Delivery != operation.DeliveryNotSent || replay.requests.Load() != before || replay.writes.Load() != 1 {
		t.Fatalf("fenced operation touched the endpoint: %+v", result)
	}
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
	result, err := session.ScopedOperations().Invoke(ctx, chargerSettingRequest(t, cut, amps))
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func chargerSettingRequest(t *testing.T, cut semdriver.SemanticCut, amps string) semdriver.OperationRequest {
	t.Helper()
	route := cut.SettingRoutes[0]
	for _, snapshot := range cut.Snapshots {
		for _, capability := range snapshot.Capabilities {
			if capability.InstanceID != route.Route.CapabilityInstance {
				continue
			}
			arg := semreg.TypedField{ID: route.For.Key.FactID, Value: semreg.Value{Kind: semreg.ValueQuantity, Quantity: &semreg.Quantity{Number: semreg.Decimal{Coefficient: amps}, Unit: "unit.ampere"}}}
			return semdriver.OperationRequest{
				AssetID: snapshot.AssetID, BindingID: route.Route.BindingID, CapabilityInstanceID: capability.InstanceID,
				Operation: route.Operation, Arguments: []semreg.TypedField{arg}, Preconditions: []operation.Precondition{},
				Timeout: 5 * time.Second, ExpectedSemanticRevision: snapshot.Revisions.Semantic, ExpectedCapabilityRevision: snapshot.Revisions.Capabilities,
				ExpectedCapabilityInstanceRevision: capability.Revision, ExpectedDriverGeneration: route.Route.DriverGeneration, ExpectedSourceEpochID: route.Route.SourceEpochID,
			}
		}
	}
	t.Fatal("qualified capability missing")
	return semdriver.OperationRequest{}
}
