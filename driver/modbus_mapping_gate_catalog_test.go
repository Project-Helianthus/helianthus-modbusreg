package driver

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Project-Helianthus/helianthus-modbusreg/huawei"
	"github.com/Project-Helianthus/helianthus-modbusreg/tesla"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/catalog"
)

const acceptedMappingGateStatus = "accepted_source_specific_mapping_gate"

var (
	errMappingGateStatus         = errors.New("mapping gate is not accepted")
	errMappingGateFamilyMissing  = errors.New("applicable family is not declared")
	errMappingGatePackMissing    = errors.New("applicable family does not declare the gate pack")
	errMappingGatePackVersionBad = errors.New("applicable family declares another version of the gate pack")
)

type mappingGate struct {
	stem   string
	Status string `json:"status"`
	Pack   struct {
		ID      string `json:"id"`
		Version string `json:"version"`
	} `json:"pack"`
	document map[string]any
	prose    string
}

func (g mappingGate) packRef() string { return g.Pack.ID + "@" + g.Pack.Version }

func loadMappingGate(t *testing.T, stem string) mappingGate {
	t.Helper()
	dir := filepath.Join("..", "driverdata", "families", "mapping-gates")
	raw, err := os.ReadFile(filepath.Join(dir, stem+".json"))
	if err != nil {
		t.Fatal(err)
	}
	gate := mappingGate{stem: stem}
	if err := json.Unmarshal(raw, &gate); err != nil {
		t.Fatalf("%s: %v", stem, err)
	}
	if err := json.Unmarshal(raw, &gate.document); err != nil {
		t.Fatalf("%s: %v", stem, err)
	}
	companion, err := os.ReadFile(filepath.Join(dir, stem+".md"))
	if err != nil {
		t.Fatal(err)
	}
	gate.prose = strings.Join(strings.Fields(string(companion)), " ")
	return gate
}

// checkMappingGatePacks applies the inclusion rule of the family catalog: the
// declared row of every applicable family names the exact pack reference of an
// accepted mapping gate. A family that carries further packs is allowed.
func checkMappingGatePacks(gate mappingGate, declared []catalog.Family, applicable []string) error {
	if gate.Status != acceptedMappingGateStatus {
		return fmt.Errorf("%s: status %q: %w", gate.stem, gate.Status, errMappingGateStatus)
	}
	want := gate.packRef()
	for _, id := range applicable {
		index := slices.IndexFunc(declared, func(f catalog.Family) bool { return f.FamilyID == id })
		if index < 0 {
			return fmt.Errorf("%s: family %s: %w", gate.stem, id, errMappingGateFamilyMissing)
		}
		packs := declared[index].Packs()
		if slices.Contains(packs, want) {
			continue
		}
		if sameID := slices.IndexFunc(packs, func(p string) bool { return strings.HasPrefix(p, gate.Pack.ID+"@") }); sameID >= 0 {
			return fmt.Errorf("%s: family %s declares %s, the gate requires %s: %w", gate.stem, id, packs[sameID], want, errMappingGatePackVersionBad)
		}
		return fmt.Errorf("%s: family %s declares %v, the gate requires %s: %w", gate.stem, id, packs, want, errMappingGatePackMissing)
	}
	return nil
}

func jsonAt(root any, path ...string) (any, bool) {
	for _, key := range path {
		object, ok := root.(map[string]any)
		if !ok {
			return nil, false
		}
		if root, ok = object[key]; !ok {
			return nil, false
		}
	}
	return root, true
}

func jsonString(root any, path ...string) string {
	value, _ := jsonAt(root, path...)
	text, _ := value.(string)
	return text
}

func jsonObjectsWhere(root any, key, want string, path ...string) []map[string]any {
	list, _ := jsonAt(root, path...)
	items, _ := list.([]any)
	var found []map[string]any
	for _, item := range items {
		if object, ok := item.(map[string]any); ok && object[key] == want {
			found = append(found, object)
		}
	}
	return found
}

var publicGatewayCards = map[string]string{
	huawei.SmartLoggerCanonicalClass: huawei.SmartLoggerObservedQualificationCardID,
	huawei.SDongleCanonicalClass:     huawei.SDongleObservedQualificationCardID,
	huawei.EMMACanonicalClass:        huawei.EMMAObservedQualificationCardID,
}

