package write

import (
	"fmt"
	"testing"

	"github.com/Project-Helianthus/helianthus-modbusreg/driver/evse/reader"
	"github.com/Project-Helianthus/helianthus-modbusreg/tesla"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
)

// setFor scripts the t28 that learns the configured current, then the exchange.
func (r *rig) setFor(configured uint32, returned scalars) {
	r.ep.push(r.readback(idle(configured), 990))
	r.exchange(returned, 1000, 1002)
}

func TestSixteenAmpsSetIsConfirmedByTheReturnedReadback(t *testing.T) {
	r := newRig(t)
	r.setFor(32, device(16, 900, false))
	result := r.apply(amperes("16", 0))
	if result.Level != LevelReadbackConfirmed {
		t.Fatalf("level %s (%s): %+v", result.Level, result.Reason, result.Native)
	}
	r.wantLog("t27", "t25(16,900,false)", "t27")
	if !result.HasSent || result.Sent.LimitCurrentMaxAmps != 16 || result.Sent.LimitTimeoutSeconds != 900 || result.Sent.InhibitCharging {
		t.Fatalf("sent %+v", result.Sent)
	}
	if !result.HasPrerequisite || !result.HasConfigured || result.Configured != 32 {
		t.Fatalf("the configured current is not from a t28 read first: %+v", result)
	}
	if !result.HasReturned || result.Returned.LimitCurrentMaxAmps != 16 || result.Returned.LimitTimeoutSeconds != 900 || result.Returned.InhibitCharging {
		t.Fatalf("returned %+v", result.Returned)
	}
	c, ok := r.session.candidate(reader.ElementAllocatedCurrent)
	if !ok || ampsOf(t, c) != 16 {
		t.Fatalf("the published allocated current is not the returned 16 A: %v %+v", ok, c.Value)
	}
}

// A returned value that differs from the request stays evidence: the allocated
// current follows the returned t28, and the route is never readback_confirmed.
func TestReturnedValuesThatDifferAreEvidenceAndNotConfirmation(t *testing.T) {
	rows := []struct {
		name      string
		returned  scalars
		level     Level
		published int64
		known     bool
	}{
		{"another current", device(12, 900, false), LevelConflict, 12, true},
		{"another timeout", device(16, 600, false), LevelProtocolAck, 16, true},
		{"inhibit set", device(16, 900, true), LevelConflict, 0, true},
		{"timeout absent", scalars{limit: u(16), inhibit: b(false), configured: u(32)}, LevelProtocolAck, 16, true},
		{"zero current without inhibit", device(0, 900, false), LevelProtocolAck, 0, false},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			r := newRig(t)
			r.setFor(32, row.returned)
			result := r.apply(amperes("16", 0))
			if result.Level != row.level || result.Level == LevelReadbackConfirmed {
				t.Fatalf("level %s (%s), want %s", result.Level, result.Reason, row.level)
			}
			if result.Matches {
				t.Fatal("a differing readback matches")
			}
			rb := row.returned
			if !result.HasReturned || result.Returned.LimitCurrentMaxAmps != *rb.limit {
				t.Fatalf("the native values are not kept: %+v", result.Returned)
			}
			if result.HasPublished != row.known || (row.known && int64(result.Published) != row.published) {
				t.Fatalf("published %d known %t, want %d known %t", result.Published, result.HasPublished, row.published, row.known)
			}
			c, ok := r.session.candidate(reader.ElementAllocatedCurrent)
			if ok != row.known || (ok && ampsOf(t, c) != row.published) {
				t.Fatalf("candidate present %t, want %t", ok, row.known)
			}
			if !row.known && r.reader.View().Reason(reader.ElementAllocatedCurrent) != reader.ReasonZeroCurrent {
				t.Fatalf("the zero current is not left unknown: %q", r.reader.View().Reason(reader.ElementAllocatedCurrent))
			}
			if result.Sent.LimitCurrentMaxAmps != 16 {
				t.Fatalf("the requested value was replaced: %+v", result.Sent)
			}
		})
	}
}

