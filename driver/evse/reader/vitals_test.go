package reader

import (
	"context"
	"math"
	"reflect"
	"strconv"
	"testing"
	"time"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-modbusreg/tesla"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
)

const (
	identifiedBuild = "wc3_26_34_0"
	otherBuild      = "wc3_24_44_3"
)

// vitalsMessage encodes the members of one vitals message; vitalsReply wraps
// it as the response member that carries it.
func vitalsMessage(members ...[]byte) []byte {
	var out []byte
	for _, m := range members {
		out = append(out, m...)
	}
	return out
}

func vitalsReply(members ...[]byte) []byte {
	message := vitalsMessage(members...)
	return append(append([]byte{0x0a}, varint(uint64(len(message)))...), message...)
}

func flagMember(number uint64, value bool) []byte {
	return append(varint(number<<3), map[bool]byte{false: 0, true: 1}[value])
}

func floatBits(f float32) []byte {
	bits := math.Float32bits(f)
	return []byte{0x0d, byte(bits), byte(bits >> 8), byte(bits >> 16), byte(bits >> 24)}
}

func wrapperMember(number uint64, inner []byte) []byte {
	return append(append(varint(number<<3|2), varint(uint64(len(inner)))...), inner...)
}

func vitalsRcpt(lifecycle, instance, generation, id uint64, offset time.Duration) Receipt {
	r := rcpt(id, offset)
	r.Lifecycle, r.Instance, r.Generation = lifecycle, instance, generation
	return r
}

func vehicle(connected, present bool) tesla.WCVitals {
	return tesla.WCVitals{VehicleConnected: tesla.WCVitalsField[bool]{Value: connected, Present: present}}
}

func connectionOf(t *testing.T, f *VitalsFeed) Fact {
	t.Helper()
	fact, ok := f.View().Fact(ElementConnection)
	if !ok {
		t.Fatalf("no connection fact in %+v", f.View())
	}
	return fact
}

// Field presence. Each case changes only the wire presence or value of the
// vehicle flag; a production mapping that reads the value without the presence,
// or that publishes nothing for an omitted flag, fails one of the rows.
func TestVitalsConnectionFollowsTheVehicleFlag(t *testing.T) {
	for name, tc := range map[string]struct {
		vitals tesla.WCVitals
		want   string
	}{
		"present and true":            {vehicle(true, true), SymbolConnectionConnected},
		"present and false":           {vehicle(false, true), SymbolConnectionDisconnected},
		"omitted reads as not set":    {vehicle(false, false), SymbolConnectionDisconnected},
		"value without presence true": {vehicle(true, false), SymbolConnectionDisconnected},
	} {
		t.Run(name, func(t *testing.T) {
			f := NewVitalsFeed()
			if !f.Vitals(VitalsObservation{Vitals: tc.vitals, Receipt: vitalsRcpt(1, 1, 1, 1, time.Second)}) {
				t.Fatal("the reply was not taken")
			}
			fact := connectionOf(t, f)
			if fact.Symbol != tc.want || fact.Role != RoleConnector {
				t.Fatalf("got %+v, want %s on the connector", fact, tc.want)
			}
		})
	}
}

func TestVitalsFeedIsEmptyBeforeAnyReply(t *testing.T) {
	f := NewVitalsFeed()
	if v := f.View(); len(v.Facts) != 0 || len(v.Dispositions) != 0 {
		t.Fatalf("view %+v", v)
	}
	if _, ok := f.Last(); ok {
		t.Fatal("a reply is held")
	}
}

func powerMember(watts float32) []byte { return wrapperMember(22, floatBits(watts)) }

// charging is a decoded reply with the vehicle flag and a power value.
func charging(connected bool, watts float32) tesla.WCVitals {
	v := vehicle(connected, true)
	v.InstantaneousPowerWatts = tesla.WCVitalsField[tesla.WCVitalsField[float32]]{Present: true,
		Value: tesla.WCVitalsField[float32]{Value: watts, Present: true}}
	return v
}

