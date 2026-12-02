package driver

import (
	"context"
	"encoding/json"
	"net"
	"sync/atomic"
	"testing"
	"time"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/life"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func TestManagedFactoryRunsMixedFamiliesOnOneHost(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	sunListener, emmaListener := mixedReplayListener(t), mixedReplayListener(t)
	sun := sunSpecTestConfig(mixedReplayTransport(t, sunListener))
	sun.Options = extendTestRetention(t, sun.Options)
	emma := mixedReplayEMMA(t, emmaListener)
	charger := gen3CurrentTestConfig(t)
	growatt := growattTestConfig()

	sunImage := sunSpecStorageTestImage(t)
	go func() {
		peer, err := sunListener.Accept()
		if err != nil {
			return
		}
		defer peer.Close()
		var count atomic.Int32
		serveSunSpecRegisters(peer, sunImage, &count)
	}()
	emmaServed := make(chan error, 1)
	go func() {
		peer, err := emmaListener.Accept()
		if err != nil {
			emmaServed <- err
			return
		}
		defer peer.Close()
		emmaServed <- serveHuaweiExchanges(peer, emmaSiteWireReplay())
	}()
	factory := mixedReplayFactory{Factory: new(Factory), battery: growattTestEndpoint(t), started: make(chan mixedStart, 4)}
	configs := []life.InstanceConfig{}
	for _, config := range []semdriver.Config{sun, emma, charger, growatt} {
		configs = append(configs, life.InstanceConfig{Driver: modbusKind, Instance: semdriver.InstanceKey(config.Instance), Enabled: true, Config: config})
	}
	host, err := runtime.OpenHost(ctx, life.Installation{Key: "installation.test", Bridge: "bridge.test", StateDir: t.TempDir(), Instances: configs}, runtime.HostOptions{RetainedObservationCapacity: 118}, factory)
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
	sessions := make(map[semdriver.InstanceKey]semdriver.Session)
	for range configs {
		select {
		case start := <-factory.started:
			if start.err != nil {
				t.Fatalf("%s start: %v", start.name, start.err)
			}
			sessions[start.name] = start.session
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	if err := <-emmaServed; err != nil {
		t.Fatal(err)
	}
	assertManagedHostObservations(t, ctx, sessions[semdriver.InstanceKey(sun.Instance)])
	mixedRequireFacts(t, ctx, sessions[semdriver.InstanceKey(emma.Instance)], "storage.state.soc", "pv.system.active_power")
	mixedRequireFacts(t, ctx, sessions[semdriver.InstanceKey(growatt.Instance)], "storage.state.soc")
	mixedRequireFacts(t, ctx, sessions[semdriver.InstanceKey(charger.Instance)], "evse.limit.allocated_current", "evse.limit.configured_current")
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

func mixedReplayEMMA(t *testing.T, listener net.Listener) semdriver.Config {
	t.Helper()
	policy := semreg.FreshnessPolicy{PolicyID: "test.emma", Version: "1.0.0", FreshForNS: "60000000000", RetainForNS: "120000000000", MaxWallUncertaintyNS: "0"}
	cfg, err := json.Marshal(tcpOptions{Label: "emma-a", Family: "huawei.emma", Units: []uint8{3},
		PV:            &pvOptions{System: "solar-east", Freshness: policy},
		HuaweiStorage: &huaweiStorageOptions{EMMASite: "battery-east", Freshness: policy},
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
		parsed.open = openChargerCurrentReplay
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
