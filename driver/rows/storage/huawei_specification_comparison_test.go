package storage

import (
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	wire "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-modbusreg/huawei"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/roweval"
)

func TestHuaweiStorageSpecificationComparison(t *testing.T) {
	const child, generation, cycle = 3, 7, 4
	const parent = "resource:synthetic-inverter-child"
	data, err := os.ReadFile("testdata/huawei_specification_comparison.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Case, Card, Raw, Subject string
		Selector, Group          [2]uint16
		Unit, Pack               int
	}
	if err := json.Unmarshal(data, &cases); err != nil {
		t.Fatal(err)
	}
	profiles, err := huawei.CatalogMonitoringProfiles()
	if err != nil {
		t.Fatal(err)
	}
	requested := os.Getenv("MANIFEST_CASE")
	matched := 0
	for _, sample := range cases {
		if requested != "" && requested != sample.Case {
			continue
		}
		matched++
		t.Run(sample.Case, func(t *testing.T) {
			at := RegisterSelector{wire.HoldingRegisters, sample.Selector[0], sample.Selector[1]}
			row, unit, pack, ok := huaweiBatteryRow(at)
			if !ok || unit != sample.Unit || pack != sample.Pack {
				t.Fatalf("selector %+v: unit=%d pack=%d matched=%t", at, unit, pack, ok)
			}
			data, err := hex.DecodeString(sample.Raw)
			if err != nil || len(data) != 2*int(at.Count) || !covers(sample.Group[0], sample.Group[1], at) {
				t.Fatalf("invalid selected words or group: %+v", sample)
			}
			i := slices.IndexFunc(profiles, func(p huawei.CatalogMonitoringProfile) bool { return p.Card() == sample.Card })
			if i < 0 {
				t.Fatalf("card %s is unavailable", sample.Card)
			}
			profile := profiles[i]
			step, groupMatches := huaweiSpecificationRead(t, profile, child, at, sample.Group)
			// A covering read is a separate synthetic observation when the released
			// group differs. Its unset words are only fixture data.
			words := make([]uint16, step.Quantity)
			start := int(at.Offset - step.Offset)
			for j := 0; j < int(at.Count); j++ {
				words[start+j] = binary.BigEndian.Uint16(data[2*j:])
			}
			reading := huawei.SUN2000GroupReading{Offset: step.Offset, Quantity: step.Quantity,
				Outcome: huawei.SUN2000GroupAnswered, Cycle: cycle, Words: words}
			decoded, err := profile.Decode(child, []huawei.SUN2000GroupReading{reading})
			if err != nil {
				t.Fatal(err)
			}
			readings := decoded.Groups()
			j := slices.IndexFunc(readings, func(r huawei.SUN2000GroupReading) bool {
				return r.Offset == step.Offset && r.Quantity == step.Quantity && r.Outcome == huawei.SUN2000GroupAnswered
			})
			if j < 0 || !slices.Equal(readings[j].Words, words) || readings[j].Cycle != cycle || readings[j].Retained {
				t.Fatalf("decoded group did not preserve the answered observation: %+v", reading)
			}
			replay := readings[j]
			receipt := huawei.ProviderGroupEvidence{Offset: replay.Offset, Quantity: replay.Quantity, Outcome: replay.Outcome,
				Cycle: replay.Cycle, Generation: generation, ReadAt: time.Unix(0, 150), Retained: replay.Retained}
			input := storageInput(at, "pack", sample.Subject)
			input.Template = candidate(input.Template.FreshnessPolicy.PolicyID, "150", data)
			point, evaluated, err := evaluateHuaweiBatteryPoint(child, generation, decoded.Facts(), readings,
				[]huawei.ProviderGroupEvidence{receipt}, row, unit, pack, input)
			if err != nil || point.ChildUnit != child || point.IdentifiedGeneration != generation ||
				point.StorageUnit != unit || point.Pack != pack {
				t.Fatalf("evaluation lost the observation identity: point=%+v result=%+v err=%v", point, evaluated, err)
			}
			var raw strings.Builder
			var rawNumber uint64
			for _, word := range replay.Words[start : start+int(at.Count)] {
				fmt.Fprintf(&raw, "%04x", word)
				rawNumber = rawNumber<<16 | uint64(word)
			}
			if evaluated.Native != nil && (evaluated.Native.Raw != rawNumber || point.Group != receipt) {
				t.Fatalf("native result lost the selected words or receipt: point=%+v result=%+v", point, evaluated)
			}
			if requested == "" {
				return
			}
			t.Logf("card=%s function=%d selector=%+v child=%d parent=%s unit=%d pack=%d expected-group=%v answered-group=%d/%d matched=%t writes=0",
				profile.Card(), step.Function, at, step.UnitID, parent, point.StorageUnit, point.Pack, sample.Group, receipt.Offset, receipt.Quantity, groupMatches)
			t.Logf("answered-receipt=%+v evaluated-receipt=%+v fact=%+v native=%+v reason=%s detail=%q",
				receipt, point.Group, point.Fact, evaluated.Native, evaluated.Reason, evaluated.Detail)
			assertion, fields := huaweiSpecificationFields(t, at, point, evaluated)
			if !groupMatches {
				fields = append(fields, storageComparisonField{"observation.group", sample.Group, [2]uint16{receipt.Offset, receipt.Quantity}})
			}
			logStorageComparison(t, sample.Case, strings.TrimPrefix(sample.Case, "bb04-"),
				assertion, raw.String(), input.Template, evaluated.Candidate, fields)
		})
	}
	if matched == 0 || (requested != "" && matched != 1) {
		t.Fatalf("case %q matched %d Huawei fixtures", requested, matched)
	}
}

