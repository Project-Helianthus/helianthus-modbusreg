// Package receipttime builds the receipt time of every Modbus device family.
package receipttime

import (
	"strconv"
	"time"

	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
)

// At is the time of a receipt taken from the local clock of the process, which
// is the clock of the host. It names clock.utc, so that a host on another clock
// epoch can tell the age of the value.
func At(t time.Time) semreg.TimePoint {
	return semreg.TimePoint{UnixNanoseconds: semreg.Int64(strconv.FormatInt(t.UTC().UnixNano(), 10)), ClockID: "clock.utc", UncertaintyNS: "0"}
}