func TestPauseSendsSixAmpsInhibitAndPublishesZero(t *testing.T) {
	r := newRig(t)
	r.setFor(32, device(6, 900, true))
	result := r.apply(amperes("0", 0))
	if result.Level != LevelReadbackConfirmed {
		t.Fatalf("level %s (%s)", result.Level, result.Reason)
	}
	r.wantLog("t27", "t25(6,900,true)", "t27")
	if result.Sent.LimitCurrentMaxAmps != 6 || result.Sent.LimitTimeoutSeconds != 900 || !result.Sent.InhibitCharging {
		t.Fatalf("sent %+v", result.Sent)
	}
	if result.Returned.LimitCurrentMaxAmps != 6 || !result.HasPublished || result.Published != 0 {
		t.Fatalf("returned %+v published %d/%t", result.Returned, result.Published, result.HasPublished)
	}
	if c, ok := r.session.candidate(reader.ElementAllocatedCurrent); !ok || ampsOf(t, c) != 0 {
		t.Fatalf("the allocated current is not 0 A: %v", ok)
	}
}

func TestValuesTheDeviceAndItsStandardDoNotAdmitSendNothing(t *testing.T) {
	t.Run("below the pilot minimum", func(t *testing.T) {
		r := newRig(t)
		for _, n := range []string{"1", "2", "3", "4", "5"} {
			result := r.apply(amperes(n, 0))
			if result.Level != LevelFailedNoContact || result.Reason != ReasonBelowFloor {
				t.Fatalf("%s A: %s %q", n, result.Level, result.Reason)
			}
		}
		r.wantLog()
	})
	t.Run("not a whole number of amperes", func(t *testing.T) {
		r := newRig(t)
		r.seed(idle(16), 990)
		for _, q := range []semreg.Quantity{amperes("65", -1), amperes("1601", -2), amperes("5", -1)} {
			result := r.apply(q)
			if result.Level != LevelFailedNoContact || result.Reason != ReasonNotWhole {
				t.Fatalf("%+v: %s %q", q.Number, result.Level, result.Reason)
			}
		}
		r.wantLog()
	})
	t.Run("not in amperes or negative", func(t *testing.T) {
		r := newRig(t)
		if result := r.apply(semreg.Quantity{Number: semreg.Decimal{Coefficient: "16"}, Unit: "unit.watt"}); result.Reason != ReasonUnit {
			t.Fatalf("%q", result.Reason)
		}
		if result := r.apply(amperes("-3", 0)); result.Reason != ReasonNegative {
			t.Fatalf("%q", result.Reason)
		}
		r.wantLog()
	})
	t.Run("above the configured current with a t28 retained", func(t *testing.T) {
		r := newRig(t)
		r.seed(idle(16), 990)
		result := r.apply(amperes("20", 0))
		if result.Level != LevelFailedNoContact || result.Reason != ReasonAboveConfig || result.HasPrerequisite {
			t.Fatalf("%s %q %+v", result.Level, result.Reason, result)
		}
		r.wantLog()
	})
	t.Run("above the configured current with no t28 reads t27 and sends no t25", func(t *testing.T) {
		r := newRig(t)
		r.ep.push(r.readback(idle(16), 990))
		result := r.apply(amperes("20", 0))
		if result.Level != LevelFailedNoContact || result.Reason != ReasonAboveConfig || !result.HasPrerequisite {
			t.Fatalf("%s %q", result.Level, result.Reason)
		}
		r.wantLog("t27")
		retained, ok := r.reader.Acquisition().Retained(tesla.FC100OperationWCGetProvisional)
		if !ok || !retained.HasLastGood {
			t.Fatal("the t28 is not retained")
		}
		if last, ok := r.reader.Feed().LastProvisional(); !ok || !last.Readback.HasConfiguredCurrent || last.Readback.ConfiguredCurrentAmps != 16 {
			t.Fatalf("the t28 did not reach the reader: %+v", last)
		}
	})
	t.Run("a t28 without a usable configured current", func(t *testing.T) {
		for name, s := range map[string]scalars{"zero": {limit: u(32), configured: u(0)}, "omitted": {limit: u(32)}} {
			r := newRig(t)
			r.seed(s, 990)
			if result := r.apply(amperes("16", 0)); result.Reason != ReasonNoConfigured || result.Level != LevelFailedNoContact {
				t.Fatalf("%s: %s %q", name, result.Level, result.Reason)
			}
			r.wantLog()
		}
	})
}

