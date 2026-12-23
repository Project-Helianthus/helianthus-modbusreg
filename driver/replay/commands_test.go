package replay

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	factory "github.com/Project-Helianthus/helianthus-modbusreg/driver"
	"github.com/Project-Helianthus/helianthus-modbusreg/huawei"
	"github.com/Project-Helianthus/helianthus-modbusreg/sunspec"
	sem "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	contract "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/operation"
)

type commandReplay struct {
	*replaySession
	executors map[operation.Route]registeredReplayCommand
	bindings  map[sem.NativeBindingID]sem.NativeBinding
	sources   map[sem.SourceEpochID]sem.SourceDescriptor
}

type registeredReplayCommand struct {
	route    contract.SettingRoute
	executor contract.Executor
}

func startCommandReplay(t *testing.T, ctx context.Context, cfg contract.Config, epoch string, generation int, initial []sem.Resource) (*commandReplay, func() contract.CloseReport) {
	t.Helper()
	base := &replaySession{
		scope: contract.ResourceScope{Installation: "replay", Bridge: "replay-bridge", Driver: "modbusreg", Instance: contract.InstanceKey(cfg.Instance)},
		epoch: sem.SourceEpochID(epoch), generation: sem.Uint64(strconv.Itoa(generation)),
		capabilities: make(map[sem.CapabilityInstanceID]sem.CapabilityInstance), resources: make(map[sem.ResourceID]sem.Resource), facts: make(map[sem.CandidateID]sem.FactCandidate),
		readers: make(map[contract.MemberKey]contract.NativeReader), methods: make(map[contract.MemberID]contract.NativeMethod), published: make(chan struct{}, 1),
	}
	for _, resource := range initial {
		base.resources[resource.ResourceID] = resource
	}
	session := &commandReplay{replaySession: base, executors: make(map[operation.Route]registeredReplayCommand),
		bindings: make(map[sem.NativeBindingID]sem.NativeBinding), sources: make(map[sem.SourceEpochID]sem.SourceDescriptor)}
	f := new(factory.Factory)
	plans, err := f.Plan(cfg)
	if err != nil || len(plans) != 1 {
		t.Fatalf("plan: %d instances, %v", len(plans), err)
	}
	instance, err := f.Construct(ctx, plans[0])
	if err != nil {
		t.Fatal(err)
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
		if result := stop(); !result.Confirmed || result.Err != nil {
			t.Errorf("stop: %+v", result)
		}
	})
	if err := instance.Start(ctx, session); err != nil {
		t.Fatal(err)
	}
	return session, stop
}

func (s *commandReplay) Publisher() contract.Publisher         { return s }
func (s *commandReplay) SemanticInput() contract.SemanticInput { return s }

func (s *commandReplay) scopeRoute(route contract.SettingRoute) contract.SettingRoute {
	route.Route.SourceID = "source:replay"
	route.Route.SourceEpochID = s.epoch
	route.Route.DriverGeneration = s.generation
	return route
}

func (s *commandReplay) RegisterExecutor(route contract.SettingRoute, executor contract.Executor) (func(), error) {
	route = s.scopeRoute(route)
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, present := s.executors[route.Route]; present {
		return nil, fmt.Errorf("duplicate replay executor %s", route.Operation.ID)
	}
	s.executors[route.Route] = registeredReplayCommand{route, executor}
	return sync.OnceFunc(func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.executors, route.Route)
	}), nil
}

