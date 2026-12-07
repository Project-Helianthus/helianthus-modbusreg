package evse

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"math/big"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-modbus/session"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/evse/reader"
	"github.com/Project-Helianthus/helianthus-modbusreg/internal/manifestresult"
	"github.com/Project-Helianthus/helianthus-modbusreg/tesla"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/roweval"
)

const connectorPolicy semreg.PolicyID = "evse.telemetry.synthetic.v1"

type legacyFixture struct {
	request  tesla.LegacyFBE0ObservationSpec
	response tesla.LegacyFDE0ObservationSpec
	length   uint16
}

func legacyFrames(t *testing.T, length uint16, state tesla.LegacyFDE0State, requestCA, reportedCA, actualCA uint16) legacyFixture {
	t.Helper()
	profile, err := tesla.NewLegacyWallConnectorProfile(tesla.LegacyWallConnectorProfileConfig{Enabled: true, Compatibility: tesla.LegacyWallConnectorFamilyCompatible})
	if err != nil {
		t.Fatal(err)
	}
	req := []byte{0, 1, 0, 2, byte(state), byte(requestCA >> 8), byte(requestCA), 0xaa, 0xbb, 0xcc, 0xdd}
	rsp := []byte{0, 2, 0, 1, byte(state), byte(reportedCA >> 8), byte(reportedCA), byte(actualCA >> 8), byte(actualCA), 0xaa, 0xbb}
	if length == 13 {
		req = append(req, 0xee, 0xff)
		rsp = append(rsp, 0xcc, 0xdd)
	}
	request := legacyFrame(t, tesla.LegacyCommand{Prefix: 0xfb, Opcode: 0xe0}, req)
	response := legacyFrame(t, tesla.LegacyCommand{Prefix: 0xfd, Opcode: 0xe0}, rsp)
	return legacyFixture{
		request:  tesla.LegacyFBE0ObservationSpec{Profile: profile, Direction: tesla.LegacyWallConnectorRequest, Qualification: tesla.LegacyFamilyCompatible, State: state, AllocatedMaxCA: requestCA, Raw: request},
		response: tesla.LegacyFDE0ObservationSpec{Profile: profile, Direction: tesla.LegacyWallConnectorResponse, Qualification: tesla.LegacyFamilyCompatible, State: state, AllocatedMaxCA: reportedCA, ActualCurrentCA: actualCA, Raw: response}, length: length}
}

func legacyFrame(t *testing.T, c tesla.LegacyCommand, payload []byte) []byte {
	t.Helper()
	frame, err := tesla.EncodeTeslaLegacyWallConnectorFrame(c, payload)
	if err != nil {
		t.Fatal(err)
	}
	return frame
}

func legacyInput(sel LegacySelector, raw []byte, resource, receipt string) (roweval.Acquired[LegacySelector], roweval.Subject) {
	sub := subject("connector", "helianthus.pack.evse", "evse.service.connector", "evse.capability.read.connector", resource)
	index := []semreg.DefinitionRef{expectRef("helianthus.pack.evse", "evse.status.charging"), expectRef("helianthus.pack.evse", "evse.limit.allocated_current"), expectRef("helianthus.pack.evse", "evse.limit.actual_current")}
	tpl := candidate(connectorPolicy, receipt, raw)
	return roweval.Acquired[LegacySelector]{Selector: sel, Template: tpl, Roles: roles(sub, index, nil), Coordinates: map[string]string{"connector-resource": resource}, Receipt: roweval.Receipt{ReceivedAt: tpl.Times.ReceivedAt, Monotonic: tpl.Times.ReceiptMonotonic}}, sub
}

