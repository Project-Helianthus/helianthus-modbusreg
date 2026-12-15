package fronius_test

import (
	"fmt"
	"slices"
	"testing"

	modbusreg "github.com/Project-Helianthus/helianthus-modbusreg"
	"github.com/Project-Helianthus/helianthus-modbusreg/fronius"
	"github.com/Project-Helianthus/helianthus-modbusreg/internal/sunspecfixture"
	"github.com/Project-Helianthus/helianthus-modbusreg/sunspec"
)

func TestFroniusDiscoversClassicDatamanagerLayout(t *testing.T) {
	reg := sunspecfixture.Registry(t)
	inverter := sunspecfixture.InverterWords(t, reg, 103, map[string][]uint16{
		"W": {125}, "W_SF": {1}, "TmpCab": {0x8000}, "Tmp_SF": {0x8000},
	})
	mppt := sunspecfixture.ModelWords(t, reg, 160, 48, map[string][]uint16{"N": {2}})
	snapshot := sunspecfixture.WalkWords(t, sunspec.ChainPlanSpec{DecoderKeys: reg.DecoderKeys()}, nil,
		sunspecfixture.CommonWords(t, reg, "Fronius", "Symo", "synthetic-next"),
		inverter, []uint16{65000, 2, 0x1234, 0x5678}, mppt)
	decision := fronius.EvaluateSunSpec(reg, snapshot)
	if !decision.Matched() {
		t.Fatalf("classic Datamanager rejected: reason=%s capability=%s", decision.Reason(), decision.Capability().Reason())
	}
	want := []sunspec.WireKey{{ModelID: 1, ModelLength: 65}, {ModelID: 103, ModelLength: 50},
		{ModelID: 65000, ModelLength: 2}, {ModelID: 160, ModelLength: 48}, {ModelID: sunspec.EndModelID}}
	if !slices.Equal(decision.Chain(), want) || len(decision.SourceViews()) != len(snapshot.SourceViews()) {
		t.Fatalf("chain=%v views=%d", decision.Chain(), len(decision.SourceViews()))
	}
	if unknown := snapshot.ByModelID(65000); len(unknown) != 1 || !slices.Equal(unknown[0].Words(), []uint16{65000, 2, 0x1234, 0x5678}) {
		t.Fatal("unknown block lost raw words")
	}
	requireLayoutPower(t, decision.Capability(), "1250", 103, 2)
	if slices.ContainsFunc(decision.Capability().Facts(), func(f sunspec.CapabilityFact) bool {
		return f.FieldID() == "inverter.temperature.cabinet"
	}) {
		t.Fatal("unimplemented cabinet temperature was admitted")
	}
	observation, err := fronius.NewSunSpecQualificationObservation(reg, snapshot)
	if err != nil {
		t.Fatal(err)
	}
	replay, err := observation.Replay()
	if err != nil || !slices.Equal(observation.Chain(), want) || !slices.Equal(replay.RawWords(), snapshot.RawWords()) {
		t.Fatalf("qualification lost classic layout evidence: %v", err)
	}
}

