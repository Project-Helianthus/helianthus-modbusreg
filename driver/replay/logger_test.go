package replay

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"testing"

	sem "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
)

const loggerRecordedCycles = 2

func checkLoggerRecordedCuts(t *testing.T, fixture sessionFixture, observed replayOutput) []string {
	t.Helper()
	if publications, withdrawals, outcomes := len(observed.publications), len(observed.withdrawals), len(observed.outcomes); publications != loggerRecordedCycles || withdrawals != 0 || outcomes != loggerRecordedCycles {
		t.Errorf("logger wire recording covers 2 publications, 0 withdrawals and 2 outcomes, got %d, %d and %d", publications, withdrawals, outcomes)
	}
	var frozen []struct{ Step string }
	decodeReplay(t, fixture.Expected["outcomes"], &frozen)
	var unrecorded []string
	for index, cut := range frozen {
		if index >= loggerRecordedCycles {
			unrecorded = append(unrecorded, cut.Step)
		}
	}
	return unrecorded
}

func loggerExpectedCuts(t *testing.T, fixture sessionFixture) map[string]json.RawMessage {
	t.Helper()
	expected := replayOutput{}.classes(t)
	expected["sends"], expected["acquisitions"] = fixture.Expected["sends"], fixture.Expected["acquisitions"]
	for _, class := range []string{"publications", "outcomes"} {
		var rows []json.RawMessage
		decodeReplay(t, fixture.Expected[class], &rows)
		expected[class] = replayJSON(t, rows[:loggerRecordedCycles])
	}
	return expected
}

func loggerDrivenExpectations(t *testing.T, fixture sessionFixture) map[string]json.RawMessage {
	t.Helper()
	expected := replayOutput{}.classes(t)
	expected["withdrawals"] = fixture.Expected["withdrawals"]
	// Compare the driven guard change with the incomplete-listing cut. The
	// other two cuts have no driven observation.
	var publications, outcomes []json.RawMessage
	decodeReplay(t, fixture.Expected["publications"], &publications)
	decodeReplay(t, fixture.Expected["outcomes"], &outcomes)
	expected["publications"] = replayJSON(t, []json.RawMessage{publications[3], publications[2], publications[4]})
	expected["outcomes"] = replayJSON(t, []json.RawMessage{outcomes[3], outcomes[2], outcomes[4]})
	return expected
}

func TestLoggerIdentifiesCutsWithoutRecordedWire(t *testing.T) {
	for _, fixture := range loadSessions(t) {
		if fixture.Name == "logger-tcp" {
			observed := replayOutput{publications: make([]any, 2), outcomes: make([]any, 2)}
			got := checkLoggerRecordedCuts(t, fixture, observed)
			want := []string{"lose-child-identity", "incomplete-listing", "restore-child"}
			if !slices.Equal(got, want) {
				t.Fatalf("cuts without recorded wire: got %v, want %v", got, want)
			}
			return
		}
	}
	t.Fatal("missing logger session")
}

func TestLoggerWireRecordingRejectsSyntheticContinuation(t *testing.T) {
	t.Parallel()
	for _, fixture := range loadSessions(t) {
		if fixture.Name != "logger-tcp" {
			continue
		}
		var input huaweiInput
		decodeReplay(t, fixture.Input, &input)
		if err := checkHuaweiWireRecording(t, fixture, input.Exchanges); err != nil {
			t.Fatal(err)
		}
		synthetic := input.Exchanges[0]
		synthetic.Step = "lose-child-identity"
		synthetic.Reply = "03020008"
		err := checkHuaweiWireRecording(t, fixture, append(input.Exchanges, synthetic))
		if err == nil || !strings.Contains(err.Error(), "/sends/38") || !strings.Contains(err.Error(), "/acquisitions/38") {
			t.Fatalf("synthetic continuation must be rejected against the frozen wire: %v", err)
		}
		mutated := append([]huaweiExchange(nil), input.Exchanges...)
		mutated[0].Reply = synthetic.Reply
		err = checkHuaweiWireRecording(t, fixture, mutated)
		if err == nil || !strings.Contains(err.Error(), "/acquisitions/0/response_pdu_hex") {
			t.Fatalf("rewritten response must be rejected against the frozen wire: %v", err)
		}
		return
	}
	t.Fatal("missing logger session")
}

