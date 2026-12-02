package huawei

import (
	"os"
	"reflect"
	"testing"
)

func TestHuaweiBatteryPowerSignRecordsMatchTheCatalogue(t *testing.T) {
	data, err := os.ReadFile("../profiles/vendors/huawei/catalog/dictionaries.json")
	if err != nil {
		t.Fatal(err)
	}
	var document struct {
		Dictionaries []struct {
			catalogDict
			Edition       string `json:"edition"`
			Endpoint      string `json:"endpoint"`
			ModePredicate string `json:"mode_predicate"`
		} `json:"dictionaries"`
	}
	if err := decodeHuaweiSUN2000CatalogFile(data, &document); err != nil {
		t.Fatal(err)
	}
	want := make(map[batterySignSource]map[uint16]SUN2000PowerSign)
	for _, entry := range document.Dictionaries {
		if entry.Kind != "sign" || entry.Endpoint != "inverter" {
			continue
		}
		for _, offset := range entry.Offsets {
			if offset != 37001 && offset != 37743 {
				continue
			}
			codes := make(map[string]string)
			for _, value := range entry.Values {
				codes[value.Code] = value.Meaning
			}
			if entry.ModePredicate != "none stated" || len(codes) != 2 || codes["positive"] != "charging" || codes["negative"] != "discharging" {
				t.Fatalf("unexpected sign convention in %s, offset %d: %+v", entry.Edition, offset, entry.Values)
			}
			source := batterySignSource{entry.Card, entry.Edition}
			if want[source] == nil {
				want[source] = make(map[uint16]SUN2000PowerSign)
			}
			want[source][uint16(offset)] = SUN2000PowerPositiveCharging
		}
	}
	if len(want) == 0 || !reflect.DeepEqual(huaweiInverterBatteryUnitSigns, want) {
		t.Fatalf("compiled signs = %+v, want %+v", huaweiInverterBatteryUnitSigns, want)
	}
	cards, err := huaweiInverterMonitoringRegisterCards()
	if err != nil {
		t.Fatal(err)
	}
	for source := range want {
		matched := false
		for _, file := range cards {
			if file.Card == source.card && file.Edition == source.edition {
				matched = true
				break
			}
		}
		if !matched {
			t.Errorf("no selected register card for %+v", source)
		}
	}
}
