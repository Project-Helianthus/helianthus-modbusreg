package driver

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"reflect"
	"syscall"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-modbusreg/driver/evse/observe"
)

func unmatchedEarlyObserverArgs() [][]string {
	return [][]string{{"gateway"}, {"gateway", "-scan"}, {"gateway", "tesla-observe-x"}, {"gateway", "-tesla-observe"}}
}

type earlyObserverSource struct {
	wire   []byte
	reads  int
	closes int
}

func (s *earlyObserverSource) ReceiveByte(context.Context) (byte, error) {
	s.reads++
	if len(s.wire) == 0 {
		return 0, syscall.EIO
	}
	b := s.wire[0]
	s.wire = s.wire[1:]
	return b, nil
}

func (s *earlyObserverSource) Close() error {
	s.closes++
	return nil
}

func TestEarlyObserverDispatch(t *testing.T) {
	var stderr bytes.Buffer
	var opened []string
	source := &earlyObserverSource{}
	builds := 0
	ports := func() observe.Ports {
		builds++
		return observe.Ports{
			OpenSerial: func(path string) (observe.ByteSource, error) {
				opened = append(opened, path)
				return source, nil
			},
			Now: time.Now, Stderr: &stderr,
		}
	}
	for _, argv := range unmatchedEarlyObserverArgs() {
		if handled, status := dispatchEarlyObserver(argv, ports); handled || status != 0 {
			t.Fatalf("unexpected dispatch for %q: handled %t status %d", argv, handled, status)
		}
	}
	if builds != 0 || len(opened) != 0 || stderr.Len() != 0 {
		t.Fatalf("unmatched input built %d ports, opened %v and wrote %q", builds, opened, stderr.String())
	}
	if handled, status := dispatchEarlyObserver([]string{"gateway", "tesla-observe"}, ports); !handled || status != 2 || len(opened) != 0 {
		t.Fatalf("bare command: handled %t status %d opened %v", handled, status, opened)
	}
	withEarlyObserverDirectory(t)
	argv := []string{"gateway", "tesla-observe", "-serial-path", "synthetic-device", "-prepare"}
	original := append([]string(nil), argv...)
	if handled, status := dispatchEarlyObserver(argv, ports); !handled || status != 0 {
		t.Fatalf("prepare: handled %t status %d: %s", handled, status, &stderr)
	}
	if !reflect.DeepEqual(argv, original) || !reflect.DeepEqual(opened, []string{"synthetic-device"}) || source.closes != 1 || source.reads != 0 {
		t.Fatalf("argv %v opened %v closed %d reads %d", argv, opened, source.closes, source.reads)
	}
	if files, err := os.ReadDir("."); err != nil || len(files) != 0 {
		t.Fatalf("prepare wrote files %v: %v", files, err)
	}
}

func TestEarlyObserverFollowsCallerCancellation(t *testing.T) {
	parent, cancelParent := context.WithCancel(context.Background())
	t.Cleanup(cancelParent)
	child, cancelChild := earlyObserverPorts(parent).Context()
	t.Cleanup(cancelChild)
	cancelParent()
	if child.Err() != context.Canceled {
		t.Fatalf("caller cancellation did not reach observer: %v", child.Err())
	}
}

func TestEarlyObserverSelectedSerialOperands(t *testing.T) {
	ctx := context.Background()
	factory := &Factory{}
	for _, argv := range unmatchedEarlyObserverArgs() {
		if handled, status, err := factory.DispatchEarly(ctx, argv); handled || status != 0 || err != nil {
			t.Fatalf("unexpected dispatch for %q: handled %t status %d err %v", argv, handled, status, err)
		}
	}
	if handled, status, err := factory.DispatchEarly(ctx, []string{"gateway", "tesla-observe"}); !handled || status != 2 || err != nil {
		t.Fatalf("bare command: handled %t status %d err %v", handled, status, err)
	}
	t.Run("recorded serial operands", func(t *testing.T) {
		recordPath := os.Getenv("OBSERVER_SERIAL_RECORD")
		if recordPath == "" {
			t.Skip("serial operand recorder overlay is not in use")
		}
		checkEarlyObserverSerialRecord(t, factory, recordPath)
	})
}