func TestFroniusDiscoversFloatLayoutsAndOptionalBlocks(t *testing.T) {
	reg := sunspecfixture.Registry(t)
	for _, tt := range []struct {
		name        string
		moduleCount uint16
		storage     bool
	}{
		{"Symo", 0, false},
		{"GEN24", 2, false},
		{"Tauro Eco", 1, false},
		{"Tauro", 3, false},
		{"Verto", 4, false},
		{"Verto storage", 5, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			blocks := [][]uint16{
				sunspecfixture.CommonWords(t, reg, "Fronius", tt.name, ""),
				sunspecfixture.ModelWords(t, reg, 121, 30, nil),
				sunspecfixture.ModelWords(t, reg, 120, 26, nil),
				sunspecfixture.InverterWords(t, reg, 113, map[string][]uint16{"W": sunspecfixture.Float32Words(2200.5)}),
			}
			if tt.moduleCount != 0 {
				blocks = append(blocks, sunspecfixture.ModelWords(t, reg, 160, 8+20*tt.moduleCount, map[string][]uint16{"N": {tt.moduleCount}}))
			}
			if tt.storage {
				blocks = append(blocks, sunspecfixture.ModelWords(t, reg, 124, 24, nil))
			}
			snapshot := layoutSnapshot(t, reg, blocks...)
			evaluation := fronius.EvaluateSunSpec(reg, snapshot)
			if !evaluation.Matched() {
				t.Fatalf("refused layout: %s (%s)", evaluation.Reason(), evaluation.Capability().Reason())
			}
			requireLayoutPower(t, evaluation.Capability(), "2200.5", 113, 4)
			decisions, err := fronius.EvaluateSunSpecCapabilities(snapshot)
			if err != nil {
				t.Fatal(err)
			}
			var count int
			for _, decision := range decisions {
				if decision.ProfileID() == sunspec.MPPTMonitoringCapabilityID {
					count += len(decision.RepeatedEntries())
				}
			}
			if count != int(tt.moduleCount) {
				t.Fatalf("MPPT repetitions = %d, want %d", count, tt.moduleCount)
			}
		})
	}
}

func TestFroniusDiscoversSinglePhaseWithoutNumericModelIdentity(t *testing.T) {
	reg := sunspecfixture.Registry(t)
	snapshot := layoutSnapshot(t, reg, sunspecfixture.CommonWords(t, reg, "Fronius", "Primo", ""),
		sunspecfixture.InverterWords(t, reg, 101, map[string][]uint16{"W": {500}}))
	result := fronius.EvaluateSunSpec(reg, snapshot)
	if !result.Matched() || result.Capability().Topology() != sunspec.TopologySinglePhase {
		t.Fatalf("matched=%t topology=%s", result.Matched(), result.Capability().Topology())
	}
	requireLayoutPower(t, result.Capability(), "500", 101, 2)
}

func TestFroniusLayoutRefusesAmbiguousOwnershipAndMissingPower(t *testing.T) {
	reg := sunspecfixture.Registry(t)
	common := sunspecfixture.CommonWords(t, reg, "Fronius", "GEN24", "synthetic-next")
	valid := sunspecfixture.InverterWords(t, reg, 113, nil)
	wrongPower := sunspecfixture.InverterWords(t, reg, 113, map[string][]uint16{"W": {0x7fc0, 0}})
	for _, tt := range []struct {
		name   string
		blocks [][]uint16
		reason sunspec.CapabilityReason
	}{
		{"missing required power", [][]uint16{common, wrongPower}, sunspec.CapabilityReasonInvalidRequiredFact},
		{"multiple inverter sources", [][]uint16{common, valid, sunspecfixture.InverterWords(t, reg, 101, nil)}, sunspec.CapabilityReasonAmbiguousSource},
		{"malformed repetition", [][]uint16{common, valid, {160, 8, 0, 0, 0, 0, 0, 0, 1, 0}}, sunspec.CapabilityReasonInvalidChain},
	} {
		t.Run(tt.name, func(t *testing.T) {
			snapshot := layoutSnapshot(t, reg, tt.blocks...)
			got := fronius.EvaluateSunSpec(reg, snapshot)
			if got.Matched() || got.Capability().Reason() != tt.reason {
				t.Fatalf("matched=%t capability=%s, want %s", got.Matched(), got.Capability().Reason(), tt.reason)
			}
		})
	}
}

