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

func TestManagedSunSpecSinglePhaseMeterAllowsUnavailableVoltage(t *testing.T) {
	for _, c := range []struct {
		name          string
		missingAphAOn byte
	}{
		{name: "both qualified with unavailable voltage and B C current"},
		{name: "201 rejects missing A current", missingAphAOn: 207},
		{name: "211 rejects missing A current", missingAphAOn: 208},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			reg := sunspecfixture.Registry(t)
			walks := []meterReadWalk{{1, sunSpecRTUImage(t, 103, 1400, false)}}
			meters := singlePhaseMeterFixtures()
			for _, meter := range meters {
				for _, name := range []string{"AphB", "AphC", "PhV", "PhVphA", "PhVphB", "PhVphC", "PPV", "PPVphAB", "PPVphBC", "PPVphCA"} {
					meter.words[name] = meter.unavailable
				}
				if meter.unit == c.missingAphAOn {
					meter.words["AphA"] = meter.unavailable
				}
				common := sunspecfixture.CommonWords(t, reg, "Synthetic instrumentation", fmt.Sprintf("Single phase fixture %d", meter.model), "")
				model := sunspecfixture.ModelWords(t, reg, meter.model, meter.length, meter.words)
				image := append([]uint16{0x5375, 0x6e53}, common...)
				image = append(image, model...)
				walks = append(walks, meterReadWalk{meter.unit, append(image, 0xffff, 0)})
			}
			listener, served := managedMeterReadResponder(t, walks)
			config := sunSpecTestConfig(mixedReplayTransport(t, listener))
			config.Options = meterUnitOptions(`{"unit":207,"position":2,"role":"feeder"},{"unit":208,"position":2,"role":"feeder"}`,
				`"pacing":{"cycle":3600000000000,"backoff_floor":1000000000,"backoff_ceiling":30000000000},`)
			instance, session := startSunSpecTestInstance(t, ctx, config)
			defer instance.Stop(ctx)
			for _, meter := range meters {
				assertManagedSinglePhaseMeter(t, session, meter, meter.unit == c.missingAphAOn)
			}
			if len(session.routes)+len(session.executors) != 0 || len(session.methods) != 2 ||
				session.methods["read-registers"] == nil || session.methods["read-profile-observation"] == nil {
				t.Fatal("read-only single-phase replay registered controls")
			}
			if report := instance.Stop(ctx); !report.Confirmed || report.Err != nil {
				t.Fatalf("stop: %+v", report)
			}
			requireManagedMeterReads(t, ctx, served)
			t.Log("three complete FC03 walks on units 1, 207 and 208, zero controls")
		})
	}
}

type singlePhaseMeterFixture struct {
	unit        byte
	model       uint16
	length      uint16
	words       map[string][]uint16
	unavailable []uint16
	total       semreg.Decimal
	phaseA      semreg.Decimal
}

func singlePhaseMeterFixtures() []singlePhaseMeterFixture {
	return []singlePhaseMeterFixture{
		{
			unit: 207, model: 201, length: 105, unavailable: []uint16{0x8000},
			total:  semreg.Decimal{Coefficient: "124", Exponent10: -1},
			phaseA: semreg.Decimal{Coefficient: "1217", Exponent10: -2},
			words: map[string][]uint16{
				"A": {1240}, "AphA": {1217}, "A_SF": {0xfffe}, "V_SF": {0xffff},
				"Hz": {6000}, "Hz_SF": {0xfffe}, "W": {1400}, "TotWhExp": {0, 20}, "TotWhImp": {0, 100},
			},
		},
		{
			unit: 208, model: 211, length: 124, unavailable: []uint16{0x7fc0, 0},
			total:  semreg.Decimal{Coefficient: "1375", Exponent10: -2},
			phaseA: semreg.Decimal{Coefficient: "135", Exponent10: -1},
			words: map[string][]uint16{
				"A": sunspecfixture.Float32Words(13.75), "AphA": sunspecfixture.Float32Words(13.5),
				"Hz": sunspecfixture.Float32Words(60), "W": sunspecfixture.Float32Words(1600),
				"TotWhExp": sunspecfixture.Float32Words(25), "TotWhImp": sunspecfixture.Float32Words(150),
			},
		},
	}
}

func assertManagedSinglePhaseMeter(t *testing.T, session *recordingTCPTestSession, meter singlePhaseMeterFixture, unqualified bool) {
	t.Helper()
	slot := fmt.Sprintf("unit-%d.position-2", meter.unit)
	prefix := slot + ":"
	var batches []semreg.PublicationBatch
	for _, batch := range session.batches {
		if slices.ContainsFunc(batch.ResourceUpserts, func(r semreg.Resource) bool {
			return r.ResourceID == semreg.ResourceID("resource:resource.meter:"+slot)
		}) {
			batches = append(batches, batch)
		}
	}
	for member := range session.members {
		if !strings.HasPrefix(member, prefix) {
			continue
		}
		field := strings.TrimPrefix(member, prefix)
		if unqualified || strings.HasPrefix(field, "meter.ac.voltage.") ||
			field == "meter.ac.current.phase_b" || field == "meter.ac.current.phase_c" {
			t.Fatalf("unavailable meter field registered: %s", member)
		}
	}
	if unqualified {
		if len(batches) != 0 {
			t.Fatalf("unqualified meter on unit %d published %d batches", meter.unit, len(batches))
		}
		return
	}
	if len(batches) != 1 {
		t.Fatalf("qualified meter on unit %d published %d batches, want 1", meter.unit, len(batches))
	}
	if len(meterUnitFacts(batches, "infrastructure.ac.voltage")) != 0 ||
		len(meterUnitFacts(batches, "infrastructure.ac.voltage_line_line")) != 0 {
		t.Fatalf("unit %d published a voltage candidate from unavailable points", meter.unit)
	}
	current := meterUnitFacts(batches, "infrastructure.ac.current")
	if len(current) != 1 {
		t.Fatalf("unit %d has %d current candidates, want 1", meter.unit, len(current))
	}
	fact := current[0]
	dims := fact.Key.Dimensions
	if len(dims) != 1 || dims[0].ID != "infrastructure.dimension.phase" ||
		dims[0].Value.Text == nil || *dims[0].Value.Text != "resource:resource.phase:phase_a" {
		t.Fatalf("unit %d did not attach phase-A current to its phase-A resource", meter.unit)
	}
	if fact.Value == nil || fact.Value.Quantity == nil || fact.Value.Quantity.Unit != "unit.ampere" ||
		fact.Value.Quantity.Number != meter.phaseA || fact.Quality.Qualification != semreg.QualificationQualified {
		t.Fatalf("unit %d phase-A current = %+v, quality = %+v, want qualified %v A", meter.unit, fact.Value, fact.Quality, meter.phaseA)
	}
	readManagedMeterNative(t, session, slot, "meter.ac.current.total", "A", string(meter.total.Coefficient), meter.total.Exponent10)
	readManagedMeterNative(t, session, slot, "meter.ac.current.phase_a", "A", string(meter.phaseA.Coefficient), meter.phaseA.Exponent10)
}
