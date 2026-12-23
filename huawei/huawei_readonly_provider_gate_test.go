package huawei

import (
	"bytes"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"testing"
	"time"
)

// h06Mutation changes one field of a recorded disposition. field names the
// struct field it covers; production names the mutation of the gate that the
// case catches. refuses is false when that mutation must still admit.
type h06Mutation struct {
	field      string
	production string
	refuses    bool
	mutate     func(*ProviderDisposition)
}

func h06DispositionMutations() []h06Mutation {
	return []h06Mutation{
		{"Path", "a gate that ignores the path or admits an unknown path", true, func(d *ProviderDisposition) { d.Path = "SmartLoggerX" }},
		{"Path", "a gate that admits the EMMA path with another path's card", true, func(d *ProviderDisposition) { d.Path = ProviderPathEMMA }},
		{"IdentityCard", "a gate that accepts any card", true, func(d *ProviderDisposition) { d.IdentityCard = EMMAObservedQualificationCardID }},
		{"IdentityStatus", "a gate that skips the identity status", true, func(d *ProviderDisposition) { d.IdentityStatus = "INSUFFICIENT_EVIDENCE" }},
		{"IdentityGateRegistered", "a gate that skips the registration of the identity gate", true, func(d *ProviderDisposition) { d.IdentityGateRegistered = false }},
		{"IdentityScope", "a gate that treats the observed-tuple scope as an enablement condition", false, func(d *ProviderDisposition) { d.IdentityScope = "ALL_TUPLES" }},
		{"RecordedStop", "a gate that ignores a stop in force", true, func(d *ProviderDisposition) {
			d.RecordedStop = "IN_FORCE"
			d.FurtherLiveIO = "OPERATOR_APPROVAL_AT_ACTION_TIME"
		}},
		{"FurtherLiveIO", "a gate that ignores a hard stop on further reads", true, func(d *ProviderDisposition) {
			d.RecordedStop = "IDENTITY_OF_OBSERVED_TUPLE_ONLY"
			d.FurtherLiveIO = "HARD_STOP"
		}},
		{"ChildProfiles", "a gate that admits without a child profile", true, func(d *ProviderDisposition) { d.ChildProfiles = nil }},
		{"ChildProfiles", "a gate that ignores the child outcome", true, func(d *ProviderDisposition) { d.ChildProfiles[0].Outcome = "NO_ADMISSIBLE_PROFILE" }},
		{"ChildProfiles", "a gate that admits an unknown profile identifier", true, func(d *ProviderDisposition) { d.ChildProfiles[0].ProfileID += "x" }},
		{"ChildProfiles", "a gate that admits a profile of another family", true, func(d *ProviderDisposition) { d.ChildProfiles[0].Family = "SUN2000 MAP0 series" }},
		{"ChildProfiles", "a gate that admits the other path's profile when its model does not match", true, func(d *ProviderDisposition) {
			for _, profile := range SUN2000MonitoringProfiles() {
				if profile.ID() != d.ChildProfiles[0].ProfileID {
					d.ChildProfiles[0].ProfileID, d.ChildProfiles[0].Family = profile.ID(), profile.Family()
					return
				}
			}
		}},
		{"ChildProfiles", "a gate that admits a model the catalogue does not declare", true, func(d *ProviderDisposition) { d.ChildProfiles[0].Model = "NOT-A-CATALOG-ROW" }},
		{"ChildProfiles", "a gate that admits a child unit above 247", true, func(d *ProviderDisposition) { d.ChildProfiles[0].Unit = 248 }},
		{"ChildProfiles", "a gate that accepts only the observed child unit", false, func(d *ProviderDisposition) { d.ChildProfiles[0].Unit = 2 }},
		{"ChildProfiles", "a gate that requires a model token when the hand profile already names one", false, func(d *ProviderDisposition) { d.ChildProfiles[0].Model = "" }},
		{"ChildProfiles", "a gate that treats a child reason as an enablement condition", false, func(d *ProviderDisposition) {
			d.ChildProfiles[0].Reason = "catalog_card_without_monitoring_profile"
		}},
		{"CatalogRegistered", "a gate that ignores catalog registration", true, func(d *ProviderDisposition) { d.CatalogRegistered = true }},
		{"AutomaticRuntimeAdmission", "a gate that ignores automatic admission", true, func(d *ProviderDisposition) { d.AutomaticRuntimeAdmission = true }},
		{"SupportClaim", "a gate that ignores a support claim", true, func(d *ProviderDisposition) { d.SupportClaim = true }},
		{"WriteAuthority", "a gate that treats write authority as an enablement condition", false, func(d *ProviderDisposition) { d.WriteAuthority = true }},
		{"Qualified", "a gate that admits a disposition that is not the declared binding", true, func(d *ProviderDisposition) { d.Qualified = false }},
		{"HardwareTest", "a gate that lets a hardware test change qualified or enablement", false, func(d *ProviderDisposition) { d.HardwareTest = "NOT_TESTED" }},
	}
}