func (s *commandReplay) Capture(ctx context.Context, filter contract.Filter) (contract.SemanticCut, error) {
	cut, err := s.replaySession.Capture(ctx, filter)
	if err != nil {
		return cut, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	snapshot := &cut.Snapshots[0]
	revision := sem.Uint64(strconv.Itoa(s.revision + 1))
	snapshot.SnapshotID = sem.SnapshotID("snapshot:replay-" + revision)
	snapshot.Revisions = sem.RevisionVector{Semantic: revision, Capabilities: revision}
	for _, value := range s.bindings {
		snapshot.Bindings = append(snapshot.Bindings, value)
	}
	for _, value := range s.sources {
		snapshot.Sources = append(snapshot.Sources, value)
	}
	for _, candidate := range s.facts {
		snapshot.Facts = append(snapshot.Facts, sem.FactEnvelope{Key: candidate.Key, Candidates: []sem.FactCandidate{candidate}})
		snapshot.EvaluatedAt = candidate.Times.EvaluatedAt
		snapshot.EvaluateMonotonic = candidate.Times.EvaluateMonotonic
	}
	return cut, nil
}

type commandReplayTransaction struct {
	*replayTransaction
	replay *commandReplay
}

func (s *commandReplay) Begin(context.Context) (contract.PublicationTransaction, error) {
	return &commandReplayTransaction{replayTransaction: &replayTransaction{session: s.replaySession}, replay: s}, nil
}

func (tx *commandReplayTransaction) DeclareSettingRoute(route contract.SettingRoute) error {
	return tx.replayTransaction.DeclareSettingRoute(tx.replay.scopeRoute(route))
}

func (tx *commandReplayTransaction) Stage(batch sem.PublicationBatch) error {
	if batch.DriverGeneration == "" {
		stamp, err := tx.replay.Prepare(nil)
		if err != nil {
			return err
		}
		batch.AssetID, batch.SourceID, batch.SourceEpochID, batch.DriverGeneration = stamp.AssetID, stamp.SourceID, stamp.SourceEpochID, stamp.DriverGeneration
		batch.Sequence, batch.ExpectedSemanticRevision, batch.ObservedAt = stamp.Sequence, stamp.ExpectedSemanticRevision, stamp.ObservedAt
		batch.SourceUpserts = slices.Clone(batch.SourceUpserts)
		for i := range batch.SourceUpserts {
			batch.SourceUpserts[i].SourceID, batch.SourceUpserts[i].SourceEpochID = stamp.SourceID, stamp.SourceEpochID
		}
		batch.BindingUpserts = slices.Clone(batch.BindingUpserts)
		for i := range batch.BindingUpserts {
			binding := &batch.BindingUpserts[i]
			binding.AssetID, binding.SourceID, binding.SourceEpochID, binding.DriverGeneration = stamp.AssetID, stamp.SourceID, stamp.SourceEpochID, stamp.DriverGeneration
		}
		batch.FactUpserts = slices.Clone(batch.FactUpserts)
		for i := range batch.FactUpserts {
			fact := &batch.FactUpserts[i]
			fact.SourceEpochID, fact.DriverGeneration = &stamp.SourceEpochID, &stamp.DriverGeneration
			fact.Origin.SourceID, fact.Origin.SourceEpochID = &stamp.SourceID, &stamp.SourceEpochID
			if fact.Times.ReceiptMonotonic.ClockEpochID == "" {
				fact.Times.ReceiptMonotonic = sem.MonotonicPoint{ClockEpochID: "clock:replay", Nanoseconds: stamp.Sequence}
				fact.Times.EvaluateMonotonic = fact.Times.ReceiptMonotonic
			}
		}
	}
	return tx.replayTransaction.Stage(batch)
}

func (tx *commandReplayTransaction) Commit(ctx context.Context) error {
	if err := tx.replayTransaction.Commit(ctx); err != nil || tx.batch == nil {
		return err
	}
	tx.replay.mu.Lock()
	defer tx.replay.mu.Unlock()
	for _, item := range tx.batch.BindingUpserts {
		tx.replay.bindings[item.BindingID] = item
	}
	for _, item := range tx.batch.SourceUpserts {
		tx.replay.sources[item.SourceEpochID] = item
	}
	return nil
}

func (s *commandReplay) command(t *testing.T, id sem.DefinitionID, path string) registeredReplayCommand {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, registered := range s.executors {
		if registered.route.Operation.ID == id && (path == "" || registered.route.Owner.PathKey == path) {
			for _, declared := range s.routes {
				if declared.Route == registered.route.Route && declared.Operation == registered.route.Operation {
					return registered
				}
			}
			t.Fatalf("setting %s was registered without its published route", id)
		}
	}
	t.Fatalf("missing registered setting %s/%s among %v", id, path, s.executors)
	return registeredReplayCommand{}
}

func (s *commandReplay) dispatch(t *testing.T, route contract.SettingRoute, number, unit string) contract.Dispatch {
	t.Helper()
	stamp, err := s.Prepare(nil)
	if err != nil {
		t.Fatal(err)
	}
	r := route.Route
	if r.SourceID != stamp.SourceID || r.SourceEpochID != stamp.SourceEpochID || r.DriverGeneration != stamp.DriverGeneration {
		t.Fatalf("registered setting stamp %+v differs from its session", r)
	}
	decimal := sem.Decimal{Coefficient: number}
	for len(decimal.Coefficient) > 1 && decimal.Coefficient[len(decimal.Coefficient)-1] == '0' {
		decimal.Coefficient = decimal.Coefficient[:len(decimal.Coefficient)-1]
		decimal.Exponent10++
	}
	arg := sem.TypedField{ID: route.For.Key.FactID, Value: sem.Value{Kind: sem.ValueQuantity,
		Quantity: &sem.Quantity{Number: decimal, Unit: sem.DefinitionID(unit)}}}
	return contract.Dispatch{Route: r, AdmittedAt: stamp.ObservedAt,
		Guard: operation.GuardClaims{AssetID: stamp.AssetID, SourceID: r.SourceID, SourceEpochID: r.SourceEpochID,
			BindingID: r.BindingID, CapabilityInstance: r.CapabilityInstance, ServiceInstance: r.ServiceInstance, DriverGeneration: r.DriverGeneration},
		Request: contract.OperationRequest{AssetID: stamp.AssetID, BindingID: r.BindingID, CapabilityInstanceID: r.CapabilityInstance,
			Operation: route.Operation, Arguments: []sem.TypedField{arg}, Timeout: 3 * time.Second,
			ExpectedSourceEpochID: r.SourceEpochID, ExpectedDriverGeneration: r.DriverGeneration},
		ExpectedEffect: operation.ExpectedEffect{Fact: route.For.Key, Expected: arg.Value}}
}

func checkReplayRefusal(t *testing.T, ctx context.Context, executor contract.Executor, d contract.Dispatch, position func() int) {
	t.Helper()
	before := position()
	completion, err := executor.Execute(ctx, d)
	if err != nil || completion.Dispatch == nil || completion.Dispatch.Delivery != operation.DeliveryNotSent || before != position() {
		t.Fatalf("refusal touched endpoint or did not report not_sent: result=%+v error=%v", completion, err)
	}
}

func checkReplayConfirmation(t *testing.T, ctx context.Context, executor contract.Executor, d contract.Dispatch, number, unit string) {
	t.Helper()
	completion, err := executor.Execute(ctx, d)
	if err != nil || completion.Dispatch == nil || completion.Dispatch.Delivery != operation.DeliverySent ||
		completion.Readback == nil || completion.Readback.Relation != operation.ReadbackConfirms || completion.ReadbackSnapshot == nil {
		t.Fatalf("setting %s lacks confirming readback: result=%+v error=%v", d.Request.Operation.ID, completion, err)
	}
	read := completion.Readback
	if read.BindingID != d.Route.BindingID || read.SourceID != d.Route.SourceID || read.SourceEpochID != d.Route.SourceEpochID || read.DriverGeneration != d.Route.DriverGeneration {
		t.Fatalf("readback has a different owner: %+v", read)
	}
	for _, env := range completion.ReadbackSnapshot.Facts {
		for _, candidate := range env.Candidates {
			if candidate.CandidateID == read.CandidateID && candidate.Revision == read.CandidateRevision {
				assertFeedQuantity(t, candidate, unit, number)
				return
			}
		}
	}
	t.Fatal("readback candidate is absent from the returned cut")
}

type feedWire struct {
	mu        sync.Mutex
	position  int
	exchanges []huaweiExchange
}

func newFeedWire(exchanges []huaweiExchange) *feedWire { return &feedWire{exchanges: exchanges} }
func (w *feedWire) count() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.position
}

