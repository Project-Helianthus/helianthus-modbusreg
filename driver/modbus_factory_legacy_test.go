package driver

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-modbus/session"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/evse/reader"
	"github.com/Project-Helianthus/helianthus-modbusreg/tesla"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/life"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

const (
	legacyCharging = semreg.DefinitionID("evse.status.charging")
	legacyAllowed  = semreg.DefinitionID("evse.limit.allocated_current")
	legacyActual   = semreg.DefinitionID("evse.limit.actual_current")
)

func TestManagedLegacyOpensOnlyPassiveSourceAndRetainsUnboundHeartbeat(t *testing.T) {
	cfg := semdriver.Config{Instance: "legacy-east", Enabled: true,
		Transport: json.RawMessage(`{"serial_path":"/dev/synthetic-legacy"}`),
		Options:   json.RawMessage(`{"legacy_wall_connector":{"compatibility":"family_compatible"}}`)}
	factory := new(Factory)
	plans, err := factory.Plan(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	instance, err := factory.Construct(ctx, plans[0])
	if err != nil {
		t.Fatal(err)
	}
	source := &legacyTestSource{bytes: make(chan byte)}
	instance.(*legacyInstance).open = func(path string, baud uint32) (session.ByteSource, error) {
		if path != "/dev/synthetic-legacy" || baud != 9600 {
			t.Fatalf("passive open received %q at %d", path, baud)
		}
		return source, nil
	}
	host := &growattTestSession{instance: "legacy-east", members: map[string]semdriver.NativeReader{}}
	if err := instance.Start(ctx, host); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { instance.Stop(ctx) })
	wire := feedLegacyHeartbeat(t, managedStepContext(t), source, 0xfd, 2, 1, 9)
	read := host.members["observer:heartbeats"]
	raw, err := read(ctx)
	var records map[string]legacyNativeRecord
	if err != nil || json.Unmarshal(raw, &records) != nil || records["responder"].Disposition != reader.LegacyUnattributed ||
		!bytes.Equal(records["responder"].Frame, wire) || host.committed || host.allocations != 0 {
		t.Fatalf("unbound responder = %s; published = %t; error = %v", raw, host.committed, err)
	}
	if report := instance.Stop(ctx); !report.Confirmed || !source.closed.Load() {
		t.Fatalf("stop = %+v, closed = %t", report, source.closed.Load())
	}
}

