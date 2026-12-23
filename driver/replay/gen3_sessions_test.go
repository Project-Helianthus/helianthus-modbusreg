package replay

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	sem "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
)

type wallConnectorExchange struct {
	Request    string `json:"request_payload_hex"`
	RequestADU string `json:"request_adu_hex"`
	Reply      string `json:"response_payload_hex"`
	ReplyADU   string `json:"response_adu_hex"`
}

type wallConnectorCommand struct {
	Kind     string
	Amps     int32
	Seconds  int64
	Request  string `json:"request_payload_hex"`
	Recorded string `json:"recorded_request_payload_hex"`
	Reply    string `json:"response_payload_hex"`
	ReplyADU string `json:"response_adu_hex"`
	Set      wallConnectorExchange
	Readback wallConnectorExchange
}

type wallConnectorGeneration struct {
	Generation int
	Epoch      string `json:"source_epoch"`
	Commands   []wallConnectorCommand
}

type wallConnectorSession struct {
	Name, Endpoint, Version, EVSE, Connector string
	Node                                     byte
	Poll                                     wallConnectorExchange
	Generations                              []wallConnectorGeneration
}

type wallConnectorFixture struct {
	Read     wallConnectorExchange
	Sessions []wallConnectorSession
}

func readWallConnectorFixture(t *testing.T) wallConnectorFixture {
	t.Helper()
	var fixture wallConnectorFixture
	readFeedFixture(t, "testdata/gen3-persistent-setting.json", &fixture)
	if len(fixture.Sessions) != 2 || fixture.Sessions[0].Name != "gen3-managed-first-incarnation" ||
		fixture.Sessions[1].Name != "gen3-managed-generation-replacement" {
		t.Fatalf("recorded sessions: %+v", fixture.Sessions)
	}
	return fixture
}

// The fixture's first session commands what the reader's recorded first
// incarnation holds: the two stored currents and the 12 A limit for 600 s.
func TestWallConnectorFixtureCommandsTheRecordedValues(t *testing.T) {
	var recorded struct {
		Input struct {
			Steps []struct {
				Persistent *struct {
					Exchange             struct{ RequestPayload []byte }
					MaxOutputCurrentAmps int32
				}
				Provisional *struct {
					Set                 struct{ RequestPayload, RequestADU []byte }
					LimitCurrentMaxAmps int32
					LimitTimeoutSeconds int64
				}
			}
		}
	}
	readFeedFixture(t, "../evse/reader/testdata/tesla_owner_first_incarnation/donor_session.json", &recorded)
	want := []string{}
	for _, step := range recorded.Input.Steps {
		if p := step.Persistent; p != nil {
			want = append(want, fmt.Sprintf("stored %d %x", p.MaxOutputCurrentAmps, p.Exchange.RequestPayload))
		}
		if p := step.Provisional; p != nil {
			want = append(want, fmt.Sprintf("limit %d %d %x %s", p.LimitCurrentMaxAmps, p.LimitTimeoutSeconds, p.Set.RequestPayload,
				base64.StdEncoding.EncodeToString(p.Set.RequestADU)))
		}
	}
	got := []string{}
	for _, command := range readWallConnectorFixture(t).Sessions[0].Generations[0].Commands {
		if command.Kind == "limit" {
			got = append(got, fmt.Sprintf("limit %d %d %s %s", command.Amps, command.Seconds, command.Set.Request,
				base64.StdEncoding.EncodeToString(mustHex(t, command.Set.RequestADU))))
			continue
		}
		got = append(got, fmt.Sprintf("stored %d %s", command.Amps, command.Recorded))
	}
	if !slices.Equal(got, want) {
		t.Fatalf("commands = %v, want %v", got, want)
	}
}

// Both recorded sessions replay through the public factory against a simulated
// station that accepts only the expected frames in order.
func TestRecordedWallConnectorSessions(t *testing.T) {
	fixture := readWallConnectorFixture(t)
	for _, recorded := range fixture.Sessions {
		t.Run(recorded.Name, func(t *testing.T) {
			var previous []sem.FactCandidate
			for _, generation := range recorded.Generations {
				published := replayWallConnectorGeneration(t, fixture.Read, recorded, generation)
				// A successor publishes the same subject under its own binding.
				for _, before := range previous {
					if before.Key.FactID == published.Key.FactID && (replayJSONText(t, before.Key) != replayJSONText(t, published.Key) ||
						before.CandidateID == published.CandidateID) {
						t.Fatalf("successor publication %+v after %+v", published, before)
					}
				}
				previous = append(previous, published)
			}
		})
	}
}

func replayJSONText(t *testing.T, value any) string {
	t.Helper()
	return string(replayJSON(t, value))
}

