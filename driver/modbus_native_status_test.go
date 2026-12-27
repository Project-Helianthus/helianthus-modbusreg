package driver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-modbusreg/driver/evse/reader"
	"github.com/Project-Helianthus/helianthus-modbusreg/huawei"
	"github.com/Project-Helianthus/helianthus-modbusreg/tesla"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// waitOn advances a test clock by each gap the provider asks for.
func waitOn(now *time.Time) huawei.ProviderWait {
	return func(ctx context.Context, gap time.Duration) error { *now = now.Add(gap); return ctx.Err() }
}

func readHuaweiStatus(t *testing.T, host *nativeTestHost) huaweiInstanceStatus {
	t.Helper()
	raw, failure := host.invoke(t, "read-instance-status", `{}`)
	if failure != "" {
		t.Fatal(failure)
	}
	var status huaweiInstanceStatus
	if err := json.Unmarshal(raw, &status); err != nil {
		t.Fatal(err)
	}
	return status
}

func awaitHuaweiStatus(t *testing.T, host *nativeTestHost, ok func(huaweiInstanceStatus) bool) huaweiInstanceStatus {
	t.Helper()
	ctx := managedStepContext(t)
	for {
		status := readHuaweiStatus(t, host)
		if ok(status) {
			return status
		}
		select {
		case <-ctx.Done():
			t.Fatalf("last status %+v", status)
		case <-time.After(5 * time.Millisecond):
		}
	}
}

