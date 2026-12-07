package fronius

import "slices"

import modbusreg "github.com/Project-Helianthus/helianthus-modbusreg"

import "github.com/Project-Helianthus/helianthus-modbusreg/sunspec"

// SunSpecFroniusReason describes the first failed check or a match.
type SunSpecFroniusReason string

// These reasons identify the outcome of a Fronius SunSpec evaluation.
const (
	SunSpecFroniusReasonCapabilityNotAdmitted  SunSpecFroniusReason = "CAPABILITY_NOT_ADMITTED"
	SunSpecFroniusReasonCommonIdentityMismatch SunSpecFroniusReason = "COMMON_IDENTITY_MISMATCH"
	SunSpecFroniusReasonChainMismatch          SunSpecFroniusReason = "CHAIN_MISMATCH"
	SunSpecFroniusReasonAmbiguousSource        SunSpecFroniusReason = "AMBIGUOUS_SOURCE"
	SunSpecFroniusReasonMatched                SunSpecFroniusReason = "MATCHED"
)

// SunSpecFroniusDecision holds the capability and the matched wire evidence.
type SunSpecFroniusDecision struct {
	matched    bool
	reason     SunSpecFroniusReason
	capability sunspec.CapabilityDecision
	chain      []sunspec.WireKey
	views      []modbusreg.LogicalViewSnapshot
}

// Matched reports whether every check held.
func (d SunSpecFroniusDecision) Matched() bool { return d.matched }

// Reason returns the first failed check, or the matched reason.
func (d SunSpecFroniusDecision) Reason() SunSpecFroniusReason { return d.reason }

// Capability returns a copy of the three-phase monitoring decision the
// evaluation was based on.
func (d SunSpecFroniusDecision) Capability() sunspec.CapabilityDecision {
	return d.capability.Clone()
}

// Chain returns a copy of the matched wire chain, end marker included; it is
// empty unless matched.
func (d SunSpecFroniusDecision) Chain() []sunspec.WireKey {
	return append([]sunspec.WireKey(nil), d.chain...)
}

// SourceViews returns copies of the snapshot's source views; it is empty
// unless matched.
func (d SunSpecFroniusDecision) SourceViews() []modbusreg.LogicalViewSnapshot {
	return sunspec.CloneSourceViews(d.views)
}

var froniusChainWithoutModel123 = []sunspec.WireKey{
	{ModelID: 1, ModelLength: 65},
	{ModelID: 113, ModelLength: 60},
	{ModelID: 120, ModelLength: 26},
	{ModelID: 121, ModelLength: 30},
	{ModelID: 122, ModelLength: 44},
	{ModelID: 160, ModelLength: 88},
	{ModelID: 124, ModelLength: 24},
	{ModelID: sunspec.EndModelID, ModelLength: 0},
}

var froniusChainWithModel123 = []sunspec.WireKey{
	{ModelID: 1, ModelLength: 65},
	{ModelID: 113, ModelLength: 60},
	{ModelID: 120, ModelLength: 26},
	{ModelID: 121, ModelLength: 30},
	{ModelID: 122, ModelLength: 44},
	{ModelID: 123, ModelLength: 24},
	{ModelID: 160, ModelLength: 88},
	{ModelID: 124, ModelLength: 24},
	{ModelID: sunspec.EndModelID, ModelLength: 0},
}

// EvaluateSunSpec checks the Fronius Common identity and supported wire chains.
func EvaluateSunSpec(registry sunspec.DecoderRegistry, snapshot sunspec.ChainSnapshot) SunSpecFroniusDecision {
	capability := registry.EvaluateThreePhaseMonitoring(snapshot)
	rejected := func(reason SunSpecFroniusReason) SunSpecFroniusDecision {
		return SunSpecFroniusDecision{reason: reason, capability: capability}
	}
	if capability.Reason() == sunspec.CapabilityReasonAmbiguousSource {
		return rejected(SunSpecFroniusReasonAmbiguousSource)
	}
	if !capability.Admitted() {
		return rejected(SunSpecFroniusReasonCapabilityNotAdmitted)
	}
	occurrences := snapshot.Occurrences()
	if len(occurrences) == 0 {
		return rejected(SunSpecFroniusReasonChainMismatch)
	}
	common, err := registry.DecodeOccurrence(occurrences[0])
	if err != nil {
		return rejected(SunSpecFroniusReasonCommonIdentityMismatch)
	}
	manufacturer, manufacturerOK := common.TextFact("device.manufacturer")
	model, modelOK := common.TextFact("device.model")
	if !manufacturerOK || !modelOK || manufacturer != "Fronius" || model != "Symo GEN24 10.0" {
		return rejected(SunSpecFroniusReasonCommonIdentityMismatch)
	}
	chain, valid := snapshot.WireChain()
	if !valid || (!slices.Equal(chain, froniusChainWithoutModel123) && !slices.Equal(chain, froniusChainWithModel123)) {
		return rejected(SunSpecFroniusReasonChainMismatch)
	}
	return SunSpecFroniusDecision{
		matched:    true,
		reason:     SunSpecFroniusReasonMatched,
		capability: capability,
		chain:      chain,
		views:      snapshot.SourceViews(),
	}
}
