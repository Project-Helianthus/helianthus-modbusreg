package tesla

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

// teslaWaitCommand is one command of a user: the replies of the station and the
// call, which checks the reply it returns. noSend is the result's own statement.
type teslaWaitCommand struct {
	name    string
	replies func(*testing.T) [][]byte
	call    func(context.Context, *Gen3ReadAcquisition) (noSend bool, err error)
}

func teslaWaitNative(name string, call func(*Gen3ReadAcquisition, context.Context) (Gen3ReadRecord, error)) teslaWaitCommand {
	return teslaWaitCommand{
		name:    name,
		replies: func(*testing.T) [][]byte { return [][]byte{{5, 0x32, 3, 0xc2, 2, 0}} },
		call: func(ctx context.Context, acquisition *Gen3ReadAcquisition) (bool, error) {
			record, err := call(acquisition, ctx)
			if err == nil && record.State != Gen3ReadEvidenceAck {
				err = fmt.Errorf("native reply: %s %s", record.State, record.Cause)
			}
			return record.State == Gen3ReadEvidenceNoSend, err
		},
	}
}

func teslaWaitCommands() []teslaWaitCommand {
	limit := func(name string, input ProvisionalCurrentLimitRequest, replies func(*testing.T) [][]byte) teslaWaitCommand {
		return teslaWaitCommand{name: name, replies: replies, call: func(ctx context.Context, acquisition *Gen3ReadAcquisition) (bool, error) {
			result, err := acquisition.SetProvisionalCurrentLimit(ctx, input)
			if err == nil && (!result.Acknowledged || result.Comparison != CurrentLimitMatch) {
				err = fmt.Errorf("limit reply: %+v", result)
			}
			return result.NoSend, err
		}}
	}
	set := ProvisionalCurrentLimitRequest{LimitCurrentMaxAmps: 16, LimitTimeoutSeconds: 900}
	return []teslaWaitCommand{
		{
			name: "stored current",
			replies: func(t *testing.T) [][]byte {
				return [][]byte{teslaSerialMessage(6, 6, 10, 2, 8, 32),
					teslaGen3ReadTerminal(t, FC100OperationWCConfigureSettings, EncodeTeslaPersistentSettingsBody(16))}
			},
			call: func(ctx context.Context, acquisition *Gen3ReadAcquisition) (bool, error) {
				result, err := acquisition.ConfigurePersistentCurrent(ctx, PersistentSettingsRequest{16, "waiting", time.Now().Add(5 * time.Second)})
				if err == nil && (result.Comparison != CurrentLimitMatch || result.ReturnedMaxOutputCurrentAmps != 16) {
					err = fmt.Errorf("settings reply: %+v", result)
				}
				return result.NoSend, err
			},
		},
		limit("provisional limit", set, func(t *testing.T) [][]byte {
			configured := uint32(32)
			return [][]byte{teslaSerialMessage(6, 25, 10, 7, 8, 16, 16, 0x84, 7, 24, 0),
				teslaGen3ReadTerminal(t, FC100OperationWCGetProvisional, teslaReadbackBody(set, &configured, false))}
		}),
		limit("release of a limit", ProvisionalCurrentLimitRequest{Release: true}, func(*testing.T) [][]byte {
			removal := teslaSerialMessage(6, 25, 10, 6, 8, 0, 16, 0, 24, 0)
			return [][]byte{removal, teslaSerialMessage(6, 28, 10, 2, 8, 32, 16, 32)}
		}),
		teslaWaitNative("native command", (*Gen3ReadAcquisition).EnableCharging),
		{
			name: "on-demand read",
			replies: func(t *testing.T) [][]byte {
				return [][]byte{teslaGen3ReadTerminal(t, FC100OperationWCGetProvisional, nil)}
			},
			call: func(ctx context.Context, acquisition *Gen3ReadAcquisition) (bool, error) {
				record, err := acquisition.Acquire(ctx, FC100OperationWCGetProvisional)
				if err == nil && record.State != Gen3ReadEvidenceAck {
					err = fmt.Errorf("read reply: %s %s", record.State, record.Cause)
				}
				return record.RequestID == 0, err
			},
		},
	}
}

