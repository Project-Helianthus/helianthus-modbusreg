package replay

import (
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-modbusreg/driver"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// wallConnectorConfig is one managed charger with the persistent setting.
func wallConnectorConfig(t *testing.T, path, endpoint, version, evse, connector string, node byte) semdriver.Config {
	t.Helper()
	window := map[string]time.Duration{"Freshness": time.Minute, "Retention": 2 * time.Minute}
	return semdriver.Config{Instance: "charger", Enabled: true,
		Transport: replayJSON(t, map[string]string{"serial_path": path}),
		Options: replayJSON(t, map[string]any{"tesla_gen3_hsc": map[string]any{
			"evse": evse, "connector": connector, "freshness": replayFreshness(),
			"graph":      map[string]any{"station": "station", "evse": evse, "connectors": []any{map[string]string{"label": connector, "slot": "1"}}},
			"activation": map[string]any{"max_echoes": 2, "turnaround_budget": 30 * time.Millisecond, "max_capture": 100},
			"charger": map[string]any{"Endpoint": endpoint, "Node": node, "Version": version,
				"ResponseTimeout": 2 * time.Second, "MaxResponseDelay": 20 * time.Millisecond, "MaxQuiescence": 250 * time.Millisecond,
				"PollInterval": time.Hour, "AcquisitionDeadline": 10 * time.Second, "ActivationTimeout": time.Second, "MaxAttempts": 1,
				"Operations":                  []string{"wc.get_provisional"},
				"Windows":                     map[string]any{"wc.get_provisional": window, "wc.configure_settings": window},
				"PersistentIdentityCapacity":  4,
				"PersistentSettingsQualified": true},
		}})}
}

// No member of the configuration refuses the persistent setting when the
// instance is planned. The session replays start such an instance.
func TestManagedWallConnectorPlansThePersistentSetting(t *testing.T) {
	for _, version := range []string{"24.44.3", "wc3_24_44_3", "26.34.0", "26.42.0", "27.0.0"} {
		config := wallConnectorConfig(t, "testdata/unused-serial-endpoint", "charger-east", version, "evse-east", "connector-east", 16)
		// The serial path is made absolute as a host's would be; planning opens
		// nothing.
		config.Transport = replayJSON(t, map[string]string{"serial_path": "/dev/unused-serial-endpoint"})
		plans, err := new(driver.Factory).Plan(config)
		if err != nil || len(plans) != 1 {
			t.Fatalf("%s: %d instances, %v", version, len(plans), err)
		}
	}
}
