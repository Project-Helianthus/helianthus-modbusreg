package tesla

import (
	"context"
	"testing"
)

func TestTeslaProvisionalReleaseSendsTheInstallationMaximum(t *testing.T) {
	for _, version := range []string{"26.34.0", "26.42.0"} {
		t.Run(version, func(t *testing.T) {
			set := teslaSerialMessage(6, 25, 10, 7, 8, 16, 16, 0x84, 7, 24, 0)
			acq, line := teslaProvisionalSerialAcquisition(t, version, false, []teslaSerialVector{
				{teslaSerialMessage(6, 5), teslaSerialMessage(6, 6, 10, 2, 8, 16)},
				{set, set},
				{teslaSerialMessage(6, 27), teslaSerialMessage(6, 28, 10, 5, 8, 16, 16, 0x84, 7, 16, 32)},
			})
			input := ProvisionalCurrentLimitRequest{ProvisionalCurrentAtInstallationMaximum, 900, false}
			got, err := acq.SetProvisionalCurrentLimit(context.Background(), input)
			if err != nil || len(line.writes) != 3 || !got.Acknowledged || got.Requested != input || got.Encoded != (ProvisionalCurrentLimitRequest{16, 900, false}) {
				t.Fatalf("release: %d writes, %+v, %v", len(line.writes), got, err)
			}
		})
	}
}

// Each row varies one input of the release alone.
func TestTeslaProvisionalReleaseRefusedBeforeAnyRequest(t *testing.T) {
	for _, tc := range []struct {
		name, version string
		timeout       uint32
		inhibit       bool
	}{
		{"qualified compatibility build", "24.44.3", 900, false},
		{"unnamed build", "26.42.1", 900, false},
		{"zero timeout", "26.34.0", 0, false},
		{"another timeout", "26.34.0", 899, false},
		{"inhibit", "26.34.0", 900, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			acq, line := teslaProvisionalSerialAcquisition(t, tc.version, false, nil)
			got, err := acq.SetProvisionalCurrentLimit(context.Background(),
				ProvisionalCurrentLimitRequest{ProvisionalCurrentAtInstallationMaximum, tc.timeout, tc.inhibit})
			if err == nil || !got.NoSend || got.HasEncoded || got.Outcome != Gen3ReadEvidenceRejected || len(line.writes) != 0 {
				t.Fatalf("release admitted: %d writes, %+v, %v", len(line.writes), got, err)
			}
		})
	}
}
