package replay

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	sem "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	contract "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

type rtuExchange struct {
	Name    string
	Request string `json:"request_hex"`
	Reply   string `json:"response_hex"`
}

type rtuInput struct {
	Config struct {
		UnitID                                           byte
		Baud                                             int
		Parity                                           string
		StopBits                                         int
		ResponseTimeout, MaxResponseDelay, MaxQuiescence time.Duration
	}
	Exchanges, Diagnostic []rtuExchange
	Steps                 []struct{ Name, Kind string }
}

type rtuObservation struct {
	output          replayOutput
	diagnosticCount int
	err             error
}

func replayRS485(t *testing.T, fixture sessionFixture) replayOutput {
	var input rtuInput
	decodeReplay(t, fixture.Input, &input)
	peer, serialPath := openReplayPTY(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	finished := make(chan rtuObservation, 1)
	go func() { finished <- serveRTU(peer, input.Exchanges, input.Diagnostic) }()
	config := input.Config
	transport := map[string]any{"serial_path": serialPath, "baud": config.Baud, "parity": config.Parity,
		"stop_bits": config.StopBits, "response_timeout": config.ResponseTimeout,
		"max_response_delay": config.MaxResponseDelay, "max_quiescence": config.MaxQuiescence}
	cfg := contract.Config{
		Instance: "storage", Enabled: true,
		Transport: replayJSON(t, transport),
		Options: replayJSON(t, map[string]any{"growatt_bms_rs485": map[string]any{
			"unit_id": config.UnitID, "battery": "battery", "system": "system", "freshness": replayFreshness()}}),
	}
	session, stop, err := tryStartReplay(t, ctx, cfg, "source-epoch-1", 1)
	if config.Parity == "even" && errors.Is(err, syscall.EINVAL) {
		t.Logf("PTY opener refused even parity (%v). Replaying the same RTU bytes with none.", err)
		transport["parity"] = "none"
		cfg.Transport = replayJSON(t, transport)
		session, stop, err = tryStartReplay(t, ctx, cfg, "source-epoch-1", 1)
	}
	if err != nil {
		t.Fatal(err)
	}
	call := session.methods["observe-growatt-storage"]
	if call == nil {
		t.Fatal("Growatt acquisition method is absent")
	}

	var out replayOutput
	out.outcomes = append(out.outcomes, map[string]any{"step": "runtime-start", "unit": config.UnitID, "configured_driver_generation": 1})
	var operatingID sem.CandidateID
	var lastTemperature sem.FactCandidate
	var index int
	for _, step := range input.Steps {
		switch step.Kind {
		case "publish", "mcp-call":
			if index > 0 {
				raw, err := call(ctx, []byte(`{}`))
				if err != nil {
					t.Fatalf("%s: %v", step.Name, err)
				}
				assertRTUSlices(t, step.Name, raw, input.Exchanges[index*4:(index+1)*4])
			}
			batch := session.batch(t, ctx, index)
			values := batchFacts(t, session, batch, storageFactKey)
			for _, fact := range batch.FactUpserts {
				if fact.Key.FactID == "storage.temperature.pack" {
					lastTemperature = fact
				}
				if fact.Key.FactID == "storage.status.operating" {
					if operatingID != "" && operatingID != fact.CandidateID {
						t.Fatalf("%s: operating candidate changed identity", step.Name)
					}
					operatingID = fact.CandidateID
				}
			}
			if step.Name == "publish3_soft_starting" {
				if len(batch.FactWithdrawals) != 1 || batch.FactWithdrawals[0] != operatingID || operatingID == "" {
					t.Fatalf("%s: withdrawals %v, want %s", step.Name, batch.FactWithdrawals, operatingID)
				}
				out.withdrawals = append(out.withdrawals, map[string]any{"step": step.Name, "fact": "storage.status.operating"})
			} else if len(batch.FactWithdrawals) != 0 {
				t.Fatalf("%s: unexpected withdrawals %v", step.Name, batch.FactWithdrawals)
			}
			out.publications = append(out.publications, map[string]any{"step": step.Name, "facts": values})
			if step.Kind == "publish" {
				out.outcomes = append(out.outcomes, map[string]any{"step": step.Name, "published": true})
			}
			index++
		case "retained-current", "current-at":
			assertRetainedStorageTemperature(t, session, step.Name, lastTemperature)
		default:
			t.Fatalf("unexpected RTU step %q", step.Kind)
		}
	}
	stop()
	var diagnosticCount int
	select {
	case wire := <-finished:
		if wire.err != nil {
			t.Fatal(wire.err)
		}
		out.sends, out.acquisitions = wire.output.sends, wire.output.acquisitions
		diagnosticCount = wire.diagnosticCount
		t.Logf("%d additional diagnostic requests and replies", diagnosticCount)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	out.outcomes = append(out.outcomes, map[string]any{"step": "end", "request_frames_written": len(out.sends),
		"unconsumed_scripted_exchanges": len(input.Exchanges) - (len(out.sends) - diagnosticCount)})
	return out
}

func assertRetainedStorageTemperature(t *testing.T, session *replaySession, step string, expected sem.FactCandidate) {
	t.Helper()
	// The driver publishes pack temperature as a fact. The detached native
	// namespace exposes separate diagnostic members.
	session.mu.Lock()
	defer session.mu.Unlock()
	got := session.facts[expected.CandidateID]
	if expected.CandidateID == "" || !reflect.DeepEqual(got, expected) {
		t.Fatalf("%s: retained pack temperature differs from the preceding publication", step)
	}
}

func storageFactKey(fact sem.FactCandidate, _ map[sem.ResourceID]sem.Resource) string {
	return string(fact.Key.FactID)
}

func TestRTUDiagnosticsAreObservationOnly(t *testing.T) {
	t.Parallel()
	for _, fixture := range loadSessions(t) {
		if fixture.Name != "rs485-storage-first-incarnation" {
			continue
		}
		var input rtuInput
		decodeReplay(t, fixture.Input, &input)
		var requests bytes.Buffer
		for _, exchange := range input.Exchanges[:4] {
			requests.Write(mustHex(t, exchange.Request))
		}
		requests.Write(mustHex(t, "07030070000185b7"))
		peer := struct {
			io.Reader
			io.Writer
		}{&requests, io.Discard}
		wire := serveRTU(peer, input.Exchanges[:4], input.Diagnostic[:1])
		if wire.err != nil {
			t.Fatal(wire.err)
		}
		frozen := replayOutput{}.classes(t)
		for _, class := range []string{"sends", "acquisitions"} {
			var rows []json.RawMessage
			decodeReplay(t, fixture.Expected[class], &rows)
			frozen[class] = replayJSON(t, rows[:4])
		}
		observed := wire.output.classes(t)
		reported, err := reportSessionDifferences(fixture.Name, frozen, observed, nil)
		want := []string{
			`/acquisitions/4: (absent) → {"after":4,"response_adu_hex":"07030200077186","step":"diagnostic/0070"}`,
			`/sends/4: (absent) → {"after":4,"request_adu_hex":"07030070000185b7","step":"diagnostic/0070"}`,
		}
		if err != nil || !slices.Equal(reported, want) {
			t.Fatalf("diagnostic send and acquisition: got %v, %v, want %v", reported, err, want)
		}
		if err := compareSession(fixture.Name, frozen, observed, nil); err == nil {
			t.Fatal("diagnostic differences established parity with the recording")
		}
		return
	}
	t.Fatal("missing RS-485 session")
}

func serveRTU(peer io.ReadWriter, exchanges, diagnostic []rtuExchange) (result rtuObservation) {
	var extraWire replayOutput
	for index, exchange := range exchanges {
		step := strings.ReplaceAll(strings.SplitN(exchange.Name, "/", 2)[0], "mcp_publish4", "mcp-publish4")
		got, err := exchangeRTU(peer, exchange)
		if err != nil {
			result.err = err
			return
		}
		result.output.sends = append(result.output.sends, map[string]any{"step": step, "request_adu_hex": got.Request})
		result.output.acquisitions = append(result.output.acquisitions, map[string]any{"step": step, "response_adu_hex": got.Reply})
		if (index+1)%4 == 0 {
			for _, window := range diagnostic {
				got, err := exchangeRTU(peer, window)
				if err != nil {
					result.err = err
					return
				}
				extraWire.sends = append(extraWire.sends, map[string]any{
					"after": index + 1, "step": got.Name, "request_adu_hex": got.Request,
				})
				extraWire.acquisitions = append(extraWire.acquisitions, map[string]any{
					"after": index + 1, "step": got.Name, "response_adu_hex": got.Reply,
				})
			}
		}
	}
	result.diagnosticCount = len(extraWire.sends)
	result.output.sends = append(result.output.sends, extraWire.sends...)
	result.output.acquisitions = append(result.output.acquisitions, extraWire.acquisitions...)
	return
}

func exchangeRTU(peer io.ReadWriter, exchange rtuExchange) (rtuExchange, error) {
	var frame [8]byte
	if _, err := io.ReadFull(peer, frame[:]); err != nil {
		return rtuExchange{}, fmt.Errorf("%s: %w", exchange.Name, err)
	}
	request := hex.EncodeToString(frame[:])
	if request != exchange.Request {
		return rtuExchange{}, fmt.Errorf("%s: expected %s, received %s", exchange.Name, exchange.Request, request)
	}
	reply, err := hex.DecodeString(exchange.Reply)
	if err != nil {
		return rtuExchange{}, err
	}
	if _, err := peer.Write(reply); err != nil {
		return rtuExchange{}, err
	}
	return rtuExchange{exchange.Name, request, hex.EncodeToString(reply)}, nil
}

func assertRTUSlices(t *testing.T, step string, raw []byte, exchanges []rtuExchange) {
	t.Helper()
	var native struct {
		UnitID    byte
		Profile   string
		Qualified bool
		Slices    []struct {
			Offset uint16
			Words  []uint16
		}
	}
	decodeReplay(t, raw, &native)
	if len(native.Slices) != len(exchanges) {
		t.Fatalf("%s: got %d native slices, want %d", step, len(native.Slices), len(exchanges))
	}
	for i, exchange := range exchanges {
		request, response := mustHex(t, exchange.Request), mustHex(t, exchange.Reply)
		if native.UnitID != response[0] {
			t.Errorf("%s: UnitID %d differs from base reply %d unit %d", step, native.UnitID, i, response[0])
		}
		offset := binary.BigEndian.Uint16(request[2:4])
		var words []uint16
		for data := response[3 : len(response)-2]; len(data) >= 2; data = data[2:] {
			words = append(words, binary.BigEndian.Uint16(data))
		}
		if native.Slices[i].Offset != offset || !slices.Equal(native.Slices[i].Words, words) {
			t.Fatalf("%s: slice %d: %+v, want offset %d and %v", step, i, native.Slices[i], offset, words)
		}
	}
	if native.Profile != "growatt.bms.rs485.1xsxxp.v2_02.readonly.v1" || !native.Qualified {
		t.Errorf("%s: Profile = %q, Qualified = %t", step, native.Profile, native.Qualified)
	}
}
