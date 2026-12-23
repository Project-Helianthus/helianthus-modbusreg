package storage

import (
	"context"
	"slices"
	"testing"

	"github.com/Project-Helianthus/helianthus-modbusreg/growatt"
	"github.com/Project-Helianthus/helianthus-modbusreg/sunspec"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
)

const (
	elementWarning    semreg.DefinitionID = "storage.status.warning"
	elementProtection semreg.DefinitionID = "storage.status.protection"
)

// statusWith is the fixture status with the two condition words replaced.
func statusWith(t *testing.T, f fixture, warning, extension uint16) growatt.BMSTypedReadOnlyStatus {
	t.Helper()
	windows := f.windowsFor(2)
	for _, w := range windows {
		switch w.Offset {
		case 0x000d:
			w.Words[0x0022-0x000d] = warning
		case 0x0100:
			w.Words[0x0108-0x0100] = extension
		}
	}
	replaced := f
	replaced.Template = windows
	return replaced.status(t, 2)
}

func requireCondition(t *testing.T, k *kernel, element semreg.DefinitionID, token string) {
	t.Helper()
	got := factsOf(k, element)
	if token == "" {
		if len(got) != 0 {
			t.Errorf("%s stated: %s", element, symbolOf(t, got[0]))
		}
		return
	}
	if len(got) != 1 || symbolOf(t, got[0]) != string(element)+"."+token || got[0].Key.Dimensions[0].ID != dimPack {
		t.Errorf("%s: %d facts, want %s", element, len(got), token)
	}
}

func TestGrowattWarningAndProtectionBits(t *testing.T) {
	type words struct {
		name               string
		warning, extension uint16
		warns, protects    string
	}
	cases := []words{
		{"all clear", 0, 0, "clear", "clear"},
		{"ternary chemistry", 0x4000, 0, "clear", "clear"},
		{"titanate chemistry", 0x8000, 0, "clear", "clear"},
		{"titanate voltage bit", 0x8001, 0, "", "clear"},
		{"titanate later warning", 0x8010, 0, "present", "clear"},
		{"reserved chemistry", 0xc000, 0, "", "clear"},
		{"mosfet warning", 0, 1 << 10, "present", ""},
		{"mosfet protection", 0, 1 << 9, "", "active"},
		{"warning and protection", 1, 1 << 9, "present", "active"},
		{"both bits of the extension word", 0, 1<<9 | 1<<10, "present", "active"},
		{"fault bit", 0, 1, "", ""},
		{"reserved extension bit", 0, 1 << 11, "", ""},
		{"warning beside a fault", 1 << 13, 1 << 8, "present", ""},
	}
	for bit := range 14 {
		cases = append(cases, words{"warning bit " + itoa(uint16(bit)), 1 << bit, 0, "present", "clear"})
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := loadFixture(t)
			s := f.session()
			p := newPublisher(t, f.config(), s, f.packAllocator(t))
			obs := GrowattObservation{Status: statusWith(t, f, c.warning, c.extension), Receipt: f.receipt(1)}
			if err := p.PublishGrowatt(context.Background(), obs); err != nil {
				t.Fatal(err)
			}
			requireCondition(t, s.k, elementWarning, c.warns)
			requireCondition(t, s.k, elementProtection, c.protects)
			if len(factsOf(s.k, "storage.status.alarm")) != 0 {
				t.Error("an alarm value was published")
			}
		})
	}
}

func TestGrowattUnreadConditionWordStatesNoClear(t *testing.T) {
	without := func(status growatt.BMSTypedReadOnlyStatus, offset uint16) growatt.BMSTypedReadOnlyStatus {
		status.StatusWords.Conditions = slices.DeleteFunc(slices.Clone(status.StatusWords.Conditions), func(bit growatt.BMSNamedBit) bool {
			return bit.Offset == offset
		})
		return status
	}
	for _, c := range []struct {
		name            string
		warning         uint16
		missing         uint16
		warns, protects string
	}{
		{"extension word missing", 0, 0x0108, "", ""},
		{"warning word missing", 0, 0x0022, "", "clear"},
		{"set bit of the word that was read", 1, 0x0108, "present", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := loadFixture(t)
			s := f.session()
			p := newPublisher(t, f.config(), s, f.packAllocator(t))
			read := GrowattObservation{Status: statusWith(t, f, 0, 0), Receipt: f.receipt(1)}
			if err := p.PublishGrowatt(context.Background(), read); err != nil {
				t.Fatal(err)
			}
			obs := GrowattObservation{Status: without(statusWith(t, f, c.warning, 0), c.missing), Receipt: f.receipt(2)}
			if err := p.PublishGrowatt(context.Background(), obs); err != nil {
				t.Fatal(err)
			}
			// The clear of the earlier reading is taken away with it.
			requireCondition(t, s.k, elementWarning, c.warns)
			requireCondition(t, s.k, elementProtection, c.protects)
		})
	}
}

