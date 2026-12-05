package replay

import (
	"encoding/json"
	"os"
	"testing"
)

type sessionFixture struct {
	Name             string
	Input            json.RawMessage
	Expected         map[string]json.RawMessage
	Exceptions, Gaps []fixtureDifference
}

type fixtureDifference struct {
	Field    string
	Old, New json.RawMessage
}

func caseDifferences(name string, entries []fixtureDifference) []difference {
	result := make([]difference, 0, len(entries))
	for _, entry := range entries {
		result = append(result, difference{name, entry.Field, entry.Old, entry.New})
	}
	return result
}

func loadSessions(t *testing.T) []sessionFixture {
	t.Helper()
	data, err := os.ReadFile("testdata/sessions.json")
	if err != nil {
		t.Fatal(err)
	}
	var sessions []sessionFixture
	decodeReplay(t, data, &sessions)
	return sessions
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
			approved := caseDifferences(fixture.Name, fixture.Exceptions)
			gaps := caseDifferences(fixture.Name, fixture.Gaps)
			switch fixture.Name {
			case "dongle-tcp", "logger-tcp":
				var wireGaps []difference
				observed, wireGaps = replayHuawei(t, fixture, false)
				gaps = append(gaps, wireGaps...)
			case "rs485-storage-first-incarnation":
				observed = replayRS485(t, fixture)
			default:
				observed = replaySunSpec(t, fixture)
			}
			reported, err := compareWithGaps(fixture.Name, fixture.Expected, observed.classes(t), approved, gaps)
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("%d exact exceptions, %d reported evidence gaps", len(approved), len(reported))
			for _, gap := range reported {
				t.Log(gap)
			}
		})
	}
}
