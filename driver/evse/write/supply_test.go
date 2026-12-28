package write

import (
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-modbusreg/driver/evse/reader"
	"github.com/Project-Helianthus/helianthus-modbusreg/tesla"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/operation"
)

func stateArg(symbol string) semreg.TypedField {
	i := strings.LastIndex(symbol, ".")
	return semreg.TypedField{ID: SupplyArgumentID, Value: semreg.Value{Kind: semreg.ValueSymbol,
		Symbol: &semreg.Symbol{Namespace: semreg.DefinitionID(symbol[:i]), Token: symbol[i+1:], Known: true}}}
}

func currentArg(id semreg.DefinitionID, coefficient string, exponent int32) semreg.TypedField {
	field := quantityArg(amperes(coefficient, exponent))
	field.ID = id
	return field
}

func untilArg(at time.Time, clock semreg.DefinitionID) semreg.TypedField {
	return semreg.TypedField{ID: ChargingUntilID, Value: semreg.Value{Kind: semreg.ValueTime, Time: &semreg.TimePoint{
		UnixNanoseconds: semreg.Int64(strconv.FormatInt(at.UnixNano(), 10)), ClockID: clock, UncertaintyNS: "0"}}}
}

var (
	enable  = stateArg(reader.SymbolSupplyChargingEnabled)
	disable = stateArg(reader.SymbolSupplyDisabled)
	amps16  = currentArg(ArgumentID, "16", 0)
)

func (r *rig) supplyDispatch(args ...semreg.TypedField) driver.Dispatch {
	d := r.dispatch(args...)
	capability, service := r.pub.CapabilityInstanceIdentifier(reader.SetSupply), r.pub.ServiceInstanceIdentifier(reader.SetSupply)
	d.Request.Operation = definition(SupplyOperationID)
	d.Request.CapabilityInstanceID, d.Route.CapabilityInstance, d.Route.ServiceInstance = capability, capability, service
	d.Guard.CapabilityInstance, d.Guard.ServiceInstance = capability, service
	return d
}

// supply executes one command of the supply operation at the present instant of
// the clock, and at second 1001 before any command moved it.
func (r *rig) supply(args ...semreg.TypedField) driver.Completion {
	r.t.Helper()
	if r.clk.Now().Before(unix(1001)) {
		r.clk.set(unix(1001))
	}
	completion, err := r.writer.Execute(ctxb(), r.supplyDispatch(args...))
	if err != nil {
		r.t.Fatal(err)
	}
	if err := completion.Validate(); err != nil {
		r.t.Fatalf("the completion is not valid: %v", err)
	}
	return completion
}

func (r *rig) published() string {
	f, ok := r.reader.View().Fact(reader.ElementSupply)
	if !ok {
		return ""
	}
	return f.Symbol
}

// committed is the supply state of the publication the session holds. published
// is the reader's own evaluation, which takes a readback before it is committed.
func (r *rig) committed() string {
	r.session.mu.Lock()
	defer r.session.mu.Unlock()
	id := r.pub.EVSECandidateIdentifier(reader.ElementSupply)
	for _, envelope := range r.session.snapshot.Facts {
		for _, candidate := range envelope.Candidates {
			if scopedAs(id, candidate.CandidateID) && candidate.Value != nil && candidate.Value.Symbol != nil {
				return "evse.status.supply." + candidate.Value.Symbol.Token
			}
		}
	}
	return ""
}

// wantSupply requires the state in the reader's evaluation and in the committed
// publication.
func (r *rig) wantSupply(symbol string) {
	r.t.Helper()
	if view, committed := r.published(), r.committed(); view != symbol || committed != symbol {
		r.t.Fatalf("published %q, committed %q, want %q", view, committed, symbol)
	}
}

// completed returns after the exchange under way has ended. The peer logs a
// request before it answers it; the writer holds its lifecycle lock from before
// that request until the publication of the readback has returned.
func (r *rig) completed() {
	r.writer.mu.Lock()
	defer r.writer.mu.Unlock()
}

