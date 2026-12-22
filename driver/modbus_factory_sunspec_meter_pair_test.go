package driver

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"slices"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-modbusreg/driver/meter"
	"github.com/Project-Helianthus/helianthus-modbusreg/internal/sunspecfixture"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
)

func TestManagedSunSpecMeterPairIsolatesPhaseRolesAndFailedRefresh(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	reg := sunspecfixture.Registry(t)
	inverter := sunSpecRTUImage(t, 103, 123.4, false)
	common := sunspecfixture.CommonWords(t, reg, "Fronius", "Meter", "")
	floating := sunspecfixture.ModelWords(t, reg, 213, 124, map[string][]uint16{
		"W": sunspecfixture.Float32Words(-85.5), "WphA": sunspecfixture.Float32Words(-25.5),
		"WphB":   sunspecfixture.Float32Words(-30.5),
		"PhVphA": sunspecfixture.Float32Words(231.5), "PPVphAB": sunspecfixture.Float32Words(401.25),
	})
	integer := func(watts, phase uint16) []uint16 {
		return sunspecfixture.ModelWords(t, reg, 203, 105, map[string][]uint16{
			"W": {watts}, "WphA": {phase}, "WphB": {4}, "W_SF": {1}, "PhVphA": {2300}, "PhVphAB": {3980}, "V_SF": {0xffff},
			"TotWhExp": {0, 20}, "TotWhImp": {0, 100},
		})
	}
	meterImage := func(body []uint16) []uint16 {
		image := append([]uint16{0x5375, 0x6e53}, common...)
		image = append(image, body...)
		return append(image, 0xffff, 0)
	}
	walks := []meterReadWalk{
		{1, inverter}, {200, meterImage(floating)}, {240, meterImage(integer(15, 6))},
		{1, inverter}, {200, nil}, {240, meterImage(integer(22, 7))},
	}
	listener, served := managedMeterReadResponder(t, walks)
	config := sunSpecTestConfig(mixedReplayTransport(t, listener))
	config.Options = meterUnitOptions(
		`{"unit":200,"position":2,"role":"feeder"},{"unit":240,"position":2,"role":"grid_connection","grid_connection":"grid-east"}`,
		`"pacing":{"cycle":3600000000000,"backoff_floor":1000000000,"backoff_ceiling":30000000000},`,
	)
	instance, session := startSunSpecTestInstance(t, ctx, config)
	const feederSlot = "unit-200.position-2"
	const gridSlot = "unit-240.position-2"
	feeder := managedMeterBatch(t, session.batches, feederSlot)
	grid := managedMeterBatch(t, session.batches, gridSlot)
	assertManagedPCCLink(t, session, gridSlot)
	initialPCC := meterUnitFact(t, session.batches, "infrastructure.power.pcc")
	inverterFact := meterUnitFact(t, session.batches, "pv.ac.aggregate_active_power")
	assertMeterUnitPower(t, initialPCC, inverterFact, "15", 1)
	initialFeeder := managedMeterPhaseCandidate(t, feeder.FactUpserts, "a", "-255", -1)
	initialGrid := managedMeterPhaseCandidate(t, grid.FactUpserts, "a", "6", 1)
	managedMeterPhaseCandidate(t, feeder.FactUpserts, "b", "-305", -1)
	managedMeterPhaseCandidate(t, grid.FactUpserts, "b", "4", 1)
	if initialFeeder.CandidateID == initialGrid.CandidateID || initialGrid.Times != initialPCC.Times ||
		initialFeeder.SourceEpochID == nil || *initialFeeder.SourceEpochID != *initialPCC.SourceEpochID ||
		initialFeeder.Times.ReceivedAt == initialPCC.Times.ReceivedAt || initialFeeder.Times.ReceivedAt == inverterFact.Times.ReceivedAt ||
		initialFeeder.Times.ReceiptMonotonic.ClockEpochID != initialPCC.Times.ReceiptMonotonic.ClockEpochID {
		t.Fatal("meters did not have distinct phase candidates and receipts on their shared source")
	}
	const phasePower = "meter.ac.power.active.phase_a"
	const phaseVoltage = "meter.ac.voltage.line_neutral.phase_a"
	const pairVoltage = "meter.ac.voltage.line_line.ab"
	values := []struct {
		slot, field, unit string
		coefficient       string
		exponent          int32
	}{
		{feederSlot, phasePower, "W", "-255", -1},
		{gridSlot, phasePower, "W", "6", 1},
		{feederSlot, phaseVoltage, "V", "2315", -1},
		{gridSlot, phaseVoltage, "V", "23", 1},
		{feederSlot, pairVoltage, "V", "40125", -2},
		{gridSlot, pairVoltage, "V", "398", 0},
	}
	feederBefore := make(map[string][]byte)
	for _, want := range values {
		body := readManagedMeterNative(t, session, want.slot, want.field, want.unit, want.coefficient, want.exponent)
		if want.slot == feederSlot {
			feederBefore[want.field] = body
		}
	}
	priorCount := len(session.batches)
	instance.(*sunSpecInstance).refresh(ctx)
	refresh := session.batches[priorCount:]
	freshPCC := meterUnitFact(t, refresh, "infrastructure.power.pcc")
	pv := meterUnitFact(t, refresh, "pv.ac.aggregate_active_power")
	assertMeterUnitPower(t, freshPCC, pv, "22", 1)
	if freshPCC.CandidateID != initialPCC.CandidateID || freshPCC.Times.ReceivedAt == initialPCC.Times.ReceivedAt ||
		len(meterUnitFacts(refresh, "infrastructure.ac.active_power")) != 3 {
		t.Fatal("optional feeder failure disrupted PCC identity, receipt or phase publication")
	}
	if current := managedMeterPhaseCandidate(t, meterUnitFacts(refresh, "infrastructure.ac.active_power"), "a", "7", 1); current.CandidateID != initialGrid.CandidateID || current.Times != freshPCC.Times ||
		current.Times.ReceivedAt == initialGrid.Times.ReceivedAt || current.Revision == initialGrid.Revision {
		t.Fatal("the complete meter did not advance its own phase candidate")
	}
	for _, prior := range feeder.FactUpserts {
		for _, batch := range refresh {
			if slices.Contains(batch.FactWithdrawals, prior.CandidateID) ||
				slices.ContainsFunc(batch.FactUpserts, func(candidate semreg.FactCandidate) bool {
					return candidate.CandidateID == prior.CandidateID
				}) {
				t.Fatalf("the failed feeder candidate %s was withdrawn or refreshed", prior.CandidateID)
			}
		}
	}
	for _, want := range values {
		if want.slot == feederSlot {
			after := readManagedMeterNative(t, session, want.slot, want.field, want.unit, want.coefficient, want.exponent)
			if !bytes.Equal(feederBefore[want.field], after) {
				t.Fatalf("failed feeder refresh changed retained native member %s", want.field)
			}
		}
	}
	readManagedMeterNative(t, session, gridSlot, phasePower, "W", "7", 1)
	if len(session.routes)+len(session.executors) != 0 || len(session.methods) != 2 ||
		session.methods["read-registers"] == nil || session.methods["read-profile-observation"] == nil {
		t.Fatal("read-only meter pair registered controls")
	}
	if report := instance.Stop(ctx); !report.Confirmed || report.Err != nil {
		t.Fatalf("stop: %+v", report)
	}
	requireManagedMeterReads(t, ctx, served)
	t.Log("5 complete FC03 walks, one feeder exception, two encodings, distinct phase and line-pair values, zero controls")
}

