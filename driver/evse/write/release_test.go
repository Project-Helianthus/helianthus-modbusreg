package write

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-modbusreg/driver/evse/reader"
	"github.com/Project-Helianthus/helianthus-modbusreg/tesla"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/operation"
)

func (r *rig) execute(args ...semreg.TypedField) driver.Completion {
	r.t.Helper()
	r.clk.set(unix(1001))
	completion, err := r.writer.Execute(ctxb(), r.dispatch(args...))
	if err != nil {
		r.t.Fatal(err)
	}
	if err := completion.Validate(); err != nil {
		r.t.Fatalf("the completion is not valid: %v", err)
	}
	return completion
}

// A release sends one t25 with the configured current of the latest t28, 900
// seconds and inhibit false, then the t26 and the t27 → t28, and no further
// renewal occurs.
func TestReleaseSendsTheConfiguredCurrentOnceAndStopsRenewal(t *testing.T) {
	r := newRig(t)
	setAndHold(t, r, 20)
	waitFor(t, "the renewal to wait", func() bool { return r.clk.waiting() == 1 })
	r.exchange(configuredAs(device(20, 900, false), 20), 1100, 1102)
	completion := r.execute(booleanArg(false))
	r.wantLog("t27", "t25(16,900,false)", "t27", "t25(20,900,false)", "t27")
	if completion.Outcome != operation.OutcomeAcknowledgedUnverified || completion.Readback != nil || completion.ReadbackSnapshot != nil {
		t.Fatalf("a release is acknowledged and never read back: %+v", completion.Outcome)
	}
	if r.armed() {
		t.Fatal("the renewal was not stopped")
	}
	if got, ok := r.reader.View().Fact(reader.ElementAllocatedCurrent); !ok || got.Amps != 20 {
		t.Fatalf("the next readback does not publish the returned device state: %+v", got)
	}
	r.exchange(device(16, 900, false), 1400, 1402)
	r.clk.advance(time.Hour)
	time.Sleep(20 * time.Millisecond)
	r.wantLog("t27", "t25(16,900,false)", "t27", "t25(20,900,false)", "t27")
	var kinds []semreg.DefinitionID
	for _, e := range completion.OutcomeEvidence {
		kinds = append(kinds, e.Kind)
	}
	if !hasKind(kinds, KindRequest) || !hasKind(kinds, KindRelease) {
		t.Fatalf("the sent triple and the returned t28 are not both kept: %v", kinds)
	}
}

func hasKind(kinds []semreg.DefinitionID, kind semreg.DefinitionID) bool {
	for _, k := range kinds {
		if k == kind {
			return true
		}
	}
	return false
}

func TestAFirstReleaseReadsTheConfiguredCurrentFirst(t *testing.T) {
	r := newRig(t)
	r.ep.push(r.readback(idle(24), 990))
	r.exchange(configuredAs(device(24, 900, false), 24), 1000, 1002)
	completion := r.execute(booleanArg(false))
	r.wantLog("t27", "t25(24,900,false)", "t27")
	if completion.Outcome != operation.OutcomeAcknowledgedUnverified {
		t.Fatalf("%s", completion.Outcome)
	}
}

func TestAReleaseIsNeverReadbackConfirmed(t *testing.T) {
	for name, returned := range map[string]scalars{"equal": device(20, 900, false), "another current": device(12, 900, false), "another timeout": device(20, 600, false)} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.ep.push(r.readback(idle(20), 990))
			r.exchange(returned, 1000, 1002)
			r.clk.set(unix(1001))
			result := r.writer.release(ctxb(), r.guard())
			if result.Level != LevelProtocolAck || !result.Release || result.Snapshot != nil || result.Candidate != nil {
				t.Fatalf("%s release=%t", result.Level, result.Release)
			}
			if result.Matches != (name == "equal") {
				t.Fatalf("the native comparison of the release readback is %t", result.Matches)
			}
			if !result.HasReturned || result.Returned.LimitCurrentMaxAmps != *returned.limit {
				t.Fatalf("returned %+v", result.Returned)
			}
		})
	}
}

func TestDocumentedReleaseKeepsTheDefaultLimitAsNativeReadback(t *testing.T) {
	r := newRig(t, func(cfg *reader.ChargerConfig) { cfg.Version = "26.34.0" })
	r.seed(idle(32), 990)
	returned := idle(32)
	returned.inhibit = b(false)
	pushDocumentedSet(r, device(32, 900, false), returned)
	r.clk.set(unix(1001))
	got := r.writer.release(ctxb(), r.guard())
	if got.Level != LevelProtocolAck || !got.Release || got.Matches || got.HasPublished || !got.HasReturned || got.Returned.LimitCurrentMaxAmps != 32 {
		t.Fatalf("release level %s, match=%t, publication=%t, reply %+v", got.Level, got.Matches, got.HasPublished, got.Returned)
	}
	wantDocumentedFrames(r, "0e320cca01090a0708201084071800")
}

