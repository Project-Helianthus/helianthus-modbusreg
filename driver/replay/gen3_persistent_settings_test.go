package replay

import (
	"encoding/json"
	"testing"

	"github.com/Project-Helianthus/helianthus-modbusreg/driver"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func TestManagedWallConnectorRefusesPersistentSettingsAtPlan(t *testing.T) {
	config := semdriver.Config{
		Instance:  "evse-east",
		Enabled:   true,
		Transport: json.RawMessage(`{"serial_path":"testdata/unused-serial-endpoint"}`),
		Options: json.RawMessage(`{
			"tesla_gen3_hsc": {
				"evse": "evse-east",
				"connector": "connector-east",
				"charger": {
					"Endpoint": "charger-east",
					"Node": 1,
					"Version": "26.34.0",
					"ResponseTimeout": 10000000,
					"MaxResponseDelay": 10000000,
					"MaxQuiescence": 100000000,
					"PollInterval": 1000000000,
					"AcquisitionDeadline": 1000000000,
					"ActivationTimeout": 200000000,
					"MaxAttempts": 1,
					"Operations": ["wc.get_provisional"],
					"Windows": {
						"wc.get_provisional": {"Freshness": 1000000000, "Retention": 2000000000},
						"wc.configure_settings": {"Freshness": 1000000000, "Retention": 2000000000}
					},
					"ProvisionalReadbackQualified": true,
					"PersistentIdentityCapacity": 3,
					"PersistentSettingsQualified": true
				},
				"activation": {"max_echoes": 2, "turnaround_budget": 30000000, "max_capture": 100},
				"freshness": {
					"policy_id": "test.evse", "version": "1.0.0",
					"fresh_for_ns": "60000000000", "retain_for_ns": "120000000000",
					"max_wall_uncertainty_ns": "0"
				}
			}
		}`),
	}

	// Plan is side-effect-free. The refusal must leave no plan for the host to
	// construct and start, where the endpoint would be opened and used.
	plans, err := new(driver.Factory).Plan(config)
	const reason = "Gen3 persistent current requires owner qualification of omitted settings fields"
	if err == nil || err.Error() != reason {
		t.Fatalf("Plan error = %v, want %q", err, reason)
	}
	if len(plans) != 0 {
		t.Fatalf("Plan returned instances after refusing persistent settings: %+v", plans)
	}
}
