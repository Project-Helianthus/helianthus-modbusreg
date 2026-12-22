package driver

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-modbusreg/internal/sunspecfixture"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
)

func TestManagedSunSpecSplitPhaseMeterQualification(t *testing.T) {
	const integerUnit, floatUnit = 207, 208
	for _, tc := range []struct {
		name        string
		unit        byte
		missing     int // Offset from the model ID, or zero for no missing point.
		optional    string
		shortLength bool
		rejected    bool
	}{
		{name: "both models qualify"},
		{name: "202 optional AphA absent", unit: integerUnit, missing: 3, optional: "meter.ac.current.phase_a"},
		{name: "202 required AphB absent", unit: integerUnit, missing: 4, rejected: true},
		{name: "202 required AphC absent", unit: integerUnit, missing: 5, rejected: true},
		{name: "202 required BN absent", unit: integerUnit, missing: 9, rejected: true},
		{name: "202 length 104 rejected", unit: integerUnit, shortLength: true, rejected: true},
		{name: "212 required AphA absent", unit: floatUnit, missing: 4, rejected: true},
		{name: "212 required AphB absent", unit: floatUnit, missing: 6, rejected: true},
		{name: "212 optional AphC absent", unit: floatUnit, missing: 8, optional: "meter.ac.current.phase_c"},
		{name: "212 required AB absent", unit: floatUnit, missing: 20, rejected: true},
		{name: "212 length 123 rejected", unit: floatUnit, shortLength: true, rejected: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			reg := sunspecfixture.Registry(t)
			image := func(label string, body []uint16) []uint16 {
				common := sunspecfixture.CommonWords(t, reg, "Synthetic instrumentation", label, "")
				words := append([]uint16{sunspecfixture.SignatureFirst, sunspecfixture.SignatureSecond}, common...)
				words = append(words, body...)
				return append(words, 0xffff, 0)
			}
			integer, floating := splitPhaseMeterWords()
			walks := []meterReadWalk{{1, image("Inverter fixture", sunspecfixture.InverterWords(t, reg, 103, nil))}}
			for _, meter := range []struct {
				unit        byte
				body        []uint16
				unavailable []uint16
			}{
				{integerUnit, integer, []uint16{0x8000}},
				{floatUnit, floating, []uint16{0x7fc0, 0}},
			} {
				if tc.unit == meter.unit && tc.missing != 0 {
					copy(meter.body[tc.missing:], meter.unavailable)
				}
				if tc.unit == meter.unit && tc.shortLength {
					meter.body[1]--
					meter.body = meter.body[:len(meter.body)-1]
				}
				walks = append(walks, meterReadWalk{meter.unit, image(fmt.Sprintf("Meter fixture %d", meter.body[0]), meter.body)})
			}
			listener, served := managedMeterReadResponder(t, walks)
			config := sunSpecTestConfig(mixedReplayTransport(t, listener))
			config.Options = meterUnitOptions(
				fmt.Sprintf(`{"unit":%d,"position":2,"role":"feeder"},{"unit":%d,"position":2,"role":"feeder"}`, integerUnit, floatUnit),
				`"pacing":{"cycle":3600000000000,"backoff_floor":1000000000,"backoff_ceiling":30000000000},`,
			)
			instance, session := startSunSpecTestInstance(t, ctx, config)
			wantInteger := [6]semreg.Decimal{
				{Coefficient: "1215", Exponent10: -2}, {Coefficient: "1697", Exponent10: -2}, {Coefficient: "312", Exponent10: -2},
				{Coefficient: "1198", Exponent10: -1}, {Coefficient: "1203", Exponent10: -1}, {Coefficient: "2401", Exponent10: -1},
			}
			wantFloat := [6]semreg.Decimal{
				{Coefficient: "135", Exponent10: -1}, {Coefficient: "1775", Exponent10: -2}, {Coefficient: "2125", Exponent10: -3},
				{Coefficient: "11925", Exponent10: -2}, {Coefficient: "1205", Exponent10: -1}, {Coefficient: "23975", Exponent10: -2},
			}
			integerIDs := assertManagedSplitPhaseMeter(t, session, integerUnit, wantInteger, tc.optional, tc.unit == integerUnit, tc.rejected)
			floatIDs := assertManagedSplitPhaseMeter(t, session, floatUnit, wantFloat, tc.optional, tc.unit == floatUnit, tc.rejected)
			for _, id := range integerIDs {
				if id != "" && slices.Contains(floatIDs[:], id) {
					t.Fatalf("independent meter units share candidate %s", id)
				}
			}
			if len(session.routes)+len(session.executors) != 0 || len(session.methods) != 2 ||
				session.methods["read-registers"] == nil || session.methods["read-profile-observation"] == nil {
				t.Fatal("read-only split-phase replay registered controls")
			}
			if report := instance.Stop(ctx); !report.Confirmed || report.Err != nil {
				t.Fatalf("stop: %+v", report)
			}
			requireManagedMeterReads(t, ctx, served)
			t.Log("three complete FC03 walks on units 1, 207 and 208, zero controls")
		})
	}
}