func (w *feedWire) assertPosition(t *testing.T, expected int) {
	t.Helper()
	if got := w.count(); got != expected {
		t.Fatalf("matched %d TCP exchanges, want %d", got, expected)
	}
}

func serveCommandTCP(peer net.Conn, answer func(byte, []byte) ([]byte, error)) error {
	for {
		header, request, err := readTCP(peer)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		reply, err := answer(header[6], request)
		if err != nil {
			return err
		}
		if err := replyTCP(peer, header, reply); err != nil {
			return err
		}
	}
}

func (w *feedWire) answer(unit byte, request []byte) ([]byte, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.position >= len(w.exchanges) {
		return nil, fmt.Errorf("unexpected TCP request: unit %d PDU %x", unit, request)
	}
	exchange := w.exchanges[w.position]
	w.position++
	if unit != exchange.Unit || fmt.Sprintf("%x", request) != exchange.PDU {
		return nil, fmt.Errorf("TCP exchange %d (%s): got unit %d PDU %x, want unit %d PDU %s",
			w.position, exchange.Step, unit, request, exchange.Unit, exchange.PDU)
	}
	return hex.DecodeString(exchange.Reply)
}

type settingWrite struct {
	Offset uint16
	Words  []uint16
}

type commandImage struct {
	mu       sync.Mutex
	cells    []uint16
	requests []settingWrite
	reads    []settingWrite
	count    int
}

func (w *commandImage) position() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.count
}

func (w *commandImage) answer(unit byte, pdu []byte) ([]byte, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.count++
	if unit != 1 || len(pdu) < 5 {
		return nil, fmt.Errorf("unexpected register command on unit %d: %x", unit, pdu)
	}
	offset := binary.BigEndian.Uint16(pdu[1:3])
	start, count := int(offset)-40000, int(binary.BigEndian.Uint16(pdu[3:5]))
	if start < 0 || count == 0 || start+count > len(w.cells) || count > 125 {
		return nil, fmt.Errorf("setting window outside the register image: %x", pdu)
	}
	cells := w.cells[start : start+count]
	switch {
	case pdu[0] == 3 && len(pdu) == 5:
		w.reads = append(w.reads, settingWrite{offset, slices.Clone(cells)})
		return append([]byte{3, byte(2 * count)}, feedWordBytes(cells)...), nil
	case pdu[0] == 16 && len(pdu) == 6+2*count && int(pdu[5]) == 2*count:
		for i := range cells {
			cells[i] = binary.BigEndian.Uint16(pdu[6+2*i:])
		}
		w.requests = append(w.requests, settingWrite{offset, slices.Clone(cells)})
		// A later read must confirm this write. Discard reads that preceded it.
		w.reads = nil
		return slices.Clone(pdu[:5]), nil
	default:
		return nil, fmt.Errorf("unexpected register operation %x", pdu)
	}
}

