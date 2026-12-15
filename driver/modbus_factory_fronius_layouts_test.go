package driver

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"slices"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-modbusreg/driver/pv"
	"github.com/Project-Helianthus/helianthus-modbusreg/internal/sunspecfixture"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
)

func TestManagedFroniusPublishesLegacyAndVertoLayouts(t *testing.T) {
	reg := sunspecfixture.Registry(t)
	for _, tc := range []struct {
		name, family, build string
		model, length, mppt uint16
		watts               string
		raw                 []uint16
		number              semreg.Decimal
	}{
		{"original-Datamanager-TCP", "Symo", "logger-trial", 103, 50, 0,
			"3140", []uint16{314}, semreg.Decimal{Coefficient: "314", Exponent10: 1}},
		{"Verto-four-MPPT-TCP", "Verto", "verto-trial", 113, 60, 88,
			"4381.5", sunspecfixture.Float32Words(4381.5), semreg.Decimal{Coefficient: "43815", Exponent10: -1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			values := map[string][]uint16{"W": tc.raw}
			if tc.model == 103 {
				values["W_SF"], values["TmpCab"], values["Tmp_SF"] = []uint16{1}, []uint16{0x8000}, []uint16{0x8000}
			}
			inverter := sunspecfixture.InverterWords(t, reg, tc.model, values)
			if inverter[1] != tc.length {
				t.Fatalf("inverter length = %d, want %d", inverter[1], tc.length)
			}
			blocks := [][]uint16{sunspecfixture.CommonWords(t, reg, "Fronius", tc.family, tc.build), inverter}
			if tc.mppt != 0 {
				for _, shape := range [][2]uint16{{120, 26}, {121, 30}, {122, 44}, {123, 24}, {160, tc.mppt}} {
					blocks = append(blocks, managedFroniusBlock(shape[0], shape[1]))
				}
				mppt := blocks[len(blocks)-1]
				mppt[8] = 4
				for i, value := range []uint16{503, 712, 906, 1104} {
					offset := 10 + 20*i
					mppt[offset], mppt[offset+11] = uint16(i+1), value
					copy(mppt[offset+1:offset+9], sunspecfixture.StringWords(fmt.Sprintf("MPPT %d", i+1), 8))
				}
			}
			session := replayManagedFroniusLayout(t, nil, blocks)
			requireManagedFroniusPower(t, session, tc.model, 2, tc.raw, tc.watts, tc.number)
			var dcPowers int
			for _, batch := range session.batches {
				for _, fact := range batch.FactUpserts {
					if fact.Key.FactID == "pv.dc.power" {
						dcPowers++
					}
				}
			}
			wantDC := 0
			if tc.mppt != 0 {
				wantDC = 4
			}
			if dcPowers != wantDC {
				t.Fatalf("published %d DC powers, want %d", dcPowers, wantDC)
			}
		})
	}
}

func TestManagedUSLayoutPublishesLegacyAndDERPowerAndRetainsOpaqueBlocks(t *testing.T) {
	reg := sunspecfixture.Registry(t)
	inverter := managedFroniusBlock(111, 60)
	for offset, value := range map[int]float32{2: 8.5, 4: 8.5, 16: 229.75, 22: 1869.5, 24: 59.75, 32: 742, 40: 31.25} {
		copy(inverter[offset:], sunspecfixture.Float32Words(value))
	}
	inverter[48] = 4
	blocks := [][]uint16{sunspecfixture.CommonWords(t, reg, "Fronius", "Primo GEN24", "regional-trial"), inverter}
	for _, size := range [][2]uint16{
		{120, 26}, {121, 30}, {122, 44}, {123, 24}, {160, 88}, {124, 24},
		{701, 153}, {702, 50}, {703, 17}, {704, 65}, {705, 85}, {706, 57},
		{707, 203}, {708, 203}, {709, 263}, {710, 263}, {711, 52}, {712, 76}, {713, 7},
	} {
		blocks = append(blocks, managedFroniusBlock(size[0], size[1]))
	}
	mppt := blocks[6]
	mppt[8] = 4
	for i, value := range []uint16{551, 896, 0xffff, 0xffff} {
		offset := 10 + 20*i
		mppt[offset+11] = value
		if i >= 2 {
			for _, word := range []int{0, 9, 10, 14, 15, 17, 18, 19} {
				mppt[offset+word] = 0xffff
			}
			mppt[offset+16] = 0x8000
			continue
		}
		mppt[offset] = uint16(i + 1)
		copy(mppt[offset+1:offset+9], sunspecfixture.StringWords(fmt.Sprintf("MPPT %d", i+1), 8))
	}
	storage := blocks[7]
	for i := 2; i < 18; i++ {
		storage[i] = 0xffff
	}
	storage[12], storage[13] = 0x8000, 0x8000
	for i := 18; i < len(storage); i++ {
		storage[i] = 0x8000
	}
	measure := blocks[8]
	measure[2], measure[3], measure[10], measure[18], measure[115] = 1, 1, 1823, 5975, 0xfffe
	measure[14], measure[41], measure[64], measure[87], measure[113] = 0x8000, 0x8000, 0x8000, 0x8000, 0x8000
	opaque := blocks[16]
	opaque[len(opaque)-1] = 0x31a7
	session := replayManagedFroniusLayout(t, []uint16{1, 111, 120, 121, 122, 123, 124, 160, 701, 702, 703, 713}, blocks)
	requireManagedFroniusPower(t, session, 111, 2, sunspecfixture.Float32Words(1869.5), "1869.5", semreg.Decimal{Coefficient: "18695", Exponent10: -1})
	requireManagedFroniusPower(t, session, 701, 9, []uint16{1823}, "1823", semreg.Decimal{Coefficient: "1823"})
	point := readManagedFroniusPoint(t, session, "unit-1.segment-1:m709.o17.raw")
	if point.Model != 709 || point.Ordinal != 17 || point.Name != "raw" || point.Validity != "undecoded" || !slices.Equal(point.Raw, opaque) {
		t.Fatalf("managed opaque Model 709 evidence = %+v", point)
	}
}

