package driver_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-modbusreg/driver"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/life"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func startupConfig(family, units string, extra string) semdriver.Config {
	endpoint := net.JoinHostPort(net.IPv4(192, 0, 2, 1).String(), "502")
	return semdriver.Config{
		Instance: "paced", Enabled: true,
		Transport: startupTransport("tcp://"+endpoint, 2*time.Second),
		Options:   json.RawMessage(`{"label":"paced","family":"` + family + `","units":` + units + extra + `}`),
	}
}

func startupTransport(endpoint string, dial time.Duration) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{"endpoint":%q,"dial_timeout":%d}`, endpoint, dial))
}

func requireStartupBudget(t *testing.T, factory *driver.Factory, config semdriver.Config, cleanup time.Duration) time.Duration {
	t.Helper()
	budget, err := factory.StartupRequirement(config, cleanup)
	if err != nil {
		t.Fatal(err)
	}
	return budget
}

func TestFactoryStartupRequirement(t *testing.T) {
	factory := new(driver.Factory)
	for _, family := range []string{"huawei.sdongle", "huawei.smartlogger"} {
		t.Run(family, func(t *testing.T) {
			one := requireStartupBudget(t, factory, startupConfig(family, `[1]`, ""), time.Second)
			two := requireStartupBudget(t, factory, startupConfig(family, `[1,7]`, ""), time.Second)
			if one <= 30*time.Second || two <= one {
				t.Fatalf("requirements with one and two routes = %v, %v", one, two)
			}
		})
	}
	config := startupConfig("huawei.sdongle", `[1]`, "")
	base := requireStartupBudget(t, factory, config, time.Second)
	if budget := requireStartupBudget(t, factory, config, 2*time.Second); budget-base != time.Second {
		t.Fatalf("extra cleanup time changed the requirement by %v", budget-base)
	}
	paced := startupConfig("huawei.sdongle", `[1]`, `,"pacing":{"gap":5000000000,"settle":3000000000,"cycle":300000000000,"backoff_floor":1000000000,"backoff_ceiling":5000000000}`)
	if budget := requireStartupBudget(t, factory, paced, time.Second); budget-base != 3*time.Second {
		t.Fatalf("settle changed the requirement by %v", budget-base)
	}
	wide := startupConfig("huawei.sdongle", `[1]`, `,"pacing":{"gap":7000000000,"settle":3000000000,"backoff_floor":1000000000,"backoff_ceiling":5000000000}`)
	if budget := requireStartupBudget(t, factory, wide, time.Second); budget <= base+3*time.Second {
		t.Fatalf("longer transport gap left the requirement at %v (base %v)", budget, base)
	}
	for _, sample := range []struct {
		units string
		extra time.Duration
	}{{`[1]`, 15 * time.Second}, {`[1,7]`, 25 * time.Second}} {
		formed := startupConfig("huawei.sdongle", sample.units, "")
		explicit := startupConfig("huawei.sdongle", sample.units, `,"pv":{"system":"solar"}`)
		budget := requireStartupBudget(t, factory, explicit, time.Second)
		withoutReads := requireStartupBudget(t, factory, formed, time.Second)
		if budget-withoutReads != sample.extra {
			t.Fatalf("explicit PV for %s changed the requirement by %v, want %v", sample.units, budget-withoutReads, sample.extra)
		}
	}
	var transport struct{ Endpoint string }
	if err := json.Unmarshal(config.Transport, &transport); err != nil {
		t.Fatal(err)
	}
	config.Transport = startupTransport(transport.Endpoint, 9*time.Second)
	if budget := requireStartupBudget(t, factory, config, time.Second); budget-base != 7*time.Second {
		t.Fatalf("extra dial time changed the requirement by %v", budget-base)
	}
	config.Enabled = false
	if budget := requireStartupBudget(t, factory, config, 0); budget != 0 {
		t.Fatalf("disabled instance requirement = %v", budget)
	}
	for _, family := range []string{"sunspec", "huawei.emma"} {
		if budget := requireStartupBudget(t, factory, startupConfig(family, `[1]`, ""), 0); budget != 0 {
			t.Fatalf("%s requirement = %v", family, budget)
		}
	}
}

func TestFactoryStartupRequirementRejectsInvalidInputs(t *testing.T) {
	valid := startupConfig("huawei.sdongle", `[1]`, "")
	base := requireStartupBudget(t, new(driver.Factory), valid, time.Second)
	withTransport := func(transport json.RawMessage) semdriver.Config {
		config := valid
		config.Transport = transport
		return config
	}
	for _, tc := range []struct {
		name    string
		config  semdriver.Config
		cleanup time.Duration
	}{
		{"no cleanup", valid, 0},
		{"negative cleanup", valid, -1},
		{"cleanup overflow", valid, math.MaxInt64},
		{"setting-read overflow", startupConfig("huawei.sdongle", `[1]`, `,"pv":{"system":"solar"}`), math.MaxInt64 - base + time.Second},
		{"reserved route", startupConfig("huawei.sdongle", `[100]`, ""), time.Second},
		{"duplicate routes", startupConfig("huawei.smartlogger", `[1,1]`, ""), time.Second},
		{"out of range route", startupConfig("huawei.smartlogger", `[248]`, ""), time.Second},
		{"no dongle routes", startupConfig("huawei.sdongle", `[]`, ""), time.Second},
		{"negative gap", startupConfig("huawei.sdongle", `[1]`, `,"pacing":{"gap":-1}`), time.Second},
		{"negative settle", startupConfig("huawei.sdongle", `[1]`, `,"pacing":{"settle":-1}`), time.Second},
		{"negative cycle", startupConfig("huawei.sdongle", `[1]`, `,"pacing":{"cycle":-1}`), time.Second},
		{"negative backoff floor", startupConfig("huawei.sdongle", `[1]`, `,"pacing":{"backoff_floor":-1}`), time.Second},
		{"negative backoff ceiling", startupConfig("huawei.sdongle", `[1]`, `,"pacing":{"backoff_ceiling":-1}`), time.Second},
		{"gap overflow", startupConfig("huawei.sdongle", `[1]`, fmt.Sprintf(`,"pacing":{"gap":%d,"backoff_floor":1000000000,"backoff_ceiling":5000000000}`, math.MaxInt64)), time.Second},
		{"settle overflow", startupConfig("huawei.sdongle", `[1]`, fmt.Sprintf(`,"pacing":{"settle":%d,"backoff_floor":1000000000,"backoff_ceiling":5000000000}`, math.MaxInt64)), time.Second},
		{"invalid endpoint", withTransport(startupTransport("tcp://inverter.invalid:502", time.Second)), time.Second},
		{"zero dial timeout", withTransport(startupTransport("tcp://"+net.JoinHostPort(net.IPv4(192, 0, 2, 1).String(), "502"), 0)), time.Second},
		{"dial overflow", withTransport(startupTransport("tcp://"+net.JoinHostPort(net.IPv4(192, 0, 2, 1).String(), "502"), math.MaxInt64)), time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			budget, err := new(driver.Factory).StartupRequirement(tc.config, tc.cleanup)
			var rejected semdriver.RejectedConfiguration
			if budget != 0 || !errors.As(err, &rejected) || !rejected.ConfigRejected() {
				t.Fatalf("requirement = %v, error = %v", budget, err)
			}
		})
	}
}

func TestFactoryStartupRequirementComposesWithHost(t *testing.T) {
	config := startupConfig("huawei.sdongle", `[1,7]`, "")
	factory := startupHostFactory{Factory: new(driver.Factory), started: make(chan error, 1)}
	budget := requireStartupBudget(t, factory.Factory, config, 2*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), budget+time.Minute)
	defer cancel()
	host, err := runtime.OpenHost(ctx, life.Installation{
		Key: "installation.test", Bridge: "bridge.test", StateDir: t.TempDir(),
		Instances: []life.InstanceConfig{{Driver: "modbusreg", Instance: semdriver.InstanceKey(config.Instance), Enabled: true, Config: config}},
	}, runtime.HostOptions{StartupBudget: budget}, factory)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := host.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	if err := host.Start(ctx); err != nil {
		t.Fatal(err)
	}
	wait, endWait := context.WithTimeout(ctx, 10*time.Second)
	defer endWait()
	if err := host.WaitInitial(wait); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-factory.started:
		if err != nil {
			t.Fatalf("host cancelled startup: %v", err)
		}
	case <-wait.Done():
		t.Fatal(wait.Err())
	}
}

type startupHostFactory struct {
	*driver.Factory
	started chan error
}

func (f startupHostFactory) Construct(ctx context.Context, plan semdriver.InstancePlan) (semdriver.Instance, error) {
	instance, err := f.Factory.Construct(ctx, plan)
	if err != nil {
		return nil, err
	}
	return startupHostInstance{Instance: instance, started: f.started}, nil
}

type startupHostInstance struct {
	semdriver.Instance
	started chan error
}

func (i startupHostInstance) Start(ctx context.Context, _ semdriver.Session) error {
	err := ctx.Err()
	i.started <- err
	return err
}
