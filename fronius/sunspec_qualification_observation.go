package fronius

import (
	"encoding/json"
	"fmt"
	"reflect"

	modbusreg "github.com/Project-Helianthus/helianthus-modbusreg"
	"github.com/Project-Helianthus/helianthus-modbusreg/sunspec"
)

const sunSpecQualificationObservationSchema = "helianthus-sunspec-qualification-observation/v1"

// SunSpecQualificationSampleIdentity is the capture identity shared by every
// retained source view of one qualification observation.
type SunSpecQualificationSampleIdentity struct {
	pollGeneration   uint64
	deadlineIdentity uint64
}

// PollGeneration returns the poll generation shared by every source view; it
// is never zero for a constructed observation.
func (identity SunSpecQualificationSampleIdentity) PollGeneration() uint64 {
	return identity.pollGeneration
}

// DeadlineIdentity returns the deadline identity shared by every source view;
// it is never zero for a constructed observation.
func (identity SunSpecQualificationSampleIdentity) DeadlineIdentity() uint64 {
	return identity.deadlineIdentity
}

// SunSpecQualificationReplay is an immutable detached replay image.
type SunSpecQualificationReplay struct {
	snapshot sunspec.ChainSnapshot
}

// RawWords returns a copy of the retained raw chain image.
func (replay SunSpecQualificationReplay) RawWords() []uint16 {
	return replay.snapshot.RawWords()
}

// Occurrences returns copies of the retained occurrences in chain order.
func (replay SunSpecQualificationReplay) Occurrences() []sunspec.Occurrence {
	return replay.snapshot.Occurrences()
}

// SourceViews returns copies of the retained source views in admission order.
func (replay SunSpecQualificationReplay) SourceViews() []modbusreg.LogicalViewSnapshot {
	return replay.snapshot.SourceViews()
}

// SunSpecQualificationObservation is the registry-owned, transport-neutral
// evidence record for one admitted SunSpec capture.
type SunSpecQualificationObservation struct {
	capability sunspec.CapabilityDecision
	chain      []sunspec.WireKey
	sampleID   string
	identity   SunSpecQualificationSampleIdentity
	snapshot   sunspec.ChainSnapshot
}

// NewSunSpecQualificationObservation retains a qualified Fronius monitoring
// layout and its sample evidence.
func NewSunSpecQualificationObservation(registry sunspec.DecoderRegistry, input sunspec.ChainSnapshot) (SunSpecQualificationObservation, error) {
	snapshot, identity, err := validateSunSpecQualificationSnapshot(input)
	if err != nil {
		return SunSpecQualificationObservation{}, err
	}
	decision := EvaluateSunSpec(registry, snapshot)
	if !decision.Matched() {
		return SunSpecQualificationObservation{}, fmt.Errorf("monitoring layout is not qualified for Fronius: %s", decision.Reason())
	}
	return SunSpecQualificationObservation{
		capability: decision.Capability(),
		chain:      decision.Chain(),
		sampleID:   fmt.Sprintf("sunspec-%d-%d", identity.pollGeneration, identity.deadlineIdentity),
		identity:   identity,
		snapshot:   snapshot,
	}, nil
}

// Capability returns a copy of the admitted inverter monitoring decision.
func (observation SunSpecQualificationObservation) Capability() sunspec.CapabilityDecision {
	return observation.capability.Clone()
}

// Chain returns a copy of the terminal-verified wire chain, end marker
// included.
func (observation SunSpecQualificationObservation) Chain() []sunspec.WireKey {
	return append([]sunspec.WireKey(nil), observation.chain...)
}

// SampleID returns the sample identifier derived from the sample identity, in
// the form sunspec-<poll generation>-<deadline identity>.
func (observation SunSpecQualificationObservation) SampleID() string { return observation.sampleID }

// SampleIdentity returns the capture identity shared by the source views.
func (observation SunSpecQualificationObservation) SampleIdentity() SunSpecQualificationSampleIdentity {
	return observation.identity
}

// RawWords returns a copy of the retained raw chain image.
func (observation SunSpecQualificationObservation) RawWords() []uint16 {
	return observation.snapshot.RawWords()
}

// Occurrences returns copies of the retained occurrences in chain order.
func (observation SunSpecQualificationObservation) Occurrences() []sunspec.Occurrence {
	return observation.snapshot.Occurrences()
}

// SourceViews returns copies of the retained source views in admission order.
func (observation SunSpecQualificationObservation) SourceViews() []modbusreg.LogicalViewSnapshot {
	return observation.snapshot.SourceViews()
}

