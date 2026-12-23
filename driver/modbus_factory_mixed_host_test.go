package driver

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"sync/atomic"
	"testing"
	"time"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/evse/reader"
	"github.com/Project-Helianthus/helianthus-modbusreg/huawei"
	"github.com/Project-Helianthus/helianthus-modbusreg/tesla"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/life"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/tree"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/operation"
)

func TestManagedFactoryRunsMixedFamiliesOnOneHost(t *testing.T) {
	startup, cancelStartup := context.WithTimeout(context.Background(), managedHostTestTimeout)
	defer cancelStartup()

	sunListener, emmaListener := mixedReplayListener(t), mixedReplayListener(t)
	sun := sunSpecTestConfig(mixedReplayTransport(t, sunListener))
	sun.Options = extendTestRetention(t, sun.Options)
	emma := mixedReplayEMMA(t, emmaListener)
	charger := chargerSettingReplayConfig(t)
	growatt := growattTestConfig()
	// The replay holds the windows of two observations; no polled cycle takes one.
	growatt.Options = bytes.Replace(growatt.Options, []byte(`"unit_id":1`), []byte(`"unit_id":1,"pacing":{"cycle":3600000000000}`), 1)

	sunImage := sunSpecStorageTestImage(t)
	go func() {
		peer, err := sunListener.Accept()
		if err != nil {
			return
		}
		defer func() { _ = peer.Close() }()
		var count atomic.Int32
		serveSunSpecRegisters(peer, sunImage, &count)
	}()
	emmaServed := make(chan error, 1)
	emmaScript := mixedHuaweiBatteryReplay(t)
	go func() {
		peer, err := emmaListener.Accept()
		if err != nil {
			emmaServed <- err
			return
		}
		defer func() { _ = peer.Close() }()
		emmaServed <- serveHuaweiExchanges(peer, emmaScript)
	}()
	factory := mixedReplayFactory{Factory: new(Factory), battery: growattTestEndpoint(t), started: make(chan mixedStart, 4), charger: make(chan *gen3CurrentReplay, 1)}
	factory.battery.windows = append(factory.battery.windows, factory.battery.windows...)
	configs := []life.InstanceConfig{}
	for _, config := range []semdriver.Config{sun, emma, charger, growatt} {
		configs = append(configs, life.InstanceConfig{Driver: modbusKind, Instance: semdriver.InstanceKey(config.Instance), Enabled: true, Config: config})
	}
	host, err := runtime.OpenHost(startup, life.Installation{Key: "installation.test", Bridge: "bridge.test", StateDir: t.TempDir(), Instances: configs}, managedHostOptions(startup, 118), factory)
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
	sessions := make(map[semdriver.InstanceKey]semdriver.Session)
	for range configs {
		select {
		case start := <-factory.started:
			if start.err != nil {
				select {
				case peerErr := <-emmaServed:
					t.Logf("Huawei peer: %v", peerErr)
				default:
				}
				t.Fatalf("%s start: %v", start.name, start.err)
			}
			sessions[start.name] = start.session
		case <-startup.Done():
			t.Fatal(startup.Err())
		}
	}
	cancelStartup()
	// All owners have started. Every check and every invocation has its own
	// bound: a request carries its caller's deadline, so one shared bound that
	// the earlier steps had used up would refuse the last invocation as late.
	assertManagedHostObservations(t, managedStepContext(t), sessions[semdriver.InstanceKey(sun.Instance)])
	mixedRequireFacts(t, managedStepContext(t), sessions[semdriver.InstanceKey(emma.Instance)], "storage.state.soc", "pv.system.active_power")
	mixedRequireFacts(t, managedStepContext(t), sessions[semdriver.InstanceKey(growatt.Instance)], "storage.state.soc")
	mixedRequireFacts(t, managedStepContext(t), sessions[semdriver.InstanceKey(charger.Instance)], "evse.limit.allocated_current", "evse.limit.configured_current")
	chargerEndpoint := <-factory.charger
	assertManagedMixedOperations(t, sessions, sun, emma, charger, chargerEndpoint)
	assertDetachedChargerReadback(t, managedStepContext(t), host, sessions[semdriver.InstanceKey(charger.Instance)], chargerEndpoint)
	assertManagedGrowattRefresh(t, managedStepContext(t), host, sessions[semdriver.InstanceKey(growatt.Instance)], factory.battery)
	served := managedStepContext(t)
	select {
	case err := <-emmaServed:
		if err != nil {
			t.Fatal(err)
		}
	case <-served.Done():
		t.Fatal(served.Err())
	}
}