// confirmed requires a completion that the supply state of its own readback
// confirms.
func (r *rig) confirmed(c driver.Completion, symbol string) {
	r.t.Helper()
	if c.Outcome != operation.OutcomeApplied || c.Readback == nil || c.Readback.Relation != operation.ReadbackConfirms {
		r.t.Fatalf("outcome %s readback %+v steps %+v", c.Outcome, c.Readback, c.CompoundExecution.Steps)
	}
	if want := r.pub.EVSECandidateIdentifier(reader.ElementSupply); c.Readback.CandidateID != want {
		r.t.Fatalf("the readback names %s, want %s", c.Readback.CandidateID, want)
	}
	for _, envelope := range c.ReadbackSnapshot.Facts {
		for _, candidate := range envelope.Candidates {
			if candidate.CandidateID == c.Readback.CandidateID {
				if got := "evse.status.supply." + candidate.Value.Symbol.Token; got != symbol {
					r.t.Fatalf("the readback candidate is %s, want %s", got, symbol)
				}
			}
		}
	}
	if got := r.published(); got != symbol {
		r.t.Fatalf("published %q, want %q", got, symbol)
	}
}

func refusalReason(t *testing.T, c driver.Completion) string {
	t.Helper()
	if c.Outcome != operation.OutcomeFailedNoContact || c.Dispatch == nil || c.Dispatch.Delivery != operation.DeliveryNotSent || c.Readback != nil {
		t.Fatalf("outcome %s dispatch %+v", c.Outcome, c.Dispatch)
	}
	steps := c.CompoundExecution.Steps
	return steps[len(steps)-1].Reason
}

func TestTheSupplyFollowsAnEnableAndADisable(t *testing.T) {
	r := newRig(t)
	r.setFor(device(16, 900, false))
	if got := r.published(); got != "" {
		t.Fatalf("published %q before any set", got)
	}
	r.confirmed(r.supply(amps16, enable), reader.SymbolSupplyChargingEnabled)
	r.wantLog("t25(16,900,false)", "t27")
	r.exchange(device(6, 900, true), 1100, 1102)
	r.confirmed(r.supply(disable), reader.SymbolSupplyDisabled)
	r.wantLog("t25(16,900,false)", "t27", "t25(6,900,true)", "t27")
	r.exchange(device(16, 900, false), 1200, 1202)
	r.confirmed(r.supply(amps16, enable), reader.SymbolSupplyChargingEnabled)
	// A later read without a pause keeps what the set established; one with a
	// pause replaces it.
	r.seed(device(16, 800, false), 1300)
	if got := r.published(); got != reader.SymbolSupplyChargingEnabled {
		t.Fatalf("published %q after a later read", got)
	}
	r.seed(device(6, 800, true), 1400)
	if got := r.published(); got != reader.SymbolSupplyDisabled {
		t.Fatalf("published %q after a read of a pause", got)
	}
}

func TestTheSupplyRowDeclaresTheOperationOnTheCharger(t *testing.T) {
	row := SupplyRow()
	if row.SubjectRole != SupplySubjectRole || row.Service.ID != SupplyServiceID || row.Capability.ID != SupplyCapabilityID ||
		row.Write == nil || row.Write.Operation.ID != SupplyOperationID || row.Write.Argument != SupplyArgumentID ||
		row.Write.TargetRow != TargetRow || row.Write.ReadbackRow != ReadbackRow {
		t.Fatalf("%+v", row)
	}
}

