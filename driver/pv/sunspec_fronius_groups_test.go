package pv

import (
	"slices"
	"strings"
	"testing"

	"github.com/Project-Helianthus/helianthus-modbusreg/internal/sunspecfixture"
)

func TestFroniusBatteryVoltageAndEnergyStayOffPVInputs(t *testing.T) {
	r := sunspecfixture.Registry(t)
	mppt := sunspecfixture.ModelWords(t, r, 160, 108, map[string][]uint16{"N": {5}})
	for i, label := range []string{"MPPT 1", "MPPT 2", "MPPT 3", "StCha 4", "StDisCha 5"} {
		base := 10 + 20*i
		mppt[base] = uint16(i + 1)
		copy(mppt[base+1:], stringWords(label, 8))
		mppt[base+9], mppt[base+11] = 10+uint16(i), 200+uint16(i)
		mppt[base+10], mppt[base+13] = 100+uint16(i), 50
	}
	mppt[80], mppt[83] = 0, 0
	snapshot := chain(t, 1, sunspecfixture.CommonWords(t, r, "Fronius", "Verto", "1.30.9-1"),
		sunspecfixture.InverterWords(t, r, 113, nil), mppt,
		sunspecfixture.ModelWords(t, r, 124, 24, map[string][]uint16{"ChaSt": {3}}))
	pub := publish(t, testConfig(), Input{SunSpec: []SunSpecUnit{{Unit: 1, Snapshot: snapshot}}})
	if got := len(pub.factsOf("pv.dc.voltage")); got != 3 {
		t.Fatalf("PV input voltage facts = %d, want three", got)
	}
	tracker := pub.node(t, kindInput, "m160.o3.module-3.id-3")
	requireQuantity(t, pub, "pv.dc.voltage", string(tracker.ID), "unit.volt", "102")
	requireQuantity(t, pub, "pv.dc.current", string(tracker.ID), "unit.ampere", "12")
	requireQuantity(t, pub, "pv.dc.power", string(tracker.ID), "unit.watt", "202")
	for name, words := range map[string][]uint16{"DCV": {0}, "DCWH": {0, 0}} {
		idx := slices.IndexFunc(pub.Members, func(m Member) bool {
			return strings.HasSuffix(string(m.Key.Local), "m160.o3."+name+".4")
		})
		if idx < 0 {
			t.Fatalf("missing native point %s", name)
		}
		point := pub.Members[idx].Point
		if point.Reason != "inactive_direction" || !slices.Equal(point.Raw, words) {
			t.Fatalf("native %s = %+v, want raw inactive-direction point", name, point)
		}
	}
	for name, want := range map[string]string{"DCA": "13", "DCW": "203"} {
		idx := slices.IndexFunc(pub.Members, func(m Member) bool {
			return strings.HasSuffix(string(m.Key.Local), "m160.o3."+name+".4")
		})
		if idx < 0 || pub.Members[idx].Point.Value != want || pub.Members[idx].Point.Reason != "" {
			t.Fatalf("battery %s did not retain its independent measurement", name)
		}
	}
}
