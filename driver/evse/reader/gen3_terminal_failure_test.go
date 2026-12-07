package reader

import (
	"context"
	"io/fs"
	"sync/atomic"
	"testing"
	"time"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-modbusreg/tesla"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func TestChargerReaderSignalsTerminalFailureOncePerGeneration(t *testing.T) {
	first, releaseFirst, firstOpens := readerWithBlockedRestart(t, 7)
	second, releaseSecond, secondOpens := readerWithBlockedRestart(t, 8)
	firstSignal, secondSignal := first.TerminalFailure(), second.TerminalFailure()
	if firstSignal == nil || secondSignal == nil || firstSignal == secondSignal || firstSignal != first.TerminalFailure() {
		t.Fatal("expected one stable signal channel for each generation")
	}
	assertChargerSignalOpen(t, firstSignal)
	assertChargerSignalOpen(t, secondSignal)
	close(releaseFirst)
	awaitChargerPollExit(t, first)
	assertChargerSignalClosed(t, firstSignal, firstOpens.Load())
	assertChargerSignalOpen(t, secondSignal)

	first.FenceWithdrawal()
	if report := first.Stop(context.Background()); !report.Confirmed || report.Err != nil {
		t.Fatalf("stop after terminal failure: %+v", report)
	}
	assertChargerSignalClosed(t, firstSignal, firstOpens.Load())

	close(releaseSecond)
	awaitChargerPollExit(t, second)
	assertChargerSignalClosed(t, secondSignal, secondOpens.Load())
}

func TestChargerReaderShutdownDoesNotSignalTerminalFailure(t *testing.T) {
	for _, action := range []string{"stop", "fence", "cancel", "close lifecycle"} {
		t.Run(action, func(t *testing.T) {
			charger, release, _ := readerWithBlockedRestart(t, 7)
			signal := charger.TerminalFailure()
			assertChargerSignalOpen(t, signal)
			stopped := make(chan driver.CloseReport, 1)
			switch action {
			case "stop":
				go func() { stopped <- charger.Stop(context.Background()) }()
				waitFor(t, "the stop fence", charger.fenced.Load)
			case "fence":
				charger.FenceWithdrawal()
			case "cancel":
				charger.cancel()
			case "close lifecycle":
				if err := charger.Acquisition().Close(); err != nil {
					t.Fatal(err)
				}
			}
			close(release)
			awaitChargerPollExit(t, charger)
			assertChargerSignalOpen(t, signal)
			if action == "stop" {
				select {
				case report := <-stopped:
					if !report.Confirmed || report.Err != nil {
						t.Fatalf("stop during restart: %+v", report)
					}
				case <-time.After(time.Second):
					t.Fatal("stop did not finish after the poll exited")
				}
			}
		})
	}
}

func readerWithBlockedRestart(t *testing.T, generation uint64) (*ChargerReader, chan struct{}, *atomic.Int32) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	restarting, release := make(chan struct{}), make(chan struct{})
	var opens atomic.Int32
	cfg := syntheticConfig(tesla.FC100OperationWCGetVitals)
	cfg.PollInterval = time.Millisecond
	pub := syntheticPublication()
	pub.Generation = generation
	charger, err := NewChargerReaderWithTerminalFailure(cfg, pub, ChargerDeps{
		Activation: &activation{},
		Open: func(config modbus.RTUProductionConfig) (tesla.Gen3ReadEndpoint, error) {
			switch opens.Add(1) {
			case 1:
				return &scriptedEndpoint{config: config, generation: 1}, nil
			case 2:
				close(restarting)
				select {
				case <-release:
				case <-ctx.Done():
				}
			}
			return nil, fs.ErrNotExist
		},
	})
	t.Cleanup(func() {
		cancel()
		if charger != nil {
			charger.Stop(context.Background())
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := charger.Start(ctx, &fakeSession{}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-restarting:
	case <-ctx.Done():
		t.Fatal("reader did not attempt to restart")
	}
	return charger, release, &opens
}

func awaitChargerPollExit(t *testing.T, charger *ChargerReader) {
	t.Helper()
	select {
	case <-charger.done:
	case <-time.After(time.Second):
		t.Fatal("the reader poll did not exit")
	}
}

func assertChargerSignalOpen(t *testing.T, signal <-chan struct{}) {
	t.Helper()
	if signal == nil {
		t.Fatal("expected a terminal failure signal channel")
	}
	select {
	case <-signal:
		t.Fatal("terminal failure was signaled")
	default:
	}
}

func assertChargerSignalClosed(t *testing.T, signal <-chan struct{}, opens int32) {
	t.Helper()
	select {
	case _, open := <-signal:
		if open {
			t.Fatal("terminal failure signal is still open")
		}
		if opens != 2 {
			t.Fatalf("got %d opens, want the initial open and one restart", opens)
		}
	default:
		t.Fatal("terminal failure was not signaled")
	}
}
