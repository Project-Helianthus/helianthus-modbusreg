package storage

import (
	"fmt"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-modbusreg/growatt"
)

func TestGrowattReadOnlyQualificationUsesDecodedBaseAndReceipt(t *testing.T) {
	fixture := loadFixture(t)
	for _, unit := range []byte{1, 7} {
		t.Run(fmt.Sprintf("unit_%d", unit), func(t *testing.T) {
			fixture.Configuration.Unit = unit
			base := NativeStatus{Status: fixture.status(t, 2), Receipt: fixture.receipt(0)}
			gotUnit, profile, qualified := base.ReadOnlyQualification()
			if gotUnit != unit || profile != "growatt.bms.rs485.1xsxxp.v2_02.readonly.v1" || !qualified {
				t.Fatalf("read-only qualification = (%d, %q, %t)", gotUnit, profile, qualified)
			}
			for _, test := range []struct {
				name  string
				clear func(*NativeStatus)
			}{
				{"missing_base", func(s *NativeStatus) { s.Status = growatt.BMSTypedReadOnlyStatus{} }},
				{"missing_observation_id", func(s *NativeStatus) { s.Receipt.ObservationID = "" }},
				{"missing_wall_clock", func(s *NativeStatus) { s.Receipt.Wall = time.Time{} }},
				{"invalid_monotonic_offset", func(s *NativeStatus) { s.Receipt.Mono = -1 }},
				{"missing_clock_epoch", func(s *NativeStatus) { s.Receipt.ClockEpoch = "" }},
			} {
				t.Run(test.name, func(t *testing.T) {
					invalid := base
					test.clear(&invalid)
					if _, _, qualified := invalid.ReadOnlyQualification(); qualified {
						t.Fatal("incomplete base evidence qualified")
					}
				})
			}
		})
	}
}
