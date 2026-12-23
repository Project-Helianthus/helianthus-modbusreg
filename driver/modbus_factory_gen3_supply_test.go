package driver

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/evse/reader"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/evse/write"
	"github.com/Project-Helianthus/helianthus-modbusreg/tesla"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/life"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/operation"
)

// scriptedCharger answers the provisional setter and its readback with the
// limit and the pause of the latest set, and records the sets it was handed.
type scriptedCharger struct {
	mu   sync.Mutex
	sets []tesla.ProvisionalCurrentLimitRequest
	now  tesla.ProvisionalCurrentLimitRequest
}

func (c *scriptedCharger) respond(request modbus.PrivateFunctionRequest) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, limit := range []struct{ amps, seconds uint32 }{{6, 900}, {8, 900}, {16, 900}, {12, 600}} {
		for _, inhibit := range []bool{false, true} {
			set := tesla.ProvisionalCurrentLimitRequest{LimitCurrentMaxAmps: limit.amps, LimitTimeoutSeconds: limit.seconds, InhibitCharging: inhibit}
			body, err := tesla.EncodeTeslaProvisionalCurrentLimitBody(set)
			if err != nil {
				return nil, false
			}
			built, err := tesla.BuildTeslaFC100OperationRequest(tesla.HSCFC100OperationCompatibilityV1, tesla.FC100OperationWCSetProvisional, body)
			if err == nil && bytes.Equal(built.Payload(), request.Payload()) {
				c.sets, c.now = append(c.sets, set), set
				return gen3TerminalPayload(26, nil), true
			}
		}
	}
	params := binary.AppendUvarint([]byte{0x08, byte(c.now.LimitCurrentMaxAmps), 0x10}, uint64(c.now.LimitTimeoutSeconds))
	inhibit := byte(0)
	if c.now.InhibitCharging {
		inhibit = 1
	}
	params = append(params, 0x18, inhibit)
	body := append([]byte{0x0a, byte(len(params))}, params...)
	return gen3TerminalPayload(28, append(body, 0x10, 32)), true
}

func (c *scriptedCharger) handed() []tesla.ProvisionalCurrentLimitRequest {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.sets)
}

type scriptedChargerFactory struct {
	gen3ReplayFactory
	respond func(modbus.PrivateFunctionRequest) ([]byte, bool)
}

func (f scriptedChargerFactory) Construct(ctx context.Context, plan semdriver.InstancePlan) (semdriver.Instance, error) {
	instance, err := f.gen3ReplayFactory.Construct(ctx, plan)
	if err != nil {
		return nil, err
	}
	replay := instance.(gen3ReplayInstance)
	open := replay.open
	replay.open = func(config modbus.RTUProductionConfig) (tesla.Gen3ReadEndpoint, error) {
		endpoint, err := open(config)
		if err == nil {
			endpoint.(*gen3CurrentReplay).response = f.respond
		}
		return endpoint, err
	}
	return replay, nil
}

