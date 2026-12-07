package storage

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	producer "github.com/Project-Helianthus/helianthus-modbusreg/driver/storage"
	"github.com/Project-Helianthus/helianthus-modbusreg/huawei"
	"github.com/Project-Helianthus/helianthus-modbusreg/internal/manifestresult"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

type huaweiPriorGroup struct {
	Offset uint16   `json:"pdu_offset"`
	Count  uint16   `json:"quantity"`
	Words  []uint16 `json:"words"`
}

type huaweiPriorInput struct {
	Card        string             `json:"card"`
	Groups      []huaweiPriorGroup `json:"groups"`
	Receipt     producer.Receipt   `json:"receipt"`
	Retained    bool               `json:"retained"`
	Unit        uint8              `json:"routed_unit"`
	WordDefault uint16             `json:"word_default"`
}

func TestHuaweiPriorProducerComparison(t *testing.T) {
	raw, err := os.ReadFile("testdata/huawei_prior_comparison.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Groups []huaweiPriorGroup          `json:"groups"`
		Cases  map[string]huaweiPriorInput `json:"cases"`
	}
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	requested := os.Getenv("MANIFEST_CASE")
	if _, ok := fixture.Cases[requested]; requested != "" && !ok {
		t.Fatalf("unknown Huawei prior case %q", requested)
	}
	for _, family := range []string{"lb-c00", "ma-v200"} {
		freshID := "bb04-huawei-prior-" + family + "-fresh"
		for _, caseID := range []string{freshID, "bb04-huawei-prior-" + family + "-retained"} {
			if requested != "" && requested != caseID {
				continue
			}
			resultFile := manifestresult.New(t, caseID, manifestresult.Retained)
			t.Run(caseID, func(t *testing.T) {
				input, ok := fixture.Cases[caseID]
				if !ok || input.Card != strings.ToUpper(family) || input.Retained != (caseID != freshID) {
					t.Fatalf("invalid replay identity for %s", caseID)
				}
				input.Groups = fixture.Groups
				replayHuaweiPrior(t, input, fixture.Cases[freshID], caseID, requested != "", resultFile)
			})
		}
	}
}

func replayHuaweiPrior(t *testing.T, input, fresh huaweiPriorInput, caseID string, compare bool, resultFile *manifestresult.Result) {
	t.Helper()
	session := &huaweiPriorSession{growattThroughputSession: growattThroughputSession{
		current: make(map[semreg.CandidateID]semreg.FactCandidate),
	}}
	publisher, err := producer.New(producer.Config{
		Installation: "installation.test", Driver: "modbus", Instance: "storage.one", Bridge: "bridge.test",
		Battery: "battery-a", System: "system-a", First: true,
		Huawei: []producer.HuaweiBattery{{Unit: input.Unit, Battery: "battery-a"}},
		Freshness: semreg.FreshnessPolicy{PolicyID: "policy:gateway-storage-native-receipt", Version: "1.0.0",
			FreshForNS: "60000000000", RetainForNS: "300000000000", MaxWallUncertaintyNS: "0"},
	}, huaweiGraphAllocator{}, session)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if input.Retained {
		if fresh.Retained || fresh.Unit != input.Unit || fresh.Card != input.Card ||
			fresh.Receipt.ObservationID == input.Receipt.ObservationID || !fresh.Receipt.Wall.Before(input.Receipt.Wall) ||
			fresh.Receipt.ClockEpoch != input.Receipt.ClockEpoch || fresh.Receipt.Mono >= input.Receipt.Mono {
			t.Fatalf("invalid preceding receipt for %s", caseID)
		}
		fresh.Groups = input.Groups
		observation, _ := huaweiPriorObservation(t, fresh)
		if err := publisher.PublishHuawei(ctx, observation); err != nil {
			t.Fatal(err)
		}
	}
	before := maps.Clone(session.current)
	commitsBefore := len(session.batches)
	observation, groups := huaweiPriorObservation(t, input)
	if err := publisher.PublishHuawei(ctx, observation); err != nil {
		t.Fatal(err)
	}
	if len(session.batches) == 0 {
		t.Fatal("publisher made no commits")
	}
	batch := session.batches[0]
	t.Logf("observation=%s card=%s source=%s epoch=%s generation=%s unit=%d FC03 holding groups=%d retained=%t commits=%d current=%d initial_upserts=%d initial_withdrawals=%d observation_commits=%d write_sends=0",
		observation.Receipt.ObservationID, input.Card, batch.SourceID, batch.SourceEpochID, batch.DriverGeneration,
		observation.Children[0].Unit, len(groups), input.Retained, len(session.batches), len(session.current),
		len(batch.FactUpserts), len(batch.FactWithdrawals), len(session.batches)-commitsBefore)
	fields := map[string]any{
		"native.fields":    huaweiPriorNativeFields(t, observation.Children[0].Facts),
		"producer.commits": len(session.batches),
		"producer.facts":   huaweiPriorFacts(t, session.current),
	}
	if compare {
		input.Groups, input.Receipt, input.Unit = groups, observation.Receipt, observation.Children[0].Unit
		logGrowattPrior(t, caseID, input, fields, resultFile)
	}
	if len(session.batches) != 1 || (input.Retained && !reflect.DeepEqual(before, session.current)) {
		t.Fatal("expected one initial commit and preservation of the candidate cut on retention")
	}
}

