package replay

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/life"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

type sunSpecRecordedWithdrawal struct {
	HubReadableAfter bool `json:"hub_readable_after"`
	ReadableAfter    bool `json:"readable_after"`
	ScopeWithdrawn   bool `json:"scope_withdrawn"`
}

func stopSunSpecReplay(t *testing.T, ctx context.Context, host *runtime.Runtime, ref life.Ref) {
	t.Helper()
	status, err := host.Snapshot(ref)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := host.SetDesired(ctx, ref, life.MethodStop, status.DesiredRevision); err != nil {
		t.Fatal(err)
	}
	for {
		status, err := host.Snapshot(ref)
		if err != nil {
			t.Fatal(err)
		}
		if status.ObservedState == life.ObservedStopped {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("SunSpec stop did not reconcile: %+v", status)
		case <-time.After(5 * time.Millisecond):
		}
	}
}

// A donor scope is readable while its binding can still supply current values.
// Retained facts from retired bindings remain available through the host.
func compareSunSpecWithdrawal(t *testing.T, ctx context.Context, host *runtime.Runtime, name string, frozen sunSpecRecordedWithdrawal, previous semreg.NativeBindingID) {
	t.Helper()
	cut, err := host.Tree().SemanticInput(semdriver.Filter{}).Capture(ctx, semdriver.Filter{})
	observed := sunSpecRecordedWithdrawal{HubReadableAfter: err == nil, ScopeWithdrawn: err == nil}
	var priorValue bool
	for _, snap := range cut.Snapshots {
		for _, binding := range snap.Bindings {
			if binding.BindingID == previous && binding.State == semreg.BindingCurrent {
				observed.ScopeWithdrawn = false
			}
		}
		for _, fact := range snap.Facts {
			for _, candidate := range fact.Candidates {
				if candidate.BindingID != nil && *candidate.BindingID == previous && candidate.Value != nil {
					priorValue = true
				}
			}
		}
	}
	observed.ReadableAfter = priorValue && !observed.ScopeWithdrawn
	want := sunSpecWithdrawalClass(t, frozen)
	got := sunSpecWithdrawalClass(t, observed)
	if err := compareSessionOutputs(name+"/fence", []string{"withdrawals"}, want, got, nil); err != nil {
		t.Fatal(err)
	}
}

func sunSpecWithdrawalClass(t *testing.T, output sunSpecRecordedWithdrawal) map[string]json.RawMessage {
	t.Helper()
	wire, err := json.Marshal(output)
	if err != nil {
		t.Fatal(err)
	}
	return map[string]json.RawMessage{"withdrawals": wire}
}

type sunSpecRecordedOutcome struct {
	Started      bool `json:"started"`
	NativeClosed bool `json:"native_closed"`
}

func compareSunSpecLifecycle(t *testing.T, ctx context.Context, stopped <-chan semdriver.CloseReport, name string, frozen sunSpecRecordedOutcome) {
	t.Helper()
	var report semdriver.CloseReport
	select {
	case report = <-stopped:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	want, err := json.Marshal(frozen)
	if err != nil {
		t.Fatal(err)
	}
	// The test only reaches this comparison after that Session's Start
	// returns successfully and its managed publication has been captured.
	got, err := json.Marshal(sunSpecRecordedOutcome{Started: true, NativeClosed: report.Confirmed && report.Err == nil})
	if err != nil {
		t.Fatal(err)
	}
	expected := map[string]json.RawMessage{"outcomes": want}
	observed := map[string]json.RawMessage{"outcomes": got}
	if err := compareSessionOutputs(name, []string{"outcomes"}, expected, observed, nil); err != nil {
		t.Fatal(err)
	}
}
