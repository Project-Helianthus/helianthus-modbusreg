package driver

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/life"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

type growattRecordedPublicTime struct {
	Read           string
	WallAgeNS      int64  `json:"wall_age_ns"`
	MonotonicAgeNS uint64 `json:"monotonic_age_ns"`
	Freshness      semreg.Freshness
	Availability   semreg.Availability
	Facts          []semreg.DefinitionID
}

func TestGrowattRecordedPublicTime(t *testing.T) {
	cfg, endpoint, serial, expected := growattRecordedTimeInput(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	factory := mixedReplayFactory{Factory: new(Factory), battery: endpoint, started: make(chan mixedStart, 1)}
	host, err := runtime.OpenHost(ctx, life.Installation{Key: "installation.test", Bridge: "bridge.test", StateDir: t.TempDir(),
		Instances: []life.InstanceConfig{{Driver: modbusKind, Instance: semdriver.InstanceKey(cfg.Instance), Enabled: true, Config: cfg}}},
		runtime.HostOptions{}, factory)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := host.Close(context.Background()); err != nil {
			t.Error(err)
		}
	}()
	if err := host.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := host.WaitInitial(ctx); err != nil {
		t.Fatal(err)
	}
	var start mixedStart
	select {
	case start = <-factory.started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if start.err != nil {
		t.Fatal(start.err)
	}
	if endpoint.serial != serial {
		t.Fatalf("managed endpoint opened with %+v, want the recorded serial settings %+v", endpoint.serial, serial)
	}
	if endpoint.opens != 1 {
		t.Fatalf("serial opens = %d, want the single recorded open", endpoint.opens)
	}
	assertManagedGrowattRefresh(t, ctx, host, start.session, endpoint, 7)
	assertManagedGrowattRefresh(t, ctx, host, start.session, endpoint, 14)
	cut, err := start.session.SemanticInput().Capture(ctx, semdriver.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	matched := 0
	for _, snapshot := range cut.Snapshots {
		if len(snapshot.Facts) == 0 {
			continue
		}
		matched++
		for _, projection := range expected {
			compareGrowattRecordedTime(t, snapshot, projection)
		}
	}
	if matched != 1 {
		t.Fatalf("managed storage snapshots with facts = %d, want 1", matched)
	}
	if endpoint.reads != len(endpoint.windows) {
		t.Fatalf("timed reads changed serial acquisitions: got %d, want %d", endpoint.reads, len(endpoint.windows))
	}
}

func growattRecordedTimeInput(t *testing.T) (semdriver.Config, *recordedGrowattEndpoint, modbus.RTUSerialConfig, []growattRecordedPublicTime) {
	t.Helper()
	raw, err := os.ReadFile("replay/testdata/rs485-storage.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Config struct {
			UnitID   byte
			Baud     uint32
			DataBits uint8
			Parity   modbus.RTUParity
			StopBits uint8
		}
		Exchanges []struct {
			Name     string
			Request  string `json:"request_hex"`
			Response string `json:"response_hex"`
		}
		PublicTime []growattRecordedPublicTime `json:"public_time"`
	}
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	if len(fixture.PublicTime) != 2 || fixture.PublicTime[0].Read != "storage.Current" ||
		fixture.PublicTime[1].Read != "storage.CurrentAt" {
		t.Fatal("recorded timed storage cuts are missing")
	}
	endpoint := new(recordedGrowattEndpoint)
	for _, exchange := range fixture.Exchanges {
		if strings.HasPrefix(exchange.Name, "mcp_publish4/") {
			break
		}
		request, requestErr := hex.DecodeString(exchange.Request)
		response, responseErr := hex.DecodeString(exchange.Response)
		if requestErr != nil || responseErr != nil || len(request) != 8 || len(response) < 5 ||
			request[0] != fixture.Config.UnitID || response[0] != request[0] || request[1] != 3 || response[1] != 3 {
			t.Fatalf("invalid recorded read %s", exchange.Name)
		}
		count := int(binary.BigEndian.Uint16(request[4:6]))
		if len(response) != count*2+5 || int(response[2]) != count*2 {
			t.Fatalf("invalid recorded response length for %s", exchange.Name)
		}
		window := recordedGrowattWindow{Unit: request[0], Offset: binary.BigEndian.Uint16(request[2:4]), Words: make([]uint16, count)}
		for index := range window.Words {
			window.Words[index] = binary.BigEndian.Uint16(response[3+2*index:])
		}
		endpoint.windows = append(endpoint.windows, window)
	}
	cfg := growattTestConfig()
	var transport serialOperand
	if err := json.Unmarshal(cfg.Transport, &transport); err != nil {
		t.Fatal(err)
	}
	transport.Baud, transport.Parity, transport.StopBits = fixture.Config.Baud, fixture.Config.Parity, fixture.Config.StopBits
	cfg.Transport, err = json.Marshal(transport)
	if err != nil {
		t.Fatal(err)
	}
	var opts factoryOptions
	if err := json.Unmarshal(cfg.Options, &opts); err != nil {
		t.Fatal(err)
	}
	opts.Growatt.UnitID = fixture.Config.UnitID
	cfg.Options, err = json.Marshal(map[string]any{"growatt_bms_rs485": opts.Growatt})
	if err != nil {
		t.Fatal(err)
	}
	serial := modbus.RTUSerialConfig{
		Path: transport.SerialPath, Baud: fixture.Config.Baud, DataBits: fixture.Config.DataBits,
		Parity: fixture.Config.Parity, StopBits: fixture.Config.StopBits,
	}
	return cfg, endpoint, serial, fixture.PublicTime
}

func compareGrowattRecordedTime(t *testing.T, snapshot semreg.Snapshot, frozen growattRecordedPublicTime) {
	t.Helper()
	candidates := make(map[semreg.CandidateID]semreg.FactCandidate, len(frozen.Facts))
	var anchor semreg.FactCandidate
	for _, id := range frozen.Facts {
		matched := 0
		for _, fact := range snapshot.Facts {
			if fact.Key.FactID != id {
				continue
			}
			for _, candidate := range fact.Candidates {
				if len(candidates) == 0 {
					anchor = candidate
				}
				if candidate.Times.ReceivedAt != anchor.Times.ReceivedAt || candidate.Times.ReceiptMonotonic != anchor.Times.ReceiptMonotonic {
					t.Fatalf("%s: %s has a different receipt", frozen.Read, id)
				}
				candidates[candidate.CandidateID] = candidate
				matched++
			}
		}
		if matched != 1 {
			t.Fatalf("%s: found %d candidates for %s", frozen.Read, matched, id)
		}
	}
	wall := anchor.Times.ReceivedAt
	monotonic := anchor.Times.ReceiptMonotonic
	wallNS, wallErr := strconv.ParseInt(string(wall.UnixNanoseconds), 10, 64)
	monoNS, monoErr := strconv.ParseUint(string(monotonic.Nanoseconds), 10, 64)
	if wallErr != nil || monoErr != nil {
		t.Fatalf("%s: invalid receipt clocks: %v, %v", frozen.Read, wallErr, monoErr)
	}
	wall.UnixNanoseconds = semreg.Int64(strconv.FormatInt(wallNS+frozen.WallAgeNS, 10))
	monotonic.Nanoseconds = semreg.Uint64(strconv.FormatUint(monoNS+frozen.MonotonicAgeNS, 10))
	view, err := semreg.EvaluateSnapshot(snapshot, semreg.EvaluationContext{EvaluatedAt: wall, EvaluateMonotonic: monotonic})
	if err != nil {
		t.Fatalf("%s: %v", frozen.Read, err)
	}
	matched := 0
	for _, row := range view.Facts {
		candidate, selected := candidates[row.CandidateID]
		if !selected {
			continue
		}
		matched++
		if row.CandidateRevision != candidate.Revision || row.Freshness != frozen.Freshness || row.EffectiveAvailability != frozen.Availability {
			t.Errorf("%s %s: got revision %s, freshness %s, availability %s", frozen.Read, candidate.Key.FactID, row.CandidateRevision, row.Freshness, row.EffectiveAvailability)
		}
	}
	if matched != len(frozen.Facts) {
		t.Fatalf("%s: matched %d timed facts, want %d", frozen.Read, matched, len(frozen.Facts))
	}
}
