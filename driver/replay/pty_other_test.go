//go:build !linux

package replay

import (
	"os"
	"testing"
)

func openReplayPTY(t *testing.T) (*os.File, string) {
	t.Helper()
	t.Skip("the production RTU serial opener cannot open a pseudo-terminal outside Linux")
	return nil, ""
}
