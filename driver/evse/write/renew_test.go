package write

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-modbusreg/driver/evse/reader"
	"github.com/Project-Helianthus/helianthus-modbusreg/internal/manifestresult"
	"github.com/Project-Helianthus/helianthus-modbusreg/tesla"
)

// setAndHold performs a 16 A set that the device returns as requested.
func setAndHold(t *testing.T, r *rig, configured uint32) Result {
	t.Helper()
	r.setFor(configured, configuredAs(device(16, 900, false), configured))
	result := r.apply(amperes("16", 0))
	if result.Level != LevelReadbackConfirmed {
		t.Fatalf("level %s (%s)", result.Level, result.Reason)
	}
	return result
}

func (r *rig) wantRequests(n int) {
	r.t.Helper()
	waitFor(r.t, "the requests", func() bool { return len(r.log()) >= n })
}

func TestALimitInForceIsSentAgainEveryThreeHundredSeconds(t *testing.T) {
	r := newRig(t)
	setAndHold(t, r, 32)
	waitFor(t, "the renewal to wait", func() bool { return r.clk.waiting() == 1 })
	r.exchange(device(16, 900, false), 1300, 1302)
	r.clk.advance(299 * time.Second)
	time.Sleep(20 * time.Millisecond)
	r.wantLog("t27", "t25(16,900,false)", "t27")
	r.clk.advance(time.Second)
	r.wantRequests(5)
	r.wantLog("t27", "t25(16,900,false)", "t27", "t25(16,900,false)", "t27")
	waitFor(t, "the next renewal to wait", func() bool { return r.clk.waiting() == 1 })
	r.exchange(device(16, 900, false), 1600, 1602)
	r.clk.advance(300 * time.Second)
	r.wantRequests(7)
	r.wantLog("t27", "t25(16,900,false)", "t27", "t25(16,900,false)", "t27", "t25(16,900,false)", "t27")
	logRenewalPrior(t, r, "established", 16, true, []string{"t27", "t25(16,900,false)", "t27", "t25(16,900,false)", "t27", "t25(16,900,false)", "t27"}, true, 16)
}

func TestManagedEVSERenewalComparison(t *testing.T) {
	top := t
	requested := os.Getenv("MANIFEST_CASE")
	matched := false
	for _, tc := range []struct {
		name              string
		setpoint          string
		initial, returned scalars
		current           uint32
		sends             int
		armed             bool
	}{
		{"established", "16", device(16, 900, false), device(16, 900, false), 16, 1, true},
		{"pause", "0", device(6, 900, true), device(6, 900, true), 6, 1, true},
		{"mismatch", "16", device(16, 900, false), device(12, 900, false), 12, 1, false},
		{"initial-not-established", "16", device(12, 900, false), device(12, 900, false), 12, 0, false},
	} {
		caseID := "bb04-managed-evse-renewal-" + tc.name
		if requested != "" && requested != caseID {
			continue
		}
		matched = true
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			r.setFor(32, tc.initial)
			initial := r.apply(amperes(tc.setpoint, 0))
			if initial.Matches != (tc.sends != 0) {
				t.Fatalf("initial result %+v", initial)
			}
			before := len(r.log())
			if initial.Matches {
				waitFor(t, "the first renewal", func() bool { return r.clk.waiting() == 1 })
				r.exchange(tc.returned, 1300, 1302)
			}
			r.clk.advance(RenewPeriod)
			if tc.sends != 0 {
				r.wantRequests(before + 2)
			}
			waitFor(t, "renewal result", func() bool {
				readback, ok := r.reader.Feed().LastProvisional()
				return ok && readback.Readback.LimitCurrentMaxAmps == tc.current && r.armed() == tc.armed &&
					(r.clk.waiting() == 1) == tc.armed
			})
			after := r.log()
			writeCount := func(requests []string) int {
				count := 0
				for _, request := range requests {
					if strings.HasPrefix(request, "t25(") {
						count++
					}
				}
				return count
			}
			sends := writeCount(after[before:])
			readback, _ := r.reader.Feed().LastProvisional()
			current := readback.Readback.LimitCurrentMaxAmps
			armed := r.armed()
			retry := false
			if !armed {
				r.clk.advance(RenewPeriod)
				retry = writeCount(r.log()) > writeCount(after)
			}
			if sends != tc.sends || retry || current != tc.current || armed != tc.armed {
				t.Fatalf("renewal returned=%+v requests=%v armed=%t retry=%t", readback, r.log(), armed, retry)
			}
			if requested == "" {
				return
			}
			row := "managed-evse-renewal-" + tc.name
			if os.Getenv("MANIFEST_ROW") != row || os.Getenv("MANIFEST_ASSERTION") != "native" {
				t.Fatalf("unexpected renewal comparison identity for %s", requested)
			}
			resultFile := manifestresult.New(top, caseID, manifestresult.Specification)
			t.Logf("MANIFEST_RESULT case=%s row=%s assertion=native", caseID, row)
			t.Log("MANIFEST_INPUT raw= qualifiers=qualified clock=clock.synthetic state=observed")
			resultFile.Logf(t, "MANIFEST_FIELD field=native.renewal_send_count expected=%d observed=%d", tc.sends, sends)
			resultFile.Logf(t, "MANIFEST_FIELD field=native.returned_current_A expected=%d observed=%d", tc.current, current)
			resultFile.Logf(t, "MANIFEST_FIELD {\"field\":\"native.renewal_armed_after_tick\",\"expected\":%t,\"observed\":%t}", tc.armed, armed)
			resultFile.Logf(t, "MANIFEST_FIELD {\"field\":\"native.retry_after_mismatch\",\"expected\":false,\"observed\":%t}", retry)
			t.Logf("observed source=%s connector=%s renewal requests=%v readback=%+v", r.pub.Source, r.pub.Connector, after[before:], readback)
		})
	}
	if !matched {
		t.Fatalf("unknown renewal comparison case %q", requested)
	}
}