func newTeslaWaitHarness(t *testing.T) *teslaGen3ReadHarness {
	t.Helper()
	return teslaPersistentHarness(t, nil)
}

// teslaProvisionalWaitHarness adds the window of the limit readback.
func teslaProvisionalWaitHarness(t *testing.T) *teslaGen3ReadHarness {
	t.Helper()
	return newTeslaGen3ReadHarness(t, func(config *Gen3ReadAcquisitionConfig) {
		gen3 := config.Gen3.config
		gen3.Version = "26.34.0"
		gen3.PersistentSettingsOperationVersion = HSCFC100OperationCompatibilityV1
		gen3.PersistentCurrentOnlyQualified = true
		config.Gen3 = mustTeslaGen3Profile(t, gen3)
		config.PersistentIdentityCapacity = 3
		config.Windows[FC100OperationWCConfigureSettings] = Gen3ReadWindow{Freshness: time.Second, Retention: 2 * time.Second}
		config.Windows[FC100OperationWCGetProvisional] = Gen3ReadWindow{Freshness: time.Second, Retention: 2 * time.Second}
	})
}

// teslaHeld is one scripted exchange that runs until release is closed.
type teslaHeld struct{ started, release chan struct{} }

func teslaPushHeld(h *teslaGen3ReadHarness, terminal []byte) teslaHeld {
	held := teslaHeld{make(chan struct{}), make(chan struct{})}
	h.endpoint().push(teslaGen3FakeStep{terminal: terminal, started: held.started, release: held.release})
	return held
}

type teslaPoll struct {
	records []Gen3ReadRecord
	err     error
}

// teslaPollHeld starts a polling cycle and holds it inside its first read.
func teslaPollHeld(t *testing.T, ctx context.Context, h *teslaGen3ReadHarness) (teslaHeld, <-chan teslaPoll) {
	t.Helper()
	held := teslaPushHeld(h, teslaGen3ReadTerminal(t, teslaGen3ReadTestOperations[0], nil))
	done := make(chan teslaPoll, 1)
	go func() {
		records, err := h.acquisition.PollOnce(ctx)
		done <- teslaPoll{records, err}
	}()
	<-held.started
	return held, done
}

func teslaPushReplies(h *teslaGen3ReadHarness, replies [][]byte) {
	for _, reply := range replies {
		h.endpoint().push(teslaGen3FakeStep{terminal: reply})
	}
}

func teslaPushPollRest(t *testing.T, h *teslaGen3ReadHarness) {
	t.Helper()
	for _, operation := range teslaGen3ReadTestOperations[1:] {
		h.endpoint().push(teslaGen3FakeStep{terminal: teslaGen3ReadTerminal(t, operation, nil)})
	}
}

type teslaCall struct {
	noSend bool
	err    error
}

func teslaStartCall(ctx context.Context, h *teslaGen3ReadHarness, command teslaWaitCommand) <-chan teslaCall {
	done := make(chan teslaCall, 1)
	go func() {
		noSend, err := command.call(ctx, h.acquisition)
		done <- teslaCall{noSend, err}
	}()
	return done
}

func teslaAwaitWaiters(t *testing.T, acquisition *Gen3ReadAcquisition, count int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		acquisition.mu.Lock()
		waiting := len(acquisition.waiters)
		acquisition.mu.Unlock()
		if waiting == count {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d calls wait for the line, want %d", waiting, count)
		}
		time.Sleep(time.Millisecond)
	}
}

func teslaReceive[T any](t *testing.T, done <-chan T) T {
	t.Helper()
	select {
	case value := <-done:
		return value
	case <-time.After(5 * time.Second):
		t.Fatal("the call did not return")
		panic("unreachable")
	}
}

