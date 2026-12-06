package evse

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"

	"github.com/Project-Helianthus/helianthus-modbusreg/internal/manifestresult"
	"github.com/Project-Helianthus/helianthus-modbusreg/tesla"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
)

type legacyPriorInput struct {
	Length        uint16       `json:"payload_length"`
	Qualification string       `json:"qualification"`
	Subject       string       `json:"subject"`
	Frames        []priorFrame `json:"frames"`
}

type priorFrame struct {
	Identifier string `json:"frame_identifier"`
	Raw        string `json:"raw"`
	Monotonic  string `json:"receipt_monotonic_ns"`
	Received   string `json:"received_at_ns"`
}

func TestLegacyHeartbeatPriorComparison(t *testing.T) {
	raw, err := os.ReadFile("testdata/legacy_prior_comparison.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases map[string]legacyPriorInput
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	requested := os.Getenv("MANIFEST_CASE")
	names := make([]string, 0, len(cases))
	for name := range cases {
		names = append(names, name)
	}
	sort.Strings(names)
	if requested != "" {
		if _, ok := cases[requested]; !ok {
			t.Fatalf("unknown legacy prior comparison case %q", requested)
		}
		names = []string{requested}
	}
	for _, name := range names {
		resultFile := manifestresult.New(t, name, manifestresult.Retained)
		t.Run(name, func(t *testing.T) {
			tc := cases[name]
			fields := map[string]any{}
			for _, frame := range tc.Frames {
				recordLegacyPriorFrame(t, tc, frame, strings.HasSuffix(name, "-truncated") || strings.HasSuffix(name, "-bad-checksum"), fields)
			}
			if requested != "" {
				logLegacyPrior(t, name, tc, fields, resultFile)
			}
		})
	}
}

func recordLegacyPriorFrame(t *testing.T, tc legacyPriorInput, frame priorFrame, malformed bool, fields map[string]any) {
	t.Helper()
	raw, err := hex.DecodeString(frame.Raw)
	if err != nil {
		t.Fatal(err)
	}
	decoded, decodeErr := tesla.DecodeTeslaLegacyWallConnectorFrame(raw)
	if malformed != (decodeErr != nil) {
		t.Fatalf("native frame disposition: %v", decodeErr)
	}
	profile, err := tesla.NewLegacyWallConnectorProfile(tesla.LegacyWallConnectorProfileConfig{Enabled: true, Compatibility: tesla.LegacyWallConnectorFamilyCompatible})
	if err != nil {
		t.Fatal(err)
	}
	direction, command := tesla.LegacyWallConnectorResponse, legacyResponse
	if frame.Identifier == "fbe0" {
		direction, command = tesla.LegacyWallConnectorRequest, legacyRequest
	}
	var state tesla.LegacyFDE0State
	var current, actual uint16
	if decodeErr == nil {
		payload := decoded.Payload()
		if len(payload) != int(tc.Length) || decoded.Command() != command {
			t.Fatalf("frame command or length disagrees with the source key: %x", raw)
		}
		state = tesla.LegacyFDE0State(payload[4])
		current, actual = binary.BigEndian.Uint16(payload[5:7]), binary.BigEndian.Uint16(payload[7:9])
	}
	table := LegacyRows(tc.Length, connectorPolicy)
	qualification := tesla.LegacyQualification(tc.Qualification)
	for _, span := range [][2]uint16{{4, 1}, {5, 2}, {7, 2}} {
		a, _ := legacyInput(LegacySelector{command, direction, tc.Length, span[0], span[1]}, raw, tc.Subject, frame.Received)
		a.Template.Times.ReceiptMonotonic.Nanoseconds = semreg.Uint64(frame.Monotonic)
		a.Receipt.Monotonic = a.Template.Times.ReceiptMonotonic
		var got LegacyEvaluation
		if command == legacyRequest {
			got, err = EvaluateLegacyRequest(table, tesla.LegacyFBE0ObservationSpec{
				Profile: profile, Direction: direction, Qualification: qualification, State: state, AllocatedMaxCA: current, Raw: raw,
			}, a)
		} else {
			got, err = EvaluateLegacyResponse(table, tesla.LegacyFDE0ObservationSpec{
				Profile: profile, Direction: direction, Qualification: qualification, State: state, AllocatedMaxCA: current, ActualCurrentCA: actual, Raw: raw,
			}, a)
		}
		if !bytes.Equal(got.Raw, raw) || (malformed && (err == nil || got.Native != nil || got.Candidate != nil)) || (!malformed && err != nil) {
			t.Fatalf("frame %s slice %v evaluation=%+v err=%v", frame.Identifier, span, got, err)
		}
		prefix := fmt.Sprintf("%s.offset_%d.", frame.Identifier, span[0])
		fields[prefix+"raw"] = hex.EncodeToString(got.Raw)
		fields[prefix+"reason"] = got.Reason
		fields[prefix+"error"] = nil
		if err != nil {
			fields[prefix+"error"] = err.Error()
		}
		fields[prefix+"native"] = nil
		if native := got.Native; native != nil {
			fields[prefix+"native"] = map[string]any{"row": native.RowID, "unit": native.Unit, "value_bits": native.Raw}
		}
		fields[prefix+"candidate"] = nil
		if fact := got.Candidate; fact != nil {
			if fact.Value == nil || len(fact.Key.Dimensions) != 1 || fact.Key.Dimensions[0].Value.Text == nil {
				t.Fatalf("candidate lacks value or connector subject: %+v", fact)
			}
			entry := map[string]any{
				"key": fact.Key.FactID, "subject": *fact.Key.Dimensions[0].Value.Text,
				"received_at_ns": fact.Times.ReceivedAt.UnixNanoseconds, "receipt_monotonic_ns": fact.Times.ReceiptMonotonic.Nanoseconds,
			}
			if q := fact.Value.Quantity; q != nil {
				entry["unit"] = q.Unit
				entry["value"] = strings.TrimRight(strings.TrimRight(rational(q.Number).FloatString(2), "0"), ".")
			} else if s := fact.Value.Symbol; s != nil {
				entry["value"] = s.Token
			}
			fields[prefix+"candidate"] = entry
		}
	}
}

func logLegacyPrior(t *testing.T, caseID string, input legacyPriorInput, fields map[string]any, resultFile *manifestresult.Result) {
	t.Helper()
	row := strings.TrimPrefix(caseID, "bb04-")
	if os.Getenv("MANIFEST_ROW") != row || os.Getenv("MANIFEST_ASSERTION") != "native" {
		t.Fatalf("unexpected legacy prior comparison identity for %s", caseID)
	}
	var expected map[string]string
	if err := json.Unmarshal([]byte(os.Getenv("MANIFEST_PINNED_FIELDS")), &expected); err != nil {
		t.Fatalf("legacy prior comparison requires independent expected fields: %v", err)
	}
	key, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("MANIFEST_RESULT case=%s row=%s assertion=native", caseID, row)
	t.Logf("MANIFEST_INPUT raw=%s", key)
	names := make([]string, 0, len(fields))
	for name := range fields {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		payload, err := json.Marshal(map[string]any{"field": name, "expected": json.RawMessage(expected[name]), "observed": fields[name]})
		if err != nil {
			t.Fatal(err)
		}
		resultFile.Logf(t, "MANIFEST_FIELD %s", payload)
	}
}
