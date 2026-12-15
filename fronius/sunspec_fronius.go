package fronius

import (
	"strings"

	modbusreg "github.com/Project-Helianthus/helianthus-modbusreg"
	"github.com/Project-Helianthus/helianthus-modbusreg/sunspec"
)

const sunSpecManufacturer = "Fronius"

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

// SunSpecMPPTIdentity returns the module's reported identifier and role.
// The role is unknown unless the identifier and label agree. Reported is true
// when the group supplies either part of its identity.
func SunSpecMPPTIdentity(entry sunspec.CapabilityEntry) (id, role string, reported bool) {
	var label string
	for _, fact := range entry.Facts {
		switch fact.FieldID() {
		case "mppt.module.id":
			id, _ = fact.Value().Number()
		case "mppt.module.label":
			label, _ = fact.Value().Text()
		}
	}
	label = strings.TrimSpace(label)
	hasID := id != "" && id != "0"
	if hasID {
		switch label {
		case "String " + id, "MPPT " + id:
			return id, "pv", true
		case "StCha " + id, "StDisCha " + id:
			return id, "storage", true
		}
	}
	return id, "unknown", hasID || label != ""
}

// Matched reports whether every check held.
func (d SunSpecFroniusDecision) Matched() bool { return d.matched }

// Reason returns the first failed check, or the matched reason.
func (d SunSpecFroniusDecision) Reason() SunSpecFroniusReason { return d.reason }

// Capability returns a copy of the inverter monitoring decision the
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

// EvaluateSunSpecCapabilities applies Fronius monitoring to each Fronius
// Common device in a terminal chain and uses standard decisions elsewhere.
func EvaluateSunSpecCapabilities(snapshot sunspec.ChainSnapshot) ([]sunspec.CapabilityDecision, error) {
	return sunspec.EvaluateCapabilitiesWithInverterProfile(snapshot, func(common sunspec.DecodedModel) []string {
		manufacturer, ok := common.TextFact("device.manufacturer")
		if !ok || manufacturer != sunSpecManufacturer {
			return nil
		}
		return []string{"inverter.temperature.cabinet"}
	})
}

// EvaluateSunSpec verifies a single Fronius device and its discovered inverter
// layout. The returned chain includes undecoded occurrences and the terminator.
func EvaluateSunSpec(registry sunspec.DecoderRegistry, snapshot sunspec.ChainSnapshot) SunSpecFroniusDecision {
	capability := registry.EvaluateThreePhaseMonitoringWithCompanions(snapshot)
	rejected := func(reason SunSpecFroniusReason) SunSpecFroniusDecision {
		return SunSpecFroniusDecision{reason: reason, capability: capability}
	}
	if capability.Reason() == sunspec.CapabilityReasonInvalidChain {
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
	if !manufacturerOK || !modelOK || manufacturer != sunSpecManufacturer || model == "" {
		return rejected(SunSpecFroniusReasonCommonIdentityMismatch)
	}
	chain, valid := snapshot.WireChain()
	views := snapshot.SourceViews()
	if !valid || !singleSunSpecSource(views) {
		return rejected(SunSpecFroniusReasonChainMismatch)
	}
	decisions, err := EvaluateSunSpecCapabilities(snapshot)
	if err != nil {
		return rejected(SunSpecFroniusReasonCapabilityNotAdmitted)
	}
	for _, decision := range decisions {
		if decision.ProfileID() != sunspec.InverterMonitoringCapabilityID {
			continue
		}
		if decision.Reason() == sunspec.CapabilityReasonAmbiguousSource {
			capability = decision
			return rejected(SunSpecFroniusReasonAmbiguousSource)
		}
		if !capability.Admitted() {
			capability = decision
		}
		break
	}
	if !capability.Admitted() {
		return rejected(SunSpecFroniusReasonCapabilityNotAdmitted)
	}
	return SunSpecFroniusDecision{
		matched:    true,
		reason:     SunSpecFroniusReasonMatched,
		capability: capability,
		chain:      chain,
		views:      views,
	}
}

func singleSunSpecSource(views []modbusreg.LogicalViewSnapshot) bool {
	if len(views) == 0 {
		return false
	}
	first := views[0].Record()
	for _, view := range views {
		record := view.Record()
		if !sunspec.SameProvenance(first, record) || record.RequestedFunction != modbusreg.FunctionReadHoldingRegisters ||
			record.ReceivedFunction != modbusreg.FunctionReadHoldingRegisters || record.Table != modbusreg.HoldingRegisters {
			return false
		}
	}
	return true
}