func TestAMaximumIsRoundedDownToWholeAmperes(t *testing.T) {
	for name, tc := range map[string]struct {
		args []semreg.TypedField
		want uint32
	}{
		"16.4 A":                  {[]semreg.TypedField{currentArg(ArgumentID, "164", -1), enable}, 16},
		"16.999 A":                {[]semreg.TypedField{currentArg(ArgumentID, "16999", -3), enable}, 16},
		"6.9 A":                   {[]semreg.TypedField{currentArg(ArgumentID, "69", -1), enable}, 6},
		"a minimum of the set":    {[]semreg.TypedField{currentArg(ArgumentID, "164", -1), currentArg(MinimumCurrentID, "16", 0), enable}, 16},
		"a minimum below the set": {[]semreg.TypedField{amps16, currentArg(MinimumCurrentID, "6", 0), enable}, 16},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.setFor(device(tc.want, 900, false))
			r.confirmed(r.supply(tc.args...), reader.SymbolSupplyChargingEnabled)
			want := "t25(" + strconv.FormatUint(uint64(tc.want), 10) + ",900,false)"
			r.wantLog(want, "t27")
		})
	}
}

// Every refused command of the supply operation is answered with its reason
// and hands the peer nothing.
func TestTheSupplyOperationRefusesBeforeAnySend(t *testing.T) {
	later := untilArg(unix(5000), "clock.utc")
	for name, tc := range map[string]struct {
		args   []semreg.TypedField
		reason string
	}{
		"5.9 A":                       {[]semreg.TypedField{currentArg(ArgumentID, "59", -1), enable}, ReasonBelowFloor},
		"0 A":                         {[]semreg.TypedField{currentArg(ArgumentID, "0", 0), enable}, ReasonBelowFloor},
		"a tiny current":              {[]semreg.TypedField{currentArg(ArgumentID, "7", -9), enable}, ReasonBelowFloor},
		"a negative current":          {[]semreg.TypedField{currentArg(ArgumentID, "-16", 0), enable}, ReasonNegative},
		"a current out of range":      {[]semreg.TypedField{currentArg(ArgumentID, "1", 30), enable}, ReasonOutOfRange},
		"a minimum above the maximum": {[]semreg.TypedField{amps16, currentArg(MinimumCurrentID, "20", 0), enable}, ReasonMinimumCurrent},
		"a minimum above the amperes that are sent": {
			[]semreg.TypedField{currentArg(ArgumentID, "164", -1), currentArg(MinimumCurrentID, "162", -1), enable}, ReasonMinimumCurrent},
		"a huge minimum":                  {[]semreg.TypedField{amps16, currentArg(MinimumCurrentID, "1", 2000000000), enable}, ReasonMinimumCurrent},
		"discharging":                     {[]semreg.TypedField{stateArg(SymbolDischargingEnabled)}, ReasonDischarging},
		"the end of discharging":          {[]semreg.TypedField{{ID: DischargingUntilID, Value: later.Value}, enable}, ReasonDischargingUntil},
		"the discharge current":           {[]semreg.TypedField{currentArg(MaximumDischargeID, "16", 0), enable}, ReasonMaximumDischarge},
		"the discharge current, disabled": {[]semreg.TypedField{currentArg(MaximumDischargeID, "16", 0), disable}, ReasonMaximumDischarge},
		"enabled both ways":               {[]semreg.TypedField{stateArg("evse.status.supply.enabled")}, ReasonSupplyState},
		"a diagnostic state":              {[]semreg.TypedField{stateArg("evse.status.supply.disabled_diagnostics")}, ReasonSupplyState},
		"disabled with a current":         {[]semreg.TypedField{amps16, disable}, ReasonDisabledParameter},
		"disabled with a minimum":         {[]semreg.TypedField{currentArg(MinimumCurrentID, "6", 0), disable}, ReasonDisabledParameter},
		"disabled with an end":            {[]semreg.TypedField{later, disable}, ReasonDisabledParameter},
		"an end that passed":              {[]semreg.TypedField{amps16, untilArg(unix(1001), "clock.utc"), enable}, ReasonEndPassed},
		"an end on another clock":         {[]semreg.TypedField{amps16, untilArg(unix(5000), "clock.other"), enable}, ReasonEndTime},
		"an end on the wall clock name":   {[]semreg.TypedField{amps16, untilArg(unix(5000), "wall.utc"), enable}, ReasonEndTime},
		"no state":                        {[]semreg.TypedField{amps16}, ReasonSupplyArguments},
		"the state twice":                 {[]semreg.TypedField{enable, disable}, ReasonSupplyArguments},
		"another parameter":               {[]semreg.TypedField{currentArg("evse.limit.configured_current", "16", 0), enable}, ReasonSupplyArguments},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.seed(idle(32), 990)
			if got := refusalReason(t, r.supply(tc.args...)); got != tc.reason {
				t.Fatalf("reason %q, want %q", got, tc.reason)
			}
			r.wantLog()
		})
	}
	t.Run("another charger", func(t *testing.T) {
		r := newRig(t)
		d := r.supplyDispatch(disable)
		other := "evse-b"
		d.ExpectedEffect.Fact = semreg.FactKey{PackID: evsePack.ID, PackVersion: evsePack.Version, FactID: SupplyArgumentID,
			Dimensions: []semreg.Dimension{{ID: SupplyDimensionID, Value: semreg.Value{Kind: semreg.ValueText, Text: &other}}}}
		c, err := r.writer.Execute(ctxb(), d)
		if err != nil || refusalReason(t, c) != ReasonForeignRoute {
			t.Fatalf("%v %+v", err, c)
		}
		r.wantLog()
	})
	t.Run("the capability of the connector", func(t *testing.T) {
		r := newRig(t)
		d := r.supplyDispatch(disable)
		d.Route.CapabilityInstance = r.pub.CapabilityInstanceIdentifier(reader.SetAllocated)
		c, err := r.writer.Execute(ctxb(), d)
		if err != nil || refusalReason(t, c) != ReasonForeignRoute {
			t.Fatalf("%v %+v", err, c)
		}
		r.wantLog()
	})
	t.Run("a build without a setter", func(t *testing.T) {
		r := newRig(t, withoutReadbackWindow)
		if got := refusalReason(t, r.supply(disable)); got != ReasonNotWritable {
			t.Fatalf("%q", got)
		}
		if len(r.session.live()) != 0 || len(r.session.recordedRoutes()) != 0 {
			t.Fatal("an operation is offered")
		}
		r.wantLog()
	})
}