func gatewayCardSegment(class string) (string, error) {
	card, ok := publicGatewayCards[class]
	if !ok {
		return "", fmt.Errorf("no public observed card for gateway class %q", class)
	}
	parts := strings.Split(card, ".")
	if len(parts) < 4 || parts[0] != "huawei" || parts[1] != "qualification" {
		return "", fmt.Errorf("card %q is not a Huawei qualification card", card)
	}
	return parts[2], nil
}

func familyDeclaresGatewayCard(family catalog.Family, segment string) error {
	prefix := "card huawei.qualification." + segment + "."
	for _, item := range family.Evidence {
		if item.Kind == "native_qualification_card" && strings.Contains(item.Statement, prefix) {
			return nil
		}
	}
	return fmt.Errorf("family %s carries no native_qualification_card evidence naming %q", family.FamilyID, prefix)
}

// mappingGatePairing states why one declared family is an applicable family of
// one accepted gate. The operands are read from the gate document, from the
// public Huawei or Tesla package and from the family's own declared evidence.
type mappingGatePairing struct {
	stem     string
	family   string
	operands string
	evidence func(gate mappingGate, family catalog.Family) error
}

func pvPairing(family, profileID, class string) mappingGatePairing {
	return mappingGatePairing{
		stem:   "huawei-sun2000-pv-v1",
		family: family,
		operands: "gate native_contract.profiles[profile_id=" + profileID + "] names gateway_path " + class +
			"; huawei.SUN2000MonitoringProfiles() gives the same profile id, gateway class and identity card; the family's native_qualification_card names that card's gateway",
		evidence: func(gate mappingGate, declared catalog.Family) error {
			documented := jsonObjectsWhere(gate.document, "profile_id", profileID, "native_contract", "profiles")
			if len(documented) != 1 || documented[0]["gateway_path"] != class {
				return fmt.Errorf("gate does not name gateway_path %q for profile %s", class, profileID)
			}
			for _, profile := range huawei.SUN2000MonitoringProfiles() {
				if profile.ID() != profileID {
					continue
				}
				if profile.GatewayClass() != class || documented[0]["family"] != profile.Family() {
					return fmt.Errorf("public profile %s serves %q behind %q", profileID, profile.Family(), profile.GatewayClass())
				}
				parts := strings.Split(profile.IdentityCard(), ".")
				if len(parts) < 4 {
					return fmt.Errorf("identity card %q", profile.IdentityCard())
				}
				return familyDeclaresGatewayCard(declared, parts[2])
			}
			return fmt.Errorf("public profile %s is not exported", profileID)
		},
	}
}

func meterPairing(family, gatewayPath, class string) mappingGatePairing {
	return mappingGatePairing{
		stem:   "huawei-gateway-meter-infrastructure-v1",
		family: family,
		operands: "gate field_rules name gateway_path " + gatewayPath + "; the public observed card of gateway class " + class +
			" carries the same gateway segment; the family's native_qualification_card names it",
		evidence: func(gate mappingGate, declared catalog.Family) error {
			if len(jsonObjectsWhere(gate.document, "gateway_path", gatewayPath, "field_rules")) == 0 {
				return fmt.Errorf("gate names no field rule with gateway_path %q", gatewayPath)
			}
			segment, err := gatewayCardSegment(class)
			if err != nil {
				return err
			}
			if segment != gatewayPath {
				return fmt.Errorf("gateway_path %q is not the gateway segment %q of class %q", gatewayPath, segment, class)
			}
			return familyDeclaresGatewayCard(declared, segment)
		},
	}
}

func batteryPairing(family, class, nativeID string, unit float64, phrase string) mappingGatePairing {
	return mappingGatePairing{
		stem:   "huawei-luna2000-storage-v1",
		family: family,
		operands: "gate field_rules[native_id=" + nativeID + "] read at unit " + fmt.Sprint(unit) + " and the gate page states \"" + phrase +
			"\"; the family's native_qualification_card names the card of gateway class " + class,
		evidence: func(gate mappingGate, declared catalog.Family) error {
			if profile := jsonString(gate.document, "admission", "profile_source", "profile"); profile != "huawei.luna2000" {
				return fmt.Errorf("gate profile_source is %q", profile)
			}
			rules := jsonObjectsWhere(gate.document, "native_id", nativeID, "field_rules")
			if len(rules) != 1 {
				return fmt.Errorf("gate holds %d field rules for %s", len(rules), nativeID)
			}
			if got, _ := jsonAt(rules[0], "read", "unit"); got != unit {
				return fmt.Errorf("field rule %s reads unit %v, want %v", nativeID, got, unit)
			}
			if !strings.Contains(gate.prose, phrase) {
				return fmt.Errorf("gate page does not state %q", phrase)
			}
			segment, err := gatewayCardSegment(class)
			if err != nil {
				return err
			}
			return familyDeclaresGatewayCard(declared, segment)
		},
	}
}