func wallConnectorWire(t *testing.T, read wallConnectorExchange, recorded wallConnectorSession, commands []wallConnectorCommand) []rtuExchange {
	t.Helper()
	frame := func(payload string) string {
		return hex.EncodeToString(feedRTUFrame(append([]byte{recorded.Node, 100}, mustHex(t, payload)...)))
	}
	// A recorded frame is the frame of its recorded payload, played as recorded.
	recordedFrame := func(payload, adu string) string {
		if frame(payload) != adu {
			t.Fatalf("recorded frame %s does not carry %s", adu, payload)
		}
		return adu
	}
	wire := []rtuExchange{{Name: "poll", Request: frame(recorded.Poll.Request), Reply: frame(recorded.Poll.Reply)}}
	for _, command := range commands {
		if command.Kind == "limit" {
			for _, exchange := range []wallConnectorExchange{command.Set, command.Readback} {
				recordedFrame(exchange.Request, exchange.RequestADU)
				recordedFrame(exchange.Reply, exchange.ReplyADU)
			}
			wire = append(wire,
				rtuExchange{Name: "set", Request: command.Set.RequestADU, Reply: command.Set.ReplyADU},
				rtuExchange{Name: "readback", Request: command.Readback.RequestADU, Reply: command.Readback.ReplyADU})
			continue
		}
		wire = append(wire,
			rtuExchange{Name: "settings read", Request: frame(read.Request), Reply: frame(read.Reply)},
			rtuExchange{Name: "settings write", Request: frame(command.Request), Reply: recordedFrame(command.Reply, command.ReplyADU)})
	}
	return wire
}

