package replay

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"strings"
	"testing"
)

type sessionFixture struct {
	Name                    string
	Input                   json.RawMessage
	Expected                map[string]json.RawMessage
	ApprovedChanges         []fixtureDifference `json:"approved_changes"`
	AdditionsRegressionPins []fixtureDifference `json:"additions_regression_pins"`
	OpenComparisons         []fixtureDifference `json:"open_comparisons"`
}

type fixtureDifference struct {
	Field    string
	Old, New json.RawMessage
	Run      string
	Rule     string
	Cause    string
}

func (f sessionFixture) differences(run string) ([]difference, [3]int) {
	var result []difference
	var counts [3]int
	for index, entries := range [][]fixtureDifference{f.ApprovedChanges, f.AdditionsRegressionPins, f.OpenComparisons} {
		for _, entry := range entries {
			if entry.Run == run || (entry.Run == "" && run != "driven") {
				result = append(result, difference{f.Name, entry.Field, entry.Old, entry.New})
				counts[index]++
			}
		}
	}
	return result, counts
}

func compareFixture(t *testing.T, fixture sessionFixture, run string, expected map[string]json.RawMessage, observed replayOutput) {
	t.Helper()
	actual := observed.classes(t)
	expected = maps.Clone(expected)
	// The default dongle run reaches no publication, so its recorded ones stay
	// open comparisons as they are.
	if fixture.Name == "logger-tcp" || run == "full" {
		recordedStringIdentity(t, expected)
	}
	if run == "default" {
		compareDongleStartupPositions(t, expected, actual)
	}
	differences, counts := fixture.differences(run)
	t.Logf("%s %s comparison: %d approved changes, %d addition regression pins, %d open comparisons",
		fixture.Name, run, counts[0], counts[1], counts[2])
	if err := compareSession(fixture.Name, expected, actual, differences); err != nil {
		t.Fatal(err)
	}
}

func loadSessions(t *testing.T) []sessionFixture {
	t.Helper()
	data, err := os.ReadFile("testdata/sessions.json")
	if err != nil {
		t.Fatal(err)
	}
	sessions, err := decodeSessionFixtures(data)
	if err != nil {
		t.Fatal(err)
	}
	return sessions
}

func decodeSessionFixtures(data []byte) ([]sessionFixture, error) {
	var sessions []sessionFixture
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&sessions); err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(data[decoder.InputOffset():])) != 0 {
		return nil, errors.New("unexpected data after session fixtures")
	}
	for _, session := range sessions {
		if err := session.validateDifferences(); err != nil {
			return nil, err
		}
	}
	return sessions, nil
}

func (f sessionFixture) validateDifferences() error {
	if f.ApprovedChanges == nil || f.AdditionsRegressionPins == nil || f.OpenComparisons == nil {
		return fmt.Errorf("%s must declare all three comparison lists", f.Name)
	}
	for _, entry := range f.ApprovedChanges {
		if entry.Old == nil || entry.New == nil || strings.TrimSpace(entry.Rule) == "" {
			return fmt.Errorf("%s approved change %s needs both operands and a rule", f.Name, entry.Field)
		}
	}
	for _, entry := range f.AdditionsRegressionPins {
		if entry.Old != nil || entry.New == nil {
			return fmt.Errorf("%s addition %s needs an absent old operand and a present new operand", f.Name, entry.Field)
		}
	}
	for _, entry := range f.OpenComparisons {
		if entry.Old == nil {
			return fmt.Errorf("%s open comparison %s needs a recorded operand", f.Name, entry.Field)
		}
		switch entry.Cause {
		case "no recorded frames", "real-time pacing", "Linux only":
		default:
			return fmt.Errorf("%s open comparison %s has unknown cause %q", f.Name, entry.Field, entry.Cause)
		}
	}
	for _, entries := range [][]fixtureDifference{f.ApprovedChanges, f.AdditionsRegressionPins, f.OpenComparisons} {
		for _, entry := range entries {
			switch entry.Run {
			case "":
				continue
			case "default", "full":
				if f.Name == "dongle-tcp" {
					continue
				}
			case "driven":
				if f.Name == "logger-tcp" {
					continue
				}
			case "non-linux":
				if f.Name == "rs485-storage-first-incarnation" && entry.Cause == "Linux only" {
					continue
				}
			}
			return fmt.Errorf("%s difference %s has unknown run %q", f.Name, entry.Field, entry.Run)
		}
	}
	return nil
}

func decodeReplay(t *testing.T, data []byte, target any) {
	t.Helper()
	if err := json.Unmarshal(data, target); err != nil {
		t.Fatal(err)
	}
}

func replayJSON(t *testing.T, value any) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

type replayOutput struct {
	acquisitions, sends, publications, withdrawals, outcomes []any
}

func (o replayOutput) classes(t *testing.T) map[string]json.RawMessage {
	classes := make(map[string]json.RawMessage)
	for index, rows := range [][]any{o.acquisitions, o.sends, o.publications, o.withdrawals, o.outcomes} {
		if rows == nil {
			rows = []any{}
		}
		classes[sessionClasses[index]] = replayJSON(t, rows)
	}
	return classes
}

func TestRecordedSessions(t *testing.T) {
	t.Parallel()
	sessions := loadSessions(t)
	want := []string{"dongle-tcp", "logger-tcp", "rs485-storage-first-incarnation", "sunspec-first-incarnation", "sunspec-generation-replacement"}
	if len(sessions) != len(want) {
		t.Fatalf("got %d sessions, want %d", len(sessions), len(want))
	}
	for i, fixture := range sessions {
		if fixture.Name != want[i] {
			t.Fatalf("session %d: got %q, want %q", i, fixture.Name, want[i])
		}
		t.Run(fixture.Name, func(t *testing.T) {
			t.Parallel()
			var observed replayOutput
			run := "recorded"
			switch fixture.Name {
			case "dongle-tcp":
				input := recordedHuaweiInput(t, fixture)
				// Run the full paced replay on its own:
				// MODBUSREG_REPLAY_FULL=1 GOWORK=off go test -race -count=1 -timeout=30m -run '^TestRecordedSessions$/^dongle-tcp$' ./driver/replay/
				if os.Getenv("MODBUSREG_REPLAY_FULL") == "1" {
					run = "full"
					observed = runHuaweiReplay(t, fixture.Name, input, huaweiRecorded)
				} else {
					run = "default"
					observed = runHuaweiReplay(t, fixture.Name, input, huaweiStartupWire)
				}
			case "logger-tcp":
				observed = runHuaweiReplay(t, fixture.Name, recordedHuaweiInput(t, fixture), huaweiRecorded)
				t.Logf("cuts without recorded frames: %v", checkLoggerRecordedCuts(t, fixture, observed))
			case "rs485-storage-first-incarnation":
				// The non-linux ledger entry records the PTY helper's platform skip.
				// The checks job in .github/workflows/ci.yml runs the Linux PTY case
				// through ./scripts/ci_local.sh.
				observed = replayRS485(t, fixture)
			default:
				observed = replaySunSpec(t, fixture)
			}
			compareFixture(t, fixture, run, fixture.Expected, observed)
		})
	}
}