func TestLegacyBindingPlanNamesLabelsAndDefaultsFreshness(t *testing.T) {
	plan := func(block string) (resolvedLegacy, error) {
		var options factoryOptions
		if err := decodeOperand(json.RawMessage(`{"legacy_wall_connector":{"compatibility":"family_compatible",`+block+`}}`), &options); err != nil {
			return resolvedLegacy{}, err
		}
		_, resolved, err := planLegacy(semdriver.Config{Instance: "legacy-east", Enabled: true,
			Transport: json.RawMessage(`{"serial_path":"/dev/synthetic-legacy"}`)}, *options.Legacy)
		return resolved, err
	}
	const binding = `"binding":{"station":"site","evse":"charger","connector":"outlet","primary_id":1,"secondary_id":2}`
	resolved, err := plan(binding)
	if err != nil || resolved.freshness != defaultLegacyFreshness() || resolved.freshness.Validate() != nil {
		t.Fatalf("absent freshness = %+v, %v", resolved.freshness, err)
	}
	held, err := plan(binding + `,"freshness":{"policy_id":"test.evse","version":"1.0.0","fresh_for_ns":"1","retain_for_ns":"2","max_wall_uncertainty_ns":"0"}`)
	if err != nil || held.freshness.PolicyID != "test.evse" || held.freshness.FreshForNS != "1" {
		t.Fatalf("held freshness = %+v, %v", held.freshness, err)
	}
	for name, block := range map[string]string{
		"empty freshness": binding + `,"freshness":{}`,
		"no station":      `"binding":{"evse":"charger","connector":"outlet","primary_id":1,"secondary_id":2}`,
		"no charger":      `"binding":{"station":"site","connector":"outlet","primary_id":1,"secondary_id":2}`,
		"no connector":    `"binding":{"station":"site","evse":"charger","primary_id":1,"secondary_id":2}`,
		"no primary":      `"binding":{"station":"site","evse":"charger","connector":"outlet","secondary_id":2}`,
		"no secondary":    `"binding":{"station":"site","evse":"charger","connector":"outlet","primary_id":1}`,
		"equal routing":   `"binding":{"station":"site","evse":"charger","connector":"outlet","primary_id":1,"secondary_id":1}`,
		"evse identifier": `"binding":{"evse_id":"resource:a","connector_id":"resource:b","primary_id":1,"secondary_id":2}`,
	} {
		if _, err := plan(block); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

// Each label is part of the identifier of its resource and of the resources
// below it, and of no other.
func TestLegacyGraphIdentifiersFollowEachLabel(t *testing.T) {
	graph := func(instance semdriver.InstanceKey, station, evse, connector string) map[semreg.DefinitionID]semreg.ResourceID {
		graph, err := reader.NewLegacyGraph("asset:legacy", station, evse, connector, legacyKeyIdentity{instance})
		if err != nil {
			t.Fatal(err)
		}
		ids := map[semreg.DefinitionID]semreg.ResourceID{}
		for _, resource := range graph.Resources {
			ids[resource.Kind] = resource.ResourceID
		}
		if len(ids) != 3 || len(graph.Relations) != 2 || graph.EVSE != ids["resource.evse"] || graph.Connector != ids["resource.connector"] {
			t.Fatalf("graph = %+v", graph)
		}
		return ids
	}
	base := graph("one", "site", "charger", "outlet")
	for name, test := range map[string]struct {
		ids     map[semreg.DefinitionID]semreg.ResourceID
		changed []semreg.DefinitionID
	}{
		"same":      {ids: graph("one", "site", "charger", "outlet")},
		"station":   {graph("one", "other", "charger", "outlet"), []semreg.DefinitionID{"resource.charging_station", "resource.evse", "resource.connector"}},
		"charger":   {graph("one", "site", "other", "outlet"), []semreg.DefinitionID{"resource.evse", "resource.connector"}},
		"connector": {graph("one", "site", "charger", "other"), []semreg.DefinitionID{"resource.connector"}},
		"instance":  {graph("two", "site", "charger", "outlet"), []semreg.DefinitionID{"resource.charging_station", "resource.evse", "resource.connector"}},
	} {
		for kind, id := range base {
			if (test.ids[kind] != id) != slices.Contains(test.changed, kind) {
				t.Errorf("%s: %s is %s, was %s", name, kind, test.ids[kind], id)
			}
		}
	}
}

// legacyKeyIdentity derives an identifier from every member of the node key.
type legacyKeyIdentity struct{ instance semdriver.InstanceKey }

func (i legacyKeyIdentity) Scope() semdriver.ResourceScope {
	return semdriver.ResourceScope{Installation: "test", Bridge: "test-bridge", Driver: modbusKind, Instance: i.instance}
}

func (legacyKeyIdentity) Allocate(key semdriver.NodeKey) (semreg.ResourceID, error) {
	digest := sha256.Sum256([]byte(fmt.Sprintf("%+v", key)))
	return semreg.ResourceID(fmt.Sprintf("resource:%x", digest[:16])), nil
}

// The host supplies nothing but the configured instance: the driver creates the
// graph with the first heartbeat that carries its routing numbers.
func TestManagedLegacyPublishesItsGraphAndValuesOnHost(t *testing.T) {
	ctx := managedStepContext(t)
	legacy := startLegacyHost(t, ctx, t.TempDir(), "east")
	east := legacy.east(t, ctx)

	foreign := feedLegacyHeartbeat(t, ctx, east.source, 0xfd, 3, 1, 9)
	reversed := feedLegacyHeartbeat(t, ctx, east.source, 0xfd, 1, 2, 9)
	request := feedLegacyHeartbeat(t, ctx, east.source, 0xfb, 1, 2, 9)
	records := east.records(t, ctx)
	if !bytes.Equal(records["unattributed"].Frame, reversed) || records["unattributed"].Disposition != reader.LegacyUnattributed ||
		!bytes.Equal(records["initiator"].Frame, request) || bytes.Equal(reversed, foreign) {
		t.Fatalf("retained records = %+v", records)
	}
	feedLegacyHeartbeat(t, ctx, east.source, 0xfd, 3, 1, 9)
	if records = east.records(t, ctx); records["unattributed"].SourceID == nil || *records["unattributed"].SourceID != 3 ||
		!bytes.Equal(records["unattributed"].Frame, foreign) {
		t.Fatalf("foreign responder is not readable: %+v", records["unattributed"])
	}
	for _, snapshot := range legacy.cut(t, ctx) {
		if snapshot.AssetID == "asset:legacy-east" && len(snapshot.Resources)+len(snapshot.Relations)+len(snapshot.Facts)+len(snapshot.Retained) != 0 {
			t.Fatalf("foreign heartbeats published %+v", snapshot)
		}
	}

	feedLegacyHeartbeat(t, ctx, east.source, 0xfd, 2, 1, 9)
	snapshot := legacy.await(t, ctx, "east", func(values map[semreg.DefinitionID]semreg.FactCandidate) bool { return len(values) == 3 })
	ids := assertLegacyGraph(t, snapshot, "east")
	values := legacyValues(snapshot)
	assertLegacyCurrents(t, values, ids["resource.connector"], "12", "6")
	if symbol := values[legacyCharging].Value.Symbol; symbol == nil || symbol.Token != "evse.status.charging.charging" {
		t.Fatalf("charging = %+v", values[legacyCharging].Value)
	}

	// The state before charging carries both currents and no charging state;
	// the next charging heartbeat states it again.
	feedLegacyHeartbeat(t, ctx, east.source, 0xfd, 2, 1, 5)
	legacy.await(t, ctx, "east", func(values map[semreg.DefinitionID]semreg.FactCandidate) bool { return len(values) == 2 })
	feedLegacyHeartbeat(t, ctx, east.source, 0xfd, 2, 1, 1)
	feedLegacyHeartbeat(t, ctx, east.source, 0xfd, 2, 1, 9)
	legacy.await(t, ctx, "east", func(values map[semreg.DefinitionID]semreg.FactCandidate) bool {
		return len(values) == 3 && values[legacyAllowed].Revision == "3" && values[legacyActual].Revision == "4"
	})
	if status := east.publication(t, ctx); status != "null" {
		t.Fatalf("publication error: %s", status)
	}
}

func TestManagedLegacyValuesAgeWhenHeartbeatsEnd(t *testing.T) {
	ctx := managedStepContext(t)
	legacy := startLegacyHost(t, ctx, t.TempDir(), "east")
	feedLegacyHeartbeat(t, ctx, legacy.east(t, ctx).source, 0xfd, 2, 1, 9)
	snapshot := legacy.await(t, ctx, "east", func(values map[semreg.DefinitionID]semreg.FactCandidate) bool { return len(values) == 3 })
	for _, value := range legacyValues(snapshot) {
		if value.FreshnessPolicy != defaultLegacyFreshness() {
			t.Fatalf("%s policy = %+v", value.Key.FactID, value.FreshnessPolicy)
		}
	}
	for _, step := range []struct {
		after     time.Duration
		freshness semreg.Freshness
	}{{time.Second, semreg.FreshnessFresh}, {2 * time.Minute, semreg.FreshnessStale}, {6 * time.Minute, semreg.FreshnessExpired}} {
		view, err := semreg.EvaluateSnapshot(snapshot, laterEvaluation(t, snapshot, step.after))
		if err != nil {
			t.Fatal(err)
		}
		if len(view.Facts) != 3 {
			t.Fatalf("after %s: %d values", step.after, len(view.Facts))
		}
		for _, fact := range view.Facts {
			if fact.Freshness != step.freshness {
				t.Fatalf("after %s: %s is %s, want %s", step.after, fact.CandidateID, fact.Freshness, step.freshness)
			}
		}
	}
}

func TestManagedLegacyStopWithdrawsOnlyItsConnectorValuesAndKeepsIdentifiers(t *testing.T) {
	ctx := managedStepContext(t)
	state := t.TempDir()
	first := map[string]map[semreg.DefinitionID]semreg.ResourceID{}
	legacy := startLegacyHost(t, ctx, state, "east", "west")
	for range 2 {
		running := legacy.started(t, ctx)
		feedLegacyHeartbeat(t, ctx, running.source, 0xfd, 2, 1, 9)
	}
	for _, label := range []string{"east", "west"} {
		snapshot := legacy.await(t, ctx, label, func(values map[semreg.DefinitionID]semreg.FactCandidate) bool { return len(values) == 3 })
		first[label] = assertLegacyGraph(t, snapshot, label)
	}
	for kind, id := range first["east"] {
		if first["west"][kind] == id {
			t.Fatalf("both instances use %s %s", kind, id)
		}
	}

	ref := life.Ref{Driver: modbusKind, Instance: "legacy-east"}
	legacy.setDesired(t, ctx, ref, life.MethodStop)
	stopped := legacy.await(t, ctx, "east", func(values map[semreg.DefinitionID]semreg.FactCandidate) bool { return len(values) == 0 })
	assertLegacyGraph(t, stopped, "east")
	other := legacy.await(t, ctx, "west", func(values map[semreg.DefinitionID]semreg.FactCandidate) bool { return len(values) == 3 })
	assertLegacyGraph(t, other, "west")
	// The desired state outlives the host, so the instance starts again first.
	legacy.setDesired(t, ctx, ref, life.MethodStart)
	legacy.started(t, ctx)
	if err := legacy.host.Close(context.Background()); err != nil {
		t.Fatal(err)
	}

	restarted := startLegacyHost(t, ctx, state, "east", "west")
	for range 2 {
		running := restarted.started(t, ctx)
		feedLegacyHeartbeat(t, ctx, running.source, 0xfd, 2, 1, 9)
	}
	for _, label := range []string{"east", "west"} {
		snapshot := restarted.await(t, ctx, label, func(values map[semreg.DefinitionID]semreg.FactCandidate) bool { return len(values) == 3 })
		again := assertLegacyGraph(t, snapshot, label)
		for kind, id := range first[label] {
			if again[kind] != id {
				t.Fatalf("restart changed %s of %s: %s, then %s", kind, label, id, again[kind])
			}
		}
	}
}

type legacyRunning struct {
	instance semdriver.InstanceKey
	source   *legacyTestSource
	session  semdriver.Session
	members  *legacyMembers
	err      error
}

type legacyHost struct {
	host     *runtime.Runtime
	running  chan legacyRunning
	sessions []semdriver.Session
}

func (h *legacyHost) started(t *testing.T, ctx context.Context) legacyRunning {
	t.Helper()
	select {
	case running := <-h.running:
		if running.err != nil {
			t.Fatal(running.err)
		}
		h.sessions = append(h.sessions, running.session)
		return running
	case <-ctx.Done():
		t.Fatal("the legacy instance did not start")
		return legacyRunning{}
	}
}

func (h *legacyHost) east(t *testing.T, ctx context.Context) legacyRunning {
	t.Helper()
	running := h.started(t, ctx)
	if running.instance != "legacy-east" {
		t.Fatalf("started %s", running.instance)
	}
	return running
}

// setDesired repeats a request the host refuses as retryable while it completes
// the previous one.
func (h *legacyHost) setDesired(t *testing.T, ctx context.Context, ref life.Ref, method life.Method) {
	t.Helper()
	for {
		status, err := h.host.Snapshot(ref)
		if err != nil {
			t.Fatal(err)
		}
		_, err = h.host.SetDesired(ctx, ref, method, status.DesiredRevision)
		if err == nil {
			return
		}
		var refusal *life.Refusal
		if !errors.As(err, &refusal) || !refusal.Retryable() {
			t.Fatal(err)
		}
		select {
		case <-time.After(5 * time.Millisecond):
		case <-ctx.Done():
			t.Fatal(err)
		}
	}
}

// startLegacyHost runs one instance for each label on an ordinary host. Each
// instance takes its bytes from a synthetic receive-only source.
func startLegacyHost(t *testing.T, ctx context.Context, state string, labels ...string) *legacyHost {
	t.Helper()
	instances := make([]life.InstanceConfig, 0, len(labels))
	for _, label := range labels {
		config := semdriver.Config{Instance: "legacy-" + label, Enabled: true,
			Transport: json.RawMessage(`{"serial_path":"/dev/synthetic-legacy-` + label + `"}`),
			Options: json.RawMessage(`{"legacy_wall_connector":{"compatibility":"family_compatible","binding":{"station":"station-` + label +
				`","evse":"charger-` + label + `","connector":"outlet-` + label + `","primary_id":1,"secondary_id":2}}}`)}
		instances = append(instances, life.InstanceConfig{Driver: modbusKind, Instance: semdriver.InstanceKey(config.Instance), Enabled: true,
			Asset: semreg.AssetID("asset:legacy-" + label), Config: config})
	}
	factory := legacyHostFactory{Factory: new(Factory), running: make(chan legacyRunning, 2*len(labels))}
	host, err := runtime.OpenHost(ctx, life.Installation{Key: "installation.test", Bridge: "bridge.test", StateDir: state, Instances: instances},
		managedHostOptions(ctx, 0), factory)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = host.Close(context.Background()) })
	if err := host.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := host.WaitInitial(ctx); err != nil {
		t.Fatal(err)
	}
	return &legacyHost{host: host, running: factory.running}
}