// The configured current bounds no set of the supply operation either.
func TestTheSupplyOperationSendsACurrentAboveTheConfiguredOne(t *testing.T) {
	r := newRig(t)
	r.seed(idle(16), 990)
	r.setFor(device(20, 900, false))
	r.confirmed(r.supply(currentArg(ArgumentID, "20", 0), enable), reader.SymbolSupplyChargingEnabled)
	r.wantLog("t25(20,900,false)", "t27")
}

func TestAnEnableWithoutACurrentIsTheRelease(t *testing.T) {
	t.Run("24.44.3", func(t *testing.T) {
		r := newRig(t)
		r.ep.push(r.readback(idle(32), 990))
		r.setFor(device(32, 900, false))
		r.confirmed(r.supply(currentArg(MinimumCurrentID, "32", 0), enable), reader.SymbolSupplyChargingEnabled)
		r.wantLog("t27", "t25(32,900,false)", "t27")
		if r.armed() {
			t.Fatal("a release is renewed")
		}
	})
	t.Run("24.44.3 minimum above the configured current", func(t *testing.T) {
		r := newRig(t)
		r.seed(idle(16), 990)
		if got := refusalReason(t, r.supply(currentArg(MinimumCurrentID, "20", 0), enable)); got != ReasonMinimumCurrent {
			t.Fatalf("%q", got)
		}
		r.wantLog()
	})
	for _, version := range documentedBuilds {
		t.Run(version, func(t *testing.T) {
			r, frame := limitInForce(t, version, 0)
			want := []string{frame, frameReadbackQuery}
			// The removal form ends the pause and leaves the station its default
			// limit.
			if version == "26.42.0" {
				released := device(16, 900, false)
				pushDocumentedRelease(r, 16, released, released, 1095)
				want = append(want, frameSettingsQuery, limitFrame(16, false), frameReadbackQuery)
			} else {
				pushRemoval(r, 1095)
				want = append(want, frameRemoval, frameReadbackQuery)
			}
			r.confirmed(r.supply(currentArg(MinimumCurrentID, "6", 0), enable), reader.SymbolSupplyChargingEnabled)
			r.wantFrames(want...)
			if r.armed() {
				t.Fatal("the pause is still renewed")
			}
			if got := refusalReason(t, r.supply(currentArg(MinimumCurrentID, "7", 0), enable)); got != ReasonMinimumUnbounded {
				t.Fatalf("%q", got)
			}
			r.wantFrames(want...)
		})
	}
}

