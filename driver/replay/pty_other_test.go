//go:build !linux

package replay

import (
	"context"
	"os"
	"testing"
)

func openReplayPTY(t *testing.T) (*os.File, string) {
	t.Helper()
	t.Skip("the production RTU serial opener cannot open a pseudo-terminal outside Linux")
	return nil, ""
}

// openReplayPTY has already skipped the test where this would be needed.
func awaitReplayPTYRaw(context.Context, *os.File) error { return nil }
