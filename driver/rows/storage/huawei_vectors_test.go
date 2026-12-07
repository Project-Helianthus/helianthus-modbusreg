package storage

import (
	"fmt"
	"os"
	"reflect"
	"strconv"
	"testing"
	"time"

	wire "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-modbusreg/huawei"
	"github.com/Project-Helianthus/helianthus-modbusreg/internal/manifestresult"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/roweval"
)

func TestHuaweiRawOnlyPackRowsKeepSelectedWordsAndReceipt(t *testing.T) {
	for _, tc := range []struct {
		offset, count, groupOffset uint16
		unit                       string
		words                      []uint16
		raw                        uint64
	}{
		{38228, 1, 38228, "none", []uint16{9, 688}, 9},
		{38233, 2, 38233, "kW", []uint16{0xffff, 0x7fff, 3125}, 0xffff7fff},
		{38453, 1, 38452, "℃", []uint16{42, 0xfff8}, 0xfff8},
	} {
		t.Run(strconv.Itoa(int(tc.offset)), func(t *testing.T) {
			at := RegisterSelector{wire.HoldingRegisters, tc.offset, tc.count}
			row, unit, pack, ok := huaweiBatteryRow(at)
			if !ok || unit != 1 || pack != 1 {
				t.Fatalf("pack row: %+v %d %d", row, unit, pack)
			}
			a := storageInput(at, "pack", "resource:synthetic-pack")
			reading := huawei.SUN2000GroupReading{Offset: tc.groupOffset, Quantity: uint16(len(tc.words)), Outcome: huawei.SUN2000GroupAnswered, Cycle: 4, Words: tc.words}
			receipt := huawei.ProviderGroupEvidence{Offset: reading.Offset, Quantity: reading.Quantity, Outcome: reading.Outcome, Cycle: 4, ReadAt: time.Unix(0, 150), Generation: 7}
			evaluate := func(groups []huawei.ProviderGroupEvidence) (HuaweiBatteryPoint, roweval.Evaluation) {
				t.Helper()
				point, result, err := evaluateHuaweiBatteryPoint(3, 7, nil, []huawei.SUN2000GroupReading{reading}, groups, row, unit, pack, a)
				if err != nil {
					t.Fatal(err)
				}
				return point, result
			}
			assertNative := func() {
				t.Helper()
				point, result := evaluate([]huawei.ProviderGroupEvidence{receipt})
				if point.ChildUnit != 3 || point.IdentifiedGeneration != 7 || point.StorageUnit != 1 || point.Pack != 1 ||
					point.Group != receipt || point.Fact != (huawei.SUN2000Fact{}) {
					t.Errorf("native point provenance: %+v", point)
				}
				native := result.Native
				if result.Candidate != nil || result.Reason != roweval.ReasonNoBinding || native == nil ||
					native.RowID != "storage."+strconv.Itoa(int(tc.offset)) || native.Unit != tc.unit || native.Raw != tc.raw ||
					native.Value != nil || !reflect.DeepEqual(native.Evidence, a.Template.Evidence) {
					t.Errorf("native evaluation: %+v, native %+v", result, native)
				}
			}
			assertNative()
			reading.Retained, receipt.Retained = true, true
			receipt.Outcome, receipt.ExceptionCode = huawei.SUN2000GroupException, 2
			assertNative()

			wrongCycle := receipt
			wrongCycle.Cycle++
			for _, groups := range [][]huawei.ProviderGroupEvidence{nil, {wrongCycle}} {
				point, result := evaluate(groups)
				if point != (HuaweiBatteryPoint{}) || result.Native != nil || result.Candidate != nil || result.Reason != roweval.ReasonNoMatch {
					t.Fatalf("unmatched receipt: %+v %+v", point, result)
				}
			}
			reading.Outcome, reading.Words, reading.Retained = huawei.SUN2000GroupException, nil, false
			receipt.Retained = false
			point, result := evaluate([]huawei.ProviderGroupEvidence{receipt})
			if point != (HuaweiBatteryPoint{}) || result.Native != nil || result.Candidate != nil || result.Reason != roweval.ReasonNoMatch {
				t.Fatalf("unavailable group: %+v %+v", point, result)
			}
		})
	}
}

