package driver

import (
	"encoding/json"
	"testing"

	"github.com/Project-Helianthus/helianthus-modbusreg/driverdata/families"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/catalog"
)

func TestModbusFamilyRecordsValidate(t *testing.T) {
	records := families.Records()
	want := map[string]bool{
		"growatt-bms-rs485-v202": true,
		"growatt-protocol-ii":    true,
		"huawei-emma":            true,
		"huawei-sdongle":         true,
		"huawei-smartlogger":     true,
		"outback-axs":            true,
		"sunspec-fronius-pv":     true,
		"tesla-gen3-evse":        true,
		"tesla-legacy-fbe0-fde0": true,
	}
	for _, raw := range records {
		var family catalog.Family
		if err := json.Unmarshal(raw, &family); err != nil {
			t.Fatal(err)
		}
		if err := family.Validate(); err != nil {
			t.Errorf("%s: %v", family.FamilyID, err)
		}
		if !want[family.FamilyID] {
			t.Errorf("unexpected or duplicate family %q", family.FamilyID)
		}
		delete(want, family.FamilyID)
	}
	if len(want) != 0 {
		t.Errorf("missing family records %v", want)
	}
	if len(records) == 0 {
		return
	}

	records[0][0] = '!'
	if families.Records()[0][0] != '{' {
		t.Fatal("caller mutated the embedded family record")
	}
}
