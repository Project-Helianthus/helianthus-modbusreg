package replay

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-modbusreg/sunspec"
	"github.com/Project-Helianthus/helianthus-modbusreg/tesla"
	sem "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	contract "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

type expectedFeedFact struct {
	Element, Node, Scope, Unit, Value string
}

type feedRegisters struct {
	Unit     byte
	Offset   uint16
	Quantity uint16
	Words    []uint16
}

type meterFeedCase struct {
	Name, Role string
	Unit       byte
	Model      uint16
	Points     map[string][]int
	Registers  []feedRegisters
	Expect     []expectedFeedFact
	Unknown    []string
}

type energyManagerFeed struct {
	MeterCase           string             `json:"meter_case"`
	Identity            []string           `json:"identity"`
	PlantACWattsWord    uint16             `json:"plant_ac_watts_word"`
	PlantLifetimeEnergy []uint16           `json:"plant_lifetime_energy_words"`
	BatteryCharge       []uint16           `json:"battery_charge_words"`
	BatteryPower        []uint16           `json:"battery_power_words"`
	NextBatteryCharge   []uint16           `json:"next_battery_charge_words"`
	NextGridImport      []uint16           `json:"next_grid_import_words"`
	NextExpected        []expectedFeedFact `json:"next_expected"`
	BatterySOC          uint16             `json:"battery_soc_word"`
	Expected            []expectedFeedFact
}

type legacyFeed struct {
	Initiator, Charging, Precharge string
	Other                          string `json:"other_connector"`
	Allocated                      string `json:"allocated_amps"`
	Actual                         string `json:"actual_amps"`
}

type newFeedCases struct {
	MeterCases     []string           `json:"meter_cases"`
	EMMA           energyManagerFeed  `json:"energy_manager"`
	RS485Order     []string           `json:"rs485_order"`
	RS485Battery   []conditionFeed    `json:"rs485_battery"`
	SunSpecBattery sunSpecBatteryFeed `json:"sunspec_battery"`
	Legacy         legacyFeed
}

// conditionFeed is one observation of the RS-485 battery: its status words by
// register offset and the expected warning and protection tokens.
type conditionFeed struct {
	Name                string
	Words               map[uint16]uint16
	Warning, Protection string
}

// sunSpecBatteryFeed is one SunSpec chain: the words of each model by their
// offset in the model, and every storage fact the chain states.
type sunSpecBatteryFeed struct {
	Models []struct {
		ID, Length uint16
		Words      map[int]uint16
	}
	Expected []batteryFact
}

type batteryFact struct {
	Element, Resource, Unit, Value string
	Unstated                       bool
}

func readFeedFixture(t *testing.T, path string, target any) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	decodeReplay(t, raw, target)
}

func loadNewFeeds(t *testing.T) newFeedCases {
	t.Helper()
	var feeds newFeedCases
	readFeedFixture(t, "testdata/newfeeds.json", &feeds)
	return feeds
}