// Generation replacement. The held reply is lifecycle 2, instance 3,
// generation 4, request 10 at +10 s, connected. Every row changes one field of
// the receipt and names the production change it catches.
func TestVitalsReplacementFollowsTheReceiptAxes(t *testing.T) {
	held := vitalsRcpt(2, 3, 4, 10, 10*time.Second)
	for name, tc := range map[string]struct {
		receipt  Receipt
		replaces bool
	}{
		// Lifecycle: ordering on the lifecycle first; ignoring it accepts the older one.
		"older lifecycle with a later receipt": {vitalsRcpt(1, 3, 4, 11, 20*time.Second), false},
		"newer lifecycle with an earlier time": {vitalsRcpt(3, 3, 4, 11, 5*time.Second), true},
		// Instance: ignoring it accepts a reply of a superseded endpoint instance.
		"older instance with a later receipt": {vitalsRcpt(2, 2, 4, 11, 20*time.Second), false},
		"newer instance with an earlier time": {vitalsRcpt(2, 4, 4, 11, 5*time.Second), true},
		// Generation: a reply of an earlier transport generation never replaces the held one.
		"older generation with a later receipt": {vitalsRcpt(2, 3, 3, 11, 20*time.Second), false},
		"newer generation with an earlier time": {vitalsRcpt(2, 3, 5, 11, 5*time.Second), true},
		// Request identity and time inside one generation: only a strictly later reply replaces.
		"the same receipt again":                  {vitalsRcpt(2, 3, 4, 10, 10*time.Second), false},
		"same generation, earlier time":           {vitalsRcpt(2, 3, 4, 12, 9*time.Second), false},
		"same generation, same time, new request": {vitalsRcpt(2, 3, 4, 12, 10*time.Second), false},
		"same generation, later time":             {vitalsRcpt(2, 3, 4, 12, 11*time.Second), true},
	} {
		t.Run(name, func(t *testing.T) {
			f := NewVitalsFeed()
			f.Vitals(VitalsObservation{Vitals: charging(true, 7400), Receipt: held})
			got := f.Vitals(VitalsObservation{Vitals: charging(false, 3600), Receipt: tc.receipt})
			if got != tc.replaces {
				t.Fatalf("taken = %v, want %v", got, tc.replaces)
			}
			wantSymbol, wantReceipt, wantWatts := SymbolConnectionConnected, held, semreg.Decimal{Coefficient: "74", Exponent10: 2}
			if tc.replaces {
				wantSymbol, wantReceipt, wantWatts = SymbolConnectionDisconnected, tc.receipt, semreg.Decimal{Coefficient: "36", Exponent10: 2}
			}
			if power, ok := f.View().Fact(ElementTotalActivePower); !ok || power.watts != wantWatts || power.Receipt != wantReceipt {
				t.Fatalf("power %+v ok=%v, want %+v from %+v", power, ok, wantWatts, wantReceipt)
			}
			fact := connectionOf(t, f)
			if fact.Symbol != wantSymbol || fact.Receipt != wantReceipt {
				t.Fatalf("fact %+v, want %s from %+v", fact, wantSymbol, wantReceipt)
			}
			if last, _ := f.Last(); last.Receipt != wantReceipt {
				t.Fatalf("the reply held carries %+v", last.Receipt)
			}
		})
	}
}

func TestVitalsReplacementOrdersByWallTimeAcrossClockEpochs(t *testing.T) {
	f := NewVitalsFeed()
	held := vitalsRcpt(1, 1, 1, 1, 10*time.Second)
	f.Vitals(VitalsObservation{Vitals: vehicle(true, true), Receipt: held})
	other := vitalsRcpt(1, 1, 1, 2, 0)
	other.ClockEpoch, other.Wall = "other", held.Wall.Add(time.Second)
	if !f.Vitals(VitalsObservation{Vitals: vehicle(false, true), Receipt: other}) {
		t.Fatal("a later wall receipt of another clock epoch was not taken")
	}
	earlier := vitalsRcpt(1, 1, 1, 3, time.Hour)
	earlier.ClockEpoch, earlier.Wall = "third", held.Wall
	if f.Vitals(VitalsObservation{Vitals: vehicle(true, true), Receipt: earlier}) {
		t.Fatal("an earlier wall receipt was taken on a monotonic value of another epoch")
	}
}

