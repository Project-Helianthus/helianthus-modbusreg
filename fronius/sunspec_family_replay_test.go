package fronius_test

import (
	"fmt"
	"reflect"
	"slices"
	"testing"

	"github.com/Project-Helianthus/helianthus-modbusreg/fronius"
	"github.com/Project-Helianthus/helianthus-modbusreg/internal/sunspecfixture"
	"github.com/Project-Helianthus/helianthus-modbusreg/sunspec"
)

func TestFroniusFamilyLayoutsRetainQualifiedInverterAndAccessoryEvidence(t *testing.T) {
	registry := sunspecfixture.Registry(t)
	for _, tc := range []struct {
		name, family      string
		integer, floating uint16
		mpptLength        uint16
		groups, pvGroups  uint16
		storage           bool
		cabinet           bool
		power             uint16
	}{
		{"Datamanager2-classic", "Symo", 103, 113, 48, 2, 2, false, false, 157},
		{"Symo-Hybrid", "Symo Hybrid", 103, 113, 48, 2, 2, true, false, 284},
		{"Symo-GEN24-ROW", "Symo GEN24", 103, 113, 48, 2, 2, false, true, 391},
		{"Primo-GEN24-ROW", "Primo GEN24", 101, 111, 48, 2, 2, false, true, 426},
		{"Symo-GEN24-ROW-storage", "Symo GEN24", 103, 113, 88, 4, 2, true, true, 563},
		{"Primo-GEN24-ROW-storage", "Primo GEN24", 101, 111, 88, 4, 2, true, true, 638},
		{"Tauro-ROW", "Tauro", 103, 113, 68, 3, 3, false, true, 741},
		{"Tauro-Eco-ROW", "Tauro Eco", 103, 113, 28, 1, 1, false, true, 852},
		{"Verto-three-MPPT-ROW", "Verto", 103, 113, 68, 3, 3, false, true, 967},
		{"Verto-four-MPPT-ROW", "Verto", 103, 113, 88, 4, 4, false, true, 1083},
		{"Verto-three-MPPT-storage-ROW", "Verto", 103, 113, 108, 5, 3, true, true, 1196},
	} {
		for _, model := range []uint16{tc.integer, tc.floating} {
			t.Run(fmt.Sprintf("%s/model-%d", tc.name, model), func(t *testing.T) {
				build := fmt.Sprintf("trial-%d-%d", model, tc.power)
				inverter, power := familyInverterWords(model, tc.power, tc.cabinet)
				mppt := familyMPPTWords(tc.mpptLength, tc.groups, tc.pvGroups, tc.power, tc.cabinet)
				blocks := [][]uint16{
					familyCommonWords(tc.family, build), inverter,
					familyBlock(120, 26), familyBlock(121, 30), familyBlock(122, 44), familyBlock(123, 24), mppt,
				}
				wantChain := []sunspec.WireKey{
					{ModelID: 1, ModelLength: 65}, {ModelID: model, ModelLength: inverter[1]},
					{ModelID: 120, ModelLength: 26}, {ModelID: 121, ModelLength: 30},
					{ModelID: 122, ModelLength: 44}, {ModelID: 123, ModelLength: 24}, {ModelID: 160, ModelLength: tc.mpptLength},
				}
				if tc.storage {
					storage := familyBlock(124, 24)
					storage[2], storage[18] = tc.power, 0xffff
					blocks = append(blocks, storage)
					wantChain = append(wantChain, sunspec.WireKey{ModelID: 124, ModelLength: 24})
				}
				wantChain = append(wantChain, sunspec.WireKey{ModelID: sunspec.EndModelID})
				snapshot := layoutSnapshot(t, registry, blocks...)
				observation := requireFroniusFamilyReplay(t, registry, snapshot, wantChain)
				capability := observation.Capability()
				topology := sunspec.TopologyThreePhase
				if model == 101 || model == 111 {
					topology = sunspec.TopologySinglePhase
				}
				if capability.Topology() != topology {
					t.Fatalf("topology = %s, want %s", capability.Topology(), topology)
				}
				requireLayoutPower(t, capability, power, model, 2)
				common, err := registry.DecodeOccurrence(snapshot.Occurrences()[0])
				if err != nil {
					t.Fatal(err)
				}
				if got, ok := common.TextFact("device.version"); !ok || got != build {
					t.Fatalf("reported build = %q, want %q", got, build)
				}
				if tc.cabinet {
					requireLayoutFact(t, capability.Facts(), "inverter.temperature.cabinet", "32.5", "C")
				} else if slices.ContainsFunc(capability.Facts(), func(f sunspec.CapabilityFact) bool {
					return f.FieldID() == "inverter.temperature.cabinet"
				}) {
					t.Fatal("unsupported cabinet temperature became a capability fact")
				}
				requireFamilyAccessories(t, registry, snapshot, tc.groups, tc.pvGroups, tc.power, tc.storage)
			})
		}
	}
}

