package replay

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func TestSessionComparisonRequiresExactNamedDifference(t *testing.T) {
	const caseID = "sunspec-first-incarnation"
	const field = "/publications/0/temperature/value"
	frozen := comparisonOutput(`[{"temperature":{"value":0,"unit":"celsius"}}]`)
	observed := comparisonOutput(`[{"temperature":{"value":273.15,"unit":"kelvin"}}]`)
	approved := []difference{
		{caseID, field, json.RawMessage(`0`), json.RawMessage(`273.15`)},
		{caseID, "/publications/0/temperature/unit", json.RawMessage(`"celsius"`), json.RawMessage(`"kelvin"`)},
	}
	if err := compareSession(caseID, frozen, observed, approved); err != nil {
		t.Fatal(err)
	}
	t.Run("additional field", func(t *testing.T) {
		changed := comparisonOutput(`[{"temperature":{"value":273.15,"unit":"kelvin","estimated":false}}]`)
		err := compareSession(caseID, frozen, changed, approved)
		if err == nil || !strings.Contains(err.Error(), "/publications/0/temperature/estimated") {
			t.Fatalf("additional output was not reported: %v", err)
		}
	})
	t.Run("additional output class", func(t *testing.T) {
		changed := comparisonOutput(`[{"temperature":{"value":273.15,"unit":"kelvin"}}]`)
		changed["extra"] = json.RawMessage(`[]`)
		err := compareSession(caseID, frozen, changed, approved)
		if err == nil || !strings.Contains(err.Error(), "extra") {
			t.Fatalf("additional output class was not reported: %v", err)
		}
	})
	t.Run("different case", func(t *testing.T) {
		if err := compareSession("sunspec-generation-replacement", frozen, observed, approved); err == nil {
			t.Fatal("an approval applied to a different case")
		}
	})
	t.Run("different value", func(t *testing.T) {
		wrongValue := comparisonOutput(`[{"temperature":{"value":273.16,"unit":"kelvin"}}]`)
		if err := compareSession(caseID, frozen, wrongValue, approved); err == nil {
			t.Fatal("an approval covered a different value")
		}
	})
	t.Run("different old value", func(t *testing.T) {
		different := comparisonOutput(`[{"temperature":{"value":1,"unit":"celsius"}}]`)
		if err := compareSession(caseID, different, observed, approved); err == nil {
			t.Fatal("an approval covered a different old value")
		}
	})
	t.Run("different field", func(t *testing.T) {
		wrongField := append([]difference(nil), approved...)
		wrongField[0].field = "/publications/0/temperature/estimate"
		if err := compareSession(caseID, frozen, observed, wrongField); err == nil {
			t.Fatal("an approval covered a different field")
		}
	})
	t.Run("unused approval", func(t *testing.T) {
		if err := compareSession(caseID, frozen, frozen, approved); err == nil {
			t.Fatal("an unexecuted difference passed")
		}
	})
}

func TestSessionComparisonDistinguishesAbsenceFromNull(t *testing.T) {
	frozen := comparisonOutput(`[{}]`)
	observed := comparisonOutput(`[{"readback":null}]`)
	approved := []difference{{"rs485-storage-first-incarnation", "/publications/0/readback", nil, json.RawMessage(`null`)}}
	if err := compareSession("rs485-storage-first-incarnation", frozen, observed, approved); err != nil {
		t.Fatal(err)
	}
	if err := compareSession("rs485-storage-first-incarnation", frozen, observed, nil); err == nil {
		t.Fatal("a new null field matched an absent field")
	}
	delete(observed, "acquisitions")
	if err := compareSession("rs485-storage-first-incarnation", frozen, observed, approved); err == nil {
		t.Fatal("a missing output class matched an empty class")
	}
}

func comparisonOutput(publications string) map[string]json.RawMessage {
	classes := make(map[string]json.RawMessage, len(sessionClasses))
	for _, class := range sessionClasses {
		classes[class] = json.RawMessage(`[]`)
	}
	classes["publications"] = json.RawMessage(publications)
	return classes
}

func TestSessionComparisonReportsExactEvidenceGap(t *testing.T) {
	const session = "logger-tcp"
	frozen := comparisonOutput(`[{"temperature":0}]`)
	observed := comparisonOutput(`[{"temperature":0,"energy":42}]`)
	reported, err := reportSessionDifferences(session, frozen, observed, nil)
	if err != nil || len(reported) != 1 || reported[0] != "/publications/0/energy: (absent) → 42" {
		t.Fatalf("reported %q, err %v", reported, err)
	}
	withAdditional := comparisonOutput(`[{"temperature":1,"energy":42}]`)
	if err := compareSession(session, frozen, withAdditional, nil); err == nil ||
		!strings.Contains(err.Error(), "/publications/0/temperature") {
		t.Fatalf("the gap also covered the additional change: %v", err)
	}
	wrongGap := comparisonOutput(`[{"temperature":0,"energy":43}]`)
	if err := compareSession(session, frozen, wrongGap, nil); err == nil ||
		!strings.Contains(err.Error(), "(absent) → 43") {
		t.Fatalf("the gap also covered a different value: %v", err)
	}
}