func growattPairing() mappingGatePairing {
	return mappingGatePairing{
		stem:   "growatt-bms-rs485-v202-storage-v1",
		family: "growatt-bms-rs485-v202",
		operands: "gate native_contract.revision tuple; the family's native_evidence states the same revision tuple; " +
			"the family's semantic_contract evidence locates the gate page",
		evidence: func(gate mappingGate, declared catalog.Family) error {
			var members []string
			for _, key := range []string{"family", "file_revision", "header_version", "cumulative_revision"} {
				member := jsonString(gate.document, "native_contract", "revision", key)
				if member == "" {
					return fmt.Errorf("gate revision lacks %s", key)
				}
				members = append(members, member)
			}
			return familyEvidenceNames(declared, gate.stem, "revision tuple "+strings.Join(members, " / "))
		},
	}
}

func evsePairing() mappingGatePairing {
	return mappingGatePairing{
		stem:   "tesla-gen3-wc3-24443-evse-current-limit-v1",
		family: "tesla-gen3-evse",
		operands: "gate native_contract.profile equals tesla.Gen3CurrentLimitOperationVersion24443; the family name states that profile; " +
			"the family's semantic_contract evidence locates the gate page",
		evidence: func(gate mappingGate, declared catalog.Family) error {
			profile := jsonString(gate.document, "native_contract", "profile")
			if profile == "" || profile != tesla.Gen3CurrentLimitOperationVersion24443 {
				return fmt.Errorf("gate profile %q is not the public profile %q", profile, tesla.Gen3CurrentLimitOperationVersion24443)
			}
			if !strings.Contains(declared.Name, "("+profile+" current limit)") {
				return fmt.Errorf("family name %q does not state profile %q", declared.Name, profile)
			}
			return familyEvidenceNames(declared, gate.stem, "")
		},
	}
}

func familyEvidenceNames(family catalog.Family, stem, nativeStatement string) error {
	page := "api/v1/mappings/" + stem + ".md"
	if !slices.ContainsFunc(family.Evidence, func(e catalog.Evidence) bool {
		return e.Kind == "semantic_contract" && e.Locator == page
	}) {
		return fmt.Errorf("family %s carries no semantic_contract evidence located at %s", family.FamilyID, page)
	}
	if nativeStatement != "" && !slices.ContainsFunc(family.Evidence, func(e catalog.Evidence) bool {
		return e.Kind == "native_evidence" && strings.Contains(e.Statement, nativeStatement)
	}) {
		return fmt.Errorf("family %s carries no native_evidence stating %q", family.FamilyID, nativeStatement)
	}
	return nil
}

func acceptedMappingGatePairings() []mappingGatePairing {
	return []mappingGatePairing{
		pvPairing("huawei-smartlogger", huawei.SUN2000M3MonitoringProfileID, huawei.SmartLoggerCanonicalClass),
		pvPairing("huawei-sdongle", huawei.SUN2000M1MonitoringProfileID, huawei.SDongleCanonicalClass),
		batteryPairing("huawei-emma", huawei.EMMACanonicalClass, "site_battery_soc", 0,
			"the site groups answer at unit 0 of the EMMA"),
		batteryPairing("huawei-sdongle", huawei.SDongleCanonicalClass, "plant_battery_power", 100,
			"the plant group at unit 100 of the S-Dongle"),
		meterPairing("huawei-smartlogger", "smartlogger", huawei.SmartLoggerCanonicalClass),
		meterPairing("huawei-emma", "emma", huawei.EMMACanonicalClass),
		meterPairing("huawei-sdongle", "sdongle", huawei.SDongleCanonicalClass),
		growattPairing(),
		evsePairing(),
	}
}