type legacyHostFactory struct {
	*Factory
	running chan legacyRunning
}

func (f legacyHostFactory) Construct(ctx context.Context, plan semdriver.InstancePlan) (semdriver.Instance, error) {
	instance, err := f.Factory.Construct(ctx, plan)
	if err != nil {
		return nil, err
	}
	legacy := instance.(*legacyInstance)
	source := &legacyTestSource{bytes: make(chan byte)}
	legacy.open = func(string, uint32) (session.ByteSource, error) { return source, nil }
	return legacyHostInstance{legacyInstance: legacy, plan: plan.Instance, source: source, running: f.running}, nil
}

type legacyHostInstance struct {
	*legacyInstance
	plan    semdriver.InstanceKey
	source  *legacyTestSource
	running chan legacyRunning
}

func (i legacyHostInstance) Start(ctx context.Context, session semdriver.Session) error {
	members := &legacyMembers{NativeRegistry: session.Native(), readers: map[semdriver.MemberID]semdriver.NativeReader{}}
	wrapped := legacyMemberSession{ResourceIdentitySession: session.(semdriver.ResourceIdentitySession), members: members}
	err := i.legacyInstance.Start(ctx, wrapped)
	i.running <- legacyRunning{instance: i.plan, source: i.source, session: session, members: members, err: err}
	return err
}

