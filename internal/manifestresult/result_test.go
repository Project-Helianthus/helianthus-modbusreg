package manifestresult

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestEqualOutputUsesFieldOrder(t *testing.T) {
	old, new, fields, diffs := compareFields("case", map[string]fieldValue{
		"z": textValue("last"), "a": textValue(""),
	}, map[string][]fieldValue{"z": {textValue("last")}, "a": {textValue("")}})
	if old != "a=\nz=last\n" || new != old || !reflect.DeepEqual(fields, []string{"a", "z"}) || diffs == nil || len(diffs) != 0 {
		t.Fatalf("comparison: old=%q new=%q compared=%v differences=%v", old, new, fields, diffs)
	}
}

func TestOutputChangesTrackFieldOccurrences(t *testing.T) {
	old, new, fields, diffs := compareFields("case", map[string]fieldValue{
		"changed": textValue("before"), "removed": textValue(""), "repeated": textValue("first"),
	}, map[string][]fieldValue{
		"changed": {textValue("after")}, "added": {textValue("")}, "repeated": {textValue("first"), textValue("second")},
	})
	want := []difference{
		{Case: "case", Field: "added", New: ""},
		{Case: "case", Field: "changed", OldPresent: true, Old: "before", New: "after"},
		{Case: "case", Field: "removed", OldPresent: true, Old: ""},
		{Case: "case", Field: "repeated", New: "second"},
	}
	if old != "changed=before\nremoved=\nrepeated=first\n" || new != "added=\nchanged=after\nrepeated=first\nrepeated=second\n" ||
		!reflect.DeepEqual(fields, []string{"added", "changed", "removed", "repeated"}) || !reflect.DeepEqual(diffs, want) {
		t.Fatalf("comparison: old=%q new=%q compared=%v differences=%+v", old, new, fields, diffs)
	}
}

func TestSpecificationFieldsUsePinSpelling(t *testing.T) {
	for _, tc := range []struct{ raw, want string }{
		{`null`, "None"}, {`true`, "True"}, {`false`, "False"}, {`123`, "123"},
		{`"  two=words  "`, "  two=words  "},
		{`{"z": "<&>", "a": "é"}`, `{"a":"\u00e9","z":"<&>"}`},
		{`[null,true,{"z":2,"a":1}]`, `[null,true,{"a":1,"z":2}]`},
	} {
		got, err := renderJSON(tc.raw, Specification)
		if err != nil || got != textValue(tc.want) {
			t.Errorf("%s rendered as %+v, err %v, want %q", tc.raw, got, err, tc.want)
		}
	}
}

func TestRetainedFieldsReencodeDecodedValues(t *testing.T) {
	raw, err := json.Marshal(struct {
		Z string `json:"z"`
		A string `json:"a"`
	}{"<&>", "é😀"})
	if err != nil {
		t.Fatal(err)
	}
	before, err := renderJSON(string(raw), Retained)
	if err != nil || before.line != `{"a":"\u00e9\ud83d\ude00","z":"<&>"}` {
		t.Fatalf("retained value = %q, err %v", before.line, err)
	}
	after, err := renderJSON(`[true, null, 123]`, Retained)
	if err != nil {
		t.Fatal(err)
	}
	_, _, _, diffs := compareFields("case", map[string]fieldValue{"data": before}, map[string][]fieldValue{"data": {after}})
	want := []difference{{
		Case: "case", Field: "data", OldPresent: true,
		Old: map[string]any{"a": "é😀", "z": "<&>"}, New: []any{true, nil, json.Number("123")},
	}}
	if !reflect.DeepEqual(diffs, want) {
		t.Fatalf("differences = %#v, want %#v", diffs, want)
	}
}