func TestH06ANonAdmissibleDispositionMakesConstructionRefuse(t *testing.T) {
	clock := newH06Clock()
	waits := newH06Waits(clock)
	covered := map[string]bool{}
	for _, path := range []ProviderPath{ProviderPathSDongle, ProviderPathSmartLogger} {
		recorded, ok := RecordedProviderDisposition(path)
		if !ok || !EvaluateHuaweiProviderEnablement(recorded).Admitted {
			t.Fatalf("%s: the recorded disposition is not admitted: %+v", path, EvaluateHuaweiProviderEnablement(recorded))
		}
		construct := func(d ProviderDisposition) error {
			if path == ProviderPathSDongle {
				_, err := newHuaweiSDongleReadOnlyProvider(h06Config(clock, waits, []uint8{1}), d)
				return err
			}
			_, err := newHuaweiSmartLoggerReadOnlyProvider(h06Config(clock, waits, []uint8{1}), d)
			return err
		}
		if err := construct(recorded.clone()); err != nil {
			t.Fatalf("%s: the recorded disposition does not construct: %v", path, err)
		}
		for _, mutation := range h06DispositionMutations() {
			d := recorded.clone()
			qualified := d.Qualified
			mutation.mutate(&d)
			got := EvaluateHuaweiProviderEnablement(d)
			if mutation.refuses {
				if got.Admitted {
					t.Fatalf("%s %s: admitted; catches %s", path, mutation.field, mutation.production)
				}
				if err := construct(d); !errors.Is(err, ErrHuaweiProviderNotAdmitted) {
					t.Fatalf("%s %s: construction %v; catches %s", path, mutation.field, err, mutation.production)
				}
			} else if !got.Admitted || got.Reason != ProviderEnabled || d.Qualified != qualified {
				t.Fatalf("%s %s: %+v qualified %v; catches %s", path, mutation.field, got, d.Qualified, mutation.production)
			} else if err := construct(d); err != nil {
				t.Fatalf("%s %s: construction %v; catches %s", path, mutation.field, err, mutation.production)
			}
			covered[mutation.field] = true
		}
	}
	kind := reflect.TypeOf(ProviderDisposition{})
	for index := 0; index < kind.NumField(); index++ {
		if !covered[kind.Field(index).Name] {
			t.Fatalf("field %s is not varied", kind.Field(index).Name)
		}
	}
	// The S-Dongle allowlist must name at least one configured child unit.
	for _, allowed := range [][]uint8{nil, {0}, {248}} {
		if _, err := NewSDongleReadOnlyProvider(h06Config(clock, waits, allowed)); !errors.Is(err, ErrHuaweiProviderConfig) {
			t.Fatalf("allowlist %v: %v", allowed, err)
		}
	}
	for _, config := range []ProviderConfig{
		{Source: "", Wait: waits.Wait},
		{Source: "endpoint\x00", Wait: waits.Wait},
		{Source: string(make([]byte, 65)), Wait: waits.Wait},
		{Source: "endpoint-a", Wait: waits.Wait, AllowedUnits: []uint8{0}},
		{Source: "endpoint-a", Wait: waits.Wait, AllowedUnits: []uint8{248}},
		{Source: "endpoint-a", Wait: waits.Wait, AllowedUnits: []uint8{2, 2}},
	} {
		if _, err := NewSmartLoggerReadOnlyProvider(config); !errors.Is(err, ErrHuaweiProviderConfig) {
			t.Fatalf("config %+v: %v", config, err)
		}
	}
}