func TestHuaweiDirectionalLimitsRetainOriginalGroup(t *testing.T) {
	readAt := time.Unix(0, 100)
	for _, tc := range []struct {
		offset, watts uint16
		id            semreg.DefinitionID
		n             string
		direction     string
	}{
		{37046, 3000, "storage.limit.charge_power", "3", "charge"},
		{37048, 5000, "storage.limit.discharge_power", "5", "discharge"},
	} {
		sel := RegisterSelector{wire.HoldingRegisters, tc.offset, 2}
		a := storageInput(sel, "interface", "resource:synthetic-interface")
		row, unit, pack, ok := huaweiBatteryRow(sel)
		if !ok || unit != 0 || pack != 0 {
			t.Fatalf("limits selector %+v", sel)
		}
		key := "monitor.storage.37046"
		if tc.offset != 37046 {
			key = "monitor.storage.37048"
		}
		fact := huawei.SUN2000Fact{Key: key, Unit: "W", Availability: huawei.FactValue, Value: huawei.Decimal{Coefficient: int64(tc.watts)}, Cycle: 1}
		g := huawei.SUN2000GroupReading{Offset: tc.offset, Quantity: 2, Outcome: huawei.SUN2000GroupAnswered, Words: []uint16{0, tc.watts}, Cycle: 1}
		e := huawei.ProviderGroupEvidence{Offset: tc.offset, Quantity: 2, Outcome: huawei.SUN2000GroupAnswered, Cycle: 1, ReadAt: readAt, Generation: 7}
		evaluate := func() (HuaweiBatteryPoint, roweval.Evaluation) {
			t.Helper()
			p, result, err := evaluateHuaweiBatteryPoint(3, 7, []huawei.SUN2000Fact{fact}, []huawei.SUN2000GroupReading{g}, []huawei.ProviderGroupEvidence{e}, row, unit, pack, a)
			if err != nil {
				t.Fatal(err)
			}
			return p, result
		}
		p, got := evaluate()
		assertStorageQuantity(t, got.Candidate, tc.id, "storage.dimension.interface", "resource:synthetic-interface", "unit.watt", tc.n, 3)
		name := "interface-" + tc.direction
		native := strconv.Itoa(int(tc.watts))
		logHuaweiQuantity(t, name, native, "W", "", string(tc.id), "resource:synthetic-interface", native, a, p, got)
		fact.Retained, g.Retained, e.Retained = true, true, true
		e.Outcome, e.ExceptionCode = huawei.SUN2000GroupException, 2
		p, got = evaluate()
		if got.Candidate != nil || got.Native == nil || p.Group.ReadAt != readAt || p.ChildUnit != 3 || p.IdentifiedGeneration != 7 || p.Group.ExceptionCode != 2 {
			t.Fatalf("retained point: %+v %+v", p, got)
		}
		logHuaweiQuantity(t, name+"-retained", native, "W", "preserve-original-candidate-age", "", "", "", a, p, got)
		fact.Availability = huawei.FactUnknown
		_, got = evaluate()
		if got.Candidate != nil || got.Reason != roweval.ReasonSentinel {
			t.Fatalf("unknown became a candidate: %+v", got)
		}
	}
}