func TestLegacyHeartbeatReceiveSelectorAndAuthority(t *testing.T) {
	for _, length := range []uint16{11, 13} {
		t.Run(fmt.Sprintf("payload-%d", length), func(t *testing.T) {
			table := LegacyRows(length, connectorPolicy)
			f := legacyFrames(t, length, 0x09, 2000, 2000, 1000)
			input, _ := legacyInput(LegacySelector{}, f.response.Raw, "resource:synthetic-connector", "100")
			if err := roweval.ValidateTable(table, descriptors[LegacySelector](), input.Roles); err != nil {
				t.Fatal(err)
			}
			for _, b := range table.Bindings {
				if b.Write != nil {
					t.Fatal("passive row has an inverse")
				}
			}
			for _, responseFirst := range []bool{false, true} {
				t.Run(fmt.Sprintf("response-first-%t", responseFirst), func(t *testing.T) {
					f := legacyFrames(t, length, 0x09, 2000, 1875, 1003)
					if responseFirst {
						checkLegacyResponse(t, table, f, "101")
						checkLegacyRequest(t, table, f, "102")
					} else {
						checkLegacyRequest(t, table, f, "101")
						checkLegacyResponse(t, table, f, "102")
					}
				})
			}
			t.Run("request-only", func(t *testing.T) { checkLegacyRequest(t, table, f, "100") })
			checkLegacyResponse(t, table, f, "100")
			t.Run("selector-and-wire-rejections", func(t *testing.T) {
				checkLegacyMisses(t, table, f)
				checkLegacyRequestRejections(t, table, f)
			})
			for _, state := range []tesla.LegacyFDE0State{0x05, 0x06, 0x07, 0x08} {
				t.Run(fmt.Sprintf("state-%02x", state), func(t *testing.T) {
					frames := legacyFrames(t, length, state, 600, 0x8021, 1001)
					checkLegacyResponse(t, table, frames, "100")
					checkLegacyRequest(t, table, frames, "100")
				})
			}
		})
	}
}

func checkLegacyRequest(t *testing.T, table roweval.Table[LegacySelector], f legacyFixture, received string) {
	t.Helper()
	req := tesla.LegacyCommand{Prefix: 0xfb, Opcode: 0xe0}
	for _, slice := range []struct {
		off, count uint16
		raw        uint64
	}{{4, 1, uint64(f.request.State)}, {5, 2, uint64(f.request.AllocatedMaxCA)}, {7, 2, 0}} {
		a, _ := legacyInput(LegacySelector{req, tesla.LegacyWallConnectorRequest, f.length, slice.off, slice.count}, f.request.Raw, "resource:synthetic-connector", received)
		got, err := EvaluateLegacyRequest(table, f.request, a)
		if err != nil || !bytes.Equal(got.Raw, f.request.Raw) || got.Candidate != nil || got.Subject != nil {
			t.Fatalf("request slice %+v: %+v (%v)", slice, got, err)
		}
		if slice.off == 7 {
			if got.Reason != roweval.ReasonNoMatch || got.Native != nil {
				t.Fatalf("request supplies nonexistent actual current: %+v", got)
			}
			continue
		}
		if got.Reason != roweval.ReasonNoBinding || got.Native == nil || got.Native.Raw != slice.raw {
			t.Fatalf("request did not keep its own native value: %+v", got)
		}
		if slice.off == 5 {
			if f.request.State.IsAbsoluteOffer() {
				if got.RequestedAbsoluteCA == nil || *got.RequestedAbsoluteCA != f.request.AllocatedMaxCA {
					t.Fatalf("native requested offer: %+v", got)
				}
			} else if got.RequestedAbsoluteCA != nil {
				t.Fatalf("non-absolute request yielded offer: %+v", got)
			}
			assertNumber(t, got.Native.Value, "cA", big.NewRat(int64(slice.raw), 1))
		}
	}
}

