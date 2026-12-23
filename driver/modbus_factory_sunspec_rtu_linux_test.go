//go:build linux

package driver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
)

func sunSpecRTUPTY(t *testing.T) (*os.File, string, func()) {
	t.Helper()
	fd, err := syscall.Open("/dev/ptmx", syscall.O_RDWR|syscall.O_NOCTTY|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	peer := os.NewFile(uintptr(fd), "sunspec-rtu-fixture")
	t.Cleanup(func() { _ = peer.Close() })
	var unlock int32
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), syscall.TIOCSPTLCK, uintptr(unsafe.Pointer(&unlock))); errno != 0 {
		t.Fatal(errno)
	}
	var number uint32
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), syscall.TIOCGPTN, uintptr(unsafe.Pointer(&number))); errno != 0 {
		t.Fatal(errno)
	}
	path := fmt.Sprintf("/dev/pts/%d", number)
	// Keep the PTY open while the factory starts, so the first peer read can
	// wait for the first request before the driver's open has completed.
	keeper, err := os.OpenFile(path, os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	closeKeeper := func() { _ = keeper.Close() }
	t.Cleanup(closeKeeper)
	return peer, path, closeKeeper
}

func TestManagedSunSpecRTULinuxPTY(t *testing.T) {
	for _, tc := range []struct {
		name    string
		model   uint16
		power   float32
		want    string
		tracker bool
		windows [][2]uint16
	}{
		{
			name: "integer with optional MPPT and raw block", model: 103, power: 123.4, want: "1234", tracker: true,
			windows: [][2]uint16{{40000, 2}, {40002, 2}, {40004, 65}, {40069, 2}, {40071, 50},
				{40121, 2}, {40123, 1}, {40124, 2}, {40126, 48}, {40174, 2}},
		},
		{
			name: "float without accessories", model: 113, power: 12.5, want: "125",
			windows: [][2]uint16{{40000, 2}, {40002, 2}, {40004, 65}, {40069, 2}, {40071, 60}, {40131, 2}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := managedStepContext(t)
			peer, path, closeKeeper := sunSpecRTUPTY(t)
			running := constructSunSpecRTU(t, sunSpecRTUTestConfig(path))
			image := sunSpecRTUImage(t, tc.model, tc.power, tc.tracker)
			served := make(chan error, 1)
			go func() { served <- serveSunSpecRTUPTY(peer, tc.windows, image, nil) }()
			session := newSunSpecRTUTestSession("1")
			if err := running.Start(ctx, session); err != nil {
				t.Fatal(err)
			}
			if err := <-served; err != nil {
				t.Fatal(err)
			}
			fact := assertSunSpecRTUPower(t, session, tc.want, -1)
			raw, receipts := readSunSpecRTUEvidence(t, session)
			if bytes.Contains(raw, []byte(path)) || len(receipts) != len(tc.windows) {
				t.Fatalf("receipt payload contains the port path or has %d exchanges, want %d", len(receipts), len(tc.windows))
			}
			for index, window := range tc.windows {
				read := receipts[index]
				start := int(window[0] - 40000)
				if read.Endpoint != "solar-east" || read.Generation != 1 || read.RequestID != uint64(index+1) ||
					read.UnitID != 7 || read.Function != modbus.FunctionReadHoldingRegisters || read.Offset != window[0] || read.Quantity != window[1] ||
					!read.Current || !read.IntegrityValid || read.TerminalOutcome != "success" ||
					!bytes.Equal(read.RequestADU, sunSpecRTURequest(window[0], window[1])) ||
					!bytes.Equal(read.ResponseADU, sunSpecRTUResponse(7, image[start:start+int(window[1])])) {
					t.Fatalf("receipt %d = %+v", index+1, read)
				}
			}
			last := receipts[len(receipts)-1]
			if string(fact.Times.ReceivedAt.UnixNanoseconds) != strconv.FormatInt(last.ReceiptWall.UnixNano(), 10) ||
				string(fact.Times.ReceiptMonotonic.Nanoseconds) != strconv.FormatInt(last.ReceivedAt.Nanoseconds(), 10) {
				t.Fatal("PV candidate receipt did not come from the terminal RTU exchange")
			}
			assertSunSpecRTUDiagnostic(t, session, "unit-7.segment-1:m1.o1.Vr", `"synthetic-next"`)
			if tc.tracker {
				assertSunSpecRTUDiagnostic(t, session, "unit-7.segment-1:m160.o4.DCW.1", `"42"`)
				assertSunSpecRTUDiagnostic(t, session, "unit-7.segment-1:m160.o4.DCW.2", `"84"`)
				assertSunSpecRTUDiagnostic(t, session, "unit-7.segment-1:m64999.o3.raw", `"undecoded"`)
			} else if session.members["unit-7.segment-1:m160.o4.DCW.1"] != nil {
				t.Fatal("absent MPPT block appeared as a diagnostic member")
			}

			// A partial refresh receives the new power before an absent
			// terminator response fences the port generation.
			nextImage := sunSpecRTUImage(t, tc.model, tc.power+10, tc.tracker)
			go func() {
				served <- serveSunSpecRTUPTY(peer, tc.windows, nextImage, func(index int, frame []byte) []byte {
					if index == len(tc.windows)-1 {
						return nil
					}
					return frame
				})
			}()
			if err := running.refresh(ctx); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("partial refresh = %v", err)
			}
			if err := <-served; err != nil {
				t.Fatal(err)
			}
			after, _ := readSunSpecRTUEvidence(t, session)
			if len(session.batches) != 1 || !bytes.Equal(raw, after) {
				t.Fatal("partial walk advanced the previous receipt")
			}
			go func() { served <- serveSunSpecRTUPTY(peer, tc.windows, nextImage, nil) }()
			if err := running.refresh(ctx); err != nil {
				t.Fatal(err)
			}
			if err := <-served; err != nil {
				t.Fatal(err)
			}
			_, receipts = readSunSpecRTUEvidence(t, session)
			coefficient, err := strconv.Atoi(tc.want)
			if err != nil {
				t.Fatal(err)
			}
			updated := assertSunSpecRTUPower(t, session, strconv.Itoa(coefficient+100), -1)
			if len(session.batches) != 2 || receipts[0].Generation != 2 || updated.CandidateID != fact.CandidateID || updated.Times == fact.Times {
				t.Fatal("bounded recovery did not start a new transport generation")
			}
			if report := running.Stop(ctx); !report.Confirmed {
				t.Fatalf("stop = %+v", report)
			}
			closeKeeper()
			if err := peer.SetReadDeadline(time.Now().Add(managedHostTestTimeout)); err != nil {
				t.Fatal(err)
			}
			var trailing [1]byte
			if n, err := peer.Read(trailing[:]); n != 0 || (!errors.Is(err, syscall.EIO) && !errors.Is(err, io.EOF)) {
				t.Fatalf("expected closed serial peer without trailing requests, got %d bytes and %v", n, err)
			}
		})
	}
}