func checkEarlyObserverSerialRecord(t *testing.T, factory *Factory, recordPath string) {
	t.Helper()
	ctx := context.Background()
	withEarlyObserverDirectory(t)
	argv := []string{"gateway", "tesla-observe", "-serial-path", "synthetic-device", "-prepare"}
	if handled, status, err := factory.DispatchEarly(ctx, argv); !handled || status != 0 || err != nil {
		t.Fatalf("prepare: handled %t status %d err %v", handled, status, err)
	}
	var record struct {
		Path string
		Baud uint32
	}
	readEarlyObserverJSON(t, recordPath, &record)
	if record.Path != "synthetic-device" || record.Baud != 115200 {
		t.Fatalf("serial opener received path %q and baud %d, want synthetic-device at 115200", record.Path, record.Baud)
	}
}

func readEarlyObserverJSON(t *testing.T, path string, out any) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, out); err != nil {
		t.Fatal(err)
	}
}

func withEarlyObserverDirectory(t *testing.T) {
	t.Helper()
	working, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chdir(working); err != nil {
			t.Error(err)
		}
	})
}

type earlyObserverRecording struct {
	Case struct {
		Name  string
		Argv  []string
		Clock time.Time
		Wire  []byte
		Seed  bool
	}
	Expected earlyObserverResult
}

type earlyObserverResult struct {
	Status                  int
	Stderr                  []byte
	Opened                  []string
	Reads, Closes, Contexts int
	Files                   []earlyObserverFile
}

type earlyObserverFile struct {
	Name string
	Data []byte
	Mode os.FileMode
}

func TestEarlyObserverFixedClockDonorParity(t *testing.T) {
	var recordings []earlyObserverRecording
	readEarlyObserverJSON(t, "evse/observe/testdata/fixed-clock.json", &recordings)
	remaining := map[string]bool{"Prepare": true, "Evidence": true, "Worksheet": true, "Append": true}
	for _, recording := range recordings {
		name := recording.Case.Name
		if !remaining[name] {
			continue
		}
		delete(remaining, name)
		t.Run(name, func(t *testing.T) {
			withEarlyObserverDirectory(t)
			got := replayEarlyObserver(t, recording)
			if !reflect.DeepEqual(got, recording.Expected) {
				t.Errorf("dispatch differs from donor: status %d, stderr %q, opens %v, reads %d, closes %d, contexts %d, files %d",
					got.Status, got.Stderr, got.Opened, got.Reads, got.Closes, got.Contexts, len(got.Files))
			}
		})
	}
	if len(remaining) != 0 {
		t.Fatalf("missing port-only donor cases: %v", remaining)
	}
}

func replayEarlyObserver(t *testing.T, recording earlyObserverRecording) earlyObserverResult {
	t.Helper()
	var result earlyObserverResult
	var stderr bytes.Buffer
	ports := func() observe.Ports {
		return observe.Ports{
			OpenSerial: func(path string) (observe.ByteSource, error) {
				result.Opened = append(result.Opened, path)
				return &earlyObserverRecordingSource{earlyObserverSource{wire: recording.Case.Wire}, &result}, nil
			},
			Now:    func() time.Time { return recording.Case.Clock },
			Stderr: &stderr,
			Context: func() (context.Context, context.CancelFunc) {
				result.Contexts++
				return context.WithCancel(context.Background())
			},
		}
	}
	argv := recording.Case.Argv
	if recording.Case.Seed {
		if handled, status := dispatchEarlyObserver(argv[:len(argv)-1], ports); !handled || status != 0 {
			t.Fatalf("seed dispatch: handled %t status %d: %s", handled, status, &stderr)
		}
		result = earlyObserverResult{}
		stderr.Reset()
	}
	handled, status := dispatchEarlyObserver(argv, ports)
	if !handled {
		t.Fatalf("donor argv did not select the observer: %v", argv)
	}
	result.Status, result.Stderr = status, stderr.Bytes()
	result.Files = readEarlyObserverOutputFiles(t)
	return result
}

type earlyObserverRecordingSource struct {
	earlyObserverSource
	result *earlyObserverResult
}

func (s *earlyObserverRecordingSource) ReceiveByte(ctx context.Context) (byte, error) {
	s.result.Reads++
	return s.earlyObserverSource.ReceiveByte(ctx)
}

func (s *earlyObserverRecordingSource) Close() error {
	s.result.Closes++
	return s.earlyObserverSource.Close()
}

func readEarlyObserverOutputFiles(t *testing.T) []earlyObserverFile {
	t.Helper()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	var files []earlyObserverFile
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(entry.Name())
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, earlyObserverFile{entry.Name(), data, info.Mode()})
	}
	return files
}