func TestAReadbackThatDiffersDoesNotConfirmTheSupply(t *testing.T) {
	t.Run("a pause is still reported", func(t *testing.T) {
		r := newRig(t)
		r.setFor(device(16, 900, true))
		c := r.supply(amps16, enable)
		if c.Outcome != operation.OutcomeConflict || c.Readback == nil || c.Readback.Relation != operation.ReadbackContradicts {
			t.Fatalf("outcome %s", c.Outcome)
		}
	})
	t.Run("no pause is reported", func(t *testing.T) {
		r := newRig(t)
		r.setFor(device(6, 900, false))
		c := r.supply(disable)
		if c.Outcome != operation.OutcomeConflict || c.Readback == nil || c.Readback.Relation != operation.ReadbackContradicts {
			t.Fatalf("outcome %s", c.Outcome)
		}
	})
	t.Run("another current", func(t *testing.T) {
		r := newRig(t)
		r.setFor(device(12, 900, false))
		c := r.supply(amps16, enable)
		if c.Outcome != operation.OutcomeAcknowledgedUnverified || c.Readback != nil {
			t.Fatalf("outcome %s", c.Outcome)
		}
	})
}

// dueAt reports that a wait of the clock ends at the instant.
func (c *fakeClock) dueAt(at time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.ContainsFunc(c.waiters, func(w waiter) bool { return w.due.Equal(at) })
}

// tick waits until the clock holds the waits of the given seconds, scripts the
// exchange that follows, moves the clock to the first of them and returns when
// that exchange has completed.
func (r *rig) tick(returned scalars, seconds ...int64) {
	r.t.Helper()
	for _, second := range seconds {
		waitFor(r.t, "the wait until second "+strconv.FormatInt(second, 10), func() bool { return r.clk.dueAt(unix(second)) })
	}
	want := len(r.log()) + 2
	r.exchange(returned, seconds[0], seconds[0]+2)
	r.clk.advance(unix(seconds[0]).Sub(r.clk.Now()))
	r.wantRequests(want)
	r.completed()
}

func (r *rig) enableUntil(second int64) {
	r.t.Helper()
	r.confirmed(r.supply(amps16, untilArg(unix(second), "clock.utc"), enable), reader.SymbolSupplyChargingEnabled)
}

const (
	set16   = "t25(16,900,false)"
	pause   = "t25(6,900,true)"
	nothing = 20 * time.Millisecond
)

func count(log []string, entry string) (n int) {
	for _, got := range log {
		if got == entry {
			n++
		}
	}
	return n
}

