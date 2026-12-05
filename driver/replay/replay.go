// Package replay compares observations from the managed Modbus factory with
// the frozen sessions that supplied the independent expected behavior.
package replay

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
)

var sessionClasses = []string{"acquisitions", "sends", "publications", "withdrawals", "outcomes"}

// A difference names a single field in one session. A nil operand denotes an
// absent field. JSON null is a present operand and compares as its own value.
type difference struct {
	caseID, field string
	old, new      json.RawMessage
}

type value struct {
	data    any
	present bool
}

func decodeValue(raw json.RawMessage) (value, error) {
	if raw == nil {
		return value{}, nil
	}
	if !json.Valid(raw) {
		return value{}, errors.New("invalid JSON operand")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var data any
	if err := decoder.Decode(&data); err != nil {
		return value{}, err
	}
	return value{data: data, present: true}, nil
}

// compareSession compares the five classes observed through the driver
// contract. Served API responses belong to the separate host comparisons.
func compareSession(caseID string, frozen, observed map[string]json.RawMessage, approved []difference) error {
	_, err := compareWithGaps(caseID, frozen, observed, approved, nil)
	return err
}

// Exact evidence gaps are reported independently of approved changes.
func compareWithGaps(caseID string, frozen, observed map[string]json.RawMessage, approved, gaps []difference) ([]string, error) {
	classes := sessionClasses
	changes := make(map[string][2]value)
	for _, class := range classes {
		old, oldErr := decodeValue(frozen[class])
		new, newErr := decodeValue(observed[class])
		if oldErr != nil || newErr != nil || !old.present || !new.present {
			return nil, fmt.Errorf("%s: missing or invalid %s class", caseID, class)
		}
		compareValues(changes, "/"+class, old, new)
	}
	for _, output := range []map[string]json.RawMessage{frozen, observed} {
		if unknown := unknownSessionClasses(output, classes); len(unknown) != 0 {
			return nil, fmt.Errorf("%s: unexpected output classes: %s", caseID, strings.Join(unknown, ", "))
		}
	}
	var reported []string
	for _, gap := range gaps {
		actual := changes[gap.field]
		if !removeDifference(caseID, changes, gap) {
			return nil, fmt.Errorf("%s: evidence gap changed at %s: %s → %s", caseID, gap.field, formatOperand(actual[0]), formatOperand(actual[1]))
		}
		reported = append(reported, fmt.Sprintf("%s: %s → %s", gap.field, formatOperand(actual[0]), formatOperand(actual[1])))
	}
	return reported, matchDifferences(caseID, changes, approved)
}

func unknownSessionClasses(output map[string]json.RawMessage, classes []string) []string {
	var unknown []string
	for class := range output {
		if !slices.Contains(classes, class) {
			unknown = append(unknown, class)
		}
	}
	sort.Strings(unknown)
	return unknown
}

func compareValues(changes map[string][2]value, field string, old, new value) {
	if reflect.DeepEqual(old, new) {
		return
	}
	oldFields, newFields := valueFields(old), valueFields(new)
	if oldFields == nil || newFields == nil || reflect.TypeOf(old.data) != reflect.TypeOf(new.data) {
		changes[field] = [2]value{old, new}
		return
	}
	for key, oldField := range oldFields {
		compareValues(changes, field+"/"+jsonPointerKey(key), oldField, newFields[key])
	}
	for key, newField := range newFields {
		if _, present := oldFields[key]; !present {
			compareValues(changes, field+"/"+jsonPointerKey(key), value{}, newField)
		}
	}
}

func valueFields(v value) map[string]value {
	switch data := v.data.(type) {
	case map[string]any:
		fields := make(map[string]value, len(data))
		for key, child := range data {
			fields[key] = value{data: child, present: true}
		}
		return fields
	case []any:
		fields := make(map[string]value, len(data))
		for index, child := range data {
			fields[strconv.Itoa(index)] = value{data: child, present: true}
		}
		return fields
	}
	return nil
}

func jsonPointerKey(key string) string {
	return strings.ReplaceAll(strings.ReplaceAll(key, "~", "~0"), "/", "~1")
}

func matchDifferences(caseID string, changes map[string][2]value, approved []difference) error {
	var problems []string
	for _, entry := range approved {
		if entry.caseID != caseID {
			continue
		}
		if !removeDifference(caseID, changes, entry) {
			problems = append(problems, "approved difference did not match "+entry.field)
		}
	}
	for field := range changes {
		problems = append(problems, fmt.Sprintf("unapproved difference at %s: %s → %s", field, formatOperand(changes[field][0]), formatOperand(changes[field][1])))
	}
	if len(problems) == 0 {
		return nil
	}
	sort.Strings(problems)
	return fmt.Errorf("%s: %s", caseID, strings.Join(problems, "; "))
}

func removeDifference(caseID string, changes map[string][2]value, entry difference) bool {
	old, oldErr := decodeValue(entry.old)
	new, newErr := decodeValue(entry.new)
	change, found := changes[entry.field]
	if caseID != entry.caseID || !found || oldErr != nil || newErr != nil || !reflect.DeepEqual(change, [2]value{old, new}) {
		return false
	}
	delete(changes, entry.field)
	return true
}

func formatOperand(v value) string {
	if !v.present {
		return "(absent)"
	}
	data, _ := json.Marshal(v.data)
	return string(data)
}
