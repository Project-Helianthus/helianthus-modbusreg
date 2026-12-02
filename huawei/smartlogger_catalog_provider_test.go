package huawei

import (
	"fmt"
	"strings"
	"testing"
)

func TestSmartLoggerReadsTheSelectedBatteryCapableCatalogProfile(t *testing.T) {
	const unit = 3
	const selection = "map0_series_wire_alias_selects_the_ma_v200_card"
	model := m85Case(t, selection).Input.ModelText
	sources := h06LoadSources(t)
	inventory := sources.smartLoggerInventory
	inventory.Pages = append([]h03InventoryPage(nil), inventory.Pages...)
	changed := false
	for i, page := range inventory.Pages {
		inventory.Pages[i].Objects = append([]h03Object(nil), page.Objects...)
		for j := range inventory.Pages[i].Objects {
			object := &inventory.Pages[i].Objects[j]
			if strings.Contains(object.Entry, fmt.Sprintf(";5=%d;", unit)) {
				object.Entry = strings.Replace(object.Entry, "1="+huaweiSUN2000M3Model, "1="+model, 1)
				changed = true
			}
		}
	}
	if !changed {
		t.Fatal("fixture is missing a routed child")
	}
	sources.smartLoggerInventory = inventory
	rig := newH06Rig(t, "SmartLogger", []uint8{unit})
	rig.sources = sources
	var script []h06Expected
	for _, step := range h06IdentificationSteps() {
		script = append(script, h06Script(t, sources, "SmartLogger", h06Cycle{Steps: []h06Step{step}})...)
	}
	script = append(script, h06Script(t, sources, "SmartLogger", h06Cycle{Steps: []h06Step{{
		Function: "FC03", Unit: unit, Offset: huaweiSUN2000ModelOffset,
		Quantity: huaweiSUN2000ModelQuantity, Reply: h06Reply{Kind: "source", Case: selection},
	}}})...)
	script = append(script, h06AdmissionWords(t, sources, "SmartLogger", unit, selection)...)
	profiles, err := CatalogMonitoringProfiles()
	if err != nil {
		t.Fatal(err)
	}
	var profile CatalogMonitoringProfile
	for _, candidate := range profiles {
		if candidate.Card() == "MA-V200" {
			profile = candidate
		}
	}
	if profile.ID() == "" {
		t.Fatal("catalogue profile is absent")
	}
	for _, step := range profile.Plan(unit) {
		words := make([]uint16, step.Quantity)
		if step.Offset == 37000 {
			words[0], words[3], words[4] = 2, 5120, 600
		}
		script = append(script, h06FC03(unit, step.Offset, step.Quantity, h06Answer{words: words}))
	}
	cycle := rig.refresh(t, withSyntheticPlantReads(rig.path, script)...)
	child, ok := cycle.Child(unit)
	if !ok || child.Evidence != ProviderEvidenceCurrent || child.IdentifiedGeneration != cycle.Generation || child.ProfileID != profile.ID() {
		t.Fatalf("profile %q, child state %s/%s", child.ProfileID, child.Evidence, child.Reason)
	}
	row, ok := child.Catalog.Row()
	if !ok || row.Card != profile.Card() || row.Identifier != 1006 {
		t.Fatalf("selected row %+v", row)
	}
	if !child.Reading.BatteryFactsAdmitted() {
		t.Fatal("catalogue child did not publish typed storage observations")
	}
}
