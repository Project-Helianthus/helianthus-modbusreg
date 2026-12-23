package huawei

import (
	"reflect"
	"testing"
)

const smartLoggerDocsMergeSHA = "2abcb26a06ffa71149177de2cc2817a24d82081f"

func TestHuaweiSmartLoggerDispositionPinsFloorCandidateAndNoSend(t *testing.T) {
	record := decodeHuaweiObject(t, "../profiles/vendors/huawei/smartlogger-disposition.json")
	requireHuaweiKeys(t, record,
		"schema", "profile", "profile_version", "outcome", "evidence",
		"admission", "software_selection", "observed_identity", "change_counter", "child_enumeration", "private_functions",
		"decoder_keys", "catalog_registered", "automatic_runtime_admission",
		"support_claim", "write_authority", "production_provider", "reopen_requires", "qualified", "hardware_test",
	)
	if record["schema"] != "helianthus-modbusreg-huawei-smartlogger-disposition/v2" ||
		record["profile"] != "huawei.smartlogger" || record["profile_version"] != "1.0.0" ||
		record["outcome"] != "OFFLINE_IDENTITY_ADMITTED" || record["catalog_registered"] != false ||
		record["automatic_runtime_admission"] != false || record["support_claim"] != false ||
		len(record["decoder_keys"].([]any)) != 0 {
		t.Fatalf("unexpected SmartLogger disposition: %#v", record)
	}

	// The two gaps that the observed-tuple fixtures close have left the open
	// list; the partly closed overlap gap stays on reopen_requires.
	// TestH03SmartLoggerDisposition... pins the closed rows.
	missing := []string{"pairwise_negative_overlap_with_emma_fixture"}
	evidence := huaweiObject(t, record["evidence"])
	requireHuaweiKeys(t, evidence, "docs_merge_sha", "candidate_id", "source_license", "eligible",
		"closed_evidence", "partially_closed_evidence", "unknown_after_observation", "docs_contract", "vendor_documentation")
	if evidence["docs_merge_sha"] != smartLoggerDocsMergeSHA || evidence["candidate_id"] != "huawei.smartlogger.v1" ||
		evidence["source_license"] != "CC0-1.0" || evidence["eligible"] != false ||
		!reflect.DeepEqual(huaweiStringSlice(t, record["reopen_requires"]), missing) {
		t.Fatalf("unexpected SmartLogger evidence: %#v", evidence)
	}

	admission := huaweiObject(t, record["admission"])
	requireHuaweiKeys(t, admission, "unit_id", "registered", "executable", "required_tuple", "forbidden_identity", "undocumented_attribute_keys", "count_object", "multiple_positive_outcome", "first_match_priority")
	if huaweiInt(t, admission["unit_id"]) != 0 || admission["registered"] != false || admission["executable"] != false ||
		admission["multiple_positive_outcome"] != "INSUFFICIENT_EVIDENCE" || admission["first_match_priority"] != false ||
		!reflect.DeepEqual(huaweiStringSlice(t, admission["required_tuple"]), []string{
			"fc03_65521_q1_u16_counter_stable",
			"fc2b_mei0e_code03_object87_inventory",
			"self_entry_model_smartlogger",
			"self_entry_software_admitted_by_catalog_floors",
		}) ||
		!reflect.DeepEqual(huaweiStringSlice(t, admission["forbidden_identity"]), []string{
			"writable_device_name_65524", "esn_40713", "basic_mei_only", "optional_offering_string",
		}) {
		t.Fatalf("unexpected SmartLogger admission: %#v", admission)
	}
	m86RequireSoftwareSelection(t, record, SmartLoggerCanonicalClass, 0)

	counter := huaweiObject(t, record["change_counter"])
	requireHuaweiKeys(t, counter, "function", "offset", "quantity", "type", "equal_before_after")
	if counter["function"] != "FC03" || huaweiInt(t, counter["offset"]) != 65521 ||
		huaweiInt(t, counter["quantity"]) != 1 || counter["type"] != "U16" || counter["equal_before_after"] != true {
		t.Fatalf("unexpected SmartLogger counter: %#v", counter)
	}

	inventory := huaweiObject(t, record["child_enumeration"])
	requireHuaweiKeys(t, inventory, "function", "read_device_id_code", "start_object_id", "executable", "max_children", "limits", "reject")
	limits := huaweiObject(t, inventory["limits"])
	requireHuaweiKeys(t, limits, "deadline_ms", "max_pages", "max_objects", "max_bytes")
	if inventory["function"] != "FC2B_MEI_0E" || huaweiInt(t, inventory["read_device_id_code"]) != 3 ||
		huaweiInt(t, inventory["start_object_id"]) != 135 || inventory["executable"] != false ||
		huaweiInt(t, inventory["max_children"]) != 247 || huaweiInt(t, limits["deadline_ms"]) != 15000 ||
		huaweiInt(t, limits["max_pages"]) != 248 || huaweiInt(t, limits["max_objects"]) != 248 ||
		huaweiInt(t, limits["max_bytes"]) != 65536 ||
		!reflect.DeepEqual(huaweiStringSlice(t, inventory["reject"]), []string{
			"cursor_loop", "duplicate_object", "duplicate_child_address", "count_mismatch",
			"malformed_attribute", "second_wrap", "change_counter_mismatch", "limit_exhausted",
		}) {
		t.Fatalf("unexpected SmartLogger inventory: %#v", inventory)
	}

	privateFunctions := huaweiObject(t, record["private_functions"])
	requireHuaweiKeys(t, privateFunctions, "FC0x41", "FC0x17")
	if privateFunctions["FC0x41"] != "NO_SEND" || privateFunctions["FC0x17"] != "NO_SEND" ||
		!reflect.DeepEqual(huaweiStringSlice(t, record["reopen_requires"]), missing) {
		t.Fatalf("unexpected SmartLogger private-function/reopen policy: %#v", record)
	}
}

