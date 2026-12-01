package pv

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"testing"

	wire "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-modbusreg/sunspec"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	pvpack "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/packs/pv"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/roweval"
)

func TestSunSpecInverterPower(t *testing.T) {
	var vectors struct {
		Read []struct {
			Name, Value, Exponent        string
			Exponent10                   int32
			Function                     wire.FunctionCode
			Model, Length, Offset, Count uint16
			Occurrence                   uint32
			Words                        map[uint16]string
		}
	}
	raw, err := os.ReadFile("sunspec_inverter_vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &vectors); err != nil {
		t.Fatal(err)
	}
	registry, err := sunspec.NewStandardSunSpecDecoderRegistry(sunspec.ModelsRevisionV1)
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range vectors.Read {
		t.Run(v.Name, func(t *testing.T) {
			key := sunspec.DecoderKey{ModelID: v.Model, ModelLength: v.Length, SchemaRevision: sunspec.ModelsRevisionV1}
			const policy = "pv.telemetry.fast.v1"
			table, err := SunSpecInverterRows(registry, key, v.Occurrence, policy)
			if err != nil {
				t.Fatal(err)
			}
			selector := SunSpecSelector{v.Function, v.Model, v.Occurrence, v.Offset, v.Count}
			payload := make([]byte, 2*(int(v.Length)+2))
			for offset, word := range v.Words {
				value, err := strconv.ParseUint(word, 16, 16)
				if err != nil {
					t.Fatal(err)
				}
				binary.BigEndian.PutUint16(payload[2*offset:], uint16(value))
			}
			var powerRow roweval.NativeRow[SunSpecSelector]
			var scaleRow roweval.NativeRow[SunSpecSelector]
			for _, row := range table.Native {
				switch row.ID {
				case "inverter.ac.power.active":
					powerRow = row
				case "inverter.scale.active_power":
					scaleRow = row
				}
			}
			if powerRow.At != selector {
				t.Fatalf("W selector = %+v, want %+v", powerRow.At, selector)
			}
			if v.Exponent == "" {
				if powerRow.Decode.Numeric != nil || scaleRow.ID != "" {
					t.Fatal("float power has a scale row")
				}
			} else {
				scaleSelector := SunSpecSelector{3, 103, v.Occurrence, 15, 1}
				if scaleRow.At != scaleSelector || powerRow.Decode.Numeric == nil || powerRow.Decode.Numeric.ExponentRow != v.Exponent {
					t.Fatalf("W_SF selector or link missing: %+v, %+v", scaleRow, powerRow)
				}
			}
			pack := semreg.PackRef{ID: "helianthus.pack.pv", Version: "1.0.0"}
			fact := semreg.DefinitionRef{Pack: pack, ID: "pv.ac.aggregate_active_power", Version: "1.0.0"}
			service := semreg.DefinitionRef{Pack: pack, ID: "pv.service.inverter", Version: "1.0.0"}
			capability := semreg.DefinitionRef{Pack: pack, ID: "pv.capability.read.inverter", Version: "1.0.0"}
			a := roweval.Acquired[SunSpecSelector]{
				Selector: selector, Payload: payload, Descriptors: SunSpecDescriptors(),
				Template:    testCandidate(policy, payload),
				Coordinates: map[string]string{"inverter-resource": "resource:synthetic-inverter"},
				Roles: roweval.Roles{
					Subjects: map[string]roweval.RoleBinding{"inverter": {ServiceInstance: "service.synthetic.inverter"}},
					Catalog:  []semreg.DefinitionIndex{{Pack: pack, Services: []semreg.DefinitionRef{service}, Capabilities: []semreg.DefinitionRef{capability}, Fields: []semreg.DefinitionRef{fact}}},
				},
			}
			got, err := roweval.Evaluate(table, a)
			if err != nil || got.Candidate == nil || got.Native == nil {
				t.Fatalf("evaluation = %+v, %v", got, err)
			}
			q := got.Candidate.Value.Quantity
			if q == nil || q.Number.Coefficient != v.Value || q.Number.Exponent10 != v.Exponent10 ||
				q.Unit != "unit.watt" || got.Candidate.Key.FactID != fact.ID {
				t.Fatalf("power candidate = %+v", got.Candidate)
			}
			wantRaw := uint64(binary.BigEndian.Uint16(payload[2*v.Offset:]))
			if v.Count == 2 {
				wantRaw = uint64(binary.BigEndian.Uint32(payload[2*v.Offset:]))
			}
			if got.Native.Raw != wantRaw || got.Native.Unit != "W" {
				t.Fatalf("native = %+v", got.Native)
			}
			for field, miss := range map[string]SunSpecSelector{
				"function":   {4, v.Model, v.Occurrence, v.Offset, v.Count},
				"model":      {v.Function, 1, v.Occurrence, v.Offset, v.Count},
				"occurrence": {v.Function, v.Model, v.Occurrence + 1, v.Offset, v.Count},
				"offset":     {v.Function, v.Model, v.Occurrence, 0, v.Count},
				"count":      {v.Function, v.Model, v.Occurrence, v.Offset, v.Count + 1},
			} {
				a.Selector = miss
				got, err := roweval.Evaluate(table, a)
				if err != nil || got.Reason != roweval.ReasonNoMatch || got.Native != nil {
					t.Errorf("mismatched %s evaluated: %+v, %v", field, got, err)
				}
			}
		})
	}
}
func testCandidate(policy semreg.PolicyID, raw []byte) semreg.FactCandidate {
	binding, source, epoch, gen := semreg.NativeBindingID("binding.synthetic"), semreg.SourceID("source.synthetic"), semreg.SourceEpochID("epoch.synthetic"), semreg.Uint64("2")
	ev := []semreg.EvidenceRef{{Owner: "test.synthetic", Kind: "evidence.native", Digest: semreg.Digest(fmt.Sprintf("sha256:%x", sha256.Sum256(raw))), Contract: "test.native/v1", Access: semreg.EvidenceAccessPublic, Redaction: semreg.RedactionNone}}
	return semreg.FactCandidate{CandidateID: "candidate.synthetic.1", Revision: "7", BindingID: &binding, SourceEpochID: &epoch, DriverGeneration: &gen,
		Quality:         semreg.Quality{Assertion: semreg.AssertionObserved, Qualification: semreg.QualificationQualified, Promotion: semreg.PromotionPromoted, Validity: semreg.ValidityGood, Availability: semreg.AvailabilityAvailable, Freshness: semreg.FreshnessFresh, Reasons: []semreg.DefinitionID{}},
		Times:           semreg.Times{ReceivedAt: semreg.TimePoint{UnixNanoseconds: "100", ClockID: "clock.synthetic", UncertaintyNS: "0"}, ReceiptMonotonic: semreg.MonotonicPoint{ClockEpochID: "clock:synthetic", Nanoseconds: "100"}, EvaluatedAt: semreg.TimePoint{UnixNanoseconds: "300", ClockID: "clock.synthetic", UncertaintyNS: "0"}, EvaluateMonotonic: semreg.MonotonicPoint{ClockEpochID: "clock:synthetic", Nanoseconds: "200"}, SourceAt: &semreg.TimePoint{UnixNanoseconds: "90", ClockID: "clock.synthetic", UncertaintyNS: "5"}},
		FreshnessPolicy: semreg.FreshnessPolicy{PolicyID: policy, Version: "1.0.0", FreshForNS: "1000", RetainForNS: "2000", MaxWallUncertaintyNS: "0"},
		Origin:          semreg.OriginRef{OriginID: "origin.synthetic", Kind: semreg.OriginNativeObservation, SourceID: &source, SourceEpochID: &epoch, BindingID: &binding, Evidence: ev}, Evidence: ev}
}