func managedFroniusBlock(id, length uint16) []uint16 {
	words := make([]uint16, int(length)+2)
	words[0], words[1] = id, length
	return words
}

func replayManagedFroniusLayout(t *testing.T, modelIDs []uint16, blocks [][]uint16) *recordingTCPTestSession {
	t.Helper()
	image := []uint16{0x5375, 0x6e53}
	windows := [][2]uint16{{0, 2}}
	for _, block := range blocks {
		windows = append(windows, [2]uint16{uint16(len(image)), 2})
		for pos := 2; pos < len(block); pos += 125 {
			windows = append(windows, [2]uint16{uint16(len(image) + pos), uint16(min(125, len(block)-pos))})
		}
		image = append(image, block...)
	}
	windows = append(windows, [2]uint16{uint16(len(image)), 2})
	image = append(image, 0xffff, 0)
	t.Logf("managed image: %d words, %d model occurrences, %d FC03 requests", len(image), len(blocks), len(windows))

	listener := mixedReplayListener(t)
	served := make(chan error, 1)
	go func() {
		peer, err := listener.Accept()
		if err != nil {
			served <- err
			return
		}
		defer func() { _ = peer.Close() }()
		served <- serveManagedFroniusLayout(peer, image, windows)
	}()
	config := sunSpecTestConfig(mixedReplayTransport(t, listener))
	models, err := json.Marshal(modelIDs)
	if err != nil {
		t.Fatal(err)
	}
	options := fmt.Sprintf(`{"label":"east","family":"sunspec","units":[1],"sunspec_models":%s,
		"pacing":{"cycle":3600000000000,"backoff_floor":1000000000,"backoff_ceiling":30000000000},
		"pv":{"system":"solar-array","freshness":{"policy_id":"test.pv","version":"1.0.0",
		"fresh_for_ns":"60000000000","retain_for_ns":"120000000000","max_wall_uncertainty_ns":"0"}}}`, models)
	config.Options = json.RawMessage(options)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	instance, session := startSunSpecTestInstance(t, ctx, config)
	if report := instance.Stop(ctx); !report.Confirmed || report.Err != nil {
		t.Fatalf("managed stop: %+v", report)
	}
	select {
	case err := <-served:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if len(session.routes) != 0 {
		t.Fatal("read-only replay registered a control route")
	}
	return session
}

func serveManagedFroniusLayout(peer net.Conn, image []uint16, windows [][2]uint16) error {
	var request [12]byte
	for index, window := range windows {
		if _, err := io.ReadFull(peer, request[:]); err != nil {
			return err
		}
		offset, count := window[0], window[1]
		if request[6] != 1 || request[7] != 3 || binary.BigEndian.Uint16(request[8:10]) != sunSpecBase+offset ||
			binary.BigEndian.Uint16(request[10:12]) != count {
			return fmt.Errorf("request %d = %x, want unit 1 FC03 at relative offset %d for %d words", index+1, request[6:], offset, count)
		}
		response := binary.BigEndian.AppendUint16(slices.Clone(request[:4]), 3+count*2)
		response = append(response, 1, 3, byte(count*2))
		for _, word := range image[offset : offset+count] {
			response = binary.BigEndian.AppendUint16(response, word)
		}
		if _, err := peer.Write(response); err != nil {
			return err
		}
	}
	if _, err := io.ReadFull(peer, request[:]); err != io.EOF {
		return fmt.Errorf("expected managed peer closure after terminal read, got %v", err)
	}
	return nil
}

func requireManagedFroniusPower(t *testing.T, session *recordingTCPTestSession, model uint16, ordinal uint32, words []uint16, watts string, number semreg.Decimal) {
	t.Helper()
	member := fmt.Sprintf("unit-1.segment-1:m%d.o%d.W", model, ordinal)
	point := readManagedFroniusPoint(t, session, member)
	if point.Model != model || point.Ordinal != ordinal || point.Value != watts || point.Unit != "W" ||
		!slices.Equal(point.Raw, words) {
		t.Fatalf("native power = %+v, want Model %d occurrence %d at %s W", point, model, ordinal, watts)
	}
	for _, batch := range session.batches {
		for _, fact := range batch.FactUpserts {
			if fact.Key.FactID == "pv.ac.aggregate_active_power" && fact.Value != nil && fact.Value.Quantity != nil &&
				fact.Value.Quantity.Number == number && fact.Value.Quantity.Unit == "unit.watt" {
				return
			}
		}
	}
	t.Fatalf("managed publication omitted %s W", watts)
}

func readManagedFroniusPoint(t *testing.T, session *recordingTCPTestSession, member string) pv.Point {
	t.Helper()
	read := session.members[member]
	if read == nil {
		t.Fatalf("missing native member %s", member)
	}
	raw, err := read(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var point pv.Point
	if err := json.Unmarshal(raw, &point); err != nil {
		t.Fatal(err)
	}
	return point
}