// onResource is the quantity facts of one element by the slot of their subject.
func onResource(t *testing.T, k *kernel, element semreg.DefinitionID) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, c := range factsOf(k, element) {
		node, ok := k.resources[semreg.ResourceID(*c.Key.Dimensions[0].Value.Text)]
		if !ok || node.Anchor.Slot == nil {
			t.Fatalf("%s names no published resource", element)
		}
		coefficient, exponent, _ := quantityOf(t, c)
		value := decimalRat(semreg.Decimal{Coefficient: coefficient, Exponent10: exponent}).FloatString(3)
		if _, seen := out[*node.Anchor.Slot]; seen {
			t.Fatalf("%s stated twice on %s", element, *node.Anchor.Slot)
		}
		out[*node.Anchor.Slot] = value
	}
	return out
}

func requireOn(t *testing.T, k *kernel, element semreg.DefinitionID, want map[string]string) {
	t.Helper()
	got := onResource(t, k, element)
	if len(got) != len(want) {
		t.Errorf("%s = %v, want %v", element, got, want)
		return
	}
	for slot, value := range want {
		if got[slot] != value {
			t.Errorf("%s = %v, want %v", element, got, want)
		}
	}
}

// port714 is one port record: type, DCA, DCV, DCW, injected, absorbed and Tmp.
func port714(typ uint16) []uint16 {
	words := model714(0, 0, []portEnergy{{typ, 10, 40}})
	const base = 20
	words[base+10], words[base+11], words[base+12], words[base+21] = 0xfff6, 400, 0xf060, 25
	return words
}

func TestSunSpecOnlyAStoragePortPublishesStorageValues(t *testing.T) {
	elements := []semreg.DefinitionID{"storage.pack.current", "storage.pack.voltage", "storage.pack.power", "storage.temperature.pack",
		"storage.energy.charged", "storage.energy.discharged"}
	for _, typ := range []uint16{0, 1, 2, 3, 4, 5, 6, 7, 0xffff} {
		t.Run(itoa(typ), func(t *testing.T) {
			p, s := publishChain(t, sunspec.ModelsRevisionV2, port714(typ))
			for _, element := range elements {
				want := 0
				if typ == 1 {
					want = 1
				}
				if got := len(factsOf(s.k, element)); got != want {
					t.Fatalf("type %d: %d facts of %s", typ, got, element)
				}
			}
			untyped := 0
			for _, u := range p.Unknown() {
				if u.Reason == reasonPortTypeUnstated {
					untyped++
				}
			}
			if (typ > 6) != (untyped == 2) || typ <= 6 && untyped != 0 {
				t.Fatalf("type %d: %d withheld energy elements", typ, untyped)
			}
		})
	}
}

// Each storage port is a pack of its own, named by the segment's pack and the
// port number.
func TestSunSpecStoragePortsAreSeparatePacks(t *testing.T) {
	ports := model714(0, 0, []portEnergy{{1, 10, 40}, {0, 1, 2}, {1, 25, 70}})
	p, s := publishChain(t, sunspec.ModelsRevisionV2, ports)
	requireOn(t, s.k, "storage.energy.discharged", map[string]string{"battery-a/pack-1-port-1": "36000.000", "battery-a/pack-1-port-3": "90000.000"})
	requireOn(t, s.k, "storage.energy.charged", map[string]string{"battery-a/pack-1-port-1": "144000.000", "battery-a/pack-1-port-3": "252000.000"})
	if len(p.Unknown()) != 0 {
		t.Fatalf("withheld %+v", p.Unknown())
	}
}

func TestSunSpecModelPrecedenceStatesOneElementOnce(t *testing.T) {
	build := func(r sunspec.DecoderRegistry, soc713 uint16) [][]uint16 {
		return [][]uint16{
			block(t, r, 802, 62, batteryRevision, map[string][]uint16{
				batteryField(802, "SoC"): {777}, batteryField(802, "SoC") + "#sf": {0xffff},
				batteryField(802, "WHRtg"): {20}, batteryField(802, "WHRtg") + "#sf": {3},
			}),
			block(t, r, 713, 7, batteryRevision, map[string][]uint16{
				batteryField(713, "WHRtg"): {10}, batteryField(713, "WHRtg") + "#sf": {3},
				batteryField(713, "SoC"): {soc713}, batteryField(713, "SoC") + "#sf": {0xffff},
			}),
		}
	}
	r := sunRegistry(t, batteryRevision)
	s := newSession("asset:sunspec-p", "source-p", "epoch-1", 1)
	p := newPublisher(t, sunConfig(), s, nil)
	publish := func(n int, soc713 uint16) {
		t.Helper()
		blocks := append([][]uint16{commonBlock(t, r, batteryRevision)}, build(r, soc713)...)
		obs := SunSpecObservation{Decisions: decisions(t, chain(t, batteryRevision, r.DecoderKeys(), blocks...)), Receipt: receipt(n)}
		if err := p.PublishSunSpec(context.Background(), obs); err != nil {
			t.Fatal(err)
		}
	}
	publish(1, 600)
	// Model 713 supplies both, although model 802 precedes it in the chain.
	requireQuantity(t, s.k, "storage.state.soc", "6", -1, unitRatio)
	requireQuantity(t, s.k, "storage.energy.nominal_capacity", "36", 6, unitJoule)
	// Model 713 states no state of charge: model 802 supplies it.
	publish(2, 0xffff)
	requireQuantity(t, s.k, "storage.state.soc", "777", -3, unitRatio)
	requireQuantity(t, s.k, "storage.energy.nominal_capacity", "36", 6, unitJoule)
}