// teslaPollPayload is the request of the polled operation at index.
func teslaPollPayload(t *testing.T, h *teslaGen3ReadHarness, index int) []byte {
	t.Helper()
	qualified, _ := teslaGen3ReadQualifiedOperation(teslaGen3ReadTestOperations[index])
	request, _, err := h.profile.EncodeQualifiedFunction(qualified)
	if err != nil {
		t.Fatal(err)
	}
	return request.Payload()
}

// teslaSent is every request of every endpoint the harness opened.
func teslaSent(h *teslaGen3ReadHarness) [][]byte {
	h.mu.Lock()
	defer h.mu.Unlock()
	var sent [][]byte
	for _, endpoint := range h.endpoints {
		endpoint.mu.Lock()
		for _, request := range endpoint.requests {
			sent = append(sent, request.Payload())
		}
		endpoint.mu.Unlock()
	}
	return sent
}

func teslaOnlyPollReads(t *testing.T, h *teslaGen3ReadHarness) {
	t.Helper()
	for _, payload := range teslaSent(h) {
		found := false
		for index := range teslaGen3ReadTestOperations {
			found = found || bytes.Equal(payload, teslaPollPayload(t, h, index))
		}
		if !found {
			t.Fatalf("a request of an ended command was sent: %x", payload)
		}
	}
}

func TestTeslaCommandFollowsTheRunningReadOfACycle(t *testing.T) {
	for _, command := range teslaWaitCommands() {
		t.Run(command.name, func(t *testing.T) {
			h := teslaProvisionalWaitHarness(t)
			read, poll := teslaPollHeld(t, context.Background(), h)
			replies := command.replies(t)
			teslaPushReplies(h, replies)
			teslaPushPollRest(t, h)
			call := teslaStartCall(context.Background(), h, command)
			teslaAwaitWaiters(t, h.acquisition, 1)
			if _, err := h.acquisition.PollOnce(context.Background()); !errors.Is(err, ErrTeslaGen3ReadAcquisitionBusy) {
				t.Fatalf("periodic read on a taken line: %v", err)
			}
			if sent := h.endpoint().exchanges(); sent != 1 {
				t.Fatalf("%d requests while the read runs", sent)
			}
			close(read.release)
			if got := teslaReceive(t, call); got.err != nil || got.noSend {
				t.Fatalf("command: %+v", got)
			}
			cycle := teslaReceive(t, poll)
			if cycle.err != nil || len(cycle.records) != len(teslaGen3ReadTestOperations) {
				t.Fatalf("cycle: %d records, %v", len(cycle.records), cycle.err)
			}
			sent := teslaSent(h)
			if len(sent) != len(teslaGen3ReadTestOperations)+len(replies) {
				t.Fatalf("%d requests", len(sent))
			}
			for index := range teslaGen3ReadTestOperations {
				at := index
				if index != 0 {
					at += len(replies)
				}
				if !bytes.Equal(sent[at], teslaPollPayload(t, h, index)) {
					t.Fatalf("request %d is not the polled read %d: %x", at, index, sent[at])
				}
			}
		})
	}
}

func TestTeslaCommandWaitEndsWithItsDeadlineOrContext(t *testing.T) {
	for _, command := range teslaWaitCommands() {
		for name, cause := range map[string]error{"canceled": context.Canceled, "deadline": context.DeadlineExceeded} {
			t.Run(command.name+" "+name, func(t *testing.T) {
				h := teslaProvisionalWaitHarness(t)
				read, poll := teslaPollHeld(t, context.Background(), h)
				teslaPushPollRest(t, h)
				ctx, cancel := context.WithCancel(context.Background())
				if cause == context.DeadlineExceeded {
					ctx, cancel = context.WithTimeout(context.Background(), 30*time.Millisecond)
				}
				defer cancel()
				call := teslaStartCall(ctx, h, command)
				if cause == context.Canceled {
					teslaAwaitWaiters(t, h.acquisition, 1)
					cancel()
				}
				got := teslaReceive(t, call)
				if !got.noSend || !errors.Is(got.err, ErrTeslaLineWait) || !errors.Is(got.err, cause) {
					t.Fatalf("command: %+v", got)
				}
				teslaAwaitWaiters(t, h.acquisition, 0)
				close(read.release)
				if cycle := teslaReceive(t, poll); cycle.err != nil {
					t.Fatal(cycle.err)
				}
				teslaOnlyPollReads(t, h)
				if sent := len(teslaSent(h)); sent != len(teslaGen3ReadTestOperations) {
					t.Fatalf("%d requests", sent)
				}
			})
		}
	}
}

