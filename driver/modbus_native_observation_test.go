package driver

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-modbusreg/driver/storage"
	"github.com/Project-Helianthus/helianthus-modbusreg/sunspec"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func readProfileObservation(t *testing.T, host *nativeTestHost, input string) profileObservationResult {
	t.Helper()
	raw, failure := host.invoke(t, "read-profile-observation", input)
	if failure != "" {
		t.Fatal(failure)
	}
	if strings.Contains(string(raw), "127.0.0.1") {
		t.Fatal("the observation names the endpoint")
	}
	var got profileObservationResult
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	return got
}

func TestReadProfileObservationReturnsEachRetainedSample(t *testing.T) {
	peer := startNativePeer(t, nativeSunSpecImage(t))
	host := openNativeTestHost(t, t.TempDir(), nativeSunSpecConfig(t, peer, time.Hour), nil)
	instance := host.instance.(*sunSpecInstance)
	started := peer.count()
	samples := []profileObservationResult{readProfileObservation(t, host, `{}`)}
	instance.refresh(managedStepContext(t))
	samples = append(samples, readProfileObservation(t, host, `{}`))
	requests := peer.count()
	if requests != 2*started {
		t.Fatalf("two polls and two calls sent %d requests, want %d", requests, 2*started)
	}

	held := instance.observations.held
	if len(held) != 2 || samples[0].SampleID == samples[1].SampleID {
		t.Fatalf("%d retained observations with samples %q and %q", len(held), samples[0].SampleID, samples[1].SampleID)
	}
	for index, newest := range samples {
		got := readProfileObservation(t, host, fmt.Sprintf(`{"sample_id":%q}`, newest.SampleID))
		if !reflect.DeepEqual(got, newest) {
			t.Fatalf("sample %d by its id = %+v, want %+v", index, got, newest)
		}
		assertProfileObservation(t, got, held[index], uint64(index+1))
	}
	if samples[0].Replay[0].WireResponseID == samples[1].Replay[0].WireResponseID ||
		samples[0].LocalReceiptTime == samples[1].LocalReceiptTime || reflect.DeepEqual(samples[0].DetectionEvidence, samples[1].DetectionEvidence) {
		t.Fatal("the two samples share one observation")
	}
	for name, input := range map[string]string{
		"another sample": `{"sample_id":"synthetic"}`, "an empty sample": `{"sample_id":""}`,
		"another field": `{"sample":"synthetic"}`, "null": `null`,
	} {
		if raw, failure := host.invoke(t, "read-profile-observation", input); failure == "" {
			t.Errorf("%s was answered with %d bytes", name, len(raw))
		}
	}
	if got := peer.count(); got != requests {
		t.Fatalf("retained reads sent %d requests", got-requests)
	}
}

func assertProfileObservation(t *testing.T, got profileObservationResult, held sunSpecObservation, cycle uint64) {
	t.Helper()
	qualified := held.qualified
	replay, err := qualified.Replay()
	if err != nil {
		t.Fatal(err)
	}
	var views []observationReplayView
	for _, source := range replay.SourceViews() {
		view := source.Record()
		views = append(views, observationReplayView{view.LogicalViewID, view.WireResponseID, view.LogicalOffset, view.Words})
	}
	want := profileObservationResult{
		ProfileID: qualified.Capability().ProfileID(), ProfileVersion: string(held.source.ProfileVersion), CodecVersion: string(sunspec.ModelsRevisionV1),
		SampleID: qualified.SampleID(), PollGenerationID: cycle, SourceValidity: "terminal_verified",
		LocalReceiptTime: held.receipt.Wall.UTC().Format(time.RFC3339Nano), DetectionEvidence: held.receipt.Evidence,
		ActivationEvidence: []string{string(held.source.RegistryEvidence.Digest)}, ObservationJSON: got.ObservationJSON, Replay: views,
	}
	if len(views) == 0 || got.ProfileID == "" || got.ProfileVersion == "" || len(got.DetectionEvidence) != len(views) || !reflect.DeepEqual(got, want) {
		t.Fatalf("observation = %+v, want %+v", got, want)
	}
	// The document is the one of the qualification with each endpoint hashed.
	original, err := json.Marshal(qualified)
	if err != nil {
		t.Fatal(err)
	}
	endpoint := replay.SourceViews()[0].Record().Endpoint
	hashed := strings.ReplaceAll(string(original), fmt.Sprintf("%q", endpoint), fmt.Sprintf("%q", endpointReference(endpoint)))
	var gotDocument, wantDocument any
	if json.Unmarshal(got.ObservationJSON, &gotDocument) != nil || json.Unmarshal([]byte(hashed), &wantDocument) != nil ||
		!strings.Contains(string(got.ObservationJSON), got.SampleID) || !reflect.DeepEqual(gotDocument, wantDocument) {
		t.Fatalf("observation document = %s", got.ObservationJSON)
	}
}

func TestReadProfileObservationNamesAnUnqualifiedDevice(t *testing.T) {
	peer := startNativePeer(t, sunSpecStorageTestImage(t))
	host := openNativeTestHost(t, t.TempDir(), nativeSunSpecConfig(t, peer, time.Hour), nil)
	before := peer.count()
	if raw, failure := host.invoke(t, "read-profile-observation", `{}`); !strings.Contains(failure, "no qualified observation") {
		t.Fatalf("unqualified device = %s, %q", raw, failure)
	}
	if peer.count() != before {
		t.Fatal("the refused read sent a request")
	}
}

func TestSunSpecObservationsKeepTheNewest(t *testing.T) {
	const limit = 32 // The number of observations the README states.
	peer := startNativePeer(t, nativeSunSpecImage(t))
	instance := constructDefault(t, new(Factory), nativeSunSpecConfig(t, peer, time.Hour)).(*sunSpecInstance)
	instance.config.options.Pacing.Gap = 0
	startDefaultInstance(t, instance, newGatewaySession(t, semdriver.InstanceKey("solar-east")))
	first, err := instance.observations.find(nil)
	if err != nil {
		t.Fatal(err)
	}
	oldest := first.qualified.SampleID()
	for range limit {
		if _, err := instance.observations.find(&oldest); err != nil {
			t.Fatalf("the first sample left before the limit: %v", err)
		}
		snapshot, err := instance.acquireSunSpec(managedStepContext(t), 1)
		if err != nil {
			t.Fatal(err)
		}
		instance.observations.retain(snapshot, storage.Receipt{Wall: time.Now()}, semreg.SourceDescriptor{})
	}
	if _, err := instance.observations.find(&oldest); err == nil || len(instance.observations.held) != limit {
		t.Fatalf("%d observations are held and the oldest still answers: %v", len(instance.observations.held), err)
	}
	if newest, err := instance.observations.find(nil); err != nil || newest.qualified.SampleIdentity().PollGeneration() != limit+1 {
		t.Fatalf("newest = %+v, %v", newest.qualified.SampleIdentity(), err)
	}
}