// The renewal follows the native comparison of the returned t28, not the label
// of the result: a set whose later snapshot is unavailable is still renewed.
func TestRenewalDoesNotWaitForTheResultLabel(t *testing.T) {
	r := newRig(t)
	r.session.mu.Lock()
	r.session.captureErr = errCapture
	r.session.mu.Unlock()
	r.setFor(32, device(16, 900, false))
	result := r.apply(amperes("16", 0))
	if result.Level != LevelProtocolAck || !result.Matches {
		t.Fatalf("level %s matches %t", result.Level, result.Matches)
	}
	waitFor(t, "the renewal to wait", func() bool { return r.clk.waiting() == 1 })
}

func TestARequestThatIsNotEstablishedIsNotRenewed(t *testing.T) {
	rows := map[string]scalars{"another current": device(12, 900, false), "another timeout": device(16, 600, false), "inhibit set": device(16, 900, true)}
	for name, returned := range rows {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.setFor(32, returned)
			r.apply(amperes("16", 0))
			if r.clk.waiting() != 0 {
				t.Fatal("a limit that was not established is renewed")
			}
			r.clk.advance(time.Hour)
			time.Sleep(20 * time.Millisecond)
			r.wantLog("t27", "t25(16,900,false)", "t27")
		})
	}
	t.Run("a request that was refused leaves a limit in force renewed", func(t *testing.T) {
		r := newRig(t)
		setAndHold(t, r, 32)
		waitFor(t, "the renewal to wait", func() bool { return r.clk.waiting() == 1 })
		if result := r.apply(amperes("3", 0)); result.Level != LevelFailedNoContact {
			t.Fatalf("%s", result.Level)
		}
		if r.clk.waiting() != 1 {
			t.Fatal("a refusal ended the renewal")
		}
	})
}

func TestAPauseIsRenewedWithItsOwnTriple(t *testing.T) {
	r := newRig(t)
	r.setFor(32, device(6, 900, true))
	if result := r.apply(amperes("0", 0)); result.Level != LevelReadbackConfirmed {
		t.Fatalf("%s %q", result.Level, result.Reason)
	}
	waitFor(t, "the renewal to wait", func() bool { return r.clk.waiting() == 1 })
	r.exchange(device(6, 900, true), 1300, 1302)
	r.clk.advance(RenewPeriod)
	r.wantRequests(5)
	r.wantLog("t27", "t25(6,900,true)", "t27", "t25(6,900,true)", "t27")
	logRenewalPrior(t, r, "pause", 6, true, []string{"t27", "t25(6,900,true)", "t27", "t25(6,900,true)", "t27"}, true, 0)
}

// A renewal that is not read back as requested ends the renewal and keeps its
// result; it is not sent a second time.
func TestARenewalThatIsNotConfirmedEndsTheRenewalWithoutRetry(t *testing.T) {
	r := newRig(t)
	setAndHold(t, r, 32)
	waitFor(t, "the renewal to wait", func() bool { return r.clk.waiting() == 1 })
	r.exchange(device(12, 900, false), 1300, 1302)
	r.clk.advance(RenewPeriod)
	r.wantRequests(5)
	waitFor(t, "the committed 12 A readback", func() bool {
		c, ok := r.session.candidate(reader.ElementAllocatedCurrent)
		return ok && ampsOf(t, c) == 12
	})
	waitFor(t, "the renewal to end", func() bool { return !r.armed() && r.clk.waiting() == 0 })
	if v, ok := r.reader.View().Fact(reader.ElementAllocatedCurrent); !ok || v.Amps != 12 || !v.Receipt.Wall.Equal(unix(1300)) {
		t.Fatalf("the returned state is not published: %+v", v)
	}
	r.clk.advance(time.Hour)
	time.Sleep(20 * time.Millisecond)
	r.wantLog("t27", "t25(16,900,false)", "t27", "t25(16,900,false)", "t27")
	logRenewalPrior(t, r, "mismatch", 12, false, []string{"t27", "t25(16,900,false)", "t27", "t25(16,900,false)", "t27"}, false, 0)
}

