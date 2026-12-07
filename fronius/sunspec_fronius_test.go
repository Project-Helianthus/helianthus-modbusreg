package fronius

import (
	"testing"

	"github.com/Project-Helianthus/helianthus-modbusreg/internal/sunspecfixture"
	"github.com/Project-Helianthus/helianthus-modbusreg/sunspec"
)

func TestFroniusSunSpecRetainsMatchedChainAndViews(t *testing.T) {
	registry := sunspecfixture.Registry(t)
	snapshot := froniusSnapshotWithoutModel123(t, registry, "Fronius", "Symo GEN24 10.0", "1.41.11-1")
	decision := EvaluateSunSpec(registry, snapshot)
	if !decision.Matched() || decision.Reason() != SunSpecFroniusReasonMatched {
		t.Fatalf("matched=%t reason=%q", decision.Matched(), decision.Reason())
	}
	if !decision.Capability().Admitted() || len(decision.Chain()) != 8 || len(decision.SourceViews()) != len(snapshot.SourceViews()) {
		t.Fatalf("capability=%t chain=%v views=%d", decision.Capability().Admitted(), decision.Chain(), len(decision.SourceViews()))
	}
	chain := decision.Chain()
	chain[0] = sunspec.WireKey{}
	if decision.Chain()[0] != (sunspec.WireKey{ModelID: 1, ModelLength: 65}) {
		t.Fatal("wire chain mutated through accessor")
	}
}

func TestFroniusSunSpecAcceptsCompletedPublicChainSnapshot(t *testing.T) {
	registry := sunspecfixture.Registry(t)
	fixture := froniusSnapshotWithoutModel123(t, registry, "Fronius", "Symo GEN24 10.0", "1.41.11-1")
	snapshot := sunspecfixture.Snapshot(t, registry, fixture.Occurrences()...)
	decision := EvaluateSunSpec(registry, snapshot)
	if !decision.Matched() || !decision.Capability().Admitted() {
		t.Fatalf("matched=%t reason=%q capability_reason=%q", decision.Matched(), decision.Reason(), decision.Capability().Reason())
	}
	if len(snapshot.SourceViews()) <= len(snapshot.Occurrences()) {
		t.Fatalf("production snapshot did not retain split signature/header/payload/terminal views: views=%d occurrences=%d", len(snapshot.SourceViews()), len(snapshot.Occurrences()))
	}
}

func TestCapabilityAndFroniusEvaluatorRejectInvalidCommonAndAdmittedGeometry(t *testing.T) {
	registry := sunspecfixture.Registry(t)
	valid := froniusSnapshotWithoutModel123(t, registry, "Fronius", "Symo GEN24 10.0", "1.41.11-1")
	invalidCommon := valid.Occurrences()
	invalidCommon[0] = sunspecfixture.CommonOccurrence(t, registry, "", "Symo GEN24 10.0", "1.41.11-1", 1)
	invalidGeometry := valid.Occurrences()
	invalidGeometry[5] = sunspecfixture.Occurrence(t, registry, sunspecfixture.ModelWords(t, registry, 160, 88, map[string][]uint16{"N": {3}}), 6)

	for name, occurrences := range map[string][]sunspec.Occurrence{
		"invalid mandatory Common":   invalidCommon,
		"invalid Model 160 geometry": invalidGeometry,
	} {
		t.Run(name, func(t *testing.T) {
			snapshot := sunspecfixture.Snapshot(t, registry, occurrences...)
			capability := registry.EvaluateThreePhaseMonitoring(snapshot)
			if capability.Admitted() || capability.Reason() != sunspec.CapabilityReasonInvalidChain {
				t.Fatalf("capability admitted=%t reason=%q", capability.Admitted(), capability.Reason())
			}
			decision := EvaluateSunSpec(registry, snapshot)
			if decision.Matched() || decision.Reason() != SunSpecFroniusReasonCapabilityNotAdmitted {
				t.Fatalf("evaluator matched=%t reason=%q", decision.Matched(), decision.Reason())
			}
		})
	}
}

