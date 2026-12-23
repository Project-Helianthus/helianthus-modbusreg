package driver

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-modbusreg/huawei"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/life"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func TestManagedHuaweiBatterySettingsReachTheDocumentedCard(t *testing.T) {
	for _, path := range []struct {
		name, family string
		script       func() []huaweiExchange
	}{
		{name: "emma", family: "huawei.emma", script: emmaBatteryIdentityReplay},
		{name: "smartlogger", family: "huawei.smartlogger", script: smartLoggerBatteryIdentityReplay},
	} {
		t.Run(path.name, func(t *testing.T) {
			testManagedHuaweiBatterySettings(t, path.name, path.family, catalogBatteryReplay(t, path.script()))
		})
	}
}

func testManagedHuaweiBatterySettings(t *testing.T, name, family string, script []huaweiExchange) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), managedHostTestTimeout)
	defer cancel()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	config := semdriver.Config{Instance: name, Enabled: true, Transport: mixedReplayTransport(t, listener), Options: json.RawMessage(fmt.Sprintf(`{
  "label":%q,"family":%q,"units":[3],
  "huawei_storage":{"system":"storage-east","batteries":[{"unit":3,"battery":"battery-east"}],
    "freshness":{"policy_id":"test.storage","version":"1.0.0","fresh_for_ns":"60000000000","retain_for_ns":"120000000000","max_wall_uncertainty_ns":"0"}}
 }`, name, family))}
	served := make(chan error, 1)
	go func() {
		peer, err := listener.Accept()
		if err != nil {
			served <- err
			return
		}
		defer func() { _ = peer.Close() }()
		served <- serveHuaweiExchanges(peer, script)
	}()
	factory := batteryReplayFactory{Factory: new(Factory), started: make(chan startObservation, 1), provider: make(chan batteryReplayProvider, 1), name: name}
	host, err := runtime.OpenHost(ctx, life.Installation{Key: "installation.test", Bridge: "bridge.test", StateDir: t.TempDir(),
		Instances: []life.InstanceConfig{{Driver: modbusKind, Instance: semdriver.InstanceKey(name), Enabled: true, Config: config}},
	}, managedHostOptions(ctx, 118), factory)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = host.Close(context.Background()) }()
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
		assertManagedWattSetting(t, managedStepContext(t), start.session, "storage.operation.set_charge_limit")
		assertManagedWattSetting(t, managedStepContext(t), start.session, "storage.operation.set_discharge_limit")
	case err := <-served:
		t.Fatalf("wire replay ended before activation: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err := <-served; err != nil {
		t.Fatal(err)
	}
}

type batteryReplayProvider interface {
	LastComplete() (huawei.ProviderCycle, bool)
}

// hostTimedProvider stamps a finished cycle with the clock of the host, as the
// real provider does. The clock of a replay provider skips the pacing waits and
// runs ahead, and no receipt of a device is later than the clock of its host.
type hostTimedProvider struct{ huaweiReadProvider }

func (p hostTimedProvider) Refresh(ctx context.Context) (huawei.ProviderCycle, error) {
	cycle, err := p.huaweiReadProvider.Refresh(ctx)
	cycle.CompletedAt = time.Now()
	return cycle, err
}

type batteryReplayFactory struct {
	*Factory
	started  chan startObservation
	provider chan batteryReplayProvider
	name     string
}

func (f batteryReplayFactory) Construct(ctx context.Context, plan semdriver.InstancePlan) (semdriver.Instance, error) {
	instance, err := f.Factory.Construct(ctx, plan)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	options := huawei.ProviderConfig{
		Source: f.name, AllowedUnits: []uint8{3},
		Clock: func() time.Time { return now },
		Wait:  func(ctx context.Context, gap time.Duration) error { now = now.Add(gap); return ctx.Err() },
	}
	huaweiInstance := instance.(*huaweiInstance)
	if f.name == "emma" {
		provider, err := huawei.NewEMMAReadOnlyProvider(options)
		if err != nil {
			return nil, err
		}
		huaweiInstance.provider = hostTimedProvider{provider}
		f.provider <- provider
	} else {
		provider, err := huawei.NewSmartLoggerReadOnlyProvider(options)
		if err != nil {
			return nil, err
		}
		huaweiInstance.provider = hostTimedProvider{provider}
		f.provider <- provider
	}
	return inspectedInstance{Instance: instance, started: f.started}, nil
}

const (
	batteryReplayUnit     byte = 3
	batteryReplayModel         = "SUN2000-12K-MAP0"
	batteryReplaySoftware      = "V200R024C00SPC100"
)

func emmaBatteryIdentityReplay() []huaweiExchange {
	script := emmaSiteWireReplay()
	self := "1=EMMA-A01;2=V100R025C00SPC102;5=0;8=HEMS"
	child := "1=" + batteryReplayModel + ";5=3;8=SUN2000"
	script[3].response = dongleReplayPage(3, 3, []byte{0x87, 1, 2}, dongleIdentityObject(0x88, self), dongleIdentityObject(0x89, child))
	return script
}

func smartLoggerBatteryIdentityReplay() []huaweiExchange {
	const software = "V300R023C10SPC620"
	self := "1=Smart Logger;2=" + software + ";5=0;8=SmartLogger"
	child := "1=" + batteryReplayModel + ";2=" + batteryReplaySoftware + ";5=3;8=SUN2000"
	return []huaweiExchange{
		dongleWords(0, 65521, 7),
		{0, []byte{0x2b, 0x0e, 3, 0x87}, dongleReplayPage(3, 3, []byte{0x87, 1, 2}, dongleIdentityObject(0x88, self), dongleIdentityObject(0x89, child))},
		dongleWords(0, 65521, 7),
		{0, []byte{0x2b, 0x0e, 1, 0}, dongleReplayPage(1, 1, dongleIdentityObject(0, "HUAWEI"), dongleIdentityObject(1, "Smart Logger"), dongleIdentityObject(2, software))},
		dongleWords(0, 40521, 0, 100, 0, 200, 0, 300),
		dongleWords(0, 40560, 0, 400, 0, 500),
	}
}

func catalogBatteryReplay(t *testing.T, script []huaweiExchange) []huaweiExchange {
	t.Helper()
	const unit = batteryReplayUnit
	script = append(script, dongleText(unit, 30000, batteryReplayModel), dongleWords(unit, 30070, 1006), dongleText(unit, 30050, batteryReplaySoftware), dongleText(unit, 30035, batteryReplaySoftware))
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
