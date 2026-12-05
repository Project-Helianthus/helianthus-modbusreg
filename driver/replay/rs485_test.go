package replay

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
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
	output     replayOutput
	diagnostic []rtuExchange
	err        error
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
			// A detached contract member is available here without an RTU send.
			read := session.reader("temperature_celsius")
			if read == nil {
				t.Fatal("temperature_celsius is absent from the detached namespace")
			}
			if _, err := read(ctx); err != nil {
				t.Fatal(err)
			}
		default:
			t.Fatalf("unexpected RTU step %q", step.Kind)
		}
	}
	stop()
	select {
	case wire := <-finished:
		if wire.err != nil {
			t.Fatal(wire.err)
		}
		out.sends, out.acquisitions = wire.output.sends, wire.output.acquisitions
		t.Logf("%d additional diagnostic requests and replies", len(wire.diagnostic))
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	out.outcomes = append(out.outcomes, map[string]any{"step": "end", "request_frames_written": len(out.sends),
		"unconsumed_scripted_exchanges": len(input.Exchanges) - len(out.sends)})
	return out
}

func storageFactKey(fact sem.FactCandidate, _ map[sem.ResourceID]sem.Resource) string {
	return string(fact.Key.FactID)
}

func serveRTU(peer *os.File, exchanges, diagnostic []rtuExchange) (result rtuObservation) {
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
				result.diagnostic = append(result.diagnostic, got)
			}
		}
	}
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
		Slices []struct {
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
		offset := binary.BigEndian.Uint16(request[2:4])
		var words []uint16
		for data := response[3 : len(response)-2]; len(data) >= 2; data = data[2:] {
			words = append(words, binary.BigEndian.Uint16(data))
		}
		if native.Slices[i].Offset != offset || !slices.Equal(native.Slices[i].Words, words) {
			t.Fatalf("%s: slice %d: %+v, want offset %d and %v", step, i, native.Slices[i], offset, words)
		}
	}
}