// BatteryReadings returns the per-group battery-port interpretation of the
// retained sample. The same snapshot remains available for standard decoding.
func (observation SunSpecQualificationObservation) BatteryReadings() []SunSpecBatteryReading {
	decisions, err := EvaluateSunSpecCapabilities(observation.snapshot)
	if err != nil {
		return nil
	}
	return SunSpecBatteryReadings(decisions)
}

// Replay revalidates the retained snapshot and returns a detached copy of it.
// It returns an error when the retained snapshot is not a valid qualification
// capture, as for the zero value.
func (observation SunSpecQualificationObservation) Replay() (SunSpecQualificationReplay, error) {
	if _, _, err := validateSunSpecQualificationSnapshot(observation.snapshot); err != nil {
		return SunSpecQualificationReplay{}, err
	}
	return SunSpecQualificationReplay{snapshot: cloneSunSpecQualificationSnapshot(observation.snapshot)}, nil
}

func validateSunSpecQualificationSnapshot(input sunspec.ChainSnapshot) (sunspec.ChainSnapshot, SunSpecQualificationSampleIdentity, error) {
	snapshot, identity, err := sunspec.ValidateInverterFamilyObservationSnapshot(input)
	if err != nil {
		return sunspec.ChainSnapshot{}, SunSpecQualificationSampleIdentity{}, err
	}
	return snapshot, SunSpecQualificationSampleIdentity{pollGeneration: identity.PollGeneration(), deadlineIdentity: identity.DeadlineIdentity()}, nil
}

func cloneSunSpecQualificationSnapshot(snapshot sunspec.ChainSnapshot) sunspec.ChainSnapshot {
	return snapshot.Clone()
}

// MarshalJSON revalidates the observation and encodes it as the versioned
// snake_case JSON evidence record, including raw words, occurrences and the
// full source-view provenance.
func (observation SunSpecQualificationObservation) MarshalJSON() ([]byte, error) {
	snapshot, identity, err := validateSunSpecQualificationSnapshot(observation.snapshot)
	if err != nil {
		return nil, fmt.Errorf("SunSpec qualification observation cannot serialize invalid retained snapshot: %w", err)
	}
	chain, terminal := snapshot.WireChain()
	if !terminal || !reflect.DeepEqual(observation.chain, chain) {
		return nil, fmt.Errorf("SunSpec qualification observation cannot serialize inconsistent chain")
	}
	expectedSampleID := fmt.Sprintf("sunspec-%d-%d", identity.pollGeneration, identity.deadlineIdentity)
	if observation.sampleID == "" || observation.sampleID != expectedSampleID || observation.identity != identity {
		return nil, fmt.Errorf("SunSpec qualification observation cannot serialize inconsistent sample identity")
	}
	capability := observation.Capability()
	if !capability.Admitted() || capability.Reason() != sunspec.CapabilityReasonAdmitted {
		return nil, fmt.Errorf("SunSpec qualification observation cannot serialize non-admitted capability")
	}
	occurrences := snapshot.Occurrences()
	encodedOccurrences := make([]sunSpecQualificationOccurrenceJSON, len(occurrences))
	for index, occurrence := range occurrences {
		key, hasKey := occurrence.DecoderKey()
		encodedOccurrences[index] = sunSpecQualificationOccurrenceJSON{
			Ordinal:        occurrence.Ordinal,
			WireKey:        occurrence.WireKey,
			SchemaRevision: occurrence.SchemaRevision,
			HeaderOffset:   occurrence.HeaderOffset,
			PayloadOffset:  occurrence.PayloadOffset,
			Disposition:    occurrence.Disposition,
			Words:          occurrence.Words(),
			SourceSpans:    occurrence.SourceSpans(),
		}
		if hasKey {
			keyCopy := key
			encodedOccurrences[index].DecoderKey = &keyCopy
		}
	}
	views := snapshot.SourceViews()
	encodedViews := make([]sunSpecQualificationLogicalViewJSON, len(views))
	for index, view := range views {
		encodedViews[index] = newSunSpecQualificationLogicalViewJSON(view.Record())
	}
	return json.Marshal(sunSpecQualificationObservationJSON{
		Schema:           sunSpecQualificationObservationSchema,
		CapabilityID:     capability.ProfileID(),
		CapabilityReason: capability.Reason(),
		SampleID:         observation.SampleID(),
		SampleIdentity: sunSpecQualificationSampleIdentityJSON{
			PollGeneration: identity.pollGeneration, DeadlineIdentity: identity.deadlineIdentity,
		},
		Chain:           append([]sunspec.WireKey(nil), chain...),
		RawWords:        snapshot.RawWords(),
		Occurrences:     encodedOccurrences,
		SourceViews:     encodedViews,
		BatteryReadings: observation.BatteryReadings(),
	})
}