func checkLegacyResponse(t *testing.T, table roweval.Table[LegacySelector], f legacyFixture, received string) {
	t.Helper()
	resource := "resource:synthetic-connector"
	cmd := tesla.LegacyCommand{Prefix: 0xfd, Opcode: 0xe0}
	state := f.response.State
	for _, c := range []struct {
		off, count uint16
		id         semreg.DefinitionID
		raw        uint16
		emits      bool
	}{
		{4, 1, "evse.status.charging", uint16(state), state == 0x09},
		{5, 2, "evse.limit.allocated_current", f.response.AllocatedMaxCA, state == 0x05 || state == 0x09},
		{7, 2, "evse.limit.actual_current", f.response.ActualCurrentCA, true},
	} {
		a, sub := legacyInput(LegacySelector{cmd, tesla.LegacyWallConnectorResponse, f.length, c.off, c.count}, f.response.Raw, resource, received)
		got, err := EvaluateLegacyResponse(table, f.response, a)
		if err != nil || !bytes.Equal(got.Raw, f.response.Raw) || got.Native == nil || got.Native.Raw != uint64(c.raw) {
			t.Fatalf("response slice %+v: %+v, %v", c, got, err)
		}
		if c.count == 2 {
			assertNumber(t, got.Native.Value, "cA", big.NewRat(int64(c.raw), 1))
		}
		if c.off == 4 && state == 0x05 {
			if got.WithdrawCharging == nil || got.WithdrawCharging.FactID != "evse.status.charging" ||
				len(got.WithdrawCharging.Dimensions) != 1 || got.WithdrawCharging.Dimensions[0].ID != "evse.dimension.connector" ||
				*got.WithdrawCharging.Dimensions[0].Value.Text != resource {
				t.Fatalf("same-connector charging withdrawal missing: %+v", got)
			}
			if got.WithdrawalSource == nil || got.WithdrawalSource.SourceID != *a.Template.Origin.SourceID ||
				got.WithdrawalSource.BindingID != *a.Template.BindingID || got.WithdrawalSource.SourceEpochID != *a.Template.SourceEpochID ||
				got.WithdrawalSource.DriverGeneration != *a.Template.DriverGeneration {
				t.Fatalf("withdrawal lost its source path: %+v", got)
			}

		} else if got.WithdrawCharging != nil {
			t.Fatalf("unexpected charging withdrawal: %+v", got)
		}
		if !c.emits {
			if got.Reason != roweval.ReasonNoBinding || got.Candidate != nil || got.Subject != nil {
				t.Fatalf("unqualified state %02x published %s: %+v", state, c.id, got)
			}
			continue
		}
		want := quantity(decimal(int64(c.raw), -2), "unit.ampere")
		if c.off == 4 {
			want = semreg.Value{Kind: semreg.ValueSymbol, Symbol: &semreg.Symbol{Namespace: "evse.status.charging", Token: "evse.status.charging.charging", Known: true}}
		}
		assertCandidate(t, got.Evaluation, a.Template, sub, expectRef("helianthus.pack.evse", c.id), "evse.dimension.connector", resource, want)
	}
}

func checkLegacyMisses(t *testing.T, table roweval.Table[LegacySelector], f legacyFixture) {
	t.Helper()
	sel := LegacySelector{tesla.LegacyCommand{Prefix: 0xfd, Opcode: 0xe0}, tesla.LegacyWallConnectorResponse, f.length, 5, 2}
	for _, c := range []struct {
		name   string
		mutate func(*LegacySelector)
	}{
		{"prefix", func(s *LegacySelector) { s.Command.Prefix = 0xfb }},
		{"opcode", func(s *LegacySelector) { s.Command.Opcode = 0xe2 }},
		{"direction", func(s *LegacySelector) { s.Direction = tesla.LegacyWallConnectorRequest }},
		{"length", func(s *LegacySelector) { s.PayloadLength = 24 - s.PayloadLength }},
		{"offset", func(s *LegacySelector) { s.ByteOffset++ }},
		{"count", func(s *LegacySelector) { s.ByteCount-- }},
	} {
		t.Run(c.name, func(t *testing.T) {
			altered := sel
			c.mutate(&altered)
			a, _ := legacyInput(altered, f.response.Raw, "resource:synthetic-connector", "100")
			got, err := EvaluateLegacyResponse(table, f.response, a)
			if err != nil || got.Reason != roweval.ReasonNoMatch || got.Native != nil || got.Candidate != nil || got.Subject != nil || !bytes.Equal(got.Raw, f.response.Raw) {
				t.Fatalf("mutated selector matched: %+v %v", got, err)
			}
		})
	}
	bad := bytes.Clone(f.response.Raw)
	bad[len(bad)-2] ^= 1
	cases := map[string]tesla.LegacyFDE0ObservationSpec{}
	for _, length := range []int{7, 9, 10, 12, 14} {
		wrong := f.response
		wrong.Raw = legacyFrame(t, sel.Command, make([]byte, length))
		cases[fmt.Sprintf("invalid-length-%d", length)] = wrong
	}
	corrupted := f.response
	corrupted.Raw = bad
	cases["checksum"] = corrupted
	truncated := f.response
	truncated.Raw = truncated.Raw[:len(truncated.Raw)-1]
	cases["truncated"] = truncated
	wrongDirection := f.response
	wrongDirection.Direction = tesla.LegacyWallConnectorRequest
	cases["wrong-wire-direction"] = wrongDirection
	wrongCommand := f.response
	wrongCommand.Raw = legacyFrames(t, f.length, 0x05, 600, 2000, 1000).request.Raw
	cases["wrong-wire-command"] = wrongCommand
	for _, c := range []struct {
		name          string
		enabled       bool
		compatibility tesla.LegacyWallConnectorCompatibility
	}{
		{"disabled-profile", false, tesla.LegacyWallConnectorFamilyCompatible},
		{"unknown-profile", true, tesla.LegacyWallConnectorUnknown},
		{"qualification-mismatch", true, tesla.LegacyWallConnectorBuildConfirmed},
	} {
		spec := f.response
		var err error
		spec.Profile, err = tesla.NewLegacyWallConnectorProfile(tesla.LegacyWallConnectorProfileConfig{Enabled: c.enabled, Compatibility: c.compatibility})
		if err != nil {
			t.Fatal(err)
		}
		cases[c.name] = spec
	}
	for name, spec := range cases {
		t.Run(name, func(t *testing.T) {
			a, _ := legacyInput(sel, spec.Raw, "resource:synthetic-connector", "100")
			got, err := EvaluateLegacyResponse(table, spec, a)
			if err == nil || !bytes.Equal(got.Raw, spec.Raw) || got.Native != nil || got.Candidate != nil || got.Subject != nil {
				t.Fatalf("invalid frame yielded a partial fact: %+v; %v", got, err)
			}
		})
	}
}

