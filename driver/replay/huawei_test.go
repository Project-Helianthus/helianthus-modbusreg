package replay

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	sem "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
)

type huaweiExchange struct {
	Step  string `json:"step"`
	Unit  byte   `json:"unit"`
	PDU   string `json:"pdu_hex"`
	Reply string `json:"response_pdu_hex"`
}

type huaweiAdditionalExchange struct {
	After int
	huaweiExchange
}

type huaweiInput struct {
	Family, Label string
	Units         []int
	Exchanges     []huaweiExchange
	Additional    []huaweiAdditionalExchange
}

type huaweiChild struct {
	UnitID           byte
	Evidence, Reason string
}

type huaweiCycle struct {
	Cycle           int
	Outcome, Reason string
	Children        []huaweiChild
}

func checkHuaweiWireRecording(t *testing.T, fixture sessionFixture, exchanges []huaweiExchange) error {
	t.Helper()
	var wire replayOutput
	for _, exchange := range exchanges {
		recordHuawei(&wire, exchange)
	}
	frozen := replayOutput{}.classes(t)
	frozen["sends"] = fixture.Expected["sends"]
	frozen["acquisitions"] = fixture.Expected["acquisitions"]
	return compareSession(fixture.Name, frozen, wire.classes(t), nil)
}

func recordedHuaweiInput(t *testing.T, fixture sessionFixture) huaweiInput {
	t.Helper()
	var input huaweiInput
	decodeReplay(t, fixture.Input, &input)
	if err := checkHuaweiWireRecording(t, fixture, input.Exchanges); err != nil {
		t.Fatal(err)
	}
	return input
}

type huaweiRun int

const (
	huaweiRecorded huaweiRun = iota
	huaweiStartupWire
	huaweiDriven
)

const dongleStartupExchanges = 18

func compareDongleStartupPositions(t *testing.T, expected, observed map[string]json.RawMessage) {
	t.Helper()
	for _, class := range []string{"sends", "acquisitions"} {
		var frozen, actual []json.RawMessage
		decodeReplay(t, expected[class], &frozen)
		decodeReplay(t, observed[class], &actual)
		// Keep supplemental rows after the whole recorded sequence so they
		// cannot occupy the positions of skipped recorded exchanges.
		expected[class] = replayJSON(t, huaweiWirePositions(frozen, len(frozen), len(frozen)))
		observed[class] = replayJSON(t, huaweiWirePositions(actual, dongleStartupExchanges, len(frozen)))
	}
}

// recordedStringIdentity moves the recorded string readings to the identity of
// a string: the recording holds them as DC inputs, and their native index names
// a string. The values stay as recorded.
func recordedStringIdentity(t *testing.T, expected map[string]json.RawMessage) {
	t.Helper()
	var publications []map[string]json.RawMessage
	decodeReplay(t, expected["publications"], &publications)
	rename := strings.NewReplacer(
		"/pv.dc.voltage/resource.dc_input:", "/pv.string.voltage/resource.pv_string:",
		"/pv.dc.current/resource.dc_input:", "/pv.string.current/resource.pv_string:")
	for _, publication := range publications {
		if publication["facts"] == nil {
			continue
		}
		var recorded map[string]json.RawMessage
		decodeReplay(t, publication["facts"], &recorded)
		facts := make(map[string]json.RawMessage, len(recorded))
		for key, value := range recorded {
			facts[rename.Replace(key)] = value
		}
		publication["facts"] = replayJSON(t, facts)
	}
	expected["publications"] = replayJSON(t, publications)
}

func huaweiWirePositions(rows []json.RawMessage, prefix, recorded int) map[int]json.RawMessage {
	positions := make(map[int]json.RawMessage, len(rows))
	for index, row := range rows {
		position := index
		if index >= prefix {
			position += recorded - prefix
		}
		positions[position] = row
	}
	return positions
}

