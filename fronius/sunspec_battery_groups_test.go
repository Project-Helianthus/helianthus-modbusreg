package fronius_test

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	"github.com/Project-Helianthus/helianthus-modbusreg/fronius"
	"github.com/Project-Helianthus/helianthus-modbusreg/internal/sunspecfixture"
	"github.com/Project-Helianthus/helianthus-modbusreg/sunspec"
)

func TestFroniusBatteryReportingAcrossInverterEncodings(t *testing.T) {
	for _, family := range []struct {
		name  string
		group uint16
	}{
		{"GEN24", 3},
		{"Verto", 4},
	} {
		for _, inverter := range []uint16{103, 113} {
			for _, tc := range []struct {
				name, version string
				state         uint16
				charge        bool
				want          string
			}{
				{"old charge", "1.30.99-1", 4, true, "inactive_direction"},
				{"old discharge", "1.30", 3, false, "inactive_direction"},
				{"continuous charge", "1.31", 4, true, ""},
				{"continuous discharge", "1.31.0-1", 3, false, ""},
				{"old idle", "1.30", 6, true, "unknown_direction"},
				{"continuous idle", "1.31", 6, true, "unknown_direction"},
				{"unknown direction", "1.31", 42, true, "unknown_direction"},
				{"unimplemented direction", "1.31", 0xffff, true, "unknown_direction"},
				{"missing software", "", 4, true, "unknown_software"},
				{"malformed software", "1.31-preview", 4, true, "unknown_software"},
			} {
				t.Run(fmt.Sprintf("%s/%d/%s", family.name, inverter, tc.name), func(t *testing.T) {
					r := sunspecfixture.Registry(t)
					mppt := batteryModel(t, r, family.group)
					inactive := family.group
					if tc.charge {
						inactive++
					}
					base := 10 + 20*int(inactive-1)
					mppt[base+10], mppt[base+12], mppt[base+13] = 0, 0, 0
					snapshot := layoutSnapshot(t, r,
						sunspecfixture.CommonWords(t, r, "Fronius", family.name, tc.version),
						sunspecfixture.InverterWords(t, r, inverter, nil),
						[]uint16{65000, 1, 0x1234}, mppt, batteryState(t, r, tc.state))
					decisions, err := fronius.EvaluateSunSpecCapabilities(snapshot)
					if err != nil {
						t.Fatal(err)
					}
					got := fronius.SunSpecBatteryReadings(decisions)
					if len(got) != 4 {
						t.Fatalf("battery readings = %d, want four", len(got))
					}
					for _, reading := range got {
						role := "charging"
						if reading.Group == family.group+1 {
							role = "discharging"
						}
						if reading.Occurrence != 4 || reading.Role != role || len(reading.Sources) == 0 {
							t.Fatalf("missing source provenance: %+v", reading)
						}
						if reading.Group != inactive {
							continue
						}
						wantScale, wantUnit := int16(-1), "V"
						wantRaw, wantValidity := []uint16{0}, sunspec.ValueValid
						if reading.Point == "DCWH" {
							wantScale, wantUnit = 1, "Wh"
							wantRaw, wantValidity = []uint16{0, 0}, sunspec.ValueNotAccumulated
							if reading.Native != nil {
								t.Fatalf("DCWH wire decoding changed: %+v", reading)
							}
						}
						if reading.Scale == nil || *reading.Scale != wantScale || reading.Unit != wantUnit ||
							reading.Reason != tc.want || reading.Validity != wantValidity || !slices.Equal(reading.Raw, wantRaw) {
							t.Fatalf("battery reading = %+v, want reason %q, raw %v and scale %d %s", reading, tc.want, wantRaw, wantScale, wantUnit)
						}
						if tc.want == "" {
							if reading.Value == nil || *reading.Value != (sunspec.Decimal{Exponent: wantScale}) {
								t.Fatalf("continuous zero is unavailable: %+v", reading)
							}
						} else if reading.Value != nil {
							t.Fatalf("unexpected battery value: %+v", reading)
						}
					}
				})
			}
		}
	}
}