func registeredModbusFamilies(t *testing.T) []catalog.Family {
	t.Helper()
	descriptor := new(Factory).Descriptor()
	if err := descriptor.Validate(); err != nil {
		t.Fatal(err)
	}
	return descriptor.Families
}

func cloneFamilies(declared []catalog.Family) []catalog.Family {
	copied := make([]catalog.Family, len(declared))
	for i, family := range declared {
		family.FurtherSemanticPacks = slices.Clone(family.FurtherSemanticPacks)
		family.Evidence = slices.Clone(family.Evidence)
		copied[i] = family
	}
	return copied
}

func withFamilyPacks(family catalog.Family, packs []string) catalog.Family {
	family.SemanticPack, family.FurtherSemanticPacks = "", nil
	if len(packs) > 0 {
		family.SemanticPack = packs[0]
	}
	if len(packs) > 1 {
		family.FurtherSemanticPacks = slices.Clone(packs[1:])
	}
	return family
}

func applicableFamilies(pairings []mappingGatePairing, stem string) []string {
	var ids []string
	for _, pairing := range pairings {
		if pairing.stem == stem {
			ids = append(ids, pairing.family)
		}
	}
	return ids
}

func TestRegisteredFamiliesDeclareThePackOfEachAcceptedMappingGate(t *testing.T) {
	declared := registeredModbusFamilies(t)
	pairings := acceptedMappingGatePairings()

	documents, err := filepath.Glob(filepath.Join("..", "driverdata", "families", "mapping-gates", "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	var onDisk, covered []string
	for _, path := range documents {
		onDisk = append(onDisk, strings.TrimSuffix(filepath.Base(path), ".json"))
	}
	for _, pairing := range pairings {
		if !slices.Contains(covered, pairing.stem) {
			covered = append(covered, pairing.stem)
		}
	}
	slices.Sort(onDisk)
	slices.Sort(covered)
	if !slices.Equal(onDisk, covered) || len(onDisk) != 5 {
		t.Fatalf("mapping documents %v, paired documents %v", onDisk, covered)
	}

	for _, pairing := range pairings {
		t.Run(pairing.stem+"/"+pairing.family, func(t *testing.T) {
			gate := loadMappingGate(t, pairing.stem)
			index := slices.IndexFunc(declared, func(f catalog.Family) bool { return f.FamilyID == pairing.family })
			if index < 0 {
				t.Fatalf("family %s is not declared by the registered factory", pairing.family)
			}
			t.Logf("evidence: %s", pairing.operands)
			if err := pairing.evidence(gate, declared[index]); err != nil {
				t.Fatalf("pairing evidence: %v", err)
			}
		})
	}

	for _, stem := range covered {
		gate := loadMappingGate(t, stem)
		if err := checkMappingGatePacks(gate, declared, applicableFamilies(pairings, stem)); err != nil {
			t.Error(err)
		}
	}
}

// Each mutation varies one field of the (gate status, gate pack id, gate pack
// version, applicable family, family pack list) key on a local copy, and the
// check must refuse it with the error of that field.
func TestMappingGatePackCheckDetectsEachMutation(t *testing.T) {
	declared := registeredModbusFamilies(t)
	pairings := acceptedMappingGatePairings()
	for _, stem := range []string{
		"growatt-bms-rs485-v202-storage-v1", "huawei-gateway-meter-infrastructure-v1", "huawei-luna2000-storage-v1",
		"huawei-sun2000-pv-v1", "tesla-gen3-wc3-24443-evse-current-limit-v1",
	} {
		gate := loadMappingGate(t, stem)
		applicable := applicableFamilies(pairings, stem)
		if err := checkMappingGatePacks(gate, declared, applicable); err != nil {
			t.Fatalf("unmutated copy: %v", err)
		}
		for _, id := range applicable {
			index := slices.IndexFunc(declared, func(f catalog.Family) bool { return f.FamilyID == id })
			ref := gate.packRef()
			base := declared[index].Packs()
			withoutRef := slices.DeleteFunc(slices.Clone(base), func(p string) bool { return p == ref })

			cases := []struct {
				name   string
				gate   mappingGate
				mutate func([]catalog.Family) []catalog.Family
				want   error
			}{
				{"family absent", gate, func(f []catalog.Family) []catalog.Family {
					return slices.DeleteFunc(f, func(x catalog.Family) bool { return x.FamilyID == id })
				}, errMappingGateFamilyMissing},
				{"required pack absent", gate, func(f []catalog.Family) []catalog.Family {
					f[index] = withFamilyPacks(f[index], withoutRef)
					return f
				}, errMappingGatePackMissing},
				{"family declares no pack", gate, func(f []catalog.Family) []catalog.Family {
					f[index] = withFamilyPacks(f[index], nil)
					return f
				}, errMappingGatePackMissing},
				{"family pack version wrong", gate, func(f []catalog.Family) []catalog.Family {
					wrong := gate.Pack.ID + "@0.0.1"
					f[index] = withFamilyPacks(f[index], append([]string{wrong}, withoutRef...))
					return f
				}, errMappingGatePackVersionBad},
				{"gate pack version moved", func() mappingGate { g := gate; g.Pack.Version = "9.9.9"; return g }(), nil, errMappingGatePackVersionBad},
				{"gate pack id moved", func() mappingGate { g := gate; g.Pack.ID = "helianthus.pack.other"; return g }(), nil, errMappingGatePackMissing},
				{"gate not accepted", func() mappingGate { g := gate; g.Status = "candidate_mapping"; return g }(), nil, errMappingGateStatus},
			}
			for _, tc := range cases {
				t.Run(stem+"/"+id+"/"+tc.name, func(t *testing.T) {
					local := cloneFamilies(declared)
					if tc.mutate != nil {
						local = tc.mutate(local)
					}
					err := checkMappingGatePacks(tc.gate, local, applicable)
					if !errors.Is(err, tc.want) {
						t.Fatalf("error = %v, want %v", err, tc.want)
					}
				})
			}

			t.Run(stem+"/"+id+"/extra valid pack allowed", func(t *testing.T) {
				local := cloneFamilies(declared)
				extended := append(slices.Clone(base), "helianthus.pack.zz-extra@1.0.0")
				slices.Sort(extended)
				local[index] = withFamilyPacks(local[index], extended)
				if err := checkMappingGatePacks(gate, local, applicable); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}

// The listed associations are not stated by any accepted gate. A name shared
// with a paired family, a shared pack or a negative example is no evidence, so
// each is asserted absent here and none is paired above.
func TestMappingGatesStateNoEvidenceForTheUnpairedFamilies(t *testing.T) {
	pv := loadMappingGate(t, "huawei-sun2000-pv-v1")
	if admitted := jsonObjectsWhere(pv.document, "gateway_path", huawei.EMMACanonicalClass, "native_contract", "profiles"); len(admitted) != 0 {
		t.Errorf("the PV gate admits a profile behind the EMMA; pair huawei-emma with it: %v", admitted)
	}
	unmapped := jsonObjectsWhere(pv.document, "gateway_path", huawei.EMMACanonicalClass, "native_contract", "unmapped_families")
	if len(unmapped) != 1 || unmapped[0]["outcome"] != "NO_ADMISSIBLE_PROFILE" {
		t.Errorf("the PV gate no longer records the EMMA series as inadmissible: %v", unmapped)
	}

	battery := loadMappingGate(t, "huawei-luna2000-storage-v1")
	if strings.Contains(strings.ToLower(battery.prose), "smartlogger") {
		t.Error("the battery gate page names the SmartLogger; pair huawei-smartlogger with it")
	}

	for _, stem := range []string{
		"growatt-bms-rs485-v202-storage-v1", "huawei-gateway-meter-infrastructure-v1", "huawei-luna2000-storage-v1",
		"huawei-sun2000-pv-v1", "tesla-gen3-wc3-24443-evse-current-limit-v1",
	} {
		gate := loadMappingGate(t, stem)
		encoded, err := json.Marshal(gate.document)
		if err != nil {
			t.Fatal(err)
		}
		text := strings.ToLower(string(encoded) + " " + gate.prose)
		for _, name := range []string{"sunspec", "fronius"} {
			if strings.Contains(text, name) {
				t.Errorf("%s names %q; pair sunspec-fronius-pv with it", stem, name)
			}
		}
		if strings.Contains(text, "tesla-legacy") || strings.Contains(text, "growatt-protocol-ii") {
			t.Errorf("%s names a family that is not paired", stem)
		}
	}
}