func TestSunSpecFloat32ReadingsRetainWireBits(t *testing.T) {
	for _, tc := range []struct {
		raw  uint32
		want semreg.Decimal
	}{
		{0x3dcccccd, semreg.Decimal{Coefficient: "1", Exponent10: -1}},
		{0x3f8ccccd, semreg.Decimal{Coefficient: "11", Exponent10: -1}},
		{0x69045951, semreg.Decimal{Coefficient: "9999999562023526247432192"}},
	} {
		t.Run(fmt.Sprintf("%08x", tc.raw), func(t *testing.T) {
			registry, err := sunspec.NewStandardSunSpecDecoderRegistry(sunspec.ModelsRevisionV1)
			if err != nil {
				t.Fatal(err)
			}
			key := sunspec.DecoderKey{ModelID: 113, ModelLength: 60, SchemaRevision: sunspec.ModelsRevisionV1}
			const policy = "pv.telemetry.fast.v1"
			table, err := SunSpecInverterRows(registry, key, 2, policy)
			if err != nil {
				t.Fatal(err)
			}
			payload := make([]byte, 2*(int(key.ModelLength)+2))
			const offset = 2
			binary.BigEndian.PutUint32(payload[2*offset:], tc.raw)
			got, err := roweval.Evaluate(table, roweval.Acquired[SunSpecSelector]{
				Selector: SunSpecSelector{3, 113, 2, offset, 2},
				Payload:  payload, Descriptors: SunSpecDescriptors(), Template: testCandidate(policy, payload),
				Coordinates: map[string]string{"inverter-resource": "resource:synthetic-inverter"},
				Roles: roweval.Roles{
					Subjects: map[string]roweval.RoleBinding{"inverter": {ServiceInstance: "service.synthetic.inverter"}},
					Catalog:  []semreg.DefinitionIndex{pvpack.New().Definitions()},
				},
			})
			if err != nil || got.Native == nil || got.Native.Raw != uint64(tc.raw) || got.Candidate == nil {
				t.Fatalf("current reading: %+v, %v", got, err)
			}
			q := got.Candidate.Value.Quantity
			if got.Candidate.Key.FactID != "pv.ac.aggregate_current" || q == nil || q.Number != tc.want || q.Unit != "unit.ampere" {
				t.Fatalf("current candidate: %+v", got.Candidate)
			}
		})
	}
}
