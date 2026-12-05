package replay

import (
	"context"
	"encoding/hex"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	sem "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
)

// The final logger cuts have no recorded wire exchanges. Reuse the recorded
// inventory and monitoring replies with counter and routed-identity changes.
func loggerContinuation(input huaweiInput) []huaweiAdditionalExchange {
	after := len(input.Exchanges)
	var exchanges []huaweiAdditionalExchange
	add := func(step string, wire huaweiExchange) {
		wire.Step = step
		exchanges = append(exchanges, huaweiAdditionalExchange{After: after, huaweiExchange: wire})
	}
	counter := func(step, reply string) {
		add(step, huaweiExchange{Unit: 0, PDU: "03fff10001", Reply: reply})
	}
	inventory := func(step, before, after string) {
		counter(step, before)
		for _, wire := range input.Exchanges {
			if wire.Unit == 0 && strings.HasPrefix(wire.PDU, "2b0e03") {
				add(step, wire)
			}
		}
		counter(step, after)
	}
	identify := func(step, count string, loseChild bool) {
		inventory(step, count, count)
		for _, wire := range input.Exchanges {
			if wire.Step != "refresh-identification" || (wire.Unit == 0 && wire.PDU != "2b0e0100") {
				continue
			}
			if loseChild && wire.Unit == 2 {
				if wire.PDU == "037530000f" {
					model := make([]byte, 30)
					copy(model, "fixture-family-conflict")
					wire.Reply = "031e" + hex.EncodeToString(model)
					add(step, wire)
				}
				continue
			}
			add(step, wire)
			if wire.Unit == 0 {
				for _, extra := range input.Additional {
					if extra.After == 16 {
						add(step, extra.huaweiExchange)
					}
				}
			}
		}
		for _, wire := range input.Additional {
			if wire.Unit == 11 && wire.After == 30 {
				add(step, wire.huaweiExchange)
			}
		}
	}

	counter("requalify-before-identity-loss", "03020008")
	identify("lose-child-identity", "03020008", true)
	counter("requalify-before-incomplete-listing", "03020009")
	inventory("incomplete-listing", "03020009", "0302000a")
	identify("restore-child", "0302000a", false)
	return exchanges
}

func recordLoggerContinuation(t *testing.T, ctx context.Context, session *replaySession, result *replayOutput) {
	t.Helper()
	steps := []struct{ outcome, publication string }{
		{"requalify-before-identity-loss", "publish-before-identity-loss"},
		{"lose-child-identity", "publish-lost-child"},
		{"requalify-before-incomplete-listing", "publish-before-incomplete-listing"},
		{"incomplete-listing", "publish-incomplete"},
		{"restore-child", "publish-restored"},
	}
	prior := make(map[sem.CandidateID]sem.FactCandidate)
	identification := session.batch(t, ctx, 0)
	initialValues := batchFacts(t, session, identification, huaweiFactKey)
	for _, batch := range []int{0, 1} {
		for _, fact := range session.batch(t, ctx, batch).FactUpserts {
			prior[fact.CandidateID] = fact
		}
	}
	var precedingOutcome, precedingPublication map[string]any
	for i, step := range steps {
		cycle := i + 3
		native := waitHuaweiCycle(t, ctx, session, cycle)
		batch := session.batch(t, ctx, cycle-1)
		if native.Outcome == "INCOMPLETE" {
			checkRetainedReceipts(t, batch.FactUpserts, prior, true)
		}
		published, withdrawn, values := loggerCut(t, session, batch, prior)
		checkLoggerCutValues(t, step.publication, published, initialValues, values)
		publication := map[string]any{"step": step.publication, "published_units": published}
		outcome := map[string]any{"step": step.outcome}
		if len(withdrawn) != 0 {
			result.withdrawals = append(result.withdrawals, map[string]any{"step": step.publication, "withdrawn_units": withdrawn})
		}
		switch step.outcome {
		case "requalify-before-identity-loss", "requalify-before-incomplete-listing":
			outcome["cycle"] = native
			precedingOutcome, precedingPublication = outcome, publication
			continue
		case "lose-child-identity":
			outcome["children"] = native.Children
			for _, child := range native.Children {
				if child.Evidence == "WITHHELD" && child.Reason == "identity_mismatch" {
					outcome["victim_unit"] = child.UnitID
				}
			}
		case "incomplete-listing":
			outcome["cycle_outcome"], outcome["children"] = native.Outcome, len(native.Children)
			outcome["reason"] = native.Reason
		case "restore-child":
			outcome["cycle"] = native.Cycle
		}
		publication["cycle_outcome"] = native.Outcome
		if precedingOutcome != nil {
			outcome["preceding_cycle"] = precedingOutcome
			publication["preceding_publication"] = precedingPublication
			precedingOutcome, precedingPublication = nil, nil
		}
		result.outcomes = append(result.outcomes, outcome)
		result.publications = append(result.publications, publication)
		t.Logf("%s: cycle %d %s %s, published units %v, withdrawn units %v", step.outcome, cycle, native.Outcome, native.Reason, published, withdrawn)
	}
}

func loggerCut(t *testing.T, session *replaySession, batch sem.PublicationBatch, candidates map[sem.CandidateID]sem.FactCandidate) ([]int, []int, map[string]any) {
	t.Helper()
	session.mu.Lock()
	defer session.mu.Unlock()
	units := func(facts map[sem.CandidateID]sem.FactCandidate) []int {
		result := []int{}
		for _, fact := range facts {
			unit, _, _ := strings.Cut(huaweiFactKey(fact, session.resources), "/")
			if unit == "plant" {
				continue
			}
			value, err := strconv.Atoi(unit)
			if err != nil {
				t.Fatalf("cannot identify logger unit for candidate %s: %v", fact.CandidateID, err)
			}
			if !slices.Contains(result, value) {
				result = append(result, value)
			}
		}
		slices.Sort(result)
		return result
	}
	withdrawals := make(map[sem.CandidateID]sem.FactCandidate)
	for _, id := range batch.FactWithdrawals {
		fact, ok := candidates[id]
		if !ok {
			t.Fatalf("unknown withdrawn candidate %s", id)
		}
		withdrawals[id] = fact
		delete(candidates, id)
	}
	for _, fact := range batch.FactUpserts {
		candidates[fact.CandidateID] = fact
	}
	facts := make([]sem.FactCandidate, 0, len(candidates))
	for _, fact := range candidates {
		facts = append(facts, fact)
	}
	return units(candidates), units(withdrawals), factValues(t, facts, session.resources, huaweiFactKey)
}

func checkLoggerCutValues(t *testing.T, step string, units []int, initial, observed map[string]any) {
	t.Helper()
	// Each recorded logger cut keeps the identification values of the units
	// it publishes. TestRecordedSessions compares the identification values
	// against the recording and checks the published unit set at every cut.
	expected := make(map[string]any)
	for _, unit := range units {
		prefix := strconv.Itoa(unit) + "/"
		for key, value := range initial {
			if strings.HasPrefix(key, prefix) {
				expected[key] = value
			}
		}
	}
	if !reflect.DeepEqual(expected, observed) {
		t.Errorf("%s changed the recorded values of the remaining children", step)
	}
}