func requireFroniusFamilyReplay(t *testing.T, registry sunspec.DecoderRegistry, snapshot sunspec.ChainSnapshot, want []sunspec.WireKey) fronius.SunSpecQualificationObservation {
	t.Helper()
	observation, err := fronius.NewSunSpecQualificationObservation(registry, snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(observation.Chain(), want) {
		t.Fatalf("qualified chain = %v, want %v", observation.Chain(), want)
	}
	replay, err := observation.Replay()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(replay.RawWords(), snapshot.RawWords()) ||
		!reflect.DeepEqual(replay.Occurrences(), snapshot.Occurrences()) ||
		!reflect.DeepEqual(replay.SourceViews(), snapshot.SourceViews()) {
		t.Fatal("qualification replay changed raw words, occurrences, or source views")
	}
	return observation
}

func requireFamilyAccessories(t *testing.T, registry sunspec.DecoderRegistry, snapshot sunspec.ChainSnapshot, groups, pvGroups, power uint16, storage bool) {
	t.Helper()
	decisions, err := fronius.EvaluateSunSpecCapabilities(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	var mppt []sunspec.CapabilityEntry
	for _, decision := range decisions {
		if decision.ProfileID() == sunspec.MPPTMonitoringCapabilityID && decision.Admitted() {
			mppt = append(mppt, decision.RepeatedEntries()...)
		}
	}
	if len(mppt) != int(groups) {
		t.Fatalf("decoded Model 160 repetitions = %d, want %d", len(mppt), groups)
	}
	for i, entry := range mppt {
		role := "pv"
		if uint16(i) >= pvGroups {
			role = "storage"
		}
		_, gotRole, reported := fronius.SunSpecMPPTIdentity(entry)
		if gotRole != role || !reported {
			t.Fatalf("Model 160 group %d role = %q, want %q", i+1, gotRole, role)
		}
		requireLayoutFact(t, entry.Facts, "mppt.module.dc_power", fmt.Sprint((int(power)+7*i)*10), "W")
	}
	if got := snapshot.ByModelID(124); storage {
		if len(got) != 1 {
			t.Fatalf("Model 124 occurrences = %d, want 1", len(got))
		}
		decoded, err := registry.DecodeOccurrence(got[0])
		if err != nil {
			t.Fatal(err)
		}
		fact, ok := decoded.Fact("storage.control.max_charge_power")
		n, valid := fact.Value.Decimal()
		if !ok || !valid || n != (sunspec.Decimal{Coefficient: int64(power), Exponent: -1}) || fact.Unit != "W" {
			t.Fatalf("Model 124 maximum charge power = %+v %s", n, fact.Unit)
		}
	} else if len(got) != 0 {
		t.Fatal("unexpected storage model in the no-storage replay")
	}
}

func familyBlock(id, length uint16) []uint16 {
	words := make([]uint16, int(length)+2)
	words[0], words[1] = id, length
	return words
}

func familyCommonWords(family, build string) []uint16 {
	block := familyBlock(1, 65)
	copy(block[2:18], sunspecfixture.StringWords("Fronius", 16))
	copy(block[18:34], sunspecfixture.StringWords(family, 16))
	copy(block[42:50], sunspecfixture.StringWords(build, 8))
	copy(block[50:66], sunspecfixture.StringWords("synthetic", 16))
	return block
}

func familyInverterWords(model, power uint16, cabinet bool) ([]uint16, string) {
	single := model == 101 || model == 111
	if model < 110 {
		block := familyBlock(model, 50)
		block[2], block[3], block[4], block[5], block[6] = 87, 21, 28, 38, 0xffff
		block[10], block[11], block[12], block[13] = 2312, 2274, 2297, 0xffff
		if single {
			block[2], block[4], block[5], block[11], block[12] = block[3], 0xffff, 0xffff, 0xffff, 0xffff
		}
		block[14], block[15], block[16], block[17] = power, 1, 5017, 0xfffe
		block[25], block[33], block[34], block[35], block[36], block[37], block[38] = 476, 0x8000, 0x8000, 0x8000, 0x8000, 0x8000, 4
		if cabinet {
			block[33], block[37] = 325, 0xffff
		}
		return block, fmt.Sprint(int(power) * 10)
	}
	block := familyBlock(model, 60)
	p := float32(power)*10 + 0.5
	for offset, value := range map[int]float32{2: 8.75, 4: 2.25, 6: 2.75, 8: 3.75, 16: 231.25, 18: 227.5, 20: 229.75, 22: p, 24: 50.25, 32: 532.5} {
		copy(block[offset:], sunspecfixture.Float32Words(value))
	}
	if single {
		copy(block[2:4], block[4:6])
		for _, offset := range []int{6, 8, 18, 20} {
			block[offset] = 0x7fc0
		}
	}
	block[40], block[42], block[44], block[46], block[48] = 0x7fc0, 0x7fc0, 0x7fc0, 0x7fc0, 4
	if cabinet {
		copy(block[40:42], sunspecfixture.Float32Words(32.5))
	}
	return block, fmt.Sprint(p)
}

func familyMPPTWords(length, groups, pvGroups, power uint16, mpptLabel bool) []uint16 {
	words := familyBlock(160, length)
	words[4], words[8] = 1, groups
	for i := uint16(0); i < groups; i++ {
		offset := 10 + 20*int(i)
		id := i + 1
		label := fmt.Sprintf("String %d", id)
		if mpptLabel {
			label = fmt.Sprintf("MPPT %d", id)
		}
		if id == pvGroups+1 {
			label = fmt.Sprintf("StCha %d", id)
		}
		if id == pvGroups+2 {
			label = fmt.Sprintf("StDisCha %d", id)
		}
		words[offset], words[offset+11] = id, power+7*i
		copy(words[offset+1:offset+9], sunspecfixture.StringWords(label, 8))
	}
	return words
}