func (w *commandImage) expect(t *testing.T, writes []settingWrite) {
	t.Helper()
	w.mu.Lock()
	defer w.mu.Unlock()
	if !slices.EqualFunc(w.requests, writes, func(got, want settingWrite) bool {
		return got.Offset == want.Offset && slices.Equal(got.Words, want.Words)
	}) {
		t.Fatalf("native writes = %+v, want %+v", w.requests, writes)
	}
	for _, want := range writes {
		if !slices.ContainsFunc(w.reads, func(read settingWrite) bool {
			index := int(want.Offset) - int(read.Offset)
			return index >= 0 && index+len(want.Words) <= len(read.Words) && slices.Equal(read.Words[index:index+len(want.Words)], want.Words)
		}) {
			t.Errorf("no read after final write confirmed %+v", want)
		}
	}
	w.requests = nil
}

func TestFactorySunSpecCommandsConfirmTheirRegisterWrites(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	wire := &commandImage{cells: sunSpecCommandCells(t)}
	listener := replayTCP(t, func(peer net.Conn) error { return serveCommandTCP(peer, wire.answer) })
	options := map[string]any{"family": "sunspec", "label": "limits", "units": []int{1},
		"pv":      map[string]any{"system": "plant", "freshness": replayFreshness()},
		"storage": map[string]any{"battery": "battery", "segments": []any{map[string]any{"position": 1, "pack": "pack"}}, "freshness": replayFreshness()}}
	cfg := tcpConfig(t, listener, "limits", options)
	session, stop := startCommandReplay(t, ctx, cfg, "epoch:limits", 1, nil)
	commands := []struct {
		id     sem.DefinitionID
		watts  string
		writes []settingWrite
	}{
		{"pv.operation.set_active_power_limit", "4000", []settingWrite{{40074, []uint16{500, 0, 0, 0, 1}}}},
		{"storage.operation.set_charge_limit", "4500", []settingWrite{{40108, []uint16{75}}, {40100, []uint16{1}}}},
		{"storage.operation.set_discharge_limit", "3000", []settingWrite{{40107, []uint16{50}}, {40100, []uint16{3}}}},
	}
	for _, command := range commands {
		registered := session.command(t, command.id, "")
		dispatch := session.dispatch(t, registered.route, command.watts, "unit.watt")
		assertWrongOwnerDoesNotSend(t, ctx, registered.executor, dispatch, wire.position)
		checkReplayConfirmation(t, ctx, registered.executor, dispatch, command.watts, "unit.watt")
		wire.expect(t, command.writes)
	}
	set := session.command(t, commands[0].id, "")
	oldDispatch := session.dispatch(t, set.route, commands[0].watts, "unit.watt")
	stop()
	checkReplayRefusal(t, ctx, set.executor, oldDispatch, wire.position)
	if len(session.executors) != 0 {
		t.Errorf("stopped instance retained %d executor registrations", len(session.executors))
	}
	replacement, _ := startCommandReplay(t, ctx, cfg, "epoch:limits-next", 2, nil)
	next := replacement.command(t, commands[0].id, "")
	checkReplayRefusal(t, ctx, next.executor, oldDispatch, wire.position)
	dispatch := replacement.dispatch(t, next.route, commands[0].watts, "unit.watt")
	checkReplayConfirmation(t, ctx, next.executor, dispatch, commands[0].watts, "unit.watt")
	wire.expect(t, commands[0].writes)
	assertSunSpecNativeWrite(t, ctx, replacement, wire)
}

func assertWrongOwnerDoesNotSend(t *testing.T, ctx context.Context, executor contract.Executor, d contract.Dispatch, position func() int) {
	t.Helper()
	changes := []struct {
		name   string
		change func(*operation.GuardClaims)
	}{
		{"asset", func(g *operation.GuardClaims) { g.AssetID += "-elsewhere" }},
		{"source", func(g *operation.GuardClaims) { g.SourceID += "-elsewhere" }},
		{"epoch", func(g *operation.GuardClaims) { g.SourceEpochID += "-earlier" }},
		{"generation", func(g *operation.GuardClaims) { g.DriverGeneration = "9" }},
		{"binding", func(g *operation.GuardClaims) { g.BindingID += "-different" }},
		{"service", func(g *operation.GuardClaims) { g.ServiceInstance += "-different" }},
		{"capability", func(g *operation.GuardClaims) { g.CapabilityInstance += "-different" }},
	}
	for _, change := range changes {
		t.Run(change.name, func(t *testing.T) {
			wrong := d
			change.change(&wrong.Guard)
			checkReplayRefusal(t, ctx, executor, wrong, position)
		})
	}
}

