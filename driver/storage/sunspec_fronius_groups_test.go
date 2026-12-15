package storage

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"github.com/Project-Helianthus/helianthus-modbusreg/fronius"
	"github.com/Project-Helianthus/helianthus-modbusreg/internal/sunspecfixture"
	"github.com/Project-Helianthus/helianthus-modbusreg/sunspec"
)

func TestFroniusBatteryUnavailableReadingRetainsItsOwnReceipt(t *testing.T) {
	r := sunRegistry(t, sunspec.ModelsRevisionV1)
	s := newSession("asset:sunspec-a", "source-a", "epoch-1", 1)
	p := newPublisher(t, sunConfig(), s, nil)
	publish := func(cycle int, version string, direction, voltage, energy uint16) {
		t.Helper()
		mppt := model160([]string{"MPPT 1", "MPPT 2", "StCha 3", "StDisCha 4"}, []uint16{1, 2, energy, 90})
		mppt[60], mppt[80] = voltage, 401
		snap := chain(t, sunspec.ModelsRevisionV1, r.DecoderKeys(),
			sunspecfixture.CommonWords(t, r, "Fronius", "GEN24", version),
			sunspecfixture.InverterWords(t, r, 103, nil), mppt,
			sunspecfixture.ModelWords(t, r, 124, 24, map[string][]uint16{"ChaSt": {direction}, "InBatV": {411}}))
		if err := p.PublishSunSpec(context.Background(), SunSpecObservation{Decisions: decisions(t, snap), Receipt: receipt(cycle)}); err != nil {
			t.Fatal(err)
		}
	}
	publish(1, "1.30.9-1", 4, 400, 50)
	const prefix = "model_160.occurrence_3.group_3."
	voltage := prefix + "mppt.module.dc_voltage"
	energy := prefix + "mppt.module.dc_energy"
	requireNativeDecimal(t, memberValue(t, p, voltage+".last_known_good"), "400")
	requireNativeDecimal(t, memberValue(t, p, energy+".last_known_good"), "50")
	firstV, firstWh := memberValue(t, p, voltage+".last_known_good"), memberValue(t, p, energy+".last_known_good")
	requireBatteryReceipt(t, firstV, receipt(1))
	requireBatteryReceipt(t, firstWh, receipt(1))

	publish(2, "1.30.9-1", 3, 0, 0)
	if got := memberValue(t, p, voltage); got.Open != "inactive_direction" {
		t.Fatalf("new voltage reading = %+v, want inactive direction", got)
	}
	if got := memberValue(t, p, energy); got.Open != "inactive_direction" {
		t.Fatalf("new energy reading = %+v, want inactive direction", got)
	}
	if memberValue(t, p, voltage+".last_known_good") != firstV || memberValue(t, p, energy+".last_known_good") != firstWh {
		t.Fatal("inactive readings changed the retained values or receipts")
	}

	publish(3, "1.31.0-1", 3, 401, 0)
	requireNativeDecimal(t, memberValue(t, p, voltage+".last_known_good"), "401")
	requireNativeDecimal(t, memberValue(t, p, energy+".last_known_good"), "0")
	requireNativeDecimal(t, memberValue(t, p, energy), "0")
	qualifiedV := memberValue(t, p, voltage+".last_known_good")
	qualifiedWh := memberValue(t, p, energy+".last_known_good")
	requireBatteryReceipt(t, qualifiedV, receipt(3))
	requireBatteryReceipt(t, qualifiedWh, receipt(3))

	publish(4, "1.31.0-1", 4, 0xffff, 80)
	if got := memberValue(t, p, voltage); got.Open != "invalid_reading" || memberValue(t, p, voltage+".last_known_good") != qualifiedV {
		t.Fatalf("invalid voltage overwrote qualified voltage or its receipt: %+v", got)
	}
	nextEnergy := memberValue(t, p, energy+".last_known_good")
	requireNativeDecimal(t, nextEnergy, "80")
	requireBatteryReceipt(t, nextEnergy, receipt(4))

	publish(5, "", 3, 0, 0)
	if got := memberValue(t, p, energy); got.Open != "unknown_software" || memberValue(t, p, energy+".last_known_good") != nextEnergy {
		t.Fatalf("unknown software overwrote qualified counter or its receipt: %+v", got)
	}
	requireQuantity(t, s.k, "storage.pack.voltage", "411", 0, unitVolt)
	requireNoPackEnergy(t, s.k)
}

func requireBatteryReceipt(t *testing.T, member Native, want Receipt) {
	t.Helper()
	var metadata struct {
		fronius.SunSpecBatteryReading
		Receipt Receipt `json:"receipt"`
	}
	if err := json.Unmarshal([]byte(member.Text), &metadata); err != nil {
		t.Fatal(err)
	}
	got := metadata.Receipt
	if got.ObservationID != want.ObservationID || !got.Wall.Equal(want.Wall) || got.Mono != want.Mono ||
		got.ClockEpoch != want.ClockEpoch || !slices.Equal(got.Evidence, want.Evidence) || len(metadata.Sources) == 0 {
		t.Fatalf("native battery receipt = %+v, want %+v with source spans", metadata, want)
	}
}