func assertManagedPCCLink(t *testing.T, session *recordingTCPTestSession, slot string) {
	t.Helper()
	var gridMeters []semreg.ResourceID
	for _, link := range session.links {
		if link.Key.Type.ID == "infrastructure.relation.grid_connection_meter" {
			if link.Key.From.ID != "resource:resource.grid_connection:grid-east" {
				t.Fatalf("meter linked to unexpected grid connection %s", link.Key.From.ID)
			}
			gridMeters = append(gridMeters, link.Key.To.ID)
		}
	}
	want := semreg.ResourceID("resource:resource.meter:" + slot)
	if !slices.Equal(gridMeters, []semreg.ResourceID{want}) {
		t.Fatalf("grid connection linked to %v, want only %s", gridMeters, want)
	}
}

func managedMeterPhaseCandidate(t *testing.T, facts []semreg.FactCandidate, phase, coefficient string, exponent int32) semreg.FactCandidate {
	t.Helper()
	for _, fact := range facts {
		dims := fact.Key.Dimensions
		if fact.Key.FactID != "infrastructure.ac.active_power" || len(dims) != 1 || dims[0].ID != "infrastructure.dimension.phase" ||
			dims[0].Value.Text == nil || *dims[0].Value.Text != "resource:resource.phase:phase_"+phase {
			continue
		}
		if fact.Value == nil || fact.Value.Quantity == nil || fact.Value.Quantity.Unit != "unit.watt" ||
			fact.Value.Quantity.Number != (semreg.Decimal{Coefficient: coefficient, Exponent10: exponent}) ||
			fact.Quality.Qualification != semreg.QualificationQualified || fact.Quality.Freshness != semreg.FreshnessFresh {
			t.Fatalf("phase %s candidate value = %+v, quality = %+v, want qualified fresh %s × 10^%d W", phase, fact.Value, fact.Quality, coefficient, exponent)
		}
		return fact
	}
	t.Fatalf("missing managed candidate for phase %s", phase)
	return semreg.FactCandidate{}
}

