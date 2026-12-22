package huawei

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
)

// crossPathRig builds a rig over a provider constructed under the given
// disposition.
func crossPathRig(t *testing.T, path ProviderPath, unit uint8, disposition ProviderDisposition) *h06Rig {
	t.Helper()
	rig := &h06Rig{clock: newH06Clock(), recorder: &h06Recorder{}, sources: h06LoadSources(t), path: string(path)}
	rig.sources.allowed = []uint8{unit}
	rig.waits = newH06Waits(rig.clock)
	config := h06Config(rig.clock, rig.waits, rig.sources.allowed)
	var err error
	if path == ProviderPathSDongle {
		rig.provider, err = newHuaweiSDongleReadOnlyProvider(config, disposition)
	} else {
		rig.provider, err = newHuaweiSmartLoggerReadOnlyProvider(config, disposition)
	}
	if err != nil {
		t.Fatalf("construct %s provider: %v", path, err)
	}
	rig.session = newH06Session("generation-1", rig.clock, rig.recorder)
	if err := rig.provider.Start(rig.session); err != nil {
		t.Fatal(err)
	}
	return rig
}

func declaringDisposition(t *testing.T, path ProviderPath, profileID string) ProviderDisposition {
	t.Helper()
	disposition, ok := RecordedProviderDisposition(path)
	if !ok {
		t.Fatalf("no disposition for %s", path)
	}
	profile := h05Profile(t, profileID)
	disposition.ChildProfiles = []ProviderChildDisposition{{Family: profile.Family(), ProfileID: profile.ID(), Outcome: huaweiProfileAdmitted}}
	return disposition
}

// declaredPlanReplies answers every read of a hand profile bound to the catalog row
// of the decision case with zero words.
func declaredPlanReplies(t *testing.T, profileID, decisionCase string, unit uint8) []h06Expected {
	t.Helper()
	profile := h05Profile(t, profileID)
	decision := DecideHuaweiSUN2000CatalogSelection(m85Case(t, decisionCase).Input.catalogInput())
	profile.battery = huaweiBatteryPlanFor(&decision)
	var script []h06Expected
	for _, step := range profile.Plan(unit) {
		script = append(script, h06FC03(unit, step.Offset, step.Quantity, h06Answer{words: make([]uint16, step.Quantity)}))
	}
	return script
}

// The test varies the profile row of the disposition: its presence and its
// outcome. A SmartLogger disposition that admits the M1 profile reads an M1
// child, and one that does not name or admit it withholds the same child. It
// catches a selector that evaluates the M1 profile on the S-Dongle evidence
// only, one that admits it without the declaration, and one that takes a row
// whose outcome admits nothing.
func TestSmartLoggerReadsTheDeclaredProfileOfTheOtherPath(t *testing.T) {
	const unit = 3
	const decisionCase = "m1_series_identifier_selects_the_ma_c00_card"
	recorded, _ := RecordedProviderDisposition(ProviderPathSmartLogger)
	refused := declaringDisposition(t, ProviderPathSmartLogger, SUN2000M1MonitoringProfileID)
	refused.ChildProfiles[0].Outcome = "NO_ADMISSIBLE_PROFILE"
	refused.ChildProfiles = append(refused.ChildProfiles, recorded.ChildProfiles...)
	for name, tc := range map[string]struct {
		disposition ProviderDisposition
		declared    bool
	}{
		"row not admitted": {refused, false},
		"declared":         {declaringDisposition(t, ProviderPathSmartLogger, SUN2000M1MonitoringProfileID), true},
		"undeclared":       {recorded, false},
	} {
		t.Run(name, func(t *testing.T) {
			rig := crossPathRig(t, ProviderPathSmartLogger, unit, tc.disposition)
			inventory := rig.sources.smartLoggerInventory
			inventory.Pages = append([]h03InventoryPage(nil), inventory.Pages...)
			changed := false
			for i, page := range inventory.Pages {
				inventory.Pages[i].Objects = append([]h03Object(nil), page.Objects...)
				for j := range inventory.Pages[i].Objects {
					object := &inventory.Pages[i].Objects[j]
					if strings.Contains(object.Entry, fmt.Sprintf(";5=%d;", unit)) {
						object.Entry = strings.Replace(object.Entry, "1="+huaweiSUN2000M3Model, "1="+huaweiSDongleObservedChildModel, 1)
						changed = true
					}
				}
			}
			if !changed {
				t.Fatal("fixture is missing a routed child")
			}
			rig.sources.smartLoggerInventory = inventory
			var script []h06Expected
			for _, step := range h06IdentificationSteps() {
				script = append(script, h06Script(t, rig.sources, "SmartLogger", h06Cycle{Steps: []h06Step{step}})...)
			}
			script = append(script, h06Script(t, rig.sources, "SmartLogger", h06Cycle{Steps: []h06Step{{
				Function: "FC03", Unit: unit, Offset: huaweiSUN2000ModelOffset,
				Quantity: huaweiSUN2000ModelQuantity, Reply: h06Reply{Kind: "source", Case: decisionCase},
			}}})...)
			script = append(script, h06AdmissionWords(t, rig.sources, "SmartLogger", unit, decisionCase)...)
			if tc.declared {
				script = append(script, declaredPlanReplies(t, SUN2000M1MonitoringProfileID, decisionCase, unit)...)
			}
			cycle := rig.refresh(t, withSyntheticPlantReads(rig.path, script)...)
			child, ok := cycle.Child(unit)
			if !ok {
				t.Fatalf("no child: %v", h06ChildSummary(cycle))
			}
			if !tc.declared {
				if child.Reason != ProviderReasonNoProfile || child.ProfileID != "" || len(child.Reading.Facts()) != 0 {
					t.Fatalf("undeclared child: %s %q", child.Reason, child.ProfileID)
				}
				return
			}
			if child.Evidence != ProviderEvidenceCurrent || child.ProfileID != SUN2000M1MonitoringProfileID || child.Model != huaweiSDongleObservedChildModel {
				t.Fatalf("declared child: %s %s %q %q", child.Evidence, child.Reason, child.ProfileID, child.Model)
			}
			if fact, ok := child.Reading.Fact("huawei.sun2000.m1.active_power", 0); !ok || fact.Availability != FactValue {
				t.Fatalf("active power %+v %v", fact, ok)
			}
		})
	}
}