func sunSpecCommandCells(t *testing.T) []uint16 {
	t.Helper()
	image := make([]uint16, 207)
	putReplayCommon(image)
	for offset, value := range map[int]uint16{69: 123, 70: 24, 92: 0xffff, 95: 124, 96: 24, 121: 103, 122: 50, 173: 121, 174: 30, 205: 0xffff} {
		image[offset] = value
	}
	putSunSpecFixtureWords(t, image, 95, 124, 24, map[string]uint16{
		"storage.status.state_of_charge": 7500, "storage.scale.state_of_charge": 0xfffe,
		"storage.control.max_charge_power": 6000, "storage.scale.max_charge_power": 0,
	})
	putSunSpecFixtureWords(t, image, 121, 103, 50, map[string]uint16{
		"inverter.ac.power.active": 2500, "inverter.ac.frequency": 5001, "inverter.ac.current.total": 100,
		"inverter.ac.current.phase_a": 30, "inverter.ac.current.phase_b": 40, "inverter.ac.current.phase_c": 50,
		"inverter.ac.voltage.phase_a": 2300, "inverter.ac.voltage.phase_b": 2310, "inverter.ac.voltage.phase_c": 2320,
		"inverter.operating_state": 4, "inverter.temperature.cabinet": 350,
		"inverter.scale.current": 0xffff, "inverter.scale.voltage": 0xffff,
		"inverter.scale.frequency": 0xfffe, "inverter.scale.temperature": 0xffff,
	})
	reg, err := sunspec.NewStandardSunSpecDecoderRegistry(sunspec.ModelsRevisionV1)
	if err != nil {
		t.Fatal(err)
	}
	energy, _, ok := reg.FixedPointLayout(sunspec.DecoderKey{ModelID: 103, ModelLength: 50, SchemaRevision: sunspec.ModelsRevisionV1}, "inverter.ac.energy_lifetime")
	if !ok {
		t.Fatal("missing inverter lifetime energy")
	}
	copy(image[121+int(energy.WordOffset):], []uint16{1, 57920})
	putSunSpecFixtureWords(t, image, 173, 121, 30, map[string]uint16{"der.settings.max_active_power": 8000})
	return image
}

func putSunSpecFixtureWords(t *testing.T, image []uint16, at int, model, length uint16, fields map[string]uint16) {
	t.Helper()
	reg, err := sunspec.NewStandardSunSpecDecoderRegistry(sunspec.ModelsRevisionV1)
	if err != nil {
		t.Fatal(err)
	}
	for name, word := range fields {
		point, _, ok := reg.FixedPointLayout(sunspec.DecoderKey{ModelID: model, ModelLength: length, SchemaRevision: sunspec.ModelsRevisionV1}, name)
		if !ok {
			t.Fatalf("missing model %d point %s", model, name)
		}
		image[at+int(point.WordOffset)] = word
	}
}

type huaweiCommandCase struct {
	operation sem.DefinitionID
	path      string
	watts     string
	exchanges []huaweiExchange
}

func TestFactoryHuaweiCommandsConfirmTheirRegisterWrites(t *testing.T) {
	t.Parallel()
	fixture := loadNewFeeds(t).EMMA
	startup := energyManagerExchanges(fixture, loadMeterFeed(t, fixture.MeterCase))
	startup = admitCommandInverter(t, fixture, startup)
	startup = append(startup, feedTCPRegisters(3, 40126, []uint16{0, 5000}), feedTCPRegisters(3, 47416, []uint16{0, 5000}))
	commands := huaweiCommandCases()
	script := slices.Clone(startup)
	for _, command := range commands {
		script = append(script, command.exchanges...)
	}
	wire := newFeedWire(script)
	listener := replayTCP(t, func(peer net.Conn) error { return serveCommandTCP(peer, wire.answer) })
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	options := map[string]any{"family": "huawei.emma", "label": "emma", "units": []int{3},
		"pv": map[string]any{"system": "plant", "freshness": replayFreshness()},
		"huawei_storage": map[string]any{"system": "storage", "freshness": replayFreshness(),
			"batteries": []any{map[string]any{"unit": 3, "battery": "battery"}}}}
	session, _ := startCommandReplay(t, ctx, tcpConfig(t, listener, "emma", options), "epoch:huawei-settings", 1, nil)
	position := len(startup)
	wire.assertPosition(t, position)
	for _, command := range commands {
		t.Run(string(command.operation), func(t *testing.T) {
			owner := session.command(t, command.operation, command.path)
			dispatch := session.dispatch(t, owner.route, command.watts, "unit.watt")
			assertWrongOwnerDoesNotSend(t, ctx, owner.executor, dispatch, wire.count)
			checkReplayConfirmation(t, ctx, owner.executor, dispatch, command.watts, "unit.watt")
			position += len(command.exchanges)
			wire.assertPosition(t, position)
		})
	}
}