func TestSunSpecModel802PrecedesModel124(t *testing.T) {
	r := sunRegistry(t, batteryRevision)
	controls := make([]uint16, 26)
	controls[0], controls[1] = 124, 24
	first := sunRegistry(t, sunspec.ModelsRevisionV1)
	copy(controls, controlsBlock(t, first, 500, 400))
	_, s := publishChain(t, batteryRevision, controls, base802(t, r))
	requireQuantity(t, s.k, "storage.pack.voltage", "512", 0, unitVolt)
	requireQuantity(t, s.k, "storage.state.soc", "777", -3, unitRatio)
}

// module805Cells names the module and the cells of its highest and lowest
// voltage and temperature.
func module805Cells(t *testing.T, r sunspec.DecoderRegistry, str, mod, vmax, vmin, tmax, tmin uint16) []uint16 {
	f := func(name string) string { return batteryField(805, name) }
	return block(t, r, 805, 42, batteryRevision, map[string][]uint16{
		f("StrIdx"): {str}, f("ModIdx"): {mod},
		f("CellVMax"): {3310}, f("CellVMax") + "#sf": {0xfffd}, f("CellVMaxCell"): {vmax},
		f("CellVMin"): {3290}, f("CellVMinCell"): {vmin},
		f("CellTmpMax"): {31}, f("CellTmpMaxCell"): {tmax},
		f("CellTmpMin"): {19}, f("CellTmpMinCell"): {tmin},
	})
}

func TestSunSpecModuleCellsAreNamedByStringModuleAndCell(t *testing.T) {
	r := sunRegistry(t, batteryRevision)
	// The first module varies nothing; each further one varies one of string,
	// module and cell.
	_, s := publishChain(t, batteryRevision,
		module805Cells(t, r, 1, 1, 3, 4, 5, 6),
		module805Cells(t, r, 2, 1, 3, 4, 5, 6),
		module805Cells(t, r, 1, 2, 3, 4, 5, 6),
		module805Cells(t, r, 1, 3, 7, 8, 9, 9))
	requireOn(t, s.k, "storage.cell.voltage_maximum", map[string]string{
		"string-1.module-1.cell-3": "3.310", "string-2.module-1.cell-3": "3.310", "string-1.module-2.cell-3": "3.310", "string-1.module-3.cell-7": "3.310"})
	requireOn(t, s.k, "storage.cell.voltage_minimum", map[string]string{
		"string-1.module-1.cell-4": "3.290", "string-2.module-1.cell-4": "3.290", "string-1.module-2.cell-4": "3.290", "string-1.module-3.cell-8": "3.290"})
	// The highest and lowest temperature of one cell are one fact of it.
	requireOn(t, s.k, "storage.temperature.cell", map[string]string{
		"string-1.module-1.cell-5": "304.150", "string-1.module-1.cell-6": "292.150",
		"string-2.module-1.cell-5": "304.150", "string-2.module-1.cell-6": "292.150",
		"string-1.module-2.cell-5": "304.150", "string-1.module-2.cell-6": "292.150",
		"string-1.module-3.cell-9": "304.150"})
}

// A cell that stops being the highest one loses the value; a module without a
// string number names no cell.
func TestSunSpecMovedCellValueIsWithdrawn(t *testing.T) {
	r := sunRegistry(t, batteryRevision)
	s := newSession("asset:sunspec-m", "source-m", "epoch-1", 1)
	p := newPublisher(t, sunConfig(), s, nil)
	publish := func(n int, module []uint16) {
		t.Helper()
		snap := chain(t, batteryRevision, r.DecoderKeys(), commonBlock(t, r, batteryRevision), module)
		if err := p.PublishSunSpec(context.Background(), SunSpecObservation{Decisions: decisions(t, snap), Receipt: receipt(n)}); err != nil {
			t.Fatal(err)
		}
	}
	publish(1, module805Cells(t, r, 1, 1, 3, 4, 5, 6))
	publish(2, module805Cells(t, r, 1, 1, 7, 4, 5, 6))
	requireOn(t, s.k, "storage.cell.voltage_maximum", map[string]string{"string-1.module-1.cell-7": "3.310"})
	publish(3, module805Cells(t, r, 0xffff, 1, 7, 4, 5, 6))
	for _, element := range []semreg.DefinitionID{"storage.cell.voltage_maximum", "storage.cell.voltage_minimum", "storage.temperature.cell"} {
		requireOn(t, s.k, element, nil)
	}
}