// Units and phase identity. Every member is filled; only the connection, on the
// connector, and the power, on the charger, are published, and no phase-subject
// fact or disposition exists.
func TestVitalsProjectOnlyConnectionAndPowerWhateverTheOtherMembersHold(t *testing.T) {
	filled := tesla.WCVitals{}
	v := reflect.ValueOf(&filled).Elem()
	for i := 0; i < v.NumField(); i++ {
		field := v.Field(i)
		field.FieldByName("Present").SetBool(true)
	}
	filled.VehicleConnected.Value = true
	filled.InstantaneousPowerWatts.Value = tesla.WCVitalsField[float32]{Value: 7400, Present: true}
	filled.InstantaneousLineCurrent.Value = tesla.WCVitalsField[float32]{Value: 32, Present: true}
	filled.VehicleAC.Value = tesla.WCVitalsVehicleAC{VoltageVrms: tesla.WCVitalsField[float32]{Value: 230, Present: true}}
	f := NewVitalsFeed()
	receipt := vitalsRcpt(1, 1, 1, 1, time.Second)
	f.Vitals(VitalsObservation{Vitals: filled, Receipt: receipt})
	view := f.View()
	want := []Fact{
		{Element: ElementConnection, Role: RoleConnector, Symbol: SymbolConnectionConnected, Receipt: receipt},
		{Element: ElementTotalActivePower, Role: RoleEVSE, Receipt: receipt, watts: semreg.Decimal{Coefficient: "74", Exponent10: 2}},
	}
	if !reflect.DeepEqual(view.Facts, want) || len(view.Dispositions) != 0 {
		t.Fatalf("view %+v", view)
	}
}

