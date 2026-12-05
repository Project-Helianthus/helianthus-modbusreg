package replay

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	sem "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
)

type sunSpecInput struct {
	Unit         byte   `json:"unit_id"`
	Base         uint16 `json:"register_base"`
	Image        string `json:"chain_words_hex"`
	Incarnations []struct {
		Name, Epoch string
		Generation  int
		Polls       []sunSpecPoll
	}
}

type sunSpecPoll struct {
	Name    string
	Patches []struct {
		Index int
		Words string `json:"words_hex"`
	} `json:"patch_words"`
}

type registerExchange struct {
	Step     string `json:"step"`
	Unit     byte   `json:"unit"`
	Function byte   `json:"function"`
	Offset   uint16 `json:"offset"`
	Quantity uint16 `json:"quantity"`
}

func replaySunSpec(t *testing.T, fixture sessionFixture) replayOutput {
	var input sunSpecInput
	decodeReplay(t, fixture.Input, &input)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var result replayOutput
	previousBindings := make(map[sem.NativeBindingID]bool)
	for _, incarnation := range input.Incarnations {
		initial := mustHex(t, input.Image)
		images := make([][]byte, 0, len(incarnation.Polls))
		for _, poll := range incarnation.Polls {
			initial = slices.Clone(initial)
			for _, patch := range poll.Patches {
				copy(initial[2*patch.Index:], mustHex(t, patch.Words))
			}
			images = append(images, initial)
		}
		wire := &replayOutput{}
		var mu sync.Mutex
		var cycle int
		listener := replayTCP(t, func(peer net.Conn) error {
			for {
				header, pdu, err := readTCP(peer)
				if errors.Is(err, io.EOF) {
					return nil
				}
				if err != nil {
					return err
				}
				if len(pdu) != 5 || pdu[0] != 3 {
					return fmt.Errorf("unexpected SunSpec request %x", pdu)
				}
				offset, n := binary.BigEndian.Uint16(pdu[1:3]), binary.BigEndian.Uint16(pdu[3:5])
				if offset == input.Base {
					cycle++
				}
				start := 2 * (int(offset) - int(input.Base))
				end := start + 2*int(n)
				if cycle < 1 || cycle > len(images) || start < 0 || end > len(images[cycle-1]) || n == 0 || n > 125 {
					return fmt.Errorf("unexpected SunSpec read %x in cycle %d", pdu, cycle)
				}
				send := registerExchange{incarnation.Name + "/" + incarnation.Polls[cycle-1].Name, header[6], pdu[0], offset, n}
				words := images[cycle-1][start:end]
				if err := replyTCP(peer, header, append([]byte{pdu[0], byte(len(words))}, words...)); err != nil {
					return err
				}
				mu.Lock()
				wire.sends = append(wire.sends, send)
				wire.acquisitions = append(wire.acquisitions, struct {
					registerExchange
					Words string `json:"words_hex"`
				}{send, hex.EncodeToString(words)})
				mu.Unlock()
			}
		})
		options := map[string]any{"family": "sunspec", "label": "inverter", "units": []int{int(input.Unit)},
			"pv": map[string]any{"system": "pv", "freshness": replayFreshness()}}
		if len(incarnation.Polls) > 1 {
			options["pacing"] = tcpPacing(time.Second)
		}
		session, stop := startReplay(t, ctx, tcpConfig(t, listener, "inverter", options), incarnation.Epoch, incarnation.Generation)
		result.outcomes = append(result.outcomes, map[string]any{"step": incarnation.Name + "/start", "started": true})
		var factKeys []string
		for i, poll := range incarnation.Polls {
			batch := session.batch(t, ctx, i)
			if batch.SourceEpochID != sem.SourceEpochID(incarnation.Epoch) || batch.DriverGeneration != sem.Uint64(strconv.Itoa(incarnation.Generation)) {
				t.Fatalf("%s/%s: wrong generation stamp", incarnation.Name, poll.Name)
			}
			if i == 0 && len(previousBindings) > 0 {
				reused := false
				for _, binding := range batch.BindingUpserts {
					reused = reused || previousBindings[binding.BindingID]
				}
				result.outcomes = append(result.outcomes, map[string]any{"step": incarnation.Name + "/binding", "reused": reused})
			}
			values := batchFacts(t, session, batch, sunSpecFactKey)
			factKeys = sortedFactKeys(values)
			result.publications = append(result.publications, map[string]any{"step": incarnation.Name + "/" + poll.Name, "facts": values})
		}
		report := stop()
		result.outcomes = append(result.outcomes, map[string]any{"step": incarnation.Name + "/fence", "native_closed": report.Confirmed && report.Err == nil})
		result.withdrawals = append(result.withdrawals, map[string]any{"step": incarnation.Name + "/fence", "facts": factSet(session.retire(t, factKeys, sunSpecFactKey))})
		for _, batch := range session.batches {
			for _, binding := range batch.BindingUpserts {
				previousBindings[binding.BindingID] = true
			}
		}
		mu.Lock()
		result.sends = append(result.sends, wire.sends...)
		result.acquisitions = append(result.acquisitions, wire.acquisitions...)
		mu.Unlock()
	}
	return result
}

func mustHex(t *testing.T, text string) []byte {
	t.Helper()
	body, err := hex.DecodeString(text)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func sunSpecFactKey(fact sem.FactCandidate, resources map[sem.ResourceID]sem.Resource) string {
	key := string(fact.Key.FactID)
	for _, dimension := range fact.Key.Dimensions {
		switch dimension.ID {
		case "pv.dimension.phase":
			if dimension.Value.Text != nil {
				resource := resources[sem.ResourceID(*dimension.Value.Text)]
				if resource.Anchor.Slot != nil {
					key += "/" + *resource.Anchor.Slot
				}
			}
		case "pv.dimension.inverter", "pv.dimension.system":
		default:
			if dimension.Value.Text != nil {
				resource, ok := resources[sem.ResourceID(*dimension.Value.Text)]
				if ok && resource.Anchor.Slot != nil {
					key += "/" + *resource.Anchor.Slot
				} else {
					key += "/" + *dimension.Value.Text
				}
			}
			if dimension.Value.Symbol != nil {
				key += "/" + dimension.Value.Symbol.Token
			}
		}
	}
	return key
}