func assertManagedGrowattRefresh(t *testing.T, ctx context.Context, host *runtime.Runtime, session semdriver.Session, endpoint *recordedGrowattEndpoint) {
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
	entries, err := cut.List(ctx, session.Native().Root(), tree.Page{Size: 64})
	if err != nil {
		t.Fatal(err)
	}
	var method tree.MethodRef
	for _, entry := range entries.Entries {
		key, err := tree.ParseKey(string(entry.Ref))
		if err != nil || key.Facet != tree.KeywordMethods || key.Domain != tree.KeywordNative {
			continue
		}
		if _, local, err := tree.ParseNativeSegment(key.Segment); err == nil && local == "observe-growatt-storage" {
			method = entry.Ref
			break
		}
	}
	prepared, err := host.Prepare(ctx, cut.ID(), method, tree.Input{Encoded: []byte("{}")})
	if err != nil || endpoint.reads != 7 {
		t.Fatalf("prepare=%+v err=%v reads=%d", prepared, err, endpoint.reads)
	}
	receipt, err := host.Invoke(ctx, prepared)
	if err != nil {
		t.Fatal(err)
	}
	outcome, err := host.Outcome(ctx, receipt.ID)
	if err != nil || outcome.Error != "" || !json.Valid(outcome.Native) || endpoint.reads != 14 {
		t.Fatalf("outcome=%+v err=%v reads=%d", outcome, err, endpoint.reads)
	}
}

func assertManagedMixedOperations(t *testing.T, sessions map[semdriver.InstanceKey]semdriver.Session, sun, emma, charger semdriver.Config, endpoint *gen3CurrentReplay) {
	t.Helper()
	assertManagedSunSpecPVSetting(t, managedStepContext(t), sessions[semdriver.InstanceKey(sun.Instance)])
	for _, op := range []semreg.DefinitionID{"storage.operation.set_charge_limit", "storage.operation.set_discharge_limit"} {
		assertManagedWattSetting(t, managedStepContext(t), sessions[semdriver.InstanceKey(sun.Instance)], op)
		assertManagedWattSetting(t, managedStepContext(t), sessions[semdriver.InstanceKey(emma.Instance)], op)
	}
	for _, op := range []semreg.DefinitionID{"pv.operation.set_active_power_limit", "pv.operation.set_export_limit"} {
		assertManagedWattSetting(t, managedStepContext(t), sessions[semdriver.InstanceKey(emma.Instance)], op)
	}
	chargerSession := sessions[semdriver.InstanceKey(charger.Instance)]
	stamp, err := chargerSession.Prepare(nil)
	if err != nil {
		t.Fatal(err)
	}
	// The cut and the request share one bound, taken now.
	ctx := managedStepContext(t)
	cut, err := chargerSession.SemanticInput().Capture(ctx, semdriver.Filter{Assets: []semreg.AssetID{stamp.AssetID}})
	if err != nil {
		t.Fatal(err)
	}
	result := invokeChargerSetting(t, ctx, chargerSession, cut, "8")
	if result.KernelOutcome != operation.OutcomeApplied || endpoint.writes.Load() != 1 {
		t.Fatalf("mixed host charger setting did not confirm one native write: %+v", result)
	}
}

