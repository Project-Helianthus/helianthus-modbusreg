package driver

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	modbusreg "github.com/Project-Helianthus/helianthus-modbusreg"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/storage"
	"github.com/Project-Helianthus/helianthus-modbusreg/fronius"
	"github.com/Project-Helianthus/helianthus-modbusreg/internal/sunspecfixture"
	"github.com/Project-Helianthus/helianthus-modbusreg/sunspec"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

type froniusCounterEvidence struct {
	receipt   storage.Receipt
	sources   []sunspec.SourceSpan
	direction string
}

func TestManagedFroniusBatteryCountersAdvanceAndRetainUnavailableSibling(t *testing.T) {
	ctx := context.Background()
	host := &recordingTCPTestSession{
		growattTestSession: growattTestSession{instance: "solar-east", members: map[string]semdriver.NativeReader{}},
	}
	identity, err := resourceIdentity(host, "solar-east")
	if err != nil {
		t.Fatal(err)
	}
	stamp, err := host.Prepare(nil)
	if err != nil {
		t.Fatal(err)
	}
	registry := sunspecfixture.Registry(t)
	session := &endpointPublicationSession{
		Session: newRetainedNativeSession(host), source: sunSpecSource(stamp, sunspec.ModelsRevisionV1),
		sunSpecRevision: sunspec.ModelsRevisionV1,
	}
	publisher, err := makeSunSpecStoragePublisher(session, identity, stamp, &sunSpecStorageOptions{
		Battery: "battery-east", Segments: []sunSpecStorageSegment{{Position: 1, Pack: "pack-east"}},
		Freshness: semreg.FreshnessPolicy{PolicyID: "test.storage", Version: "1.0.0", FreshForNS: "60000000000", RetainForNS: "120000000000", MaxWallUncertaintyNS: "0"},
	})
	if err != nil {
		t.Fatal(err)
	}
	connected := time.Unix(1_800_000_000, 0).UTC()
	publish := func(cycle uint64, state uint16, direction string, charged, discharged uint32) froniusCounterEvidence {
		t.Helper()
		mppt := sunspecfixture.ModelWords(t, registry, 160, 88, map[string][]uint16{"N": {4}, "DCWH_SF": {0xffff}})
		for i, label := range []string{"MPPT 1", "MPPT 2", "StCha 3", "StDisCha 4"} {
			offset := 10 + 20*i
			mppt[offset] = uint16(i + 1)
			copy(mppt[offset+1:offset+9], sunspecfixture.StringWords(label, 8))
		}
		mppt[62], mppt[63] = uint16(charged>>16), uint16(charged)
		mppt[82], mppt[83] = uint16(discharged>>16), uint16(discharged)
		snapshot := sunspecfixture.WalkWords(t, sunspec.ChainPlanSpec{DecoderKeys: registry.DecoderKeys()},
			func(_ int, record *modbusreg.LogicalViewRecord) {
				record.WireResponseID += cycle * 100
				record.PollGeneration, record.DeadlineIdentity = cycle, cycle
				record.WireResponseBytes = binary.BigEndian.AppendUint16(record.WireResponseBytes, uint16(cycle))
			},
			sunspecfixture.CommonWords(t, registry, "Fronius", "Symo GEN24", "1.31.0-1"),
			sunspecfixture.InverterWords(t, registry, 103, nil), mppt,
			sunspecfixture.ModelWords(t, registry, 124, 24, map[string][]uint16{"ChaSt": {state}, "ChaState": {78}}),
		)
		receipt := sunSpecReceipt(snapshot, string(stamp.SourceEpochID), connected.Add(time.Duration(cycle)*time.Second), connected)
		if err := publishSunSpecStorage(ctx, session.Native(), publisher, snapshot, receipt); err != nil {
			t.Fatal(err)
		}
		packEnergy := map[semreg.DefinitionID]bool{}
		for _, unknown := range publisher.Unknown() {
			if unknown.Key.FactID == "storage.energy.charged" || unknown.Key.FactID == "storage.energy.discharged" {
				packEnergy[unknown.Key.FactID] = unknown.Reason != ""
			}
		}
		if !maps.Equal(packEnergy, map[semreg.DefinitionID]bool{"storage.energy.charged": true, "storage.energy.discharged": true}) {
			t.Fatalf("cycle %d pack energy unknowns = %v, want both directional unknowns with reasons", cycle, packEnergy)
		}
		return froniusCounterEvidence{receipt: receipt, sources: snapshot.ByModelID(160)[0].SourceSpans(), direction: direction}
	}

	first := publish(1, 4, "charging", 0, 28)
	charge := managedFroniusCounterReader(t, host, 3, "")
	discharge := managedFroniusCounterReader(t, host, 4, "")
	retainedDischarge := managedFroniusCounterReader(t, host, 4, ".last_known_good")
	requireManagedFroniusCounter(t, charge, first, 3, 0, "charging", "")
	requireManagedFroniusCounter(t, discharge, first, 4, 28, "discharging", "")

	second := publish(2, 3, "discharging", 65541, 48)
	requireManagedFroniusCounter(t, charge, second, 3, 65541, "charging", "")
	requireManagedFroniusCounter(t, discharge, second, 4, 48, "discharging", "")
	requireManagedFroniusCounter(t, retainedDischarge, second, 4, 48, "discharging", "")

	third := publish(3, 6, "", 65542, 0)
	requireManagedFroniusCounter(t, charge, third, 3, 65542, "charging", "")
	requireManagedFroniusCounter(t, discharge, third, 4, 0, "discharging", "unknown_direction")
	requireManagedFroniusCounter(t, retainedDischarge, second, 4, 48, "discharging", "")
	if len(host.methods)+len(host.routes)+len(host.executors) != 0 {
		t.Fatal("counter replay registered a control")
	}
	if len(host.batches) != 3 {
		t.Fatalf("managed storage publication batches = %d, want 3", len(host.batches))
	}
	for _, batch := range host.batches {
		soc := false
		for _, fact := range batch.FactUpserts {
			soc = soc || fact.Key.FactID == "storage.state.soc"
			if fact.Key.FactID == "storage.energy.charged" || fact.Key.FactID == "storage.energy.discharged" {
				t.Fatalf("native battery counter was promoted: %s", fact.Key.FactID)
			}
		}
		if !soc {
			t.Fatal("managed publication lost the independent pack state of charge")
		}
	}
	t.Log("3 completed native observations, 2 independently qualified directions, 1 unavailable sibling retained, 0 promoted directional counters")
}