func checkLegacyRequestRejections(t *testing.T, table roweval.Table[LegacySelector], f legacyFixture) {
	t.Helper()
	cmd := tesla.LegacyCommand{Prefix: 0xfb, Opcode: 0xe0}
	sel := LegacySelector{cmd, tesla.LegacyWallConnectorRequest, f.length, 5, 2}
	for _, length := range []int{7, 9, 10, 12, 14} {
		t.Run(fmt.Sprintf("request-invalid-length-%d", length), func(t *testing.T) {
			spec := f.request
			spec.Raw = legacyFrame(t, cmd, make([]byte, length))
			assertLegacyRequestRejected(t, table, sel, spec)
		})
	}
	t.Run("request-checksum", func(t *testing.T) {
		spec := f.request
		spec.Raw = bytes.Clone(spec.Raw)
		spec.Raw[len(spec.Raw)-2] ^= 1
		assertLegacyRequestRejected(t, table, sel, spec)
	})
}

func assertLegacyRequestRejected(t *testing.T, table roweval.Table[LegacySelector], sel LegacySelector, spec tesla.LegacyFBE0ObservationSpec) {
	t.Helper()
	a, _ := legacyInput(sel, spec.Raw, "resource:synthetic-connector", "100")
	got, err := EvaluateLegacyRequest(table, spec, a)
	if err == nil || !bytes.Equal(got.Raw, spec.Raw) || got.Native != nil || got.Candidate != nil || got.Subject != nil {
		t.Fatalf("invalid request produced a partial fact: %+v; %v", got, err)
	}
}

func candidate(policy semreg.PolicyID, received string, raw []byte) semreg.FactCandidate {
	binding, source, epoch, gen := semreg.NativeBindingID("binding.synthetic"), semreg.SourceID("source.synthetic"), semreg.SourceEpochID("epoch.synthetic"), semreg.Uint64("2")
	ev := []semreg.EvidenceRef{{Owner: "test.synthetic", Kind: "evidence.native", Digest: semreg.Digest(fmt.Sprintf("sha256:%x", sha256.Sum256(raw))), Contract: "test.native/v1", Access: semreg.EvidenceAccessPublic, Redaction: semreg.RedactionNone}}
	return semreg.FactCandidate{CandidateID: "candidate.synthetic.1", Revision: "7", BindingID: &binding, SourceEpochID: &epoch, DriverGeneration: &gen,
		Quality:         semreg.Quality{Assertion: semreg.AssertionObserved, Qualification: semreg.QualificationQualified, Promotion: semreg.PromotionPromoted, Validity: semreg.ValidityGood, Availability: semreg.AvailabilityAvailable, Freshness: semreg.FreshnessFresh, Reasons: []semreg.DefinitionID{}},
		Times:           semreg.Times{ReceivedAt: semreg.TimePoint{UnixNanoseconds: semreg.Int64(received), ClockID: "clock.synthetic", UncertaintyNS: "0"}, ReceiptMonotonic: semreg.MonotonicPoint{ClockEpochID: "clock:synthetic", Nanoseconds: "100"}, EvaluatedAt: semreg.TimePoint{UnixNanoseconds: "300", ClockID: "clock.synthetic", UncertaintyNS: "0"}, EvaluateMonotonic: semreg.MonotonicPoint{ClockEpochID: "clock:synthetic", Nanoseconds: "200"}, SourceAt: &semreg.TimePoint{UnixNanoseconds: "90", ClockID: "clock.synthetic", UncertaintyNS: "5"}},
		FreshnessPolicy: semreg.FreshnessPolicy{PolicyID: policy, Version: "1.0.0", FreshForNS: "1000", RetainForNS: "2000", MaxWallUncertaintyNS: "0"},
		Origin:          semreg.OriginRef{OriginID: "origin.synthetic", Kind: semreg.OriginNativeObservation, SourceID: &source, SourceEpochID: &epoch, BindingID: &binding, Evidence: ev}, Evidence: ev}
}