func loadMeterFeed(t *testing.T, name string) meterFeedCase {
	t.Helper()
	var fixture struct{ Cases []meterFeedCase }
	readFeedFixture(t, "../meter/testdata/replay_cases.json", &fixture)
	for _, c := range fixture.Cases {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("missing meter case %q", name)
	return meterFeedCase{}
}

func TestFactoryPublishesMeterFeed(t *testing.T) {
	for _, name := range loadNewFeeds(t).MeterCases {
		t.Run(name, func(t *testing.T) {
			fixture := loadMeterFeed(t, name)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			image := newMeterImage(t, fixture)
			listener := replayTCP(t, func(peer net.Conn) error {
				return serveFeedImage(peer, 1, image)
			})
			options := map[string]any{"family": "sunspec", "label": "meter", "units": []int{1},
				"meter": map[string]any{"site": "site", "grid_connections": []string{"grid"}, "freshness": replayFreshness(),
					"meters": []any{map[string]any{"position": 2, "role": fixture.Role, "grid_connection": "grid"}}}}
			session, stop := startReplay(t, ctx, tcpConfig(t, listener, "meter", options), "epoch:meter", 1)
			session.batch(t, ctx, 0)
			stop()
			assertFeedFacts(t, session, fixture.Expect, map[string]string{
				"meter": "unit-1.position-2", "grid": "grid",
			})
		})
	}
}

func newMeterImage(t *testing.T, fixture meterFeedCase) []byte {
	t.Helper()
	lengths := map[uint16]uint16{203: 105, 213: 124}
	length, ok := lengths[fixture.Model]
	if !ok {
		t.Fatalf("meter fixture has no model length for %d", fixture.Model)
	}
	image := make([]uint16, 71+int(length)+2)
	putReplayCommon(image)
	image[69], image[70], image[len(image)-2] = fixture.Model, length, 0xffff
	registry, err := sunspec.NewStandardSunSpecDecoderRegistry(sunspec.ModelsRevisionV1)
	if err != nil {
		t.Fatal(err)
	}
	key := sunspec.DecoderKey{ModelID: fixture.Model, ModelLength: length, SchemaRevision: sunspec.ModelsRevisionV1}
	for name, words := range fixture.Points {
		point, _, ok := registry.FixedPointLayout(key, name)
		if !ok {
			t.Fatalf("meter point %s is absent from the model layout", name)
		}
		for index, word := range words {
			image[69+int(point.WordOffset)+index] = uint16(word & 0xffff) //nolint:gosec // fixture words are signed or unsigned 16-bit cells
		}
	}
	return feedWordBytes(image)
}

func serveFeedImage(peer net.Conn, unit byte, image []byte) error {
	for {
		header, pdu, err := readTCP(peer)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if len(pdu) != 5 || pdu[0] != 3 || header[6] != unit {
			return fmt.Errorf("unexpected register request for unit %d: %x", header[6], pdu)
		}
		first := 2 * (int(binary.BigEndian.Uint16(pdu[1:3])) - 40000)
		length := 2 * int(binary.BigEndian.Uint16(pdu[3:5]))
		if first < 0 || length < 2 || length > 250 || first+length > len(image) {
			return fmt.Errorf("register window outside fixture: %x", pdu)
		}
		if err := replyTCP(peer, header, append([]byte{3, byte(length)}, image[first:first+length]...)); err != nil {
			return err
		}
	}
}

func feedWordBytes(words []uint16) []byte {
	body := make([]byte, 0, 2*len(words))
	for _, word := range words {
		body = binary.BigEndian.AppendUint16(body, word)
	}
	return body
}

func assertFeedFacts(t *testing.T, session *replaySession, expected []expectedFeedFact, slots map[string]string) {
	t.Helper()
	session.mu.Lock()
	defer session.mu.Unlock()
	for _, want := range expected {
		matches := 0
		for _, candidate := range session.facts {
			if string(candidate.Key.FactID) != want.Element || !feedSubjectMatches(candidate, session.resources, slots[want.Node], want.Scope) {
				continue
			}
			matches++
			assertFeedQuantity(t, candidate, want.Unit, want.Value)
		}
		if matches != 1 {
			t.Errorf("%s on %s/%s: found %d matching candidates, want one", want.Element, want.Node, want.Scope, matches)
		}
	}
}

func feedSubjectMatches(candidate sem.FactCandidate, resources map[sem.ResourceID]sem.Resource, slot, scope string) bool {
	if slot == "" {
		return true
	}
	for _, dimension := range candidate.Key.Dimensions {
		if dimension.Value.Text == nil {
			continue
		}
		node := resources[sem.ResourceID(*dimension.Value.Text)]
		if node.Anchor.Slot == nil || *node.Anchor.Slot != slot || scope != "" {
			if scope == "" || node.Anchor.Slot == nil || *node.Anchor.Slot != scope || node.Anchor.Parent == nil {
				continue
			}
			parent := resources[*node.Anchor.Parent]
			if parent.Anchor.Slot == nil || *parent.Anchor.Slot != slot {
				continue
			}
		}
		return true
	}
	return false
}

func assertFeedQuantity(t *testing.T, candidate sem.FactCandidate, unit, expected string) {
	t.Helper()
	if candidate.Value == nil || candidate.Value.Quantity == nil {
		t.Errorf("%s: quantity missing", candidate.Key.FactID)
		return
	}
	quantity := candidate.Value.Quantity
	number := string(quantity.Number.Coefficient) + "e" + strconv.Itoa(int(quantity.Number.Exponent10))
	got, gotOK := new(big.Rat).SetString(number)
	want, wantOK := new(big.Rat).SetString(expected)
	if !gotOK || !wantOK || got.Cmp(want) != 0 || string(quantity.Unit) != unit {
		t.Errorf("%s: got %s %s, want %s %s", candidate.Key.FactID, number, quantity.Unit, expected, unit)
	}
}

func TestFactoryPublishesEnergyManagerFeed(t *testing.T) {
	t.Parallel()
	fixture := loadNewFeeds(t).EMMA
	meter := loadMeterFeed(t, fixture.MeterCase)
	startup := energyManagerExchanges(fixture, meter)
	next := fixture
	next.BatteryCharge = fixture.NextBatteryCharge
	nextMeter := meter
	nextMeter.Registers = slices.Clone(meter.Registers)
	nextMeter.Registers[0].Words = slices.Clone(meter.Registers[0].Words)
	copy(nextMeter.Registers[0].Words[32:], fixture.NextGridImport)
	followup := energyManagerExchanges(next, nextMeter)[4:]
	script := append(slices.Clone(startup), followup...)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Second)
	defer cancel()
	wire := newFeedWire(script)
	listener := replayTCP(t, func(peer net.Conn) error { return serveCommandTCP(peer, wire.answer) })
	options := map[string]any{"family": "huawei.emma", "label": "emma", "units": []int{3}, "pacing": tcpPacing(time.Second),
		"pv":             map[string]any{"system": "plant", "freshness": replayFreshness()},
		"huawei_storage": map[string]any{"emma_site": "battery", "freshness": replayFreshness()},
		"huawei_meter": map[string]any{"site": "site", "grid_connections": []string{"grid"}, "freshness": replayFreshness(),
			"grid_points": []any{map[string]any{"slot": "emma-site", "grid_connection": "grid"}},
			"meters":      []any{map[string]any{"unit": 0, "slot": "emma-meter", "role": meter.Role, "grid_connection": "grid"}}}}
	session, stop := startReplay(t, ctx, tcpConfig(t, listener, "emma", options), "epoch:emma", 1)
	cycle := waitHuaweiCycle(t, ctx, session, 1)
	if cycle.Outcome != "COMPLETE" || len(cycle.Children) != 1 ||
		cycle.Children[0] != (huaweiChild{UnitID: 3, Evidence: "WITHHELD", Reason: "not_listed"}) {
		t.Fatalf("site-only cycle = %+v", cycle)
	}
	assertFeedFacts(t, session, append(slices.Clone(fixture.Expected), meter.Expect...), map[string]string{
		"grid": "grid", "meter": "emma-meter", "site-meter": "emma-site", "load": "emma-site",
	})
	assertEnergyManagerNative(t, ctx, session, meter.Unknown)
	waitFeedFact(t, ctx, session, "storage.pack.power")
	// The meter publisher follows storage in the same acquired cycle.
	waitDerivedGridPower(t, ctx, session)
	stop()
	assertFeedFacts(t, session, fixture.NextExpected, nil)
	wire.assertPosition(t, len(script))
}