func TestFroniusBatteryNeedsUnambiguousReportedIdentityAndValidOperands(t *testing.T) {
	for _, tc := range []struct {
		name, maker, model string
		edit               func(mppt []uint16)
		duplicate          uint16
		wantVoltage        string
		wantEnergy         string
	}{
		{name: "other maker", maker: "Other Maker", model: "GEN24"},
		{name: "different family", maker: "Fronius", model: "Tauro", wantVoltage: "unknown_group", wantEnergy: "unknown_group"},
		{name: "other geometry", maker: "Fronius", model: "Verto", wantVoltage: "unknown_group", wantEnergy: "unknown_group"},
		{name: "reported identifier", maker: "Fronius", model: "GEN24", edit: func(m []uint16) {
			m[50] = 6
			copy(m[51:59], sunspecfixture.StringWords("StCha 6", 8))
		}, wantVoltage: "unknown_group", wantEnergy: "unknown_group"},
		{name: "reported label", maker: "Fronius", model: "GEN24", edit: func(m []uint16) { copy(m[51:59], sunspecfixture.StringWords("StDisCha 3", 8)) }, wantVoltage: "unknown_group", wantEnergy: "unknown_group"},
		{name: "missing group identity", maker: "Fronius", model: "GEN24", edit: func(m []uint16) { clear(m[50:59]) }, wantVoltage: "unknown_group", wantEnergy: "unknown_group"},
		{name: "duplicate identifier", maker: "Fronius", model: "GEN24", edit: func(m []uint16) { m[10] = 3 }, wantVoltage: "unknown_group", wantEnergy: "unknown_group"},
		{name: "duplicate observation", maker: "Fronius", model: "GEN24", duplicate: 160, wantVoltage: "unknown_group", wantEnergy: "unknown_group"},
		{name: "duplicate charge state source", maker: "Fronius", model: "GEN24", duplicate: 124, wantVoltage: "unknown_group", wantEnergy: "unknown_group"},
		{name: "duplicate inverter", maker: "Fronius", model: "GEN24", duplicate: 113},
		{name: "invalid voltage", maker: "Fronius", model: "GEN24", edit: func(m []uint16) { m[60] = 0xffff }, wantVoltage: "invalid_reading"},
		{name: "invalid voltage scale", maker: "Fronius", model: "GEN24", edit: func(m []uint16) { m[3] = 11 }, wantVoltage: "invalid_reading"},
		{name: "unimplemented energy scale on raw zero", maker: "Fronius", model: "GEN24", edit: func(m []uint16) { m[5], m[62], m[63] = 0x8000, 0, 0 }, wantEnergy: "invalid_reading"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := sunspecfixture.Registry(t)
			mppt := batteryModel(t, r, 3)
			if tc.edit != nil {
				tc.edit(mppt)
			}
			inverter, storage := sunspecfixture.InverterWords(t, r, 113, nil), batteryState(t, r, 4)
			blocks := [][]uint16{sunspecfixture.CommonWords(t, r, tc.maker, tc.model, "1.31.1-1"), inverter, mppt, storage}
			for _, block := range blocks[1:] {
				if block[0] == tc.duplicate {
					blocks = append(blocks, block)
				}
			}
			decisions, err := fronius.EvaluateSunSpecCapabilities(layoutSnapshot(t, r, blocks...))
			if err != nil {
				t.Fatal(err)
			}
			got := fronius.SunSpecBatteryReadings(decisions)
			if tc.name == "other maker" || tc.name == "duplicate inverter" {
				if len(got) != 0 {
					t.Fatalf("unexpected Fronius overlay: %+v", got)
				}
				return
			}
			for _, field := range []struct{ name, reason string }{{"DCV", tc.wantVoltage}, {"DCWH", tc.wantEnergy}} {
				idx := slices.IndexFunc(got, func(r fronius.SunSpecBatteryReading) bool {
					return r.Occurrence == 3 && r.Group == 3 && r.Point == field.name
				})
				if idx < 0 || got[idx].Reason != field.reason || (got[idx].Value != nil) != (field.reason == "") {
					t.Fatalf("group 3 %s: want reason %q in %+v", field.name, field.reason, got)
				}
			}
		})
	}
}