func expectRef(pack semreg.DefinitionID, id semreg.DefinitionID) semreg.DefinitionRef {
	return semreg.DefinitionRef{Pack: semreg.PackRef{ID: pack, Version: "1.0.0"}, ID: id, Version: "1.0.0"}
}

func roles(want roweval.Subject, facts, operations []semreg.DefinitionRef) roweval.Roles {
	return roweval.Roles{Subjects: map[string]roweval.RoleBinding{want.Role: {ServiceInstance: want.ServiceInstance, CapabilityInstance: want.CapabilityInstance}}, Catalog: []semreg.DefinitionIndex{{Pack: want.Service.Pack, Services: []semreg.DefinitionRef{want.Service}, Capabilities: []semreg.DefinitionRef{want.Capability}, Fields: facts, Operations: operations}}}
}

func subject(role string, pack, service, capability semreg.DefinitionID, resource string) roweval.Subject {
	instance := semreg.CapabilityInstanceID("capability." + resource)
	return roweval.Subject{Role: role, Service: expectRef(pack, service), Capability: expectRef(pack, capability), ServiceInstance: semreg.ServiceInstanceID(resource), CapabilityInstance: &instance}
}

func assertCandidate(t *testing.T, got roweval.Evaluation, tpl semreg.FactCandidate, sub roweval.Subject, fact semreg.DefinitionRef, dim semreg.DefinitionID, resource string, value semreg.Value) {
	t.Helper()
	key := semreg.FactKey{PackID: fact.Pack.ID, PackVersion: fact.Pack.Version, FactID: fact.ID, Dimensions: []semreg.Dimension{{ID: dim, Value: semreg.Value{Kind: semreg.ValueText, Text: &resource}}}}
	if got.Candidate == nil || !reflect.DeepEqual(got.Subject, &sub) || !reflect.DeepEqual(got.Candidate.Key, key) {
		t.Fatalf("candidate key/subject = %+v / %+v; need %+v / %+v", got.Candidate, got.Subject, key, sub)
	}
	if value.Quantity != nil {
		assertNumber(t, got.Candidate.Value, value.Quantity.Unit, rational(value.Quantity.Number))
		value = *got.Candidate.Value
	}
	tpl.Key, tpl.Value = key, &value
	if !reflect.DeepEqual(got.Candidate, &tpl) {
		t.Fatalf("candidate metadata/value changed\ngot  %+v\nwant %+v", got.Candidate, &tpl)
	}
}

func assertNumber(t *testing.T, value *semreg.Value, unit semreg.DefinitionID, expected *big.Rat) {
	t.Helper()
	if value == nil || value.Quantity == nil || value.Quantity.Unit != unit {
		t.Fatalf("value=%+v, want %s %s", value, expected, unit)
	}
	actual := rational(value.Quantity.Number)
	if actual == nil || actual.Cmp(expected) != 0 {
		t.Fatalf("value=%+v, want %s %s", value, expected, unit)
	}
}

func rational(d semreg.Decimal) *big.Rat {
	n, ok := new(big.Rat).SetString(fmt.Sprintf("%se%d", d.Coefficient, d.Exponent10))
	if !ok {
		return nil
	}
	return n
}

func quantity(d semreg.Decimal, unit semreg.DefinitionID) semreg.Value {
	return semreg.Value{Kind: semreg.ValueQuantity, Quantity: &semreg.Quantity{Number: d, Unit: unit}}
}