func managedMeterBatch(t *testing.T, batches []semreg.PublicationBatch, slot string) semreg.PublicationBatch {
	t.Helper()
	id := semreg.ResourceID("resource:resource.meter:" + slot)
	var found []semreg.PublicationBatch
	for _, batch := range batches {
		if slices.ContainsFunc(batch.ResourceUpserts, func(resource semreg.Resource) bool {
			return resource.ResourceID == id
		}) {
			found = append(found, batch)
		}
	}
	if len(found) != 1 {
		t.Fatalf("meter %s published %d batches, want one", slot, len(found))
	}
	return found[0]
}

type meterReadWalk struct {
	unit  byte
	image []uint16
}

func serveReadOnlyMeterWalks(peer net.Conn, walks []meterReadWalk) error {
	var request [12]byte
	for index, walk := range walks {
		windows := [][2]uint16{{0, 2}}
		for offset := 2; offset < len(walk.image); {
			length := walk.image[offset+1]
			windows = append(windows, [2]uint16{uint16(offset), 2})
			if length != 0 {
				windows = append(windows, [2]uint16{uint16(offset + 2), length})
			}
			offset += 2 + int(length)
		}
		for _, window := range windows {
			if _, err := io.ReadFull(peer, request[:]); err != nil {
				return err
			}
			offset, count := window[0], window[1]
			if request[6] != walk.unit || request[7] != 3 ||
				binary.BigEndian.Uint16(request[8:10]) != sunSpecBase+offset ||
				binary.BigEndian.Uint16(request[10:12]) != count {
				return fmt.Errorf("unexpected request in walk %d: want unit %d FC03 at offset %d for %d words", index+1, walk.unit, offset, count)
			}
			response := slices.Clone(request[:4])
			if walk.image == nil {
				response = append(response, 0, 3, walk.unit, 0x83, 2)
			} else {
				response = binary.BigEndian.AppendUint16(response, 3+count*2)
				response = append(response, walk.unit, 3, byte(count*2))
				for _, word := range walk.image[offset : offset+count] {
					response = binary.BigEndian.AppendUint16(response, word)
				}
			}
			if _, err := peer.Write(response); err != nil {
				return err
			}
		}
	}
	if _, err := io.ReadFull(peer, request[:]); err != io.EOF {
		return fmt.Errorf("expected managed peer closure after planned reads, got %v", err)
	}
	return nil
}

func readManagedMeterNative(t *testing.T, session *recordingTCPTestSession, slot, field, unit, coefficient string, exponent int32) []byte {
	t.Helper()
	read := session.members[slot+":"+field]
	if read == nil {
		t.Fatalf("missing native member %s:%s", slot, field)
	}
	body, err := read(context.Background())
	var got meter.Native
	if err != nil || json.Unmarshal(body, &got) != nil || got.Source != field || got.Unit != unit ||
		got.Value != (semreg.Decimal{Coefficient: coefficient, Exponent10: exponent}) {
		t.Fatalf("native member %s:%s = %+v (%v)", slot, field, got, err)
	}
	return body
}

func managedMeterReadResponder(t *testing.T, walks []meterReadWalk) (net.Listener, <-chan error) {
	t.Helper()
	listener := mixedReplayListener(t)
	served := make(chan error, 1)
	go func() {
		peer, err := listener.Accept()
		if err != nil {
			served <- err
			return
		}
		defer func() { _ = peer.Close() }()
		served <- serveReadOnlyMeterWalks(peer, walks)
	}()
	return listener, served
}

func requireManagedMeterReads(t *testing.T, ctx context.Context, served <-chan error) {
	t.Helper()
	select {
	case err := <-served:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}