func energyManagerExchanges(fixture energyManagerFeed, meter meterFeedCase) []huaweiExchange {
	self := fixture.Identity
	information := "1=" + self[1] + ";2=" + self[2] + ";5=0;8=HEMS"
	inventory := append([]byte{0x2b, 0x0e, 3, 3, 0, 0, 2, 0x87, 1, 1, 0x88, byte(len(information))}, information...)
	startup := []huaweiExchange{
		feedTCPText(0, 30000, 15, self[0]), feedTCPText(0, 30222, 20, self[1]), feedTCPText(0, 30035, 15, self[0]+" "+self[2]),
		{Step: "inventory", PDU: "2b0e0387", Reply: hex.EncodeToString(inventory)},
	}
	for _, reg := range meter.Registers {
		words := slices.Clone(reg.Words)
		switch reg.Offset {
		case 30306:
			copy(words[2:], fixture.BatteryCharge)
			copy(words[42:], fixture.PlantLifetimeEnergy)
		case 30354:
			copy(words[6:], fixture.BatteryPower)
			words[10], words[11] = 0, fixture.PlantACWattsWord
		}
		startup = append(startup, feedTCPRegisters(reg.Unit, reg.Offset, words))
		if reg.Offset == 30354 {
			startup = append(startup, feedTCPRegisters(0, 30368, []uint16{fixture.BatterySOC}))
		}
	}
	return startup
}

func assertEnergyManagerNative(t *testing.T, ctx context.Context, session *replaySession, unknown []string) {
	t.Helper()
	read := session.reader("last-cycle")
	if read == nil {
		t.Fatal("energy-manager cycle reader missing")
	}
	raw, err := read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var cycle struct {
		EMMASite []struct {
			Facts []struct {
				Offset   uint16
				Unsigned uint64
				Exponent int16
				Unit     string
			}
		}
	}
	decodeReplay(t, raw, &cycle)
	day := map[uint16]uint64{30324: 1234, 30330: 56, 30336: 78}
	for _, group := range cycle.EMMASite {
		for _, fact := range group.Facts {
			if want, ok := day[fact.Offset]; ok && fact.Unsigned == want && fact.Exponent == -2 && fact.Unit == "kWh" {
				delete(day, fact.Offset)
			}
		}
	}
	if len(day) != 0 {
		t.Errorf("missing native current-day counters %v", day)
	}
	session.mu.Lock()
	defer session.mu.Unlock()
	for _, fact := range session.facts {
		if slices.Contains(unknown, string(fact.Key.FactID)) || fact.Key.FactID == "storage.pack.power" {
			t.Errorf("unresolved signed power projected as %s", fact.Key.FactID)
		}
	}
}

