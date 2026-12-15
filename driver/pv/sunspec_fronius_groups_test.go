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

func TestFroniusBatteryCounterZeroPublication(t *testing.T) {
	r := sunspecfixture.Registry(t)
	mppt := sunspecfixture.ModelWords(t, r, 160, 88, map[string][]uint16{"N": {4}, "DCWH_SF": {0xffff}})
	for i, label := range []string{"MPPT 1", "MPPT 2", "StCha 3", "StDisCha 4"} {
		base := 10 + 20*i
		mppt[base] = uint16(i + 1)
		copy(mppt[base+1:], stringWords(label, 8))
	}
	mppt[62], mppt[63] = 0, 0
	mppt[82], mppt[83] = 0, 90
	mppt[22], mppt[23] = 0, 0

	for _, test := range []struct {
		name      string
		firmware  string
		direction uint16
		value     string
		state     string
		reason    string
	}{
		{name: "continuous", firmware: "1.31.0-1", direction: 3, value: "0", state: "qualified"},
		{name: "inactive_direction", firmware: "1.30.9-1", direction: 3, reason: "inactive_direction"},
		{name: "unknown_software", direction: 3, reason: "unknown_software"},
		{name: "unknown_direction", firmware: "1.31.0-1", direction: 0, reason: "unknown_direction"},
	} {
		t.Run(test.name, func(t *testing.T) {
			snapshot := chain(t, 1, sunspecfixture.CommonWords(t, r, "Fronius", "GEN24", test.firmware),
				sunspecfixture.InverterWords(t, r, 103, nil), mppt,
				sunspecfixture.ModelWords(t, r, 124, 24, map[string][]uint16{"ChaSt": {test.direction}}))
			publisher := testPublisher(t, testConfig())
			pub, err := publisher.Publish(Input{Template: template(), SunSpec: []SunSpecUnit{{Unit: 1, Snapshot: snapshot}}})
			if err != nil {
				t.Fatal(err)
			}
			native := newFakeRegistry()
			if err := publisher.Register(native, pub); err != nil {
				t.Fatal(err)
			}
			point := readFroniusLayoutPoint(t, native, "m160.o3.DCWH.3")
			if point.Value != test.value || point.State != test.state || point.Reason != test.reason ||
				point.Validity != "not_accumulated" || !slices.Equal(point.Raw, []uint16{0, 0}) ||
				point.Model != 160 || point.Ordinal != 3 || point.Name != "DCWH.3" ||
				point.Field != "mppt.module.dc_energy" || point.Unit != "Wh" {
				t.Fatalf("native counter = %+v, want value=%q state=%q reason=%q with original wire evidence", point, test.value, test.state, test.reason)
			}
			tracker := readFroniusLayoutPoint(t, native, "m160.o3.DCWH.1")
			if tracker.Value != "" || tracker.State != "" || tracker.Reason != "" ||
				tracker.Validity != "not_accumulated" || !slices.Equal(tracker.Raw, []uint16{0, 0}) {
				t.Fatalf("unrelated tracker counter = %+v, want unqualified wire zero", tracker)
			}
			otherDirection := readFroniusLayoutPoint(t, native, "m160.o3.DCWH.4")
			if otherDirection.Value != "9" || otherDirection.Validity != "valid" ||
				!slices.Equal(otherDirection.Raw, []uint16{0, 90}) {
				t.Fatalf("other direction counter = %+v, want original scaled value", otherDirection)
			}
		})
	}
}
