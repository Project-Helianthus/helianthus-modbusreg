package replay

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	modbus "github.com/Project-Helianthus/helianthus-modbusreg/driver"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/life"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

type sunSpecReplayRead struct {
	Step             string
	Unit, Function   byte
	Offset, Quantity uint16
	Words            string `json:"words_hex"`
}

type sunSpecReplayInput struct {
	Unit  byte   `json:"unit_id"`
	Base  uint16 `json:"register_base"`
	Chain string `json:"chain_words_hex"`
}

type sunSpecReplaySession struct {
	Name  string
	Input struct {
		sunSpecReplayInput
		Incarnations []sunSpecReplayIncarnation
	}
	Acquisitions, Sends []sunSpecReplayRead
	Publications        map[string][]sunSpecRecordedPublication
	PublicTime          sunSpecRecordedTime `json:"public_time"`
	Withdrawals         map[string]sunSpecRecordedWithdrawal
	Outcomes            map[string]sunSpecRecordedOutcome
}

type sunSpecReplayIncarnation struct {
	Name  string
	Polls []struct {
		Millis  int `json:"clock_offset_ms"`
		Patches []struct {
			Index int
			Words string `json:"words_hex"`
		} `json:"patch_words"`
	}
}

type sunSpecReplayPhase struct {
	name       string
	expected   []sunSpecReplayRead
	patchIndex int
	patch      []byte
	revision   semreg.Uint64
}

func TestSunSpecSessions(t *testing.T) {
	raw, err := os.ReadFile("testdata/sessions.json")
	if err != nil {
		t.Fatal(err)
	}
	var sources []sunSpecReplaySession
	if err := json.Unmarshal(raw, &sources); err != nil {
		t.Fatal(err)
	}
	for _, source := range sources {
		t.Run(source.Name, func(t *testing.T) { replaySunSpecSession(t, source) })
	}
}

