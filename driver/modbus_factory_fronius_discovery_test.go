package driver

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-modbusreg/internal/sunspecfixture"
	"github.com/Project-Helianthus/helianthus-modbusreg/sunspec"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
)

func TestManagedFroniusDiscoversAndPublishesClassicDatamanager(t *testing.T) {
	reg := sunspecfixture.Registry(t)
	image := []uint16{0x5375, 0x6e53}
	for _, block := range [][]uint16{
		sunspecfixture.CommonWords(t, reg, "Fronius", "Symo", "synthetic-next"),
		sunspecfixture.InverterWords(t, reg, 103, map[string][]uint16{"W": {125}, "W_SF": {1}, "TmpCab": {0x8000}, "Tmp_SF": {0x8000}}),
		{65000, 2, 0x1234, 0x5678},
		sunspecfixture.ModelWords(t, reg, 123, 24, sunspecfixture.Model123Values()),
		sunspecfixture.ModelWords(t, reg, 160, 48, map[string][]uint16{"N": {2}}),
		{sunspec.EndModelID, 0},
	} {
		image = append(image, block...)
	}
	listener := mixedReplayListener(t)
	type replayResult struct {
		digest string
		err    error
	}
	served := make(chan replayResult, 1)
	go func() {
		peer, err := listener.Accept()
		if err != nil {
			served <- replayResult{err: err}
			return
		}
		defer func() { _ = peer.Close() }()
		digest, err := serveClassicDatamanager(peer, image)
		served <- replayResult{digest, err}
	}()
	config := sunSpecTestConfig(mixedReplayTransport(t, listener))
	config.Options = json.RawMessage(`{"label":"east","family":"sunspec","units":[1],
		"pacing":{"cycle":3600000000000,"backoff_floor":1000000000,"backoff_ceiling":30000000000},"pv":{"system":"solar-array",
		"freshness":{"policy_id":"test.pv","version":"1.0.0","fresh_for_ns":"60000000000","retain_for_ns":"120000000000","max_wall_uncertainty_ns":"0"}}}`)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	instance, session := startSunSpecTestInstance(t, ctx, config)
	before := len(session.batches)
	reader := session.members["unit-1.segment-1:m103.o2.W"]
	if reader == nil {
		t.Fatal("addressed inverter power missing from native publication")
	}
	nativeBefore, err := reader(ctx)
	if err != nil {
		t.Fatal(err)
	}
	instance.(*sunSpecInstance).refresh(ctx)
	nativeAfter, err := reader(ctx)
	if err != nil || !slices.Equal(nativeBefore, nativeAfter) || len(session.batches) != before {
		t.Fatalf("partial cycle changed the last good publication: batches %d to %d, error %v", before, len(session.batches), err)
	}
	if report := instance.Stop(ctx); !report.Confirmed || report.Err != nil {
		t.Fatalf("stop: %+v", report)
	}
	var digest string
	select {
	case outcome := <-served:
		if outcome.err != nil {
			t.Fatal(outcome.err)
		}
		digest = outcome.digest
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if instance.(*sunSpecInstance).pvLimits != nil || len(session.routes) != 0 {
		t.Fatal("read discovery admitted a PV control route")
	}
	foundPower := false
	for _, batch := range session.batches {
		for _, fact := range batch.FactUpserts {
			if fact.Key.FactID == "pv.temperature.inverter" {
				t.Fatal("unimplemented cabinet temperature was published")
			}
			if fact.Key.FactID != "pv.ac.aggregate_active_power" {
				continue
			}
			if fact.Value == nil || fact.Value.Quantity == nil {
				t.Fatal("published power has no quantity")
			}
			power := fact.Value.Quantity
			if power.Unit != "unit.watt" || power.Number.Coefficient != "125" || power.Number.Exponent10 != 1 {
				t.Fatalf("published power = %+v", power)
			}
			if !slices.ContainsFunc(fact.Evidence, func(e semreg.EvidenceRef) bool {
				return e.Kind == "evidence.sunspec.register_acquisition" && string(e.Digest) == digest
			}) {
				t.Fatal("published power lost startup read evidence")
			}
			foundPower = true
		}
	}
	if !foundPower {
		t.Fatal("classic Datamanager discovery did not publish inverter power")
	}
}

func serveClassicDatamanager(peer net.Conn, image []uint16) (string, error) {
	windows := [][2]uint16{
		{0, 2}, {2, 2}, {4, 65}, {69, 2}, {71, 50}, {121, 2}, {123, 2},
		{125, 2}, {127, 24}, {151, 2}, {153, 48}, {201, 2},
		{0, 2}, {2, 2},
	}
	var request [12]byte
	var evidence []string
	for index, window := range windows {
		if _, err := io.ReadFull(peer, request[:]); err != nil {
			return "", err
		}
		offset, count := window[0], window[1]
		if request[6] != 1 || request[7] != 3 || binary.BigEndian.Uint16(request[8:10]) != sunSpecBase+offset ||
			binary.BigEndian.Uint16(request[10:12]) != count {
			return "", fmt.Errorf("unexpected request %d: %x", index+1, request[6:])
		}
		response := slices.Clone(request[:4])
		if index == len(windows)-1 {
			response = append(response, 0, 3, 1, 0x83, 2)
		} else {
			response = binary.BigEndian.AppendUint16(response, 3+count*2)
			response = append(response, 1, 3, byte(count*2))
			for _, word := range image[offset : offset+count] {
				response = binary.BigEndian.AppendUint16(response, word)
			}
		}
		if _, err := peer.Write(response); err != nil {
			return "", err
		}
		if index < len(windows)-2 {
			evidence = append(evidence, fmt.Sprintf("sha256:%x", sha256.Sum256(response)))
		}
	}
	if _, err := io.ReadFull(peer, request[:]); err != io.EOF {
		return "", fmt.Errorf("expected peer closure after partial cycle: %v", err)
	}
	return fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(strings.Join(evidence, "\n")))), nil
}