func TestHuaweiOperatingStateKeepsMatchingGroupEvidence(t *testing.T) {
	at := RegisterSelector{wire.HoldingRegisters, 37741, 1}
	row, unit, pack, ok := huaweiBatteryRow(at)
	if !ok || unit != 2 || pack != 0 {
		t.Fatalf("operating state row: %+v %d %d", row, unit, pack)
	}
	a := storageInput(at, "pack", "resource:synthetic-unit-two-pack")
	unknown := huawei.SUN2000Fact{Key: "monitor.storage.37741", Unit: "none", Availability: huawei.FactUnknown, Grade: huawei.GradeUnknown, Cycle: 4}
	reading := huawei.SUN2000GroupReading{Offset: 37740, Quantity: 3, Outcome: huawei.SUN2000GroupAnswered, Cycle: 4, Words: []uint16{17, 0xfffe, 29}}
	receipt := huawei.ProviderGroupEvidence{Offset: reading.Offset, Quantity: reading.Quantity, Outcome: reading.Outcome, Cycle: 4, ReadAt: time.Unix(0, 150), Generation: 7}
	evaluate := func(t *testing.T, fact huawei.SUN2000Fact, g huawei.SUN2000GroupReading, e huawei.ProviderGroupEvidence) (HuaweiBatteryPoint, roweval.Evaluation) {
		t.Helper()
		p, result, err := evaluateHuaweiBatteryPoint(3, 7, []huawei.SUN2000Fact{fact}, []huawei.SUN2000GroupReading{g}, []huawei.ProviderGroupEvidence{e}, row, unit, pack, a)
		if err != nil {
			t.Fatal(err)
		}
		return p, result
	}
	assertUnknown := func(t *testing.T, g huawei.SUN2000GroupReading, e huawei.ProviderGroupEvidence, wantGroup huawei.ProviderGroupEvidence, wantRaw bool) {
		t.Helper()
		p, result := evaluate(t, unknown, g, e)
		wantPoint := HuaweiBatteryPoint{ChildUnit: 3, IdentifiedGeneration: 7, StorageUnit: 2, Fact: unknown, Group: wantGroup}
		if p != wantPoint || result.Reason != roweval.ReasonSentinel || result.Candidate != nil {
			t.Errorf("unknown operating state: point=%+v, evaluation=%+v", p, result)
		}
		var wantNative *roweval.Native
		if wantRaw {
			wantNative = &roweval.Native{RowID: unknown.Key, Unit: unknown.Unit, Raw: uint64(0xfffe), Reason: roweval.ReasonSentinel, Evidence: a.Template.Evidence}
		}
		if !reflect.DeepEqual(result.Native, wantNative) {
			t.Errorf("native evidence: got %+v, want %+v", result.Native, wantNative)
		}
	}
	t.Run("answered unknown word", func(t *testing.T) {
		assertUnknown(t, reading, receipt, receipt, true)
	})
	t.Run("different cycle", func(t *testing.T) {
		g, e := reading, receipt
		g.Cycle, e.Cycle = 5, 5
		assertUnknown(t, g, e, huawei.ProviderGroupEvidence{}, false)
	})
	t.Run("different retained flag", func(t *testing.T) {
		g, e := reading, receipt
		g.Retained, e.Retained = true, true
		assertUnknown(t, g, e, huawei.ProviderGroupEvidence{}, false)
	})
	t.Run("unavailable span", func(t *testing.T) {
		g := reading
		g.Words = g.Words[:1]
		assertUnknown(t, g, receipt, receipt, false)
	})
	t.Run("non-answer", func(t *testing.T) {
		g, e := reading, receipt
		g.Outcome, g.Words, e.Outcome = huawei.SUN2000GroupException, nil, huawei.SUN2000GroupException
		assertUnknown(t, g, e, e, false)
	})
	t.Run("known state native word", func(t *testing.T) {
		fact, g := unknown, reading
		fact.Availability, fact.State, fact.Value = huawei.FactValue, "running", huawei.Decimal{Coefficient: 2}
		g.Words = []uint16{17, 2, 29}
		p, result := evaluate(t, fact, g, receipt)
		if p.Fact != fact || p.Group != receipt || result.Native == nil || result.Native.Raw != uint64(2) || result.Native.Value == nil {
			t.Fatalf("known operating state: point=%+v, evaluation=%+v", p, result)
		}
	})
}