const (
	frameSettingsQuery = "0432022a00"
	frameReadbackQuery = "053203da0100"
)

// limitFrame is the t25 payload of a current below 128 A with 900 seconds.
func limitFrame(amps uint32, inhibit bool) string {
	flag := 0
	if inhibit {
		flag = 1
	}
	return fmt.Sprintf("0e320cca01090a0708%02x10840718%02x", amps, flag)
}

func (r *rig) frames() []string {
	var out []string
	for _, payload := range r.ep.sent()[r.base:] {
		out = append(out, fmt.Sprintf("%x", payload))
	}
	return out
}

func (r *rig) wantFrames(want ...string) {
	r.t.Helper()
	if got := r.frames(); !slices.Equal(got, want) {
		r.t.Fatalf("the peer was handed %v, want %v", got, want)
	}
}

// documentedBuilds are the builds on which the configured current is the one of
// the installation settings.
var documentedBuilds = []string{"26.34.0", "26.42.0"}

// limitInForce is a rig on a documented build whose station has the given
// maximum, with a set or a pause (0 A) acknowledged, read back and waiting for
// its renewal. It returns the t25 frame of that limit.
func limitInForce(t *testing.T, version string, maximum, amps uint32) (*rig, string) {
	t.Helper()
	r := newRig(t, func(cfg *reader.ChargerConfig) { cfg.Version = version })
	r.seed(idle(32), 990)
	sent := device(max(amps, FloorAmps), 900, amps == 0)
	pushDocumentedExchange(r, maximum, sent, sent, 995)
	if result := r.apply(amperes(strconv.Itoa(int(amps)), 0)); result.Level != LevelReadbackConfirmed {
		t.Fatalf("level %s (%s)", result.Level, result.Reason)
	}
	waitFor(t, "the renewal to wait", func() bool { return r.clk.waiting() == 1 })
	frame := limitFrame(max(amps, FloorAmps), amps == 0)
	r.wantFrames(frameSettingsQuery, frame, frameReadbackQuery)
	return r, frame
}

// On 26.34.0 and 26.42.0 the release sends the maximum of the settings reply,
// read in the same reservation, and not the current member of the t28, which is
// 32 on every station.
func TestDocumentedReleaseSendsTheMaximumOfTheStationOnceAndStopsRenewal(t *testing.T) {
	for _, version := range documentedBuilds {
		for _, maximum := range []uint32{16, 20, 32} {
			for name, amps := range map[string]uint32{"after a set": 12, "after a pause": 0} {
				t.Run(fmt.Sprintf("%s/%d A/%s", version, maximum, name), func(t *testing.T) {
					r, frame := limitInForce(t, version, maximum, amps)
					released := device(maximum, 900, false)
					pushDocumentedExchange(r, maximum, released, released, 1095)
					completion := r.execute(booleanArg(false))
					want := []string{frameSettingsQuery, frame, frameReadbackQuery,
						frameSettingsQuery, limitFrame(maximum, false), frameReadbackQuery}
					r.wantFrames(want...)
					if completion.Outcome != operation.OutcomeAcknowledgedUnverified || completion.Readback != nil || completion.ReadbackSnapshot != nil {
						t.Fatalf("a release is acknowledged and never read back: %+v", completion.Outcome)
					}
					if r.armed() {
						t.Fatal("the renewal was not stopped")
					}
					if got, ok := r.reader.View().Fact(reader.ElementAllocatedCurrent); !ok || got.Amps != maximum {
						t.Fatalf("the t28 of the release is not published: %+v", got)
					}
					r.clk.advance(RenewPeriod)
					time.Sleep(20 * time.Millisecond)
					r.wantFrames(want...)
				})
			}
		}
	}
}

func TestAFirstDocumentedReleaseNeedsNoEarlierReadback(t *testing.T) {
	for _, version := range documentedBuilds {
		t.Run(version, func(t *testing.T) {
			r := newRig(t, func(cfg *reader.ChargerConfig) { cfg.Version = version })
			released := device(16, 900, false)
			pushDocumentedExchange(r, 16, released, released, 995)
			r.clk.set(unix(1001))
			got := r.writer.release(ctxb(), r.guard())
			r.wantFrames(frameSettingsQuery, limitFrame(16, false), frameReadbackQuery)
			if got.Level != LevelProtocolAck || !got.Release || got.HasPrerequisite || got.HasConfigured || got.Snapshot != nil || got.Candidate != nil {
				t.Fatalf("release %s (%s): %+v", got.Level, got.Reason, got)
			}
			if !got.HasSent || got.Sent != (tesla.ProvisionalCurrentLimitRequest{LimitCurrentMaxAmps: 16, LimitTimeoutSeconds: 900}) {
				t.Fatalf("sent %+v", got.Sent)
			}
		})
	}
}