// legacyMemberSession keeps the native readers the instance registers.
type legacyMemberSession struct {
	semdriver.ResourceIdentitySession
	members *legacyMembers
}

func (s legacyMemberSession) Native() semdriver.NativeRegistry { return s.members }

type legacyMembers struct {
	semdriver.NativeRegistry
	readers map[semdriver.MemberID]semdriver.NativeReader
}

func (m *legacyMembers) ReadMember(node semdriver.NodeRef, spec semdriver.MemberSpec, read semdriver.NativeReader) error {
	m.readers[spec.Local] = read
	return m.NativeRegistry.ReadMember(node, spec, read)
}

func (r legacyRunning) records(t *testing.T, ctx context.Context) map[string]legacyNativeRecord {
	t.Helper()
	// The source takes a byte only when the one before it is processed, so one
	// more delimiter waits for the retention of the last frame.
	r.source.send(t, ctx, 0xc0)
	raw, err := r.members.readers["heartbeats"](ctx)
	var records map[string]legacyNativeRecord
	if err != nil || json.Unmarshal(raw, &records) != nil {
		t.Fatalf("native records = %s, %v", raw, err)
	}
	return records
}

func (r legacyRunning) publication(t *testing.T, ctx context.Context) string {
	t.Helper()
	r.source.send(t, ctx, 0xc0)
	raw, err := r.members.readers["publication"](ctx)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// cut captures what each started instance's session reads.
func (h *legacyHost) cut(t *testing.T, ctx context.Context) []semreg.Snapshot {
	t.Helper()
	var snapshots []semreg.Snapshot
	for _, session := range h.sessions {
		cut, err := session.SemanticInput().Capture(ctx, semdriver.Filter{})
		if err != nil {
			t.Fatal(err)
		}
		snapshots = append(snapshots, cut.Snapshots...)
	}
	return snapshots
}

// await returns the snapshot of the labelled asset once its values satisfy done.
func (h *legacyHost) await(t *testing.T, ctx context.Context, label string, done func(map[semreg.DefinitionID]semreg.FactCandidate) bool) semreg.Snapshot {
	t.Helper()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		for _, snapshot := range h.cut(t, ctx) {
			if snapshot.AssetID == semreg.AssetID("asset:legacy-"+label) && len(snapshot.Resources) != 0 && done(legacyValues(snapshot)) {
				return snapshot
			}
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatalf("the values of %s did not arrive: %+v", label, h.cut(t, ctx))
		}
	}
}

