package driver

import (
	"context"
	"encoding/json"
	"net"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/life"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/graph"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/operation"
)

const managedHostTestTimeout = 4 * time.Minute

// managedStepContext bounds one check or invocation of a managed-host test on
// its own, so that the steps before it cannot use up its time.
func managedStepContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), managedHostTestTimeout)
	t.Cleanup(cancel)
	return ctx
}

// Give managed startup extra time on slow race runners while respecting the
// time remaining in the replay's context.
func managedHostOptions(ctx context.Context, retained int) runtime.HostOptions {
	deadline, _ := ctx.Deadline()
	return runtime.HostOptions{
		StartupBudget:               min(3*time.Minute, time.Until(deadline)),
		RetainedObservationCapacity: retained,
	}
}

type inspectedFactory struct {
	*Factory
	started   chan startObservation
	committed chan<- struct{}
}

func (f inspectedFactory) Construct(ctx context.Context, plan semdriver.InstancePlan) (semdriver.Instance, error) {
	instance, err := f.Factory.Construct(ctx, plan)
	if err != nil {
		return nil, err
	}
	return inspectedInstance{Instance: instance, started: f.started, committed: f.committed}, nil
}

type inspectedInstance struct {
	semdriver.Instance
	started   chan startObservation
	committed chan<- struct{}
}

func (i inspectedInstance) Start(ctx context.Context, session semdriver.Session) error {
	if i.committed != nil {
		session = sunSpecCommitSession{ResourceIdentitySession: session.(semdriver.ResourceIdentitySession), committed: i.committed}
	}
	err := i.Instance.Start(ctx, session)
	i.started <- startObservation{session: session, instance: i.Instance, err: err}
	return err
}

type startObservation struct {
	session  semdriver.Session
	instance semdriver.Instance
	err      error
}

