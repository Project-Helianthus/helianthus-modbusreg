package sunspec

import (
	"slices"
	"strings"
)

func projectStorage(model DecodedModel) (capabilityProjection, bool) {
	// Model 124 mode is a required native read. A valid word with unnamed
	// bits is still observed, but has no complete canonical bitfield.
	if model.Key().ModelID == 124 {
		for index, point := range model.facts {
			if point.FieldID != "storage.control.mode" || point.Value.State() != ValueValid {
				continue
			}
			if _, unnamed, ok := point.Value.Bitfield(); ok && unnamed != 0 {
				model.facts = slices.Clone(model.facts)
				model.facts[index].Required = false
			}
			break
		}
	}
	return projectCapabilityPoints(model, "", "", func(point Fact) (string, string, MeterSignConvention) {
		if !strings.HasPrefix(point.FieldID, "storage.") {
			return "", "", ""
		}
		return point.FieldID, strings.TrimSpace(point.Unit), ""
	})
}

// V2 battery and storage capacity facts reuse V1 storage identifiers only
// for matching quantities; the capacity units stay native to each model.
var batteryMonitoringPoints = map[uint16]derMonitoringRows{
	713: {
		fixed: map[string]string{
			"WHRtg":   "storage.rating.energy",
			"WHAvail": "storage.status.available_energy",
			"SoC":     "storage.status.state_of_charge",
			"SoH":     "storage.status.state_of_health",
			"Sta":     "storage.status.operating_health",
		},
	},
	802: {
		fixed: map[string]string{
			"AHRtg":         "storage.rating.charge",
			"WHRtg":         "storage.rating.energy",
			"WChaRteMax":    "storage.rating.max_charge_power",
			"WDisChaRteMax": "storage.rating.max_discharge_power",
			"DisChaRte":     "battery.base.discharge_rate",
			"SoCMax":        "battery.base.state_of_charge.max",
			"SoCMin":        "battery.base.state_of_charge.min",
			"SocRsvMax":     "battery.base.state_of_charge.reserve_max",
			"SoCRsvMin":     "battery.base.state_of_charge.reserve_min",
			"SoC":           "storage.status.state_of_charge",
			"DoD":           "battery.base.depth_of_discharge",
			"SoH":           "storage.status.state_of_health",
			"NCyc":          "battery.base.cycle_count",
			"ChaSt":         "storage.status.charge_state",
			"Typ":           "battery.base.type",
			"State":         "battery.base.state",
			"StateVnd":      "battery.base.vendor_state",
			"Evt1":          "battery.base.events.1",
			"Evt2":          "battery.base.events.2",
			"EvtVnd1":       "battery.base.vendor_events.1",
			"EvtVnd2":       "battery.base.vendor_events.2",
			"V":             "battery.base.voltage",
			"VMax":          "battery.base.voltage.max",
			"VMin":          "battery.base.voltage.min",
			"CellVMax":      "battery.base.cell_voltage.max",
			"CellVMaxStr":   "battery.base.cell_voltage.max_string",
			"CellVMaxMod":   "battery.base.cell_voltage.max_module",
			"CellVMin":      "battery.base.cell_voltage.min",
			"CellVMinStr":   "battery.base.cell_voltage.min_string",
			"CellVMinMod":   "battery.base.cell_voltage.min_module",
			"CellVAvg":      "battery.base.cell_voltage.average",
			"A":             "battery.base.current",
			"AChaMax":       "battery.base.current.charge_max",
			"ADisChaMax":    "battery.base.current.discharge_max",
			"W":             "battery.base.power",
		},
	},
	803: {
		fixed: map[string]string{
			"NStr":         "battery.bank.string_count",
			"NStrCon":      "battery.bank.connected_strings",
			"ModTmpMax":    "battery.bank.module_temperature.max",
			"ModTmpMaxStr": "battery.bank.module_temperature.max_string",
			"ModTmpMaxMod": "battery.bank.module_temperature.max_module",
			"ModTmpMin":    "battery.bank.module_temperature.min",
			"ModTmpMinStr": "battery.bank.module_temperature.min_string",
			"ModTmpMinMod": "battery.bank.module_temperature.min_module",
			"ModTmpAvg":    "battery.bank.module_temperature.average",
			"StrVMax":      "battery.bank.string_voltage.max",
			"StrVMaxStr":   "battery.bank.string_voltage.max_string",
			"StrVMin":      "battery.bank.string_voltage.min",
			"StrVMinStr":   "battery.bank.string_voltage.min_string",
			"StrVAvg":      "battery.bank.string_voltage.average",
			"StrAMax":      "battery.bank.string_current.max",
			"StrAMaxStr":   "battery.bank.string_current.max_string",
			"StrAMin":      "battery.bank.string_current.min",
			"StrAMinStr":   "battery.bank.string_current.min_string",
			"StrAAvg":      "battery.bank.string_current.average",
			"NCellBal":     "battery.bank.balancing_cells",
		},
		repeated: map[string]string{
			"StrNMod":         "battery.string.module_count",
			"StrSt":           "battery.string.state",
			"StrConFail":      "battery.string.connection_failure",
			"StrSoC":          "battery.string.state_of_charge",
			"StrSoH":          "battery.string.state_of_health",
			"StrA":            "battery.string.current",
			"StrCellVMax":     "battery.string.cell_voltage.max",
			"StrCellVMaxMod":  "battery.string.cell_voltage.max_module",
			"StrCellVMin":     "battery.string.cell_voltage.min",
			"StrCellVMinMod":  "battery.string.cell_voltage.min_module",
			"StrCellVAvg":     "battery.string.cell_voltage.average",
			"StrModTmpMax":    "battery.string.module_temperature.max",
			"StrModTmpMaxMod": "battery.string.module_temperature.max_module",
			"StrModTmpMin":    "battery.string.module_temperature.min",
			"StrModTmpMinMod": "battery.string.module_temperature.min_module",
			"StrModTmpAvg":    "battery.string.module_temperature.average",
			"StrDisRsn":       "battery.string.disconnect_reason",
			"StrConSt":        "battery.string.connection_state",
			"StrEvt1":         "battery.string.events.1",
			"StrEvt2":         "battery.string.events.2",
			"StrEvtVnd1":      "battery.string.vendor_events.1",
			"StrEvtVnd2":      "battery.string.vendor_events.2",
			"StrSetEna":       "battery.string.enable_state",
			"StrSetCon":       "battery.string.connect_state",
		},
		indexID: "battery.string.index",
	},
	804: {
		fixed: map[string]string{
			"Idx":          "battery.string.index",
			"NMod":         "battery.string.module_count",
			"St":           "battery.string.state",
			"ConFail":      "battery.string.connection_failure",
			"NCellBal":     "battery.string.balancing_cells",
			"SoC":          "battery.string.state_of_charge",
			"DoD":          "battery.string.depth_of_discharge",
			"NCyc":         "battery.string.cycle_count",
			"SoH":          "battery.string.state_of_health",
			"A":            "battery.string.current",
			"V":            "battery.string.voltage",
			"CellVMax":     "battery.string.cell_voltage.max",
			"CellVMaxMod":  "battery.string.cell_voltage.max_module",
			"CellVMin":     "battery.string.cell_voltage.min",
			"CellVMinMod":  "battery.string.cell_voltage.min_module",
			"CellVAvg":     "battery.string.cell_voltage.average",
			"ModTmpMax":    "battery.string.module_temperature.max",
			"ModTmpMaxMod": "battery.string.module_temperature.max_module",
			"ModTmpMin":    "battery.string.module_temperature.min",
			"ModTmpMinMod": "battery.string.module_temperature.min_module",
			"ModTmpAvg":    "battery.string.module_temperature.average",
			"ConSt":        "battery.string.connection_state",
			"Evt1":         "battery.string.events.1",
			"Evt2":         "battery.string.events.2",
			"EvtVnd1":      "battery.string.vendor_events.1",
			"EvtVnd2":      "battery.string.vendor_events.2",
			"SetEna":       "battery.string.enable_state",
			"SetCon":       "battery.string.connect_state",
		},
		repeated: map[string]string{
			"ModNCell":          "battery.module.cell_count",
			"ModSoC":            "battery.module.state_of_charge",
			"ModSoH":            "battery.module.state_of_health",
			"ModCellVMax":       "battery.module.cell_voltage.max",
			"ModCellVMaxCell":   "battery.module.cell_voltage.max_cell",
			"ModCellVMin":       "battery.module.cell_voltage.min",
			"ModCellVMinCell":   "battery.module.cell_voltage.min_cell",
			"ModCellVAvg":       "battery.module.cell_voltage.average",
			"ModCellTmpMax":     "battery.module.cell_temperature.max",
			"ModCellTmpMaxCell": "battery.module.cell_temperature.max_cell",
			"ModCellTmpMin":     "battery.module.cell_temperature.min",
			"ModCellTmpMinCell": "battery.module.cell_temperature.min_cell",
			"ModCellTmpAvg":     "battery.module.cell_temperature.average",
		},
		indexID: "battery.module.index",
	},
	805: {
		fixed: map[string]string{
			"StrIdx":         "battery.module.string_index",
			"ModIdx":         "battery.module.index",
			"NCell":          "battery.module.cell_count",
			"SoC":            "battery.module.state_of_charge",
			"DoD":            "battery.module.depth_of_discharge",
			"SoH":            "battery.module.state_of_health",
			"NCyc":           "battery.module.cycle_count",
			"V":              "battery.module.voltage",
			"CellVMax":       "battery.module.cell_voltage.max",
			"CellVMaxCell":   "battery.module.cell_voltage.max_cell",
			"CellVMin":       "battery.module.cell_voltage.min",
			"CellVMinCell":   "battery.module.cell_voltage.min_cell",
			"CellVAvg":       "battery.module.cell_voltage.average",
			"CellTmpMax":     "battery.module.cell_temperature.max",
			"CellTmpMaxCell": "battery.module.cell_temperature.max_cell",
			"CellTmpMin":     "battery.module.cell_temperature.min",
			"CellTmpMinCell": "battery.module.cell_temperature.min_cell",
			"CellTmpAvg":     "battery.module.cell_temperature.average",
			"NCellBal":       "battery.module.balancing_cells",
			"SN":             "battery.module.identity_string",
		},
	},
}

func projectBatteryCapability(model DecodedModel) (capabilityProjection, bool) {
	return projectDERMonitoring(model, batteryMonitoringPoints[model.Key().ModelID])
}