func TestEMMAProviderPacingAndDeclaredEnablement(t *testing.T) {
	recorded, ok := RecordedProviderDisposition(ProviderPathEMMA)
	if !ok {
		t.Fatal("no recorded EMMA disposition")
	}
	enablement := EvaluateHuaweiProviderEnablement(recorded)
	if !enablement.Admitted || enablement.Reason != ProviderEnabled ||
		!reflect.DeepEqual(enablement.Profiles, []string{"SUN2000_12K_MAP0"}) {
		t.Fatalf("EMMA enablement: %+v", enablement)
	}
	// A child that admits nothing still refuses the path. Another path's card
	// does not become the energy-manager identity.
	withoutChild := recorded.clone()
	withoutChild.ChildProfiles[0].Outcome = "NO_ADMISSIBLE_PROFILE"
	withoutChild.ChildProfiles[0].Reason = "catalog_card_without_monitoring_profile"
	if got := EvaluateHuaweiProviderEnablement(withoutChild); got.Admitted || got.Reason != ProviderNoAdmittedChildProfile ||
		!reflect.DeepEqual(got.Detail, []string{"SUN2000 MAP0 series: catalog_card_without_monitoring_profile"}) {
		t.Fatalf("an EMMA disposition without an admitted child profile: %+v", got)
	}
	wrongCard := recorded.clone()
	wrongCard.IdentityCard = SmartLoggerObservedQualificationCardID
	if EvaluateHuaweiProviderEnablement(wrongCard).Admitted {
		t.Fatal("an EMMA disposition with another path's card was admitted")
	}
	if emma, ok := ProviderPacingFor(ProviderPathEMMA); !ok || emma.Gap != 750*time.Millisecond ||
		emma.Cycle != 60*time.Second || emma.AttemptDeadline != 5*time.Second || emma.MaxAttempts != 4 ||
		!reflect.DeepEqual(emma.Backoff, []time.Duration{time.Second, 2 * time.Second, 4 * time.Second}) ||
		emma.FirstRequestExtraAttempt || emma.PromptBound != 100*time.Millisecond {
		t.Fatalf("EMMA pacing: %+v, found %v", emma, ok)
	}
	if _, ok := RecordedProviderDisposition("Other"); ok {
		t.Fatal("an unknown path has a recorded disposition")
	}
}

func TestH06RecordedDispositionsAgreeWithTheDispositionFiles(t *testing.T) {
	sun := decodeHuaweiObject(t, "../profiles/vendors/huawei/sun2000-disposition.json")
	childRows := func(path string) []ProviderChildDisposition {
		var rows []ProviderChildDisposition
		for _, value := range h03Array(t, sun["monitoring_profiles"]) {
			row := huaweiObject(t, value)
			if row["gateway_path"] != path {
				continue
			}
			child := ProviderChildDisposition{Family: row["family"].(string), Outcome: row["outcome"].(string)}
			if id, ok := row["profile_id"].(string); ok {
				child.ProfileID = id
			}
			if model, ok := row["model"].(string); ok {
				child.Model = model
			}
			if reason, ok := row["reason"].(string); ok {
				child.Reason = reason
			}
			rows = append(rows, child)
		}
		return rows
	}
	flag := func(record map[string]any, key string) bool {
		value, ok := record[key]
		if !ok {
			return false
		}
		return value.(bool)
	}
	for _, test := range []struct {
		path ProviderPath
		file string
	}{
		{ProviderPathSmartLogger, "smartlogger-disposition.json"},
		{ProviderPathSDongle, "sdongle-disposition.json"},
		{ProviderPathEMMA, "emma-disposition.json"},
	} {
		t.Run(string(test.path), func(t *testing.T) {
			record := decodeHuaweiObject(t, "../profiles/vendors/huawei/"+test.file)
			want := ProviderDisposition{
				Path: test.path, ChildProfiles: childRows(string(test.path)),
				CatalogRegistered: flag(record, "catalog_registered"), AutomaticRuntimeAdmission: flag(record, "automatic_runtime_admission"),
				SupportClaim: flag(record, "support_claim"), WriteAuthority: flag(record, "write_authority"),
			}
			observed := huaweiObject(t, record["observed_identity"])
			want.IdentityCard, want.IdentityStatus = observed["qualification_card"].(string), observed["status"].(string)
			want.IdentityGateRegistered, want.IdentityScope = observed["gate_registered"].(bool), observed["scope"].(string)
			want.Qualified = record["qualified"].(bool)
			hardware := huaweiObject(t, record["hardware_test"])
			want.HardwareTest = hardware["level"].(string)
			if hardware["changes_qualified"] != false {
				t.Fatal("a hardware test changes qualified")
			}
			if stop, ok := observed["hard_stop"]; ok {
				want.RecordedStop = huaweiObject(t, stop)["superseded_for"].(string)
				want.FurtherLiveIO = huaweiObject(t, stop)["further_live_io"].(string)
			}
			got, _ := RecordedProviderDisposition(test.path)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("recorded=%+v\nfile=%+v", got, want)
			}
		})
	}
}