func TestHuaweiRegisterSelectorDistinguishesUnitAndPack(t *testing.T) {
	original := RegisterSelector{wire.HoldingRegisters, 38235, 1}
	r, u, p, ok := huaweiBatteryRow(original)
	if !ok || u != 1 || p != 1 || r.binding.element != "storage.pack.voltage" {
		t.Fatalf("pack row %+v %d %d", r, u, p)
	}
	for _, change := range []struct {
		at         RegisterSelector
		unit, pack int
		matches    bool
	}{
		{RegisterSelector{wire.InputRegisters, 38235, 1}, 0, 0, false},
		{RegisterSelector{wire.HoldingRegisters, 38235, 2}, 0, 0, false},
		{RegisterSelector{wire.HoldingRegisters, 38277, 1}, 1, 2, true},
		{RegisterSelector{wire.HoldingRegisters, 38361, 1}, 2, 1, true},
	} {
		_, u, p, ok = huaweiBatteryRow(change.at)
		if ok != change.matches || u != change.unit || p != change.pack {
			t.Fatalf("selector %+v: %t %d %d", change.at, ok, u, p)
		}
	}
	_, got, err := EvaluateHuaweiBattery(huawei.ProviderChildObservation{UnitID: 3}, storageInput(original, "pack", "resource:synthetic-pack"))
	if err != nil || got.Candidate != nil || got.Native != nil {
		t.Fatalf("absent group %+v %v", got, err)
	}
}

func TestHuaweiZeroRatedCapacityRemainsUnknown(t *testing.T) {
	at := RegisterSelector{wire.HoldingRegisters, 37758, 2}
	row, unit, pack, ok := huaweiBatteryRow(at)
	if !ok || unit != 0 || pack != 0 {
		t.Fatalf("system capacity row: %+v %d %d", row, unit, pack)
	}
	a := storageInput(at, "pack", "resource:synthetic-system-pack")
	evidence := huawei.ProviderGroupEvidence{Offset: at.Offset, Quantity: at.Count, Cycle: 1, Generation: 7, Outcome: huawei.SUN2000GroupAnswered}
	fact := huawei.SUN2000Fact{Key: "monitor.storage.37758", Unit: "Wh", Availability: huawei.FactValue, Value: huawei.Decimal{Coefficient: 100}, Cycle: 1}
	reading := huawei.SUN2000GroupReading{Offset: at.Offset, Quantity: at.Count, Cycle: 1, Outcome: huawei.SUN2000GroupAnswered, Words: []uint16{0, 100}}
	evaluate := func() (HuaweiBatteryPoint, roweval.Evaluation) {
		t.Helper()
		p, result, err := evaluateHuaweiBatteryPoint(3, 7, []huawei.SUN2000Fact{fact}, []huawei.SUN2000GroupReading{reading}, []huawei.ProviderGroupEvidence{evidence}, row, unit, pack, a)
		if err != nil {
			t.Fatal(err)
		}
		return p, result
	}
	_, result := evaluate()
	assertStorageQuantity(t, result.Candidate, "storage.energy.nominal_capacity", "storage.dimension.pack", "resource:synthetic-system-pack", "unit.joule", "36", 4)
	fact.Value = huawei.Decimal{}
	reading.Words[1] = 0
	p, result := evaluate()
	if p.Fact.Key != fact.Key || p.Fact.Availability != huawei.FactUnknown || p.Group != evidence ||
		result.Candidate != nil || result.Reason != roweval.ReasonSentinel ||
		result.Native == nil || result.Native.Raw != 0 || result.Native.Unit != "Wh" || result.Native.Value != nil {
		t.Fatalf("zero capacity: point=%+v result=%+v", p, result)
	}
}