func qualifiedResources(snapshot semreg.Snapshot) []semreg.ResourceID {
	var out []semreg.ResourceID
	for _, link := range snapshot.IdentityLinks {
		if link.State == semreg.LinkQualified {
			out = append(out, *link.Resource)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func TestReadInstanceStatusReportsEveryChildState(t *testing.T) {
	peer, provider := startNativePeer(t, nil), newReadingHuaweiProvider(t)
	healthy := provider.cycle.Children[0]
	second := huaweiDefaultsCycle(t, familySmartLogger, huawei.SUN2000M1MonitoringProfileID, 2).Children[0]
	provider.cycle.Children = []huawei.ProviderChildObservation{second, healthy}
	provider.cycle.Loss = []huawei.ProviderLoss{{Kind: huawei.ProviderLossMeter}, {Kind: huawei.ProviderLossBattery, HasUnit: true, UnitID: 2}}
	host := openNativeTestHost(t, t.TempDir(), nativeHuaweiConfig(t, peer, 200*time.Millisecond), func(instance semdriver.Instance) {
		instance.(*huaweiInstance).provider = provider
	})

	status := readHuaweiStatus(t, host)
	snapshot := host.snapshot(t)
	inverters := map[uint8]semreg.ResourceID{}
	for _, node := range snapshot.Resources {
		if node.Kind == "resource.inverter" {
			unit := uint8(1)
			if strings.HasSuffix(*node.Anchor.Slot, "/2#1") {
				unit = 2
			}
			inverters[unit] = node.ResourceID
		}
	}
	child := func(unit uint8, native huawei.ProviderChildObservation) huaweiChildStatus {
		return huaweiChildStatus{Unit: unit, Family: native.Family, Profile: native.ProfileID, Evidence: string(huawei.ProviderEvidenceCurrent),
			Reason: string(native.Reason), Resource: inverters[unit], IdentityLinkState: semreg.LinkQualified, BindingIncarnations: 1}
	}
	want := huaweiInstanceStatus{
		Family: familySmartLogger, Disposition: string(huawei.ProviderCycleComplete), Qualified: true, Cycle: status.Cycle, CompletedAt: status.CompletedAt,
		Children: []huaweiChildStatus{child(1, healthy), child(2, second)}, PublishedResources: qualifiedResources(snapshot),
		Loss: []string{string(huawei.ProviderLossBattery), string(huawei.ProviderLossMeter)},
	}
	if len(inverters) != 2 || inverters[1] == inverters[2] || status.Cycle == 0 || status.CompletedAt.IsZero() || len(want.PublishedResources) == 0 ||
		healthy.Family == "" || !reflect.DeepEqual(status, want) {
		t.Fatalf("healthy status = %+v, want %+v", status, want)
	}

	provider.set(func(p *readingHuaweiProvider) {
		p.cycle.Children = []huawei.ProviderChildObservation{healthy, {UnitID: 2, Evidence: huawei.ProviderEvidenceWithheld, Reason: huawei.ProviderReasonIdentityMismatch}}
		p.cycle.Loss = nil
	})
	refused := awaitHuaweiStatus(t, host, func(status huaweiInstanceStatus) bool {
		return len(status.Children) == 2 && status.Children[1].Evidence == string(huawei.ProviderEvidenceWithheld)
	})
	wantRefused := huaweiChildStatus{Unit: 2, Evidence: string(huawei.ProviderEvidenceWithheld), Reason: string(huawei.ProviderReasonIdentityMismatch),
		Resource: inverters[2], IdentityLinkState: semreg.LinkWithdrawn, BindingIncarnations: 1}
	if !reflect.DeepEqual(refused.Children, []huaweiChildStatus{child(1, healthy), wantRefused}) || !refused.Qualified || refused.Failure != "" ||
		len(refused.Loss) != 0 || refused.Cycle <= status.Cycle || !refused.CompletedAt.After(status.CompletedAt) {
		t.Fatalf("status with a refused child = %+v", refused)
	}
	if slices.Contains(refused.PublishedResources, inverters[2]) || !slices.Contains(refused.PublishedResources, inverters[1]) ||
		len(refused.PublishedResources) >= len(want.PublishedResources) {
		t.Fatalf("published resources with a refused child = %v, before %v", refused.PublishedResources, want.PublishedResources)
	}

	// An incomplete cycle answers for the child but cannot admit it again.
	provider.set(func(p *readingHuaweiProvider) {
		p.cycle.Outcome, p.cycle.Children = huawei.ProviderCycleIncomplete, []huawei.ProviderChildObservation{healthy, second}
	})
	withheld := awaitHuaweiStatus(t, host, func(status huaweiInstanceStatus) bool {
		return status.Disposition == string(huawei.ProviderCycleIncomplete)
	})
	if got := withheld.Children[1]; got.Refusal != huaweiChildIdentityWithdrawn || got.IdentityLinkState != semreg.LinkWithdrawn || got.Family != second.Family {
		t.Fatalf("child that answers after its refusal = %+v", got)
	}

	provider.set(func(p *readingHuaweiProvider) { p.fail = true })
	failed := awaitHuaweiStatus(t, host, func(status huaweiInstanceStatus) bool { return status.Failure != "" })
	again := readHuaweiStatus(t, host)
	if failed.Failure != huaweiRefreshFailed || failed.Disposition != string(huawei.ProviderCycleIncomplete) || failed.Qualified ||
		len(failed.Children) != 2 || failed.CompletedAt.IsZero() || !reflect.DeepEqual(again, failed) {
		t.Fatalf("status after a failed refresh = %+v, then %+v", failed, again)
	}

	provider.set(func(p *readingHuaweiProvider) { p.fail, p.cycle.Outcome = false, huawei.ProviderCycleComplete })
	recovered := awaitHuaweiStatus(t, host, func(status huaweiInstanceStatus) bool {
		return status.Failure == "" && status.Disposition == string(huawei.ProviderCycleComplete)
	})
	returned := child(2, second)
	returned.BindingIncarnations = 2
	if !reflect.DeepEqual(recovered.Children, []huaweiChildStatus{child(1, healthy), returned}) || !reflect.DeepEqual(recovered.PublishedResources, want.PublishedResources) {
		t.Fatalf("status after the identity returned = %+v", recovered)
	}
	if _, failure := host.invoke(t, "read-instance-status", `{"unit":1}`); failure == "" {
		t.Fatal("an unknown field was accepted")
	}
}

func TestReadInstanceStatusOmitsARefusedInverterItsSettingsStillLink(t *testing.T) {
	peer, provider := startNativePeer(t, nil), newReadingHuaweiProvider(t)
	config := nativeHuaweiConfig(t, peer, 200*time.Millisecond)
	config.Options = json.RawMessage(strings.TrimSuffix(string(config.Options), "}") + `,"pv":{"system":"solar-east"}}`)
	host := openNativeTestHost(t, t.TempDir(), config, func(instance semdriver.Instance) {
		instance.(*huaweiInstance).provider = provider
	})
	inverter := readHuaweiStatus(t, host).Children[0].Resource
	provider.set(func(p *readingHuaweiProvider) {
		p.cycle.Children = []huawei.ProviderChildObservation{{UnitID: 1, Evidence: huawei.ProviderEvidenceWithheld, Reason: huawei.ProviderReasonIdentityMismatch}}
	})
	refused := awaitHuaweiStatus(t, host, func(status huaweiInstanceStatus) bool {
		return status.Children[0].IdentityLinkState == semreg.LinkWithdrawn
	})
	if !slices.Contains(qualifiedResources(host.snapshot(t)), inverter) {
		t.Fatal("the settings owner no longer links the inverter")
	}
	if inverter == "" || slices.Contains(refused.PublishedResources, inverter) {
		t.Fatalf("published resources %v hold the refused inverter %q", refused.PublishedResources, inverter)
	}
}

type fixedHuaweiProvider struct{ *readingHuaweiProvider }

func (p fixedHuaweiProvider) Refresh(context.Context) (huawei.ProviderCycle, error) {
	return p.cycle, nil
}

type refusingNativeRegistry struct{ semdriver.NativeRegistry }

func (refusingNativeRegistry) Node(semdriver.NodeSpec) (semdriver.NodeRef, error) {
	return semdriver.NodeRef{}, errors.New("synthetic registry refusal")
}

func TestHuaweiStatusRecordsACycleTheRegistryRefuses(t *testing.T) {
	provider := fixedHuaweiProvider{newReadingHuaweiProvider(t)}
	provider.cycle.Cycle = 7
	instance := &huaweiInstance{provider: provider}
	if err := instance.observeHuawei(context.Background(), refusingNativeRegistry{}, huaweiPublishers{}, &huaweiProviderSession{}); err == nil {
		t.Fatal("the registry refusal was lost")
	}
	if cycle, _, failure := instance.status.load(); cycle.Cycle != 7 || failure != huaweiPublicationFailed {
		t.Fatalf("recorded cycle %d with failure %q", cycle.Cycle, failure)
	}
}

func TestReadInstanceStatusSendsNoRequest(t *testing.T) {
	peer := startNativePeer(t, nil)
	host := openNativeTestHost(t, t.TempDir(), nativeHuaweiConfig(t, peer, time.Hour), func(instance semdriver.Instance) {
		instance.(*huaweiInstance).provider = newReadingHuaweiProvider(t)
	})
	before := peer.count()
	readHuaweiStatus(t, host)
	if got := peer.count(); got != before {
		t.Fatalf("the status sent %d requests", got-before)
	}
}

// huaweiStatusReply states the reply contract by hand, apart from the type that produces the reply.
func huaweiStatusReply() NativeReply {
	return NativeReply{Owner: "modbusreg", Method: "read-instance-status", Schema: "modbus.huawei.instance_status/v1", Version: "1.0.0",
		Members: []NativeReplyMember{
			{Path: "family", Type: "string"},
			{Path: "disposition", Type: "string"},
			{Path: "qualified", Type: "boolean"},
			{Path: "failure", Type: "string", Optional: true},
			{Path: "cycle", Type: "integer"},
			{Path: "completed_at", Type: "string"},
			{Path: "children", Type: "array", Items: "object"},
			{Path: "children.unit", Type: "integer"},
			{Path: "children.family", Type: "string"},
			{Path: "children.profile", Type: "string"},
			{Path: "children.evidence", Type: "string"},
			{Path: "children.reason", Type: "string"},
			{Path: "children.resource", Type: "string", Optional: true},
			{Path: "children.identity_link_state", Type: "string", Optional: true},
			{Path: "children.binding_incarnations", Type: "integer", Optional: true},
			{Path: "children.refusal", Type: "string", Optional: true},
			{Path: "published_resources", Type: "array", Items: "string"},
			{Path: "loss", Type: "array", Items: "string"},
		}}
}

func jsonReplyType(value any) string {
	switch typed := value.(type) {
	case string:
		return "string"
	case bool:
		return "boolean"
	case float64:
		if typed == float64(int64(typed)) {
			return "integer"
		}
	case []any:
		return "array"
	case map[string]any:
		return "object"
	}
	return fmt.Sprintf("%T", value)
}

// nativeReplyMismatches compares one object of a decoded reply with the declaration and adds each path it
// holds to seen.
func nativeReplyMismatches(reply NativeReply, prefix string, object map[string]any, seen map[string]bool) []string {
	var wrong []string
	for name, value := range object {
		path := prefix + name
		seen[path] = true
		member, declared := reply.Member(path)
		if !declared {
			wrong = append(wrong, "undeclared "+path)
			continue
		}
		if got := jsonReplyType(value); got != member.Type {
			wrong = append(wrong, "type "+path)
			continue
		}
		items, _ := value.([]any)
		for _, item := range items {
			if jsonReplyType(item) != member.Items {
				wrong = append(wrong, "items "+path)
			} else if element, ok := item.(map[string]any); ok {
				wrong = append(wrong, nativeReplyMismatches(reply, path+".", element, seen)...)
			}
		}
	}
	for _, member := range reply.Members {
		name, inside := strings.CutPrefix(member.Path, prefix)
		if _, held := object[name]; inside && !strings.Contains(name, ".") && !held && !member.Optional {
			wrong = append(wrong, "absent "+member.Path)
		}
	}
	return wrong
}

func TestNativeReplyDeclaresTheHuaweiStatusBeforeAnyPlan(t *testing.T) {
	want := huaweiStatusReply()
	factory := new(Factory)
	got, declared := factory.NativeReply(want.Owner, want.Schema, want.Version)
	if !declared || !reflect.DeepEqual(got, want) {
		t.Fatalf("declared %v\n got %+v\nwant %+v", declared, got, want)
	}
	for _, member := range want.Members {
		if found, ok := got.Member(member.Path); !ok || found != member {
			t.Errorf("member %s = %+v, %v", member.Path, found, ok)
		}
	}
	for _, path := range []string{"", "absent", "unit", "children.", "children.absent", "children.unit.absent", "Family", "read-instance-status"} {
		if found, ok := got.Member(path); ok {
			t.Errorf("the unknown member %q is declared as %+v", path, found)
		}
	}
	// Each case changes one part of the contract.
	for _, tc := range []struct {
		owner   semdriver.DriverKind
		schema  semdriver.SchemaRef
		version string
	}{
		{"other", want.Schema, want.Version},
		{want.Owner, want.Schema, "2.0.0"},
		{want.Owner, want.Schema, ""},
		{want.Owner, "", want.Version},
		{want.Owner, "modbus.sunspec.instance_status/v1", want.Version},
		{want.Owner, "modbus.registers.read/v1", want.Version},
		{want.Owner, "read-instance-status", want.Version},
	} {
		if reply, ok := factory.NativeReply(tc.owner, tc.schema, tc.version); ok {
			t.Errorf("the contract %+v has the reply %+v", tc, reply)
		}
	}
	// A caller that changes its copy changes no later answer.
	got.Members[0].Path = "renamed"
	if again, _ := factory.NativeReply(want.Owner, want.Schema, want.Version); !reflect.DeepEqual(again, want) {
		t.Fatalf("a changed copy changed the declaration to %+v", again)
	}
}

// The replies run from no child through a published, a refused and a returning child to a failed refresh,
// so that every optional member is absent once and present once.
func TestNativeReplyHoldsForEveryStateOfAStartedInstance(t *testing.T) {
	peer, provider := startNativePeer(t, nil), newReadingHuaweiProvider(t)
	healthy := provider.cycle.Children[0]
	provider.cycle.Children = nil
	host := openNativeTestHost(t, t.TempDir(), nativeHuaweiConfig(t, peer, 200*time.Millisecond), func(instance semdriver.Instance) {
		instance.(*huaweiInstance).provider = provider
	})
	want := huaweiStatusReply()
	owner, schema := portalMethod(t, host, string(want.Method))
	factory := new(Factory)
	seen := map[string]bool{}
	var replies []map[string]any
	check := func(ok func(huaweiInstanceStatus) bool) {
		t.Helper()
		awaitHuaweiStatus(t, host, ok)
		declared, found := factory.NativeReply(owner, semdriver.SchemaRef(schema), want.Version)
		if !found || !reflect.DeepEqual(declared, want) {
			t.Fatalf("the registered method has the declaration %+v, %v", declared, found)
		}
		raw, failure := host.invoke(t, string(declared.Method), `{}`)
		if failure != "" {
			t.Fatal(failure)
		}
		var reply map[string]any
		if err := json.Unmarshal(raw, &reply); err != nil {
			t.Fatal(err)
		}
		if wrong := nativeReplyMismatches(declared, "", reply, seen); len(wrong) != 0 {
			t.Fatalf("the reply %s differs from its declaration: %v", raw, wrong)
		}
		replies = append(replies, reply)
	}
	check(func(status huaweiInstanceStatus) bool { return len(status.Children) == 0 })
	if seen["children.unit"] || seen["failure"] {
		t.Fatalf("a reply without a child holds %v", seen)
	}
	// Unit 2 was never published, so it has no resource.
	provider.set(func(p *readingHuaweiProvider) {
		p.cycle.Children = []huawei.ProviderChildObservation{healthy, {UnitID: 2, Evidence: huawei.ProviderEvidenceWithheld, Reason: huawei.ProviderReasonIdentityMismatch}}
		p.cycle.Loss = []huawei.ProviderLoss{{Kind: huawei.ProviderLossMeter}}
	})
	check(func(status huaweiInstanceStatus) bool {
		return len(status.Children) == 2 && status.Children[0].IdentityLinkState == semreg.LinkQualified && status.Children[1].Resource == ""
	})
	provider.set(func(p *readingHuaweiProvider) {
		p.cycle.Children = []huawei.ProviderChildObservation{{UnitID: 1, Evidence: huawei.ProviderEvidenceWithheld, Reason: huawei.ProviderReasonIdentityMismatch}}
	})
	check(func(status huaweiInstanceStatus) bool {
		return len(status.Children) == 1 && status.Children[0].IdentityLinkState == semreg.LinkWithdrawn
	})
	provider.set(func(p *readingHuaweiProvider) {
		p.cycle.Outcome, p.cycle.Children = huawei.ProviderCycleIncomplete, []huawei.ProviderChildObservation{healthy}
	})
	check(func(status huaweiInstanceStatus) bool {
		return len(status.Children) == 1 && status.Children[0].Refusal != ""
	})
	provider.set(func(p *readingHuaweiProvider) { p.fail = true })
	check(func(status huaweiInstanceStatus) bool { return status.Failure != "" })

	// A declaration that differs in one member from these replies is reported.
	mismatched := func(change func(*NativeReplyMember), index int) bool {
		changed := huaweiStatusReply()
		change(&changed.Members[index])
		return slices.ContainsFunc(replies, func(reply map[string]any) bool {
			return len(nativeReplyMismatches(changed, "", reply, map[string]bool{})) != 0
		})
	}
	for index, member := range want.Members {
		if !seen[member.Path] {
			t.Errorf("no reply held the declared member %s", member.Path)
		}
		if !mismatched(func(m *NativeReplyMember) { m.Path += "_absent" }, index) {
			t.Errorf("a declaration without %s passed", member.Path)
		}
		if !mismatched(func(m *NativeReplyMember) { m.Type = "number" }, index) {
			t.Errorf("a declaration with another type of %s passed", member.Path)
		}
		if member.Items != "" && !mismatched(func(m *NativeReplyMember) { m.Items = "number" }, index) {
			t.Errorf("a declaration with other items of %s passed", member.Path)
		}
		if member.Optional && !mismatched(func(m *NativeReplyMember) { m.Optional = false }, index) {
			t.Errorf("a declaration that requires %s passed", member.Path)
		}
	}
}

func TestReadChargerMethodsAnswerFromRetainedPayloads(t *testing.T) {
	testManagedChargerHost(t, t.TempDir(), func(managed *runtime.Runtime, _ gen3ReplayFactory, current chargerReplayState) {
		host := &nativeTestHost{Runtime: managed, startObservation: startObservation{session: current.start.session}}
		read := func(local string, out any) {
			t.Helper()
			raw, failure := host.invoke(t, local, `{}`)
			if failure != "" {
				t.Fatalf("%s: %s", local, failure)
			}
			if err := json.Unmarshal(raw, out); err != nil {
				t.Fatal(err)
			}
		}
		charger := current.start.instance.reader.Load()
		check := func(records int, provisional string) reader.CurrentLimits {
			t.Helper()
			before := current.endpoint.requests.Load()
			var limits, wantLimits reader.CurrentLimits
			var status, wantStatus reader.ChargerStatus
			read("read-current-limits", &limits)
			read("read-charger-status", &status)
			for _, local := range []string{"read-current-limits", "read-charger-status"} {
				if _, failure := host.invoke(t, local, `{"slot":"provisional"}`); failure == "" {
					t.Fatalf("%s accepted an unknown field", local)
				}
			}
			if got := current.endpoint.requests.Load(); got != before {
				t.Fatalf("the retained reads sent %d requests", got-before)
			}
			// Compare what the method returns with the values the reader decodes.
			for _, pair := range []struct {
				out  any
				read func() (any, error)
			}{
				{&wantLimits, func() (any, error) { return charger.CurrentLimits() }},
				{&wantStatus, func() (any, error) { return charger.Status() }},
			} {
				value, err := pair.read()
				if err != nil {
					t.Fatal(err)
				}
				raw, err := json.Marshal(value)
				if err != nil || json.Unmarshal(raw, pair.out) != nil {
					t.Fatalf("encode %s: %v", raw, err)
				}
			}
			if !reflect.DeepEqual(limits, wantLimits) || !reflect.DeepEqual(status, wantStatus) {
				t.Fatalf("limits %+v and status %+v, want %+v and %+v", limits, status, wantLimits, wantStatus)
			}
			if limits.Persistent.Reason != reader.ReasonNeverReceived || limits.Provisional.Reason != provisional || len(status.NativeRecords) != records ||
				status.Disposition != string(tesla.HSCQualifiedReadOnly) || status.OutboundAllowed {
				t.Fatalf("limits %+v and status %+v", limits, status)
			}
			return limits
		}
		check(1, reader.ReasonNeverReceived)
		checkChargerSetting(t, current.start, current.endpoint, current.cut)
		limits := check(3, "")
		if got := limits.Provisional; !got.Present || *got.LimitCurrentMaxAmps != 8 || *got.LimitTimeoutSeconds != 900 || *got.InhibitCharging || *got.ConfiguredCurrentAmps != 32 {
			t.Fatalf("provisional limit after the setting = %+v", got)
		}
	})
}