func managedFroniusCounterReader(t *testing.T, host *recordingTCPTestSession, group uint16, suffix string) semdriver.NativeReader {
	t.Helper()
	name := fmt.Sprintf(":model_160.occurrence_3.group_%d.mppt.module.dc_energy%s", group, suffix)
	for member, read := range host.members {
		if strings.HasSuffix(member, name) {
			return read
		}
	}
	t.Fatalf("managed native reader missing for group %d %q", group, suffix)
	return nil
}

func requireManagedFroniusCounter(t *testing.T, read semdriver.NativeReader, evidence froniusCounterEvidence, group uint16, raw uint32, role, reason string) {
	t.Helper()
	body, err := read(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var member storage.Native
	var observed struct {
		fronius.SunSpecBatteryReading
		Receipt storage.Receipt `json:"receipt"`
	}
	if err := json.Unmarshal(body, &member); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(member.Text), &observed); err != nil {
		t.Fatal(err)
	}
	validity := sunspec.ValueValid
	if raw == 0 {
		validity = sunspec.ValueNotAccumulated
	}
	if observed.Occurrence != 3 || observed.Group != group || observed.Point != "DCWH" || observed.Role != role ||
		observed.Field != "mppt.module.dc_energy" || observed.Direction != evidence.direction ||
		member.Source != "mppt.module.dc_energy" || member.Unit != "Wh" ||
		observed.Validity != validity || observed.Reason != reason || observed.Unit != "Wh" ||
		observed.Software != "1.31.0-1" || observed.Scale == nil || *observed.Scale != -1 ||
		!slices.Equal(observed.ScaleRaw, []uint16{0xffff}) || !slices.Equal(observed.Sources, evidence.sources) ||
		!slices.Equal(observed.Raw, []uint16{uint16(raw >> 16), uint16(raw)}) ||
		!reflect.DeepEqual(observed.Receipt, evidence.receipt) {
		t.Fatalf("native group %d did not preserve the counter evidence: %+v", group, observed)
	}
	if reason != "" {
		if observed.Value != nil || member.Open != reason || member.Value != (semreg.Decimal{}) {
			t.Fatalf("unavailable group %d acquired a value: %+v", group, observed)
		}
		return
	}
	want := semreg.Decimal{Coefficient: fmt.Sprint(raw), Exponent10: -1}
	if observed.Value == nil || observed.Value.Coefficient != int64(raw) || observed.Value.Exponent != -1 ||
		member.Open != "" || member.Value != want {
		t.Fatalf("group %d lost its qualified scaled counter: %+v", group, observed)
	}
}
