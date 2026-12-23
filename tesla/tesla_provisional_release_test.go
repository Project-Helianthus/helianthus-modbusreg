package tesla

import (
	"context"
	"testing"
)

func TestTeslaProvisionalReleaseFollowsTheLayout(t *testing.T) {
	removal := teslaSerialMessage(6, 25, 10, 6, 8, 0, 16, 0, 24, 0)
	installed := teslaSerialMessage(6, 25, 10, 7, 8, 16, 16, 0x84, 7, 24, 0)
	input := ProvisionalCurrentLimitRequest{Release: true}
	for _, tc := range []struct {
		version string
		encoded ProvisionalCurrentLimitRequest
		vectors []teslaSerialVector
	}{
		{"26.34.0", ProvisionalCurrentLimitRequest{}, []teslaSerialVector{
			{removal, removal}, {teslaSerialMessage(6, 27), teslaSerialMessage(6, 28, 10, 2, 8, 32, 16, 32)},
		}},
		{"26.42.0", ProvisionalCurrentLimitRequest{LimitCurrentMaxAmps: 16, LimitTimeoutSeconds: 900}, []teslaSerialVector{
			{teslaSerialMessage(6, 5), teslaSerialMessage(6, 6, 10, 2, 8, 16)},
			{installed, installed},
			{teslaSerialMessage(6, 27), teslaSerialMessage(6, 28, 10, 5, 8, 16, 16, 0x84, 7, 16, 32)},
		}},
	} {
		t.Run(tc.version, func(t *testing.T) {
			acq, line := teslaProvisionalSerialAcquisition(t, tc.version, false, tc.vectors)
			got, err := acq.SetProvisionalCurrentLimit(context.Background(), input)
			if err != nil || len(line.writes) != len(tc.vectors) || !got.Acknowledged || got.Requested != input || got.Encoded != tc.encoded || got.Comparison != CurrentLimitMatch || got.NoConfiguredCurrent {
				t.Fatalf("release: %d writes, %+v, %v", len(line.writes), got, err)
			}
		})
	}
}

// Each row varies one input of the release alone.
func TestTeslaProvisionalReleaseRefusedBeforeAnyRequest(t *testing.T) {
	for _, tc := range []struct {
		name, version string
		input         ProvisionalCurrentLimitRequest
	}{
		{"compatibility layout", "24.44.3", ProvisionalCurrentLimitRequest{Release: true}},
		{"later build of the compatibility layout", "25.10.1", ProvisionalCurrentLimitRequest{Release: true}},
		{"current", "26.34.0", ProvisionalCurrentLimitRequest{Release: true, LimitCurrentMaxAmps: 16}},
		{"lifetime", "26.34.0", ProvisionalCurrentLimitRequest{Release: true, LimitTimeoutSeconds: 900}},
		{"inhibit", "26.42.0", ProvisionalCurrentLimitRequest{Release: true, InhibitCharging: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			acq, line := teslaProvisionalSerialAcquisition(t, tc.version, false, nil)
			got, err := acq.SetProvisionalCurrentLimit(context.Background(), tc.input)
			if err == nil || !got.NoSend || got.HasEncoded || got.Outcome != Gen3ReadEvidenceRejected || got.NoConfiguredCurrent || len(line.writes) != 0 {
				t.Fatalf("release admitted: %d writes, %+v, %v", len(line.writes), got, err)
			}
		})
	}
}

// The installation query answers and gives no current a limit can carry.
func TestTeslaProvisionalReleaseWithoutAConfiguredCurrentSendsNoLimit(t *testing.T) {
	for name, reply := range map[string][]byte{
		"absent":                teslaSerialMessage(6, 6),
		"below the minimum":     teslaSerialMessage(6, 6, 10, 2, 8, 5),
		"station status answer": teslaSerialMessage(4, 1, 10, 2, 8, 9),
	} {
		t.Run(name, func(t *testing.T) {
			acq, line := teslaProvisionalSerialAcquisition(t, "26.42.0", false, []teslaSerialVector{{teslaSerialMessage(6, 5), reply}})
			got, err := acq.SetProvisionalCurrentLimit(context.Background(), ProvisionalCurrentLimitRequest{Release: true})
			if err == nil || !got.NoSend || got.HasEncoded || !got.NoConfiguredCurrent || len(line.writes) != 1 {
				t.Fatalf("release: %d writes, %+v, %v", len(line.writes), got, err)
			}
		})
	}
}

// The permission follows the order of the version numbers, not a list of them.
func TestTeslaCurrentLimitVersionRule(t *testing.T) {
	for _, version := range []string{"24.44.3", "25.10.1", "26.34.0", "26.42.0", "27.1.0", "24.44.4", "25.0.0", "26.42.1", "wc3_24_44_3", "MID 25.2.2"} {
		if refusal := CurrentLimitVersionRefusal(version); refusal != "" {
			t.Fatalf("%q: %s", version, refusal)
		}
	}
	const below = "the current limit starts at firmware 24.44.3 and this version is below it"
	for _, version := range []string{"24.44.2", "24.43.9", "23.99.9"} {
		if refusal := CurrentLimitVersionRefusal(version); refusal != below {
			t.Fatalf("%q: %q", version, refusal)
		}
	}
	for _, version := range []string{"", "latest"} {
		if refusal := CurrentLimitVersionRefusal(version); refusal != "the firmware version is not identified" {
			t.Fatalf("%q: %q", version, refusal)
		}
	}
}