// Without a usable maximum in a settings reply there is nothing to send: the
// refusal is reported and the limit in force keeps its renewal.
func TestADocumentedReleaseWithoutAMaximumSendsNoLimit(t *testing.T) {
	reply := func(body ...byte) step { return step{echo: true, terminal: terminal(6, 6, body), wall: 1095} }
	replies := map[string]step{
		"missing":             {timeout: true},
		"refused":             {echo: true, terminal: terminal(4, 1, []byte{0x0a, 0x02, 0x08, 0x03}), wall: 1095},
		"no settings":         reply(0x1a, 0x00),
		"no maximum":          reply(0x0a, 0x00),
		"zero":                reply(0x0a, 0x02, 0x08, 0x00),
		"negative":            reply(0x0a, 0x0b, 0x08, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x01),
		"below the set floor": reply(0x0a, 0x02, 0x08, 0x05),
		"not an integer":      reply(0x0a, 0x02, 0x0a, 0x00),
	}
	for _, version := range documentedBuilds {
		for name, answer := range replies {
			t.Run(version+"/"+name, func(t *testing.T) {
				r, frame := limitInForce(t, version, 16, 12)
				r.ep.push(answer)
				completion := r.execute(booleanArg(false))
				r.wantFrames(frameSettingsQuery, frame, frameReadbackQuery, frameSettingsQuery)
				if completion.Outcome != operation.OutcomeFailedNoContact || completion.Dispatch.Delivery != operation.DeliveryNotSent {
					t.Fatalf("%s %s", completion.Outcome, completion.Dispatch.Delivery)
				}
				steps := completion.CompoundExecution.Steps
				if last := steps[len(steps)-1]; last.Attempted || !strings.HasPrefix(last.Reason, ReasonSetRefused+": ") {
					t.Fatalf("the refusal is not reported: %+v", last)
				}
				if !r.armed() {
					t.Fatal("the refusal ended the renewal of the limit in force")
				}
				if name == "missing" {
					// The unanswered query fenced the lifecycle: the renewal
					// stays armed and has nothing to send on.
					return
				}
				sent := device(12, 900, false)
				pushDocumentedExchange(r, 16, sent, sent, 1295)
				r.clk.advance(RenewPeriod)
				waitFor(t, "the renewal", func() bool { return len(r.frames()) >= 7 })
				r.wantFrames(frameSettingsQuery, frame, frameReadbackQuery, frameSettingsQuery,
					frameSettingsQuery, frame, frameReadbackQuery)
			})
		}
	}
}

// A configured current that is zero or omitted cannot form the release triple:
// nothing is sent, the t28 is kept, and the limit in force keeps its renewal.
func TestAReleaseWithoutAUsableConfiguredCurrentSendsNothing(t *testing.T) {
	for name, configured := range map[string]*uint32{"zero": u(0), "omitted": nil} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.ep.push(r.readback(idle(32), 990))
			r.exchange(scalars{limit: u(16), timeout: u(900), inhibit: b(false), configured: configured}, 1000, 1002)
			if result := r.apply(amperes("16", 0)); result.Level != LevelReadbackConfirmed {
				t.Fatalf("%s %q", result.Level, result.Reason)
			}
			waitFor(t, "the renewal to wait", func() bool { return r.clk.waiting() == 1 })
			before := r.log()
			completion := r.execute(booleanArg(false))
			if completion.Outcome != operation.OutcomeFailedNoContact || completion.Dispatch.Delivery != operation.DeliveryNotSent {
				t.Fatalf("%s", completion.Outcome)
			}
			if len(r.log()) != len(before) {
				t.Fatalf("something was sent: %v", r.log())
			}
			if !r.armed() {
				t.Fatal("the refusal changed the renewal of the limit in force")
			}
			last, ok := r.reader.Feed().LastProvisional()
			if !ok || last.Readback.HasConfiguredCurrent != (configured != nil) {
				t.Fatalf("the matching t28 is not kept: %+v", last)
			}
		})
	}
}

// A request for the configured current as amperes is an ordinary set: it is
// recorded as one and renewed.
func TestSettingTheConfiguredCurrentIsNotARelease(t *testing.T) {
	r := newRig(t)
	r.ep.push(r.readback(idle(16), 990))
	r.exchange(device(16, 900, false), 1000, 1002)
	completion := r.execute(quantityArg(amperes("16", 0)))
	if completion.Outcome != operation.OutcomeApplied || completion.Readback == nil {
		t.Fatalf("%s", completion.Outcome)
	}
	for _, e := range completion.OutcomeEvidence {
		if e.Kind == KindRelease {
			t.Fatal("a set is recorded as a release")
		}
	}
	waitFor(t, "the renewal to wait", func() bool { return r.clk.waiting() == 1 })
}

func (r *rig) armed() bool {
	r.writer.mu.Lock()
	defer r.writer.mu.Unlock()
	return r.writer.renewal != nil
}