// The stored current carries its own deadline beside the context.
func TestTeslaStoredCurrentDeadlineEndsTheWait(t *testing.T) {
	h := newTeslaWaitHarness(t)
	read, poll := teslaPollHeld(t, context.Background(), h)
	teslaPushPollRest(t, h)
	result, err := h.acquisition.ConfigurePersistentCurrent(context.Background(), PersistentSettingsRequest{16, "short", time.Now().Add(30 * time.Millisecond)})
	if !result.NoSend || !errors.Is(err, ErrTeslaLineWait) || !errors.Is(err, context.DeadlineExceeded) || result.Reason != err.Error() {
		t.Fatalf("result=%+v, %v", result, err)
	}
	close(read.release)
	teslaReceive(t, poll)
	teslaOnlyPollReads(t, h)
}

// Commands are sent in the order in which they arrived, also one that arrives
// while another one runs inside a cycle.
func TestTeslaCommandsAreSentInTheOrderOfArrival(t *testing.T) {
	h := newTeslaWaitHarness(t)
	ctx := context.Background()
	enable := teslaWaitNative("enable", (*Gen3ReadAcquisition).EnableCharging)
	disable := teslaWaitNative("disable", (*Gen3ReadAcquisition).DisableCharging)
	ack := enable.replies(t)[0]
	read, poll := teslaPollHeld(t, ctx, h)
	first := teslaPushHeld(h, ack)
	teslaPushReplies(h, [][]byte{ack, ack, ack})
	teslaPushPollRest(t, h)

	var calls []<-chan teslaCall
	for index, command := range []teslaWaitCommand{disable, enable, disable} {
		calls = append(calls, teslaStartCall(ctx, h, command))
		teslaAwaitWaiters(t, h.acquisition, index+1)
	}
	close(read.release)
	<-first.started
	calls = append(calls, teslaStartCall(ctx, h, enable))
	teslaAwaitWaiters(t, h.acquisition, 3)
	close(first.release)
	for _, call := range calls {
		if got := teslaReceive(t, call); got.err != nil {
			t.Fatal(got.err)
		}
	}
	if cycle := teslaReceive(t, poll); cycle.err != nil {
		t.Fatal(cycle.err)
	}
	sent := teslaSent(h)
	// The last byte of a charge command is its command number.
	var order []byte
	for _, payload := range sent[1:5] {
		order = append(order, payload[len(payload)-1])
	}
	if !bytes.Equal(order, []byte{2, 1, 2, 1}) || len(sent) != 4+len(teslaGen3ReadTestOperations) ||
		!bytes.Equal(sent[5], teslaPollPayload(t, h, 1)) {
		t.Fatalf("commands %v of %d requests", order, len(sent))
	}
}

func TestTeslaCommandWaitEndsWithStopAndClose(t *testing.T) {
	stopped := errors.New("stopped by its owner")
	for _, tc := range []struct {
		name   string
		end    func(*Gen3ReadAcquisition)
		reason error
		reads  int
	}{
		{"Stop", func(acquisition *Gen3ReadAcquisition) { acquisition.Withdraw(stopped) }, stopped, len(teslaGen3ReadTestOperations)},
		{"Close", func(acquisition *Gen3ReadAcquisition) { _ = acquisition.Close() }, ErrTeslaGen3ReadAcquisitionClosed, 1},
	} {
		for _, command := range teslaWaitCommands() {
			t.Run(tc.name+" "+command.name, func(t *testing.T) {
				h := teslaProvisionalWaitHarness(t)
				read, poll := teslaPollHeld(t, context.Background(), h)
				teslaPushPollRest(t, h)
				call := teslaStartCall(context.Background(), h, command)
				teslaAwaitWaiters(t, h.acquisition, 1)
				tc.end(h.acquisition)
				if got := teslaReceive(t, call); !got.noSend || !errors.Is(got.err, tc.reason) {
					t.Fatalf("command: %+v", got)
				}
				close(read.release)
				teslaReceive(t, poll)
				// A later command is refused with the same reason on a free line.
				if noSend, err := command.call(context.Background(), h.acquisition); !noSend || !errors.Is(err, tc.reason) {
					t.Fatalf("later command: %t, %v", noSend, err)
				}
				teslaOnlyPollReads(t, h)
				if sent := len(teslaSent(h)); sent != tc.reads {
					t.Fatalf("%d requests, want %d", sent, tc.reads)
				}
			})
		}
	}
}