func admitCommandInverter(t *testing.T, fixture energyManagerFeed, startup []huaweiExchange) []huaweiExchange {
	t.Helper()
	const model, firmware, unit = "SUN2000-12K-MAP0", "V200R024C00SPC100", 3
	self := "1=" + fixture.Identity[1] + ";2=" + fixture.Identity[2] + ";5=0;8=HEMS"
	child := "1=" + model + ";5=3;8=SUN2000"
	inventory := append([]byte{0x2b, 0x0e, 3, 3, 0, 0, 3, 0x87, 1, 2, 0x88, byte(len(self))}, self...)
	inventory = append(append(inventory, 0x89, byte(len(child))), child...)
	startup[3].Reply = hex.EncodeToString(inventory)
	startup = append(startup, feedTCPText(unit, 30000, 15, model), feedTCPRegisters(unit, 30070, []uint16{1006}),
		feedTCPText(unit, 30050, 15, firmware), feedTCPText(unit, 30035, 15, firmware))
	profiles, err := huawei.CatalogMonitoringProfiles()
	if err != nil {
		t.Fatal(err)
	}
	for _, profile := range profiles {
		if profile.Card() != "MA-V200" {
			continue
		}
		for _, window := range profile.Plan(unit) {
			words := make([]uint16, window.Quantity)
			if window.Offset == 37000 {
				words[0], words[3], words[4] = 2, 5120, 600
			}
			startup = append(startup, feedTCPRegisters(unit, window.Offset, words))
		}
		return startup
	}
	t.Fatal("missing compatible inverter register plan")
	return nil
}

func huaweiCommandCases() []huaweiCommandCase {
	const unit = 3
	return []huaweiCommandCase{
		{"storage.operation.set_charge_limit", "", "4500", []huaweiExchange{
			feedTCPWrite(unit, 47247, []uint16{0, 4500}), feedTCPRegisters(unit, 47247, []uint16{0, 4500}),
		}},
		{"storage.operation.set_discharge_limit", "", "4600", []huaweiExchange{
			feedTCPWrite(unit, 47249, []uint16{0, 4600}), feedTCPRegisters(unit, 47249, []uint16{0, 4600}),
		}},
		{"pv.operation.set_active_power_limit", "huawei.controls.active_power_limit.3", "4400", []huaweiExchange{
			feedTCPWrite(unit, 40126, []uint16{0, 4400}), feedTCPRegisters(unit, 40126, []uint16{0, 4400}),
		}},
		{"pv.operation.set_export_limit", "huawei.controls.export_limit.3", "4300", []huaweiExchange{
			feedTCPWrite(unit, 47415, []uint16{6}), feedTCPWrite(unit, 47416, []uint16{0, 4300}),
			feedTCPRegisters(unit, 47415, []uint16{6}), feedTCPRegisters(unit, 47416, []uint16{0, 4300}),
		}},
	}
}

func feedTCPWrite(unit byte, offset uint16, words []uint16) huaweiExchange {
	ack := fmt.Sprintf("10%04x%04x", offset, len(words))
	return huaweiExchange{Step: "write", Unit: unit,
		PDU: fmt.Sprintf("%s%02x%x", ack, 2*len(words), feedWordBytes(words)), Reply: ack}
}

func putReplayCommon(image []uint16) {
	copy(image, []uint16{0x5375, 0x6e53, 1, 65})
	copy(image[4:], []uint16{0x5379, 0x6e74, 0x6865, 0x7469, 0x6300})
	copy(image[20:], []uint16{0x5374, 0x6f72, 0x6167, 0x6500})
	copy(image[44:], []uint16{0x312e, 0x3000})
	copy(image[52:], []uint16{0x7379, 0x6e74, 0x6865, 0x7469, 0x6300})
}

type chargerFeed struct {
	Initial    string `json:"initial_allocated_amps"`
	Allocation string `json:"pause_allocated_amps"`
	Timeout    int64  `json:"pause_timeout_seconds"`
	Exchanges  []struct {
		Name    string
		Request string `json:"request_payload_hex"`
		Reply   string `json:"response_payload_hex"`
	}
}