func TestH06ProductionProviderRowsMatchTheProviders(t *testing.T) {
	for _, test := range []struct {
		path       ProviderPath
		file       string
		providerID string
		profile    string
		page       string
		requires   []string
		issues     map[string]int
		fixture    string
		modelText  string
	}{
		{ProviderPathSmartLogger, "smartlogger-disposition.json", SmartLoggerReadOnlyProviderID, SUN2000M3MonitoringProfileID,
			"architecture/smartlogger-provider-port.md",
			[]string{"observed_identity_offline_admitted", "child_monitoring_profile_offline_admitted", "authority_fields_false"},
			map[string]int{"slice": 206, "parent": 201}, "smartlogger_provider_cycles.json", "ROUTED_MODEL_READ_30000"},
		{ProviderPathSDongle, "sdongle-disposition.json", SDongleReadOnlyProviderID, SUN2000M1MonitoringProfileID,
			"architecture/sdongle-provider-port.md",
			[]string{"observed_identity_offline_admitted", "child_monitoring_profile_offline_admitted", "no_recorded_stop_in_force", "authority_fields_false"},
			map[string]int{"parent": 201}, "sdongle_provider_cycles.json", "CARD_TUPLE_CHILD_MODEL_30000"},
	} {
		t.Run(string(test.path), func(t *testing.T) {
			record := decodeHuaweiObject(t, "../profiles/vendors/huawei/"+test.file)
			row := huaweiObject(t, record["production_provider"])
			keys := []string{"issue", "provider_id", "enablement", "scope", "requires", "identity_card", "child_profiles", "read_functions",
				"units", "never_read", "child_admission", "pacing", "docs_contract", "issues", "support_claim", "live_qualified"}
			if test.path == ProviderPathSDongle {
				keys = append(keys, "identity_match", "further_live_io")
			}
			requireHuaweiKeys(t, row, keys...)
			recorded, _ := RecordedProviderDisposition(test.path)
			enablement := EvaluateHuaweiProviderEnablement(recorded)
			if huaweiInt(t, row["issue"]) != 349 || row["provider_id"] != test.providerID || row["enablement"] != string(enablement.Reason) ||
				row["scope"] != huaweiIdentityObservedOnly || row["identity_card"] != recorded.IdentityCard ||
				!reflect.DeepEqual(huaweiStringSlice(t, row["requires"]), test.requires) ||
				!reflect.DeepEqual(huaweiStringSlice(t, row["child_profiles"]), []string{test.profile}) ||
				!reflect.DeepEqual(huaweiStringSlice(t, row["child_profiles"]), enablement.Profiles) ||
				!reflect.DeepEqual(huaweiStringSlice(t, row["read_functions"]), []string{"FC03", "FC2B_MEI_0E"}) ||
				row["support_claim"] != false || row["live_qualified"] != false {
				t.Fatalf("production provider row: %#v", row)
			}
			pacing, _ := ProviderPacingFor(test.path)
			block := huaweiObject(t, row["pacing"])
			requireHuaweiKeys(t, block, "gap_ms", "cycle_ms", "attempt_deadline_ms", "max_attempts", "backoff_ms", "first_request_extra_attempt")
			var backoff []time.Duration
			for _, value := range h03Array(t, block["backoff_ms"]) {
				backoff = append(backoff, time.Duration(huaweiInt(t, value))*time.Millisecond)
			}
			if time.Duration(huaweiInt(t, block["gap_ms"]))*time.Millisecond != pacing.Gap ||
				time.Duration(huaweiInt(t, block["cycle_ms"]))*time.Millisecond != pacing.Cycle ||
				time.Duration(huaweiInt(t, block["attempt_deadline_ms"]))*time.Millisecond != pacing.AttemptDeadline ||
				huaweiInt(t, block["max_attempts"]) != pacing.MaxAttempts || !reflect.DeepEqual(backoff, pacing.Backoff) ||
				block["first_request_extra_attempt"] != pacing.FirstRequestExtraAttempt {
				t.Fatalf("pacing row %#v differs from %+v", block, pacing)
			}
			docs := huaweiObject(t, row["docs_contract"])
			if docs["repository"] != "helianthus-docs-modbus" || huaweiInt(t, docs["issue"]) != 242 || huaweiInt(t, docs["pull_request"]) != 253 ||
				!reflect.DeepEqual(huaweiStringSlice(t, docs["pages"]), []string{"protocols/huawei/monitoring-readonly-v1.md", "protocols/huawei/read-pacing-v1.md", test.page}) {
				t.Fatalf("docs contract: %#v", docs)
			}
			issues := huaweiObject(t, row["issues"])
			got := map[string]int{}
			for key, value := range issues {
				got[key] = huaweiInt(t, value)
			}
			if !reflect.DeepEqual(got, test.issues) {
				t.Fatalf("issues=%v want %v", got, test.issues)
			}
			// The child admission row (issue 365) names the identity reads that
			// the provider sends at the child in its scripted identification,
			// after the model text and before the first monitoring group.
			admission := huaweiObject(t, row["child_admission"])
			requireHuaweiKeys(t, admission, "issue", "model_text", "identity_reads", "read_on", "decision", "admits_on", "withholds_on", "failed_read")
			var reads []string
			for _, value := range h03Array(t, admission["identity_reads"]) {
				read := huaweiObject(t, value)
				requireHuaweiKeys(t, read, "offset", "quantity", "word")
				reads = append(reads, fmt.Sprintf("%d/%d %v", huaweiInt(t, read["offset"]), huaweiInt(t, read["quantity"]), read["word"]))
			}
			_, cycles := h06RunFixture(t, test.fixture)
			var sent []string
			words := map[uint16]string{30070: "model_identifier", 30050: "software_text", 30035: "firmware_text"}
			var ratings []string
			for _, exchange := range cycles[0].Exchanges {
				if exchange.UnitID == 1 && exchange.Function == 0x03 && exchange.Offset > huaweiSUN2000ModelOffset && exchange.Offset < 32000 {
					read := fmt.Sprintf("%d/%d %s", exchange.Offset, exchange.Quantity, words[exchange.Offset])
					if exchange.Offset == huaweiMaxActivePowerOffset || exchange.Offset == huaweiRatedPowerOffset {
						ratings = append(ratings, read)
						continue
					}
					sent = append(sent, read)
				}
			}
			// The rating reads follow the identity reads; they admit nothing.
			if !reflect.DeepEqual(ratings, []string{"30075/2 ", "30073/2 "}) {
				t.Fatalf("rating reads %v", ratings)
			}
			if huaweiInt(t, admission["issue"]) != 365 || admission["model_text"] != test.modelText || !reflect.DeepEqual(reads, sent) ||
				!reflect.DeepEqual(reads, []string{"30070/1 model_identifier", "30050/15 software_text", "30035/15 firmware_text"}) ||
				admission["read_on"] != "EACH_IDENTIFICATION_EVENT" || admission["decision"] != "catalog_selection" ||
				admission["admits_on"] != string(SUN2000CatalogSelected) ||
				!reflect.DeepEqual(huaweiStringSlice(t, admission["withholds_on"]), []string{string(SUN2000CatalogNotSelected), string(SUN2000CatalogAmbiguous)}) ||
				admission["failed_read"] != "UNADMITTED_RETRIED_AFTER_CHILD_BACKOFF" {
				t.Fatalf("child admission row %#v; the provider sent %v", admission, sent)
			}
			// The disposition outcome of the gateway's own profile is unchanged.
			if record["catalog_registered"] != false || record["automatic_runtime_admission"] != false || record["support_claim"] != false || record["write_authority"] != false {
				t.Fatalf("an authority field changed: %#v", record)
			}
		})
	}
}

