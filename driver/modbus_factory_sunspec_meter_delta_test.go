package driver

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-modbusreg/internal/sunspecfixture"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
)

func TestManagedSunSpecDeltaMeterPublishesLinePairsWithoutNeutral(t *testing.T) {
	for _, c := range []struct {
		name          string
		inverterModel uint16
		meterModel    uint16
		position      int
		length        uint16
		words         map[int]uint16
		want          [3]semreg.Decimal
	}{
		{
			name: "204 integer with scale", inverterModel: 103, meterModel: 204, position: 2, length: 105,
			// Zero-based offsets from the model ID.
			words: map[int]uint16{7: 0x8000, 8: 0x8000, 9: 0x8000, 10: 0x8000,
				11: 3990, 12: 3983, 13: 3994, 14: 4005, 15: 0xffff,
				39: 20, 47: 100}, // Nonzero low words of the two required Wh accumulators.
			want: [3]semreg.Decimal{{Coefficient: "3983", Exponent10: -1}, {Coefficient: "3994", Exponent10: -1}, {Coefficient: "4005", Exponent10: -1}},
		},
		{
			name: "214 IEEE float", inverterModel: 113, meterModel: 214, position: 3, length: 124,
			// The line-pair words encode 401.25, 402.5 and 403.75 V.
			words: map[int]uint16{10: 0x7fc0, 12: 0x7fc0, 14: 0x7fc0, 16: 0x7fc0,
				18: 0x43c8, 20: 0x43c8, 21: 0xa000, 22: 0x43c9, 23: 0x4000, 24: 0x43c9, 25: 0xe000},
			want: [3]semreg.Decimal{{Coefficient: "40125", Exponent10: -2}, {Coefficient: "4025", Exponent10: -1}, {Coefficient: "40375", Exponent10: -2}},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			reg := sunspecfixture.Registry(t)
			inverterCommon := sunspecfixture.CommonWords(t, reg, "Fronius", "GEN24", "synthetic-next")
			inverter := append([]uint16{0x5375, 0x6e53}, inverterCommon...)
			inverter = append(inverter, sunspecfixture.InverterWords(t, reg, c.inverterModel, nil)...)
			inverter = append(inverter, 0xffff, 0)

			meterCommon := sunspecfixture.CommonWords(t, reg, "Synthetic", "Delta meter", "")
			image := append([]uint16{0x5375, 0x6e53}, meterCommon...)
			if c.position == 3 {
				image = append(image, 0x7ffe, 1, 0) // An opaque occurrence before the meter.
			}
			body := make([]uint16, int(c.length)+2)
			body[0], body[1] = c.meterModel, c.length
			for offset, word := range c.words {
				body[offset] = word
			}
			image = append(image, body...)
			image = append(image, 0xffff, 0)
			listener, served := managedMeterReadResponder(t, []meterReadWalk{{1, inverter}, {207, image}})
			config := sunSpecTestConfig(mixedReplayTransport(t, listener))
			config.Options = meterUnitOptions(fmt.Sprintf(`{"unit":207,"position":%d,"role":"feeder"}`, c.position),
				`"pacing":{"cycle":3600000000000,"backoff_floor":1000000000,"backoff_ceiling":30000000000},`)
			instance, session := startSunSpecTestInstance(t, ctx, config)
			assertManagedDeltaVoltages(t, session, fmt.Sprintf("unit-207.position-%d", c.position), c.want)
			if len(session.routes)+len(session.executors) != 0 || len(session.methods) != 2 ||
				session.methods["read-registers"] == nil || session.methods["read-profile-observation"] == nil {
				t.Fatal("read-only delta replay registered controls")
			}
			if report := instance.Stop(ctx); !report.Confirmed || report.Err != nil {
				t.Fatalf("stop: %+v", report)
			}
			requireManagedMeterReads(t, ctx, served)
			t.Log("two complete FC03 walks on units 1 and 207, three line-pair candidates, zero neutral candidates or members, zero controls")
		})
	}
}

func assertManagedDeltaVoltages(t *testing.T, session *recordingTCPTestSession, slot string, want [3]semreg.Decimal) {
	t.Helper()
	meterBatches := []semreg.PublicationBatch{managedMeterBatch(t, session.batches, slot)}
	linePairs := meterUnitFacts(meterBatches, "infrastructure.ac.voltage_line_line")
	neutral := meterUnitFacts(meterBatches, "infrastructure.ac.voltage")
	if len(linePairs) != 3 || len(neutral) != 0 {
		t.Fatalf("external meter published %d line-pair and %d neutral candidates", len(linePairs), len(neutral))
	}
	seen := make(map[semreg.ResourceID]bool, len(linePairs))
	for index, pair := range []string{"ab", "bc", "ca"} {
		resource := semreg.ResourceID("resource:resource.line_pair:line_" + pair)
		for _, candidate := range linePairs {
			dims := candidate.Key.Dimensions
			if len(dims) != 1 || dims[0].ID != "infrastructure.dimension.line_pair" ||
				dims[0].Value.Text == nil || *dims[0].Value.Text != string(resource) {
				continue
			}
			if seen[resource] || candidate.Value == nil || candidate.Value.Quantity == nil ||
				candidate.Value.Quantity.Unit != "unit.volt" || candidate.Value.Quantity.Number != want[index] ||
				candidate.Quality.Freshness != semreg.FreshnessFresh || candidate.Quality.Qualification != semreg.QualificationQualified {
				t.Fatalf("delta pair %s value = %+v, quality = %+v, want qualified fresh %v V", pair, candidate.Value, candidate.Quality, want[index])
			}
			seen[resource] = true
		}
		readManagedMeterNative(t, session, slot, "meter.ac.voltage.line_line."+pair, "V", string(want[index].Coefficient), want[index].Exponent10)
	}
	if len(seen) != 3 {
		t.Fatalf("missing distinct line-pair resource: %+v", linePairs)
	}
	for _, point := range []string{"average", "phase_a", "phase_b", "phase_c"} {
		if session.members[slot+":meter.ac.voltage.line_neutral."+point] != nil {
			t.Fatalf("unavailable line-neutral %s registered a native reader", point)
		}
	}
}
