package write

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-modbusreg/driver/evse/reader"
	"github.com/Project-Helianthus/helianthus-modbusreg/tesla"
)

// holdRead runs one read and holds it on the line until the returned end is
// called, which also waits for the read.
func (r *rig) holdRead() (end func()) {
	r.t.Helper()
	hold, release := make(chan struct{}), make(chan struct{})
	r.ep.push(step{echo: true, terminal: terminal(4, 3, okBody), hold: hold, release: release})
	done := make(chan error, 1)
	go func() {
		_, err := r.reader.Acquisition().Acquire(ctxb(), tesla.FC100OperationCommonSystemInfo)
		done <- err
	}()
	<-hold
	return func() {
		r.t.Helper()
		close(release)
		if err := <-done; err != nil {
			r.t.Fatal(err)
		}
	}
}

func applying(r *rig, ctx context.Context) <-chan Result {
	r.clk.set(unix(1001))
	done := make(chan Result, 1)
	go func() { done <- r.writer.ApplyAllocatedCurrent(ctx, r.guard(), amperes("16", 0)) }()
	return done
}

func awaitResult(t *testing.T, done <-chan Result) Result {
	t.Helper()
	select {
	case result := <-done:
		return result
	case <-time.After(5 * time.Second):
		t.Fatal("the command did not return")
		return Result{}
	}
}

func wantUnsent(t *testing.T, result Result, reason string) {
	t.Helper()
	if result.Level != LevelFailedNoContact || result.HasSent || !strings.Contains(result.Reason, reason) {
		t.Fatalf("level %s (%s), sent %t; want unsent with %q", result.Level, result.Reason, result.HasSent, reason)
	}
}

func TestACommandFollowsARunningRead(t *testing.T) {
	r := newRig(t)
	end := r.holdRead()
	r.setFor(device(16, 900, false))
	done := applying(r, ctxb())
	time.Sleep(nothing)
	r.wantLog("poll")
	end()
	if result := awaitResult(t, done); result.Level != LevelReadbackConfirmed {
		t.Fatalf("level %s (%s)", result.Level, result.Reason)
	}
	r.wantLog("poll", "t25(16,900,false)", "t27")
}

// A read that got no reply is still running while its generation recovers.
func TestACommandWaitsThroughTheRecoveryOfARead(t *testing.T) {
	r := newRig(t)
	recovering, release := make(chan struct{}), make(chan struct{})
	r.ep.recovering = func() { close(recovering); <-release }
	r.ep.push(step{timeout: true})
	r.setFor(device(16, 900, false))
	read := make(chan error, 1)
	go func() {
		_, err := r.reader.Acquisition().Acquire(ctxb(), tesla.FC100OperationCommonSystemInfo)
		read <- err
	}()
	<-recovering
	done := applying(r, ctxb())
	time.Sleep(nothing)
	r.wantLog("poll")
	close(release)
	if err := <-read; err != nil {
		t.Fatal(err)
	}
	if result := awaitResult(t, done); result.Level != LevelReadbackConfirmed {
		t.Fatalf("level %s (%s)", result.Level, result.Reason)
	}
	r.wantLog("poll", "t25(16,900,false)", "t27")
}

// The release of the 24.44.3 layout reads the configured current first.
func TestAReleaseAndItsReadFollowARunningRead(t *testing.T) {
	r := newRig(t)
	end := r.holdRead()
	r.ep.push(r.readback(idle(32), 1000))
	r.exchange(device(32, 900, false), 1002, 1004)
	done := make(chan struct{})
	go func() { defer close(done); r.execute(booleanArg(false)) }()
	time.Sleep(nothing)
	r.wantLog("poll")
	end()
	<-done
	r.wantLog("poll", "t27", "t25(32,900,false)", "t27")
}

func TestStoppingEndsAWaitingCommand(t *testing.T) {
	for name, tc := range map[string]struct {
		stop   func(*rig)
		reason string
	}{
		"writer": {func(r *rig) {
			if report := r.writer.Stop(ctxb()); !report.Confirmed {
				r.t.Errorf("%+v", report)
			}
		}, ReasonStopped},
		"reader": {func(r *rig) { r.reader.FenceWithdrawal() }, reader.ErrChargerFenced.Error()},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			end := r.holdRead()
			done := applying(r, ctxb())
			time.Sleep(nothing)
			tc.stop(r)
			wantUnsent(t, awaitResult(t, done), tc.reason)
			end()
			r.wantLog("poll")
		})
	}
}