func replaySunSpecSession(t *testing.T, source sunSpecReplaySession) {
	t.Helper()
	image, err := hex.DecodeString(source.Input.Chain)
	if err != nil {
		t.Fatal(err)
	}
	phases := sunSpecReplayPhases(t, source)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	polls := source.Input.Incarnations[0].Polls
	cfg := sunSpecReplayConfig(t, listener, source.Input.Unit, time.Duration(polls[1].Millis-polls[0].Millis)*time.Millisecond)
	replies := make(chan []sunSpecReplayRead, len(phases))
	go serveSunSpecReplayPhases(ctx, listener, source.Input.Base, image, phases, replies)

	factory := sunSpecReplaySessionFactory{Factory: new(modbus.Factory), ready: make(chan semdriver.Session, 1), stopped: make(chan semdriver.CloseReport, len(phases)), initial: make(chan sunSpecReplayInitial, len(phases))}
	ref := life.Ref{Driver: "modbusreg", Instance: semdriver.InstanceKey(cfg.Instance)}
	installation := life.Installation{Key: "installation.test", Bridge: "bridge.test", StateDir: t.TempDir(),
		Instances: []life.InstanceConfig{{Driver: ref.Driver, Instance: ref.Instance, Enabled: true, Config: cfg}}}
	host, err := runtime.OpenHost(ctx, installation, runtime.HostOptions{}, factory)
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

	var previous semreg.FactCandidate
	for index, phase := range phases {
		if index > 0 {
			status, err := host.Snapshot(ref)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := host.SetDesired(ctx, ref, life.MethodRestart, status.DesiredRevision); err != nil {
				t.Fatal(err)
			}
		}
		var session semdriver.Session
		select {
		case session = <-factory.ready:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		recorded := source.Publications[phase.name]
		var observation sunSpecReplayInitial
		select {
		case observation = <-factory.initial:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		if observation.err != nil {
			t.Fatal(observation.err)
		}
		initialCut, initial := observation.cut, observation.candidate
		if initial.SourceEpochID == nil || previous.SourceEpochID != nil && *initial.SourceEpochID == *previous.SourceEpochID {
			t.Fatal("first cut lacks the successor epoch")
		}
		compareSunSpecPublication(t, source.Name+"/"+phase.name, recorded[0], initialCut)

		select {
		case actual := <-replies:
			if err := compareSessionOutputs(source.Name+"/"+phase.name, []string{"acquisitions", "sends"}, sunSpecWireOutputs(t, phase.expected), sunSpecWireOutputs(t, actual), nil); err != nil {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		candidate, finalCut := initial, initialCut
		if len(recorded) > 1 {
			finalCut, candidate = awaitSunSpecPublication(t, ctx, session, phase.revision, previous.SourceEpochID)
			compareSunSpecPublication(t, source.Name+"/"+phase.name, recorded[len(recorded)-1], finalCut)
		}
		compareSunSpecPublicTime(t, source.Name+"/"+phase.name, source.PublicTime, finalCut)
		if previous.BindingID != nil {
			if *candidate.BindingID == *previous.BindingID {
				t.Fatalf("%s: replacement reuses the previous binding %s", phase.name, *previous.BindingID)
			}
			older := phases[index-1].name
			compareSunSpecWithdrawal(t, ctx, host, source.Name+"/"+older, source.Withdrawals[older], *previous.BindingID)
			compareSunSpecLifecycle(t, ctx, factory.stopped, source.Name+"/"+older, source.Outcomes[older])
		}
		previous = candidate
		t.Logf("%s: %d equal request/response exchanges and managed inverter publication", phase.name, len(phase.expected))
	}
	stopSunSpecReplay(t, ctx, host, ref)
	lastPhase := phases[len(phases)-1].name
	compareSunSpecWithdrawal(t, ctx, host, source.Name+"/"+lastPhase, source.Withdrawals[lastPhase], *previous.BindingID)
	compareSunSpecLifecycle(t, ctx, factory.stopped, source.Name+"/"+lastPhase, source.Outcomes[lastPhase])
}

func sunSpecReplayPhases(t *testing.T, source sunSpecReplaySession) []sunSpecReplayPhase {
	t.Helper()
	phases := make([]sunSpecReplayPhase, 0, len(source.Input.Incarnations))
	for _, incarnation := range source.Input.Incarnations {
		phase := sunSpecReplayPhase{name: incarnation.Name, revision: semreg.Uint64(fmt.Sprint(len(incarnation.Polls)))}
		if len(incarnation.Polls) > 1 && len(incarnation.Polls[1].Patches) > 0 {
			patch := incarnation.Polls[1].Patches[0]
			words, err := hex.DecodeString(patch.Words)
			if err != nil {
				t.Fatal(err)
			}
			phase.patchIndex = patch.Index
			phase.patch = words
		}
		for index, send := range source.Sends {
			if !strings.HasPrefix(send.Step, incarnation.Name+"/") {
				continue
			}
			send.Step = ""
			send.Words = source.Acquisitions[index].Words
			phase.expected = append(phase.expected, send)
		}
		if len(phase.expected) == 0 {
			t.Fatalf("%s: no recorded exchanges", phase.name)
		}
		phases = append(phases, phase)
	}
	return phases
}

func serveSunSpecReplayPhases(ctx context.Context, listener net.Listener, base uint16, image []byte, phases []sunSpecReplayPhase, replies chan<- []sunSpecReplayRead) {
	defer close(replies)
	for _, phase := range phases {
		peer, err := listener.Accept()
		if err != nil {
			return
		}
		actual := serveSunSpecSessionReads(peer, base, slices.Clone(image), phase)
		replies <- actual
		_, _ = io.Copy(io.Discard, peer)
		_ = peer.Close()
	}
}

func awaitSunSpecPublication(t *testing.T, ctx context.Context, session semdriver.Session, revision semreg.Uint64, previousEpoch *semreg.SourceEpochID) (semdriver.SemanticCut, semreg.FactCandidate) {
	t.Helper()
	for {
		cut, err := session.SemanticInput().Capture(ctx, semdriver.Filter{})
		if err != nil {
			t.Fatal(err)
		}
		for _, snapshot := range cut.Snapshots {
			for _, fact := range snapshot.Facts {
				if fact.Key.FactID != "pv.ac.aggregate_active_power" {
					continue
				}
				for _, candidate := range fact.Candidates {
					if candidate.Value != nil && candidate.Revision == revision && candidate.BindingID != nil &&
						candidate.SourceEpochID != nil && (previousEpoch == nil || *candidate.SourceEpochID != *previousEpoch) {
						return cut, candidate
					}
				}
			}
		}
		select {
		case <-ctx.Done():
			t.Fatal("no refresh published")
		case <-time.After(5 * time.Millisecond):
		}
	}
}

type sunSpecSentRequest struct {
	Unit     byte   `json:"unit"`
	Function byte   `json:"function"`
	Offset   uint16 `json:"offset"`
	Quantity uint16 `json:"quantity"`
}

func sunSpecWireOutputs(t *testing.T, reads []sunSpecReplayRead) map[string]json.RawMessage {
	t.Helper()
	requests := make([]sunSpecSentRequest, 0, len(reads))
	words := make([]string, 0, len(reads))
	for _, read := range reads {
		requests = append(requests, sunSpecSentRequest{read.Unit, read.Function, read.Offset, read.Quantity})
		words = append(words, read.Words)
	}
	sends, err := json.Marshal(requests)
	if err != nil {
		t.Fatal(err)
	}
	acquisitions, err := json.Marshal(words)
	if err != nil {
		t.Fatal(err)
	}
	return map[string]json.RawMessage{"acquisitions": acquisitions, "sends": sends}
}

func serveSunSpecSessionReads(peer net.Conn, base uint16, image []byte, phase sunSpecReplayPhase) []sunSpecReplayRead {
	var reads []sunSpecReplayRead
	request := make([]byte, 12)
	for len(reads) < len(phase.expected) {
		if phase.revision != "1" && len(reads) == len(phase.expected)/2 {
			copy(image[phase.patchIndex*2:], phase.patch)
		}
		if _, err := io.ReadFull(peer, request); err != nil {
			return reads
		}
		addr := binary.BigEndian.Uint16(request[8:10])
		count := binary.BigEndian.Uint16(request[10:12])
		first := (int(addr) - int(base)) * 2
		end := first + int(count)*2
		read := sunSpecReplayRead{Unit: request[6], Function: request[7], Offset: addr, Quantity: count}
		if first < 0 || end > len(image) || count == 0 || request[7] != 3 {
			return append(reads, read)
		}
		read.Words = hex.EncodeToString(image[first:end])
		reads = append(reads, read)
		response := make([]byte, 9+end-first)
		copy(response[:8], request[:8])
		binary.BigEndian.PutUint16(response[4:6], uint16(len(response)-6))
		response[8] = byte(end - first)
		copy(response[9:], image[first:end])
		if _, err := peer.Write(response); err != nil {
			return reads
		}
	}
	return reads
}

type sunSpecReplaySessionFactory struct {
	*modbus.Factory
	ready   chan semdriver.Session
	stopped chan semdriver.CloseReport
	initial chan sunSpecReplayInitial
}

func (f sunSpecReplaySessionFactory) Construct(ctx context.Context, plan semdriver.InstancePlan) (semdriver.Instance, error) {
	instance, err := f.Factory.Construct(ctx, plan)
	if err != nil {
		return nil, err
	}
	return sunSpecReplaySessionInstance{Instance: instance, ready: f.ready, stopped: f.stopped, initial: f.initial}, nil
}

type sunSpecReplaySessionInstance struct {
	semdriver.Instance
	ready   chan semdriver.Session
	stopped chan semdriver.CloseReport
	initial chan sunSpecReplayInitial
}

func (i sunSpecReplaySessionInstance) Start(ctx context.Context, session semdriver.Session) error {
	if i.initial != nil {
		identity, ok := session.(semdriver.ResourceIdentitySession)
		if !ok {
			return fmt.Errorf("replay host session lacks resource identity")
		}
		session = sunSpecReplayObservedSession{ResourceIdentitySession: identity, initial: i.initial}
	}
	if err := i.Instance.Start(ctx, session); err != nil {
		return err
	}
	i.ready <- session
	return nil
}

func sunSpecReplayConfig(t *testing.T, listener net.Listener, unit byte, cycle time.Duration) semdriver.Config {
	t.Helper()
	transport, err := json.Marshal(struct {
		Endpoint    string        `json:"endpoint"`
		DialTimeout time.Duration `json:"dial_timeout"`
	}{"tcp://" + listener.Addr().String(), time.Second})
	if err != nil {
		t.Fatal(err)
	}
	options := fmt.Sprintf(`{"label":"Solar", "family":"sunspec", "units":[%d],
        "pacing":{"cycle":%d,"backoff_floor":%d,"backoff_ceiling":%d},
        "pv":{"system":"solar-array","freshness":{"policy_id":"test.pv","version":"1.0.0",
            "fresh_for_ns":"60000000000","retain_for_ns":"120000000000","max_wall_uncertainty_ns":"0"}}}`,
		unit, cycle, time.Second, 30*time.Second)
	return semdriver.Config{Instance: "solar-east", Enabled: true, Transport: transport, Options: json.RawMessage(options)}
}

func (i sunSpecReplaySessionInstance) Stop(ctx context.Context) semdriver.CloseReport {
	report := i.Instance.Stop(ctx)
	select {
	case i.stopped <- report:
	case <-ctx.Done():
	}
	return report
}

func (i sunSpecReplaySessionInstance) TerminalFailure() <-chan struct{} {
	if source, ok := i.Instance.(semdriver.TerminalFailureSource); ok {
		return source.TerminalFailure()
	}
	return nil
}

type sunSpecReplayInitial struct {
	cut       semdriver.SemanticCut
	candidate semreg.FactCandidate
	err       error
}

// Capture the real first public cut on return from its Commit, before the
// managed driver starts polling. The peer can advance its image at the
// recorded acquisition boundary without holding a transport read open for
// the host's asynchronous startup and the test's own snapshot reads.
type sunSpecReplayObservedSession struct {
	semdriver.ResourceIdentitySession
	initial chan<- sunSpecReplayInitial
}

func (s sunSpecReplayObservedSession) Publisher() semdriver.Publisher {
	return sunSpecReplayObservedPublisher{Publisher: s.ResourceIdentitySession.Publisher(), session: s}
}

type sunSpecReplayObservedPublisher struct {
	semdriver.Publisher
	session sunSpecReplayObservedSession
}

func (p sunSpecReplayObservedPublisher) Begin(ctx context.Context) (semdriver.PublicationTransaction, error) {
	tx, err := p.Publisher.Begin(ctx)
	if err != nil {
		return nil, err
	}
	return &sunSpecReplayObservedTransaction{PublicationTransaction: tx, session: p.session}, nil
}

type sunSpecReplayObservedTransaction struct {
	semdriver.PublicationTransaction
	session sunSpecReplayObservedSession
	initial bool
}

func (tx *sunSpecReplayObservedTransaction) Stage(batch semreg.PublicationBatch) error {
	if err := tx.PublicationTransaction.Stage(batch); err != nil {
		return err
	}
	for _, candidate := range batch.FactUpserts {
		if candidate.Key.FactID == "pv.ac.aggregate_active_power" && candidate.Revision == "1" && candidate.Value != nil {
			tx.initial = true
		}
	}
	return nil
}

func (tx *sunSpecReplayObservedTransaction) Commit(ctx context.Context) error {
	if err := tx.PublicationTransaction.Commit(ctx); err != nil {
		return err
	}
	if !tx.initial {
		return nil
	}
	cut, err := tx.session.SemanticInput().Capture(ctx, semdriver.Filter{})
	result := sunSpecReplayInitial{cut: cut, err: err}
	if err == nil {
		for _, snapshot := range cut.Snapshots {
			for _, fact := range snapshot.Facts {
				if fact.Key.FactID == "pv.ac.aggregate_active_power" && len(fact.Candidates) == 1 {
					result.candidate = fact.Candidates[0]
				}
			}
		}
	}
	tx.session.initial <- result
	return nil
}