func mixedHuaweiBatteryReplay(t *testing.T) []huaweiExchange {
	t.Helper()
	const unit = batteryReplayUnit
	script := catalogBatteryReplay(t, emmaBatteryIdentityReplay())
	settings := append([]huaweiExchange(nil), script[len(script)-4:]...)
	script = append(script[:len(script)-4], dongleWords(unit, 40126, 0, 5000), dongleWords(unit, 47416, 0, 5000))
	script = append(script, settings...)
	return append(script,
		huaweiExchange{unit, []byte{16, 0x9c, 0xbe, 0, 2, 4, 0, 0, 0x11, 0x94}, []byte{16, 0x9c, 0xbe, 0, 2}},
		dongleWords(unit, 40126, 0, 4500),
		huaweiExchange{unit, []byte{16, 0xb9, 0x37, 0, 1, 2, 0, 6}, []byte{16, 0xb9, 0x37, 0, 1}},
		huaweiExchange{unit, []byte{16, 0xb9, 0x38, 0, 2, 4, 0, 0, 0x11, 0x94}, []byte{16, 0xb9, 0x38, 0, 2}},
		dongleWords(unit, 47415, 6),
		dongleWords(unit, 47416, 0, 4500),
	)
}

func mixedRequireFacts(t *testing.T, ctx context.Context, session semdriver.Session, want ...semreg.DefinitionID) {
	t.Helper()
	stamp, err := session.Prepare(nil)
	if err != nil {
		t.Fatal(err)
	}
	filter := semdriver.Filter{Assets: []semreg.AssetID{stamp.AssetID}}
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		cut, err := session.SemanticInput().Capture(ctx, filter)
		if err != nil {
			t.Fatal(err)
		}
		have := make(map[semreg.DefinitionID]bool)
		for _, snap := range cut.Snapshots {
			for _, fact := range snap.Facts {
				if len(fact.Candidates) > 0 {
					have[fact.Key.FactID] = true
				}
			}
		}
		complete := true
		for _, id := range want {
			complete = complete && have[id]
		}
		if complete {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("no publication for required facts %v, observed %v", want, have)
		case <-ticker.C:
		}
	}
}

func mixedReplayListener(t *testing.T) net.Listener {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	return listener
}

