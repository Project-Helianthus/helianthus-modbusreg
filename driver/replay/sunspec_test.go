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

	modbus "github.com/Project-Helianthus/helianthus-modbusreg/driver"
	sem "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	contract "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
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

type sunSpecWire struct {
	mu sync.Mutex
	replayOutput
}

func (w *sunSpecWire) reply(peer net.Conn, header [7]byte, send registerExchange, words []byte) error {
	w.mu.Lock()
	w.sends = append(w.sends, send)
	w.acquisitions = append(w.acquisitions, struct {
		registerExchange
		Words string `json:"words_hex"`
	}{send, hex.EncodeToString(words)})
	w.mu.Unlock()
	return replyTCP(peer, header, append([]byte{send.Function, byte(len(words))}, words...))
}

type sunSpecRecordingPeer struct {
	net.Conn
	onWrite func()
}

func (p sunSpecRecordingPeer) Write(data []byte) (int, error) {
	p.onWrite()
	return len(data), nil
}

func TestSunSpecRecordsExchangeBeforeWritingResponse(t *testing.T) {
	t.Parallel()
	var wire sunSpecWire
	send := registerExchange{Step: "poll", Unit: 1, Function: 3, Offset: 40000, Quantity: 1}
	peer := sunSpecRecordingPeer{onWrite: func() {
		wire.mu.Lock()
		defer wire.mu.Unlock()
		if len(wire.sends) != 1 || wire.sends[0] != send || len(wire.acquisitions) != 1 {
			t.Errorf("before response write: sends = %v, acquisitions = %v", wire.sends, wire.acquisitions)
		}
	}}
	if err := wire.reply(peer, [7]byte{}, send, []byte{0x12, 0x34}); err != nil {
		t.Fatal(err)
	}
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
		var wire sunSpecWire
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
				if err := wire.reply(peer, header, send, words); err != nil {
					return err
				}
			}
		})
		options := map[string]any{"family": "sunspec", "label": "inverter", "units": []int{int(input.Unit)},
			"pv": map[string]any{"system": "pv", "freshness": replayFreshness()}}
		if len(incarnation.Polls) > 1 {
			options["pacing"] = tcpPacing(time.Second)
		}
		session, stop := startSunSpecReplay(t, ctx, tcpConfig(t, listener, "inverter", options), incarnation.Epoch, incarnation.Generation, len(images))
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
		wire.mu.Lock()
		result.sends = append(result.sends, wire.sends...)
		result.acquisitions = append(result.acquisitions, wire.acquisitions...)
		wire.mu.Unlock()
	}
	return result
}

func startSunSpecReplay(t *testing.T, ctx context.Context, cfg contract.Config, epoch string, generation, polls int) (*replaySession, func() contract.CloseReport) {
	t.Helper()
	factory := new(modbus.Factory)
	plans, err := factory.Plan(cfg)
	if err != nil || len(plans) != 1 {
		t.Fatalf("plan: %d instances, %v", len(plans), err)
	}
	instance, err := factory.Construct(ctx, plans[0])
	if err != nil {
		t.Fatal(err)
	}
	session := &replaySession{
		scope:        contract.ResourceScope{Installation: "replay", Bridge: "replay-bridge", Driver: "modbusreg", Instance: contract.InstanceKey(cfg.Instance)},
		epoch:        sem.SourceEpochID(epoch),
		generation:   sem.Uint64(strconv.Itoa(generation)),
		capabilities: make(map[sem.CapabilityInstanceID]sem.CapabilityInstance),
		resources:    make(map[sem.ResourceID]sem.Resource),
		facts:        make(map[sem.CandidateID]sem.FactCandidate),
		readers:      make(map[contract.MemberKey]contract.NativeReader),
		methods:      make(map[contract.MemberID]contract.NativeMethod),
		published:    make(chan struct{}, 1),
	}
	stop := sync.OnceValue(func() contract.CloseReport {
		stopCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		session.mu.Lock()
		session.fenced = true
		session.mu.Unlock()
		return instance.Stop(stopCtx)
	})
	t.Cleanup(func() {
		if report := stop(); !report.Confirmed || report.Err != nil {
			t.Errorf("stop: %+v", report)
		}
	})
	target := &sunSpecReplaySession{replaySession: session, polls: polls, fence: instance.FenceWithdrawal}
	if err := instance.Start(ctx, target); err != nil {
		t.Fatal(err)
	}
	return session, stop
}

type sunSpecReplaySession struct {
	*replaySession
	polls int
	fence func()
}

func (s *sunSpecReplaySession) Publisher() contract.Publisher { return s }

func (s *sunSpecReplaySession) Begin(ctx context.Context) (contract.PublicationTransaction, error) {
	tx, err := s.replaySession.Begin(ctx)
	if err != nil {
		return nil, err
	}
	return sunSpecReplayTransaction{PublicationTransaction: tx, session: s}, nil
}

type sunSpecReplayTransaction struct {
	contract.PublicationTransaction
	session *sunSpecReplaySession
}

func (tx sunSpecReplayTransaction) Commit(ctx context.Context) error {
	if err := tx.PublicationTransaction.Commit(ctx); err != nil {
		return err
	}
	s := tx.session
	s.mu.Lock()
	defer s.mu.Unlock()
	// Fence on the publishing goroutine before it can return to the poll loop.
	// A single startup poll has no periodic acquisition to fence.
	if s.polls > 1 && len(s.batches) == s.polls {
		s.fence()
	}
	return nil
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
		case "pv.dimension.inverter", "pv.dimension.system", "equipment.dimension.unit":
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