// The documentary SmartLogger commit owner and offline cycle validate the
// documentary tuples only. The observed tuple is refused there, which is why
// the provider is built on the observed card and the SUN2000 retention
// instead of widening that owner.
func TestH06DocumentaryOfflineOwnersRefuseTheObservedTuple(t *testing.T) {
	card := NewSmartLoggerObservedQualificationCard()
	context := SmartloggerInventoryContext{OwnerToken: "owner", ConnectionGeneration: 1, Identity: SmartloggerInventoryIdentity{
		RoutingContext: "route", UnitID: 0, ParentProfile: "parent", SourceRevision: "source", SelfModel: card.Model(), Firmware: card.Firmware(),
	}}
	if _, err := NewSmartloggerInventoryCommitOwner(context, time.Now); !errors.Is(err, ErrSmartloggerInventoryContext) {
		t.Fatalf("documentary commit owner accepted the observed tuple: %v", err)
	}
	if _, err := ParseHuaweiSmartLoggerOfflineInventory(SmartLoggerOfflineInventoryInput{}); err == nil {
		t.Fatal("the documentary parser accepted an empty inventory")
	}
	// The providers' read plans are the SUN2000 profiles' own plans.
	for _, profile := range SUN2000MonitoringProfiles() {
		var offsets []int
		for _, step := range profile.Plan(1) {
			offsets = append(offsets, int(step.Offset))
		}
		if !sort.IntsAreSorted(offsets) || len(offsets) < 3 {
			t.Fatalf("%s plan %v", profile.ID(), offsets)
		}
	}
}

