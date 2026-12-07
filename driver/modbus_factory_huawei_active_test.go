package driver

import (
	"context"
	"encoding/json"
	"net"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-modbusreg/huawei"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/life"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/operation"
)

func TestManagedHuaweiPowerSettingsReachTheIdentifiedNativeOwners(t *testing.T) {
	testManagedHuaweiPowerSettings(t, false)
}

func TestManagedHuaweiRegistersPowerSettingsAfterLateQualification(t *testing.T) {
	testManagedHuaweiPowerSettings(t, true)
}

func testManagedHuaweiPowerSettings(t *testing.T, late bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), managedHostTestTimeout)
	defer cancel()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	transport, err := json.Marshal(tcpOperand{Endpoint: "tcp://" + listener.Addr().String(), DialTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	config := semdriver.Config{Instance: "logger-east", Enabled: true, Transport: transport, Options: json.RawMessage(`{
  "label":"logger-east","family":"huawei.smartlogger","units":[1],
  "pv":{"system":"solar-east","freshness":{"policy_id":"test.solar","version":"1.0.0","fresh_for_ns":"60000000000","retain_for_ns":"120000000000","max_wall_uncertainty_ns":"0"}}
 }`)}
	fixture := activeHuaweiFixture{Factory: new(Factory), cycle: activeHuaweiObservation(t), started: make(chan activeHuaweiStart, 1)}
	qualified, settling := make(chan struct{}), make(chan struct{})
	if late {
		var options tcpOptions
		if err := json.Unmarshal(config.Options, &options); err != nil {
			t.Fatal(err)
		}
		options.Units = []uint8{1, 2}
		options.Pacing = &tcpPacing{Cycle: time.Second, BackoffFloor: time.Second, BackoffCeiling: 30 * time.Second}
		config.Options, err = json.Marshal(options)
		if err != nil {
			t.Fatal(err)
		}
		fixture.provider = &lateHuaweiProvider{activeHuaweiProvider: activeHuaweiProvider{cycle: fixture.cycle}, qualified: qualified, settling: settling, second: activeHuaweiObservationForUnit(t, 2).Children[0]}
	}
	served := make(chan error, 1)
	go func() {
		peer, err := listener.Accept()
		if err != nil {
			served <- err
			return
		}
		defer func() { _ = peer.Close() }()
		script := []huaweiExchange{dongleWords(1, 40126, 0, 5000), dongleWords(1, 47416, 0, 5000)}
		if late {
			script = append(script, dongleWords(2, 40126, 0, 5000), dongleWords(2, 47416, 0, 5000))
		}
		script = append(script, huaweiPowerSettingExchanges(1)...)
		if late {
			script = append(script, huaweiPowerSettingExchanges(2)...)
		}
		served <- serveHuaweiExchanges(peer, script)
	}()
	host, err := runtime.OpenHost(ctx, life.Installation{Key: "installation.test", Bridge: "bridge.test", StateDir: t.TempDir(),
		Instances: []life.InstanceConfig{{Driver: modbusKind, Instance: "logger-east", Enabled: true, Config: config}},
	}, managedHostOptions(ctx, 0), fixture)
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
	select {
	case start := <-fixture.started:
		if start.err != nil {
			t.Fatal(start.err)
		}
		if late {
			initial, err := start.session.SemanticInput().Capture(managedStepContext(t), semdriver.Filter{})
			if err != nil || len(initial.SettingRoutes) != 0 {
				t.Fatalf("unqualified startup routes=%v error=%v", initial.SettingRoutes, err)
			}
			close(qualified)
			qualification := managedStepContext(t)
			select {
			case <-settling:
			case <-qualification.Done():
				t.Fatal(qualification.Err())
			}
		}
		assertManagedHuaweiPowerUnit(t, start.session, "1")
		if late {
			assertManagedHuaweiPowerUnit(t, start.session, "2")
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	wire := managedStepContext(t)
	select {
	case err := <-served:
		if err != nil {
			t.Fatal(err)
		}
	case <-wire.Done():
		t.Fatal(wire.Err())
	}
}

func huaweiPowerSettingExchanges(unit byte) []huaweiExchange {
	return []huaweiExchange{
		{unit, []byte{16, 0x9c, 0xbe, 0, 2, 4, 0, 0, 0x11, 0x94}, []byte{16, 0x9c, 0xbe, 0, 2}},
		dongleWords(unit, 40126, 0, 4500),
		{unit, []byte{16, 0xb9, 0x37, 0, 1, 2, 0, 6}, []byte{16, 0xb9, 0x37, 0, 1}},
		{unit, []byte{16, 0xb9, 0x38, 0, 2, 4, 0, 0, 0x11, 0x94}, []byte{16, 0xb9, 0x38, 0, 2}},
		dongleWords(unit, 47415, 6),
		dongleWords(unit, 47416, 0, 4500),
	}
}

func assertManagedHuaweiPowerUnit(t *testing.T, session semdriver.Session, label string) {
	t.Helper()
	assertManagedWattSettingForRoute(t, managedStepContext(t), session, "pv.operation.set_active_power_limit", "huawei.controls.active_power_limit."+label)
	assertManagedWattSettingForRoute(t, managedStepContext(t), session, "pv.operation.set_export_limit", "huawei.controls.export_limit."+label)
}

func assertManagedWattSetting(t *testing.T, ctx context.Context, session semdriver.Session, op semreg.DefinitionID) {
	t.Helper()
	assertManagedWattSettingForRoute(t, ctx, session, op, "")
}

func assertManagedWattSettingForRoute(t *testing.T, ctx context.Context, session semdriver.Session, op semreg.DefinitionID, path string) {
	t.Helper()
	stamp, err := session.Prepare(nil)
	if err != nil {
		t.Fatal(err)
	}
	cut, err := session.SemanticInput().Capture(ctx, semdriver.Filter{Assets: []semreg.AssetID{stamp.AssetID}})
	if err != nil {
		t.Fatal(err)
	}
	var route semdriver.SettingRoute
	for _, candidate := range cut.SettingRoutes {
		if candidate.Operation.ID == op && (path == "" || candidate.Owner.PathKey == path) {
			route = candidate
			break
		}
	}
	if route.Operation.ID != op {
		t.Fatalf("managed route %s missing from %+v", op, cut.SettingRoutes)
	}
	for _, snapshot := range cut.Snapshots {
		for _, capability := range snapshot.Capabilities {
			if capability.InstanceID != route.Route.CapabilityInstance {
				continue
			}
			tooLarge := invokeManagedWattSetting(t, ctx, session, route, snapshot, capability, semreg.Decimal{Coefficient: "5", Exponent10: 9})
			if tooLarge.Delivery != operation.DeliveryNotSent {
				t.Fatalf("unrepresentable watt request reached transport: %+v", tooLarge)
			}
			setting := managedStepContext(t)
			result := invokeManagedWattSetting(t, setting, session, route, snapshot, capability, semreg.Decimal{Coefficient: "45", Exponent10: 2})
			if result.KernelOutcome != operation.OutcomeApplied {
				t.Fatalf("managed %s at 4500 W on %s: %+v, steps %+v (test context: %v)", op, snapshot.AssetID, result, result.CompoundExecution, setting.Err())
			}
			return
		}
	}
	t.Fatal("qualified native inverter setting missing")
}

func invokeManagedWattSetting(t *testing.T, ctx context.Context, session semdriver.Session, route semdriver.SettingRoute, snapshot semreg.Snapshot, capability semreg.CapabilityInstance, number semreg.Decimal) semdriver.OperationResult {
	t.Helper()
	arg := semreg.TypedField{ID: route.For.Key.FactID, Value: semreg.Value{Kind: semreg.ValueQuantity, Quantity: &semreg.Quantity{Number: number, Unit: "unit.watt"}}}
	result, err := session.ScopedOperations().Invoke(ctx, semdriver.OperationRequest{
		AssetID: snapshot.AssetID, BindingID: route.Route.BindingID, CapabilityInstanceID: capability.InstanceID,
		Operation: route.Operation, Arguments: []semreg.TypedField{arg}, Preconditions: []operation.Precondition{}, Timeout: time.Minute,
		ExpectedSemanticRevision: snapshot.Revisions.Semantic, ExpectedCapabilityRevision: snapshot.Revisions.Capabilities, ExpectedCapabilityInstanceRevision: capability.Revision,
		ExpectedDriverGeneration: route.Route.DriverGeneration, ExpectedSourceEpochID: route.Route.SourceEpochID,
	})
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func activeHuaweiObservation(t *testing.T) huawei.ProviderCycle {
	t.Helper()
	return activeHuaweiObservationForUnit(t, 1)
}

func activeHuaweiObservationForUnit(t *testing.T, unit byte) huawei.ProviderCycle {
	t.Helper()
	id := uint16(471)
	catalog := huawei.DecideHuaweiSUN2000CatalogSelection(huawei.SUN2000CatalogInput{
		Scope: huawei.SUN2000ScopeInverterMap, ModelText: "SUN2000-50KTL-M3", ModelIdentifier: &id, SoftwareText: "V200R023C00SPC100",
	})
	card, ok := catalog.Row()
	if !ok || card.Card != "MC" {
		t.Fatalf("fixture card: %+v", catalog)
	}
	for _, profile := range huawei.SUN2000MonitoringProfiles() {
		if profile.ID() != huawei.SUN2000M3MonitoringProfileID {
			continue
		}
		groups := []huawei.SUN2000GroupReading{}
		for _, step := range profile.Plan(unit) {
			groups = append(groups, huawei.SUN2000GroupReading{Offset: step.Offset, Quantity: step.Quantity, Words: make([]uint16, step.Quantity), Outcome: huawei.SUN2000GroupAnswered, Cycle: 1})
		}
		reading, err := profile.Decode(unit, groups)
		if err != nil {
			t.Fatal(err)
		}
		return huawei.ProviderCycle{ProviderID: huawei.SmartLoggerReadOnlyProviderID, Path: huawei.ProviderPathSmartLogger, Cycle: 1, Generation: 1, Outcome: huawei.ProviderCycleComplete,
			Gateway:  huawei.ProviderGatewayIdentity{State: huawei.ProviderGatewayIdentified, Generation: 1},
			Children: []huawei.ProviderChildObservation{{UnitID: unit, ProfileID: profile.ID(), Family: profile.Family(), Evidence: huawei.ProviderEvidenceCurrent, IdentifiedGeneration: 1, Catalog: &catalog, Reading: reading}},
		}
	}
	t.Fatal("missing M3 profile")
	return huawei.ProviderCycle{}
}

type activeHuaweiFixture struct {
	*Factory
	cycle    huawei.ProviderCycle
	provider huaweiReadProvider
	started  chan activeHuaweiStart
}

func (f activeHuaweiFixture) Construct(ctx context.Context, plan semdriver.InstancePlan) (semdriver.Instance, error) {
	instance, err := f.Factory.Construct(ctx, plan)
	if err != nil {
		return nil, err
	}
	owner := instance.(*huaweiInstance)
	owner.provider = activeHuaweiProvider{cycle: f.cycle}
	if f.provider != nil {
		owner.provider = f.provider
	}
	return activeHuaweiObserver{Instance: instance, started: f.started}, nil
}

type activeHuaweiObserver struct {
	semdriver.Instance
	started chan activeHuaweiStart
}
type activeHuaweiStart struct {
	session semdriver.Session
	err     error
}

func (m activeHuaweiObserver) Start(ctx context.Context, session semdriver.Session) error {
	err := m.Instance.Start(ctx, session)
	m.started <- activeHuaweiStart{session: session, err: err}
	return err
}

type activeHuaweiProvider struct{ cycle huawei.ProviderCycle }

func (activeHuaweiProvider) Start(huawei.ProviderSession) error { return nil }
func (activeHuaweiProvider) Close() error                       { return nil }
func (p activeHuaweiProvider) Refresh(context.Context) (huawei.ProviderCycle, error) {
	out := p.cycle
	out.StartedAt = time.Now()
	out.CompletedAt = out.StartedAt
	return out, nil
}

type lateHuaweiProvider struct {
	activeHuaweiProvider
	qualified <-chan struct{}
	settling  chan<- struct{}
	second    huawei.ProviderChildObservation
	cycles    uint64
}

func (p *lateHuaweiProvider) Refresh(ctx context.Context) (huawei.ProviderCycle, error) {
	out, err := p.activeHuaweiProvider.Refresh(ctx)
	p.cycles++
	out.Cycle = p.cycles
	if p.cycles == 1 {
		out.Children = nil
		return out, err
	}
	if p.cycles == 4 {
		close(p.settling)
		<-ctx.Done()
		return huawei.ProviderCycle{}, ctx.Err()
	}
	select {
	case <-p.qualified:
		if p.cycles >= 3 {
			out.Children = append(append([]huawei.ProviderChildObservation(nil), out.Children...), p.second)
		}
		return out, err
	case <-ctx.Done():
		return huawei.ProviderCycle{}, ctx.Err()
	}
}
