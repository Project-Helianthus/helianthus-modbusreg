package evse

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"os"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-modbus/session"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/evse/reader"
	"github.com/Project-Helianthus/helianthus-modbusreg/internal/manifestresult"
	"github.com/Project-Helianthus/helianthus-modbusreg/tesla"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/roweval"
)

type legacyComparison struct {
	Name, Wire, Qualifier string
	Selectors             [3]uint16
	Fields                map[string]json.RawMessage
	Binding               *struct{ Key, Subject, Value string }
}

func TestLegacyHeartbeatPassiveComparison(t *testing.T) {
	raw, err := os.ReadFile("testdata/legacy_comparison.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []legacyComparison
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	requested := os.Getenv("MANIFEST_CASE")
	matched := false
	for _, tc := range cases {
		caseID := "bb04-legacy-" + tc.Name
		if requested != "" && requested != caseID {
			continue
		}
		matched = true
		resultFile := manifestresult.New(t, caseID, manifestresult.Specification)
		t.Run(tc.Name, func(t *testing.T) { compareLegacyHeartbeat(t, tc, caseID, requested != "", resultFile) })
	}
	if !matched {
		t.Fatalf("unknown legacy comparison case %q", requested)
	}
}

func compareLegacyHeartbeat(t *testing.T, tc legacyComparison, caseID string, emit bool, resultFile *manifestresult.Result) {
	t.Helper()
	wireBytes, err := hex.DecodeString(tc.Wire)
	if err != nil {
		t.Fatal(err)
	}
	profile, err := tesla.NewLegacyWallConnectorProfile(tesla.LegacyWallConnectorProfileConfig{Enabled: true, Compatibility: tesla.LegacyWallConnectorFamilyCompatible})
	if err != nil {
		t.Fatal(err)
	}
	const connector = "resource:synthetic-connector"
	cfg := reader.LegacyConfig{SerialPath: "synthetic", Source: "source.synthetic", Profile: profile,
		Binding: &reader.LegacyBinding{EVSE: "resource:synthetic-evse", Connector: connector, PrimaryID: 1, SecondaryID: 2}}
	if tc.Qualifier == "wrong-source" {
		cfg.Source = "source.other"
	}
	if tc.Qualifier == "unattributed" {
		cfg.Binding = nil
	}
	bus := &heartbeatBus{in: bytes.Clone(wireBytes), drained: make(chan struct{})}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	monitor := reader.NewLegacyMonitor(cfg, func(string, uint32) (session.ByteSource, error) { return bus, nil })
	if err := monitor.Start(ctx, nil); err != nil {
		t.Fatal(err)
	}
	defer monitor.Stop(context.Background())
	select {
	case <-bus.drained:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	snap := monitor.Snapshot()
	length, offset, count := tc.Selectors[0], tc.Selectors[1], tc.Selectors[2]
	at := LegacySelector{legacyResponse, tesla.LegacyWallConnectorResponse, length, offset, count}
	obs := snap.Secondary
	if strings.HasPrefix(tc.Name, "fbe0-") {
		at.Command, at.Direction = legacyRequest, tesla.LegacyWallConnectorRequest
		obs = snap.Primary
	}
	typed := obs != nil && (obs.Primary != nil || obs.Secondary != nil)
	if obs == nil {
		obs = &reader.LegacyObservation{Wire: wireBytes}
	}
	if tc.Qualifier == "missing-connector" {
		obs.Connector = ""
	}
	input, _ := legacyInput(at, obs.Wire, connector, "100")
	if tc.Qualifier == "stale" {
		input.Template.Quality.Freshness = semreg.FreshnessStale
	}
	generation := semreg.Uint64("1")
	input.Template.DriverGeneration = &generation
	got, err := EvaluateLegacyObservation(*obs, input)
	if err != nil || !bytes.Equal(got.Raw, wireBytes) {
		t.Fatalf("raw heartbeat: evaluation=%+v err=%v", got, err)
	}
	if len(bus.out) != 0 {
		t.Fatalf("passive replay wrote %d bytes", len(bus.out))
	}
	observed := map[string]any{
		"native.send_count":           bus.sends,
		"semantic.candidate":          got.Candidate,
		"semantic.charging_candidate": got.Candidate,
		"semantic.withdrawal_intent":  got.WithdrawCharging != nil,
	}
	if typed {
		stateAt := input
		stateAt.Selector.ByteOffset, stateAt.Selector.ByteCount = 4, 1
		state, err := EvaluateLegacyObservation(*obs, stateAt)
		if err != nil || state.Native == nil || got.Native == nil {
			t.Fatalf("typed heartbeat: state=%+v selected=%+v err=%v", state, got, err)
		}
		observed["native.typed_record"] = true
		observed["native.state"] = state.Native.Raw
		switch got.Native.RowID {
		case "fbe0.allocation":
			observed["native.offer_word_ca"] = got.Native.Raw
			observed["native.requested_absolute_offer_ca"] = got.RequestedAbsoluteCA
			if got.Candidate == nil && got.Reason == roweval.ReasonNoBinding {
				observed["semantic.absence"] = "request-native-only"
			}
		case "fde0.allocation":
			observed["native.allocated_current_centiamperes"] = strconv.FormatUint(got.Native.Raw, 10)
			if got.Candidate == nil && !obs.Secondary.State().IsAbsoluteOffer() {
				observed["semantic.absence"] = "no-absolute-allocation"
			}
		case "fde0.actual_current":
			observed["native.actual_current_centiamperes"] = strconv.FormatUint(got.Native.Raw, 10)
		}
	} else if got.Native != nil || got.Candidate != nil || got.WithdrawCharging != nil {
		t.Fatalf("malformed heartbeat produced an evaluation: %+v", got)
	} else {
		observed["native.typed_record"] = nil
	}
	if got.WithdrawCharging != nil {
		key, source := got.WithdrawCharging, got.WithdrawalSource
		if key.FactID != "evse.status.charging" || len(key.Dimensions) != 1 || key.Dimensions[0].ID != "evse.dimension.connector" ||
			key.Dimensions[0].Value.Text == nil || *key.Dimensions[0].Value.Text != connector || source == nil ||
			source.SourceID != cfg.Source || source.BindingID != *input.Template.BindingID ||
			source.SourceEpochID != *input.Template.SourceEpochID || source.DriverGeneration != generation {
			t.Fatalf("withdrawal key=%+v source=%+v", key, source)
		}
	}
	assertion := "native"
	if tc.Binding != nil {
		assertion = "binding"
		fact := got.Candidate
		if fact == nil || len(fact.Key.Dimensions) != 1 || fact.Key.Dimensions[0].Value.Text == nil || fact.Value == nil {
			t.Fatalf("missing connector binding: %+v", got)
		}
		if fact.Key.Dimensions[0].ID != "evse.dimension.connector" {
			t.Fatalf("binding has wrong connector dimension: %+v", fact.Key)
		}
		var value string
		if fact.Value.Quantity != nil {
			if fact.Value.Quantity.Unit != "unit.ampere" {
				t.Fatalf("current unit is %s", fact.Value.Quantity.Unit)
			}
			value = strings.TrimRight(strings.TrimRight(rational(fact.Value.Quantity.Number).FloatString(2), "0"), ".")
		} else if symbol := fact.Value.Symbol; symbol != nil && symbol.Known && symbol.Namespace == "evse.status.charging" {
			value = symbol.Token
		}
		for key, pair := range map[string]struct{ want, got string }{
			"binding.key":     {tc.Binding.Key, string(fact.Key.FactID)},
			"binding.subject": {tc.Binding.Subject, *fact.Key.Dimensions[0].Value.Text},
			"binding.value":   {tc.Binding.Value, value},
		} {
			expected, err := json.Marshal(pair.want)
			if err != nil {
				t.Fatal(err)
			}
			tc.Fields[key], observed[key] = expected, pair.got
		}
	}
	if emit {
		if os.Getenv("MANIFEST_ROW") != "legacy-"+tc.Name || os.Getenv("MANIFEST_ASSERTION") != assertion {
			t.Fatalf("unexpected legacy comparison identity for %s", caseID)
		}
		t.Logf("MANIFEST_RESULT case=%s row=legacy-%s assertion=%s", caseID, tc.Name, assertion)
		t.Logf("MANIFEST_INPUT raw=%x qualifiers=%s clock=%s state=%s", got.Raw, tc.Qualifier, input.Template.Times.ReceivedAt.ClockID, input.Template.Quality.Assertion)
		if fact := got.Candidate; fact != nil {
			resultFile.Logf(t, "MANIFEST_META origin=%s quality=%s source=%s timing=%s:%s provenance=%s", fact.Origin.OriginID, fact.Quality.Validity, *fact.Origin.SourceID, fact.Times.EvaluateMonotonic.ClockEpochID, fact.Times.EvaluateMonotonic.Nanoseconds, fact.Evidence[0].Kind)
		}
		t.Logf("observed selector=%+v source=%s connector=%s disposition=%s withdrawal=%+v", at, obs.Source, obs.Connector, obs.Disposition, got.WithdrawCharging)
	}
	names := make([]string, 0, len(tc.Fields))
	for name := range tc.Fields {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		value, ok := observed[name]
		encoded, err := json.Marshal(value)
		if !ok || err != nil || !bytes.Equal(tc.Fields[name], encoded) {
			t.Errorf("%s observed=%s, want %s (present=%t, err=%v)", name, encoded, tc.Fields[name], ok, err)
		}
		if emit {
			resultFile.Logf(t, "MANIFEST_FIELD {\"field\":%q,\"expected\":%s,\"observed\":%s}", name, tc.Fields[name], encoded)
		}
	}
}
