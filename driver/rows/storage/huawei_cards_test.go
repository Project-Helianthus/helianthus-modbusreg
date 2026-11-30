package storage

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	wire "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-modbusreg/huawei"
	"github.com/Project-Helianthus/helianthus-modbusreg/profiles"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/roweval"
)

func TestHuaweiBatteryRowsFollowCatalogueCards(t *testing.T) {
	catalog := profiles.HuaweiInverterCatalog()
	const directory = "vendors/huawei/catalog"
	files, err := catalog.ReadDir(directory)
	if err != nil {
		t.Fatal(err)
	}
	monitoring, err := huawei.CatalogMonitoringProfiles()
	if err != nil {
		t.Fatal(err)
	}
	byCard := make(map[string]huawei.CatalogMonitoringProfile)
	for _, profile := range monitoring {
		byCard[profile.Card()] = profile
	}
	covered := make(map[RegisterSelector]bool)
	for _, file := range files {
		if !strings.HasPrefix(file.Name(), "registers-") {
			continue
		}
		data, err := catalog.ReadFile(directory + "/" + file.Name())
		if err != nil {
			t.Fatal(err)
		}
		var card struct {
			Card string
			Rows []struct {
				Endpoint, Access, Class, Type string
				Offset, Quantity              uint16
			}
		}
		if err := json.Unmarshal(data, &card); err != nil {
			t.Fatal(err)
		}
		profile := byCard[card.Card]
		plan := profile.Plan(3)
		seen := make(map[RegisterSelector]bool)
		for _, entry := range card.Rows {
			if entry.Endpoint != "inverter" || entry.Access != "RO" || !batteryCardWord(entry.Offset, entry.Type) {
				continue
			}
			switch entry.Class {
			case "reviewed", "conditional", "raw-only":
			default:
				continue
			}
			at := RegisterSelector{wire.HoldingRegisters, entry.Offset, entry.Quantity}
			if seen[at] {
				continue
			}
			seen[at] = true
			covered[at] = true
			t.Run(fmt.Sprintf("%s/%d", card.Card, at.Offset), func(t *testing.T) {
				assertHuaweiCardBatteryRow(t, profile, plan, at)
			})
		}
	}
	if len(covered) == 0 {
		t.Fatal("no battery selectors found in the catalogue cards")
	}
	for offset := uint16(37000); offset <= 38463; offset++ {
		for _, count := range []uint16{1, 2} {
			at := RegisterSelector{wire.HoldingRegisters, offset, count}
			if _, _, _, ok := huaweiBatteryRow(at); ok && !covered[at] {
				t.Errorf("selector %+v has no catalogue row", at)
			}
		}
	}
}

func batteryCardWord(offset uint16, kind string) bool {
	switch strings.ToUpper(kind) {
	case "U16", "I16", "UINT16", "INT16", "ENUM16", "E16", "BITFIELD16", "U32", "I32", "UINT32", "INT32":
		return offset >= 37000 && offset <= 37068 || offset >= 37741 && offset <= 37786 ||
			offset >= 37920 && offset <= 37925 || offset >= 38228 && offset <= 38463
	}
	return false
}

func assertHuaweiCardBatteryRow(t *testing.T, profile huawei.CatalogMonitoringProfile, plan []huawei.SUN2000ReadStep, at RegisterSelector) {
	t.Helper()
	row, unit, pack, ok := huaweiBatteryRow(at)
	if !ok || row.offset != at.Offset || row.count != at.Count {
		t.Fatalf("missing battery row for card selector %+v", at)
	}
	for _, step := range plan {
		if !covers(step.Offset, step.Quantity, at) {
			continue
		}
		role := "pack"
		if row.binding.role != "" {
			role = row.binding.role
		}
		a := storageInput(at, role, "resource:synthetic-battery")
		word := uint16(2)
		if at.Offset == 37006 {
			word = 7 // Documented remote self-consumption mode.
		}
		words := make([]uint16, step.Quantity)
		words[int(at.Offset-step.Offset)+int(at.Count)-1] = word
		answer := huawei.SUN2000GroupReading{Offset: step.Offset, Quantity: step.Quantity, Outcome: huawei.SUN2000GroupAnswered, Words: words, Cycle: 1}
		refusal := huawei.SUN2000GroupReading{Offset: step.Offset, Quantity: step.Quantity, Outcome: huawei.SUN2000GroupException, ExceptionCode: 2, Cycle: 1}
		for _, sample := range []struct {
			name  string
			reads []huawei.SUN2000GroupReading
		}{
			{"answered", []huawei.SUN2000GroupReading{answer}},
			{"absent", nil},
			{"unimplemented", []huawei.SUN2000GroupReading{refusal}},
		} {
			t.Run(sample.name, func(t *testing.T) {
				decoded, err := profile.Decode(3, sample.reads)
				if err != nil {
					t.Fatal(err)
				}
				var receipts []huawei.ProviderGroupEvidence
				readings := decoded.Groups()
				for _, g := range readings {
					receipts = append(receipts, huawei.ProviderGroupEvidence{Offset: g.Offset, Quantity: g.Quantity, Outcome: g.Outcome, Cycle: g.Cycle, ExceptionCode: g.ExceptionCode})
				}
				_, result, err := evaluateHuaweiBatteryPoint(3, 1, decoded.Facts(), readings, receipts, row, unit, pack, a)
				if err != nil {
					t.Fatal(err)
				}
				if sample.name == "answered" {
					if result.Native == nil || result.Native.Raw != uint64(word) {
						t.Fatalf("answered card row lost the native word: %+v", result)
					}
				} else if result.Native != nil || result.Candidate != nil ||
					(result.Reason != roweval.ReasonNoMatch && result.Reason != roweval.ReasonSentinel) {
					t.Fatalf("unavailable card row published a value: %+v", result)
				}
			})
		}
		return
	}
	t.Fatalf("card battery row absent from the read plan: %+v", at)
}