func TestFroniusLayoutRefusesMixedModbusUnits(t *testing.T) {
	reg := sunspecfixture.Registry(t)
	snapshot := layoutSnapshot(t, reg, sunspecfixture.CommonWords(t, reg, "Fronius", "GEN24", "synthetic-next"),
		sunspecfixture.InverterWords(t, reg, 113, nil))
	views := snapshot.SourceViews()
	record := views[3].Record()
	record.UnitID++
	var err error
	views[3], err = modbusreg.NewLogicalViewSnapshot(record)
	if err != nil {
		t.Fatal(err)
	}
	mixed, err := sunspec.NewChainSnapshot(snapshot.RawWords(), snapshot.Occurrences(), views)
	if err != nil {
		t.Fatal(err)
	}
	if result := fronius.EvaluateSunSpec(reg, mixed); result.Matched() || result.Reason() != fronius.SunSpecFroniusReasonChainMismatch {
		t.Fatalf("mixed units matched=%t reason=%s", result.Matched(), result.Reason())
	}
}

func TestFroniusMPPTIdentityUsesReportedModuleIDAndLabel(t *testing.T) {
	reg := sunspecfixture.Registry(t)
	mppt := sunspecfixture.ModelWords(t, reg, 160, 108, map[string][]uint16{"N": {5}})
	for i, entry := range []struct {
		id    uint16
		label string
	}{
		{3, "MPPT 3"}, {1, "MPPT 1"}, {4, "StCha 4"}, {5, "StDisCha 5"}, {7, "MPPT 6"},
	} {
		offset := 10 + i*20
		mppt[offset] = entry.id
		copy(mppt[offset+1:], sunspecfixture.StringWords(entry.label, 8))
		mppt[offset+11] = uint16(100 + i)
	}
	snapshot := layoutSnapshot(t, reg, sunspecfixture.CommonWords(t, reg, "Fronius", "Verto", ""),
		sunspecfixture.InverterWords(t, reg, 113, nil), mppt, sunspecfixture.ModelWords(t, reg, 124, 24, nil))
	decisions, err := fronius.EvaluateSunSpecCapabilities(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	for _, decision := range decisions {
		if decision.ProfileID() != sunspec.MPPTMonitoringCapabilityID {
			continue
		}
		entries := decision.RepeatedEntries()
		if len(entries) != 5 {
			t.Fatalf("entries=%d", len(entries))
		}
		for i, entry := range entries {
			id, role, reported := fronius.SunSpecMPPTIdentity(entry)
			if id != []string{"3", "1", "4", "5", "7"}[i] || role != []string{"pv", "pv", "storage", "storage", "unknown"}[i] ||
				entry.Index != uint16(i+1) || !reported {
				t.Fatalf("entry %d: index=%d id=%s role=%s", i, entry.Index, id, role)
			}
			requireLayoutFact(t, entry.Facts, "mppt.module.dc_power", fmt.Sprint(100+i), "W")
		}
		return
	}
	t.Fatal("missing Model 160 decision")
}

func layoutSnapshot(t *testing.T, reg sunspec.DecoderRegistry, blocks ...[]uint16) sunspec.ChainSnapshot {
	t.Helper()
	return sunspecfixture.WalkWords(t, sunspec.ChainPlanSpec{DecoderKeys: reg.DecoderKeys()}, nil, blocks...)
}

func requireLayoutPower(t *testing.T, decision sunspec.CapabilityDecision, value string, model uint16, ordinal uint32) {
	t.Helper()
	if source, ok := decision.SourceOccurrence(); !ok || source.ModelID() != model || source.Ordinal != ordinal || len(source.SourceSpans()) == 0 {
		t.Fatalf("wrong power source: %+v", source)
	}
	requireLayoutFact(t, decision.Facts(), "inverter.ac.power.active", value, "W")
}

func requireLayoutFact(t *testing.T, facts []sunspec.CapabilityFact, field, value, unit string) {
	t.Helper()
	for _, fact := range facts {
		if fact.FieldID() == field {
			if n, ok := fact.Value().Number(); !ok || n != value || fact.Unit() != unit {
				t.Fatalf("%s = %s %s, want %s %s", field, n, fact.Unit(), value, unit)
			}
			return
		}
	}
	t.Fatalf("missing field %s", field)
}
