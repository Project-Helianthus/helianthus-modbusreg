package huawei

type batterySignSource struct {
	card    string
	edition string
}

// huaweiInverterBatteryUnitSigns is the compiled subset of the inverter
// catalogue sign dictionaries used by native storage-unit power facts.
// The catalogue coverage test binds the subset to the exact source records.
var huaweiInverterBatteryUnitSigns = map[batterySignSource]map[uint16]SUN2000PowerSign{
	{"L-LEGACY", "sun2000l-v100r001-05-2018-04-03"}:                  {37001: SUN2000PowerPositiveCharging},
	{"L-V200", "sun2000l-v200r001c00-11-2026-06-27"}:                 {37001: SUN2000PowerPositiveCharging, 37743: SUN2000PowerPositiveCharging},
	{"LB-C00", "sun2000lb-v300r024c00-06-2026-06-27"}:                {37001: SUN2000PowerPositiveCharging, 37743: SUN2000PowerPositiveCharging},
	{"LB-C10", "sun2000lb-v300r024c10-08-2026-06-23"}:                {37001: SUN2000PowerPositiveCharging, 37743: SUN2000PowerPositiveCharging},
	{"LC", "sun2000lc-v100r023c10-12-2026-06-29"}:                    {37001: SUN2000PowerPositiveCharging, 37743: SUN2000PowerPositiveCharging},
	{"MA-C00", "sun2000ma-v100r001c00spc178-10-2026-09-09"}:          {37001: SUN2000PowerPositiveCharging, 37743: SUN2000PowerPositiveCharging},
	{"MA-V200", "sun2000ma-v200r024c00spc111-10-2026-09-09"}:         {37001: SUN2000PowerPositiveCharging, 37743: SUN2000PowerPositiveCharging},
	{"SUN-V300", "sun2000-v300r001c00-solar-inverter-01-2025-01-09"}: {37001: SUN2000PowerPositiveCharging},
}
