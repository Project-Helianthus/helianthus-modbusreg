package driver

import (
	"context"
	"encoding/json"
	"net"
	"reflect"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-modbusreg/sunspec"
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
	host, session := startSunSpecHost(t, listener, transport, state, sunSpecStorageTestImage(t))
	defer func() {
		if err := host.Close(context.Background()); err != nil {
			t.Error(err)
		}
	}()
	assertManagedHostObservations(t, managedStepContext(t), session)
	assertManagedSunSpecPVSetting(t, managedStepContext(t), session)
	for _, op := range []semreg.DefinitionID{"storage.operation.set_charge_limit", "storage.operation.set_discharge_limit"} {
		assertManagedWattSetting(t, managedStepContext(t), session, op)
	}
	return readSunSpecHostResources(t, managedStepContext(t), host)
}

// startSunSpecHost runs the managed factory against one endpoint that serves
// image. The caller closes the host.
func startSunSpecHost(t *testing.T, listener net.Listener, transport json.RawMessage, state string, image []uint16) (*runtime.Runtime, semdriver.Session) {
	t.Helper()
	startup, cancelStartup := context.WithTimeout(context.Background(), managedHostTestTimeout)
	defer cancelStartup()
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
	ready := false
	defer func() {
		if !ready {
			_ = host.Close(context.Background())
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
	ready = true
	return host, observed.session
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

// sunSpecLimitCase is one SunSpec power limit with the registers it uses in
// the test image.
type sunSpecLimitCase struct {
	op, fact                semreg.DefinitionID
	rating, scale, register int
}

func sunSpecLimitCases(t *testing.T) []sunSpecLimitCase {
	t.Helper()
	registry, err := sunspec.NewStandardSunSpecDecoderRegistry(sunspec.ModelsRevisionV1)
	if err != nil {
		t.Fatal(err)
	}
	at := func(header int, model, length uint16, field string) int {
		point, _, ok := registry.FixedPointLayout(sunspec.DecoderKey{ModelID: model, ModelLength: length, SchemaRevision: sunspec.ModelsRevisionV1}, field)
		if !ok {
			t.Fatalf("fixture field %s has no offset", field)
		}
		return header + int(point.WordOffset)
	}
	storageRating := at(95, 124, 24, "storage.control.max_charge_power")
	storageScale := at(95, 124, 24, "storage.scale.charge_discharge_rate")
	return []sunSpecLimitCase{
		{"pv.operation.set_active_power_limit", "pv.limit.active_power",
			at(173, 121, 30, "der.settings.max_active_power"), at(69, 123, 24, "der.control.scale.active_power_limit"),
			at(69, 123, 24, "der.control.active_power_limit.percent")},
		{"storage.operation.set_charge_limit", "storage.limit.charge_power", storageRating, storageScale,
			at(95, 124, 24, "storage.control.charge_rate")},
		{"storage.operation.set_discharge_limit", "storage.limit.discharge_power", storageRating, storageScale,
			at(95, 124, 24, "storage.control.discharge_rate")},
	}
}

// sunSpecLimitHost serves an image whose inverter and storage share one rating
// and one percentage scale. An active power limit of half the rating is already
// enabled, so the acquisition publishes that limit before the first request.
func sunSpecLimitHost(t *testing.T, rating, scale uint16) (semdriver.Session, []uint16) {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	transport, err := json.Marshal(tcpOperand{Endpoint: "tcp://" + listener.Addr().String(), DialTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	image := sunSpecStorageTestImage(t)
	for _, limit := range sunSpecLimitCases(t) {
		image[limit.rating], image[limit.scale] = rating, scale
	}
	percent := sunSpecLimitCases(t)[0].register
	image[percent], image[percent+4] = 500, 1
	host, session := startSunSpecHost(t, listener, transport, t.TempDir(), image)
	t.Cleanup(func() {
		if err := host.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	return session, image
}

// currentWattSetting returns the one route of op whose capability is available.
func currentWattSetting(t *testing.T, ctx context.Context, session semdriver.Session, op semreg.DefinitionID) (semdriver.SettingRoute, semreg.Snapshot, semreg.CapabilityInstance) {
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
	var held semreg.Snapshot
	var current semreg.CapabilityInstance
	found := 0
	for _, candidate := range cut.SettingRoutes {
		for _, snapshot := range cut.Snapshots {
			for _, capability := range snapshot.Capabilities {
				if candidate.Operation.ID == op && capability.InstanceID == candidate.Route.CapabilityInstance && capability.Availability == semreg.AvailabilityAvailable {
					route, held, current, found = candidate, snapshot, capability, found+1
				}
			}
		}
	}
	if found != 1 {
		t.Fatalf("%s has %d current routes, want one", op, found)
	}
	return route, held, current
}

func requireRouteStep(t *testing.T, route semdriver.SettingRoute, maximum, step semreg.Decimal) {
	t.Helper()
	limits := route.Limits
	if limits == nil || limits.Max == nil || limits.Max.Number != maximum || limits.Step == nil ||
		limits.Step.Number != step || limits.Step.Unit != "unit.watt" || limits.Origin != semdriver.LimitDeviceQuery {
		t.Fatalf("%s limits %+v, want maximum %+v and step %+v", route.Operation.ID, limits, maximum, step)
	}
}

func requirePublishedWatts(t *testing.T, ctx context.Context, session semdriver.Session, fact semreg.DefinitionID, want semreg.Decimal) {
	t.Helper()
	cut, err := session.SemanticInput().Capture(ctx, semdriver.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	var seen []semreg.Decimal
	for _, snapshot := range cut.Snapshots {
		for _, envelope := range snapshot.Facts {
			for _, candidate := range envelope.Candidates {
				if candidate.Key.FactID != fact || candidate.Value == nil || candidate.Value.Quantity == nil {
					continue
				}
				if candidate.Value.Quantity.Number == want {
					return
				}
				seen = append(seen, candidate.Value.Quantity.Number)
			}
		}
	}
	t.Fatalf("%s holds %+v, want %+v", fact, seen, want)
}

func setSunSpecWatts(t *testing.T, session semdriver.Session, op semreg.DefinitionID, watts semreg.Decimal) semdriver.OperationResult {
	t.Helper()
	ctx := managedStepContext(t)
	route, snapshot, capability := currentWattSetting(t, ctx, session, op)
	return invokeManagedWattSetting(t, ctx, session, route, snapshot, capability, watts)
}

func requireConfirmedWatts(t *testing.T, session semdriver.Session, image []uint16, limit sunSpecLimitCase, result semdriver.OperationResult, word uint16, readback semreg.Decimal) {
	t.Helper()
	if result.Status != "readback_confirmed" || result.KernelOutcome != operation.OutcomeApplied || result.ReadbackRelation != operation.ReadbackConfirms {
		t.Errorf("%s result %+v, steps %+v", limit.op, result, result.CompoundExecution)
	}
	if image[limit.register] != word {
		t.Errorf("%s wrote %d, want %d", limit.op, image[limit.register], word)
	}
	requirePublishedWatts(t, managedStepContext(t), session, limit.fact, readback)
}

// One host serves both ratings in turn, because a managed host is slow to
// start. When the rating changes, the route still states the earlier step: the
// owner reads the device, sends nothing and states the current step, so the
// same request then succeeds.
func TestManagedSunSpecPowerLimitFollowsTheRegisterStep(t *testing.T) {
	session, image := sunSpecLimitHost(t, 8000, 0xffff)
	limits := sunSpecLimitCases(t)
	for index, tc := range []struct {
		name                string
		rating              uint16
		maximum, step       semreg.Decimal
		requested, readback semreg.Decimal
		word                uint16
	}{
		{"rating of 8000 W", 8000, semreg.Decimal{Coefficient: "8", Exponent10: 3}, semreg.Decimal{Coefficient: "8"},
			semreg.Decimal{Coefficient: "3333"}, semreg.Decimal{Coefficient: "3328"}, 416},
		{"rating changed to 4600 W", 4600, semreg.Decimal{Coefficient: "46", Exponent10: 2}, semreg.Decimal{Coefficient: "46", Exponent10: -1},
			semreg.Decimal{Coefficient: "2305"}, semreg.Decimal{Coefficient: "23046", Exponent10: -1}, 501},
	} {
		for _, limit := range limits {
			image[limit.rating] = tc.rating
		}
		if index > 0 {
			before := slices.Clone(image)
			// The storage owner states both directions from the read of one.
			for _, limit := range limits[:2] {
				refused := setSunSpecWatts(t, session, limit.op, tc.requested)
				if refused.KernelOutcome != operation.OutcomeFailedNoContact || refused.Delivery != operation.DeliveryNotSent ||
					refused.CompoundExecution == nil || refused.CompoundExecution.Steps[0].Reason != "off_step" {
					t.Fatalf("%s: %s result %+v, steps %+v", tc.name, limit.op, refused, refused.CompoundExecution)
				}
			}
			if !slices.Equal(image, before) {
				t.Fatalf("%s: a refused limit wrote to the device", tc.name)
			}
		}
		for _, limit := range limits {
			route, _, _ := currentWattSetting(t, managedStepContext(t), session, limit.op)
			requireRouteStep(t, route, tc.maximum, tc.step)
			result := setSunSpecWatts(t, session, limit.op, tc.requested)
			requireConfirmedWatts(t, session, image, limit, result, tc.word, tc.readback)
		}
	}
}