func TestFroniusBatteryDoesNotUseChargeStateFromAnotherObservation(t *testing.T) {
	r := sunspecfixture.Registry(t)
	makeDecisions := func(state uint16) []sunspec.CapabilityDecision {
		t.Helper()
		snapshot := layoutSnapshot(t, r, sunspecfixture.CommonWords(t, r, "Fronius", "GEN24", "1.30"),
			sunspecfixture.InverterWords(t, r, 103, nil), batteryModel(t, r, 3), batteryState(t, r, state))
		d, err := sunspec.EvaluateCapabilities(snapshot)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	current, earlier := makeDecisions(6), makeDecisions(4)
	for i, d := range earlier {
		if d.ProfileID() == sunspec.StorageMonitoringCapabilityID {
			current[i] = d
		}
	}
	got := fronius.SunSpecBatteryReadings(current)
	if len(got) != 4 {
		t.Fatalf("readings = %d, want four raw points", len(got))
	}
	for _, reading := range got {
		if reading.Direction != "" || reading.Value != nil || reading.Reason != "unknown_direction" {
			t.Fatalf("accepted charge state from another acquisition: %+v", reading)
		}
	}
}

func TestFroniusQualificationSerializesBatteryInterpretationBesideRawReplay(t *testing.T) {
	r := sunspecfixture.Registry(t)
	mppt := batteryModel(t, r, 3)
	mppt[62], mppt[63] = 0, 0
	snapshot := layoutSnapshot(t, r, sunspecfixture.CommonWords(t, r, "Fronius", "GEN24", "1.31.0-1"),
		sunspecfixture.InverterWords(t, r, 113, nil), mppt, batteryState(t, r, 3))
	observation, err := fronius.NewSunSpecQualificationObservation(r, snapshot)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(observation)
	if err != nil {
		t.Fatal(err)
	}
	var record struct {
		RawWords        []uint16                        `json:"raw_words"`
		BatteryReadings []fronius.SunSpecBatteryReading `json:"battery_readings"`
	}
	if err := json.Unmarshal(encoded, &record); err != nil {
		t.Fatal(err)
	}
	replay, err := observation.Replay()
	if err != nil || !slices.Equal(replay.RawWords(), snapshot.RawWords()) || !slices.Equal(record.RawWords, snapshot.RawWords()) {
		t.Fatalf("raw qualification replay differs: %v", err)
	}
	i := slices.IndexFunc(record.BatteryReadings, func(r fronius.SunSpecBatteryReading) bool {
		return r.Occurrence == 3 && r.Group == 3 && r.Point == "DCWH"
	})
	if i < 0 {
		t.Fatal("qualification has no charge counter reading")
	}
	got := record.BatteryReadings[i]
	if got.Value == nil || *got.Value != (sunspec.Decimal{Exponent: 1}) || got.Validity != sunspec.ValueNotAccumulated || !slices.Equal(got.Raw, []uint16{0, 0}) {
		t.Fatalf("qualification lost either interpretation or raw evidence: %+v", got)
	}
}

func batteryModel(t *testing.T, r sunspec.DecoderRegistry, charge uint16) []uint16 {
	t.Helper()
	n := charge + 1
	mppt := sunspecfixture.ModelWords(t, r, 160, 8+20*n, map[string][]uint16{"N": {n}, "DCV_SF": {0xffff}, "DCWH_SF": {1}})
	for i := uint16(1); i <= n; i++ {
		base := 10 + 20*int(i-1)
		label := fmt.Sprintf("MPPT %d", i)
		if i == charge {
			label = fmt.Sprintf("StCha %d", i)
		} else if i == n {
			label = fmt.Sprintf("StDisCha %d", i)
		}
		mppt[base], mppt[base+10], mppt[base+13] = i, 4000, 150+i
		copy(mppt[base+1:], sunspecfixture.StringWords(label, 8))
	}
	return mppt
}

func batteryState(t *testing.T, r sunspec.DecoderRegistry, state uint16) []uint16 {
	t.Helper()
	return sunspecfixture.ModelWords(t, r, 124, 24, map[string][]uint16{"ChaSt": {state}})
}