// The power is the exact value of the binary32 number, sign as read, up to the
// 18 decimal places that a canonical decimal holds.
func TestVitalsPowerIsTheExactBinary32Value(t *testing.T) {
	for name, tc := range map[string]struct {
		watts float32
		want  semreg.Decimal
	}{
		"integer":                   {7400, semreg.Decimal{Coefficient: "74", Exponent10: 2}},
		"fraction":                  {7400.5, semreg.Decimal{Coefficient: "74005", Exponent10: -1}},
		"zero":                      {0, semreg.Decimal{Coefficient: "0"}},
		"negative zero":             {float32(math.Copysign(0, -1)), semreg.Decimal{Coefficient: "0"}},
		"negative":                  {-1.5, semreg.Decimal{Coefficient: "-15", Exponent10: -1}},
		"negative integer":          {-200, semreg.Decimal{Coefficient: "-2", Exponent10: 2}},
		"next number above 32":      {math.Nextafter32(32, 33), semreg.Decimal{Coefficient: "32000003814697265625", Exponent10: -18}},
		"eighteen places":           {float32(math.Ldexp(1, -18)), semreg.Decimal{Coefficient: "3814697265625", Exponent10: -18}},
		"eighteen places, negative": {float32(-math.Ldexp(1, -18)), semreg.Decimal{Coefficient: "-3814697265625", Exponent10: -18}},
		"large":                     {float32(math.Ldexp(1, 100)), semreg.Decimal{Coefficient: "1267650600228229401496703205376"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := NewVitalsFeed()
			f.Vitals(VitalsObservation{Vitals: charging(true, tc.watts), Receipt: vitalsRcpt(1, 1, 1, 1, time.Second)})
			fact, ok := f.View().Fact(ElementTotalActivePower)
			if !ok || fact.watts != tc.want {
				t.Fatalf("power %+v ok=%v, want %+v", fact.watts, ok, tc.want)
			}
			if err := fact.watts.Validate(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// An absent wrapper, a number that is not finite and a number that a canonical
// decimal cannot hold give no power; the connection of the same reply is stated
// all the same.
func TestVitalsWithoutAPublishablePowerKeepTheConnection(t *testing.T) {
	absent := charging(true, 7400)
	absent.InstantaneousPowerWatts.Present = false
	for name, vitals := range map[string]tesla.WCVitals{
		"absent wrapper":      absent,
		"not a number":        charging(true, float32(math.NaN())),
		"positive infinity":   charging(true, float32(math.Inf(1))),
		"negative infinity":   charging(true, float32(math.Inf(-1))),
		"nineteen places":     charging(true, float32(math.Ldexp(1, -19))),
		"more places than 18": charging(true, 0.1),
		"smallest, negative":  charging(true, -math.SmallestNonzeroFloat32),
	} {
		t.Run(name, func(t *testing.T) {
			f := NewVitalsFeed()
			f.Vitals(VitalsObservation{Vitals: vitals, Receipt: vitalsRcpt(1, 1, 1, 1, time.Second)})
			view := f.View()
			if len(view.Facts) != 1 || view.Facts[0].Element != ElementConnection || view.Facts[0].Symbol != SymbolConnectionConnected || len(view.Dispositions) != 0 {
				t.Fatalf("view %+v", view)
			}
		})
	}
}

func TestVitalsNativeOnlyListNamesEveryOtherMemberOnce(t *testing.T) {
	seen := map[string]bool{}
	for _, native := range NativeOnlyVitals() {
		if seen[native.Field] || native.Reason == "" {
			t.Fatalf("entry %+v is repeated or without a reason", native)
		}
		seen[native.Field] = true
	}
	typ := reflect.TypeOf(tesla.WCVitals{})
	for i := 0; i < typ.NumField(); i++ {
		name := typ.Field(i).Name
		if name == "VehicleConnected" || name == "InstantaneousPowerWatts" {
			if seen[name] {
				t.Fatalf("%s is projected and also listed as native", name)
			}
			continue
		}
		if !seen[name] {
			t.Fatalf("member %s has no decision", name)
		}
		delete(seen, name)
	}
	if len(seen) != 0 {
		t.Fatalf("entries name no member: %v", seen)
	}
}

// Units are those the specification states for the member (TEDAPI
// Specification §6.6.1); the line current's unit is provisional there.
func TestVitalsNativeOnlyMembersKeepTheirSpecifiedUnits(t *testing.T) {
	want := map[string]string{
		"UptimeSeconds": "s", "SessionDurationSeconds": "s", "PCBATempC": "°C", "HandleTempC": "°C", "MCUTempC": "°C",
		"InputThermopileV": "V", "ProxV": "V", "PilotHighV": "V", "PilotLowV": "V", "VehicleAC": "V (rms)",
		"GroundResistanceOhms": "Ω", "LineEarthVrms": "V (rms)", "NeutralEarthVrms": "V (rms)",
		"InstantaneousLineCurrent": "A (Provisional)",
		"ContactorClosed":          "", "FaultStatus": "", "VIN": "", "ScheduledChargingStatus": "", "OCPPStatus": "",
		"PowershareSessionState": "", "DryContactControlState": "", "SmartChargingReason": "",
	}
	for _, native := range NativeOnlyVitals() {
		if unit, ok := want[native.Field]; !ok || unit != native.Unit {
			t.Fatalf("%s: unit %q, want %q (listed %v)", native.Field, native.Unit, unit, ok)
		}
		delete(want, native.Field)
	}
	if len(want) != 0 {
		t.Fatalf("members missing from the list: %v", want)
	}
}

// vitalsRun starts a reader on the scripted line with the build label given
// and the operations configured; push scripts the polls the first cycle makes.
func vitalsRun(t *testing.T, build string, cfg ChargerConfig, push func(*scriptedEndpoint)) (*ChargerReader, *fakeSession, *charger, *clock) {
	t.Helper()
	return vitalsRunAs(t, build, cfg, syntheticPublication(), push)
}

func vitalsRunAs(t *testing.T, build string, cfg ChargerConfig, pub ChargerPublication, push func(*scriptedEndpoint)) (*ChargerReader, *fakeSession, *charger, *clock) {
	t.Helper()
	cfg.Version = build
	c := newCharger(t)
	clk := &clock{at: time.Unix(5, 0)}
	c.deps.Now = clk.now
	open := c.deps.Open
	c.deps.Open = func(config modbus.RTUProductionConfig) (tesla.Gen3ReadEndpoint, error) {
		endpoint, err := open(config)
		if err == nil && c.opens == 1 {
			push(c.endpoint)
		}
		return endpoint, err
	}
	reader, err := NewChargerReader(cfg, pub, c.deps)
	if err != nil || reader == nil {
		t.Fatalf("reader %v err %v", reader, err)
	}
	session := &fakeSession{}
	if err := reader.Start(context.Background(), session); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { reader.Stop(context.Background()) })
	return reader, session, c, clk
}

func vitalsOnlyConfig() ChargerConfig {
	return syntheticConfig(tesla.FC100OperationWCGetVitals)
}

func pushVitals(e *scriptedEndpoint, body []byte) {
	e.push(step{echo: true, terminal: terminal(6, 2, body)})
}

func TestVitalsReadPublishesTheConnectionOnTheConnector(t *testing.T) {
	reader, session, _, _ := vitalsRun(t, identifiedBuild, vitalsOnlyConfig(), func(e *scriptedEndpoint) {
		pushVitals(e, vitalsReply(flagMember(3, true), flagMember(4, true), wrapperMember(22, floatBits(7400)), wrapperMember(24, floatBits(32)),
			wrapperMember(15, floatBits(230))))
	})
	waitFor(t, "the first batch", func() bool { return len(session.committed()) == 1 })
	fact := candidateOf(t, session.committed(), ElementConnection)
	if fact.Value == nil || fact.Value.Symbol == nil || fact.Value.Symbol.Namespace != "evse.status.connection" || fact.Value.Symbol.Token != "connected" {
		t.Fatalf("value %+v", fact.Value)
	}
	if got := fact.Key.Dimensions[0]; got.ID != "evse.dimension.connector" || *got.Value.Text != "connector-a" {
		t.Fatalf("the fact is not on the connector subject: %+v", got)
	}
	if fact.Evidence[0].Kind != "native.tesla.wc3.vitals" {
		t.Fatalf("evidence kind %s", fact.Evidence[0].Kind)
	}
	published := map[string]bool{}
	for _, f := range session.committed()[0].FactUpserts {
		published[string(f.Key.FactID)] = true
	}
	if len(published) != 2 || !published[ElementConnection] || !published[ElementTotalActivePower] {
		t.Fatalf("published elements %v", published)
	}
	if last, ok := reader.Vitals().Last(); !ok || !last.Vitals.InstantaneousPowerWatts.Present || last.Vitals.InstantaneousPowerWatts.Value.Value != 7400 {
		t.Fatalf("the typed vitals are not retained as received: %+v", last)
	}
}

// A later read of the same build replaces the state; the omitted flag reads as
// not connected and the fact's revision advances.
func TestVitalsLaterReadReplacesTheConnection(t *testing.T) {
	reader, session, c, clk := vitalsRun(t, identifiedBuild, vitalsOnlyConfig(), func(e *scriptedEndpoint) {
		pushVitals(e, vitalsReply(flagMember(4, true)))
	})
	waitFor(t, "the first batch", func() bool { return len(session.committed()) == 1 })
	first := candidateOf(t, session.committed(), ElementConnection)
	pushVitals(c.endpoint, vitalsReply(flagMember(3, false)))
	clk.set(time.Unix(100, 0))
	records, err := reader.Acquisition().PollOnce(context.Background())
	if err != nil || len(records) != 1 {
		t.Fatalf("poll: %v %d", err, len(records))
	}
	if err := reader.IngestPolled(context.Background(), records[0]); err != nil {
		t.Fatal(err)
	}
	if len(session.committed()) != 2 {
		t.Fatalf("batches %d", len(session.committed()))
	}
	second := candidateOf(t, session.committed(), ElementConnection)
	if second.Value.Symbol.Token != "disconnected" || second.Revision == first.Revision {
		t.Fatalf("first %+v second %+v", first.Value.Symbol, second.Value.Symbol)
	}
}

// A reply without the vitals member and a build without typed vitals never
// make a fact: nothing is made up from an absent member.
func TestVitalsWithoutTypedMessageLeaveNoFact(t *testing.T) {
	for name, tc := range map[string]struct {
		build string
		body  []byte
	}{
		"identified build, no vitals member": {identifiedBuild, []byte{0x7a, 0x02, 0xaa, 0xbb}},
		"other build, vitals member present": {otherBuild, vitalsReply(flagMember(4, true))},
	} {
		t.Run(name, func(t *testing.T) {
			reader, session, c, _ := vitalsRun(t, tc.build, vitalsOnlyConfig(), func(e *scriptedEndpoint) { pushVitals(e, tc.body) })
			waitFor(t, "the poll", func() bool { return len(c.endpoint.sent()) == 1 })
			waitFor(t, "the retained read", func() bool {
				retained, ok := reader.Acquisition().Retained(tesla.FC100OperationWCGetVitals)
				return ok && retained.HasLastGood
			})
			if _, ok := reader.View().Fact(ElementConnection); ok {
				t.Fatal("a connection fact was made")
			}
			if _, ok := reader.Vitals().Last(); ok {
				t.Fatal("a reply was fed")
			}
			for _, batch := range session.committed() {
				for _, f := range batch.FactUpserts {
					if string(f.Key.FactID) == ElementConnection {
						t.Fatal("a connection candidate was staged")
					}
				}
			}
		})
	}
}

// Only an acknowledged read of the vitals operation of this endpoint and node
// is fed. Each row changes one field of a later real read and must change nothing.
func TestVitalsReadOfAnotherIdentityIsNotFed(t *testing.T) {
	reader, session, c, clk := vitalsRun(t, identifiedBuild, vitalsOnlyConfig(), func(e *scriptedEndpoint) {
		pushVitals(e, vitalsReply(flagMember(4, true)))
	})
	waitFor(t, "the first batch", func() bool { return len(session.committed()) == 1 })
	held, _ := reader.Vitals().Last()
	pushVitals(c.endpoint, vitalsReply(flagMember(3, false)))
	clk.set(time.Unix(100, 0))
	records, err := reader.Acquisition().PollOnce(context.Background())
	if err != nil || len(records) != 1 {
		t.Fatalf("poll: %v %d", err, len(records))
	}
	for _, name := range []string{"another endpoint", "another node", "no request", "another operation", "not acknowledged"} {
		record := records[0]
		switch name {
		case "another endpoint":
			record.Endpoint = "another-endpoint"
		case "another node":
			record.Node++
		case "no request":
			record.RequestID = 0
		case "another operation":
			record.Operation = tesla.FC100OperationWCGetLifetimeStats
		case "not acknowledged":
			record.State = tesla.Gen3ReadEvidenceIndeterminate
		}
		if reader.ingestVitals(record) {
			t.Fatalf("%s: the read was fed", name)
		}
		if last, _ := reader.Vitals().Last(); last.Receipt != held.Receipt {
			t.Fatalf("%s: the reply held changed", name)
		}
	}
	if !reader.ingestVitals(records[0]) {
		t.Fatal("the unchanged read was not fed")
	}
}

// The vitals leave the readback facts as the readback produced them, and the
// readback facts leave the connection as the vitals produced it.
func TestVitalsAndReadbackFactsStayIndependent(t *testing.T) {
	cfg := syntheticConfig(append(append([]tesla.FC100Operation(nil), fiveOperations...), tesla.FC100OperationWCGetProvisional)...)
	cfg.ProvisionalReadbackQualified = true
	reader, _, _, _ := vitalsRun(t, identifiedBuild, cfg, func(e *scriptedEndpoint) {
		for _, op := range cfg.Operations {
			if op == tesla.FC100OperationWCGetVitals {
				pushVitals(e, vitalsReply(flagMember(4, true)))
				continue
			}
			pushPolls(e, []tesla.FC100Operation{op}, scalars{limit: u(16), timeout: u(600), inhibit: b(false), configured: u(32)})
		}
	})
	waitFor(t, "the batch with the readback", func() bool {
		view := reader.View()
		_, a := view.Fact(ElementConnection)
		_, b := view.Fact(ElementAllocatedCurrent)
		return a && b
	})
	view := reader.View()
	wantNone(t, view, ElementConfiguredCurrent)
	if last, ok := reader.Feed().LastProvisional(); !ok || !last.Readback.HasConfiguredCurrent || last.Readback.ConfiguredCurrentAmps != 32 {
		t.Fatalf("native field 2 was not retained: %+v", last)
	}
	wantAmps(t, view, ElementAllocatedCurrent, 16)
	if fact, _ := view.Fact(ElementConnection); fact.Symbol != SymbolConnectionConnected {
		t.Fatalf("connection %+v", fact)
	}
	if err := reader.IngestPersistent(context.Background(), tesla.PersistentSettingsResult{}); err != nil {
		t.Fatal(err)
	}
	if fact, ok := reader.View().Fact(ElementConnection); !ok || fact.Symbol != SymbolConnectionConnected {
		t.Fatalf("an unrelated feed changed the connection: %+v", fact)
	}
}

// acquireAndIngest scripts one reply for the operation, reads it and hands the
// record to the reader, and returns the one batch that this commits.
func acquireAndIngest(t *testing.T, reader *ChargerReader, session *fakeSession, c *charger, op tesla.FC100Operation, reply []byte) semreg.PublicationBatch {
	t.Helper()
	before := len(session.committed())
	c.endpoint.push(step{echo: true, terminal: reply})
	record, err := reader.Acquisition().Acquire(context.Background(), op)
	if err != nil {
		t.Fatal(err)
	}
	if err := reader.IngestPolled(context.Background(), record); err != nil {
		t.Fatal(err)
	}
	batches := session.committed()
	if len(batches) != before+1 {
		t.Fatalf("batches %d, want %d", len(batches), before+1)
	}
	return batches[before]
}

func upsertsByElement(batch semreg.PublicationBatch) map[string][]semreg.FactCandidate {
	out := map[string][]semreg.FactCandidate{}
	for _, f := range batch.FactUpserts {
		out[string(f.Key.FactID)] = append(out[string(f.Key.FactID)], f)
	}
	return out
}

func assertWatts(t *testing.T, candidate semreg.FactCandidate, number semreg.Decimal) {
	t.Helper()
	if candidate.Value == nil || candidate.Value.Quantity == nil || *candidate.Value.Quantity != (semreg.Quantity{Number: number, Unit: "unit.watt"}) {
		t.Fatalf("power = %+v, want %+v W", candidate.Value, number)
	}
}

func TestVitalsReadPublishesThePowerOnTheCharger(t *testing.T) {
	pub := graphPublication()
	reader, session, _, _ := vitalsRunAs(t, identifiedBuild, vitalsOnlyConfig(), pub, func(e *scriptedEndpoint) {
		pushVitals(e, vitalsReply(flagMember(3, true), flagMember(4, true), powerMember(7400)))
	})
	waitFor(t, "the first batch", func() bool { return len(session.committed()) == 1 })
	first := session.committed()[0]
	var chargerResource semreg.ResourceID
	for _, resource := range first.ResourceUpserts {
		if resource.Kind == KindEVSE {
			chargerResource = resource.ResourceID
		}
	}
	upserts := upsertsByElement(first)
	if len(upserts[ElementTotalActivePower]) != 1 || len(upserts[ElementConnection]) != 1 {
		t.Fatalf("upserts %+v", upserts)
	}
	power, connection := upserts[ElementTotalActivePower][0], upserts[ElementConnection][0]
	assertWatts(t, power, semreg.Decimal{Coefficient: "74", Exponent10: 2})
	if len(power.Key.Dimensions) != 1 || power.Key.Dimensions[0].ID != "evse.dimension.evse" || chargerResource == "" || *power.Key.Dimensions[0].Value.Text != string(chargerResource) {
		t.Fatalf("the power is not on the charger resource %q: %+v", chargerResource, power.Key)
	}
	last, ok := reader.Vitals().Last()
	if !ok {
		t.Fatal("no reply is held")
	}
	receipt := last.Receipt
	evidence := reader.pub.evidence("native.tesla.wc3.vitals", string(pub.Asset), ElementTotalActivePower, strconv.FormatUint(receipt.Lifecycle, 10), strconv.FormatUint(receipt.Generation, 10), strconv.FormatUint(receipt.RequestID, 10))
	if len(power.Evidence) != 1 || power.Evidence[0] != evidence {
		t.Fatalf("evidence %+v, want %+v", power.Evidence, evidence)
	}
	if power.Times != connection.Times || power.Times.ReceivedAt != reader.pub.wall(receipt.Wall) ||
		power.Times.ReceiptMonotonic != reader.pub.mono(reader.pub.receiptEpoch(receipt), receipt.Mono) {
		t.Fatalf("receipt times %+v, want those of %+v", power.Times, receipt)
	}
	// The graph kernel with the EVSE pack admits the batches and holds the fact.
	held := candidateByID(applyStationBatches(t, pub, session.committed()))
	assertWatts(t, held[power.CandidateID], semreg.Decimal{Coefficient: "74", Exponent10: 2})
}

// Zero is a value. A later reply without the wrapper, or with a number that
// gives no power, takes the power away and leaves the connection of that reply.
func TestVitalsLaterReplyReplacesOrTakesAwayThePower(t *testing.T) {
	pub := graphPublication()
	reader, session, c, clk := vitalsRunAs(t, identifiedBuild, vitalsOnlyConfig(), pub, func(e *scriptedEndpoint) {
		pushVitals(e, vitalsReply(flagMember(4, true), powerMember(7400)))
	})
	waitFor(t, "the first batch", func() bool { return len(session.committed()) == 1 })
	id := candidateOf(t, session.committed(), ElementTotalActivePower).CandidateID
	clk.set(time.Unix(100, 0))
	connected := flagMember(4, true)
	present := true
	for _, tc := range []struct {
		name  string
		reply []byte
		watts *semreg.Decimal
		token string
	}{
		{"zero", vitalsReply(connected, powerMember(0)), &semreg.Decimal{Coefficient: "0"}, "connected"},
		{"empty wrapper", vitalsReply(connected, wrapperMember(22, nil)), &semreg.Decimal{Coefficient: "0"}, "connected"},
		{"no wrapper", vitalsReply(connected), nil, "connected"},
		{"a value again", vitalsReply(connected, powerMember(3600)), &semreg.Decimal{Coefficient: "36", Exponent10: 2}, "connected"},
		{"not a number", vitalsReply(connected, powerMember(float32(math.NaN()))), nil, "connected"},
		{"a value after it", vitalsReply(connected, powerMember(11000)), &semreg.Decimal{Coefficient: "11", Exponent10: 3}, "connected"},
		{"infinity", vitalsReply(connected, powerMember(float32(math.Inf(1)))), nil, "connected"},
		{"a value once more", vitalsReply(connected, powerMember(5000)), &semreg.Decimal{Coefficient: "5", Exponent10: 3}, "connected"},
		{"more places than 18", vitalsReply(connected, powerMember(0.1)), nil, "connected"},
		{"no vehicle and no wrapper", vitalsReply(flagMember(3, false)), nil, "disconnected"},
	} {
		batch := acquireAndIngest(t, reader, session, c, tesla.FC100OperationWCGetVitals, terminal(6, 2, tc.reply))
		upserts := upsertsByElement(batch)
		if len(upserts[ElementConnection]) != 1 || upserts[ElementConnection][0].Value.Symbol.Token != tc.token {
			t.Fatalf("%s: connection %+v", tc.name, upserts[ElementConnection])
		}
		if tc.watts != nil {
			if len(upserts[ElementTotalActivePower]) != 1 || len(batch.FactWithdrawals) != 0 {
				t.Fatalf("%s: %+v", tc.name, batch)
			}
			assertWatts(t, upserts[ElementTotalActivePower][0], *tc.watts)
		} else {
			want := []semreg.CandidateID{}
			if present {
				want = []semreg.CandidateID{id}
			}
			if len(upserts[ElementTotalActivePower]) != 0 || len(batch.FactWithdrawals) != len(want) || len(want) == 1 && batch.FactWithdrawals[0] != id {
				t.Fatalf("%s: upserts %+v withdrawals %v", tc.name, upserts[ElementTotalActivePower], batch.FactWithdrawals)
			}
		}
		present = tc.watts != nil
		held, ok := candidateByID(applyStationBatches(t, pub, session.committed()))[id]
		if ok != present {
			t.Fatalf("%s: a current power candidate is held = %v, want %v", tc.name, ok, present)
		}
		if present {
			assertWatts(t, held, *tc.watts)
		}
		if _, ok := reader.View().Fact(ElementTotalActivePower); ok != present {
			t.Fatalf("%s: a power fact is in the view = %v", tc.name, ok)
		}
	}
}

// A vitals reply replaces the power and the connection and leaves the current
// limits; a readback reply replaces the current limits and leaves both.
func TestVitalsPowerAndCurrentLimitsReplaceEachOtherIndependently(t *testing.T) {
	cfg := syntheticConfig(tesla.FC100OperationWCGetVitals, tesla.FC100OperationWCGetProvisional)
	cfg.ProvisionalReadbackQualified = true
	readback := func(limit uint32) []byte {
		return terminal(6, 28, readbackBody(scalars{limit: u(limit), timeout: u(600), inhibit: b(false), configured: u(32)}))
	}
	reader, session, c, _ := vitalsRun(t, identifiedBuild, cfg, func(e *scriptedEndpoint) {
		pushVitals(e, vitalsReply(flagMember(4, true), powerMember(7400)))
		e.push(step{echo: true, terminal: readback(16)})
	})
	waitFor(t, "both publications", func() bool {
		view := reader.View()
		_, a := view.Fact(ElementTotalActivePower)
		_, b := view.Fact(ElementAllocatedCurrent)
		return a && b && len(session.committed()) == 2
	})
	power, _ := reader.View().Fact(ElementTotalActivePower)
	connection, _ := reader.View().Fact(ElementConnection)

	batch := acquireAndIngest(t, reader, session, c, tesla.FC100OperationWCGetProvisional, readback(12))
	upserts := upsertsByElement(batch)
	if len(upserts[ElementAllocatedCurrent]) != 1 || len(upserts[ElementTotalActivePower]) != 0 || len(upserts[ElementConnection]) != 0 || len(batch.FactWithdrawals) != 0 {
		t.Fatalf("a readback reply changed the vitals facts: %+v", batch)
	}
	if got, ok := reader.View().Fact(ElementTotalActivePower); !ok || got != power {
		t.Fatalf("power %+v", got)
	}
	if got, ok := reader.View().Fact(ElementConnection); !ok || got != connection {
		t.Fatalf("connection %+v", got)
	}
	allocated, _ := reader.View().Fact(ElementAllocatedCurrent)

	for _, tc := range []struct {
		name               string
		reply              []byte
		power, withdrawals int
	}{
		{"a new power", vitalsReply(flagMember(4, true), powerMember(3600)), 1, 0},
		{"no power", vitalsReply(flagMember(4, true)), 0, 1},
	} {
		batch = acquireAndIngest(t, reader, session, c, tesla.FC100OperationWCGetVitals, terminal(6, 2, tc.reply))
		upserts = upsertsByElement(batch)
		if len(batch.FactUpserts) != 1+tc.power || len(upserts[ElementConnection]) != 1 || len(upserts[ElementTotalActivePower]) != tc.power || len(batch.FactWithdrawals) != tc.withdrawals {
			t.Fatalf("%s: %+v", tc.name, batch)
		}
		if got, ok := reader.View().Fact(ElementAllocatedCurrent); !ok || got != allocated {
			t.Fatalf("%s: the current limit changed: %+v", tc.name, got)
		}
	}
}