func TestHuaweiPackVoltageRetainsOriginalReceiptOnException(t *testing.T) {
	at := RegisterSelector{wire.HoldingRegisters, 38235, 1}
	row, unit, pack, ok := huaweiBatteryRow(at)
	if !ok || unit != 1 || pack != 1 {
		t.Fatalf("pack voltage row: %+v %d %d", row, unit, pack)
	}
	a := storageInput(at, "pack", "resource:synthetic-unit-one-pack-one")
	fact := huawei.SUN2000Fact{Key: "monitor.storage.38235", Unit: "V", Availability: huawei.FactValue, Value: huawei.Decimal{Coefficient: 3125, Exponent: -1}, Cycle: 4}
	reading := huawei.SUN2000GroupReading{Offset: at.Offset, Quantity: at.Count, Outcome: huawei.SUN2000GroupAnswered, Words: []uint16{3125}, Cycle: 4}
	original := huawei.ProviderGroupEvidence{Offset: at.Offset, Quantity: at.Count, Outcome: huawei.SUN2000GroupAnswered, Cycle: 4, ReadAt: time.Unix(0, 150), Generation: 7}
	evaluate := func(groups []huawei.ProviderGroupEvidence) (HuaweiBatteryPoint, roweval.Evaluation) {
		t.Helper()
		point, result, err := evaluateHuaweiBatteryPoint(3, 7, []huawei.SUN2000Fact{fact}, []huawei.SUN2000GroupReading{reading}, groups, row, unit, pack, a)
		if err != nil {
			t.Fatal(err)
		}
		return point, result
	}
	fresh, before := evaluate([]huawei.ProviderGroupEvidence{original})
	assertStorageQuantity(t, before.Candidate, "storage.pack.voltage", "storage.dimension.pack", "resource:synthetic-unit-one-pack-one", "unit.volt", "3125", -1)
	logHuaweiQuantity(t, "pack-voltage", "312.5", "V", "", "storage.pack.voltage", "resource:synthetic-unit-one-pack-one", "312.5", a, fresh, before)

	// The producer's exception receipt carries the cycle and age of the retained words.
	fact.Retained, reading.Retained = true, true
	exception := original
	exception.Outcome, exception.ExceptionCode, exception.Retained = huawei.SUN2000GroupException, 2, true
	p, retained := evaluate([]huawei.ProviderGroupEvidence{exception})
	if p.Group != exception || p.ChildUnit != 3 || p.IdentifiedGeneration != 7 || p.StorageUnit != 1 || p.Pack != 1 ||
		p.Fact != fact || retained.Candidate != nil || !reflect.DeepEqual(retained.Native, before.Native) {
		t.Fatalf("retained pack evidence: %+v %+v", p, retained)
	}
	logHuaweiQuantity(t, "pack-voltage-retained", "312.5", "V", "preserve-original-candidate-age", "", "", "", a, p, retained)
	p, absent := evaluate(nil)
	if (p != HuaweiBatteryPoint{}) || absent.Reason != roweval.ReasonNoMatch || absent.Candidate != nil || absent.Native != nil {
		t.Fatalf("absent pack evidence: %+v %+v", p, absent)
	}
	logHuaweiQuantity(t, "pack-voltage-no-reading", nil, "V", "unavailable", "", "", "", a, p, absent)
}

func logHuaweiQuantity(t *testing.T, name string, wantValue any, wantUnit, absence, key, subject, si string, input roweval.Acquired[RegisterSelector], point HuaweiBatteryPoint, got roweval.Evaluation) {
	t.Helper()
	caseID := "bb04-huawei-" + name
	if os.Getenv("MANIFEST_CASE") != caseID {
		return
	}
	var value any
	raw, unit := "", ""
	if got.Native != nil {
		raw = fmt.Sprintf("%0*x", int(input.Selector.Count)*4, got.Native.Raw)
		unit = got.Native.Unit
		if got.Native.Value != nil && got.Native.Value.Quantity != nil {
			value = comparisonDecimal(t, got.Native.Value.Quantity.Number)
		}
	} else if row, _, _, ok := huaweiBatteryRow(input.Selector); ok {
		unit = row.unit
	}
	fields := []storageComparisonField{{"native.value", wantValue, value}, {"native.unit", wantUnit, unit}}
	assertion := "native"
	switch {
	case got.Candidate != nil:
		assertion = "binding"
		fields = append(fields, comparisonBindingFields(t, got.Candidate, key, subject, si)...)
	case point.Group.Retained:
		input.Template.Quality.Assertion = semreg.AssertionKind("retained")
		fields = append(fields, storageComparisonField{"semantic.absence", absence, "preserve-original-candidate-age"})
	case got.Reason == roweval.ReasonNoMatch:
		fields = append(fields, storageComparisonField{"semantic.absence", absence, "unavailable"})
	}
	t.Logf("observed selector=%+v child-unit=%d identified-generation=%d unit=%d pack=%d group=%+v",
		input.Selector, point.ChildUnit, point.IdentifiedGeneration, point.StorageUnit, point.Pack, point.Group)
	resultFile := manifestresult.New(t, caseID, manifestresult.Specification)
	logStorageComparison(t, resultFile, caseID, "huawei-"+name, assertion, raw, input.Template, got.Candidate, fields)
}