func TestSessionObservationsDoNotEstablishParity(t *testing.T) {
	const session = "logger-tcp"
	frozen := comparisonOutput(`[{"temperature":0}]`)
	observed := comparisonOutput(`[{"temperature":273.15,"energy":42}]`)
	approved := []difference{{session, "/publications/0/temperature", json.RawMessage(`0`), json.RawMessage(`273.15`)}}
	reported, err := reportSessionDifferences(session, frozen, observed, approved)
	if err != nil || len(reported) != 1 || reported[0] != "/publications/0/energy: (absent) → 42" {
		t.Fatalf("observations: %v, %v", reported, err)
	}
	if err := compareSession(session, frozen, observed, approved); err == nil {
		t.Fatal("an observation outside the approved exceptions established parity")
	}
	if _, err := reportSessionDifferences(session, frozen, observed, nil); err != nil {
		t.Fatalf("reporting unapproved observations: %v", err)
	}
	if _, err := reportSessionDifferences(session, frozen, frozen, approved); err == nil {
		t.Fatal("reporting did not check the approved temperature change")
	}
}

func TestSessionFixtureRejectsGapAllowlist(t *testing.T) {
	const fixture = `[{"name":"logger-tcp","input":{},"expected":{},"approved_changes":[],"additions_regression_pins":[],"open_comparisons":[],"gaps":[{"field":"/sends/38","new":{"unit":1}}]}]`
	if _, err := decodeSessionFixtures([]byte(fixture)); err == nil || !strings.Contains(err.Error(), `unknown field "gaps"`) {
		t.Fatalf("fixture accepted a gap allowlist: %v", err)
	}
}

func TestSessionFixtureRequiresOpenComparisonCause(t *testing.T) {
	const fixture = `[{"name":"logger-tcp","input":{},"expected":{},"approved_changes":[],"additions_regression_pins":[],"open_comparisons":[{"field":"/outcomes/0","old":false,"new":true}]}]`
	if _, err := decodeSessionFixtures([]byte(fixture)); err == nil || !strings.Contains(err.Error(), "cause") {
		t.Fatalf("fixture accepted an open comparison without a cause: %v", err)
	}
}

func TestSessionFixtureRejectsUnknownOpenComparisonCause(t *testing.T) {
	const fixture = `[{"name":"dongle-tcp","input":{},"expected":{},"approved_changes":[],"additions_regression_pins":[],"open_comparisons":[{"field":"/outcomes/0","old":false,"run":"default","cause":"real-time pacing"}]}]`
	if _, err := decodeSessionFixtures([]byte(fixture)); err != nil {
		t.Fatal(err)
	}
	mutated := strings.Replace(fixture, "real-time pacing", "real-time pacing or another reason", 1)
	if _, err := decodeSessionFixtures([]byte(mutated)); err == nil ||
		!strings.Contains(err.Error(), `unknown cause "real-time pacing or another reason"`) {
		t.Fatalf("fixture accepted an unknown open comparison cause: %v", err)
	}
}

func TestSessionFixtureRequiresEveryListedDifference(t *testing.T) {
	const data = `[{"name":"dongle-tcp","input":{},"expected":{},
		"approved_changes":[{"field":"/publications/0/temperature","old":0,"new":273.15,"run":"default","rule":"Convert Celsius to kelvin"}],
		"additions_regression_pins":[{"field":"/publications/0/energy","new":42,"run":"default"}],
		"open_comparisons":[{"field":"/publications/1","old":{"reused":false},"run":"default","cause":"real-time pacing"}]}]`
	fixtures, err := decodeSessionFixtures([]byte(data))
	if err != nil {
		t.Fatal(err)
	}
	fixture := fixtures[0]
	frozen := comparisonOutput(`[{"temperature":0},{"reused":false}]`)
	observed := comparisonOutput(`[{"temperature":273.15,"energy":42}]`)
	listed, counts := fixture.differences("default")
	if counts != [3]int{1, 1, 1} {
		t.Fatalf("got list counts %v", counts)
	}
	if err := compareSession(fixture.Name, frozen, observed, listed); err != nil {
		t.Fatal(err)
	}
	for _, changed := range []string{
		`[{"temperature":273.15}]`,
		`[{"temperature":273.15,"energy":43}]`,
		`[{"temperature":273.15,"energy":42},{"reused":false}]`,
		`[{"temperature":273.15,"energy":42,"unexpected":0}]`,
	} {
		if err := compareSession(fixture.Name, frozen, comparisonOutput(changed), listed); err == nil {
			t.Errorf("accepted changed observation %s", changed)
		}
	}
	if listed, _ := fixture.differences("full"); len(listed) != 0 {
		t.Fatalf("default-run differences applied to the full run: %v", listed)
	}
}

func TestDongleStartupKeepsSupplementalWirePositions(t *testing.T) {
	wire := make([]json.RawMessage, dongleStartupExchanges)
	for index := range wire {
		wire[index] = json.RawMessage(`"recorded"`)
	}
	frozen := comparisonOutput(`[]`)
	observed := comparisonOutput(`[]`)
	for _, class := range []string{"sends", "acquisitions"} {
		frozen[class] = replayJSON(t, append(wire, json.RawMessage(`"skipped"`)))
		observed[class] = replayJSON(t, append(wire, json.RawMessage(`"supplemental"`)))
	}
	compareDongleStartupPositions(t, frozen, observed)
	diff, err := reportSessionDifferences("dongle-tcp", frozen, observed, nil)
	want := []string{
		`/acquisitions/18: "skipped" → (absent)`,
		`/acquisitions/19: (absent) → "supplemental"`,
		`/sends/18: "skipped" → (absent)`,
		`/sends/19: (absent) → "supplemental"`,
	}
	if err != nil || !slices.Equal(diff, want) {
		t.Fatalf("wire differences = %v, %v, want %v", diff, err, want)
	}
}