func TestManagedChargerEnablesAndDisablesItsSupply(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), managedHostTestTimeout)
	defer cancel()
	config := chargerSettingReplayConfig(t)
	// The scripted charger starts with a limit of 12 A and no pause.
	charger := &scriptedCharger{now: tesla.ProvisionalCurrentLimitRequest{LimitCurrentMaxAmps: 12, LimitTimeoutSeconds: 900}}
	replays := gen3ReplayFactory{Factory: new(Factory), started: make(chan gen3ReplayStart, 1), endpoints: make(chan *gen3CurrentReplay, 1)}
	host, err := runtime.OpenHost(ctx, life.Installation{
		Key: "installation.test", Bridge: "bridge.test", StateDir: t.TempDir(),
		Instances: []life.InstanceConfig{{Driver: modbusKind, Instance: semdriver.InstanceKey(config.Instance), Enabled: true, Config: config}},
	}, managedHostOptions(ctx, 0), scriptedChargerFactory{gen3ReplayFactory: replays, respond: charger.respond})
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
	current := awaitChargerReplay(t, ctx, replays)
	if len(charger.handed()) != 0 || supplyOf(current.cut) != "" {
		t.Fatalf("before a command: sets %v supply %q", charger.handed(), supplyOf(current.cut))
	}
	amps := semreg.TypedField{ID: "evse.limit.allocated_current", Value: semreg.Value{Kind: semreg.ValueQuantity,
		Quantity: &semreg.Quantity{Number: semreg.Decimal{Coefficient: "16"}, Unit: "unit.ampere"}}}
	current164 := semreg.TypedField{ID: amps.ID, Value: semreg.Value{Kind: semreg.ValueQuantity,
		Quantity: &semreg.Quantity{Number: semreg.Decimal{Coefficient: "164", Exponent10: -1}, Unit: "unit.ampere"}}}
	minimum6 := semreg.TypedField{ID: "evse.limit.minimum_charge_current", Value: semreg.Value{Kind: semreg.ValueQuantity,
		Quantity: &semreg.Quantity{Number: semreg.Decimal{Coefficient: "6"}, Unit: "unit.ampere"}}}
	later := semreg.TypedField{ID: "evse.limit.charging_enabled_until", Value: semreg.Value{Kind: semreg.ValueTime,
		Time: &semreg.TimePoint{ClockID: "clock.utc", UnixNanoseconds: "4102444800000000000", UncertaintyNS: "0"}}}
	session := current.start.session
	for _, step := range []struct {
		state string
		args  []semreg.TypedField
		want  tesla.ProvisionalCurrentLimitRequest
	}{
		{"charging_enabled", []semreg.TypedField{amps}, tesla.ProvisionalCurrentLimitRequest{LimitCurrentMaxAmps: 16, LimitTimeoutSeconds: 900}},
		{"disabled", nil, tesla.ProvisionalCurrentLimitRequest{LimitCurrentMaxAmps: 6, LimitTimeoutSeconds: 900, InhibitCharging: true}},
		{"charging_enabled", []semreg.TypedField{current164, later, minimum6}, tesla.ProvisionalCurrentLimitRequest{LimitCurrentMaxAmps: 16, LimitTimeoutSeconds: 900}},
	} {
		cut, err := session.SemanticInput().Capture(ctx, semdriver.Filter{})
		if err != nil {
			t.Fatal(err)
		}
		before := len(charger.handed())
		result, err := session.ScopedOperations().Invoke(ctx, supplyRequest(t, cut, step.state, step.args...))
		if err != nil {
			t.Fatal(err)
		}
		if result.KernelOutcome != operation.OutcomeApplied || result.ReadbackRelation != operation.ReadbackConfirms {
			t.Fatalf("%s: %+v, execution %+v", step.state, result, result.CompoundExecution)
		}
		if sets := charger.handed()[before:]; len(sets) != 1 || sets[0] != step.want {
			t.Fatalf("%s handed the charger %+v", step.state, sets)
		}
		cut, err = session.SemanticInput().Capture(ctx, semdriver.Filter{})
		if err != nil {
			t.Fatal(err)
		}
		if got := supplyOf(cut); got != step.state {
			t.Fatalf("published supply %q, want %q", got, step.state)
		}
	}
	// A current below the floor, a minimum above the maximum and every
	// discharge value are refused with their reason, and nothing is sent.
	until := semreg.TypedField{ID: "evse.limit.discharging_enabled_until", Value: later.Value}
	discharge := semreg.TypedField{ID: "evse.limit.maximum_discharge_current", Value: amps.Value}
	quantity := func(id semreg.DefinitionID, coefficient string) semreg.TypedField {
		return semreg.TypedField{ID: id, Value: semreg.Value{Kind: semreg.ValueQuantity,
			Quantity: &semreg.Quantity{Number: semreg.Decimal{Coefficient: coefficient}, Unit: "unit.ampere"}}}
	}
	for _, refusal := range []struct {
		state, names string
		args         []semreg.TypedField
	}{
		{"charging_enabled", write.ReasonBelowFloor, []semreg.TypedField{quantity(amps.ID, "5")}},
		// Admission refuses this one before the driver sees it.
		{"charging_enabled", "semantic.operation.reason.invalid_argument", []semreg.TypedField{amps, quantity("evse.limit.minimum_charge_current", "20")}},
		{"discharging_enabled", "evse.status.supply.discharging_enabled", nil},
		{"charging_enabled", "evse.limit.discharging_enabled_until", []semreg.TypedField{until}},
		{"charging_enabled", "evse.limit.maximum_discharge_current", []semreg.TypedField{discharge}},
	} {
		cut, err := session.SemanticInput().Capture(ctx, semdriver.Filter{})
		if err != nil {
			t.Fatal(err)
		}
		before := len(charger.handed())
		result, err := session.ScopedOperations().Invoke(ctx, supplyRequest(t, cut, refusal.state, refusal.args...))
		if err != nil {
			t.Fatal(err)
		}
		answer, err := json.Marshal(result)
		if err != nil {
			t.Fatal(err)
		}
		if result.KernelOutcome == operation.OutcomeApplied || len(charger.handed()) != before || !bytes.Contains(answer, []byte(refusal.names)) {
			t.Fatalf("%s: %s", refusal.names, answer)
		}
	}
	// The operation of the allocated current behaves as before on the same host.
	cut, err := session.SemanticInput().Capture(ctx, semdriver.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	if result := invokeChargerSetting(t, ctx, session, cut, "8"); result.KernelOutcome != operation.OutcomeApplied {
		t.Fatalf("8 A current setting: %+v", result)
	}
}