type huaweiPriorSession struct {
	growattThroughputSession
}

func (s *huaweiPriorSession) Publisher() driver.Publisher { return s }

func (s *huaweiPriorSession) Prepare(mutate func(*semreg.PublicationBatch)) (semreg.PublicationBatch, error) {
	return s.growattThroughputSession.Prepare(func(batch *semreg.PublicationBatch) {
		batch.AssetID, batch.SourceID, batch.SourceEpochID = "asset:inverter-a", "source-a", "epoch-1"
		batch.BatchID = semreg.BatchID("batch:source-a:1:" + string(batch.Sequence))
		if mutate != nil {
			mutate(batch)
		}
	})
}

func huaweiPriorObservation(t *testing.T, input huaweiPriorInput) (producer.HuaweiObservation, []huaweiPriorGroup) {
	t.Helper()
	profiles, err := huawei.CatalogMonitoringProfiles()
	if err != nil {
		t.Fatal(err)
	}
	index := slices.IndexFunc(profiles, func(p huawei.CatalogMonitoringProfile) bool { return p.Card() == input.Card })
	if index < 0 {
		t.Fatalf("catalogue card %s missing", input.Card)
	}
	readings := make([]huawei.SUN2000GroupReading, 0, len(input.Groups))
	for _, group := range input.Groups {
		readings = append(readings, huawei.SUN2000GroupReading{
			Offset: group.Offset, Quantity: group.Count, Outcome: huawei.SUN2000GroupAnswered,
			Words: group.Words, Retained: input.Retained,
		})
	}
	decoded, err := profiles[index].Decode(input.Unit, readings)
	if err != nil {
		t.Fatal(err)
	}
	var groups []huaweiPriorGroup
	for _, group := range decoded.Groups() {
		if group.Outcome == huawei.SUN2000GroupAnswered {
			if group.Retained != input.Retained {
				t.Fatalf("retention changed for group %d/%d", group.Offset, group.Quantity)
			}
			groups = append(groups, huaweiPriorGroup{Offset: group.Offset, Count: group.Quantity, Words: group.Words})
		}
	}
	if !reflect.DeepEqual(groups, input.Groups) {
		t.Fatalf("decoded replies differ from the input groups: %v", groups)
	}
	return producer.HuaweiObservation{
		Children: []producer.HuaweiChild{{Unit: input.Unit, Facts: decoded.Facts(), BatteryAdmitted: true}},
		Receipt:  input.Receipt,
	}, groups
}

type huaweiPriorNative struct {
	Availability huawei.FactAvailability `json:"availability"`
	Key          string                  `json:"key"`
	Retained     bool                    `json:"retained"`
	Unit         string                  `json:"unit"`
	Value        huawei.Decimal          `json:"value"`
}

func huaweiPriorNativeFields(t *testing.T, facts []huawei.SUN2000Fact) map[string]huaweiPriorNative {
	t.Helper()
	fields := make(map[string]huaweiPriorNative)
	for _, fact := range facts {
		_, offset, ok := strings.Cut(fact.Key, ".storage.")
		if !ok || fact.Index != 0 {
			continue
		}
		switch offset {
		case "37001", "37046", "37048", "37743", "37758", "37760", "37765", "37780", "37782", "38235":
			if _, duplicate := fields[offset]; duplicate {
				t.Fatalf("duplicate native field %s", offset)
			}
			fields[offset] = huaweiPriorNative{fact.Availability, fact.Key, fact.Retained, fact.Unit, fact.Value}
			t.Logf("native offset=%s availability=%s retained=%t contract_direction=%s", offset, fact.Availability, fact.Retained, fact.PowerSign)
		}
	}
	return fields
}

func huaweiPriorFacts(t *testing.T, candidates map[semreg.CandidateID]semreg.FactCandidate) map[string]any {
	t.Helper()
	facts := make(map[string]any)
	for _, candidate := range candidates {
		element := candidate.Key.FactID
		t.Logf("fact=%s coordinates=%+v origin=%s evidence=%v received_at_ns=%s receipt_monotonic=%s/%s", element,
			candidate.Key.Dimensions, candidate.Origin.OriginID, candidate.Evidence, candidate.Times.ReceivedAt.UnixNanoseconds,
			candidate.Times.ReceiptMonotonic.ClockEpochID, candidate.Times.ReceiptMonotonic.Nanoseconds)
		dimension := semreg.DefinitionID("storage.dimension.pack")
		switch element {
		case "storage.limit.charge_power", "storage.limit.discharge_power":
			dimension = "storage.dimension.interface"
		case "storage.energy.charged", "storage.energy.discharged", "storage.pack.power", "storage.pack.voltage", "storage.state.soc":
		default:
			continue
		}
		dims := candidate.Key.Dimensions
		if len(dims) != 1 || dims[0].ID != dimension || dims[0].Value.Text == nil {
			t.Fatalf("unexpected coordinates for %s: %+v", element, dims)
		}
		key := string(element) + "@" + *dims[0].Value.Text
		if _, duplicate := facts[key]; duplicate {
			t.Fatalf("duplicate fact for %s", key)
		}
		facts[key] = map[string]any{
			"binding": candidate.BindingID, "generation": candidate.DriverGeneration, "revision": candidate.Revision,
			"original_received_at_ns": candidate.Times.ReceivedAt.UnixNanoseconds, "value": candidate.Value,
		}
	}
	return facts
}