func TestTeslaCommandWaitEndsWithRestart(t *testing.T) {
	for _, command := range teslaWaitCommands() {
		t.Run(command.name, func(t *testing.T) {
			h := teslaProvisionalWaitHarness(t)
			ctx := context.Background()
			read, poll := teslaPollHeld(t, ctx, h)
			call := teslaStartCall(ctx, h, command)
			teslaAwaitWaiters(t, h.acquisition, 1)
			restarted := make(chan error, 1)
			go func() { restarted <- h.acquisition.Restart(ctx) }()
			if got := teslaReceive(t, call); !got.noSend || !errors.Is(got.err, ErrTeslaLineWaitRestarted) {
				t.Fatalf("command: %+v", got)
			}
			teslaAwaitWaiters(t, h.acquisition, 1)
			if noSend, err := command.call(ctx, h.acquisition); !noSend || !errors.Is(err, ErrTeslaLineWaitRestarted) {
				t.Fatalf("command during the restart: %t, %v", noSend, err)
			}
			if err := h.acquisition.Restart(ctx); !errors.Is(err, ErrTeslaGen3ReadAcquisitionBusy) {
				t.Fatalf("second restart: %v", err)
			}
			close(read.release)
			if err := teslaReceive(t, restarted); err != nil {
				t.Fatal(err)
			}
			teslaReceive(t, poll)
			teslaOnlyPollReads(t, h)
			if h.opens != 2 {
				t.Fatalf("%d endpoints", h.opens)
			}
		})
	}
}

