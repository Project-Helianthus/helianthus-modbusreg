// Package manifestresult collects receipt input from manifest witness tests.
package manifestresult

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf16"
)

// Mode selects the manifest's rendering for structured values.
type Mode uint8

const (
	// Specification renders scalar values as pin text and arrays and objects as JSON.
	Specification Mode = iota
	// Retained renders all values as JSON and keeps their types in differences.
	Retained
)

type resultFile struct {
	Repository        string       `json:"repository"`
	Kind              string       `json:"kind"`
	Case              string       `json:"case"`
	Commit            string       `json:"commit"`
	DestinationCommit string       `json:"tested_destination_commit"`
	DonorCommit       string       `json:"tested_donor_sha"`
	OldStatus         int          `json:"old_status"`
	NewStatus         int          `json:"new_status"`
	OldOutput         string       `json:"old_output"`
	NewOutput         string       `json:"new_output"`
	Differences       []difference `json:"differences"`
	Compared          []string     `json:"compared"`
}

type difference struct {
	Case       string `json:"case"`
	Field      string `json:"field"`
	OldPresent bool   `json:"old_present"`
	Old        any    `json:"old"`
	New        any    `json:"new"`
}

type fieldValue struct {
	line string
	data any
}

func textValue(text string) fieldValue {
	return fieldValue{line: text, data: text}
}

// Result collects the observed fields of a witness case. A nil Result only logs.
type Result struct {
	mode     Mode
	observed map[string][]fieldValue
}

// New starts collection for a matching case with pins and an output directory.
// The cleanup belongs to top so it includes failures in sibling subtests.
func New(top *testing.T, caseID string, mode Mode) *Result {
	top.Helper()
	dir, rawPins := os.Getenv("BB04_RESULTS"), os.Getenv("MANIFEST_PINNED_FIELDS")
	if dir == "" || rawPins == "" || caseID == "" || caseID != os.Getenv("MANIFEST_CASE") {
		return nil
	}
	var pins map[string]string
	if err := json.Unmarshal([]byte(rawPins), &pins); err != nil {
		top.Errorf("decode manifest pins for %s: %v", caseID, err)
		return nil
	}
	if len(pins) == 0 {
		return nil
	}
	pinned := make(map[string]fieldValue, len(pins))
	for field, raw := range pins {
		if mode == Specification {
			// The manifest already rendered specification pins, including strings
			// that happen to look like JSON.
			pinned[field] = textValue(raw)
			continue
		}
		if raw == "absent" {
			continue
		}
		value, err := renderJSON(raw, mode)
		if err != nil {
			top.Errorf("decode manifest pin %s for %s: %v", field, caseID, err)
			return nil
		}
		pinned[field] = value
	}
	donor := os.Getenv("BB04_DONOR_SHA")
	r := &Result{mode: mode, observed: make(map[string][]fieldValue)}
	top.Cleanup(func() {
		r.write(top, dir, caseID, donor, pinned)
	})
	return r
}

// Logf formats and logs a field or metadata marker.
func (r *Result) Logf(t *testing.T, format string, args ...any) {
	t.Helper()
	r.Log(t, fmt.Sprintf(format, args...))
}

// Log prints a marker and collects its observed values when enabled.
func (r *Result) Log(t *testing.T, marker string) {
	t.Helper()
	t.Log(marker)
	if r == nil {
		return
	}
	if payload, ok := strings.CutPrefix(marker, "MANIFEST_META "); ok {
		for _, assignment := range strings.Fields(payload) {
			key, value, _ := strings.Cut(assignment, "=")
			switch key {
			case "origin", "quality", "source", "timing", "provenance":
				field := "template." + key
				r.observed[field] = append(r.observed[field], textValue(value))
			}
		}
		return
	}
	payload, _ := strings.CutPrefix(marker, "MANIFEST_FIELD ")
	field, value, err := markerObservation(payload, r.mode)
	if err != nil {
		t.Fatal(err)
	}
	r.observed[field] = append(r.observed[field], value)
}

