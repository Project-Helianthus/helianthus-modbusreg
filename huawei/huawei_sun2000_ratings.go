package huawei

import "slices"

// The rating registers of a SUN2000 inverter: each is a U32 in kW with a gain
// of 1000. The maximum active power is read first.
const (
	huaweiRatedPowerOffset     = 30073
	huaweiMaxActivePowerOffset = 30075
	huaweiRatingQuantity       = 2
)

var huaweiChildRatingRegisters = [...]struct {
	name   string
	offset uint16
}{{"active_limit", huaweiMaxActivePowerOffset}, {"rated_power", huaweiRatedPowerOffset}}

// readChildRatings reads the rating registers of an admitted child whose
// monitoring plan does not hold them. It runs with the child's admission, never
// in a later cycle with the guard held, and it changes nothing else about the
// child: an exception reply leaves the register without a value, a failed read
// keeps an earlier value of the same identity and ends the rating reads, and a
// register refused with exception 3 is not sent again.
func (r *huaweiCycleRun) readChildRatings(child *huaweiChildState) {
	profile := child.identity.profile
	if profile.catalog != nil {
		// A catalogue plan reads the rating registers with its other groups.
		return
	}
	for _, register := range huaweiChildRatingRegisters {
		refusal := huaweiRefusalKey(profile.ID(), register.offset, huaweiRatingQuantity)
		if child.refused[refusal] {
			continue
		}
		words, result := r.readHolding(child.unit, register.offset, huaweiRatingQuantity)
		if result.exceptionCode == huaweiSUN2000RefusalCode {
			child.refused[refusal] = true
		}
		if result.status != huaweiReadAnswered && result.status != huaweiReadException {
			return
		}
		key := profile.decoderKey(huaweiSUN2000Field{name: register.name})
		child.ratings = slices.DeleteFunc(child.ratings, func(fact SUN2000Fact) bool { return fact.Key == key })
		if result.status == huaweiReadAnswered {
			child.ratings = append(child.ratings, SUN2000Fact{
				Key: key, Unit: "kW", Availability: FactValue, Grade: GradeHypothesis, Cycle: r.cycle,
				Value: Decimal{Coefficient: int64(uint32(words[0])<<16 | uint32(words[1])), Exponent: -3},
			})
		}
	}
}

// ratingFacts returns the child's ratings as one cycle observes them. They are
// retained when the child answered no group in the cycle and the rating was not
// read in it.
func (c *huaweiChildState) ratingFacts(cycle uint64, current map[uint16]SUN2000GroupReading) []SUN2000Fact {
	answered := false
	for _, group := range current {
		answered = answered || group.Outcome == SUN2000GroupAnswered
	}
	facts := slices.Clone(c.ratings)
	for index := range facts {
		facts[index].Retained = !answered && facts[index].Cycle != cycle
	}
	return facts
}