func TestLegacyResponseRequiresResolvedFreshSource(t *testing.T) {
	for _, length := range []uint16{11, 13} {
		f := legacyFrames(t, length, 0x09, 2700, 1825, 900)
		r, err := tesla.NewLegacyFDE0Observation(f.response)
		if err != nil {
			t.Fatal(err)
		}
		at := LegacySelector{tesla.LegacyCommand{Prefix: 0xfd, Opcode: 0xe0}, tesla.LegacyWallConnectorResponse, length, 5, 2}
		a, _ := legacyInput(at, f.response.Raw, "resource:synthetic-connector", "100")
		obs := reader.LegacyObservation{Source: *a.Template.Origin.SourceID, Connector: "resource:synthetic-connector", Disposition: reader.LegacyAttributed, Wire: f.response.Raw, Secondary: &r}
		good, err := EvaluateLegacyObservation(obs, a)
		if err != nil || good.Candidate == nil {
			t.Fatalf("resolved response: %+v %v", good, err)
		}
		assertNumber(t, good.Candidate.Value, "unit.ampere", big.NewRat(1825, 100))
		if length == 11 && os.Getenv("MANIFEST_CASE") != "" {
			recordLegacyAllocation(t, obs, a, good)
		}
		for _, change := range []struct {
			name  string
			alter func(*reader.LegacyObservation, *roweval.Acquired[LegacySelector])
		}{
			{"wrong-source", func(o *reader.LegacyObservation, _ *roweval.Acquired[LegacySelector]) { o.Source = "source.other" }},
			{"unattributed", func(o *reader.LegacyObservation, _ *roweval.Acquired[LegacySelector]) {
				o.Disposition = reader.LegacyUnattributed
			}},
			{"missing-connector", func(o *reader.LegacyObservation, _ *roweval.Acquired[LegacySelector]) { o.Connector = "" }},
			{"stale", func(_ *reader.LegacyObservation, a *roweval.Acquired[LegacySelector]) {
				a.Template.Quality.Freshness = semreg.FreshnessStale
			}},
		} {
			t.Run(fmt.Sprintf("%d/%s", length, change.name), func(t *testing.T) {
				o, input := obs, a
				change.alter(&o, &input)
				got, err := EvaluateLegacyObservation(o, input)
				if err != nil || got.Candidate != nil || got.WithdrawCharging != nil || got.Native == nil || got.Native.Raw != 1825 {
					t.Fatalf("unavailable response: %+v %v", got, err)
				}
			})
		}
		ambiguous := LegacyRows(length, a.Template.FreshnessPolicy.PolicyID)
		duplicate := ambiguous.Native[0]
		duplicate.ID += ".duplicate"
		ambiguous.Native = append(ambiguous.Native, duplicate)
		if err := roweval.ValidateTable(ambiguous, descriptors[LegacySelector](), a.Roles); err == nil {
			t.Fatal("duplicate selector was admitted")
		} else if te, ok := err.(*roweval.TableError); !ok || te.Reason != roweval.ReasonAmbiguous {
			t.Fatalf("expected ambiguity, got %v", err)
		}
	}
}

func recordLegacyAllocation(t *testing.T, obs reader.LegacyObservation, input roweval.Acquired[LegacySelector], result LegacyEvaluation) {
	t.Helper()
	const caseID = "bb04-legacy-fde0-allocation"
	const rowID = "legacy-fde0-allocated-current"
	if os.Getenv("MANIFEST_CASE") != caseID || os.Getenv("MANIFEST_ROW") != rowID || os.Getenv("MANIFEST_ASSERTION") != "binding" {
		t.Fatalf("unexpected legacy allocation comparison case %q", os.Getenv("MANIFEST_CASE"))
	}
	fact := result.Candidate
	resultFile := manifestresult.New(t, caseID, manifestresult.Specification)
	t.Logf("MANIFEST_RESULT case=%s row=%s assertion=binding", caseID, rowID)
	t.Logf("MANIFEST_INPUT raw=%x qualifiers=%s clock=%s state=%s", obs.Wire, input.Template.Quality.Qualification, input.Template.Times.ReceivedAt.ClockID, input.Template.Quality.Assertion)
	resultFile.Logf(t, "MANIFEST_META origin=%s quality=%s source=%s timing=%s:%s provenance=%s", fact.Origin.OriginID, fact.Quality.Validity, *fact.Origin.SourceID, fact.Times.EvaluateMonotonic.ClockEpochID, fact.Times.EvaluateMonotonic.Nanoseconds, fact.Evidence[0].Kind)
	resultFile.Logf(t, "MANIFEST_FIELD field=native.allocated_current_centiamperes expected=1825 observed=%d", result.Native.Raw)
	resultFile.Logf(t, "MANIFEST_FIELD field=binding.key expected=evse.limit.allocated_current observed=%s", fact.Key.FactID)
	resultFile.Logf(t, "MANIFEST_FIELD field=binding.subject expected=resource:synthetic-connector observed=%s", *fact.Key.Dimensions[0].Value.Text)
	resultFile.Logf(t, "MANIFEST_FIELD field=binding.value expected=18.25 observed=%s", rational(fact.Value.Quantity.Number).FloatString(2))
}