func runHuaweiReplay(t *testing.T, name string, input huaweiInput, run huaweiRun) replayOutput {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var result, extraWire replayOutput
	var mu sync.Mutex
	var index, additional int
	startupReached := false
	listener := replayTCP(t, func(peer net.Conn) (serveErr error) {
		defer func() {
			if serveErr != nil {
				cancel()
			}
		}()
		for {
			header, pdu, err := readTCP(peer)
			if errors.Is(err, io.EOF) {
				return nil
			}
			if err != nil {
				return err
			}
			wire := huaweiExchange{Unit: header[6], PDU: hex.EncodeToString(pdu)}
			mu.Lock()
			if run == huaweiStartupWire && index == dongleStartupExchanges {
				// Arrival of the next request confirms the last selected reply
				// was consumed. End startup before answering the next window.
				startupReached = true
				mu.Unlock()
				cancel()
				return nil
			}
			isAdditional := additional < len(input.Additional) && input.Additional[additional].After == index
			if !isAdditional && index == len(input.Exchanges) {
				mu.Unlock()
				return fmt.Errorf("%s unexpected exchange after recorded sequence: unit %d PDU %s", name, wire.Unit, wire.PDU)
			}
			var expected huaweiExchange
			if isAdditional {
				expected = input.Additional[additional].huaweiExchange
			} else {
				expected = input.Exchanges[index]
			}
			if wire.Unit != expected.Unit || wire.PDU != expected.PDU {
				mu.Unlock()
				return fmt.Errorf("%s exchange %d: want unit %d PDU %s, got unit %d PDU %s",
					name, index, expected.Unit, expected.PDU, wire.Unit, wire.PDU)
			}
			wire.Step, wire.Reply = expected.Step, expected.Reply
			if isAdditional {
				recordAdditionalHuawei(&extraWire, huaweiAdditionalExchange{After: index, huaweiExchange: wire})
				additional++
			} else {
				index++
				recordHuawei(&result, wire)
			}
			mu.Unlock()
			if wire.Reply == "" {
				continue
			}
			reply, err := hex.DecodeString(wire.Reply)
			if err != nil {
				return err
			}
			if err := replyTCP(peer, header, reply); err != nil {
				return err
			}
		}
	})

	cfg := tcpConfig(t, listener, name, map[string]any{"family": input.Family, "label": input.Label,
		"units": input.Units, "pacing": tcpPacing(time.Second),
		"pv": map[string]any{"system": "pv", "freshness": replayFreshness()}})
	if run == huaweiStartupWire {
		session, _, err := tryStartReplay(t, ctx, cfg, "epoch:huawei", 1)
		mu.Lock()
		defer mu.Unlock()
		if !startupReached || !errors.Is(err, context.Canceled) {
			t.Fatalf("startup wire cut: matched %d exchanges, stopped with %v", index, err)
		}
		if len(session.batches) != 0 || session.reader("last-cycle") != nil {
			t.Fatal("startup wire cut unexpectedly completed an identification cycle")
		}
		result.sends = append(result.sends, extraWire.sends...)
		result.acquisitions = append(result.acquisitions, extraWire.acquisitions...)
		t.Logf("default reached startup wire exchange %d of %d (+%d supplemental); identification publication, guard-held and child-timeout cycles not reached in the default run",
			index, len(input.Exchanges), additional)
		return result
	}

	session, stop := startReplay(t, ctx, cfg, "epoch:huawei", 1)
	var steps []string
	for _, exchange := range input.Exchanges {
		if len(steps) == 0 || steps[len(steps)-1] != exchange.Step {
			steps = append(steps, exchange.Step)
		}
	}
	recordHuaweiRefreshes(t, ctx, session, &result, steps, run)
	if report := stop(); !report.Confirmed || report.Err != nil {
		t.Fatalf("stop: %+v", report)
	}
	if got := len(photovoltaicBatches(session.batches)); got != len(steps) {
		t.Errorf("committed %d Huawei publication batches, want %d", got, len(steps))
	}
	if run == huaweiDriven {
		checkLoggerCounterChange(t, session)
	}
	mu.Lock()
	defer mu.Unlock()
	wantExchanges := len(input.Exchanges)
	if index != wantExchanges {
		t.Errorf("matched %d/%d selected exchanges", index, wantExchanges)
	}
	if additional != len(input.Additional) {
		t.Errorf("matched %d/%d additional wire exchanges", additional, len(input.Additional))
	}
	if run == huaweiDriven {
		t.Logf("driven logger counter-change scenario matched %d exchanges including warmup, plus %d supplemental exchanges", index, additional)
	} else {
		t.Logf("%d recorded exchanges and %d ordered additional exchanges matched", index, additional)
	}

	result.sends = append(result.sends, extraWire.sends...)
	result.acquisitions = append(result.acquisitions, extraWire.acquisitions...)
	return result
}