// The first command waits for the line, the second for the first one. Each ends
// with its own context.
func TestCommandsWhoseTimeRunsOutSendNothing(t *testing.T) {
	r := newRig(t)
	end := r.holdRead()
	firstCtx, firstCancel := context.WithCancel(ctxb())
	defer firstCancel()
	first := applying(r, firstCtx)
	time.Sleep(nothing)
	secondCtx, secondCancel := context.WithTimeout(ctxb(), nothing)
	defer secondCancel()
	wantUnsent(t, awaitResult(t, applying(r, secondCtx)), ReasonLineWait)
	firstCancel()
	result := awaitResult(t, first)
	wantUnsent(t, result, tesla.ErrTeslaLineWait.Error())
	if result.PublicationErr != nil {
		t.Fatalf("publication: %v", result.PublicationErr)
	}
	end()
	r.wantLog("poll")
}

func TestAStatedExpiryHoldsAcrossAWait(t *testing.T) {
	r := newRig(t)
	end := r.holdRead()
	r.clk.set(unix(1001))
	done := make(chan Result, 1)
	go func() {
		done <- r.writer.ApplyAllocatedCurrentWithExpiry(ctxb(), r.guard(), amperes("16", 0), unix(1101))
	}()
	r.exchange(device(16, 99, false), 1002, 1004)
	time.Sleep(1100 * time.Millisecond)
	end()
	result := awaitResult(t, done)
	if !result.HasSent || result.Sent.LimitTimeoutSeconds >= 100 || result.Sent.LimitTimeoutSeconds < 90 {
		t.Fatalf("lifetime %d of 100 s after a wait: %s", result.Sent.LimitTimeoutSeconds, result.Reason)
	}
}

func TestATimeThatPassesDuringAWaitSendsNothing(t *testing.T) {
	for name, tc := range map[string]struct {
		command func(*rig, time.Time) Result
		reason  string
	}{
		"expiry": {func(r *rig, at time.Time) Result {
			return r.writer.ApplyAllocatedCurrentWithExpiry(ctxb(), r.guard(), amperes("16", 0), at)
		}, ReasonExpiryPassed},
		"end of a permission": {func(r *rig, at time.Time) Result {
			current := amperes("16", 0)
			return r.writer.ApplySupply(ctxb(), r.guard(), SupplyRequest{Current: &current, Until: at})
		}, ReasonEndPassed},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			end := r.holdRead()
			r.clk.set(unix(1001))
			done := make(chan Result, 1)
			go func() { done <- tc.command(r, unix(1001).Add(50*time.Millisecond)) }()
			wantUnsent(t, awaitResult(t, done), tc.reason)
			end()
			r.wantLog("poll")
		})
	}
}

// A renewal tick that waits for the line while the charging permission ends
// sends no current; only the pause follows.
func TestARenewalWhosePermissionEndsDuringAWaitSendsOnlyThePause(t *testing.T) {
	r := newRig(t)
	r.setFor(device(16, 900, false))
	r.clk.set(unix(1001))
	current := amperes("16", 0)
	until := unix(1001).Add(RenewPeriod + 50*time.Millisecond)
	if result := r.writer.ApplySupply(ctxb(), r.guard(), SupplyRequest{Current: &current, Until: until}); !result.Matches {
		t.Fatalf("level %s (%s)", result.Level, result.Reason)
	}
	waitFor(t, "the renewal and the end to wait", func() bool { return r.clk.waiting() == 2 })
	end := r.holdRead()
	r.exchange(device(16, 900, false), 1300, 1302)
	r.clk.advance(RenewPeriod)
	// The permission ends while the read still holds the line.
	time.Sleep(200 * time.Millisecond)
	end()
	waitFor(t, "the renewal to wait again", func() bool { return r.clk.waiting() == 2 })
	r.wantLog("t25(16,900,false)", "t27", "poll")
	// The steps scripted for a renewal were not used: replace them.
	r.ep.mu.Lock()
	r.ep.steps = nil
	r.ep.mu.Unlock()
	r.exchange(device(6, 900, true), 1302, 1304)
	r.clk.advance(time.Second)
	r.wantRequests(5)
	r.wantLog("t25(16,900,false)", "t27", "poll", "t25(6,900,true)", "t27")
}
