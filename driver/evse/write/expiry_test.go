package write

import (
	"fmt"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-modbusreg/driver/evse/reader"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/operation"
)

func expiryArg(at time.Time) semreg.TypedField {
	return semreg.TypedField{ID: ExpiryArgumentID, Value: untilArg(at, "clock.utc").Value}
}

func (r *rig) expiryDispatch(args ...semreg.TypedField) driver.Dispatch {
	d := r.dispatch(args...)
	capability, service := r.pub.CapabilityInstanceIdentifier(reader.SetAllocatedWithExpiry), r.pub.ServiceInstanceIdentifier(reader.SetAllocatedWithExpiry)
	d.Request.Operation = definition(ExpiryOperationID)
	d.Request.CapabilityInstanceID, d.Route.CapabilityInstance, d.Route.ServiceInstance = capability, capability, service
	d.Guard.CapabilityInstance, d.Guard.ServiceInstance = capability, service
	return d
}

// run executes a dispatch at second 1001.
func (r *rig) run(d driver.Dispatch) driver.Completion {
	r.t.Helper()
	r.clk.set(unix(1001))
	completion, err := r.writer.Execute(ctxb(), d)
	if err != nil {
		r.t.Fatal(err)
	}
	if err := completion.Validate(); err != nil {
		r.t.Fatalf("the completion is not valid: %v", err)
	}
	return completion
}

func (r *rig) withExpiry(amps string, at time.Time) driver.Completion {
	r.t.Helper()
	return r.run(r.expiryDispatch(quantityArg(amperes(amps, 0)), expiryArg(at)))
}

// The version alone gives the setter and its three routes.
func TestTheSetterExistsOnEveryVersionFromTheFloor(t *testing.T) {
	for _, version := range []string{"24.44.3", "25.10.1", "26.34.0", "26.42.0", "27.1.0"} {
		t.Run(version, func(t *testing.T) {
			r := newRig(t, func(cfg *reader.ChargerConfig) { cfg.Version = version })
			if !r.reader.CurrentLimitWritable() || len(r.session.live()) != 3 || len(r.session.recordedRoutes()) != 3 {
				t.Fatalf("setter %+v, %d executors", r.reader.Setter(), len(r.session.live()))
			}
		})
	}
}

func TestTheExpiryRowDeclaresTheOperationOnTheConnector(t *testing.T) {
	row := ExpiryRow()
	if row.SubjectRole != SubjectRole || row.Service.ID != ServiceID || row.Capability.ID != ExpiryCapabilityID ||
		row.Write == nil || row.Write.Operation.ID != ExpiryOperationID || row.Write.Argument != ArgumentID ||
		row.Write.TargetRow != TargetRow || row.Write.ReadbackRow != ReadbackRow {
		t.Fatalf("%+v", row)
	}
}

// 12 A for 600 s is sent as exactly that, its end is in the graph and nothing is
// sent after it.
func TestASetWithAnExpirySendsItsOperandsOnce(t *testing.T) {
	for name, tc := range map[string]struct {
		version string
		reply   func(*rig)
	}{
		"24.44.3": {"24.44.3", func(r *rig) { r.exchange(device(12, 600, false), 1000, 1002) }},
		"26.34.0": {"26.34.0", func(r *rig) { pushDocumentedSet(r, device(12, 600, false), device(12, 600, false)) }},
		"26.42.0": {"26.42.0", func(r *rig) { pushDocumentedSet(r, device(12, 600, false), device(12, 600, false)) }},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, func(cfg *reader.ChargerConfig) { cfg.Version = tc.version })
			tc.reply(r)
			c := r.withExpiry("12", unix(1601))
			if c.Outcome != operation.OutcomeApplied || c.Readback == nil || c.Readback.Relation != operation.ReadbackConfirms {
				t.Fatalf("outcome %s steps %+v", c.Outcome, c.CompoundExecution.Steps)
			}
			r.wantLogOf(r.setPayload(12, 600, false), "t25")
			if fact, ok := r.reader.View().Fact(reader.ElementAllocatedExpiry); !ok || !fact.Time.Equal(unix(1600)) {
				t.Fatalf("the end of the limit is %+v, want the acknowledgement plus 600 s", fact)
			}
			if _, ok := r.session.candidate(reader.ElementAllocatedExpiry); !ok {
				t.Fatal("the end of the limit is not in the graph")
			}
			if r.armed() || r.clk.waiting() != 0 {
				t.Fatal("a limit with a stated lifetime is renewed")
			}
			r.clk.advance(time.Hour)
			time.Sleep(nothing)
			if got := len(r.ep.sent()) - r.base; got != 2 {
				t.Fatalf("%d requests, want the t25 and the t27", got)
			}
		})
	}
}

