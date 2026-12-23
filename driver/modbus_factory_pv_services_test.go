package driver

import (
	"encoding/json"
	"maps"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-modbusreg/huawei"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// driverID removes the suffix by which the host ties an identifier to the
// source epoch.
func driverID[T ~string](id T) string {
	plain, _, _ := strings.Cut(string(id), "@")
	return plain
}

type publishedPath struct {
	binding    semreg.NativeBindingID
	epoch      semreg.SourceEpochID
	generation semreg.Uint64
}

// pvServices checks that each system, inverter and phase a fact names has one
// available service with one available read capability on the path of the fact.
// It returns the definition of each by its driver identifier.
func pvServices(t *testing.T, snapshot semreg.Snapshot) map[string]semreg.DefinitionID {
	t.Helper()
	paths := make(map[string]publishedPath)
	resources := make(map[string]semreg.ResourceID)
	for _, fact := range snapshot.Facts {
		for _, dimension := range fact.Key.Dimensions {
			role, ok := strings.CutPrefix(string(dimension.ID), "pv.dimension.")
			if !ok || role != "system" && role != "inverter" && role != "phase" {
				continue
			}
			for _, candidate := range fact.Candidates {
				// The row evaluation of the fact names its service this way.
				id := "service." + *dimension.Value.Text + "." + string(dimension.ID)
				path := publishedPath{*candidate.BindingID, *candidate.SourceEpochID, *candidate.DriverGeneration}
				if prior, seen := paths[id]; seen && prior != path {
					t.Fatalf("facts of %s have two paths: %+v and %+v", id, prior, path)
				}
				paths[id], resources[id] = path, semreg.ResourceID(*dimension.Value.Text)
			}
		}
	}
	found := make(map[string]semreg.DefinitionID)
	for _, service := range snapshot.Services {
		role, ok := strings.CutPrefix(string(service.Definition.ID), "pv.service.")
		if !ok || service.Availability != semreg.AvailabilityAvailable {
			continue
		}
		id := driverID(service.InstanceID)
		path := publishedPath{service.BindingID, service.SourceEpochID, service.DriverGeneration}
		if found[id] != "" || path != paths[id] || service.Resource == nil || *service.Resource != resources[id] ||
			service.Qualification != semreg.QualificationQualified || !strings.HasSuffix(id, ".pv.dimension."+role) {
			t.Fatalf("service %+v, want one on %+v for %s", service, paths[id], resources[id])
		}
		found[id] = service.Definition.ID
		var reads []semreg.CapabilityInstance
		for _, capability := range snapshot.Capabilities {
			if capability.ServiceInstance == service.InstanceID {
				reads = append(reads, capability)
			}
		}
		if len(reads) != 1 || string(reads[0].Definition.ID) != "pv.capability.read."+role || reads[0].Availability != semreg.AvailabilityAvailable ||
			reads[0].Qualification != semreg.QualificationQualified || len(reads[0].ActivationEvidence) == 0 ||
			(publishedPath{reads[0].BindingID, reads[0].SourceEpochID, reads[0].DriverGeneration}) != path {
			t.Fatalf("read capabilities of %s = %+v", id, reads)
		}
		found[driverID(reads[0].InstanceID)] = reads[0].Definition.ID
	}
	if len(paths) == 0 || len(found) != 2*len(paths) {
		t.Fatalf("services and capabilities %v for the subjects %v", found, paths)
	}
	return found
}

func countDefinition(found map[string]semreg.DefinitionID, want semreg.DefinitionID) int {
	count := 0
	for _, id := range found {
		if id == want {
			count++
		}
	}
	return count
}

func TestSingleInverterPublishesOneInverterServiceAcrossRestarts(t *testing.T) {
	for _, tc := range []struct {
		name   string
		phases int
		open   func(*testing.T, string, *nativePeer) *nativeTestHost
	}{
		{"sunspec", 3, func(t *testing.T, state string, peer *nativePeer) *nativeTestHost {
			return openNativeTestHost(t, state, nativeSunSpecConfig(t, peer, time.Second), nil)
		}},
		{"huawei", 0, func(t *testing.T, state string, peer *nativePeer) *nativeTestHost {
			return openNativeTestHost(t, state, nativeHuaweiConfig(t, peer, time.Second), func(instance semdriver.Instance) {
				instance.(*huaweiInstance).provider = newReadingHuaweiProvider(t)
			})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			peer, state := startNativePeer(t, nativeSunSpecImage(t)), t.TempDir()
			var first map[string]semreg.DefinitionID
			var epoch semreg.SourceEpochID
			for start := range 2 {
				host := tc.open(t, state, peer)
				snapshot := host.snapshot(t)
				found := pvServices(t, snapshot)
				if countDefinition(found, "pv.service.inverter") != 1 || countDefinition(found, "pv.capability.read.inverter") != 1 ||
					countDefinition(found, "pv.service.system") != 1 || countDefinition(found, "pv.service.phase") != tc.phases {
					t.Fatalf("services of a single inverter: %v", found)
				}
				// A later poll keeps the services it already published.
				host.awaitRefresh(t, snapshot)
				later := host.snapshot(t)
				if !reflect.DeepEqual(later.Services, snapshot.Services) || !reflect.DeepEqual(later.Capabilities, snapshot.Capabilities) {
					t.Fatal("a later poll changed the services")
				}
				stamp, err := host.session.Prepare(nil)
				if err != nil {
					t.Fatal(err)
				}
				current := stamp.SourceEpochID
				if start == 0 {
					first, epoch = found, current
				} else if !maps.Equal(first, found) || epoch == current {
					t.Fatalf("restart published %v on %s, want %v on another epoch than %s", found, current, first, epoch)
				}
				if err := host.Close(managedStepContext(t)); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestAPollKeepsOneServicePerSubjectWhenTheChildIdentityReturns(t *testing.T) {
	peer, provider := startNativePeer(t, nil), newReadingHuaweiProvider(t)
	host := openNativeTestHost(t, t.TempDir(), nativeHuaweiConfig(t, peer, 200*time.Millisecond), func(instance semdriver.Instance) {
		instance.(*huaweiInstance).provider = provider
	})
	before := host.snapshot(t)
	first := pvServices(t, before)
	current := provider.cycle.Children[0]
	provider.set(func(p *readingHuaweiProvider) {
		p.cycle.Children = []huawei.ProviderChildObservation{{UnitID: 1, Evidence: huawei.ProviderEvidenceWithheld, Reason: huawei.ProviderReasonIdentityMismatch}}
	})
	awaitHuaweiStatus(t, host, func(status huaweiInstanceStatus) bool {
		return len(status.Children) == 1 && status.Children[0].IdentityLinkState == semreg.LinkWithdrawn
	})
	refused := host.snapshot(t)
	if len(refused.Services) != len(before.Services) {
		t.Fatalf("%d services after the refusal, want %d", len(refused.Services), len(before.Services))
	}
	for _, service := range refused.Services {
		if service.Availability != semreg.AvailabilityUnavailable {
			t.Fatalf("a refused child keeps the service %+v", service)
		}
	}
	provider.set(func(p *readingHuaweiProvider) { p.cycle.Children = []huawei.ProviderChildObservation{current} })
	awaitHuaweiStatus(t, host, func(status huaweiInstanceStatus) bool {
		return len(status.Children) == 1 && status.Children[0].IdentityLinkState == semreg.LinkQualified
	})
	after := host.snapshot(t)
	if again := pvServices(t, after); !maps.Equal(first, again) || len(after.Services) != len(before.Services) || len(after.Capabilities) != len(before.Capabilities) {
		t.Fatalf("services after the identity returned: %v, want %v", again, first)
	}
	if after.Services[0].BindingID == before.Services[0].BindingID {
		t.Fatal("the services stayed on the binding of the refused identity")
	}
}

func TestBatteryPublishesOnePackReadCapability(t *testing.T) {
	listener := mixedReplayListener(t)
	script := catalogBatteryReplay(t, smartLoggerBatteryIdentityReplay())
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_ = serveHuaweiExchanges(conn, script)
		_, _ = conn.Read(make([]byte, 1)) // Hold the connection until the host closes it.
	}()
	config := semdriver.Config{Instance: "smartlogger", Enabled: true, Transport: mixedReplayTransport(t, listener), Options: json.RawMessage(`{
  "label":"smartlogger","family":"huawei.smartlogger","units":[3],
  "huawei_storage":{"system":"storage-east","batteries":[{"unit":3,"battery":"battery-east"}],
    "freshness":{"policy_id":"test.storage","version":"1.0.0","fresh_for_ns":"60000000000","retain_for_ns":"120000000000","max_wall_uncertainty_ns":"0"}}}`)}
	state := t.TempDir()
	host := openNativeTestHost(t, state, config, func(instance semdriver.Instance) {
		now := time.Now()
		provider, err := huawei.NewSmartLoggerReadOnlyProvider(huawei.ProviderConfig{Source: "smartlogger", AllowedUnits: []uint8{3},
			Clock: func() time.Time { return now },
			Wait:  waitOn(&now),
		})
		if err != nil {
			t.Fatal(err)
		}
		instance.(*huaweiInstance).provider = provider
	})
	snapshot := host.snapshot(t)
	var pack publishedPath
	factPaths := make(map[publishedPath]bool)
	for _, fact := range snapshot.Facts {
		if !strings.HasPrefix(string(fact.Key.FactID), "storage.") {
			continue
		}
		candidate := fact.Candidates[0]
		path := publishedPath{*candidate.BindingID, *candidate.SourceEpochID, *candidate.DriverGeneration}
		factPaths[path] = true
		if fact.Key.FactID == "storage.state.soc" {
			pack = path
		}
	}
	reads := make(map[semreg.ServiceInstanceID][]semreg.CapabilityInstance)
	for _, capability := range snapshot.Capabilities {
		if strings.HasPrefix(string(capability.Definition.ID), "storage.capability.read.") {
			reads[capability.ServiceInstance] = append(reads[capability.ServiceInstance], capability)
		}
	}
	packs := make(map[publishedPath]bool)
	for _, service := range snapshot.Services {
		role, ok := strings.CutPrefix(string(service.Definition.ID), "storage.service.")
		if !ok || !strings.HasPrefix(string(service.InstanceID), "service:modbus-storage:") {
			continue // The settings owner publishes an interface service of its own.
		}
		path := publishedPath{service.BindingID, service.SourceEpochID, service.DriverGeneration}
		got := reads[service.InstanceID]
		if len(got) != 1 || string(got[0].Definition.ID) != "storage.capability.read."+role || len(got[0].ActivationEvidence) == 0 ||
			(publishedPath{got[0].BindingID, got[0].SourceEpochID, got[0].DriverGeneration}) != path {
			t.Fatalf("read capabilities of %s = %+v", service.InstanceID, got)
		}
		if role == "pack" {
			packs[path] = true
			if !factPaths[path] {
				t.Fatalf("pack service on %+v has no facts", path)
			}
		}
	}
	// The storage unit, and the storage system whose maximum power words read 0 W.
	if len(packs) != 2 || !packs[pack] {
		t.Fatalf("pack services %+v for the unit facts on %+v", packs, pack)
	}
}