// replayWallConnectorGeneration drives one driver generation and returns its
// last configured-current publication.
func replayWallConnectorGeneration(t *testing.T, read wallConnectorExchange, recorded wallConnectorSession, generation wallConnectorGeneration) sem.FactCandidate {
	t.Helper()
	peer, serialPath := openReplayPTY(t)
	// This bounds a replay that hangs; each step below waits for its own event.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	deadline, _ := ctx.Deadline()
	if err := peer.SetReadDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	wire := wallConnectorWire(t, read, recorded, generation.Commands)
	var position atomic.Int32
	done := make(chan error, 1)
	go func() { done <- serveChargerFeed(ctx, peer, wire, &position, 0) }()
	config := wallConnectorConfig(t, serialPath, recorded.Endpoint, recorded.Version, recorded.EVSE, recorded.Connector, recorded.Node)
	session, stop := startCommandReplay(t, ctx, config, generation.Epoch, generation.Generation, nil)
	session.batch(t, ctx, 0)
	assertWallConnectorAmps(t, session, "evse.limit.allocated_current", "12")
	assertWallConnectorAmps(t, session, "evse.limit.configured_current", "32")
	assertStoredCurrentIsNative(t, session)

	count := func() int { return int(position.Load()) }
	publications := func() int {
		session.mu.Lock()
		defer session.mu.Unlock()
		return len(session.batches)
	}
	var last wallConnectorInput
	for index, command := range generation.Commands {
		switch command.Kind {
		case "limit":
			replayWallConnectorLimit(t, ctx, session, command)
		case "stored_current":
			// A stored settings reply replaces the older t28 of the poll or of
			// the set.
			before, sends := publications(), count()
			last = wallConnectorInput{Amps: command.Amps, Identity: fmt.Sprintf("%s-%d", recorded.Name, index), Deadline: time.Now().Add(8 * time.Second)}
			reply := invokeStoredCurrent(t, ctx, session, last)
			want := feedRTUFrame(append([]byte{recorded.Node, 100}, mustHex(t, command.Request)...))
			if n := reply.Native; n.Outcome != "ack" || n.Comparison != "match" || !n.HasReturnedCurrent || n.ReturnedMaxOutputCurrentAmps != command.Amps ||
				!n.Executed || !n.Current || n.Duplicate || n.NoSend || reply.PublicationError != "" || !slices.Equal(reply.RequestADU, want) ||
				len(reply.ReadRequestADU) == 0 || n.Prerequisite.failed() || n.Receipt.failed() {
				t.Fatalf("stored current %d A: %+v", command.Amps, reply)
			}
			if count() != sends+2 || publications() != before+1 {
				t.Fatalf("stored current: %d exchanges and %d publications, want 2 and 1", count()-sends, publications()-before)
			}
			assertWallConnectorAmps(t, session, "evse.limit.configured_current", strconv.Itoa(int(command.Amps)))
			duplicate := invokeStoredCurrent(t, ctx, session, last)
			if !duplicate.Native.Duplicate || duplicate.Native.Executed || duplicate.Native.Current ||
				duplicate.Native.ReturnedMaxOutputCurrentAmps != command.Amps || count() != sends+2 || publications() != before+1 {
				t.Fatalf("repeated identity: %+v", duplicate)
			}
		default:
			t.Fatalf("unknown command %q", command.Kind)
		}
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if count() != len(wire) {
		t.Fatalf("station exchanges = %d, want %d", count(), len(wire))
	}
	batch := session.batch(t, ctx, publications()-1)
	if batch.DriverGeneration != sem.Uint64(strconv.Itoa(generation.Generation)) || batch.SourceEpochID != sem.SourceEpochID(generation.Epoch) {
		t.Fatalf("publication stamp %s/%s", batch.SourceEpochID, batch.DriverGeneration)
	}
	configured := wallConnectorFact(t, session, "evse.limit.configured_current")
	method := session.methods["configure_persistent_current"]
	if report := stop(); !report.Confirmed || report.Err != nil {
		t.Fatalf("stop: %+v", report)
	}
	// A fenced generation sends nothing.
	last.Identity, last.Deadline = "after-fence", time.Now().Add(time.Second)
	if _, err := method(ctx, replayJSON(t, last)); err == nil || count() != len(wire) {
		t.Fatalf("fenced write: %v", err)
	}
	assertNoSerialOutput(t, peer)
	return configured
}

func replayWallConnectorLimit(t *testing.T, ctx context.Context, session *commandReplay, command wallConnectorCommand) {
	t.Helper()
	amps := strconv.Itoa(int(command.Amps))
	owner := session.command(t, "evse.operation.set_allocated_current_with_expiry", "")
	dispatch := session.dispatch(t, owner.route, amps, "unit.ampere")
	// The t25 carries the whole seconds up to the end, a started second counted
	// as one.
	end := time.Now().Add(time.Duration(command.Seconds) * time.Second)
	dispatch.Request.Arguments = append(dispatch.Request.Arguments, sem.TypedField{ID: "evse.limit.allocated_current_expiry",
		Value: sem.Value{Kind: sem.ValueTime, Time: &sem.TimePoint{UnixNanoseconds: sem.Int64(strconv.FormatInt(end.UnixNano(), 10)), ClockID: "clock.utc", UncertaintyNS: "0"}}})
	checkReplayConfirmation(t, ctx, owner.executor, dispatch, amps, "unit.ampere")
	assertWallConnectorAmps(t, session, "evse.limit.allocated_current", amps)
	// The t28 of this set is newer than the stored settings reply before it.
	assertWallConnectorAmps(t, session, "evse.limit.configured_current", "32")
	expiry := wallConnectorFact(t, session, "evse.limit.allocated_current_expiry")
	at, atErr := strconv.ParseInt(string(expiry.Value.Time.UnixNanoseconds), 10, 64)
	acknowledged, ackErr := strconv.ParseInt(string(expiry.Times.ReceivedAt.UnixNanoseconds), 10, 64)
	if atErr != nil || ackErr != nil || at-acknowledged != int64(time.Duration(command.Seconds)*time.Second) {
		t.Fatalf("limit lifetime = %d, want %d s", at-acknowledged, command.Seconds)
	}
}

type wallConnectorInput struct {
	Amps     int32     `json:"max_output_current_amps"`
	Identity string    `json:"operation_identity"`
	Deadline time.Time `json:"deadline"`
}

type wallConnectorRecord struct {
	State                string
	HasExceptionStatus   bool
	HasApplicationStatus bool
}

func (r wallConnectorRecord) failed() bool {
	return r.State != "ack" || r.HasExceptionStatus || r.HasApplicationStatus
}

type wallConnectorReply struct {
	Native struct {
		Outcome, Comparison, Reason          string
		ReturnedMaxOutputCurrentAmps         int32
		HasReturnedCurrent                   bool
		Executed, Duplicate, Current, NoSend bool
		Prerequisite, Receipt                wallConnectorRecord
	} `json:"native"`
	ReadRequestADU   []byte `json:"read_request_adu"`
	RequestADU       []byte `json:"request_adu"`
	PublicationError string `json:"publication_error"`
}

func invokeStoredCurrent(t *testing.T, ctx context.Context, session *commandReplay, input wallConnectorInput) wallConnectorReply {
	t.Helper()
	raw, err := session.methods["configure_persistent_current"](ctx, replayJSON(t, input))
	if err != nil {
		t.Fatal(err)
	}
	var reply wallConnectorReply
	decodeReplay(t, raw, &reply)
	return reply
}

// The write is a native method of the instance; no operation of the graph
// stands for it.
func assertStoredCurrentIsNative(t *testing.T, session *commandReplay) {
	t.Helper()
	session.mu.Lock()
	defer session.mu.Unlock()
	if session.methods["configure_persistent_current"] == nil {
		t.Fatal("the persistent setting registered no native method")
	}
	shared := []sem.DefinitionID{"evse.operation.set_allocated_current", "evse.operation.set_allocated_current_with_expiry", "evse.operation.set_supply"}
	for _, registered := range session.executors {
		if !slices.Contains(shared, registered.route.Operation.ID) {
			t.Fatalf("unexpected shared operation %s", registered.route.Operation.ID)
		}
	}
}

func wallConnectorFact(t *testing.T, session *commandReplay, element sem.DefinitionID) sem.FactCandidate {
	t.Helper()
	session.mu.Lock()
	defer session.mu.Unlock()
	var found []sem.FactCandidate
	for _, fact := range session.facts {
		if fact.Key.FactID == element && fact.Value != nil {
			found = append(found, fact)
		}
	}
	if len(found) != 1 {
		t.Fatalf("%s: %d published values", element, len(found))
	}
	return found[0]
}

func assertWallConnectorAmps(t *testing.T, session *commandReplay, element sem.DefinitionID, amps string) {
	t.Helper()
	assertFeedQuantity(t, wallConnectorFact(t, session, element), "unit.ampere", amps)
}
