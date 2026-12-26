package huawei

import (
	"errors"
	"math"
	"time"
)

// startupInverterReads takes the longest admitted child path, including any
// battery groups and the separate ratings of the hand profiles.
func (p *huaweiProviderCore) startupInverterReads() (int, error) {
	catalog := huaweiSUN2000LoadedCatalog()
	if catalog.err != nil {
		return 0, catalog.err
	}
	var input SUN2000CapabilityInput
	var card string
	if p.path == ProviderPathSDongle {
		input.SDongle = &SDongleObservedQualificationInput{}
		card = SDongleObservedQualificationCardID
	} else {
		input.SmartLogger = &SmartLoggerObservedQualificationInput{}
		card = SmartLoggerObservedQualificationCardID
	}
	longest := 0
	profiles := SUN2000MonitoringProfiles()
	for _, entry := range catalog.entries {
		decision := SUN2000CatalogDecision{outcome: SUN2000CatalogSelected, selected: &entry.row}
		for _, profile := range profiles {
			profile = huaweiProfileOnPath(profile, input, p.enablement.Profiles)
			if profile.identityCard != card || profile.model != entry.row.Token {
				continue
			}
			profile.battery = huaweiBatteryPlanFor(&decision)
			longest = max(longest, len(profile.Plan(1))+len(huaweiChildRatingRegisters))
		}
		if p.path == ProviderPathSmartLogger {
			if profile, ok := smartLoggerCatalogProfile(&decision); ok {
				longest = max(longest, len(profile.Plan(1)))
			}
		}
	}
	return len(huaweiChildIdentityRegisters) + longest, nil
}

func (p *huaweiProviderCore) startupReadBudget(settle, transportGap time.Duration, reads int, bracket time.Duration) (time.Duration, error) {
	if settle < 0 || transportGap < 0 {
		return 0, ErrHuaweiProviderConfig
	}
	pacing := p.pacing
	gap := max(transportGap, pacing.Gap)
	var budget time.Duration
	add := func(count int, duration time.Duration) bool {
		if count != 0 && duration > (math.MaxInt64-budget)/time.Duration(count) {
			return false
		}
		budget += time.Duration(count) * duration
		return true
	}
	overflow := errors.New("computed Huawei startup read budget overflows time.Duration")
	if !add(1, settle) || !add(1, bracket) || !add(reads-1, gap) || !add(reads*pacing.MaxAttempts, pacing.AttemptDeadline) {
		return 0, overflow
	}
	for failed := 1; failed < pacing.MaxAttempts; failed++ {
		if !add(reads, max(transportGap, pacing.spacing(failed))) {
			return 0, overflow
		}
	}
	if pacing.FirstRequestExtraAttempt && (!add(1, pacing.AttemptDeadline) || !add(1, gap)) {
		return 0, overflow
	}
	return budget, nil
}