func huaweiSpecificationRead(t *testing.T, profile huawei.CatalogMonitoringProfile, child uint8, at RegisterSelector, expected [2]uint16) (huawei.SUN2000ReadStep, bool) {
	t.Helper()
	var covering huawei.SUN2000ReadStep
	for _, step := range profile.Plan(child) {
		if step.UnitID != child || step.Function != uint8(wire.FunctionReadHoldingRegisters) || !covers(step.Offset, step.Quantity, at) {
			continue
		}
		if [2]uint16{step.Offset, step.Quantity} == expected {
			return step, true
		}
		if covering.Quantity == 0 {
			covering = step
		}
	}
	if covering.Quantity != 0 {
		return covering, false
	}
	t.Fatalf("no FC03 read on card %s covers selector %+v", profile.Card(), at)
	return huawei.SUN2000ReadStep{}, false
}

func huaweiSpecificationFields(t *testing.T, at RegisterSelector, point HuaweiBatteryPoint, evaluated roweval.Evaluation) (string, []storageComparisonField) {
	t.Helper()
	var pins map[string]string
	if err := json.Unmarshal([]byte(os.Getenv("MANIFEST_PINNED_FIELDS")), &pins); err != nil {
		t.Fatal(err)
	}
	var value any
	unit := point.Fact.Unit
	if native := evaluated.Native; native != nil {
		unit = native.Unit
		if native.Value != nil && native.Value.Quantity != nil {
			value = comparisonDecimal(t, native.Value.Quantity.Number)
		}
	}
	direction := string(point.Fact.PowerSign)
	if direction == "" {
		direction = "unknown"
	}
	var absence any
	if evaluated.Candidate == nil {
		absence = huaweiProfileAbsence(at, point, evaluated)
		if evaluated.Reason == roweval.ReasonSentinel && evaluated.Detail == "zero rated capacity placeholder" {
			absence = "zero-capacity-placeholder"
		}
	}
	observed := map[string]any{
		"native.value": value, "native.unit": unit, "native.contract_direction": direction, "semantic.absence": absence,
	}
	if candidate := evaluated.Candidate; candidate != nil {
		for _, field := range comparisonBindingFields(t, candidate, "", "", "") {
			observed[field.name] = field.observed
		}
		unit := "unit.symbol"
		if candidate.Value.Quantity != nil {
			unit = string(candidate.Value.Quantity.Unit)
		}
		t.Logf("candidate key=%s subject=%s dimension=%s value=%s unit=%s",
			observed["binding.key"], observed["binding.subject"], candidate.Key.Dimensions[0].ID, observed["binding.value"], unit)
	}
	fields := make([]storageComparisonField, 0, len(pins))
	for _, name := range []string{"native.value", "native.unit", "native.contract_direction", "semantic.absence", "binding.key", "binding.subject", "binding.value"} {
		if want, ok := pins[name]; ok {
			fields = append(fields, storageComparisonField{name, want, observed[name]})
		}
	}
	assertion := "native"
	if _, ok := pins["binding.key"]; ok {
		assertion = "binding"
	}
	return assertion, fields
}
