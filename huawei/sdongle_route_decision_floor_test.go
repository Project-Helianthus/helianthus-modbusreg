package huawei

import "testing"

func TestSdongleRouteDecisionFirmwareFloor(t *testing.T) {
	for _, firmware := range []string{"V200R022C10SPC312", "V200R025C00SPC121"} {
		t.Run(firmware, func(t *testing.T) {
			p := routePlan()
			p.Key.Model = "S-DongleA-05"
			p.Key.Firmware = firmware
			p.Observation.Model = p.Key.Model
			p.Observation.Firmware = p.Key.Firmware
			p.Evidence.Key = p.Key
			if d := DecideSDongleRoute(p); d.Outcome != SDonglePlanned || d.EvaluatorReason != SDongleOfflineMatched || !d.DefaultDenied() {
				t.Fatalf("%+v", d)
			}
		})
	}
	t.Run("below-floor", func(t *testing.T) {
		p := routePlan()
		p.Key.Firmware = "V200R022C09SPC999"
		p.Observation.Firmware = p.Key.Firmware
		p.Evidence.Key = p.Key
		evaluated := EvaluateHuaweiSDongleOfflineObservation(p.Observation)
		if evaluated.Matched() || evaluated.Selection().Reason() != GatewayBelowFloor {
			t.Fatalf("observation: %+v", evaluated)
		}
		if d := DecideSDongleRoute(p); d.Outcome != SDongleWithheld || d.EvaluatorReason != SDongleOfflineFirmwareMismatch || d.Reason != "offline_observation_rejected" {
			t.Fatalf("%+v", d)
		}
	})
}
