package replay

import (
	"encoding/json"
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
	t.Run("unused approval", func(t *testing.T) {
		if err := compareSession(caseID, frozen, frozen, approved); err == nil {
			t.Fatal("an unexecuted difference passed")
		}
	})
}

func TestSessionComparisonDistinguishesAbsenceFromNull(t *testing.T) {
	frozen := comparisonOutput(`[{}]`)
	observed := comparisonOutput(`[{"readback":null}]`)
	approved := []difference{{"gen3", "/publications/0/readback", nil, json.RawMessage(`null`)}}
	if err := compareSession("gen3", frozen, observed, approved); err != nil {
		t.Fatal(err)
	}
	if err := compareSession("gen3", frozen, observed, nil); err == nil {
		t.Fatal("a new null field matched an absent field")
	}
	delete(observed, "acquisitions")
	if err := compareSession("gen3", frozen, observed, approved); err == nil {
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