func markerObservation(payload string, mode Mode) (string, fieldValue, error) {
	if strings.HasPrefix(payload, "{") {
		var marker struct {
			Field    string
			Observed json.RawMessage
		}
		if err := json.Unmarshal([]byte(payload), &marker); err != nil {
			return "", fieldValue{}, err
		}
		if marker.Field != "" && len(marker.Observed) > 0 {
			value, err := renderJSON(string(marker.Observed), mode)
			return marker.Field, value, err
		}
	} else if parts, ok := strings.CutPrefix(payload, "field="); ok {
		if field, rest, ok := strings.Cut(parts, " expected="); ok && field != "" {
			if _, observed, ok := strings.Cut(rest, " observed="); ok {
				return field, textValue(observed), nil
			}
		}
	}
	return "", fieldValue{}, fmt.Errorf("invalid manifest field marker: %q", payload)
}

func renderJSON(raw string, mode Mode) (fieldValue, error) {
	if !json.Valid([]byte(raw)) {
		return fieldValue{}, fmt.Errorf("invalid JSON value: %q", raw)
	}
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.UseNumber()
	var decoded any
	if err := decoder.Decode(&decoded); err != nil {
		return fieldValue{}, err
	}
	if mode == Specification {
		switch value := decoded.(type) {
		case nil:
			return textValue("None"), nil
		case bool:
			if value {
				return textValue("True"), nil
			}
			return textValue("False"), nil
		case string:
			return textValue(value), nil
		}
	}
	line, err := canonicalJSON(decoded)
	if mode == Specification {
		return textValue(line), err
	}
	return fieldValue{line: line, data: decoded}, err
}

func canonicalJSON(value any) (string, error) {
	var encoded bytes.Buffer
	encoder := json.NewEncoder(&encoded)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return "", err
	}
	var ascii strings.Builder
	for _, r := range strings.TrimSuffix(encoded.String(), "\n") {
		switch {
		case r < 0x7f:
			ascii.WriteByte(byte(r))
		case r <= 0xffff:
			fmt.Fprintf(&ascii, "\\u%04x", r)
		default:
			high, low := utf16.EncodeRune(r)
			fmt.Fprintf(&ascii, "\\u%04x\\u%04x", high, low)
		}
	}
	return ascii.String(), nil
}

func (r *Result) write(t *testing.T, dir, caseID, donor string, pinned map[string]fieldValue) {
	t.Helper()
	revision, err := exec.Command("git", "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatalf("read checkout revision: %v", err)
	}
	commit := strings.TrimSpace(string(revision))
	record := resultFile{Repository: "modbusreg", Kind: "row", Case: caseID,
		Commit: commit, DestinationCommit: commit, DonorCommit: donor}
	if t.Failed() {
		record.NewStatus = 1
	}
	record.OldOutput, record.NewOutput, record.Compared, record.Differences = compareFields(caseID, pinned, r.observed)
	data, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "BB04.row."+caseID+".json")
	if err := os.WriteFile(path, append(data, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
}

func compareFields(caseID string, pinned map[string]fieldValue, observed map[string][]fieldValue) (string, string, []string, []difference) {
	fields := make([]string, 0, len(pinned)+len(observed))
	for field := range pinned {
		fields = append(fields, field)
	}
	for field := range observed {
		if _, ok := pinned[field]; !ok {
			fields = append(fields, field)
		}
	}
	slices.Sort(fields)
	differences := []difference{}
	var oldOutput, newOutput strings.Builder
	for _, field := range fields {
		old, present := pinned[field]
		values := observed[field]
		if present {
			fmt.Fprintf(&oldOutput, "%s=%s\n", field, old.line)
			if len(values) == 0 {
				differences = append(differences, difference{Case: caseID, Field: field, OldPresent: true, Old: old.data})
			}
		}
		for i, value := range values {
			fmt.Fprintf(&newOutput, "%s=%s\n", field, value.line)
			if !present || i > 0 {
				differences = append(differences, difference{Case: caseID, Field: field, New: value.data})
			} else if old.line != value.line {
				differences = append(differences, difference{Case: caseID, Field: field, OldPresent: true, Old: old.data, New: value.data})
			}
		}
	}
	return oldOutput.String(), newOutput.String(), fields, differences
}
