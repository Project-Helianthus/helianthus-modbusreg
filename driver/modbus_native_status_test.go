package driver

import (
	"context"
	"encoding/json"
	"errors"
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
