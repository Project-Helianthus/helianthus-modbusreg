package driver

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func TestManagedSunSpecFirstCycleWindows(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	listener := mixedReplayListener(t)
	image := sunSpecFirstCycleImage(t)
	type result struct {
		digest string
		err    error
	}
	served := make(chan result, 1)
	go func() {
		peer, err := listener.Accept()
		if err != nil {
			served <- result{err: err}
			return
		}
		defer func() { _ = peer.Close() }()
		digest, err := serveSunSpecFirstCycle(peer, image)
		served <- result{digest: digest, err: err}
	}()

	cfg := sunSpecTestConfig(mixedReplayTransport(t, listener))
	cfg.Options = json.RawMessage(`{"label":"east","family":"sunspec","units":[1],"pv":{"system":"solar-array",
		"freshness":{"policy_id":"test.pv","version":"1.0.0","fresh_for_ns":"60000000000","retain_for_ns":"120000000000","max_wall_uncertainty_ns":"0"}}}`)
	instance, session := startSunSpecTestInstance(t, ctx, cfg)
	if report := instance.Stop(ctx); !report.Confirmed || report.Err != nil {
		t.Fatalf("stop: %+v", report)
	}
	select {
	case outcome := <-served:
		if outcome.err != nil {
			t.Fatal(outcome.err)
		}
		assertSunSpecFirstCyclePower(t, session, outcome.digest)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	t.Log("matched 18 ordered FC03 request windows and first-cycle acquisition evidence")
}

func sunSpecFirstCycleImage(t *testing.T) []byte {
	t.Helper()
	raw, err := os.ReadFile("../testdata/sunspec/chains/fronius_gen24_float_v1_1.json")
	if err != nil {
		t.Fatal(err)
	}
	var common struct{ Manufacturer, Model, Firmware string }
	if err := json.Unmarshal(raw, &common); err != nil {
		t.Fatal(err)
	}
	image := make([]byte, 381*2)
	for offset, word := range map[int]uint16{
		0: 0x5375, 1: 0x6e53, 2: 1, 3: 65,
		69: 113, 70: 60, 117: 4, 131: 120, 132: 26, 159: 121, 160: 30,
		191: 122, 192: 44, 237: 123, 238: 24, 263: 160, 264: 88, 271: 4,
		353: 124, 354: 24, 379: 0xffff,
	} {
		binary.BigEndian.PutUint16(image[offset*2:], word)
	}
	copy(image[8:40], common.Manufacturer)
	copy(image[40:72], common.Model)
	copy(image[88:104], common.Firmware)
	copy(image[104:136], "synthetic")
	return image
}

func serveSunSpecFirstCycle(peer net.Conn, image []byte) (string, error) {
	windows := [][2]uint16{
		{40000, 2}, {40002, 2}, {40004, 65}, {40069, 2}, {40071, 60}, {40131, 2},
		{40133, 26}, {40159, 2}, {40161, 30}, {40191, 2}, {40193, 44}, {40237, 2},
		{40239, 24}, {40263, 2}, {40265, 88}, {40353, 2}, {40355, 24}, {40379, 2},
	}
	var request [12]byte
	evidence := make([]string, 0, len(windows))
	for index, window := range windows {
		if _, err := io.ReadFull(peer, request[:]); err != nil {
			return "", fmt.Errorf("read startup window %d: %w", index+1, err)
		}
		address, quantity := window[0], window[1]
		want := binary.BigEndian.AppendUint16([]byte{0, 0, 0, 6, 1, 3}, address)
		want = binary.BigEndian.AppendUint16(want, quantity)
		if !bytes.Equal(request[2:], want) {
			return "", fmt.Errorf("startup request %d = %x, want %x", index+1, request[2:], want)
		}
		first := int(address-40000) * 2
		wordBytes := image[first : first+int(quantity)*2]
		response := append([]byte(nil), request[:4]...)
		response = binary.BigEndian.AppendUint16(response, uint16(3+len(wordBytes)))
		response = append(response, 1, 3, byte(len(wordBytes)))
		response = append(response, wordBytes...)
		if _, err := peer.Write(response); err != nil {
			return "", err
		}
		evidence = append(evidence, fmt.Sprintf("sha256:%x", sha256.Sum256(response)))
	}
	if _, err := io.ReadFull(peer, request[:]); err != io.EOF {
		return "", fmt.Errorf("expected peer closure after %d startup windows, read error %v", len(windows), err)
	}
	return fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(strings.Join(evidence, "\n")))), nil
}

func assertSunSpecFirstCyclePower(t *testing.T, session *recordingTCPTestSession, digest string) {
	t.Helper()
	for _, batch := range session.batches {
		for _, fact := range batch.FactUpserts {
			if fact.Key.FactID != "pv.ac.aggregate_active_power" {
				continue
			}
			if fact.Value == nil || fact.Value.Quantity == nil || fact.Value.Quantity.Unit != "unit.watt" ||
				fact.Value.Quantity.Number.Coefficient != "0" {
				t.Fatal("startup did not publish the expected zero watts")
			}
			if !slices.ContainsFunc(fact.Evidence, func(evidence semreg.EvidenceRef) bool {
				return evidence.Kind == "evidence.sunspec.register_acquisition" && string(evidence.Digest) == digest
			}) {
				t.Fatal("startup power did not retain the 18-response acquisition evidence")
			}
			return
		}
	}
	t.Fatal("startup did not publish inverter power")
}

func TestManagedSunSpecRetainsRevisionQualifiedBESSMethods(t *testing.T) {
	listener := mixedReplayListener(t)
	image := sunSpecStorageTestImage(t)
	// Append the three BESS models after the six original model occurrences.
	image = append(image[:len(image)-2], make([]uint16, 64+60+64+2)...)
	const base, bank, str = 312, 376, 436
	image[base], image[base+1], image[base+56] = 802, 62, 0xffff
	image[bank], image[bank+1], image[bank+2] = 803, 58, 1
	image[str], image[str+1], image[str+2], image[str+3] = 804, 62, 9, 1
	image[len(image)-2] = 0xffff
	var requests atomic.Int32
	go func() {
		peer, err := listener.Accept()
		if err != nil {
			return
		}
		defer func() { _ = peer.Close() }()
		serveSunSpecRegisters(peer, image, &requests)
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, session := startSunSpecTestInstance(t, ctx, sunSpecTestConfig(mixedReplayTransport(t, listener)))
	for _, method := range []semdriver.MemberID{"east.m802.o7.AlmRst", "east.m803.o8.string1.StrSetCon", "east.m804.o9.SetCon"} {
		if session.methods[method] == nil {
			t.Errorf("managed startup omitted %s", method)
		}
	}
	if session.methods["east.m804.o9.SetEna"] != nil {
		t.Error("managed startup registered the unqualified Model 804 enable command")
	}
}

func startSunSpecTestInstance(t *testing.T, ctx context.Context, cfg semdriver.Config) (semdriver.Instance, *recordingTCPTestSession) {
	t.Helper()
	factory := new(Factory)
	plans, err := factory.Plan(cfg)
	if err != nil {
		t.Fatal(err)
	}
	instance, err := factory.Construct(ctx, plans[0])
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { instance.Stop(context.Background()) })
	session := &recordingTCPTestSession{
		growattTestSession: growattTestSession{instance: "solar-east", members: map[string]semdriver.NativeReader{}},
		methods:            map[semdriver.MemberID]semdriver.NativeMethod{},
		executors:          map[string]semdriver.Executor{},
	}
	if err := instance.Start(ctx, session); err != nil {
		t.Fatal(err)
	}
	return instance, session
}