func TestFactoryPlansTheDocumentedChargerReplay(t *testing.T) {
	cfg := chargerFeedConfig(t, "testdata/synthetic-terminal", 16)
	plans, err := new(factory.Factory).Plan(cfg)
	if err != nil || len(plans) != 1 {
		t.Fatalf("charger replay plan: %d instances, %v", len(plans), err)
	}
}

func TestFactoryChargerPublishesThePauseReadback(t *testing.T) {
	var fixture struct{ Charger chargerFeed }
	readFeedFixture(t, "testdata/newfeeds.json", &fixture)
	for _, generation := range []int{1, 2} {
		t.Run(strconv.Itoa(generation), func(t *testing.T) {
			replayChargerPause(t, fixture.Charger, generation, 0)
		})
	}
}

// A host can read one reply in two parts with a pause between two bytes; the
// driver publishes the same facts from it.
func TestFactoryChargerReadsAReplyWithAPauseBetweenBytes(t *testing.T) {
	var fixture struct{ Charger chargerFeed }
	readFeedFixture(t, "testdata/newfeeds.json", &fixture)
	replayChargerPause(t, fixture.Charger, 1, 5*time.Millisecond)
}

func replayChargerPause(t *testing.T, fixture chargerFeed, generation int, gap time.Duration) {
	t.Helper()
	peer, serialPath := openReplayPTY(t)
	// This bounds a replay that hangs; each step below waits for its own event.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	deadline, _ := ctx.Deadline()
	if err := peer.SetReadDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	const node byte = 16
	wire := make([]rtuExchange, 0, len(fixture.Exchanges))
	for _, entry := range fixture.Exchanges {
		// A set reads no bound: the station expects the pause directly after the
		// first poll, so it refuses a settings query sent before it.
		if entry.Name == "installation-current" {
			continue
		}
		wire = append(wire, rtuExchange{Name: entry.Name,
			Request: hex.EncodeToString(feedRTUFrame(append([]byte{node, 100}, mustHex(t, entry.Request)...))),
			Reply:   hex.EncodeToString(feedRTUFrame(append([]byte{node, 100}, mustHex(t, entry.Reply)...)))})
	}
	var position atomic.Int32
	done := make(chan error, 1)
	go func() { done <- serveChargerFeed(ctx, peer, wire, &position, gap) }()
	session, stop := startCommandReplay(t, ctx, chargerFeedConfig(t, serialPath, node), fmt.Sprintf("epoch:charger-%d", generation), generation, nil)
	before := session.batch(t, ctx, 0)
	assertFeedQuantity(t, chargerFact(t, before, "evse.limit.allocated_current"), "unit.ampere", fixture.Initial)
	for _, fact := range before.FactUpserts {
		if fact.Key.FactID == "evse.limit.configured_current" {
			t.Fatalf("the provisional reply published configured current: %+v", fact)
		}
	}
	if session.methods["configure_persistent_current"] != nil {
		t.Fatal("an unqualified persistent setting registered a native method")
	}
	owner := session.command(t, "evse.operation.set_allocated_current", "")
	dispatch := session.dispatch(t, owner.route, fixture.Allocation, "unit.ampere")
	count := func() int { return int(position.Load()) }
	assertWrongOwnerDoesNotSend(t, ctx, owner.executor, dispatch, count)
	checkReplayConfirmation(t, ctx, owner.executor, dispatch, fixture.Allocation, "unit.ampere")
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if count() != len(wire) {
		t.Fatalf("charger exchanges = %d, want %d", count(), len(wire))
	}
	assertChargerPauseFacts(t, session.batch(t, ctx, 1), fixture.Timeout, generation)
	stop()
	checkReplayRefusal(t, ctx, owner.executor, dispatch, count)
	assertNoSerialOutput(t, peer)
}

func chargerFeedConfig(t *testing.T, path string, node byte) contract.Config {
	t.Helper()
	return contract.Config{Instance: "charger", Enabled: true,
		Transport: replayJSON(t, map[string]string{"serial_path": path}),
		Options: replayJSON(t, map[string]any{"tesla_gen3_hsc": map[string]any{
			"evse": "evse", "connector": "connector", "freshness": replayFreshness(),
			"graph":      map[string]any{"station": "station", "evse": "evse", "connectors": []any{map[string]string{"label": "connector", "slot": "1"}}},
			"activation": map[string]any{"max_echoes": 2, "turnaround_budget": 30 * time.Millisecond, "max_capture": 100},
			"charger": map[string]any{"Endpoint": "charger", "Node": node, "Version": "26.34.0",
				"ResponseTimeout": time.Second, "MaxResponseDelay": 20 * time.Millisecond, "MaxQuiescence": 250 * time.Millisecond,
				"PollInterval": time.Hour, "AcquisitionDeadline": 3 * time.Second, "ActivationTimeout": time.Second, "MaxAttempts": 1,
				"Operations": []string{"wc.get_provisional"},
				"Windows":    map[string]any{"wc.get_provisional": map[string]time.Duration{"Freshness": time.Minute, "Retention": 2 * time.Minute}}},
		}})}
}