func TestManagedSunSpecRTULinuxPTYFaults(t *testing.T) {
	for _, tc := range []struct {
		name   string
		detail string
		mutate func([]byte) []byte
	}{
		// The transport passes over the frame of another unit and waits for its own.
		{"wrong unit", context.DeadlineExceeded.Error(), func(b []byte) []byte { b[0] = 8; return sunSpecRTUCRC(b[:len(b)-2]) }},
		{"bad CRC", "crc16", func(b []byte) []byte { b[len(b)-1] ^= 0x80; return b }},
		{"short frame", "rtu_read_response_length", func(b []byte) []byte { return b[:len(b)-3] }},
		{"no response", context.DeadlineExceeded.Error(), func([]byte) []byte { return nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			peer, path, _ := sunSpecRTUPTY(t)
			running := constructSunSpecRTU(t, sunSpecRTUTestConfig(path))
			served := make(chan error, 1)
			go func() {
				served <- serveSunSpecRTUPTY(peer, [][2]uint16{{40000, 2}}, []uint16{0x5375, 0x6e53}, func(_ int, frame []byte) []byte {
					return tc.mutate(frame)
				})
			}()
			session := newSunSpecRTUTestSession("1")
			if err := running.Start(context.Background(), session); err == nil || !strings.Contains(err.Error(), tc.detail) ||
				len(session.batches) != 0 || len(session.members) != 0 {
				t.Fatalf("faulty startup = %v, batches %d, native readers %d", err, len(session.batches), len(session.members))
			}
			if err := <-served; err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestManagedSunSpecRTULinuxPTYWithdrawal(t *testing.T) {
	ctx := managedStepContext(t)
	peer, path, _ := sunSpecRTUPTY(t)
	config := sunSpecRTUTestConfig(path)
	config.Transport = json.RawMessage(strings.Replace(string(config.Transport),
		`"response_timeout":300000000`, `"response_timeout":30000000000`, 1))
	running := constructSunSpecRTU(t, config)
	session := newSunSpecRTUTestSession("1")
	started := make(chan error, 1)
	go func() { started <- running.Start(ctx, session) }()
	if err := serveSunSpecRTUPTY(peer, [][2]uint16{{40000, 2}}, []uint16{0x5375, 0x6e53}, func(int, []byte) []byte { return nil }); err != nil {
		t.Fatal(err)
	}
	running.FenceWithdrawal()
	select {
	case err := <-started:
		if !errors.Is(err, context.Canceled) || len(session.batches) != 0 {
			t.Fatalf("withdrawn startup = %v, batches %d", err, len(session.batches))
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if report := running.Stop(ctx); !report.Confirmed {
		t.Fatalf("withdrawal close = %+v", report)
	}
}

func serveSunSpecRTUPTY(peer *os.File, windows [][2]uint16, image []uint16, mutate func(int, []byte) []byte) error {
	if err := peer.SetDeadline(time.Now().Add(managedHostTestTimeout)); err != nil {
		return err
	}
	for index, window := range windows {
		var request [8]byte
		if _, err := io.ReadFull(peer, request[:]); err != nil {
			return fmt.Errorf("FC03 window %d: %w", index+1, err)
		}
		want := sunSpecRTURequest(window[0], window[1])
		if !bytes.Equal(request[:], want) {
			return fmt.Errorf("FC03 window %d = %x, want %x", index+1, request, want)
		}
		start := int(window[0] - 40000)
		response := sunSpecRTUResponse(7, image[start:start+int(window[1])])
		if mutate != nil {
			response = mutate(index, response)
		}
		if len(response) != 0 {
			if _, err := peer.Write(response); err != nil {
				return err
			}
		}
	}
	return nil
}

func assertSunSpecRTUDiagnostic(t *testing.T, session *sunSpecRTUTestSession, member, value string) {
	t.Helper()
	reader := session.members[member]
	if reader == nil {
		t.Fatalf("missing diagnostic %s", member)
	}
	data, err := reader(context.Background())
	if err != nil || !bytes.Contains(data, []byte(value)) {
		t.Fatalf("%s = %s (%v), want %s", member, data, err, value)
	}
}