// The test varies the declared profile, the child's model block and its
// inventory entry. It catches an S-Dongle card that admits the observed model
// only although the disposition names the M3 profile, a selector that evaluates
// the M3 profile on the SmartLogger evidence only, and a declared model admitted
// against an inventory entry that still names another model.
func TestSDongleReadsTheDeclaredProfileOfTheOtherPath(t *testing.T) {
	const unit = 1
	const decisionCase = "m3_series_identifier_selects_the_mc_card"
	recorded, _ := RecordedProviderDisposition(ProviderPathSDongle)
	declared := declaringDisposition(t, ProviderPathSDongle, SUN2000M3MonitoringProfileID)
	for name, tc := range map[string]struct {
		disposition      ProviderDisposition
		rewriteInventory bool
		read             bool
	}{
		"declared":                    {declared, true, true},
		"undeclared":                  {recorded, true, false},
		"declared, other entry model": {declared, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			rig := crossPathRig(t, ProviderPathSDongle, unit, tc.disposition)
			fixture, _ := h06Load(t, "sdongle_provider_cycles.json")
			captured := h06Script(t, rig.sources, fixture.Path, fixture.Cycles[0])
			var script []h06Expected
			for _, exchange := range captured {
				if exchange.unit == unit && exchange.offset == huaweiSUN2000IdentifierOffset {
					break
				}
				if exchange.unit == unit && exchange.function == 0x03 && exchange.offset == huaweiSUN2000ModelOffset {
					exchange.answer.words = h06BlockWords(h05RoutedModelBlock(huaweiSUN2000M3Model))
				}
				if page := exchange.answer.page; page != nil && exchange.unit == unit && tc.rewriteInventory {
					routed := page.clone()
					for i := range routed.Objects {
						before := len(routed.Objects[i].Value)
						routed.Objects[i].Value = bytes.ReplaceAll(routed.Objects[i].Value,
							[]byte(huaweiSDongleObservedChildModel), []byte(huaweiSUN2000M3Model))
						routed.ResponseBytes += len(routed.Objects[i].Value) - before
					}
					exchange.answer.page = &routed
				}
				script = append(script, exchange)
			}
			if tc.read {
				script = append(script, h06AdmissionWords(t, rig.sources, fixture.Path, unit, decisionCase)...)
				script = append(script, declaredPlanReplies(t, SUN2000M3MonitoringProfileID, decisionCase, unit)...)
				script = append(script, dongleMeterReplies()...)
			} else {
				// A route that no card matches leaves no plant read.
				for len(script) > 0 && (script[len(script)-1].offset == 37498 || script[len(script)-1].offset == 37516) {
					script = script[:len(script)-1]
				}
			}
			cycle := rig.refresh(t, script...)
			child, ok := cycle.Child(unit)
			if !tc.read {
				if cycle.Outcome != ProviderCycleInsufficient || cycle.Reason != ProviderReasonGatewayMismatch || (ok && len(child.Reading.Facts()) != 0) {
					t.Fatalf("outcome %s %s %v", cycle.Outcome, cycle.Reason, h06ChildSummary(cycle))
				}
				return
			}
			if !ok || child.Evidence != ProviderEvidenceCurrent || child.ProfileID != SUN2000M3MonitoringProfileID ||
				child.Model != huaweiSUN2000M3Model || cycle.Gateway.ChildModel != huaweiSUN2000M3Model {
				t.Fatalf("declared child: %v %q %q gateway child %q", h06ChildSummary(cycle), child.ProfileID, child.Model, cycle.Gateway.ChildModel)
			}
		})
	}
}