func legacyValues(snapshot semreg.Snapshot) map[semreg.DefinitionID]semreg.FactCandidate {
	values := map[semreg.DefinitionID]semreg.FactCandidate{}
	for _, envelope := range snapshot.Facts {
		for _, candidate := range envelope.Candidates {
			values[candidate.Key.FactID] = candidate
		}
	}
	return values
}

// assertLegacyGraph checks the three resources and two relations of a label and
// returns the identifier of each kind.
func assertLegacyGraph(t *testing.T, snapshot semreg.Snapshot, label string) map[semreg.DefinitionID]semreg.ResourceID {
	t.Helper()
	slots := map[semreg.DefinitionID]string{"resource.charging_station": "station-" + label, "resource.evse": "charger-" + label, "resource.connector": "outlet-" + label}
	ids := map[semreg.DefinitionID]semreg.ResourceID{}
	for _, resource := range snapshot.Resources {
		if resource.State != semreg.ResourceCurrent || resource.Anchor.Slot == nil || *resource.Anchor.Slot != slots[resource.Kind] {
			t.Fatalf("unexpected resource %+v", resource)
		}
		ids[resource.Kind] = resource.ResourceID
	}
	if len(snapshot.Resources) != 3 || len(ids) != 3 {
		t.Fatalf("resources = %+v", snapshot.Resources)
	}
	relations := map[semreg.DefinitionID][2]semreg.ResourceID{}
	for _, relation := range snapshot.Relations {
		relations[relation.Definition.ID] = [2]semreg.ResourceID{relation.From, relation.To}
	}
	if len(snapshot.Relations) != 2 ||
		relations[reader.RelationAssetEVSE] != [2]semreg.ResourceID{ids["resource.charging_station"], ids["resource.evse"]} ||
		relations[reader.RelationEVSEConnector] != [2]semreg.ResourceID{ids["resource.evse"], ids["resource.connector"]} {
		t.Fatalf("relations = %+v", snapshot.Relations)
	}
	return ids
}