func TestTheEndTimeSendsThePauseOnceAfterRenewals(t *testing.T) {
	r := newRig(t)
	r.setFor(device(16, 900, false))
	r.enableUntil(2001)
	on, off := device(16, 900, false), device(6, 900, true)
	r.tick(on, 1301, 2001)
	r.tick(on, 1601, 2001)
	r.tick(on, 1901, 2001)
	waitFor(t, "the next renewal", func() bool { return r.clk.dueAt(unix(2201)) })
	r.wantSupply(reader.SymbolSupplyChargingEnabled)

	// The readback of the pause is held: the peer has logged both requests and
	// no publication of the pause exists yet.
	hold, release := make(chan struct{}), make(chan struct{})
	answer := sync.OnceFunc(func() { close(release) })
	defer answer() // a failure while held must not block the stop of the writer
	readback := r.readback(off, 2003)
	readback.hold, readback.release = hold, release
	r.ep.push(r.ack(2001), readback)
	r.clk.advance(unix(2001).Sub(r.clk.Now()))
	waitFor(t, "the held readback of the pause", func() bool {
		select {
		case <-hold:
			return true
		default:
			return false
		}
	})
	want := []string{set16, "t27", set16, "t27", set16, "t27", set16, "t27", pause, "t27"}
	r.wantLog(want...)
	r.wantSupply(reader.SymbolSupplyChargingEnabled)
	answer()
	r.completed()
	r.wantLog(want...)
	r.wantSupply(reader.SymbolSupplyDisabled)

	// The pause is now the request in force: it is renewed and the current of
	// the permission is never sent again.
	for _, second := range []int64{2301, 2601} {
		r.tick(off, second)
		want = append(want, pause, "t27")
		r.wantLog(want...)
		r.wantSupply(reader.SymbolSupplyDisabled)
	}
	// The permission that ended is refused and leaves the renewal of the pause.
	if got := refusalReason(t, r.supply(amps16, untilArg(unix(2001), "clock.utc"), enable)); got != ReasonEndPassed {
		t.Fatalf("reason %q, want %q", got, ReasonEndPassed)
	}
	r.tick(off, 2901)
	want = append(want, pause, "t27")
	// The stop drains the renewals and the wait of the end time.
	if report := r.writer.Stop(ctxb()); !report.Confirmed {
		t.Fatalf("%+v", report)
	}
	r.clk.advance(time.Hour)
	r.wantLog(want...)
	r.wantSupply(reader.SymbolSupplyDisabled)
}

func TestAnEndTimeAtARenewalSendsOnlyThePause(t *testing.T) {
	r := newRig(t)
	r.setFor(device(16, 900, false))
	r.enableUntil(1301)
	waitFor(t, "both waits", func() bool { r.clk.mu.Lock(); defer r.clk.mu.Unlock(); return len(r.clk.waiters) == 2 })
	r.exchange(device(6, 900, true), 1301, 1303)
	r.clk.advance(RenewPeriod)
	r.wantRequests(4)
	time.Sleep(nothing)
	r.wantLog(set16, "t27", pause, "t27")
}

func TestALaterRequestReplacesTheEndTime(t *testing.T) {
	on, off := device(16, 900, false), device(6, 900, true)
	for name, later := range map[string]struct {
		run   func(*rig)
		pause int
	}{
		"an enable without an end": {func(r *rig) { r.confirmed(r.supply(amps16, enable), reader.SymbolSupplyChargingEnabled) }, 0},
		"an allocated current":     {func(r *rig) { r.execute(quantityArg(amperes("16", 0))) }, 0},
		"a release of the current": {func(r *rig) { r.execute(booleanArg(false)) }, 0},
		"a disable":                {func(r *rig) { r.confirmed(r.supply(disable), reader.SymbolSupplyDisabled) }, 1},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.setFor(on)
			r.enableUntil(1201)
			returned := on
			switch name {
			case "a disable":
				returned = off
			case "a release of the current":
				returned = device(32, 900, false)
			}
			r.exchange(returned, 1100, 1102)
			later.run(r)
			before := len(r.log())
			r.clk.advance(199 * time.Second)
			r.clk.advance(time.Second)
			time.Sleep(nothing)
			if got := r.log(); len(got) != before || count(got, pause) != later.pause {
				t.Fatalf("the replaced end time sent %v", got)
			}
		})
	}
	t.Run("a later end time", func(t *testing.T) {
		r := newRig(t)
		r.setFor(on)
		r.enableUntil(1101)
		r.exchange(on, 1050, 1052)
		r.enableUntil(1201)
		waitFor(t, "the later end", func() bool { return r.clk.dueAt(unix(1201)) })
		r.clk.advance(100 * time.Second)
		time.Sleep(nothing)
		if got := r.log(); count(got, pause) != 0 {
			t.Fatalf("the replaced end time sent %v", got)
		}
		r.tick(off, 1201)
		if got := r.log(); count(got, pause) != 1 {
			t.Fatalf("the peer was handed %v", got)
		}
	})
	for name, args := range map[string][]semreg.TypedField{
		"a refused command": {currentArg(ArgumentID, "3", 0), enable},
		"a rejected set":    {currentArg(ArgumentID, "12", 0), enable},
	} {
		t.Run(name+" keeps the end time", func(t *testing.T) {
			r := newRig(t)
			r.setFor(on)
			r.enableUntil(1201)
			if name == "a rejected set" {
				r.ep.push(step{echo: true, terminal: terminal(4, 1, []byte{0x0a, 0x02, 0x08, 0x03}), wall: 1100})
			}
			if c := r.supply(args...); c.Outcome == operation.OutcomeApplied {
				t.Fatalf("outcome %s", c.Outcome)
			}
			r.tick(off, 1201)
			if got := r.log(); count(got, pause) != 1 {
				t.Fatalf("the peer was handed %v", got)
			}
		})
	}
}