// serveChargerFeed answers as the station does. With a gap, the station's reply
// arrives in two writes separated by it.
func serveChargerFeed(ctx context.Context, peer *os.File, exchanges []rtuExchange, position *atomic.Int32, gap time.Duration) error {
	// Let the factory configure the pseudo-terminal in raw mode before the station sends its probe.
	if err := awaitReplayPTYRaw(ctx, peer); err != nil {
		return err
	}
	if _, err := peer.Write([]byte("TESLA\x00")); err != nil {
		return err
	}
	var echo [6]byte
	if _, err := io.ReadFull(peer, echo[:]); err != nil || string(echo[:]) != "TESLA\x00" {
		return fmt.Errorf("charger activation echo %x: %v", echo, err)
	}
	if _, err := peer.Write([]byte("PASS\x00")); err != nil {
		return err
	}
	for _, exchange := range exchanges {
		want, err := hex.DecodeString(exchange.Request)
		if err != nil {
			return err
		}
		got := make([]byte, len(want))
		if _, err := io.ReadFull(peer, got); err != nil {
			return fmt.Errorf("charger %s: %w", exchange.Name, err)
		}
		if !bytes.Equal(got, want) {
			return fmt.Errorf("charger %s: request = %x, want %x", exchange.Name, got, want)
		}
		reply, err := hex.DecodeString(exchange.Reply)
		if err != nil {
			return err
		}
		position.Add(1)
		if gap > 0 {
			if _, err := peer.Write(reply[:len(reply)/2]); err != nil {
				return err
			}
			time.Sleep(gap)
			reply = reply[len(reply)/2:]
		}
		if _, err := peer.Write(reply); err != nil {
			return err
		}
	}
	return nil
}

func chargerFact(t *testing.T, batch sem.PublicationBatch, element sem.DefinitionID) sem.FactCandidate {
	t.Helper()
	for _, fact := range batch.FactUpserts {
		if fact.Key.FactID == element && fact.Value != nil {
			return fact
		}
	}
	t.Fatalf("missing charger publication %s", element)
	return sem.FactCandidate{}
}

func assertChargerPauseFacts(t *testing.T, batch sem.PublicationBatch, seconds int64, generation int) {
	t.Helper()
	for _, fact := range batch.FactUpserts {
		if fact.Key.FactID == "evse.limit.configured_current" {
			t.Fatalf("the pause reply published configured current: %+v", fact)
		}
	}
	expiry := chargerFact(t, batch, "evse.limit.allocated_current_expiry")
	supply := chargerFact(t, batch, "evse.status.supply")
	if batch.DriverGeneration != sem.Uint64(strconv.Itoa(generation)) || supply.Value.Symbol == nil || supply.Value.Symbol.Token != "disabled" {
		t.Fatalf("paused charger generation = %s, supply = %+v", batch.DriverGeneration, supply.Value)
	}
	if expiry.Value.Time == nil || len(expiry.Key.Dimensions) != 1 || expiry.Key.Dimensions[0].ID != "evse.dimension.connector" {
		t.Fatalf("expiry isn't bound to the connector: %+v", expiry)
	}
	end, err := strconv.ParseInt(string(expiry.Value.Time.UnixNanoseconds), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	ack, err := strconv.ParseInt(string(expiry.Times.ReceivedAt.UnixNanoseconds), 10, 64)
	if err != nil || end-ack != int64(time.Duration(seconds)*time.Second) {
		t.Fatalf("expiry = %d, receipt = %d, want a %d s lifetime: %v", end, ack, seconds, err)
	}
}

func assertSunSpecNativeWrite(t *testing.T, ctx context.Context, session *commandReplay, wire *commandImage) {
	t.Helper()
	method := session.methods["limits.m123.o2.WMaxLimPct_WinTms"]
	if method == nil {
		t.Fatal("missing registered native timing method")
	}
	before := wire.position()
	if _, err := method(ctx, []byte(`{"word":7,"coefficient":7}`)); err == nil || wire.position() != before {
		t.Fatalf("ambiguous timing argument did not refuse before I/O: %v", err)
	}
	raw, err := method(ctx, []byte(`{"word":7}`))
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Readback          string
		Unit              byte
		Address, Quantity uint16
		Written, Reread   []uint16
	}
	decodeReplay(t, raw, &got)
	if got.Readback != "match" || got.Unit != 1 || got.Address != 40075 || got.Quantity != 1 ||
		!slices.Equal(got.Written, []uint16{7}) || !slices.Equal(got.Reread, []uint16{7}) {
		t.Fatalf("native timing readback: %+v", got)
	}
	wire.expect(t, []settingWrite{{40075, []uint16{7}}})
}