// Each field of the guard is varied alone; the mutation each row catches is the
// comparison of that field dropped from the guard check.
func TestAGuardOfAnotherRouteSendsNothing(t *testing.T) {
	rows := []struct {
		field  string
		mutate func(g *guardClaims)
	}{
		{"asset (asset comparison dropped)", func(g *guardClaims) { g.AssetID = "asset:other" }},
		{"binding (binding comparison dropped)", func(g *guardClaims) { g.BindingID = "binding:other" }},
		{"source (source comparison dropped)", func(g *guardClaims) { g.SourceID = "source:other" }},
		{"epoch (epoch comparison dropped)", func(g *guardClaims) { g.SourceEpochID = "epoch:other" }},
		{"generation (generation comparison dropped)", func(g *guardClaims) { g.DriverGeneration = "8" }},
		{"service (service comparison dropped)", func(g *guardClaims) { g.ServiceInstance = "service:other" }},
		{"capability (capability comparison dropped)", func(g *guardClaims) { g.CapabilityInstance = "capability:other" }},
	}
	for _, row := range rows {
		t.Run(row.field, func(t *testing.T) {
			r := newRig(t)
			r.seed(idle(32), 990)
			guard := r.guard()
			row.mutate(&guard)
			r.clk.set(unix(1001))
			result := r.writer.ApplyAllocatedCurrent(ctxb(), guard, amperes("16", 0))
			if result.Level != LevelFailedNoContact || result.Reason != ReasonGuard {
				t.Fatalf("%s %q", result.Level, result.Reason)
			}
			r.wantLog()
		})
	}
}

func TestALifecycleThatIsNotReadySendsNothing(t *testing.T) {
	r := newRig(t)
	r.seed(idle(32), 990)
	r.reader.Stop(ctxb())
	result := r.apply(amperes("16", 0))
	if result.Level != LevelFailedNoContact || result.Reason != ReasonNotReady {
		t.Fatalf("%s %q", result.Level, result.Reason)
	}
	r.wantLog()
}

func TestATimeoutAfterPossibleTransmissionIsNotResent(t *testing.T) {
	r := newRig(t)
	r.ep.push(r.readback(idle(32), 990), step{timeout: true})
	result := r.apply(amperes("16", 0))
	if result.Level != LevelUnknown || result.Reason != ReasonNoAcknowledge {
		t.Fatalf("%s %q", result.Level, result.Reason)
	}
	again := r.apply(amperes("16", 0))
	if again.Level != LevelFailedNoContact {
		t.Fatalf("the second command: %s %q", again.Level, again.Reason)
	}
	r.wantLog("t27", "t25(16,900,false)")
}

func TestAnAcknowledgementWithoutReadbackIsProtocolAcknowledgement(t *testing.T) {
	r := newRig(t)
	r.ep.push(r.readback(idle(32), 990), r.ack(1000), step{timeout: true})
	result := r.apply(amperes("16", 0))
	if result.Level != LevelProtocolAck || result.Reason != ReasonNoReadback || result.HasReturned {
		t.Fatalf("%s %q", result.Level, result.Reason)
	}
	r.wantLog("t27", "t25(16,900,false)", "t27")
}