// wantLogOf requires the first request of the rig to be the payload.
func (r *rig) wantLogOf(payload, name string) {
	r.t.Helper()
	sent := r.ep.sent()[r.base:]
	if len(sent) != 2 || string(sent[0]) != payload {
		r.t.Fatalf("the peer was handed %x, want the %s %x first", sent, name, payload)
	}
}

// The whole seconds up to the end are sent, a started one counted as one, from
// 1 to the bound of the field; a pause takes the lifetime the same way.
func TestTheLifetimeOfAnExpiry(t *testing.T) {
	for name, tc := range map[string]struct {
		amps    string
		after   time.Duration
		limit   uint32
		seconds uint32
		inhibit bool
	}{
		"a nanosecond":        {"16", time.Nanosecond, 16, 1, false},
		"one and a half":      {"16", 1500 * time.Millisecond, 16, 2, false},
		"600 s":               {"16", 600 * time.Second, 16, 600, false},
		"above the renewal":   {"16", 3600 * time.Second, 16, 3600, false},
		"the bound":           {"16", 86399 * time.Second, 16, 86399, false},
		"a pause for a while": {"0", 120 * time.Second, 6, 120, true},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.exchange(device(tc.limit, tc.seconds, tc.inhibit), 1000, 1002)
			c := r.withExpiry(tc.amps, unix(1001).Add(tc.after))
			// A limit of 1 s from the acknowledgement at second 1000 has already
			// ended at second 1001, so no present value confirms it.
			if c.Acknowledgement == nil || (c.Outcome == operation.OutcomeApplied) != (tc.seconds > 1) {
				t.Fatalf("outcome %s steps %+v", c.Outcome, c.CompoundExecution.Steps)
			}
			r.wantLogOf(r.setPayload(tc.limit, tc.seconds, tc.inhibit), "t25")
		})
	}
}

func TestASetWithAnExpiryEndsTheRenewalAndTheEndTimeBeforeIt(t *testing.T) {
	r := newRig(t)
	r.setFor(device(16, 900, false))
	r.enableUntil(1201)
	waitFor(t, "both waits", func() bool { return r.clk.dueAt(unix(1201)) && r.clk.dueAt(unix(1301)) })
	r.exchange(device(12, 600, false), 1100, 1102)
	if c := r.withExpiry("12", unix(1601)); c.Outcome != operation.OutcomeApplied {
		t.Fatalf("outcome %s", c.Outcome)
	}
	before := len(r.ep.sent())
	if r.armed() {
		t.Fatal("the renewal of the limit before it goes on")
	}
	r.clk.advance(time.Hour)
	time.Sleep(nothing)
	if got := len(r.ep.sent()); got != before {
		t.Fatalf("%d requests after the set with an expiry", got-before)
	}
}

func TestARefusalOfASetWithAnExpiryCarriesItsCode(t *testing.T) {
	for _, status := range []byte{9, 3, 13} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			r := newRig(t)
			setAndHold(t, r, 32)
			waitFor(t, "the renewal to wait", func() bool { return r.clk.waiting() == 1 })
			r.ep.push(step{terminal: terminal(4, 1, []byte{0x0a, 0x02, 0x08, status}), wall: 1100})
			c := r.withExpiry("12", unix(1601))
			want := fmt.Sprintf("%s with status %d", ReasonRejected, status)
			steps := c.CompoundExecution.Steps
			if c.Outcome == operation.OutcomeApplied || c.Acknowledgement == nil || c.Acknowledgement.State != operation.AckRejected ||
				steps[len(steps)-1].Reason != want {
				t.Fatalf("outcome %s steps %+v", c.Outcome, steps)
			}
			if !r.armed() {
				t.Fatal("a refused set ended the renewal of the limit in force")
			}
		})
	}
}

