package pv

import (
	"strings"
	"testing"

	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
)

func kindPolicy(id semreg.PolicyID) semreg.FreshnessPolicy {
	return semreg.FreshnessPolicy{PolicyID: id, Version: "1.0.0", FreshForNS: "1000", RetainForNS: "2000", MaxWallUncertaintyNS: "0"}
}

func TestEachValueKindTakesItsPolicyUnlessOneIsExplicit(t *testing.T) {
	byKind := FreshnessByKind{Telemetry: kindPolicy("test.telemetry"), Accumulator: kindPolicy("test.accumulator"), Status: kindPolicy("test.status")}
	for _, explicit := range []semreg.FreshnessPolicy{{}, kindPolicy("test.explicit")} {
		cfg := testConfig()
		cfg.Freshness, cfg.FreshnessByKind = explicit, byKind
		pub := publish(t, cfg, Input{SunSpec: []SunSpecUnit{{Unit: 1, Snapshot: chain(t, 1, std(t, "Maker", "Model", "SN-1")...)}}})
		seen := map[semreg.PolicyID]bool{}
		for _, fact := range pub.Facts {
			id := string(fact.Candidate.Key.FactID)
			want := byKind.Telemetry
			switch {
			case explicit != (semreg.FreshnessPolicy{}):
				want = explicit
			case strings.HasPrefix(id, "pv.energy."):
				want = byKind.Accumulator
			case strings.HasPrefix(id, "pv.status."):
				want = byKind.Status
			}
			if fact.Candidate.FreshnessPolicy != want {
				t.Errorf("%s takes %s, want %s", id, fact.Candidate.FreshnessPolicy.PolicyID, want.PolicyID)
			}
			seen[want.PolicyID] = true
		}
		if want := 3; explicit == (semreg.FreshnessPolicy{}) && len(seen) != want {
			t.Fatalf("the fixture covers %d value kinds, want %d", len(seen), want)
		}
	}
}

func TestAPublisherRefusesAnIncompletePolicySet(t *testing.T) {
	complete := FreshnessByKind{Telemetry: kindPolicy("test.telemetry"), Accumulator: kindPolicy("test.accumulator"), Status: kindPolicy("test.status")}
	for name, drop := range map[string]func(*Config){
		"telemetry":        func(c *Config) { c.FreshnessByKind.Telemetry = semreg.FreshnessPolicy{} },
		"accumulator":      func(c *Config) { c.FreshnessByKind.Accumulator = semreg.FreshnessPolicy{} },
		"status":           func(c *Config) { c.FreshnessByKind.Status = semreg.FreshnessPolicy{} },
		"partial explicit": func(c *Config) { c.Freshness = semreg.FreshnessPolicy{PolicyID: "test.partial"} },
	} {
		cfg := testConfig()
		cfg.Freshness, cfg.FreshnessByKind = semreg.FreshnessPolicy{}, complete
		if _, err := New(cfg, testAllocator(t)); err != nil {
			t.Fatal(err)
		}
		drop(&cfg)
		if _, err := New(cfg, testAllocator(t)); err == nil {
			t.Errorf("%s: an incomplete policy was accepted", name)
		}
	}
}