func TestDocumentedCurrentLimitReadbackConfirmsAbsentOrFalseInhibit(t *testing.T) {
	for name, inhibit := range map[string]*bool{"absent": nil, "explicit false": b(false)} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, func(cfg *reader.ChargerConfig) { cfg.Version = "26.34.0" })
			r.seed(idle(32), 990)
			pushDocumentedSet(r, device(12, 900, false), scalars{
				limit: u(12), timeout: u(899), inhibit: inhibit, configured: u(32),
			})
			got := r.apply(amperes("12", 0))
			if got.Level != LevelReadbackConfirmed || !got.Matches || !got.HasPublished || got.Published != 12 || got.Candidate == nil {
				t.Fatalf("readback level %s, match=%t, publication=%d/%t, error=%v", got.Level, got.Matches, got.Published, got.HasPublished, got.PublicationErr)
			}
			if !got.HasReturned || got.Returned.HasInhibit != (inhibit != nil) || got.Returned.InhibitCharging {
				t.Fatalf("native readback %+v", got.Returned)
			}
			if got.HasConfigured || !got.Returned.HasConfiguredCurrent || got.Returned.ConfiguredCurrentAmps != 32 {
				t.Fatalf("field 2 was interpreted as configured current or lost: %+v", got.Returned)
			}
			view := r.reader.View()
			expiry, ok := view.Fact(reader.ElementAllocatedExpiry)
			if !ok || !expiry.Time.Equal(unix(1000+899)) || expiry.Receipt.Wall != got.AckAt {
				t.Fatalf("expiry %+v, want the set acknowledgement plus 899 seconds", expiry)
			}
			if supply, ok := view.Fact(reader.ElementSupply); !ok || supply.Symbol != reader.SymbolSupplyChargingEnabled {
				t.Fatalf("the set readback without a pause does not enable charging: %+v", view)
			}
			wantDocumentedFrames(r, "0e320cca01090a07080c1084071800")
		})
	}
}

func TestDocumentedCurrentLimitReadbackComparesTimeExactlyOnFirmware26420(t *testing.T) {
	for _, seconds := range []uint32{899, 900} {
		t.Run(fmt.Sprint(seconds), func(t *testing.T) {
			r := newRig(t, func(cfg *reader.ChargerConfig) { cfg.Version = "26.42.0" })
			r.seed(idle(32), 990)
			pushDocumentedSet(r, device(12, 900, false), scalars{limit: u(12), timeout: u(seconds), configured: u(32)})
			got := r.apply(amperes("12", 0))
			wantComparison, wantLevel := tesla.CurrentLimitMismatch, LevelProtocolAck
			if seconds == 900 {
				wantComparison, wantLevel = tesla.CurrentLimitMatch, LevelReadbackConfirmed
			}
			if got.Native.Comparison != wantComparison || got.Level != wantLevel || !got.HasPublished || got.Published != 12 {
				t.Fatalf("comparison %s, level %s, publication %d/%t", got.Native.Comparison, got.Level, got.Published, got.HasPublished)
			}
		})
	}
}

func TestDocumentedLimitOnlyReadbackWithdrawsConfirmedAllocation(t *testing.T) {
	r := newRig(t, func(cfg *reader.ChargerConfig) { cfg.Version = "26.34.0" })
	r.seed(idle(32), 990)
	pushDocumentedSet(r, device(12, 900, false), device(12, 900, false))
	if got := r.apply(amperes("12", 0)); got.Level != LevelReadbackConfirmed {
		t.Fatalf("initial confirmation %s", got.Level)
	}
	r.ep.push(r.readback(idle(32), 1003))
	record, err := r.reader.Acquisition().Acquire(ctxb(), tesla.FC100OperationWCGetProvisional)
	if err != nil || record.State != tesla.Gen3ReadEvidenceAck {
		t.Fatalf("limit-only readback %s, %v", record.State, err)
	}
	if err := r.reader.IngestPolled(ctxb(), record); err != nil {
		t.Fatal(err)
	}
	for _, element := range []string{reader.ElementAllocatedCurrent, reader.ElementAllocatedExpiry} {
		if fact, ok := r.reader.View().Fact(element); ok {
			t.Fatalf("limit-only readback left %s in the view: %+v", element, fact)
		}
		if _, ok := r.session.candidate(element); ok {
			t.Fatalf("limit-only readback left %s in the snapshot", element)
		}
	}
}

