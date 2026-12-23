package driver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/Project-Helianthus/helianthus-modbusreg/driver/storage"
	"github.com/Project-Helianthus/helianthus-modbusreg/fronius"
	"github.com/Project-Helianthus/helianthus-modbusreg/sunspec"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

const maxSunSpecObservations = 32

type sunSpecObservation struct {
	qualified fronius.SunSpecQualificationObservation
	receipt   storage.Receipt
	source    semreg.SourceDescriptor
}

// sunSpecObservations holds the newest qualified observations, oldest first.
type sunSpecObservations struct {
	mu   sync.Mutex
	held []sunSpecObservation
}

// retain keeps a published chain when the registry qualifies its layout. Any
// other chain has no qualified observation and leaves the held ones in place.
func (o *sunSpecObservations) retain(snapshot sunspec.ChainSnapshot, receipt storage.Receipt, source semreg.SourceDescriptor) {
	occurrences := snapshot.Occurrences()
	if len(occurrences) == 0 {
		return
	}
	registry, err := sunspec.NewStandardSunSpecDecoderRegistry(occurrences[0].SchemaRevision)
	if err != nil {
		return
	}
	qualified, err := fronius.NewSunSpecQualificationObservation(registry, snapshot)
	if err != nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(o.held) == maxSunSpecObservations {
		o.held = append(o.held[:0:0], o.held[1:]...)
	}
	o.held = append(o.held, sunSpecObservation{qualified: qualified, receipt: receipt, source: source})
}

func (o *sunSpecObservations) find(sample *string) (sunSpecObservation, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(o.held) == 0 {
		return sunSpecObservation{}, errors.New("no qualified observation is retained")
	}
	if sample == nil {
		return o.held[len(o.held)-1], nil
	}
	for _, held := range o.held {
		if held.qualified.SampleID() == *sample {
			return held, nil
		}
	}
	return sunSpecObservation{}, errors.New("the sample is not retained")
}

type observationReplayView struct {
	LogicalViewID  uint64   `json:"logical_view_id"`
	WireResponseID uint64   `json:"wire_response_id"`
	Offset         uint16   `json:"offset"`
	Words          []uint16 `json:"words"`
}

// profileObservationResult is one retained observation. SourceTime stays empty
// because a SunSpec chain carries no time of its own.
type profileObservationResult struct {
	ProfileID          string                  `json:"profile_id"`
	ProfileVersion     string                  `json:"profile_version"`
	CodecVersion       string                  `json:"codec_version"`
	SampleID           string                  `json:"sample_id"`
	PollGenerationID   uint64                  `json:"poll_generation_id"`
	SourceValidity     string                  `json:"source_validity"`
	SourceTime         string                  `json:"source_time"`
	LocalReceiptTime   string                  `json:"local_receipt_time"`
	DetectionEvidence  []string                `json:"detection_evidence"`
	ActivationEvidence []string                `json:"activation_evidence"`
	ObservationJSON    []byte                  `json:"observation_json_base64"`
	Replay             []observationReplayView `json:"replay"`
}

func (o sunSpecObservation) result() (profileObservationResult, error) {
	replay, err := o.qualified.Replay()
	if err != nil {
		return profileObservationResult{}, fmt.Errorf("replay the retained observation: %w", err)
	}
	encoded, err := json.Marshal(o.qualified)
	if err != nil {
		return profileObservationResult{}, err
	}
	document, err := redactEndpoints(encoded)
	if err != nil {
		return profileObservationResult{}, err
	}
	views := make([]observationReplayView, 0, len(replay.SourceViews()))
	for _, source := range replay.SourceViews() {
		view := source.Record()
		views = append(views, observationReplayView{
			LogicalViewID: view.LogicalViewID, WireResponseID: view.WireResponseID, Offset: view.LogicalOffset, Words: view.Words,
		})
	}
	return profileObservationResult{
		ProfileID: o.qualified.Capability().ProfileID(), ProfileVersion: string(o.source.ProfileVersion),
		CodecVersion: string(o.qualified.Occurrences()[0].SchemaRevision),
		SampleID:     o.qualified.SampleID(), PollGenerationID: o.qualified.SampleIdentity().PollGeneration(),
		SourceValidity: "terminal_verified", LocalReceiptTime: o.receipt.Wall.UTC().Format(time.RFC3339Nano),
		DetectionEvidence: o.receipt.Evidence, ActivationEvidence: []string{string(o.source.RegistryEvidence.Digest)},
		ObservationJSON: document, Replay: views,
	}, nil
}

// redactEndpoints replaces every endpoint of an observation document with its
// digest.
func redactEndpoints(document []byte) ([]byte, error) {
	decoder := json.NewDecoder(bytes.NewReader(document))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	var redact func(any)
	redact = func(value any) {
		switch typed := value.(type) {
		case map[string]any:
			for key, child := range typed {
				if endpoint, ok := child.(string); ok && strings.Contains(strings.ToLower(key), "endpoint") {
					typed[key] = endpointReference(endpoint)
					continue
				}
				redact(child)
			}
		case []any:
			for _, child := range typed {
				redact(child)
			}
		}
	}
	redact(value)
	return json.Marshal(value)
}

func (i *sunSpecInstance) registerNativeMethods(registry semdriver.NativeRegistry) error {
	if err := i.calls.open(&i.fenced); err != nil {
		return err
	}
	if err := i.access.registerRead(&i.calls, registry, i.config.tcp.DialTimeout); err != nil {
		return err
	}
	if err := i.registerInstanceStatus(registry); err != nil {
		return err
	}
	spec := semdriver.MethodSpec{Local: "read-profile-observation", Schema: "modbus.sunspec.observation.read/v1", Scope: "diagnostic"}
	return registry.Method(registry.Root(), spec, func(_ context.Context, arg []byte) ([]byte, error) {
		var input struct {
			SampleID *string `json:"sample_id"`
		}
		if err := decodeMethodInput(arg, &input); err != nil {
			return nil, err
		}
		observation, err := i.observations.find(input.SampleID)
		if err != nil {
			return nil, err
		}
		result, err := observation.result()
		if err != nil {
			return nil, err
		}
		return json.Marshal(result)
	})
}