type sunSpecQualificationObservationJSON struct {
	BatteryReadings  []SunSpecBatteryReading                `json:"battery_readings,omitempty"`
	Schema           string                                 `json:"schema"`
	CapabilityID     string                                 `json:"capability_id"`
	CapabilityReason sunspec.CapabilityReason               `json:"capability_reason"`
	SampleID         string                                 `json:"sample_id"`
	SampleIdentity   sunSpecQualificationSampleIdentityJSON `json:"sample_identity"`
	Chain            []sunspec.WireKey                      `json:"chain"`
	RawWords         []uint16                               `json:"raw_words"`
	Occurrences      []sunSpecQualificationOccurrenceJSON   `json:"occurrences"`
	SourceViews      []sunSpecQualificationLogicalViewJSON  `json:"source_views"`
}

type sunSpecQualificationSampleIdentityJSON struct {
	PollGeneration   uint64 `json:"poll_generation"`
	DeadlineIdentity uint64 `json:"deadline_identity"`
}

type sunSpecQualificationOccurrenceJSON struct {
	Ordinal        uint32                   `json:"ordinal"`
	WireKey        sunspec.WireKey          `json:"wire_key"`
	SchemaRevision sunspec.SchemaRevision   `json:"schema_revision"`
	HeaderOffset   uint16                   `json:"header_offset"`
	PayloadOffset  uint16                   `json:"payload_offset"`
	Disposition    sunspec.ChainDisposition `json:"disposition"`
	DecoderKey     *sunspec.DecoderKey      `json:"decoder_key,omitempty"`
	Words          []uint16                 `json:"words"`
	SourceSpans    []sunspec.SourceSpan     `json:"source_spans"`
}

type sunSpecQualificationLogicalViewJSON struct {
	LogicalViewID       uint64                    `json:"logical_view_id"`
	WireResponseID      uint64                    `json:"wire_response_id"`
	PhysicalRequestID   uint64                    `json:"physical_request_id"`
	Endpoint            string                    `json:"endpoint"`
	ConnectionID        uint64                    `json:"connection_id"`
	Transport           modbusreg.TransportFamily `json:"transport"`
	TransportGeneration uint64                    `json:"transport_generation"`
	UnitID              byte                      `json:"unit_id"`
	RequestedFunction   modbusreg.FunctionCode    `json:"requested_function"`
	ReceivedFunction    modbusreg.FunctionCode    `json:"received_function"`
	Table               modbusreg.LogicalTable    `json:"table"`
	PhysicalOffset      uint16                    `json:"physical_offset"`
	PhysicalWordCount   uint16                    `json:"physical_word_count"`
	AuthorizationScope  string                    `json:"authorization_scope"`
	PollGeneration      uint64                    `json:"poll_generation"`
	DeadlineIdentity    uint64                    `json:"deadline_identity"`
	LogicalOffset       uint16                    `json:"logical_offset"`
	LogicalWordCount    uint16                    `json:"logical_word_count"`
	SliceOffset         uint16                    `json:"slice_offset"`
	SliceWordCount      uint16                    `json:"slice_word_count"`
	Words               []uint16                  `json:"words"`
	WireResponseBytes   []byte                    `json:"wire_response_bytes"`
}

func newSunSpecQualificationLogicalViewJSON(record modbusreg.LogicalViewRecord) sunSpecQualificationLogicalViewJSON {
	return sunSpecQualificationLogicalViewJSON{
		LogicalViewID: record.LogicalViewID, WireResponseID: record.WireResponseID, PhysicalRequestID: record.PhysicalRequestID,
		Endpoint: record.Endpoint, ConnectionID: record.ConnectionID, Transport: record.Transport, TransportGeneration: record.TransportGeneration,
		UnitID: record.UnitID, RequestedFunction: record.RequestedFunction, ReceivedFunction: record.ReceivedFunction, Table: record.Table,
		PhysicalOffset: record.PhysicalOffset, PhysicalWordCount: record.PhysicalWordCount, AuthorizationScope: record.AuthorizationScope,
		PollGeneration: record.PollGeneration, DeadlineIdentity: record.DeadlineIdentity, LogicalOffset: record.LogicalOffset,
		LogicalWordCount: record.LogicalWordCount, SliceOffset: record.SliceOffset, SliceWordCount: record.SliceWordCount,
		Words: append([]uint16(nil), record.Words...), WireResponseBytes: append([]byte(nil), record.WireResponseBytes...),
	}
}
