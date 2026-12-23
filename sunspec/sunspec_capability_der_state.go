package sunspec

import "strings"

func projectDERState(model DecodedModel) (capabilityProjection, bool) {
	return projectCapabilityPoints(model, "", "", func(point Fact) (string, string, MeterSignConvention) {
		if !strings.HasPrefix(point.FieldID, "der.") {
			return "", "", ""
		}
		unit := point.Unit
		if point.FieldID == "der.status.available_active_power" {
			unit = "W"
		}
		return point.FieldID, unit, ""
	})
}

// projectDERCapacity publishes the active power rating of model 702 under the
// identifier of the model 120 rating. Its other points stay native.
func projectDERCapacity(model DecodedModel) (capabilityProjection, bool) {
	return projectCapabilityPoints(model, "", "", func(point Fact) (string, string, MeterSignConvention) {
		if point.PointName != "WMaxRtg" {
			return "", "", ""
		}
		return "der.rating.active_power", point.Unit, ""
	})
}