// Each row varies one input alone and names what would be sent if its check
// were dropped.
func TestASetWithAnExpiryRefusesBeforeAnySend(t *testing.T) {
	amps := quantityArg(amperes("12", 0))
	end := expiryArg(unix(1601))
	otherClock := semreg.TypedField{ID: ExpiryArgumentID, Value: untilArg(unix(1601), "clock.other").Value}
	enabled := semreg.TypedField{ID: ArgumentID, Value: booleanArg(false).Value}
	other := "connector-b"
	rows := map[string]struct {
		args   []semreg.TypedField
		reason string
		mutate func(d *driver.Dispatch)
	}{
		"no expiry":                        {[]semreg.TypedField{amps}, ReasonExpiryArguments, nil},
		"no current":                       {[]semreg.TypedField{end}, ReasonExpiryArguments, nil},
		"the current twice":                {[]semreg.TypedField{amps, amps, end}, ReasonExpiryArguments, nil},
		"the expiry twice":                 {[]semreg.TypedField{amps, end, end}, ReasonExpiryArguments, nil},
		"the boolean release":              {[]semreg.TypedField{enabled, end}, ReasonExpiryArguments, nil},
		"another parameter":                {[]semreg.TypedField{amps, end, currentArg("evse.limit.configured_current", "16", 0)}, ReasonExpiryArguments, nil},
		"another clock":                    {[]semreg.TypedField{amps, otherClock}, ReasonExpiryTime, nil},
		"the wall clock name":              {[]semreg.TypedField{amps, {ID: ExpiryArgumentID, Value: untilArg(unix(1601), "wall.utc").Value}}, ReasonExpiryTime, nil},
		"an end at the present":            {[]semreg.TypedField{amps, expiryArg(unix(1001))}, ReasonExpiryPassed, nil},
		"an end that passed":               {[]semreg.TypedField{amps, expiryArg(unix(900))}, ReasonExpiryPassed, nil},
		"86400 s":                          {[]semreg.TypedField{amps, expiryArg(unix(1001 + 86400))}, ReasonExpiryBound, nil},
		"a started second above the bound": {[]semreg.TypedField{amps, expiryArg(unix(1001 + 86399).Add(time.Nanosecond))}, ReasonExpiryBound, nil},
		"5 A":                              {[]semreg.TypedField{quantityArg(amperes("5", 0)), end}, ReasonBelowFloor, nil},
		"6.5 A":                            {[]semreg.TypedField{quantityArg(amperes("65", -1)), end}, ReasonNotWhole, nil},
		"the capability of the request":    {[]semreg.TypedField{amps, end}, ReasonForeignRoute, func(d *driver.Dispatch) { d.Request.CapabilityInstanceID = "capability:other" }},
		"the capability of the route":      {[]semreg.TypedField{amps, end}, ReasonForeignRoute, func(d *driver.Dispatch) { d.Route.CapabilityInstance = "capability:other" }},
		"another connector": {[]semreg.TypedField{amps, end}, ReasonForeignRoute, func(d *driver.Dispatch) {
			d.ExpectedEffect.Fact = semreg.FactKey{PackID: evsePack.ID, PackVersion: evsePack.Version, FactID: ArgumentID,
				Dimensions: []semreg.Dimension{{ID: DimensionID, Value: semreg.Value{Kind: semreg.ValueText, Text: &other}}}}
		}},
		"guard asset":      {[]semreg.TypedField{amps, end}, ReasonGuard, func(d *driver.Dispatch) { d.Guard.AssetID = "asset:other" }},
		"guard binding":    {[]semreg.TypedField{amps, end}, ReasonGuard, func(d *driver.Dispatch) { d.Guard.BindingID = "binding:other" }},
		"guard source":     {[]semreg.TypedField{amps, end}, ReasonGuard, func(d *driver.Dispatch) { d.Guard.SourceID = "source:other" }},
		"guard epoch":      {[]semreg.TypedField{amps, end}, ReasonGuard, func(d *driver.Dispatch) { d.Guard.SourceEpochID = "epoch:other" }},
		"guard generation": {[]semreg.TypedField{amps, end}, ReasonGuard, func(d *driver.Dispatch) { d.Guard.DriverGeneration = "8" }},
		"guard service":    {[]semreg.TypedField{amps, end}, ReasonGuard, func(d *driver.Dispatch) { d.Guard.ServiceInstance = "service:other" }},
		"guard capability": {[]semreg.TypedField{amps, end}, ReasonGuard, func(d *driver.Dispatch) { d.Guard.CapabilityInstance = "capability:other" }},
	}
	for name, row := range rows {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.seed(idle(32), 990)
			d := r.expiryDispatch(row.args...)
			if row.mutate != nil {
				row.mutate(&d)
			}
			if got := refusalReason(t, r.run(d)); got != row.reason {
				t.Fatalf("reason %q, want %q", got, row.reason)
			}
			r.wantLog()
		})
	}
}

// Without a stated lifetime the request is sent with 900 s and again every 300 s.
func TestASetWithoutALifetimeIsRenewedEveryThreeHundredSeconds(t *testing.T) {
	r := newRig(t)
	r.setFor(device(16, 900, false))
	if result := r.apply(amperes("16", 0)); result.Sent.LimitTimeoutSeconds != 900 {
		t.Fatalf("sent %+v", result.Sent)
	}
	waitFor(t, "the renewal to wait", func() bool { return r.clk.dueAt(unix(1301)) })
	r.tick(device(16, 900, false), 1301)
	r.wantLog("t25(16,900,false)", "t27", "t25(16,900,false)", "t27")
}
