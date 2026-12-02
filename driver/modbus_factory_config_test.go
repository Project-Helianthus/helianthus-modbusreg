package driver

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func TestPlanModbusPreservesResolvedTCPOptions(t *testing.T) {
	config := semdriver.Config{
		Instance:  "logger-west",
		Enabled:   true,
		Transport: json.RawMessage(`{"endpoint":"tcp://192.0.2.9:502","dial_timeout":2000000000}`),
		Options: json.RawMessage(`{"label":"west","family":"huawei.smartlogger","units":[1,4],
			"pacing":{"gap":1,"settle":2,"cycle":3,"backoff_floor":4,"backoff_ceiling":5}}`),
	}
	factory := new(Factory)
	plans, err := factory.Plan(config)
	if err != nil {
		t.Fatal(err)
	}
	plan := plans[0]
	resolved := factory.planned[plan.Instance].tcp
	if plan.Instance != "logger-west" || len(plan.Transports) != 1 || plan.Transports[0].LinkNodeSlot != "west" {
		t.Fatalf("unexpected plan: %+v", plan)
	}
	if resolved.tcp.DialTimeout != 2*time.Second || resolved.options.Pacing.BackoffCeiling != 5 ||
		len(resolved.options.Units) != 2 || resolved.options.Units[1] != 4 {
		t.Fatal("configured timeout, pacing or routed units changed")
	}
}

func TestPlanModbusRejectsNestedAndUnknownConfiguration(t *testing.T) {
	for _, transport := range []string{
		`{"endpoints":[{"endpoint":"tcp://192.0.2.9:502"}]}`,
		`{"endpoint":"tcp://192.0.2.9:502","dial_timeout":2000000000}{}`,
	} {
		_, err := new(Factory).Plan(semdriver.Config{
			Instance:  "default",
			Enabled:   true,
			Transport: json.RawMessage(transport),
			Options:   json.RawMessage(`{"label":"default","family":"sunspec"}`),
		})
		if err == nil {
			t.Fatal("invalid transport was accepted")
		}
	}
}

func TestFactoryKeepsInstancePlansIndependent(t *testing.T) {
	factory := new(Factory)
	config := growattTestConfig()
	for _, name := range []string{"battery-east", "battery-west", "battery-north"} {
		config.Instance = name
		plans, err := factory.Plan(config)
		if err != nil {
			t.Fatal(err)
		}
		plan := plans[0]
		altered := plan
		altered.Transports = append([]semdriver.TransportClaim(nil), plan.Transports...)
		altered.Transports[0].ConfigKey = "/unconfigured"
		if _, err := factory.Construct(context.Background(), altered); err == nil {
			t.Fatal("modified transport claim was accepted")
		}
		instance, err := factory.Construct(context.Background(), plan)
		if err != nil {
			t.Fatal(err)
		}
		if instance.(*growattInstance).instance != semdriver.InstanceKey(name) {
			t.Fatalf("constructed another configured instance: %+v", plan)
		}
	}
	config.Instance, config.Enabled = "battery-disabled", false
	plans, err := factory.Plan(config)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := factory.Construct(context.Background(), plans[0]); err == nil {
		t.Fatal("disabled instance was constructed")
	}
}

func TestEndpointConfigPreservesBothGatewayProfiles(t *testing.T) {
	resolved := resolvedTCP{tcp: tcpOperand{Endpoint: "tcp://192.0.2.9:502", DialTimeout: time.Second}}
	legacy, err := resolved.endpointConfig()
	if err != nil {
		t.Fatal(err)
	}
	if legacy.PoolLimits.Connection.MaxInFlight != 4 || legacy.SchedulerLimits.MaxInFlightRequests != 4 ||
		legacy.Backoff.Floor != time.Second || legacy.Backoff.Ceiling != 30*time.Second {
		t.Fatal("legacy endpoint limits changed")
	}
	resolved.options.Pacing = &tcpPacing{BackoffFloor: 2 * time.Second, BackoffCeiling: 5 * time.Second}
	paced, err := resolved.endpointConfig()
	if err != nil {
		t.Fatal(err)
	}
	if paced.PoolLimits.Connection.MaxInFlight != 1 || paced.SchedulerLimits.MaxInFlightRequests != 1 ||
		paced.SchedulerLimits.SharedBurstSlots != 1 || paced.Backoff.Floor != 2*time.Second || paced.Backoff.Ceiling != 5*time.Second {
		t.Fatal("configured paced endpoint limits changed")
	}
}
