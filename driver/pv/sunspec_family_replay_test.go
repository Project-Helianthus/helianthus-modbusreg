package pv

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/Project-Helianthus/helianthus-modbusreg/internal/sunspecfixture"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func TestFroniusVertoStoragePublishesThreePVInputsAndKeepsBatteryGroupsNative(t *testing.T) {
	reg := sunspecfixture.Registry(t)
	inverter := sunspecfixture.InverterWords(t, reg, 103, map[string][]uint16{"W": {284}, "W_SF": {1}})
	mppt := zeros(160, 108)
	mppt[4], mppt[8] = 0xffff, 5
	readings := []uint16{4263, 5184, 3775, 1076, 2197}
	for i, label := range []string{"MPPT 1", "MPPT 2", "MPPT 3", "StCha 4", "StDisCha 5"} {
		offset := 10 + i*20
		mppt[offset], mppt[offset+11] = uint16(i+1), readings[i]
		copy(mppt[offset+1:offset+9], stringWords(label, 8))
	}
	storage := zeros(124, 24)
	storage[2], storage[18] = 183, 1
	snapshot := chain(t, 1, sunspecfixture.CommonWords(t, reg, "Fronius", "Verto", "read-trial-v"),
		inverter, zeros(120, 26), zeros(121, 30), zeros(122, 44), zeros(123, 24), mppt, storage)
	p := testPublisher(t, testConfig())
	pub, err := p.Publish(Input{Template: template(), SunSpec: []SunSpecUnit{{Unit: 1, Snapshot: snapshot}}})
	if err != nil {
		t.Fatal(err)
	}
	requireQuantity(t, pub, "pv.ac.aggregate_active_power", string(pub.inverters()[0].Ref.ID), "unit.watt", "2840")
	if got := len(pub.factsOf("pv.dc.power")); got != 3 {
		t.Fatalf("published %d distinct PV powers, want 3", got)
	}
	for i, value := range []string{"426.3", "518.4", "377.5"} {
		slot := fmt.Sprintf("m160.o7.module-%d.id-%d", i+1, i+1)
		requireQuantity(t, pub, "pv.dc.power", string(pub.node(t, kindInput, slot).ID), "unit.watt", value)
	}

	native := newFakeRegistry()
	if err := p.Register(native, pub); err != nil {
		t.Fatal(err)
	}
	for i, value := range []string{"107.6", "219.7"} {
		repetition := i + 4
		member := fmt.Sprintf("m160.o7.DCW.%d", repetition)
		point := readFroniusLayoutPoint(t, native, member)
		if point.Model != 160 || point.Ordinal != 7 || point.Name != fmt.Sprintf("DCW.%d", repetition) || point.Unit != "W" ||
			point.Value != value || !slices.Equal(point.Raw, []uint16{readings[repetition-1]}) {
			t.Fatalf("battery group %d native point = %+v", repetition, point)
		}
	}
	point := readFroniusLayoutPoint(t, native, "m124.o8.WChaMax")
	if point.Model != 124 || point.Value != "1830" || point.Unit != "W" {
		t.Fatalf("Model 124 maximum charge power = %+v", point)
	}
}

func TestRegionalPublicationRequiresObservedDERMeasurements(t *testing.T) {
	reg := sunspecfixture.Registry(t)
	common := sunspecfixture.CommonWords(t, reg, "Fronius", "Primo GEN24", "regional-trial")
	inverter := inverterBlock(t, 111, floatValues(111, map[string][]uint16{
		"inverter.ac.power.active": sunspecfixture.Float32Words(2139.5),
	}))
	opaque := zeros(704, 65)
	opaque[66] = 0x1120
	for _, tc := range []struct {
		name      string
		blocks    [][]uint16
		wantPower []semreg.Decimal
	}{
		{"ROW", [][]uint16{common, inverter}, []semreg.Decimal{{Coefficient: "21395", Exponent10: -1}}},
		{"US", [][]uint16{common, inverter, primoPublication701(), opaque}, []semreg.Decimal{{Coefficient: "2077"}, {Coefficient: "21395", Exponent10: -1}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := testPublisher(t, testConfig())
			snapshot := chain(t, 1, tc.blocks...)
			pub, err := p.Publish(Input{Template: template(), SunSpec: []SunSpecUnit{{Unit: 1, Snapshot: snapshot}}})
			if err != nil {
				t.Fatal(err)
			}
			native := newFakeRegistry()
			if err := p.Register(native, pub); err != nil {
				t.Fatal(err)
			}
			var gotPower []semreg.Decimal
			for _, fact := range pub.factsOf("pv.ac.aggregate_active_power") {
				if fact.Native.Unit != "W" || fact.Candidate.Value.Quantity.Unit != "unit.watt" {
					t.Fatalf("published active power has wrong units: %+v", fact)
				}
				gotPower = append(gotPower, fact.Candidate.Value.Quantity.Number)
			}
			for _, power := range tc.wantPower {
				if !slices.Contains(gotPower, power) {
					t.Fatalf("published power = %v W, missing %+v", gotPower, power)
				}
			}
			if len(gotPower) != len(tc.wantPower) {
				t.Fatalf("published power = %v W, want %v", gotPower, tc.wantPower)
			}
			for _, member := range pub.Members {
				if tc.name == "ROW" && member.Point.Model >= 700 {
					t.Fatalf("ROW replay exposed unobserved Model %d", member.Point.Model)
				}
				if member.Point.Model == 704 && member.Point.Name != "raw" {
					t.Fatalf("opaque Model 704 exposed decoded member %+v", member)
				}
			}
			if tc.name == "US" {
				point := readFroniusLayoutPoint(t, native, "m701.o3.W")
				if point.Model != 701 || point.Ordinal != 3 || point.Value != "2077" || point.Unit != "W" ||
					!slices.Equal(point.Raw, []uint16{2077}) {
					t.Fatalf("published Model 701 W = %+v", point)
				}
				point = readFroniusLayoutPoint(t, native, "m704.o4.raw")
				if point.Model != 704 || point.Ordinal != 4 || point.Name != "raw" ||
					point.Validity != "undecoded" || !slices.Equal(point.Raw, opaque) {
					t.Fatalf("published Model 704 opaque evidence = %+v", point)
				}
				for _, fact := range pub.Facts {
					if strings.Contains(fact.Path, ".m704.") {
						t.Fatalf("opaque Model 704 supplied a semantic fact: %s", fact.Path)
					}
				}
				pub.absent(t, "pv.ac.active_power")
			}
		})
	}
}

func primoPublication701() []uint16 {
	block := zeros(701, 153)
	block[2], block[3], block[10] = 1, 1, 2077
	block[41], block[64], block[87] = 0x8000, 0x8000, 0x8000
	return block
}

func readFroniusLayoutPoint(t *testing.T, native *fakeRegistry, local string) Point {
	t.Helper()
	node := native.nodes["unit-1.segment-1"]
	reader := native.readers[driver.MemberID(local)+"@"+driver.MemberID(node.ID)]
	if reader == nil {
		t.Fatalf("missing native member %s", local)
	}
	raw, err := reader(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var point Point
	if err := json.Unmarshal(raw, &point); err != nil {
		t.Fatal(err)
	}
	return point
}
