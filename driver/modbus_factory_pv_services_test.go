package driver

import (
	"encoding/json"
	"maps"
	"reflect"
	"slices"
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

// pvServices checks that each system, inverter, phase and string a fact names
// has one available service with one available read capability on the path of the fact.
// It returns the definition of each by its driver identifier.
func pvServices(t *testing.T, snapshot semreg.Snapshot) map[string]semreg.DefinitionID {
	t.Helper()
	paths := make(map[string]publishedPath)
	resources := make(map[string]semreg.ResourceID)
	for _, fact := range snapshot.Facts {
		for _, dimension := range fact.Key.Dimensions {
			role, ok := strings.CutPrefix(string(dimension.ID), "pv.dimension.")
			if !ok || role != "system" && role != "inverter" && role != "phase" && role != "string" {
				continue
			}
			for _, candidate := range fact.Candidates {
				// The row evaluation of the fact names its service this way.
				id := "service." + *dimension.Value.Text + "." + string(dimension.ID)
				var path publishedPath
				if derivation := candidate.Derivation; derivation != nil {
					source := derivation.Inputs[0].SourcePaths[0]
					path = publishedPath{source.BindingID, source.SourceEpochID, source.DriverGeneration}
				} else {
					path = publishedPath{*candidate.BindingID, *candidate.SourceEpochID, *candidate.DriverGeneration}
				}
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

// stringPowers returns the power candidate of each string of a snapshot and
// checks that it is derived from current candidates of the same string.
func stringPowers(t *testing.T, snapshot semreg.Snapshot) map[semreg.ResourceID]semreg.FactCandidate {
	t.Helper()
	revisions := map[semreg.CandidateID]semreg.Uint64{}
	inputs := map[semreg.CandidateID]semreg.ResourceID{}
	received := map[semreg.CandidateID]semreg.TimePoint{}
	for _, fact := range snapshot.Facts {
		for _, candidate := range fact.Candidates {
			revisions[candidate.CandidateID] = candidate.Revision
			received[candidate.CandidateID] = candidate.Times.ReceivedAt
			if fact.Key.FactID == "pv.string.voltage" || fact.Key.FactID == "pv.string.current" {
				inputs[candidate.CandidateID] = semreg.ResourceID(*fact.Key.Dimensions[0].Value.Text)
			}
		}
	}
	powers := map[semreg.ResourceID]semreg.FactCandidate{}
	for _, fact := range snapshot.Facts {
		if fact.Key.FactID != "pv.string.power" {
			continue
		}
		subject := semreg.ResourceID(*fact.Key.Dimensions[0].Value.Text)
		for _, candidate := range fact.Candidates {
			if candidate.Derivation == nil || len(candidate.Derivation.Inputs) != 2 {
				t.Fatalf("power without its two readings: %+v", candidate)
			}
			for _, input := range candidate.Derivation.Inputs {
				if inputs[input.CandidateID] != subject || revisions[input.CandidateID] != input.CandidateRevision {
					t.Fatalf("power of %s derives from %+v", subject, input)
				}
				if at := received[input.CandidateID]; !reflect.DeepEqual(candidate.Times.ReceivedAt, at) {
					t.Fatalf("power of %s has the age %+v and its reading %+v", subject, candidate.Times.ReceivedAt, at)
				}
			}
			powers[subject] = candidate
		}
	}
	return powers
}

// retainedHuaweiChild is the reading of a child kept after a later read failed.
func retainedHuaweiChild(t *testing.T, child huawei.ProviderChildObservation) huawei.ProviderChildObservation {
	t.Helper()
	groups := child.Reading.Groups()
	for index := range groups {
		groups[index].Retained = true
	}
	for _, profile := range huawei.SUN2000MonitoringProfiles() {
		if profile.ID() != child.ProfileID {
			continue
		}
		reading, err := profile.Decode(child.UnitID, groups)
		if err != nil {
			t.Fatal(err)
		}
		child.Reading, child.Evidence, child.Reason = reading, huawei.ProviderEvidenceStale, huawei.ProviderReasonChildTimeout
		return child
	}
	t.Fatal("missing child profile")
	return child
}

func TestTheStringsOfAHuaweiInverterReachTheHost(t *testing.T) {
	for _, family := range []string{familySmartLogger, familySDongle} {
		t.Run(family, func(t *testing.T) {
			peer := startNativePeer(t, nil)
			provider := &readingHuaweiProvider{cycle: huaweiDefaultsCycle(t, family, huawei.SUN2000M1MonitoringProfileID, 1)}
			config := nativeHuaweiConfig(t, peer, 200*time.Millisecond)
			config.Options = json.RawMessage(`{"label":"east","family":"` + family + `","units":[1],` + nativePacing(200*time.Millisecond) + `}`)
			host := openNativeTestHost(t, t.TempDir(), config, func(instance semdriver.Instance) {
				instance.(*huaweiInstance).provider = provider
			})
			snapshot := host.snapshot(t)
			var inverter semreg.ResourceID
			stringsOf := map[semreg.ResourceID]semreg.ResourceID{}
			for _, resource := range snapshot.Resources {
				switch resource.Kind {
				case "resource.inverter":
					inverter = resource.ResourceID
				case "resource.pv_string":
					stringsOf[resource.ResourceID] = *resource.Anchor.Parent
				case "resource.dc_input":
					t.Fatalf("a string published a DC input: %+v", resource)
				}
			}
			// The gateway's relations are link claims the host keeps beside the snapshot.
			cut, err := host.Cut(managedStepContext(t))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = cut.Close() }()
			linked := 0
			for _, link := range cut.Links {
				if link.Key.Type.ID == "pv.relation.inverter_string" && link.Key.From.ID == inverter && stringsOf[link.Key.To.ID] == inverter {
					linked++
				}
			}
			if len(stringsOf) != 2 || linked != 2 {
				t.Fatalf("%d strings and %d relations from the inverter: %+v", len(stringsOf), linked, cut.Links)
			}
			stated := 0
			for _, relation := range snapshot.Relations {
				if relation.Definition.ID == "pv.relation.inverter_string" && relation.State == semreg.LinkQualified &&
					relation.BasisClass == semreg.RelationGateRule && relation.From == inverter && stringsOf[relation.To] == inverter {
					stated++
				}
			}
			if stated != 2 {
				t.Fatalf("%d string relations in the snapshot: %+v", stated, snapshot.Relations)
			}
			if found := pvServices(t, snapshot); countDefinition(found, "pv.service.string") != 2 || countDefinition(found, "pv.capability.read.string") != 2 {
				t.Fatalf("string services %v", found)
			}
			powers := stringPowers(t, snapshot)
			values := map[semreg.Decimal]int{}
			for _, power := range powers {
				values[power.Value.Quantity.Number]++
			}
			if len(powers) != 2 || values[semreg.Decimal{Coefficient: "317696", Exponent10: -2}] != 1 || values[semreg.Decimal{Coefficient: "0"}] != 1 {
				t.Fatalf("string powers %v", values)
			}

			current := provider.cycle.Children[0]
			provider.set(func(p *readingHuaweiProvider) {
				p.cycle.Children = []huawei.ProviderChildObservation{retainedHuaweiChild(t, current)}
			})
			ctx := managedStepContext(t)
			awaitRetained := func(evaluated semreg.TimePoint) map[semreg.ResourceID]semreg.FactCandidate {
				for {
					retained := stringPowers(t, host.snapshot(t))
					stale := len(retained) == 2
					for _, power := range retained {
						stale = stale && power.Quality.Freshness == semreg.FreshnessStale && power.Times.EvaluatedAt != evaluated
					}
					if stale {
						return retained
					}
					select {
					case <-ctx.Done():
						t.Fatal("the retained reading was not published")
					case <-time.After(10 * time.Millisecond):
					}
				}
			}
			// A retained power keeps the age and value of its readings across publications.
			first := awaitRetained(semreg.TimePoint{})
			var evaluated semreg.TimePoint
			for _, power := range first {
				evaluated = power.Times.EvaluatedAt
			}
			second := awaitRetained(evaluated)
			for subject, power := range second {
				if before := first[subject]; power.Times.ReceivedAt != before.Times.ReceivedAt || power.Value.Quantity.Number != powers[subject].Value.Quantity.Number {
					t.Fatalf("retained power of %s took a new age or value: %+v, then %+v", subject, before.Times, power.Times)
				}
				if power.Quality.Availability != semreg.AvailabilityDegraded {
					t.Fatalf("retained power of %s: %+v", subject, power.Quality)
				}
			}

			provider.set(func(p *readingHuaweiProvider) {
				p.cycle.Children = []huawei.ProviderChildObservation{{UnitID: 1, Evidence: huawei.ProviderEvidenceWithheld, Reason: huawei.ProviderReasonIdentityMismatch}}
			})
			awaitHuaweiStatus(t, host, func(status huaweiInstanceStatus) bool {
				return len(status.Children) == 1 && status.Children[0].IdentityLinkState == semreg.LinkWithdrawn
			})
			for _, fact := range host.snapshot(t).Facts {
				if strings.HasPrefix(string(fact.Key.FactID), "pv.string.") && len(fact.Candidates) != 0 {
					t.Fatalf("a refused child keeps %+v", fact)
				}
			}
		})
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

// assertHuaweiStrings checks that the two present strings, and no DC input,
// are components of the inverter of the child, each with its relation and read
// capability.
func assertHuaweiStrings(t *testing.T, session *gatewaySession, child string) {
	t.Helper()
	inverter := session.anchors.must(t, "resource.inverter", "", child+"#1")
	present := session.slots("resource.pv_string")
	slices.Sort(present)
	if !slices.Equal(present, []string{"1", "3"}) || len(session.slots("resource.dc_input")) != 0 {
		t.Fatalf("published strings %v and DC inputs %v, want strings 1 and 3 and no input", present, session.slots("resource.dc_input"))
	}
	linked := map[semreg.ResourceID]bool{}
	for _, link := range session.links {
		if link.Key.Type.ID == "pv.relation.inverter_string" && link.Key.From.ID == inverter {
			linked[link.Key.To.ID] = true
		}
		if link.Key.Type.ID == "pv.relation.inverter_input" {
			t.Fatalf("a string is linked as a DC input: %+v", link.Key)
		}
	}
	reads := map[semreg.ServiceInstanceID]bool{}
	for _, batch := range session.batches {
		for _, capability := range batch.CapabilityUpserts {
			if capability.Definition.ID == "pv.capability.read.string" {
				reads[capability.ServiceInstance] = true
			}
		}
	}
	for _, index := range present {
		id := session.anchors.must(t, "resource.pv_string", inverter, index)
		if !linked[id] || !reads[semreg.ServiceInstanceID("service."+string(id)+".pv.dimension.string")] {
			t.Fatalf("string %s: relation %t, read capabilities %v", index, linked[id], reads)
		}
	}
	for key := range session.facts() {
		for _, element := range []string{"pv.dc.voltage|", "pv.dc.current|", "pv.dc.power|"} {
			if strings.HasPrefix(key, element) {
				t.Fatalf("a string publishes the DC input fact %s", key)
			}
		}
	}
}