// A Restart whose context ends while it waits restarts nothing and leaves the
// line usable.
func TestTeslaRestartWaitEndsWithItsContext(t *testing.T) {
	h := newTeslaWaitHarness(t)
	enable := teslaWaitNative("enable", (*Gen3ReadAcquisition).EnableCharging)
	read, poll := teslaPollHeld(t, context.Background(), h)
	teslaPushPollRest(t, h)
	call := teslaStartCall(context.Background(), h, enable)
	teslaAwaitWaiters(t, h.acquisition, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if err := h.acquisition.Restart(ctx); !errors.Is(err, ErrTeslaLineWait) {
		t.Fatalf("restart: %v", err)
	}
	teslaReceive(t, call)
	close(read.release)
	teslaReceive(t, poll)
	teslaPushReplies(h, enable.replies(t))
	if _, err := enable.call(context.Background(), h.acquisition); err != nil || h.opens != 1 {
		t.Fatalf("after the restart: %v, %d endpoints", err, h.opens)
	}
}

// A cycle that gave way ends with its context or with Close while the command
// still runs.
func TestTeslaSuspendedCycleEnds(t *testing.T) {
	for _, name := range []string{"context", "Close"} {
		t.Run(name, func(t *testing.T) {
			h := newTeslaWaitHarness(t)
			enable := teslaWaitNative("enable", (*Gen3ReadAcquisition).EnableCharging)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			read, poll := teslaPollHeld(t, ctx, h)
			running := teslaPushHeld(h, enable.replies(t)[0])
			call := teslaStartCall(context.Background(), h, enable)
			teslaAwaitWaiters(t, h.acquisition, 1)
			close(read.release)
			<-running.started
			want := context.Canceled
			if name == "context" {
				cancel()
			} else {
				want = ErrTeslaGen3ReadAcquisitionClosed
				_ = h.acquisition.Close()
			}
			if cycle := teslaReceive(t, poll); !errors.Is(cycle.err, want) || len(cycle.records) != 1 {
				t.Fatalf("cycle: %d records, %v", len(cycle.records), cycle.err)
			}
			if name == "context" {
				if _, err := h.acquisition.PollOnce(context.Background()); !errors.Is(err, ErrTeslaGen3ReadAcquisitionBusy) {
					t.Fatalf("the command lost the line: %v", err)
				}
			}
			close(running.release)
			got := teslaReceive(t, call)
			if name == "context" && got.err != nil {
				t.Fatal(got.err)
			}
			h.acquisition.mu.Lock()
			defer h.acquisition.mu.Unlock()
			if h.acquisition.busy {
				t.Fatal("the line was not freed")
			}
		})
	}
}

// What a caller adds to the context of a command applies to its wait alone.
func TestTeslaCommandWaitBounds(t *testing.T) {
	ownerEnded := errors.New("the owner ended")
	set := ProvisionalCurrentLimitRequest{LimitCurrentMaxAmps: 16, LimitTimeoutSeconds: 900}
	for _, tc := range []struct {
		name     string
		held     bool
		limitEnd time.Duration
		ownerEnd bool
		timeout  uint32
	}{
		{"waited for a later end", true, 30 * time.Second, false, 30},
		{"waited for an end beyond the lifetime", true, time.Hour, false, 900},
		{"waited past the end", true, -time.Second, false, 0},
		{"free line", false, 30 * time.Second, false, 900},
		{"owner ends the wait", true, time.Hour, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := teslaProvisionalWaitHarness(t)
			owner, end := context.WithCancelCause(context.Background())
			defer end(nil)
			ctx := WithTeslaLimitEnd(WithTeslaLineWaitEnd(context.Background(), owner), time.Now().Add(tc.limitEnd))
			var read teslaHeld
			done := make(chan struct{})
			if tc.held {
				read = teslaPushHeld(h, teslaGen3ReadTerminal(t, FC100OperationWCGetVitals, nil))
				go func() {
					defer close(done)
					_, _ = h.acquisition.Acquire(context.Background(), FC100OperationWCGetVitals)
				}()
				<-read.started
			}
			sentTimeout := []byte{16, 0x84, 7}
			if tc.timeout == 30 {
				sentTimeout = []byte{16, 30}
			}
			if tc.timeout != 0 {
				// The station returns the request as its t25 reply.
				body := append(append([]byte{8, 16}, sentTimeout...), 24, 0)
				teslaPushReplies(h, [][]byte{teslaSerialMessage(6, 25, append([]byte{10, byte(len(body))}, body...)...),
					teslaGen3ReadTerminal(t, FC100OperationWCGetProvisional, append([]byte{10, byte(len(body))}, body...))})
			}
			var result ProvisionalCurrentLimitResult
			var err error
			returned := make(chan struct{})
			go func() {
				defer close(returned)
				result, err = h.acquisition.SetProvisionalCurrentLimit(ctx, set)
			}()
			if tc.held {
				teslaAwaitWaiters(t, h.acquisition, 1)
				if tc.ownerEnd {
					end(ownerEnded)
					teslaReceive(t, returned)
				}
				close(read.release)
				teslaReceive(t, done)
			}
			teslaReceive(t, returned)
			switch {
			case tc.ownerEnd:
				if !errors.Is(err, ownerEnded) || !result.NoSend || h.endpoint().exchanges() != 1 {
					t.Fatalf("result=%+v, %v", result, err)
				}
			case tc.timeout == 0:
				if err == nil || !result.NoSend || h.endpoint().exchanges() != 1 {
					t.Fatalf("result=%+v, %v", result, err)
				}
			default:
				if err != nil || result.Requested != set || result.Encoded.LimitTimeoutSeconds != tc.timeout || !result.Acknowledged {
					t.Fatalf("result=%+v, %v", result, err)
				}
			}
		})
	}
}