// A limit of 12 A for 600 s reaches the station with exactly these operands
// through the host, and its end is in the graph.
func TestManagedChargerSetsALimitWithALifetime(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), managedHostTestTimeout)
	defer cancel()
	config := chargerSettingReplayConfig(t)
	charger := &scriptedCharger{now: tesla.ProvisionalCurrentLimitRequest{LimitCurrentMaxAmps: 12, LimitTimeoutSeconds: 900}}
	replays := gen3ReplayFactory{Factory: new(Factory), started: make(chan gen3ReplayStart, 1), endpoints: make(chan *gen3CurrentReplay, 1)}
	host, err := runtime.OpenHost(ctx, life.Installation{
		Key: "installation.test", Bridge: "bridge.test", StateDir: t.TempDir(),
		Instances: []life.InstanceConfig{{Driver: modbusKind, Instance: semdriver.InstanceKey(config.Instance), Enabled: true, Config: config}},
	}, managedHostOptions(ctx, 0), scriptedChargerFactory{gen3ReplayFactory: replays, respond: charger.respond})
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
	current := awaitChargerReplay(t, ctx, replays)
	session := current.start.session
	cut, err := session.SemanticInput().Capture(ctx, semdriver.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	// A started second counts as one, so an end 600 s from now is 600 s.
	sent := time.Now()
	expiry := semreg.TypedField{ID: write.ExpiryArgumentID, Value: semreg.Value{Kind: semreg.ValueTime, Time: &semreg.TimePoint{ClockID: "clock.utc",
		UnixNanoseconds: semreg.Int64(strconv.FormatInt(sent.Add(600*time.Second).UnixNano(), 10)), UncertaintyNS: "0"}}}
	result, err := session.ScopedOperations().Invoke(ctx, expiryRequest(t, cut, "12", expiry))
	if err != nil {
		t.Fatal(err)
	}
	if result.KernelOutcome != operation.OutcomeApplied || result.ReadbackRelation != operation.ReadbackConfirms {
		t.Fatalf("%+v, execution %+v", result, result.CompoundExecution)
	}
	want := tesla.ProvisionalCurrentLimitRequest{LimitCurrentMaxAmps: 12, LimitTimeoutSeconds: 600}
	if sets := charger.handed(); len(sets) != 1 || sets[0] != want {
		t.Fatalf("the station was handed %+v, want %+v", sets, want)
	}
	cut, err = session.SemanticInput().Capture(ctx, semdriver.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	var end time.Time
	for _, snapshot := range cut.Snapshots {
		for _, fact := range snapshot.Facts {
			if fact.Key.FactID != semreg.DefinitionID(reader.ElementAllocatedExpiry) {
				continue
			}
			for _, candidate := range fact.Candidates {
				if candidate.Value != nil && candidate.Value.Time != nil {
					ns, err := strconv.ParseInt(string(candidate.Value.Time.UnixNanoseconds), 10, 64)
					if err != nil {
						t.Fatal(err)
					}
					end = time.Unix(0, ns)
				}
			}
		}
	}
	if end.Before(sent.Add(600*time.Second)) || end.After(time.Now().Add(600*time.Second)) {
		t.Fatalf("the end of the limit in the graph is %v, set sent at %v", end, sent)
	}
}

func expiryRequest(t *testing.T, cut semdriver.SemanticCut, amps string, expiry semreg.TypedField) semdriver.OperationRequest {
	t.Helper()
	route := settingRoute(t, cut, "evse.operation.set_allocated_current_with_expiry")
	for _, snapshot := range cut.Snapshots {
		for _, capability := range snapshot.Capabilities {
			if capability.InstanceID != route.Route.CapabilityInstance {
				continue
			}
			arguments := []semreg.TypedField{{ID: route.For.Key.FactID, Value: semreg.Value{Kind: semreg.ValueQuantity,
				Quantity: &semreg.Quantity{Number: semreg.Decimal{Coefficient: amps}, Unit: "unit.ampere"}}}, expiry}
			return semdriver.OperationRequest{
				AssetID: snapshot.AssetID, BindingID: route.Route.BindingID, CapabilityInstanceID: capability.InstanceID,
				Operation: route.Operation, Arguments: arguments, Preconditions: []operation.Precondition{},
				Timeout: time.Minute, ExpectedSemanticRevision: snapshot.Revisions.Semantic, ExpectedCapabilityRevision: snapshot.Revisions.Capabilities,
				ExpectedCapabilityInstanceRevision: capability.Revision, ExpectedDriverGeneration: route.Route.DriverGeneration, ExpectedSourceEpochID: route.Route.SourceEpochID,
			}
		}
	}
	t.Fatalf("the capability with a lifetime is not published: %+v", cut.Snapshots)
	return semdriver.OperationRequest{}
}

func supplyRequest(t *testing.T, cut semdriver.SemanticCut, state string, parameters ...semreg.TypedField) semdriver.OperationRequest {
	t.Helper()
	route := settingRoute(t, cut, "evse.operation.set_supply")
	for _, snapshot := range cut.Snapshots {
		for _, capability := range snapshot.Capabilities {
			if capability.InstanceID != route.Route.CapabilityInstance {
				continue
			}
			arguments := append(slices.Clone(parameters), semreg.TypedField{ID: route.For.Key.FactID, Value: semreg.Value{Kind: semreg.ValueSymbol,
				Symbol: &semreg.Symbol{Namespace: "evse.status.supply", Token: state, Known: true}}})
			return semdriver.OperationRequest{
				AssetID: snapshot.AssetID, BindingID: route.Route.BindingID, CapabilityInstanceID: capability.InstanceID,
				Operation: route.Operation, Arguments: arguments, Preconditions: []operation.Precondition{},
				Timeout: time.Minute, ExpectedSemanticRevision: snapshot.Revisions.Semantic, ExpectedCapabilityRevision: snapshot.Revisions.Capabilities,
				ExpectedCapabilityInstanceRevision: capability.Revision, ExpectedDriverGeneration: route.Route.DriverGeneration, ExpectedSourceEpochID: route.Route.SourceEpochID,
			}
		}
	}
	t.Fatalf("the supply capability is not published: %+v", cut.Snapshots)
	return semdriver.OperationRequest{}
}

func supplyOf(cut semdriver.SemanticCut) string {
	for _, snapshot := range cut.Snapshots {
		for _, fact := range snapshot.Facts {
			if fact.Key.FactID != semreg.DefinitionID(reader.ElementSupply) {
				continue
			}
			for _, candidate := range fact.Candidates {
				if candidate.Value != nil && candidate.Value.Symbol != nil {
					return candidate.Value.Symbol.Token
				}
			}
		}
	}
	return ""
}

// A configuration without a t28 window has no setter and offers no operation.
func TestManagedChargerWithoutASetterOffersNoOperation(t *testing.T) {
	config := gen3FixtureConfig(t, gen3ActivationBounds{MaxEchoes: 2, MaxCapture: 100, TurnaroundBudget: 30 * time.Millisecond})
	ctx, cancel := context.WithTimeout(context.Background(), managedHostTestTimeout)
	defer cancel()
	replays := gen3ReplayFactory{Factory: new(Factory), started: make(chan gen3ReplayStart, 1), endpoints: make(chan *gen3CurrentReplay, 1)}
	host, err := runtime.OpenHost(ctx, life.Installation{
		Key: "installation.test", Bridge: "bridge.test", StateDir: t.TempDir(),
		Instances: []life.InstanceConfig{{Driver: modbusKind, Instance: semdriver.InstanceKey(config.Instance), Enabled: true, Config: config}},
	}, managedHostOptions(ctx, 0), scriptedChargerFactory{gen3ReplayFactory: replays, respond: func(modbus.PrivateFunctionRequest) ([]byte, bool) {
		// The fixture polls the vitals alone: family 6, reply tag 2.
		return gen3TerminalPayload(2, nil), true
	}})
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
	start := <-replays.started
	if start.err != nil {
		t.Fatal(start.err)
	}
	cut, err := start.session.SemanticInput().Capture(ctx, semdriver.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(cut.SettingRoutes) != 0 {
		t.Fatalf("routes %+v", cut.SettingRoutes)
	}
	for _, snapshot := range cut.Snapshots {
		for _, capability := range snapshot.Capabilities {
			if id := capability.Definition.ID; id == "evse.capability.set_supply" || id == "evse.capability.set_allocated_current" || id == "evse.capability.set_allocated_current_with_expiry" {
				t.Fatalf("%s is published", id)
			}
		}
	}
}