func TestCapabilityAndFroniusEvaluatorRejectRetainedUnadmittedModel160Geometry(t *testing.T) {
	registry := sunspecfixture.Registry(t)
	fixture := froniusSnapshotWithoutModel123(t, registry, "Fronius", "Symo GEN24 10.0", "1.41.11-1")
	occurrences := fixture.Occurrences()
	occurrences[5] = sunspecfixture.Occurrence(t, registry, sunspecfixture.ModelWords(t, registry, 160, 88, map[string][]uint16{"N": {3}}), 6)
	keys := registry.DecoderKeys()
	withoutExactMPPT := keys[:0]
	for _, key := range keys {
		if key.ModelID != 160 || key.ModelLength != 88 {
			withoutExactMPPT = append(withoutExactMPPT, key)
		}
	}
	snapshot := sunspecfixture.SnapshotWithKeys(t, withoutExactMPPT, occurrences...)
	if model160 := snapshot.ByModelID(160); len(model160) != 1 || model160[0].Disposition != sunspec.ChainDispositionUnsupportedLength {
		t.Fatalf("retained Model 160=%#v", model160)
	}
	capability := registry.EvaluateThreePhaseMonitoring(snapshot)
	if capability.Admitted() || capability.Reason() != sunspec.CapabilityReasonInvalidChain {
		t.Fatalf("capability admitted=%t reason=%q", capability.Admitted(), capability.Reason())
	}
	decision := EvaluateSunSpec(registry, snapshot)
	if decision.Matched() || decision.Reason() != SunSpecFroniusReasonCapabilityNotAdmitted {
		t.Fatalf("evaluator matched=%t reason=%q", decision.Matched(), decision.Reason())
	}
}

func TestFroniusSunSpecReasonsAreClosedAndFailClosed(t *testing.T) {
	registry := sunspecfixture.Registry(t)
	valid := froniusSnapshotWithoutModel123(t, registry, "Fronius", "Symo GEN24 10.0", "1.41.11-1")
	wrongManufacturer := froniusSnapshotWithoutModel123(t, registry, "fronius", "Symo GEN24 10.0", "1.41.11-1")
	wrongModel := froniusSnapshotWithoutModel123(t, registry, "Fronius", "Synthetic", "1.41.11-1")
	chainOccurrences := valid.Occurrences()
	chainOccurrences[2], chainOccurrences[3] = chainOccurrences[3], chainOccurrences[2]
	for index := range chainOccurrences {
		chainOccurrences[index].Ordinal = uint32(index + 1)
	}
	chain := sunspecfixture.Snapshot(t, registry, chainOccurrences...)
	invalidCapabilityOccurrences := valid.Occurrences()
	invalidCapabilityOccurrences[1] = sunspecfixture.InverterOccurrence(t, registry, 113, map[string][]uint16{"St": {99}}, 2)
	invalidCapability := sunspecfixture.Snapshot(t, registry, invalidCapabilityOccurrences...)
	ambiguousOccurrences := valid.Occurrences()
	ambiguousOccurrences = append(ambiguousOccurrences[:2], append([]sunspec.Occurrence{sunspecfixture.InverterOccurrence(t, registry, 103, nil, 3)}, ambiguousOccurrences[2:]...)...)
	for index := range ambiguousOccurrences {
		ambiguousOccurrences[index].Ordinal = uint32(index + 1)
	}
	ambiguous := sunspecfixture.Snapshot(t, registry, ambiguousOccurrences...)

	tests := map[string]struct {
		snapshot sunspec.ChainSnapshot
		reason   SunSpecFroniusReason
	}{
		"manufacturer": {wrongManufacturer, SunSpecFroniusReasonCommonIdentityMismatch},
		"model":        {wrongModel, SunSpecFroniusReasonCommonIdentityMismatch},
		"chain":        {chain, SunSpecFroniusReasonChainMismatch},
		"capability":   {invalidCapability, SunSpecFroniusReasonCapabilityNotAdmitted},
		"ambiguous":    {ambiguous, SunSpecFroniusReasonAmbiguousSource},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			decision := EvaluateSunSpec(registry, tc.snapshot)
			if decision.Matched() || decision.Reason() != tc.reason {
				t.Fatalf("matched=%t reason=%q want=%q", decision.Matched(), decision.Reason(), tc.reason)
			}
		})
	}
}