func recordHuaweiRefreshes(t *testing.T, ctx context.Context, session *replaySession, result *replayOutput, steps []string, run huaweiRun) {
	t.Helper()
	var prior map[sem.CandidateID]sem.FactCandidate
	for i, step := range steps {
		native := waitHuaweiCycle(t, ctx, session, i+1)
		batch := photovoltaicBatch(t, ctx, session, i)
		if run == huaweiDriven && i == 1 {
			recordLoggerCounterChange(t, result, session, batch, prior, native, step)
			return
		}
		result.outcomes = append(result.outcomes, map[string]any{"step": step, "cycle": native})
		values := batchFacts(t, session, batch, huaweiFactKey)
		result.publications = append(result.publications, map[string]any{"step": "publish-" + strings.TrimPrefix(step, "refresh-"), "facts": values})
		prior = checkRetainedReceipts(t, batch.FactUpserts, prior, strings.HasSuffix(step, "timeout"))
		if len(batch.FactWithdrawals) > 0 {
			result.withdrawals = append(result.withdrawals, map[string]any{"step": step, "count": len(batch.FactWithdrawals)})
		}
		t.Logf("%s: %s %s, %d published candidates", step, native.Outcome, native.Reason, len(batch.FactUpserts))
	}
}

// photovoltaicBatches lists the batches of the PV publisher. The replayed
// endpoint holds only a pv block, so its batteries and meters are published as
// well, each in batches of their own.
func photovoltaicBatches(batches []sem.PublicationBatch) []sem.PublicationBatch {
	return slices.DeleteFunc(slices.Clone(batches), func(batch sem.PublicationBatch) bool {
		return slices.ContainsFunc(batch.FactUpserts, func(fact sem.FactCandidate) bool {
			id := string(fact.CandidateID)
			return strings.HasPrefix(id, "candidate:modbus.huawei-meter:") || strings.HasPrefix(id, "candidate:modbus-storage:")
		})
	})
}

func photovoltaicBatch(t *testing.T, ctx context.Context, session *replaySession, index int) sem.PublicationBatch {
	t.Helper()
	for next := 0; ; next++ {
		batch := session.batch(t, ctx, next)
		if len(photovoltaicBatches([]sem.PublicationBatch{batch})) == 0 {
			continue
		}
		if index == 0 {
			return batch
		}
		index--
	}
}

func waitHuaweiCycle(t *testing.T, ctx context.Context, session *replaySession, cycle int) huaweiCycle {
	t.Helper()
	read := session.reader("last-cycle")
	if read == nil {
		t.Fatal("missing last-cycle native member")
	}
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		raw, err := read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var native huaweiCycle
		decodeReplay(t, raw, &native)
		if native.Cycle >= cycle {
			if native.Cycle != cycle {
				t.Fatalf("last-cycle advanced to %d before observing cycle %d", native.Cycle, cycle)
			}
			return native
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			t.Fatalf("waiting for native cycle %d: %v", cycle, ctx.Err())
		}
	}
}

func recordHuawei(result *replayOutput, wire huaweiExchange) {
	result.sends = append(result.sends, map[string]any{"step": wire.Step, "unit": wire.Unit, "pdu_hex": wire.PDU})
	result.acquisitions = append(result.acquisitions, map[string]any{"step": wire.Step, "unit": wire.Unit,
		"answered": wire.Reply != "", "response_pdu_hex": wire.Reply})
}

// Supplemental exchanges carry their position among the frozen exchanges so
// the comparison can preserve both the frozen row indexes and wire order.
func recordAdditionalHuawei(result *replayOutput, wire huaweiAdditionalExchange) {
	result.sends = append(result.sends, map[string]any{
		"after": wire.After, "step": wire.Step, "unit": wire.Unit, "pdu_hex": wire.PDU,
	})
	result.acquisitions = append(result.acquisitions, map[string]any{
		"after": wire.After, "step": wire.Step, "unit": wire.Unit,
		"answered": wire.Reply != "", "response_pdu_hex": wire.Reply,
	})
}