func splitPhaseMeterWords() ([]uint16, []uint16) {
	integer := make([]uint16, 105+2)
	integer[0], integer[1] = 202, 105
	// A, AphA–AphC, A_SF, PhV, PhVphA–PhVphC, PPV, PhVphAB/BC/CA, V_SF.
	copy(integer[2:], []uint16{3224, 1215, 1697, 312, 0xfffe, 1200, 1198, 1203, 0x8000, 2399, 2401, 0x8000, 0x8000, 0xffff})
	integer[39], integer[47] = 20, 100 // Low words of TotWhExp and TotWhImp.

	floating := make([]uint16, 124+2)
	floating[0], floating[1] = 212, 124
	// A, AphA–AphC, PhV, PhVphA–PhVphC, PPV, PPVphAB/BC/CA.
	for i, value := range []float32{33.375, 13.5, 17.75, 2.125, 120, 119.25, 120.5, 0, 239.5, 239.75, 0, 0} {
		copy(floating[2+i*2:], sunspecfixture.Float32Words(value))
	}
	floating[16], floating[22], floating[24] = 0x7fc0, 0x7fc0, 0x7fc0 // Unimplemented CN, BC and CA.
	return integer, floating
}

func assertManagedSplitPhaseMeter(t *testing.T, session *recordingTCPTestSession, unit byte, want [6]semreg.Decimal, optional string, affected, rejected bool) [6]semreg.CandidateID {
	t.Helper()
	var ids [6]semreg.CandidateID
	slot := fmt.Sprintf("unit-%d.position-2", unit)
	if affected && rejected {
		id := semreg.ResourceID("resource:resource.meter:" + slot)
		for _, batch := range session.batches {
			if slices.ContainsFunc(batch.ResourceUpserts, func(r semreg.Resource) bool { return r.ResourceID == id }) {
				t.Fatalf("unqualified meter on unit %d published a resource", unit)
			}
		}
		for member := range session.members {
			if strings.HasPrefix(member, slot+":") {
				t.Fatalf("unqualified meter registered %s", member)
			}
		}
		return ids
	}
	batch := managedMeterBatch(t, session.batches, slot)
	wantCounts := map[semreg.DefinitionID]int{}
	for i, row := range []struct {
		field, nativeUnit, dimensionValue string
		fact, unit, dimension             semreg.DefinitionID
	}{
		{"meter.ac.current.phase_a", "A", "resource:resource.phase:phase_a", "infrastructure.ac.current", "unit.ampere", "infrastructure.dimension.phase"},
		{"meter.ac.current.phase_b", "A", "resource:resource.phase:phase_b", "infrastructure.ac.current", "unit.ampere", "infrastructure.dimension.phase"},
		{"meter.ac.current.phase_c", "A", "resource:resource.phase:phase_c", "infrastructure.ac.current", "unit.ampere", "infrastructure.dimension.phase"},
		{"meter.ac.voltage.line_neutral.phase_a", "V", "resource:resource.phase:phase_a", "infrastructure.ac.voltage", "unit.volt", "infrastructure.dimension.phase"},
		{"meter.ac.voltage.line_neutral.phase_b", "V", "resource:resource.phase:phase_b", "infrastructure.ac.voltage", "unit.volt", "infrastructure.dimension.phase"},
		{"meter.ac.voltage.line_line.ab", "V", "resource:resource.line_pair:line_ab", "infrastructure.ac.voltage_line_line", "unit.volt", "infrastructure.dimension.line_pair"},
	} {
		if affected && row.field == optional {
			if session.members[slot+":"+row.field] != nil {
				t.Fatalf("unavailable meter field registered: %s:%s", slot, row.field)
			}
			continue
		}
		wantCounts[row.fact]++
		number := want[i]
		readManagedMeterNative(t, session, slot, row.field, row.nativeUnit, number.Coefficient, number.Exponent10)
		index := slices.IndexFunc(batch.FactUpserts, func(c semreg.FactCandidate) bool {
			dims := c.Key.Dimensions
			return c.Key.FactID == row.fact && len(dims) == 1 && dims[0].ID == row.dimension &&
				dims[0].Value.Text != nil && *dims[0].Value.Text == row.dimensionValue &&
				c.Value != nil && c.Value.Quantity != nil &&
				c.Value.Quantity.Unit == row.unit && c.Value.Quantity.Number == number &&
				c.Quality.Qualification == semreg.QualificationQualified && c.Quality.Freshness == semreg.FreshnessFresh
		})
		if index < 0 {
			t.Fatalf("unit %d missing fresh, qualified %s reading %v %s on %s", unit, row.field, number, row.unit, row.dimensionValue)
		}
		ids[i] = batch.FactUpserts[index].CandidateID
	}
	for fact, want := range wantCounts {
		if got := len(meterUnitFacts([]semreg.PublicationBatch{batch}, fact)); got != want {
			t.Fatalf("unit %d has %d candidates for %s, want %d", unit, got, fact, want)
		}
	}
	for _, field := range []string{"meter.ac.voltage.line_neutral.phase_c", "meter.ac.voltage.line_line.bc", "meter.ac.voltage.line_line.ca"} {
		if session.members[slot+":"+field] != nil {
			t.Fatalf("unavailable meter field registered: %s:%s", slot, field)
		}
	}
	return ids
}