func feedTCPText(unit byte, offset, quantity int, content string) huaweiExchange {
	body := make([]byte, 2*quantity)
	copy(body, content)
	return feedTCPRead(unit, offset, body)
}

func feedTCPRegisters(unit byte, offset uint16, words []uint16) huaweiExchange {
	return feedTCPRead(unit, int(offset), feedWordBytes(words))
}

func feedTCPRead(unit byte, offset int, body []byte) huaweiExchange {
	return huaweiExchange{Step: "read", Unit: unit, PDU: fmt.Sprintf("03%04x%04x", offset, len(body)/2),
		Reply: fmt.Sprintf("03%02x%x", len(body), body)}
}

type directionState struct {
	Key         string
	NativeLabel string `json:"native_label"`
	Raw         uint16 `json:"raw_0x0013"`
	Coarse      *string
	Direction   *string
	Outcome     string
}

type directionFixture struct {
	Configuration struct {
		Unit                   byte
		Battery, System, Epoch string
		Generation             int
	}
	BaseReplies       []feedRegisters `json:"base_template"`
	DiagnosticReplies []feedRegisters `json:"diagnostic_replies"`
	Cases             []directionState
	Unresolved        directionState
}

func TestFactoryWithdrawsStorageDirectionOnStandby(t *testing.T) {
	peer, serialPath := openReplayPTY(t)
	var fixture directionFixture
	readFeedFixture(t, "../storage/testdata/growatt_rs485_direction.json", &fixture)
	order := append(loadNewFeeds(t).RS485Order, fixture.Unresolved.Key)
	states := make(map[string]directionState)
	for _, state := range append(fixture.Cases, fixture.Unresolved) {
		states[state.Key] = state
	}
	cfg := fixture.Configuration
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	completed := make(chan rtuObservation, 1)
	var exchanges []rtuExchange
	for _, key := range order {
		state, ok := states[key]
		if !ok {
			t.Fatalf("missing direction state %q", key)
		}
		for _, block := range fixture.BaseReplies {
			words := slices.Clone(block.Words)
			if block.Offset == 13 {
				words[19-block.Offset] = state.Raw
			}
			exchanges = append(exchanges, directionExchange(cfg.Unit, key, block.Offset, words))
		}
	}
	var diagnostic []rtuExchange
	for _, block := range fixture.DiagnosticReplies {
		diagnostic = append(diagnostic, directionExchange(cfg.Unit, "diagnostic", block.Offset, block.Words))
	}
	// The rejected state has four base reads and no diagnostic reads.
	last := len(exchanges) - len(fixture.BaseReplies)
	go func() {
		obs := serveRTU(peer, exchanges[:last], diagnostic)
		if obs.err == nil {
			for _, exchange := range exchanges[last:] {
				if _, obs.err = exchangeRTU(peer, exchange); obs.err != nil {
					break
				}
			}
		}
		completed <- obs
	}()
	config := contract.Config{Instance: "direction", Enabled: true,
		Transport: replayJSON(t, map[string]any{"serial_path": serialPath, "baud": 9600, "parity": "none", "stop_bits": 1,
			"response_timeout": 500 * time.Millisecond, "max_response_delay": 100 * time.Millisecond, "max_quiescence": 200 * time.Millisecond}),
		Options: replayJSON(t, map[string]any{"growatt_bms_rs485": map[string]any{"unit_id": cfg.Unit,
			"battery": cfg.Battery, "system": cfg.System, "freshness": replayFreshness()}})}
	session, _ := startReplay(t, ctx, config, cfg.Epoch, cfg.Generation)
	assertDirectionSequence(t, ctx, session, order, states, exchanges, len(fixture.BaseReplies))
	select {
	case wire := <-completed:
		if wire.err != nil || len(wire.output.sends) != last+len(diagnostic)*(len(order)-1) {
			t.Fatalf("direction wire: %d exchanges, %v", len(wire.output.sends), wire.err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func directionExchange(unit byte, key string, offset uint16, words []uint16) rtuExchange {
	request := binary.BigEndian.AppendUint16([]byte{unit, 3}, offset)
	request = binary.BigEndian.AppendUint16(request, uint16(len(words)))
	reply := append([]byte{unit, 3, byte(2 * len(words))}, feedWordBytes(words)...)
	return rtuExchange{Name: fmt.Sprintf("%s/%04x", key, offset),
		Request: hex.EncodeToString(feedRTUFrame(request)), Reply: hex.EncodeToString(feedRTUFrame(reply))}
}

func feedRTUFrame(data []byte) []byte {
	crc := uint16(0xffff)
	for _, b := range data {
		crc ^= uint16(b)
		for range 8 {
			low := crc & 1
			crc >>= 1
			if low != 0 {
				crc ^= 0xa001
			}
		}
	}
	return binary.LittleEndian.AppendUint16(data, crc)
}

func assertDirectionSequence(t *testing.T, ctx context.Context, session *replaySession, order []string, states map[string]directionState, exchanges []rtuExchange, windows int) {
	t.Helper()
	call := session.methods["observe-growatt-storage"]
	if call == nil {
		t.Fatal("missing directed acquisition")
	}
	var previous sem.CandidateID
	var pack string
	for index, key := range order {
		state := states[key]
		if index > 0 {
			raw, err := call(ctx, []byte(`{}`))
			if state.Outcome == "decoder_rejects_no_publication" {
				if err == nil || len(session.batches) != index || err.Error() != "growatt BMS typed status byte encoding is invalid" {
					t.Fatalf("unresolved native state: err=%v, publications=%d", err, len(session.batches))
				}
				continue
			}
			if err != nil {
				t.Fatal(err)
			}
			assertRTUSlices(t, key, raw, exchanges[index*windows:(index+1)*windows])
		}
		batch := session.batch(t, ctx, index)
		direction := assertDirectionSymbol(t, batch, "storage.status.charge_direction", state.Direction, &pack)
		assertDirectionSymbol(t, batch, "storage.status.operating", state.Coarse, &pack)
		if key == "standby" && (previous == "" || !slices.Equal(batch.FactWithdrawals, []sem.CandidateID{previous})) {
			t.Fatalf("standby withdrawals %v, want the prior charging candidate %s", batch.FactWithdrawals, previous)
		}
		previous = direction
	}
}

func assertDirectionSymbol(t *testing.T, batch sem.PublicationBatch, element string, want *string, pack *string) sem.CandidateID {
	t.Helper()
	for _, fact := range batch.FactUpserts {
		if string(fact.Key.FactID) != element {
			continue
		}
		if want == nil || fact.Value == nil || fact.Value.Symbol == nil || string(fact.Value.Symbol.Namespace) != element || fact.Value.Symbol.Token != *want || !fact.Value.Symbol.Known {
			t.Fatalf("%s = %+v, want %v", element, fact.Value, want)
		}
		if len(fact.Key.Dimensions) != 1 || fact.Key.Dimensions[0].ID != "storage.dimension.pack" || fact.Key.Dimensions[0].Value.Text == nil {
			t.Fatalf("%s has no pack dimension: %+v", element, fact.Key)
		}
		id := *fact.Key.Dimensions[0].Value.Text
		if *pack != "" && *pack != id {
			t.Fatalf("pack changed from %s to %s", *pack, id)
		}
		*pack = id
		return fact.CandidateID
	}
	if want != nil {
		t.Fatalf("%s is absent, want %s", element, *want)
	}
	return ""
}

func TestFactoryPublishesEverySunSpecBatteryValue(t *testing.T) {
	fixture := loadNewFeeds(t).SunSpecBattery
	image := make([]uint16, 69)
	putReplayCommon(image)
	models := []int{1}
	for _, model := range fixture.Models {
		words := make([]uint16, int(model.Length)+2)
		words[0], words[1] = model.ID, model.Length
		for offset, word := range model.Words {
			words[offset] = word
		}
		image = append(image, words...)
		models = append(models, int(model.ID))
	}
	image = append(image, 0xffff, 0)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	served := feedWordBytes(image)
	listener := replayTCP(t, func(peer net.Conn) error { return serveFeedImage(peer, 1, served) })
	options := map[string]any{"family": "sunspec", "label": "battery", "units": []int{1}, "sunspec_models": models,
		"storage": map[string]any{"system": "system-a", "battery": "battery-a", "freshness": replayFreshness(),
			"segments": []any{map[string]any{"position": 1, "pack": "pack-1"}}}}
	session, stop := startReplay(t, ctx, tcpConfig(t, listener, "battery", options), "epoch:battery", 1)
	batch := session.batch(t, ctx, 0)
	stop()
	session.mu.Lock()
	defer session.mu.Unlock()
	got := map[string]sem.FactCandidate{}
	for _, fact := range batch.FactUpserts {
		if !strings.HasPrefix(string(fact.Key.FactID), "storage.") {
			continue
		}
		node := session.resources[sem.ResourceID(*fact.Key.Dimensions[0].Value.Text)]
		if node.Anchor.Slot == nil {
			t.Fatalf("%s names no published resource", fact.Key.FactID)
		}
		slot := *node.Anchor.Slot
		if node.Anchor.Parent != nil {
			slot = *session.resources[*node.Anchor.Parent].Anchor.Slot + "/" + slot
		}
		key := string(fact.Key.FactID) + " on " + slot
		if _, twice := got[key]; twice {
			t.Fatalf("%s stated twice", key)
		}
		got[key] = fact
	}
	for _, want := range fixture.Expected {
		key := want.Element + " on " + want.Resource
		fact, ok := got[key]
		if !ok {
			t.Errorf("%s is absent", key)
			continue
		}
		delete(got, key)
		assertFeedQuantity(t, fact, want.Unit, want.Value)
		if slices.Contains(fact.Quality.Reasons, sem.ReasonDirectionUnstated) != want.Unstated {
			t.Errorf("%s: direction mark %v, want %t", key, fact.Quality.Reasons, want.Unstated)
		}
	}
	for key := range got {
		t.Errorf("%s is not expected", key)
	}
}

func TestFactoryPublishesRS485BatteryConditions(t *testing.T) {
	peer, serialPath := openReplayPTY(t)
	var fixture directionFixture
	readFeedFixture(t, "../storage/testdata/growatt_rs485_direction.json", &fixture)
	cases := loadNewFeeds(t).RS485Battery
	cfg := fixture.Configuration
	var exchanges []rtuExchange
	for _, state := range cases {
		for _, block := range fixture.BaseReplies {
			words := slices.Clone(block.Words)
			for offset, word := range state.Words {
				if offset >= block.Offset && int(offset-block.Offset) < len(words) {
					words[offset-block.Offset] = word
				}
			}
			exchanges = append(exchanges, directionExchange(cfg.Unit, state.Name, block.Offset, words))
		}
	}
	var diagnostic []rtuExchange
	for _, block := range fixture.DiagnosticReplies {
		diagnostic = append(diagnostic, directionExchange(cfg.Unit, "diagnostic", block.Offset, block.Words))
	}
	completed := make(chan rtuObservation, 1)
	go func() { completed <- serveRTU(peer, exchanges, diagnostic) }()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	config := contract.Config{Instance: "conditions", Enabled: true,
		Transport: replayJSON(t, map[string]any{"serial_path": serialPath, "baud": 9600, "parity": "none", "stop_bits": 1,
			"response_timeout": 500 * time.Millisecond, "max_response_delay": 100 * time.Millisecond, "max_quiescence": 200 * time.Millisecond}),
		Options: replayJSON(t, map[string]any{"growatt_bms_rs485": map[string]any{"unit_id": cfg.Unit,
			"battery": cfg.Battery, "system": cfg.System, "freshness": replayFreshness()}})}
	session, _ := startReplay(t, ctx, config, cfg.Epoch, cfg.Generation)
	session.batch(t, ctx, 0)
	observe := session.methods["observe-growatt-storage"]
	if observe == nil {
		t.Fatal("missing directed acquisition")
	}
	for index, state := range cases {
		if index > 0 {
			if _, err := observe(ctx, []byte(`{}`)); err != nil {
				t.Fatal(err)
			}
		}
		assertBatteryConditions(t, session, state)
	}
	select {
	case wire := <-completed:
		if wire.err != nil {
			t.Fatal(wire.err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func assertBatteryConditions(t *testing.T, session *replaySession, state conditionFeed) {
	t.Helper()
	session.mu.Lock()
	defer session.mu.Unlock()
	got := map[sem.DefinitionID]string{}
	subjects := map[string]bool{}
	for _, fact := range session.facts {
		switch fact.Key.FactID {
		case "storage.status.warning", "storage.status.protection", "storage.status.alarm":
			if fact.Value == nil || fact.Value.Symbol == nil {
				t.Fatalf("%s: %s has no symbol", state.Name, fact.Key.FactID)
			}
			got[fact.Key.FactID] = fact.Value.Symbol.Token
		case "storage.pack.voltage":
		default:
			continue
		}
		subjects[*fact.Key.Dimensions[0].Value.Text] = true
	}
	if got["storage.status.warning"] != state.Warning || got["storage.status.protection"] != state.Protection || got["storage.status.alarm"] != "" {
		t.Errorf("%s: %v, want warning %q and protection %q", state.Name, got, state.Warning, state.Protection)
	}
	if len(subjects) != 1 {
		t.Errorf("%s: conditions are not on the battery pack: %v", state.Name, subjects)
	}
}

type legacyReplayRecord struct {
	Frame         []byte
	Disposition   string
	Direction     string
	SourceID      uint16 `json:"source_id"`
	DestinationID uint16 `json:"destination_id"`
}

func TestFactoryLegacyMonitorWithdrawsOnlyTheBoundConnector(t *testing.T) {
	peer, serialPath := openReplayPTY(t)
	fixture := loadNewFeeds(t).Legacy
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	session, stop := startLegacyFeed(t, ctx, serialPath, "family_compatible", "east")
	initiator := sendLegacyFeed(t, peer, 0xfb, fixture.Initiator)
	charging := sendLegacyFeed(t, peer, 0xfd, fixture.Charging)
	first := session.batch(t, ctx, 0)
	assertLegacyFeedRecord(t, ctx, session, "initiator", initiator, "attributed", 1, 2)
	assertLegacyFeedRecord(t, ctx, session, "responder", charging, "attributed", 2, 1)
	assertFeedFacts(t, session, []expectedFeedFact{
		{Element: "evse.limit.allocated_current", Unit: "unit.ampere", Value: fixture.Allocated},
		{Element: "evse.limit.actual_current", Unit: "unit.ampere", Value: fixture.Actual},
	}, nil)
	var charge sem.CandidateID
	for _, fact := range first.FactUpserts {
		if fact.Key.FactID == "evse.status.charging" && fact.Value != nil && fact.Value.Symbol != nil &&
			fact.Value.Symbol.Token == "evse.status.charging.charging" {
			charge = fact.CandidateID
		}
	}
	east := legacyFeedConnector(t, first, "east")
	if charge == "" {
		t.Fatal("responder did not publish charging on the bound connector")
	}
	other := sendLegacyFeed(t, peer, 0xfd, fixture.Other)
	assertLegacyFeedRecord(t, ctx, session, "unattributed", other, "connector_unattributed", 3, 1)
	session.mu.Lock()
	unchanged := len(session.batches) == 1 && session.facts[charge].CandidateID == charge
	session.mu.Unlock()
	if !unchanged {
		t.Fatal("a foreign responder changed the charging publication")
	}
	precharge := sendLegacyFeed(t, peer, 0xfd, fixture.Precharge)
	second := session.batch(t, ctx, 1)
	if !slices.Equal(second.FactWithdrawals, []sem.CandidateID{charge}) || slices.ContainsFunc(second.FactUpserts, func(c sem.FactCandidate) bool {
		return c.Key.FactID == "evse.status.charging"
	}) {
		t.Fatalf("pre-charge: wrong withdrawals or replacement state: %+v", second.FactWithdrawals)
	}
	assertLegacyFeedRecord(t, ctx, session, "responder", precharge, "attributed", 2, 1)
	stop()
	assertNoSerialOutput(t, peer)
	west, stopWest := startLegacyFeed(t, ctx, serialPath, "family_compatible", "west")
	sendLegacyFeed(t, peer, 0xfd, fixture.Charging)
	westBatch := west.batch(t, ctx, 0)
	if legacyFeedConnector(t, westBatch, "west") == east {
		t.Fatal("reusing the serial path reused another connector's identity")
	}
	stopWest()
	assertNoSerialOutput(t, peer)
	unknown, stopUnknown := startLegacyFeed(t, ctx, serialPath, "unknown", "unresolved")
	sendLegacyFeed(t, peer, 0xfd, fixture.Charging)
	assertLegacyFeedRecord(t, ctx, unknown, "responder", charging, "raw_only", 0, 0)
	stopUnknown()
	if len(unknown.batches)+len(unknown.routes)+len(unknown.methods)+len(session.routes)+len(session.methods) != 0 {
		t.Fatal("passive monitor registered controls or promoted an unknown profile")
	}
	assertNoSerialOutput(t, peer)
}

// legacyFeedConnector returns the connector the first publication creates for
// the labelled binding and qualifies it on.
func legacyFeedConnector(t *testing.T, batch sem.PublicationBatch, label string) sem.ResourceID {
	t.Helper()
	for _, resource := range batch.ResourceUpserts {
		if resource.Kind == "resource.connector" && resource.Anchor.Slot != nil && *resource.Anchor.Slot == "connector-"+label {
			if len(batch.ResourceUpserts) != 3 || len(batch.RelationUpserts) != 2 || len(batch.IdentityLinkUpserts) != 1 ||
				batch.IdentityLinkUpserts[0].Resource == nil || *batch.IdentityLinkUpserts[0].Resource != resource.ResourceID {
				break
			}
			return resource.ResourceID
		}
	}
	t.Fatalf("publication does not create and qualify the connector of %s: %+v", label, batch)
	return ""
}

func startLegacyFeed(t *testing.T, ctx context.Context, path, compatibility, label string) (*replaySession, func() contract.CloseReport) {
	t.Helper()
	config := contract.Config{Instance: "legacy-" + label, Enabled: true,
		Transport: replayJSON(t, map[string]string{"serial_path": path}),
		Options: replayJSON(t, map[string]any{"legacy_wall_connector": map[string]any{"compatibility": compatibility,
			"binding": map[string]any{"station": "station-" + label, "evse": "evse-" + label, "connector": "connector-" + label,
				"primary_id": 1, "secondary_id": 2},
			"freshness": replayFreshness()}})}
	session, stop := startCommandReplay(t, ctx, config, "epoch:legacy-"+label, 1, nil)
	return session.replaySession, stop
}

func sendLegacyFeed(t *testing.T, peer *os.File, prefix byte, words string) []byte {
	t.Helper()
	wire, err := tesla.EncodeTeslaLegacyWallConnectorFrame(tesla.LegacyCommand{Prefix: prefix, Opcode: 0xe0}, mustHex(t, words))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := peer.Write(append(slices.Clone(wire), 0xc0)); err != nil {
		t.Fatal(err)
	}
	return wire
}

func assertLegacyFeedRecord(t *testing.T, ctx context.Context, session *replaySession, member string, wire []byte, disposition string, from, to uint16) {
	t.Helper()
	read := session.reader("heartbeats")
	if read == nil {
		t.Fatal("missing legacy native reader")
	}
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for {
		raw, err := read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var all map[string]legacyReplayRecord
		decodeReplay(t, raw, &all)
		got := all[member]
		if bytes.Equal(got.Frame, wire) {
			direction := string(tesla.LegacyWallConnectorResponse)
			if member == "initiator" {
				direction = string(tesla.LegacyWallConnectorRequest)
			}
			if got.Disposition != disposition || got.Direction != direction || got.SourceID != from || got.DestinationID != to {
				t.Fatalf("%s: retained %+v, want %s %s %d → %d", member, got, disposition, direction, from, to)
			}
			return
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			t.Fatalf("legacy %s never produced %x: %v", member, wire, ctx.Err())
		}
	}
}

func assertNoSerialOutput(t *testing.T, peer *os.File) {
	t.Helper()
	if err := peer.SetReadDeadline(time.Now().Add(20 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	var buf [32]byte
	n, err := peer.Read(buf[:])
	if n != 0 || !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("expected serial silence, got %x (%v)", buf[:n], err)
	}
	if err := peer.SetReadDeadline(time.Time{}); err != nil {
		t.Fatal(err)
	}
}

func waitFeedFact(t *testing.T, ctx context.Context, session *replaySession, element sem.DefinitionID) {
	t.Helper()
	for {
		session.mu.Lock()
		found := false
		for _, fact := range session.facts {
			found = found || fact.Key.FactID == element && fact.Value != nil
		}
		session.mu.Unlock()
		if found {
			return
		}
		select {
		case <-session.published:
		case <-ctx.Done():
			t.Fatalf("no publication for %s: %v", element, ctx.Err())
		}
	}
}

func waitDerivedGridPower(t *testing.T, ctx context.Context, session *replaySession) {
	t.Helper()
	for {
		session.mu.Lock()
		var derived *sem.FactCandidate
		for _, fact := range session.facts {
			if fact.Key.FactID == "infrastructure.power.pcc" && fact.Origin.Kind == sem.OriginDerived {
				derived = &fact
				break
			}
		}
		session.mu.Unlock()
		if derived != nil {
			assertFeedQuantity(t, *derived, "unit.watt", "500")
			if derived.Derivation == nil || len(derived.Derivation.Inputs) != 2 {
				t.Errorf("grid power lacks the two lifetime-counter inputs: %+v", derived.Derivation)
			}
			return
		}
		select {
		case <-session.published:
		case <-ctx.Done():
			t.Fatalf("no derived grid exchange: %v", ctx.Err())
		}
	}
}
