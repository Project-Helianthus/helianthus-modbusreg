package driver

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"net"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-modbusreg/huawei"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/life"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func TestManagedEmmaBatterySettingsReachTheDocumentedCard(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	config := semdriver.Config{Instance: "emma-a", Enabled: true, Transport: mixedReplayTransport(t, listener), Options: json.RawMessage(`{
  "label":"emma-a","family":"huawei.emma","units":[3],
  "huawei_storage":{"system":"storage-east","batteries":[{"unit":3,"battery":"battery-east"}],
    "freshness":{"policy_id":"test.storage","version":"1.0.0","fresh_for_ns":"60000000000","retain_for_ns":"120000000000","max_wall_uncertainty_ns":"0"}}
 }`)}
	served := make(chan error, 1)
	script := emmaCatalogBatteryReplay(t)
	go func() {
		peer, err := listener.Accept()
		if err != nil {
			served <- err
			return
		}
		defer peer.Close()
		served <- serveHuaweiExchanges(peer, script)
	}()
	factory := emmaBatteryReplayFactory{Factory: new(Factory), started: make(chan startObservation, 1), provider: make(chan *huawei.EMMAReadOnlyProvider, 1)}
	host, err := runtime.OpenHost(ctx, life.Installation{Key: "installation.test", Bridge: "bridge.test", StateDir: t.TempDir(),
		Instances: []life.InstanceConfig{{Driver: modbusKind, Instance: "emma-a", Enabled: true, Config: config}},
	}, runtime.HostOptions{RetainedObservationCapacity: 118}, factory)
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close(context.Background())
	if err := host.Start(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case start := <-factory.started:
		if start.err != nil {
			t.Fatal(start.err)
		}
		cycle, complete := (<-factory.provider).LastComplete()
		if !complete || len(cycle.Children) != 1 || !huaweiBatteryPresent(cycle.Children[0].Reading) {
			t.Fatalf("MAP0 battery identity missing, complete %t, gateway %s, children %d", complete, cycle.Gateway.State, len(cycle.Children))
		}
		assertManagedWattSetting(t, ctx, start.session, "storage.operation.set_charge_limit")
		assertManagedWattSetting(t, ctx, start.session, "storage.operation.set_discharge_limit")
	case err := <-served:
		t.Fatalf("wire replay ended before activation: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err := <-served; err != nil {
		t.Fatal(err)
	}
}

type emmaBatteryReplayFactory struct {
	*Factory
	started  chan startObservation
	provider chan *huawei.EMMAReadOnlyProvider
}

func (f emmaBatteryReplayFactory) Construct(ctx context.Context, plan semdriver.InstancePlan) (semdriver.Instance, error) {
	instance, err := f.Factory.Construct(ctx, plan)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	provider, err := huawei.NewEMMAReadOnlyProvider(huawei.ProviderConfig{
		Source: "emma-a", AllowedUnits: []uint8{3},
		Clock: func() time.Time { return now },
		Wait:  func(ctx context.Context, gap time.Duration) error { now = now.Add(gap); return ctx.Err() },
	})
	if err != nil {
		return nil, err
	}
	instance.(*huaweiInstance).provider = provider
	f.provider <- provider
	return inspectedInstance{Instance: instance, started: f.started}, nil
}

func emmaCatalogBatteryReplay(t *testing.T) []huaweiExchange {
	t.Helper()
	const unit byte = 3
	const model = "SUN2000-12K-MAP0"
	const software = "V200R024C00SPC100"
	script := emmaSiteWireReplay()
	self := "1=EMMA-A01;2=V100R025C00SPC102;5=0;8=HEMS"
	child := "1=" + model + ";5=3;8=SUN2000"
	script[3].response = dongleReplayPage(3, 3, []byte{0x87, 1, 2}, dongleIdentityObject(0x88, self), dongleIdentityObject(0x89, child))
	script = append(script, dongleText(unit, 30000, model), dongleWords(unit, 30070, 1006), dongleText(unit, 30050, software), dongleText(unit, 30035, software))
	profiles, err := huawei.CatalogMonitoringProfiles()
	if err != nil {
		t.Fatal(err)
	}
	for _, profile := range profiles {
		if profile.Card() != "MA-V200" {
			continue
		}
		for _, step := range profile.Plan(unit) {
			words := make([]uint16, step.Quantity)
			if step.Offset == 37000 {
				words[0], words[3], words[4] = 2, 5120, 600
			}
			script = append(script, dongleWords(unit, step.Offset, words...))
		}
	}
	for _, offset := range []uint16{47247, 47249} {
		write := []byte{16, 0, 0, 0, 2, 4, 0, 0, 0x11, 0x94}
		binary.BigEndian.PutUint16(write[1:3], offset)
		script = append(script, huaweiExchange{unit, write, write[:5]}, dongleWords(unit, offset, 0, 4500))
	}
	return script
}