func TestFroniusSunSpecMapsMalformedSnapshotToCapabilityFailure(t *testing.T) {
	registry := sunspecfixture.Registry(t)
	valid := froniusSnapshotWithoutModel123(t, registry, "Fronius", "Symo GEN24 10.0", "1.41.11-1")
	missingTerminal := sunspecfixture.WithRaw(t, valid, func(raw []uint16) []uint16 { return raw[:len(raw)-2] })
	trailing := sunspecfixture.WithRaw(t, valid, func(raw []uint16) []uint16 { return append(raw, 0) })

	for name, snapshot := range map[string]sunspec.ChainSnapshot{
		"missing terminal": missingTerminal,
		"trailing words":   trailing,
	} {
		t.Run(name, func(t *testing.T) {
			decision := EvaluateSunSpec(registry, snapshot)
			if decision.Matched() || decision.Reason() != SunSpecFroniusReasonCapabilityNotAdmitted {
				t.Fatalf("matched=%t reason=%q", decision.Matched(), decision.Reason())
			}
		})
	}
}

func froniusSnapshotWithoutModel123(t *testing.T, registry sunspec.DecoderRegistry, manufacturer, model, firmware string) sunspec.ChainSnapshot {
	t.Helper()
	blocks := [][]uint16{
		sunspecfixture.CommonWords(t, registry, manufacturer, model, firmware),
		sunspecfixture.InverterWords(t, registry, 113, nil),
		sunspecfixture.ModelWords(t, registry, 120, 26, nil),
		sunspecfixture.ModelWords(t, registry, 121, 30, nil),
		sunspecfixture.ModelWords(t, registry, 122, 44, nil),
		sunspecfixture.ModelWords(t, registry, 160, 88, map[string][]uint16{"N": {4}}),
		sunspecfixture.ModelWords(t, registry, 124, 24, nil),
	}
	return sunspecfixture.WalkWords(t, sunspec.ChainPlanSpec{DecoderKeys: registry.DecoderKeys()}, nil, blocks...)
}

func froniusSnapshotWithModel123(t *testing.T, registry sunspec.DecoderRegistry, manufacturer, model, firmware string) sunspec.ChainSnapshot {
	t.Helper()
	// This synthetic replay represents only the inverter points on the card.
	// Absent optional float points must not use the fixture builder's zero fill.
	unsupported := map[string][]uint16{
		"StVnd": {0xffff}, "EvtVnd1": {0xffff, 0xffff}, "EvtVnd2": {0xffff, 0xffff},
		"EvtVnd3": {0xffff, 0xffff}, "EvtVnd4": {0xffff, 0xffff},
	}
	for _, point := range []string{"PF", "DCA", "DCV", "DCW", "TmpSnk", "TmpTrns", "TmpOt"} {
		unsupported[point] = []uint16{0x7fc0, 0}
	}
	blocks := [][]uint16{
		sunspecfixture.CommonWords(t, registry, manufacturer, model, firmware),
		sunspecfixture.InverterWords(t, registry, 113, unsupported),
		sunspecfixture.ModelWords(t, registry, 120, 26, nil),
		sunspecfixture.ModelWords(t, registry, 121, 30, nil),
		sunspecfixture.ModelWords(t, registry, 122, 44, nil),
		sunspecfixture.ModelWords(t, registry, 123, 24, sunspecfixture.Model123Values()),
		sunspecfixture.ModelWords(t, registry, 160, 88, map[string][]uint16{"N": {4}}),
		sunspecfixture.ModelWords(t, registry, 124, 24, nil),
	}
	return sunspecfixture.WalkWords(t, sunspec.ChainPlanSpec{DecoderKeys: registry.DecoderKeys()}, nil, blocks...)
}

func TestFroniusSunSpecAcceptsBothChainsAcrossFirmwareStrings(t *testing.T) {
	registry := sunspecfixture.Registry(t)
	for _, firmware := range []string{"", "synthetic-next", "custom build"} {
		for _, snapshot := range []sunspec.ChainSnapshot{
			froniusSnapshotWithoutModel123(t, registry, "Fronius", "Symo GEN24 10.0", firmware),
			froniusSnapshotWithModel123(t, registry, "Fronius", "Symo GEN24 10.0", firmware),
		} {
			if decision := EvaluateSunSpec(registry, snapshot); !decision.Matched() {
				t.Fatalf("firmware %q: %s", firmware, decision.Reason())
			}
		}
	}
}