func assertLegacyCurrents(t *testing.T, values map[semreg.DefinitionID]semreg.FactCandidate, connector semreg.ResourceID, allocated, actual string) {
	t.Helper()
	for element, want := range map[semreg.DefinitionID]string{legacyAllowed: allocated, legacyActual: actual, legacyCharging: ""} {
		value, ok := values[element]
		if !ok || value.Value == nil || len(value.Key.Dimensions) != 1 || value.Key.Dimensions[0].Value.Text == nil ||
			*value.Key.Dimensions[0].Value.Text != string(connector) {
			t.Fatalf("%s is not on the connector: %+v", element, value)
		}
		if want == "" {
			continue
		}
		quantity := value.Value.Quantity
		if quantity == nil || quantity.Unit != "unit.ampere" || quantity.Number.Coefficient != want || quantity.Number.Exponent10 != 0 {
			t.Fatalf("%s = %+v, want %s A", element, quantity, want)
		}
	}
}

// laterEvaluation is an evaluation of the snapshot after the given time without
// another heartbeat.
func laterEvaluation(t *testing.T, snapshot semreg.Snapshot, after time.Duration) semreg.EvaluationContext {
	t.Helper()
	wall, err := strconv.ParseInt(string(snapshot.EvaluatedAt.UnixNanoseconds), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	mono, err := strconv.ParseUint(string(snapshot.EvaluateMonotonic.Nanoseconds), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	context := semreg.EvaluationContext{EvaluatedAt: snapshot.EvaluatedAt, EvaluateMonotonic: snapshot.EvaluateMonotonic}
	context.EvaluatedAt.UnixNanoseconds = semreg.Int64(strconv.FormatInt(wall+after.Nanoseconds(), 10))
	context.EvaluateMonotonic.Nanoseconds = semreg.Uint64(strconv.FormatUint(mono+uint64(after.Nanoseconds()), 10))
	return context
}

type legacyTestSource struct {
	bytes  chan byte
	closed atomic.Bool
}

func (s *legacyTestSource) ReceiveByte(ctx context.Context) (byte, error) {
	select {
	case b := <-s.bytes:
		return b, nil
	case <-ctx.Done():
		return 0, io.EOF
	}
}

func (s *legacyTestSource) Close() error {
	s.closed.Store(true)
	return nil
}

func (s *legacyTestSource) send(t *testing.T, ctx context.Context, b byte) {
	t.Helper()
	select {
	case s.bytes <- b:
	case <-ctx.Done():
		t.Fatal("passive source did not consume the fixture")
	}
}

// feedLegacyHeartbeat sends one synthetic heartbeat of 12.00 A allocated and
// 6.00 A actual and returns its frame.
func feedLegacyHeartbeat(t *testing.T, ctx context.Context, source *legacyTestSource, prefix, from, to, state byte) []byte {
	t.Helper()
	wire, err := tesla.EncodeTeslaLegacyWallConnectorFrame(tesla.LegacyCommand{Prefix: prefix, Opcode: 0xe0}, []byte{0, from, 0, to, state, 0x04, 0xb0, 0x02, 0x58, 0, 0})
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range append(bytes.Clone(wire), 0xc0) {
		source.send(t, ctx, b)
	}
	return wire
}