func logRenewalPrior(t *testing.T, r *rig, name string, rawCurrent uint32, wantArmed bool, wantLog []string, retained bool, wantCurrent uint32) {
	t.Helper()
	row := "managed-evse-prior-" + name
	caseID := "bb04-" + row
	if os.Getenv("MANIFEST_CASE") != caseID {
		return
	}
	if os.Getenv("MANIFEST_ROW") != row || os.Getenv("MANIFEST_ASSERTION") != "native" {
		t.Fatalf("unexpected renewal prior comparison identity for %s", caseID)
	}
	waitFor(t, "renewal state", func() bool {
		return r.armed() == wantArmed && (r.clk.waiting() == 1) == wantArmed
	})
	readback, ok := r.reader.Feed().LastProvisional()
	if !ok || !readback.Readback.HasLimitCurrent || readback.Readback.LimitCurrentMaxAmps != rawCurrent {
		t.Fatalf("renewal returned %+v, want %d A", readback, rawCurrent)
	}
	key, err := json.Marshal(map[string]any{
		"first_tick_seconds": int(RenewPeriod / time.Second), "synthetic_readback_A": readback.Readback.LimitCurrentMaxAmps, "test": t.Name(),
	})
	if err != nil {
		t.Fatal(err)
	}
	resultFile := manifestresult.New(t, caseID, manifestresult.Retained)
	t.Logf("MANIFEST_RESULT case=%s row=%s assertion=native", caseID, row)
	t.Logf("MANIFEST_INPUT raw=%s", key)
	fields := []struct {
		name           string
		want, observed any
	}{{"owner.renewal_armed", wantArmed, r.armed()}, {"owner.request_log", wantLog, r.log()}}
	if retained {
		fact, ok := r.reader.View().Fact(reader.ElementAllocatedCurrent)
		if !ok {
			t.Fatal("no retained current")
		}
		fields = append(fields, struct {
			name           string
			want, observed any
		}{"owner.retained_current_A", wantCurrent, fact.Amps})
	}
	for _, field := range fields {
		payload, err := json.Marshal(map[string]any{"field": field.name, "expected": field.want, "observed": field.observed})
		if err != nil {
			t.Fatal(err)
		}
		resultFile.Logf(t, "MANIFEST_FIELD %s", payload)
	}
}

// A tick that meets a read holding the reservation sends no t25; the limit is
// still in force and the next tick sends it again.
func TestATickThatSendsNothingLeavesTheRenewalArmed(t *testing.T) {
	r := newRig(t)
	setAndHold(t, r, 32)
	waitFor(t, "the renewal to wait", func() bool { return r.clk.waiting() == 1 })
	hold, release := make(chan struct{}), make(chan struct{})
	r.ep.push(step{echo: true, terminal: terminal(4, 3, okBody), hold: hold, release: release})
	done := make(chan error, 1)
	go func() {
		_, err := r.reader.Acquisition().Acquire(ctxb(), tesla.FC100OperationCommonSystemInfo)
		done <- err
	}()
	<-hold
	r.clk.advance(RenewPeriod)
	waitFor(t, "the renewal to wait again", func() bool { return r.clk.waiting() == 1 })
	r.wantLog("t27", "t25(16,900,false)", "t27", "poll")
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	r.exchange(device(16, 900, false), 1300, 1302)
	r.clk.advance(RenewPeriod)
	r.wantRequests(6)
	r.wantLog("t27", "t25(16,900,false)", "t27", "poll", "t25(16,900,false)", "t27")
}

func TestStoppingTheWriterEndsTheRenewal(t *testing.T) {
	r := newRig(t)
	setAndHold(t, r, 32)
	waitFor(t, "the renewal to wait", func() bool { return r.clk.waiting() == 1 })
	if report := r.writer.Stop(ctxb()); !report.Confirmed {
		t.Fatalf("%+v", report)
	}
	r.exchange(device(16, 900, false), 1300, 1302)
	r.clk.advance(time.Hour)
	time.Sleep(20 * time.Millisecond)
	r.wantLog("t27", "t25(16,900,false)", "t27")
}