func TestResultUsesTopLevelStatus(t *testing.T) {
	const caseID = "synthetic-case"
	const childKey = "MANIFEST_RESULT_TEST_CHILD"
	const filename = "BB04.row." + caseID + ".json"
	if os.Getenv(childKey) == "1" {
		t.Run("witness", func(sub *testing.T) {
			result := New(t, caseID, Specification)
			sub.Logf("MANIFEST_RESULT case=%s row=synthetic assertion=native", caseID)
			result.Log(sub, "MANIFEST_FIELD field=reading expected=one observed=two words=kept ")
			result.Logf(sub, "MANIFEST_META origin=%s quality=valid source=synthetic timing=tick:3 provenance=read", "local")
		})
		t.Run("sibling", func(t *testing.T) { t.Error("synthetic sibling failure") })
		return
	}
	dir := t.TempDir()
	t.Setenv(childKey, "1")
	t.Setenv("BB04_RESULTS", dir)
	t.Setenv("BB04_DONOR_SHA", "synthetic-donor")
	t.Setenv("MANIFEST_CASE", caseID)
	t.Setenv("MANIFEST_PINNED_FIELDS", `{"reading":"one","template.origin":"local","template.quality":"valid","template.source":"synthetic","template.timing":"tick:3","template.provenance":"read"}`)
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	output, err := exec.Command(binary, "-test.run=^TestResultUsesTopLevelStatus$").CombinedOutput()
	if status, ok := err.(*exec.ExitError); !ok || status.ExitCode() != 1 || !strings.Contains(string(output), "synthetic sibling failure") {
		t.Fatalf("child result = %v, output:\n%s", err, output)
	}
	raw, err := os.ReadFile(filepath.Join(dir, filename))
	if err != nil {
		t.Fatalf("read result: %v\n%s", err, output)
	}
	var got resultFile
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	revision, err := exec.Command("git", "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatal(err)
	}
	commit := strings.TrimSpace(string(revision))
	const meta = "template.origin=local\ntemplate.provenance=read\ntemplate.quality=valid\ntemplate.source=synthetic\ntemplate.timing=tick:3\n"
	want := resultFile{
		Repository: "modbusreg", Kind: "row", Case: caseID, Commit: commit, DestinationCommit: commit,
		DonorCommit: "synthetic-donor", OldStatus: 0, NewStatus: 1,
		OldOutput: "reading=one\n" + meta, NewOutput: "reading=two words=kept \n" + meta,
		Compared:    []string{"reading", "template.origin", "template.provenance", "template.quality", "template.source", "template.timing"},
		Differences: []difference{{Case: caseID, Field: "reading", OldPresent: true, Old: "one", New: "two words=kept "}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("result = %+v, want %+v", got, want)
	}
}

func TestResultRequiresMatchingPinnedRequest(t *testing.T) {
	const caseID = "synthetic-case"
	for _, tc := range []struct{ name, witness, request, pins string }{
		{"output unset", caseID, caseID, `{"field":"pin"}`},
		{"case unset", caseID, "", `{"field":"pin"}`},
		{"empty witness and request", "", "", `{"field":"pin"}`},
		{"different case", caseID, "other-case", `{"field":"pin"}`},
		{"pins unset", caseID, caseID, ""},
		{"pins empty", caseID, caseID, "{}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Cleanup(func() {
				entries, err := os.ReadDir(dir)
				if err != nil || len(entries) != 0 {
					t.Errorf("output directory has %d entries, err %v", len(entries), err)
				}
			})
			t.Setenv("BB04_RESULTS", dir)
			if tc.name == "output unset" {
				t.Setenv("BB04_RESULTS", "")
				if err := os.Unsetenv("BB04_RESULTS"); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("MANIFEST_CASE", tc.request)
			t.Setenv("MANIFEST_PINNED_FIELDS", tc.pins)
			result := New(t, tc.witness, Specification)
			result.Log(t, "MANIFEST_FIELD field=field expected=pin observed=pin")
			if result != nil {
				t.Fatal("enabled result collection without a matching pinned request")
			}
		})
	}
}