func TestHuaweiPublicEvidenceIncludesCurrentCandidateContract(t *testing.T) {
	evidence := decodeHuaweiObject(t, "../profiles/vendors/huawei/evidence.json")
	sources := evidence["public_sources"].([]any)
	found := false
	for _, value := range sources {
		source := huaweiObject(t, value)
		if source["id"] == "huawei-gateway-readonly-v1" &&
			source["locator"] == "https://github.com/Project-Helianthus/helianthus-docs-modbus/blob/"+smartLoggerDocsMergeSHA+"/protocols/huawei/gateway-readonly-v1.md" &&
			source["license"] == "CC0-1.0" {
			found = true
		}
	}
	if !found {
		t.Fatal("Huawei public evidence does not include the current docs-modbus contract")
	}
}

// The record lists what the provider never reads. The provider reads both plant
// groups of the gateway, and the battery words of a child whose card decodes
// them, so neither is listed.
func TestHuaweiSmartLoggerRecordListsOnlyWhatIsNeverRead(t *testing.T) {
	record := decodeHuaweiObject(t, "../profiles/vendors/huawei/smartlogger-disposition.json")
	row := huaweiObject(t, record["production_provider"])
	if got := huaweiStringSlice(t, row["never_read"]); !reflect.DeepEqual(got, []string{"refused_groups", "units_without_class_contract", "meter_number_and_configuration_groups", "plc_unit"}) {
		t.Fatalf("never_read: %v", got)
	}
	for _, group := range huaweiSmartLoggerPlant.groups {
		if group.quantity == 0 || len(group.fields) == 0 {
			t.Fatalf("plant group is not read: %+v", group)
		}
	}
	profiles, err := CatalogMonitoringProfiles()
	if err != nil {
		t.Fatal(err)
	}
	for _, profile := range profiles {
		if profile.Card() == "MA-V200" && len(profile.battery.fields) != 0 {
			return
		}
	}
	t.Fatal("card MA-V200 decodes no battery word")
}
