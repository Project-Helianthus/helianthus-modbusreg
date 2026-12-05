package replay

import (
	"context"
	"encoding/hex"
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

func replayHuawei(t *testing.T, fixture sessionFixture, changeCounter bool) (replayOutput, []difference) {
	t.Helper()
	var input huaweiInput
	decodeReplay(t, fixture.Input, &input)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var result, extraWire replayOutput
	var mu sync.Mutex
	var index, additional int
	if changeCounter {
		input.Exchanges = loggerCounterChange(t, input.Exchanges)
		// The changed guard returns before the second cycle's monitoring reads.
		input.Additional = slices.DeleteFunc(input.Additional, func(exchange huaweiAdditionalExchange) bool {
			return exchange.After >= len(input.Exchanges)
		})
	} else if fixture.Name == "logger-tcp" {
		input.Additional = append(input.Additional, loggerContinuation(input)...)
	}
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
			isAdditional := additional < len(input.Additional) && input.Additional[additional].After == index
			if !isAdditional && index == len(input.Exchanges) {
				mu.Unlock()
				return fmt.Errorf("%s unexpected exchange after recorded sequence: unit %d PDU %s", fixture.Name, wire.Unit, wire.PDU)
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
					fixture.Name, index, expected.Unit, expected.PDU, wire.Unit, wire.PDU)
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

	cfg := tcpConfig(t, listener, fixture.Name, map[string]any{"family": input.Family, "label": input.Label,
		"units": input.Units, "pacing": tcpPacing(time.Second),
		"pv": map[string]any{"system": "pv", "freshness": replayFreshness()}})
	session, stop := startReplay(t, ctx, cfg, "epoch:huawei", 1)
	var expectedBatches int
	if fixture.Name == "dongle-tcp" {
		expectedBatches = 3
		recordHuaweiRefreshes(t, ctx, session, &result, []string{
			"refresh-identification", "refresh-guard-held", "refresh-child-timeout",
		}, false)
	} else {
		expectedBatches = 2
		recordHuaweiRefreshes(t, ctx, session, &result, []string{
			"refresh-identification", "refresh-guard-held-child-timeout",
		}, changeCounter)
		if !changeCounter {
			expectedBatches = 7
			recordLoggerContinuation(t, ctx, session, &result)
		}
	}
	if report := stop(); !report.Confirmed || report.Err != nil {
		t.Fatalf("stop: %+v", report)
	}
	if got := len(session.batches); got != expectedBatches {
		t.Errorf("committed %d Huawei publication batches, want %d", got, expectedBatches)
	}
	if changeCounter {
		checkLoggerCounterChange(t, session)
	}
	mu.Lock()
	defer mu.Unlock()
	wantExchanges := len(input.Exchanges)
	if index != wantExchanges {
		t.Errorf("matched %d/%d selected recorded exchanges", index, wantExchanges)
	}
	if additional != len(input.Additional) {
		t.Errorf("matched %d/%d additional wire exchanges", additional, len(input.Additional))
	}
	t.Logf("%d recorded exchanges and %d ordered additional exchanges matched", index, additional)

	gaps := huaweiWireGaps(t, fixture.Name, wantExchanges, input.Additional)
	result.sends = append(result.sends, extraWire.sends...)
	result.acquisitions = append(result.acquisitions, extraWire.acquisitions...)
	return result, gaps
}

func loggerCounterChange(t *testing.T, exchanges []huaweiExchange) []huaweiExchange {
	t.Helper()
	for index, exchange := range exchanges {
		if exchange.Step == "refresh-guard-held-child-timeout" {
			exchange.Step = "guard-changed"
			exchange.Reply = "03020008"
			return append(exchanges[:index:index], exchange)
		}
	}
	t.Fatal("logger refresh guard is missing")
	return nil
}

func recordHuaweiRefreshes(t *testing.T, ctx context.Context, session *replaySession, result *replayOutput, steps []string, changeCounter bool) {
	t.Helper()
	var prior map[sem.CandidateID]sem.FactCandidate
	for i, step := range steps {
		native := waitHuaweiCycle(t, ctx, session, i+1)
		if changeCounter && i == 1 {
			if native.Outcome != "INCOMPLETE" || native.Reason != "guard_changed" {
				t.Fatalf("changed counter cycle: %+v", native)
			}
			for _, unit := range []byte{1, 2} {
				want := huaweiChild{UnitID: unit, Evidence: "STALE", Reason: "listing_unconfirmed"}
				if !slices.Contains(native.Children, want) {
					t.Fatalf("changed counter cycle did not retain unit %d: %+v", unit, native.Children)
				}
			}
			batch := session.batch(t, ctx, i)
			checkRetainedReceipts(t, batch.FactUpserts, prior, true)
			return
		}
		batch := session.batch(t, ctx, i)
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

func checkLoggerCounterChange(t *testing.T, session *replaySession) {
	t.Helper()
	for _, batch := range session.batches {
		if len(batch.FactWithdrawals) != 0 {
			t.Fatalf("changed counter withdrew %v", batch.FactWithdrawals)
		}
	}
	units := map[string]bool{}
	for _, fact := range session.facts {
		unit, _, _ := strings.Cut(huaweiFactKey(fact, session.resources), "/")
		units[unit] = true
	}
	if !units["1"] || !units["2"] {
		t.Fatalf("changed counter lost a child publication: %v", units)
	}
	t.Log("changed listing counter retained both children without withdrawal")
}

func TestLoggerCounterChangeRetainsChildren(t *testing.T) {
	t.Parallel()
	for _, fixture := range loadSessions(t) {
		if fixture.Name == "logger-tcp" {
			replayHuawei(t, fixture, true)
			return
		}
	}
	t.Fatal("missing logger session")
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

func huaweiWireGaps(t *testing.T, name string, recorded int, script []huaweiAdditionalExchange) []difference {
	t.Helper()
	var gaps []difference
	for i, wire := range script {
		gaps = append(gaps,
			difference{name, fmt.Sprintf("/sends/%d", recorded+i), nil, replayJSON(t, struct {
				After int    `json:"after"`
				Step  string `json:"step"`
				Unit  byte   `json:"unit"`
				PDU   string `json:"pdu_hex"`
			}{wire.After, wire.Step, wire.Unit, wire.PDU})},
			difference{name, fmt.Sprintf("/acquisitions/%d", recorded+i), nil, replayJSON(t, struct {
				After    int    `json:"after"`
				Step     string `json:"step"`
				Unit     byte   `json:"unit"`
				Answered bool   `json:"answered"`
				PDU      string `json:"response_pdu_hex"`
			}{wire.After, wire.Step, wire.Unit, wire.Reply != "", wire.Reply})},
		)
	}
	return gaps
}

func TestHuaweiAdditionalExchangesCompared(t *testing.T) {
	t.Parallel()
	const name = "logger-tcp"
	wire := huaweiAdditionalExchange{After: 0, huaweiExchange: huaweiExchange{
		Step: "restore-child", Unit: 2, PDU: "037d000010", Reply: "8302",
	}}
	frozen := replayOutput{}.classes(t)
	gaps := huaweiWireGaps(t, name, 0, []huaweiAdditionalExchange{wire})
	if _, err := compareWithGaps(name, frozen, frozen, nil, gaps); err == nil {
		t.Fatal("omitting the supplemental exchange passed comparison")
	}

	var observed replayOutput
	recordAdditionalHuawei(&observed, wire)
	reported, err := compareWithGaps(name, frozen, observed.classes(t), nil, gaps)
	if err != nil || len(reported) != 2 {
		t.Fatalf("reporting supplemental send and acquisition: %v, %v", reported, err)
	}
	observed = replayOutput{}
	wire.Reply = "8303"
	recordAdditionalHuawei(&observed, wire)
	if _, err := compareWithGaps(name, frozen, observed.classes(t), nil, gaps); err == nil ||
		!strings.Contains(err.Error(), "/acquisitions/0") {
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