func mixedReplayTransport(t *testing.T, listener net.Listener) json.RawMessage {
	t.Helper()
	body, err := json.Marshal(tcpOperand{Endpoint: "tcp://" + listener.Addr().String(), DialTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func chargerSettingReplayConfig(t *testing.T) semdriver.Config {
	t.Helper()
	config := gen3CurrentTestConfig(t)
	var opts factoryOptions
	if err := json.Unmarshal(config.Options, &opts); err != nil {
		t.Fatal(err)
	}
	hsc := opts.TeslaHSC
	// Use a single background sample while the fixture invokes each selected
	// owner. The Gen3 setting itself still performs the on-demand readback.
	hsc.Charger.PollInterval = time.Hour
	hsc.Charger.Windows[tesla.FC100OperationWCGetProvisional] = tesla.Gen3ReadWindow{Freshness: 3 * time.Minute, Retention: 6 * time.Minute}
	hsc.Freshness.FreshForNS, hsc.Freshness.RetainForNS = "180000000000", "360000000000"
	var err error
	config.Options, err = json.Marshal(map[string]*gen3Options{"tesla_gen3_hsc": hsc})
	if err != nil {
		t.Fatal(err)
	}
	return config
}

func mixedReplayEMMA(t *testing.T, listener net.Listener) semdriver.Config {
	t.Helper()
	policy := semreg.FreshnessPolicy{PolicyID: "test.emma", Version: "1.0.0", FreshForNS: "60000000000", RetainForNS: "120000000000", MaxWallUncertaintyNS: "0"}
	cfg, err := json.Marshal(tcpOptions{Label: "emma-a", Family: "huawei.emma", Units: []uint8{3},
		PV:            &pvOptions{System: "solar-east", Freshness: policy},
		HuaweiStorage: &huaweiStorageOptions{System: "storage-east", Batteries: []huaweiBatteryOption{{Unit: 3, Battery: "battery-east"}}, Freshness: policy},
	})
	if err != nil {
		t.Fatal(err)
	}
	return semdriver.Config{Instance: "emma-a", Enabled: true, Transport: mixedReplayTransport(t, listener), Options: cfg}
}

type mixedReplayFactory struct {
	*Factory
	battery *recordedGrowattEndpoint
	started chan mixedStart
	charger chan *gen3CurrentReplay
}
type mixedStart struct {
	name    semdriver.InstanceKey
	session semdriver.Session
	err     error
}
type mixedStartObserver struct {
	semdriver.Instance
	name    semdriver.InstanceKey
	started chan mixedStart
}

func (f mixedReplayFactory) Construct(ctx context.Context, plan semdriver.InstancePlan) (semdriver.Instance, error) {
	instance, err := f.Factory.Construct(ctx, plan)
	if err != nil {
		return nil, err
	}
	switch parsed := instance.(type) {
	case *gen3Instance:
		parsed.open = func(cfg modbus.RTUProductionConfig) (tesla.Gen3ReadEndpoint, error) {
			endpoint, err := openChargerCurrentReplay(cfg)
			if err == nil && f.charger != nil {
				f.charger <- endpoint.(*gen3CurrentReplay)
			}
			return endpoint, err
		}
	case *huaweiInstance:
		now := time.Now()
		provider, err := huawei.NewEMMAReadOnlyProvider(huawei.ProviderConfig{
			Source: string(plan.Instance), AllowedUnits: []uint8{3},
			Clock: func() time.Time { return now },
			Wait:  func(ctx context.Context, gap time.Duration) error { now = now.Add(gap); return ctx.Err() },
		})
		if err != nil {
			return nil, err
		}
		parsed.provider = hostTimedProvider{provider}
	case *growattInstance:
		parsed.open = func(cfg modbus.RTUProductionConfig) (growattEndpoint, error) {
			f.battery.admission = cfg.Admission
			return f.battery, nil
		}
	}
	return mixedStartObserver{Instance: instance, name: plan.Instance, started: f.started}, nil
}
func (i mixedStartObserver) Start(ctx context.Context, session semdriver.Session) error {
	err := i.Instance.Start(ctx, session)
	i.started <- mixedStart{name: i.name, session: session, err: err}
	return err
}

func assertDetachedChargerReadback(t *testing.T, ctx context.Context, host *runtime.Runtime, session semdriver.Session, endpoint *gen3CurrentReplay) {
	t.Helper()
	before := endpoint.requests.Load()
	cut, err := host.Cut(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := cut.Close(); err != nil {
			t.Error(err)
		}
	}()
	root := session.Native().Root()
	nodes, err := cut.List(ctx, root, tree.Page{Size: 64, Filter: tree.Filter{Kind: tree.EntryNode, Contract: "modbus.evse.charger/v1"}})
	if err != nil || len(nodes.Entries) != 1 {
		t.Fatalf("Gen3 native roots = %+v, %v", nodes, err)
	}
	path, err := tree.ParseNodePath(string(nodes.Entries[0].Ref))
	if err != nil {
		t.Fatal(err)
	}
	node := semdriver.NodeRef{Bridge: root.Bridge, ID: path.NodeID()}
	members, err := cut.List(ctx, node, tree.Page{Size: 64, Filter: tree.Filter{Schema: "modbus.evse.charger.payload/v1"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range members.Entries {
		if entry.Local != string(reader.SlotProvisionalReadback) {
			continue
		}
		got, err := cut.Read(ctx, entry.Ref, tree.ReadOptions{})
		if err != nil {
			t.Fatal(err)
		}
		var payload reader.NamespaceMember
		if err := json.Unmarshal(got.Encoded, &payload); err != nil {
			t.Fatal(err)
		}
		if !payload.Present || payload.Payload == nil || payload.Receipt == nil ||
			!bytes.Equal(*payload.Payload, provisionalReadbackPayload(8)) || endpoint.requests.Load() != before {
			t.Fatalf("Gen3 retained readback = %+v, request count %d (want %d)", payload, endpoint.requests.Load(), before)
		}
		return
	}
	t.Fatal("Gen3 provisional readback was absent from the instance namespace")
}
