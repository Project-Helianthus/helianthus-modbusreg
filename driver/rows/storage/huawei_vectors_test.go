package storage

import (
	"testing"
	"time"

	wire "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-modbusreg/huawei"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/roweval"
)

func TestHuaweiDirectionalLimitsRetainOriginalGroup(t *testing.T) {
	readAt := time.Unix(0, 100)
	for _, tc := range []struct {
		offset, watts uint16
		id            semreg.DefinitionID
		n             string
	}{
		{37046, 3000, "storage.limit.charge_power", "3"},
		{37048, 5000, "storage.limit.discharge_power", "5"},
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
		_, got := evaluate()
		assertStorageQuantity(t, got.Candidate, tc.id, "storage.dimension.interface", "resource:synthetic-interface", "unit.watt", tc.n, 3)
		fact.Retained, g.Retained, e.Retained = true, true, true
		e.Outcome, e.ExceptionCode = huawei.SUN2000GroupException, 2
		p, got := evaluate()
		if got.Candidate != nil || got.Native == nil || p.Group.ReadAt != readAt || p.ChildUnit != 3 || p.IdentifiedGeneration != 7 || p.Group.ExceptionCode != 2 {
			t.Fatalf("retained point: %+v %+v", p, got)
		}
		fact.Availability = huawei.FactUnknown
		_, got = evaluate()
		if got.Candidate != nil || got.Reason != roweval.ReasonSentinel {
			t.Fatalf("unknown became a candidate: %+v", got)
		}
	}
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
