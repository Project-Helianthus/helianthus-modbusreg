package driver

import (
	"slices"
	"testing"

	"github.com/Project-Helianthus/helianthus-modbusreg/internal/sunspecfixture"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
)

func TestManagedFroniusPublishesQualifiedVertoStorageCounterZero(t *testing.T) {
	reg := sunspecfixture.Registry(t)
	inverter := sunspecfixture.InverterWords(t, reg, 103, map[string][]uint16{"W": {284}, "W_SF": {1}})
	mppt := sunspecfixture.ModelWords(t, reg, 160, 108, map[string][]uint16{"N": {5}, "DCWH_SF": {0xffff}})
	for i, label := range []string{"MPPT 1", "MPPT 2", "MPPT 3", "StCha 4", "StDisCha 5"} {
		offset := 10 + 20*i
		mppt[offset] = uint16(i + 1)
		copy(mppt[offset+1:offset+9], sunspecfixture.StringWords(label, 8))
	}
	mppt[102], mppt[103] = 1, 23
	storage := sunspecfixture.ModelWords(t, reg, 124, 24, map[string][]uint16{"ChaSt": {3}})
	session := replayManagedFroniusLayout(t, nil, [][]uint16{
		sunspecfixture.CommonWords(t, reg, "Fronius", "Verto", "1.31.0-1"),
		inverter, managedFroniusBlock(120, 26), managedFroniusBlock(121, 30),
		managedFroniusBlock(122, 44), managedFroniusBlock(123, 24), mppt, storage,
	})
	requireManagedFroniusPower(t, session, 103, 2, []uint16{284}, "2840",
		semreg.Decimal{Coefficient: "284", Exponent10: 1})

	counter := readManagedFroniusPoint(t, session, "unit-1.segment-1:m160.o7.DCWH.4")
	if counter.Model != 160 || counter.Ordinal != 7 || counter.Name != "DCWH.4" ||
		counter.Field != "mppt.module.dc_energy" || counter.Unit != "Wh" ||
		counter.Value != "0" || counter.State != "qualified" || counter.Reason != "" ||
		counter.Validity != "not_accumulated" || !slices.Equal(counter.Raw, []uint16{0, 0}) {
		t.Fatalf("managed Verto charge counter = %+v, want qualified zero with native Model 160 evidence", counter)
	}
	discharge := readManagedFroniusPoint(t, session, "unit-1.segment-1:m160.o7.DCWH.5")
	if discharge.Model != 160 || discharge.Ordinal != 7 || discharge.Name != "DCWH.5" ||
		discharge.Field != "mppt.module.dc_energy" || discharge.Unit != "Wh" ||
		discharge.Value != "6555.9" || discharge.State != "qualified" || discharge.Reason != "" ||
		discharge.Validity != "valid" || !slices.Equal(discharge.Raw, []uint16{1, 23}) {
		t.Fatalf("managed Verto discharge counter = %+v, want independent qualified Model 160 counter", discharge)
	}
	tracker := readManagedFroniusPoint(t, session, "unit-1.segment-1:m160.o7.DCWH.3")
	if tracker.Model != 160 || tracker.Ordinal != 7 || tracker.Name != "DCWH.3" ||
		tracker.Field != "mppt.module.dc_energy" || tracker.Value != "" || tracker.State != "" || tracker.Reason != "" ||
		tracker.Validity != "not_accumulated" || !slices.Equal(tracker.Raw, []uint16{0, 0}) {
		t.Fatalf("managed Verto PV tracker counter = %+v, want unqualified wire zero", tracker)
	}
	t.Log("Model 160 occurrence 7: qualified charge zero, independent qualified discharge, unqualified adjacent tracker, 2840 W AC")
}
