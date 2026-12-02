package huawei

import "strconv"

// CatalogProfileLosses is what a catalogue profile still does not publish.
// The hand profiles keep their own holes; a catalogue profile consumes the
// status, string, power and energy words its card documents, and it does not
// list decoded words as unconsumed.
func CatalogProfileLosses(profile CatalogMonitoringProfile) []ProviderLoss {
	if profile.ID() == "" {
		return nil
	}
	loss := []ProviderLoss{{Kind: ProviderLossMeter, Detail: "meter values are not part of the inverter catalogue profile"}}
	if len(profile.battery.fields) == 0 {
		loss = append(loss, ProviderLoss{Kind: ProviderLossBattery, Detail: "no documented inverter-side battery decoder"})
	}
	return loss
}

// huaweiChildProfileLoss names what a child profile never publishes.
func huaweiChildProfileLoss(profile SUN2000MonitoringProfile) []ProviderLoss {
	if profile.catalog != nil {
		return CatalogProfileLosses(*profile.catalog)
	}
	var loss []ProviderLoss
	for _, refused := range profile.RefusedGroups() {
		loss = append(loss, ProviderLoss{Kind: ProviderLossRefusedGroup, Offset: refused.Offset, Quantity: refused.Quantity,
			Detail: profile.Family() + ": refused with exception " + strconv.Itoa(int(refused.ExceptionCode)) + "; never read"})
	}
	loss = append(loss,
		ProviderLoss{Kind: ProviderLossUnconsumedWords, Offset: huaweiSUN2000StatusGroup.offset, Quantity: huaweiSUN2000StatusGroup.quantity,
			Detail: "status group retained as native evidence; no state is published from it"},
		ProviderLoss{Kind: ProviderLossUnconsumedWords, Offset: 32032, Quantity: 8, Detail: "string words past string 8"},
		ProviderLoss{Kind: ProviderLossUnconsumedWords, Offset: 32108, Quantity: 4, Detail: "no numeric source field detected in interval"},
	)
	if profile.ID() == SUN2000M1MonitoringProfileID {
		loss = append(loss, ProviderLoss{Kind: ProviderLossUnconsumedWords, Offset: huaweiSUN2000PowerGroup.offset, Quantity: huaweiSUN2000PowerGroup.quantity,
			Detail: "power group words other than input power, active power and the observed status code"})
	} else if profile.ID() == SUN2000M3MonitoringProfileID {
		loss = append(loss, ProviderLoss{Kind: ProviderLossBattery, Detail: "no documented inverter-side battery decoder"})
	}
	return loss
}