// TestSDongleNonResponseAsksNoApproval pins the non-response rule: after a persistent
// non-response the dongle path carries no recorded stop and no operator
// approval for further reads; the gate admits it with the transport backoff.
func TestSDongleNonResponseAsksNoApproval(t *testing.T) {
	recorded, ok := RecordedProviderDisposition(ProviderPathSDongle)
	if !ok {
		t.Fatal("the S-Dongle path has no recorded disposition")
	}
	if recorded.RecordedStop != "" || recorded.FurtherLiveIO != "" {
		t.Fatalf("recorded stop=%q further live I/O=%q; want none", recorded.RecordedStop, recorded.FurtherLiveIO)
	}
	if enablement := EvaluateHuaweiProviderEnablement(recorded); !enablement.Admitted {
		t.Fatalf("S-Dongle path refused without a stop: %+v", enablement)
	}
}

// TestHuaweiEnablementAdmitsDeclaredIdentity covers the declared-identity gate.
// Each case names the field it varies and the production mutation a passing
// run catches. The companion mutation loop covers the same disposition fields
// on the recorded logger and dongle rows, including construction.
//
//	Path: refuses the energy-manager path, or a routed child of a declared model.
//	IdentityCard: accepts another path's card.
//	WriteAuthority: treats write authority as an enablement condition.
//	Qualified: admits a disposition that is not the declared binding.
//	HardwareTest: lets a hardware test change qualified or enablement.
//	Family, ProfileID, Model: refuses a routed child whose catalogue model is declared.
//	Model empty: requires a model token when the hand profile already names one.
//	Model undeclared: admits a model the catalogue does not declare.
//	Unit: accepts only the observed child unit, or a unit above 247.
//	Outcome, Reason: admits a child that is not a declared profile, or drops the child reason.
//	ProfileID unknown: treats an unknown profile identifier as declared.
func TestHuaweiEnablementAdmitsDeclaredIdentity(t *testing.T) {
	declared := func(path ProviderPath, card string, child ProviderChildDisposition) ProviderDisposition {
		return ProviderDisposition{
			Path: path, IdentityCard: card, IdentityStatus: huaweiIdentityAdmitted, IdentityGateRegistered: true,
			IdentityScope: huaweiIdentityObservedOnly, ChildProfiles: []ProviderChildDisposition{child},
			Qualified: true, HardwareTest: "TESTED_ON_HARDWARE", WriteAuthority: true,
		}
	}
	varied := map[string]bool{}
	emmaChild := ProviderChildDisposition{Family: "SUN2000 MAP0 series", Model: "SUN2000_12K_MAP0", Outcome: huaweiProfileAdmitted}
	varied["Family"], varied["Model"], varied["Outcome"] = true, true, true
	emma := declared(ProviderPathEMMA, EMMAObservedQualificationCardID, emmaChild)
	if ProviderEnabled != "PROVIDER_ADMITTED_FOR_DECLARED_IDENTITY" {
		t.Fatalf("enablement reason %s", ProviderEnabled)
	}
	enablement := EvaluateHuaweiProviderEnablement(emma)
	if !enablement.Admitted || enablement.Reason != ProviderEnabled ||
		!reflect.DeepEqual(enablement.Profiles, []string{"SUN2000_12K_MAP0"}) {
		t.Fatalf("energy-manager path: %+v", enablement)
	}
	// WriteAuthority: a gate that treats write authority as an enablement condition.
	emma.WriteAuthority = false
	if again := EvaluateHuaweiProviderEnablement(emma); again.Admitted != enablement.Admitted || again.Reason != enablement.Reason {
		t.Fatalf("write authority changed enablement: %+v", again)
	}
	// IdentityCard: a gate that accepts another path's card.
	emma.IdentityCard = SmartLoggerObservedQualificationCardID
	if got := EvaluateHuaweiProviderEnablement(emma); got.Admitted || got.Reason != ProviderIdentityNotAdmitted {
		t.Fatalf("another path's card: %+v", got)
	}
	emma.IdentityCard = EMMAObservedQualificationCardID
	// Family, ProfileID and Model: a gate that refuses a routed child of a declared model.
	loggerChild := ProviderChildDisposition{Family: huaweiSUN2000M1Family, ProfileID: SUN2000M1MonitoringProfileID, Model: huaweiSDongleObservedChildModel, Outcome: huaweiProfileAdmitted}
	varied["ProfileID"] = true
	logger := declared(ProviderPathSmartLogger, SmartLoggerObservedQualificationCardID, loggerChild)
	if routed := EvaluateHuaweiProviderEnablement(logger); !routed.Admitted || !reflect.DeepEqual(routed.Profiles, []string{SUN2000M1MonitoringProfileID}) {
		t.Fatalf("routed declared model: %+v", routed)
	}
	// Model empty: a gate that requires a model token when the hand profile already names one.
	logger.ChildProfiles[0].Model = ""
	if got := EvaluateHuaweiProviderEnablement(logger); !got.Admitted || !reflect.DeepEqual(got.Profiles, []string{SUN2000M1MonitoringProfileID}) {
		t.Fatalf("empty hand-profile model: %+v", got)
	}
	// Unit: a gate that accepts only the observed child unit.
	for _, unit := range []uint8{0, 1, 2, 100, 247} {
		varied["Unit"] = true
		dongleChild := ProviderChildDisposition{Family: huaweiSUN2000M3Family, ProfileID: SUN2000M3MonitoringProfileID, Model: huaweiSUN2000M3Model, Unit: unit, Outcome: huaweiProfileAdmitted}
		dongle := declared(ProviderPathSDongle, SDongleObservedQualificationCardID, dongleChild)
		if got := EvaluateHuaweiProviderEnablement(dongle); !got.Admitted {
			t.Fatalf("configured dongle child unit %d: %+v", unit, got)
		}
	}
	over := declared(ProviderPathSDongle, SDongleObservedQualificationCardID, ProviderChildDisposition{
		Family: huaweiSUN2000M3Family, ProfileID: SUN2000M3MonitoringProfileID, Model: huaweiSUN2000M3Model, Unit: 248, Outcome: huaweiProfileAdmitted,
	})
	if got := EvaluateHuaweiProviderEnablement(over); got.Admitted || got.Reason != ProviderChildProfileNotRecognised {
		t.Fatalf("unit above 247: %+v", got)
	}
	// HardwareTest: a gate that lets a hardware test change qualified or enablement.
	qualified := emma.Qualified
	emma.HardwareTest = "NOT_TESTED"
	if EvaluateHuaweiProviderEnablement(emma).Admitted != enablement.Admitted || emma.Qualified != qualified {
		t.Fatal("a hardware test changed qualified or enablement")
	}
	// Qualified: a gate that admits a disposition that is not the declared binding.
	emma.HardwareTest = "TESTED_ON_HARDWARE"
	emma.Qualified = false
	if got := EvaluateHuaweiProviderEnablement(emma); got.Admitted || got.Reason != ProviderDeclaredBindingAbsent {
		t.Fatalf("an unbound disposition was admitted: %+v", got)
	}
	emma.Qualified = true
	// Model: a gate that admits a model the catalogue does not declare.
	emma.ChildProfiles[0].Model = "NOT-A-CATALOG-ROW"
	if got := EvaluateHuaweiProviderEnablement(emma); got.Admitted || got.Reason != ProviderChildProfileNotRecognised {
		t.Fatalf("an undeclared model was admitted: %+v", got)
	}
	// Outcome and Reason: a gate that admits a non-declared child, or drops the child reason.
	emma.ChildProfiles[0].Model = "SUN2000_12K_MAP0"
	emma.ChildProfiles[0].Outcome = "NO_ADMISSIBLE_PROFILE"
	emma.ChildProfiles[0].Reason = "catalog_card_without_monitoring_profile"
	varied["Reason"] = true
	if got := EvaluateHuaweiProviderEnablement(emma); got.Admitted || got.Reason != ProviderNoAdmittedChildProfile ||
		!reflect.DeepEqual(got.Detail, []string{"SUN2000 MAP0 series: catalog_card_without_monitoring_profile"}) {
		t.Fatalf("child outcome: %+v", got)
	}
	// ProfileID: a gate that treats an unknown profile identifier as declared.
	emma.ChildProfiles[0].Outcome = huaweiProfileAdmitted
	emma.ChildProfiles[0].ProfileID = "not-a-hand-profile"
	if got := EvaluateHuaweiProviderEnablement(emma); got.Admitted || got.Reason != ProviderChildProfileNotRecognised {
		t.Fatalf("unknown profile identifier: %+v", got)
	}
	kind := reflect.TypeOf(ProviderChildDisposition{})
	for index := 0; index < kind.NumField(); index++ {
		if !varied[kind.Field(index).Name] {
			t.Fatalf("child field %s is not varied", kind.Field(index).Name)
		}
	}
}