func TestManagedSunSpecPublishesOnReopenedHost(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	transport, err := json.Marshal(tcpOperand{Endpoint: "tcp://" + listener.Addr().String(), DialTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	state := t.TempDir()
	first := runSunSpecOnHost(t, listener, transport, state)
	second := runSunSpecOnHost(t, listener, transport, state)
	if !reflect.DeepEqual(first, second) {
		t.Fatalf("reopened host allocated a different resource graph: %v vs %v", first, second)
	}
}

func runSunSpecOnHost(t *testing.T, listener net.Listener, transport json.RawMessage, state string) map[semreg.ResourceID]semreg.DefinitionID {
	t.Helper()
	startup, cancelStartup := context.WithTimeout(context.Background(), managedHostTestTimeout)
	defer cancelStartup()
	image := sunSpecStorageTestImage(t)
	go func() {
		peer, err := listener.Accept()
		if err != nil {
			return
		}
		defer func() { _ = peer.Close() }()
		var requests atomic.Int32
		serveSunSpecRegisters(peer, image, &requests)
	}()
	config := sunSpecTestConfig(transport)
	config.Options = extendTestRetention(t, config.Options)
	started := make(chan startObservation, 1)
	host, err := runtime.OpenHost(startup, life.Installation{
		Key: "installation.test", Bridge: "bridge.test", StateDir: state,
		Instances: []life.InstanceConfig{{Driver: modbusKind, Instance: semdriver.InstanceKey(config.Instance), Enabled: true, Config: config}},
	}, managedHostOptions(startup, 124), inspectedFactory{Factory: new(Factory), started: started})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := host.Close(context.Background()); err != nil {
			t.Error(err)
		}
	}()
	if err := host.Start(startup); err != nil {
		t.Fatal(err)
	}
	if err := host.WaitInitial(startup); err != nil {
		t.Fatal(err)
	}
	var observed startObservation
	select {
	case observed = <-started:
		if observed.err != nil {
			t.Fatalf("managed factory start: %v", observed.err)
		}
	default:
		t.Fatal("managed factory did not start")
	}
	status, err := host.Snapshot(life.Ref{Driver: modbusKind, Instance: semdriver.InstanceKey(config.Instance)})
	if err != nil || status.ObservedState != life.ObservedRunning {
		t.Fatalf("managed factory state %s: %+v (%v)", status.ObservedState, status.Reason, err)
	}
	cancelStartup()
	assertManagedHostObservations(t, managedStepContext(t), observed.session)
	assertManagedSunSpecPVSetting(t, managedStepContext(t), observed.session)
	for _, op := range []semreg.DefinitionID{"storage.operation.set_charge_limit", "storage.operation.set_discharge_limit"} {
		assertManagedWattSetting(t, managedStepContext(t), observed.session, op)
	}
	return readSunSpecHostResources(t, managedStepContext(t), host)
}

func extendTestRetention(t *testing.T, data json.RawMessage) json.RawMessage {
	t.Helper()
	var options tcpOptions
	if err := json.Unmarshal(data, &options); err != nil {
		t.Fatal(err)
	}
	for _, policy := range []*semreg.FreshnessPolicy{&options.PV.Freshness, &options.Meter.Freshness, &options.Storage.Freshness} {
		policy.FreshForNS = "60000000000"
		policy.RetainForNS = "120000000000"
	}
	encoded, err := json.Marshal(options)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func assertManagedHostObservations(t *testing.T, ctx context.Context, session semdriver.Session) {
	t.Helper()
	cut, err := session.SemanticInput().Capture(ctx, semdriver.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	var snapshot *semreg.Snapshot
	for index := range cut.Snapshots {
		for _, source := range cut.Snapshots[index].Sources {
			if source.ProtocolID == "modbus.sunspec" && source.State == semreg.SourceCurrent {
				snapshot = &cut.Snapshots[index]
			}
		}
	}
	if snapshot == nil {
		t.Fatal("managed host cut omitted the current SunSpec endpoint")
	}
	facts := 0
	for _, envelope := range snapshot.Facts {
		facts += len(envelope.Candidates)
	}
	if facts != 59 {
		t.Fatalf("published %d current observations, want 59", facts)
	}
}

func readSunSpecHostResources(t *testing.T, ctx context.Context, host *runtime.Runtime) map[semreg.ResourceID]semreg.DefinitionID {
	t.Helper()
	cut, err := host.Cut(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := cut.Close(); err != nil {
			t.Error(err)
		}
	}()
	result, err := cut.ListResources(ctx, graph.ListRequest{PageSize: 100})
	if err != nil {
		t.Fatal(err)
	}
	kinds := make(map[semreg.ResourceID]semreg.DefinitionID)
	for _, resource := range result.Page.Resources {
		kinds[resource.ResourceID] = resource.Kind
	}
	for _, want := range []semreg.DefinitionID{"resource.storage_interface", "resource.inverter", "resource.meter", "resource.phase", "resource.line_pair"} {
		found := false
		for _, kind := range kinds {
			found = found || kind == want
		}
		if !found {
			t.Fatalf("managed host resource graph omitted %s", want)
		}
	}
	gridLink := false
	for _, link := range cut.Links {
		gridLink = gridLink || link.Key.Type.ID == "infrastructure.relation.site_grid_connection"
	}
	if !gridLink {
		t.Fatal("managed host cut omitted the configured site-grid claim")
	}
	return kinds
}

func assertManagedSunSpecPVSetting(t *testing.T, ctx context.Context, session semdriver.Session) {
	t.Helper()
	stamp, err := session.Prepare(nil)
	if err != nil {
		t.Fatal(err)
	}
	cut, err := session.SemanticInput().Capture(ctx, semdriver.Filter{Assets: []semreg.AssetID{stamp.AssetID}})
	if err != nil {
		t.Fatal(err)
	}
	for _, route := range cut.SettingRoutes {
		if route.Operation.ID != "pv.operation.set_active_power_limit" {
			continue
		}
		for _, snapshot := range cut.Snapshots {
			for _, capability := range snapshot.Capabilities {
				if capability.InstanceID != route.Route.CapabilityInstance {
					continue
				}
				result := invokeManagedWattSetting(t, ctx, session, route, snapshot, capability, semreg.Decimal{Coefficient: "4", Exponent10: 3})
				if result.KernelOutcome != operation.OutcomeApplied {
					t.Fatalf("managed SunSpec request for 4000 W under 8000 W WMax: %+v, steps %+v", result, result.CompoundExecution)
				}
				return
			}
		}
	}
	t.Fatal("no managed SunSpec PV route")
}