func TestHuaweiAdditionalExchangesCompared(t *testing.T) {
	t.Parallel()
	const name = "logger-tcp"
	wire := huaweiAdditionalExchange{After: 0, huaweiExchange: huaweiExchange{
		Step: "restore-child", Unit: 2, PDU: "037d000010", Reply: "8302",
	}}
	frozen := replayOutput{}.classes(t)
	expected := replayOutput{}.classes(t)
	expected["sends"] = []byte(`[{"after":0,"pdu_hex":"037d000010","step":"restore-child","unit":2}]`)
	expected["acquisitions"] = []byte(`[{"after":0,"answered":true,"response_pdu_hex":"8302","step":"restore-child","unit":2}]`)
	if err := compareSession(name, expected, frozen, nil); err == nil {
		t.Fatal("omitting the supplemental exchange passed comparison")
	}

	var observed replayOutput
	recordAdditionalHuawei(&observed, wire)
	if err := compareSession(name, expected, observed.classes(t), nil); err != nil {
		t.Fatal(err)
	}
	reported, err := reportSessionDifferences(name, frozen, observed.classes(t), nil)
	want := []string{
		`/acquisitions/0: (absent) → {"after":0,"answered":true,"response_pdu_hex":"8302","step":"restore-child","unit":2}`,
		`/sends/0: (absent) → {"after":0,"pdu_hex":"037d000010","step":"restore-child","unit":2}`,
	}
	if err != nil || !slices.Equal(reported, want) {
		t.Fatalf("reporting supplemental send and acquisition: %v, %v", reported, err)
	}
	if err := compareSession(name, frozen, observed.classes(t), nil); err == nil {
		t.Fatal("supplemental exchanges established parity with the recording")
	}
	observed = replayOutput{}
	wire.Reply = "8303"
	recordAdditionalHuawei(&observed, wire)
	if err := compareSession(name, expected, observed.classes(t), nil); err == nil ||
		!strings.Contains(err.Error(), "/acquisitions/0/response_pdu_hex") {
		t.Fatalf("changed supplemental response passed comparison: %v", err)
	}
}

func huaweiFactKey(fact sem.FactCandidate, resources map[sem.ResourceID]sem.Resource) string {
	for _, dim := range fact.Key.Dimensions {
		if dim.Value.Text == nil {
			continue
		}
		resource := resources[sem.ResourceID(*dim.Value.Text)]
		if resource.Anchor.Slot == nil {
			continue
		}
		slot := *resource.Anchor.Slot
		owner := slot
		if resource.Anchor.Parent != nil {
			parent := resources[*resource.Anchor.Parent]
			if parent.Anchor.Slot != nil {
				owner = *parent.Anchor.Slot
			}
		}
		_, unit, _ := strings.Cut(owner, "/")
		unit, _, _ = strings.Cut(unit, "#")
		if _, suffix, found := strings.Cut(slot, "/"); found && resource.Anchor.Parent == nil {
			slot = suffix
		}
		if unit == "" {
			unit = "plant"
		}
		return unit + "/" + string(fact.Key.FactID) + "/" + string(resource.Kind) + ":" + slot
	}
	return string(fact.Key.FactID)
}

func checkRetainedReceipts(t *testing.T, facts []sem.FactCandidate, previous map[sem.CandidateID]sem.FactCandidate, wantRetained bool) map[sem.CandidateID]sem.FactCandidate {
	t.Helper()
	next := make(map[sem.CandidateID]sem.FactCandidate)
	retained := 0
	for _, fact := range facts {
		next[fact.CandidateID] = fact
		if fact.Quality.Freshness != "stale" {
			continue
		}
		retained++
		if old, ok := previous[fact.CandidateID]; !ok || fact.Times.ReceivedAt != old.Times.ReceivedAt ||
			fact.Times.ReceiptMonotonic != old.Times.ReceiptMonotonic || !reflect.DeepEqual(fact.Value, old.Value) ||
			!reflect.DeepEqual(fact.Evidence, old.Evidence) {
			t.Errorf("stale %s changed retained value, evidence or receipt: before %+v after %+v",
				fact.Key.FactID, old.Times.ReceivedAt, fact.Times.ReceivedAt)
		}
	}
	if wantRetained && retained == 0 {
		t.Error("timeout produced no retained candidates")
	}
	return next
}