func runSDongleProviderCycle(t *testing.T, unit uint8) ProviderCycle {
	t.Helper()
	fixture, _ := h06Load(t, "sdongle_provider_cycles.json")
	first := fixture.Cycles[0]
	rig := newH06Rig(t, fixture.Path, []uint8{unit})
	script := h06Script(t, rig.sources, fixture.Path, first)
	for index := range script {
		if script[index].unit == 1 {
			script[index].unit = unit
		}
		if page := script[index].answer.page; page != nil && unit != 1 {
			routed := page.clone()
			for object := range routed.Objects {
				before := len(routed.Objects[object].Value)
				routed.Objects[object].Value = bytes.ReplaceAll(routed.Objects[object].Value, []byte(";5=1;"), []byte(";5="+strconv.Itoa(int(unit))+";"))
				routed.ResponseBytes += len(routed.Objects[object].Value) - before
			}
			script[index].answer.page = &routed
		}
	}
	out := rig.refresh(t, script...)
	want := first.Expect
	for index := range want.Children {
		want.Children[index].Unit = unit
	}
	h06RequireExpect(t, fixture.Path+"/"+first.Name, out, want, rig.sources.allowed)
	return out
}

func TestSDongleProviderServesTheConfiguredChildUnit(t *testing.T) {
	for _, unit := range []uint8{1, 2, 7, 247} {
		t.Logf("child unit %d", unit)
		out := runSDongleProviderCycle(t, unit)
		if out.Outcome != ProviderCycleComplete || len(out.Children) != 1 || out.Children[0].UnitID != unit {
			t.Fatalf("unit %d: %s %s %+v", unit, out.Outcome, out.Reason, h06ChildSummary(out))
		}
	}
}

func TestSDongleProviderRejectsAnUnconfiguredChildUnit(t *testing.T) {
	clock := newH06Clock()
	waits := newH06Waits(clock)
	for _, allowed := range [][]uint8{nil, {0}, {248}, {7, 7}, {100}} {
		if _, err := NewSDongleReadOnlyProvider(h06Config(clock, waits, allowed)); !errors.Is(err, ErrHuaweiProviderConfig) {
			t.Fatalf("allowlist %v: %v", allowed, err)
		}
	}
}