func TestDocumentedPauseReadbackWithOmittedInhibitPublishesNothing(t *testing.T) {
	r := newRig(t, func(cfg *reader.ChargerConfig) { cfg.Version = "26.34.0" })
	missing := scalars{limit: u(6), timeout: u(899), configured: u(32)}
	pushDocumentedSet(r, device(6, 900, true), missing)
	got := r.apply(amperes("0", 0))
	if got.Native.Comparison != tesla.CurrentLimitUnknown || got.Level != LevelProtocolAck || got.HasPublished || !got.HasReturned || got.Returned.HasInhibit {
		t.Fatalf("pause comparison %s, level %s, publication %t, reply %+v", got.Native.Comparison, got.Level, got.HasPublished, got.Returned)
	}
	for _, element := range []string{reader.ElementAllocatedCurrent, reader.ElementAllocatedExpiry, reader.ElementSupply, reader.ElementConfiguredCurrent} {
		if fact, ok := r.reader.View().Fact(element); ok {
			t.Fatalf("omitted inhibit published %s: %+v", element, fact)
		}
	}

	r.ep.push(r.readback(missing, 1010))
	record, err := r.reader.Acquisition().Acquire(ctxb(), tesla.FC100OperationWCGetProvisional)
	if err != nil || record.State != tesla.Gen3ReadEvidenceAck {
		t.Fatalf("polled pause readback %s, %v", record.State, err)
	}
	if err := r.reader.IngestPolled(ctxb(), record); err != nil {
		t.Fatal(err)
	}
	if view := r.reader.View(); len(view.Facts) != 0 {
		t.Fatalf("poll during the acknowledged pause published %+v", view)
	}
	last, ok := r.reader.Feed().LastProvisional()
	if !ok || last.Receipt.RequestID != record.RequestID || last.Readback.HasInhibit || last.Readback.LimitCurrentMaxAmps != 6 {
		t.Fatalf("the pause reply was not retained: %+v", last)
	}
}

func pushDocumentedSet(r *rig, sent, returned scalars) {
	pushDocumentedExchange(r, 32, sent, returned, 995)
}

// settings is a t6 of a station with the given maximum: the installation
// settings and an empty Wi-Fi interface member.
func settings(maximum uint32) []byte {
	current := append([]byte{0x08}, varint(uint64(maximum))...)
	return append(append([]byte{0x0a, byte(len(current))}, current...), 0x1a, 0x00)
}

// pushDocumentedExchange scripts one t5 → t6, t25 → t25, t27 → t28 of a station
// with the given maximum, with receipts from the given wall second on.
func pushDocumentedExchange(r *rig, maximum uint32, sent, returned scalars, wall int64) {
	sent.configured = nil
	r.ep.push(
		step{echo: true, terminal: terminal(6, 6, settings(maximum)), wall: wall},
		step{terminal: terminal(6, 25, readbackBody(sent)), wall: wall + 5},
		r.readback(returned, wall+7),
	)
}

func wantDocumentedFrames(r *rig, set string) {
	r.t.Helper()
	got := r.ep.sent()[r.base:]
	want := []string{"0432022a00", set, "053203da0100"}
	if len(got) != len(want) {
		r.t.Fatalf("sent %d requests, want %d", len(got), len(want))
	}
	for i, payload := range got {
		if hex := fmt.Sprintf("%x", payload); hex != want[i] {
			r.t.Fatalf("request %d = %s, want %s", i+1, hex, want[i])
		}
	}
}