type heartbeatBus struct {
	in      []byte
	out     []byte
	sends   int
	drained chan struct{}
}

func (b *heartbeatBus) ReceiveByte(ctx context.Context) (byte, error) {
	if len(b.in) > 0 {
		first := b.in[0]
		b.in = b.in[1:]
		return first, nil
	}
	close(b.drained)
	<-ctx.Done()
	return 0, ctx.Err()
}
func (b *heartbeatBus) Send(p []byte) {
	b.sends++
	b.out = append(b.out, p...)
}
func (*heartbeatBus) Close() error { return nil }

func TestLegacyHeartbeatPassiveReplayThroughReader(t *testing.T) {
	for _, length := range []uint16{11, 13} {
		for _, responseFirst := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d/response-first-%t", length, responseFirst), func(t *testing.T) {
				f := legacyFrames(t, length, 9, 2000, 1875, 1003)
				first, second := f.request.Raw, f.response.Raw
				if responseFirst {
					first, second = second, first
				}
				bus := &heartbeatBus{in: append(bytes.Clone(first), second...), drained: make(chan struct{})}
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				m := reader.NewLegacyMonitor(reader.LegacyConfig{SerialPath: "synthetic", Source: "source.synthetic", Profile: f.response.Profile,
					Binding: &reader.LegacyBinding{EVSE: "resource:synthetic-evse", Connector: "resource:synthetic-connector", PrimaryID: 1, SecondaryID: 2}},
					func(string, uint32) (session.ByteSource, error) { return bus, nil })
				if err := m.Start(ctx, nil); err != nil {
					t.Fatal(err)
				}
				defer m.Stop(context.Background())
				select {
				case <-bus.drained:
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
				snap := m.Snapshot()
				if snap.Primary == nil || snap.Secondary == nil {
					t.Fatalf("passive snapshot %+v", snap)
				}
				for _, tc := range []struct {
					obs     *reader.LegacyObservation
					at      LegacySelector
					native  uint64
					current *big.Rat
				}{
					{snap.Primary, LegacySelector{tesla.LegacyCommand{Prefix: 0xfb, Opcode: 0xe0}, tesla.LegacyWallConnectorRequest, length, 5, 2}, 2000, nil},
					{snap.Secondary, LegacySelector{tesla.LegacyCommand{Prefix: 0xfd, Opcode: 0xe0}, tesla.LegacyWallConnectorResponse, length, 5, 2}, 1875, big.NewRat(1875, 100)},
				} {
					a, _ := legacyInput(tc.at, tc.obs.Wire, string(tc.obs.Connector), "100")
					got, err := EvaluateLegacyObservation(*tc.obs, a)
					if err != nil || got.Native == nil || got.Native.Raw != tc.native {
						t.Fatalf("passive row %+v %v", got, err)
					}
					if tc.current == nil {
						if got.Candidate != nil || got.RequestedAbsoluteCA == nil || *got.RequestedAbsoluteCA != 2000 {
							t.Fatalf("request fact or missing offer: %+v", got)
						}
					} else {
						if got.Candidate == nil {
							t.Fatalf("missing response fact: %+v", got)
						}
						assertNumber(t, got.Candidate.Value, "unit.ampere", tc.current)
					}
				}
				if len(bus.out) != 0 {
					t.Fatalf("passive replay transmitted %d bytes", len(bus.out))
				}
			})
		}
	}
}
