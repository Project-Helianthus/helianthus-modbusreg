package replay

import (
	"context"
	"fmt"
	"os"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

func openReplayPTY(t *testing.T) (*os.File, string) {
	t.Helper()
	fd, err := syscall.Open("/dev/ptmx", syscall.O_RDWR|syscall.O_NOCTTY|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	peer := os.NewFile(uintptr(fd), "replay-pty")
	t.Cleanup(func() { _ = peer.Close() })
	var locked uint32
	if _, _, err := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), syscall.TIOCSPTLCK, uintptr(unsafe.Pointer(&locked))); err != 0 {
		t.Fatal(err)
	}
	var number uint32
	if _, _, err := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), syscall.TIOCGPTN, uintptr(unsafe.Pointer(&number))); err != 0 {
		t.Fatal(err)
	}
	device := fmt.Sprintf("/dev/pts/%d", number)
	terminal, err := os.OpenFile(device, os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = terminal.Close() })
	return peer, device
}

// awaitReplayPTYRaw returns once the terminal no longer echoes or waits for
// whole lines. A probe sent before that comes back to its sender.
func awaitReplayPTYRaw(ctx context.Context, peer *os.File) error {
	// Fd would make the peer blocking and disable its read deadline.
	raw, err := peer.SyscallConn()
	if err != nil {
		return err
	}
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for {
		// On the peer side, TCGETS reports the settings of the device path.
		var settings syscall.Termios
		var failure syscall.Errno
		if err := raw.Control(func(fd uintptr) {
			_, _, failure = syscall.Syscall(syscall.SYS_IOCTL, fd, uintptr(syscall.TCGETS), uintptr(unsafe.Pointer(&settings)))
		}); err != nil {
			return err
		}
		if failure != 0 {
			return failure
		}
		if settings.Lflag&(syscall.ECHO|syscall.ICANON) == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("replay terminal was not configured: %w", ctx.Err())
		case <-tick.C:
		}
	}
}