func loggerCounterChange(t *testing.T, exchanges []huaweiExchange) []huaweiExchange {
	t.Helper()
	for index, exchange := range exchanges {
		if exchange.Step == "refresh-guard-held-child-timeout" {
			exchange.Step = "guard-changed"
			exchange.Reply = "03020008"
			return append(exchanges[:index:index], exchange)
		}
	}
	t.Fatal("logger refresh guard is missing")
	return nil
}

func recordLoggerCounterChange(t *testing.T, result *replayOutput, session *replaySession, batch sem.PublicationBatch,
	prior map[sem.CandidateID]sem.FactCandidate, native huaweiCycle, step string,
) {
	t.Helper()
	if native.Outcome != "INCOMPLETE" || native.Reason != "guard_changed" {
		t.Fatalf("driven counter change: %+v", native)
	}
	for _, unit := range []byte{1, 2} {
		want := huaweiChild{UnitID: unit, Evidence: "STALE", Reason: "listing_unconfirmed"}
		if !slices.Contains(native.Children, want) {
			t.Fatalf("changed counter cycle did not retain unit %d: %+v", unit, native.Children)
		}
	}
	checkRetainedReceipts(t, batch.FactUpserts, prior, true)
	pubUnits := make(map[int]bool)
	for key := range batchFacts(t, session, batch, huaweiFactKey) {
		prefix, _, _ := strings.Cut(key, "/")
		unit, err := strconv.Atoi(prefix)
		if err != nil {
			t.Fatalf("driven publication has no child unit: %s", key)
		}
		pubUnits[unit] = true
	}
	units := make([]int, 0, len(pubUnits))
	for unit := range pubUnits {
		units = append(units, unit)
	}
	slices.Sort(units)
	result.outcomes = append(result.outcomes, map[string]any{"step": step, "children": len(native.Children), "cycle_outcome": native.Outcome})
	result.publications = append(result.publications, map[string]any{
		"step": "publish-" + step, "cycle_outcome": native.Outcome, "published_units": units,
	})
	t.Logf("driven %s: %s %s, %d published candidates", step, native.Outcome, native.Reason, len(batch.FactUpserts))
}

func checkLoggerCounterChange(t *testing.T, session *replaySession) {
	t.Helper()
	for _, batch := range session.batches {
		if len(batch.FactWithdrawals) != 0 {
			t.Fatalf("changed counter withdrew %v", batch.FactWithdrawals)
		}
	}
	units := map[string]bool{}
	for _, fact := range session.facts {
		unit, _, _ := strings.Cut(huaweiFactKey(fact, session.resources), "/")
		units[unit] = true
	}
	if !units["1"] || !units["2"] {
		t.Fatalf("changed counter lost a child publication: %v", units)
	}
	t.Log("driven listing counter change retained both children without withdrawal")
}

func TestLoggerDrivenCounterChangeRetainsChildren(t *testing.T) {
	t.Parallel()
	for _, fixture := range loadSessions(t) {
		if fixture.Name == "logger-tcp" {
			input := recordedHuaweiInput(t, fixture)
			input.Exchanges = loggerCounterChange(t, input.Exchanges)
			// A changed guard returns before the second cycle's monitoring reads.
			input.Additional = slices.DeleteFunc(input.Additional, func(exchange huaweiAdditionalExchange) bool {
				return exchange.After >= len(input.Exchanges)
			})
			observed := runHuaweiReplay(t, fixture.Name, input, huaweiDriven)
			// The first cycle warms up the instance. The driven guard change
			// is compared to the later publication and outcome cuts only.
			continuation := replayOutput{publications: observed.publications[1:], outcomes: observed.outcomes[1:]}
			compareFixture(t, fixture, "driven", loggerDrivenExpectations(t, fixture), continuation)
			return
		}
	}
	t.Fatal("missing logger session")
}