// A permission whose set was sent and not confirmed may be in force, and still
// ends at its time.
func TestTheEndTimeOfAnUnconfirmedSetSendsThePause(t *testing.T) {
	r := newRig(t)
	r.setFor(device(12, 900, false))
	r.supply(amps16, untilArg(unix(1201), "clock.utc"), enable)
	r.tick(device(6, 900, true), 1201)
	r.wantLog(set16, "t27", pause, "t27")
}

// The pause of an end time that meets a running read is sent once after it.
func TestAPauseAtTheEndTimeFollowsARunningRead(t *testing.T) {
	r := newRig(t)
	r.setFor(device(16, 900, false))
	r.enableUntil(1201)
	waitFor(t, "the end", func() bool { return r.clk.dueAt(unix(1201)) })
	hold, release := make(chan struct{}), make(chan struct{})
	r.ep.push(step{echo: true, terminal: terminal(4, 3, okBody), hold: hold, release: release})
	done := make(chan error, 1)
	go func() {
		_, err := r.reader.Acquisition().Acquire(ctxb(), tesla.FC100OperationCommonSystemInfo)
		done <- err
	}()
	<-hold
	r.exchange(device(6, 900, true), 1202, 1204)
	r.clk.advance(200 * time.Second)
	time.Sleep(nothing)
	r.wantLog(set16, "t27", "poll")
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	r.wantRequests(5)
	r.wantLog(set16, "t27", "poll", pause, "t27")
}

func TestStoppingTheWriterDropsTheEndTime(t *testing.T) {
	r := newRig(t)
	r.setFor(device(16, 900, false))
	r.enableUntil(1201)
	if report := r.writer.Stop(ctxb()); !report.Confirmed {
		t.Fatalf("%+v", report)
	}
	r.exchange(device(6, 900, true), 1201, 1203)
	r.clk.advance(time.Hour)
	time.Sleep(nothing)
	r.wantLog(set16, "t27")
}

// The two operations share one request in force: only the latest is renewed.
func TestTheTwoOperationsShareOneRequestInForce(t *testing.T) {
	r := newRig(t)
	r.setFor(device(16, 900, false))
	r.confirmed(r.supply(amps16, enable), reader.SymbolSupplyChargingEnabled)
	r.exchange(device(12, 900, false), 1100, 1102)
	r.execute(quantityArg(amperes("12", 0)))
	r.clk.set(unix(1001))
	waitFor(t, "a renewal wait", func() bool { return r.clk.dueAt(unix(1301)) })
	r.exchange(device(12, 900, false), 1301, 1303)
	r.clk.advance(RenewPeriod)
	r.wantRequests(6)
	time.Sleep(nothing)
	r.wantLog(set16, "t27", "t25(12,900,false)", "t27", "t25(12,900,false)", "t27")
}
