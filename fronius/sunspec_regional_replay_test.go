package fronius_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	modbusreg "github.com/Project-Helianthus/helianthus-modbusreg"
	"github.com/Project-Helianthus/helianthus-modbusreg/fronius"
	"github.com/Project-Helianthus/helianthus-modbusreg/internal/sunspecfixture"
	"github.com/Project-Helianthus/helianthus-modbusreg/sunspec"
)

func TestRegionalLayoutsKeepDERMeasurementsAndOpaqueBlocksSeparate(t *testing.T) {
	for _, model := range []uint16{101, 111} {
		for _, us := range []bool{false, true} {
			region := "ROW"
			if us {
				region = "US"
			}
			t.Run(fmt.Sprintf("%s/model-%d", region, model), func(t *testing.T) {
				image, blocks := primoRegionalWords(model, us)
				snapshot := walkPrimoRegionalImage(t, image, model)
				if !slices.Equal(snapshot.RawWords(), image) {
					t.Fatal("terminal snapshot lost register words")
				}
				decisions, err := fronius.EvaluateSunSpecCapabilities(snapshot)
				if err != nil {
					t.Fatal(err)
				}
				var legacy, der int
				for _, decision := range decisions {
					source, ok := decision.SourceOccurrence()
					if !ok || !decision.Admitted() {
						continue
					}
					switch decision.ProfileID() {
					case sunspec.InverterMonitoringCapabilityID:
						legacy++
						_, want := familyInverterWords(model, 271, true)
						requireLayoutPower(t, decision, want, model, 2)
					case sunspec.DERMeasurementCapabilityID:
						der++
						requireLayoutPower(t, decision, "2731", 701, 9)
						requireLayoutFact(t, decision.Facts(), "inverter.ac.frequency", "59.97", "Hz")
					}
					if source.ModelID() >= 704 && source.ModelID() <= 712 {
						t.Fatalf("opaque Model %d produced an admitted capability", source.ModelID())
					}
				}
				wantDER := 0
				if us {
					wantDER = 1
				}
				if legacy != 1 || der != wantDER || len(snapshot.ByModelID(701)) != wantDER {
					t.Fatalf("monitoring sources: legacy=%d DER=%d, want 1 and %d", legacy, der, wantDER)
				}

				occurrences := snapshot.Occurrences()
				if len(occurrences) != len(blocks) {
					t.Fatalf("occurrences = %d, want %d", len(occurrences), len(blocks))
				}
				offset := sunspecfixture.Base + 2
				for i, block := range blocks {
					occ := occurrences[i]
					if occ.Ordinal != uint32(i+1) || occ.HeaderOffset != offset || occ.PayloadOffset != offset+2 || !slices.Equal(occ.Words(), block) {
						t.Fatalf("Model %d lost ordered wire evidence at offset %d", block[0], offset)
					}
					offset += uint16(len(block))
					if block[0] >= 704 && block[0] <= 712 {
						requireOpaquePrimoOccurrence(t, snapshot, occ, block)
					}
				}
				if us {
					requirePrimo701Decode(t, snapshot)
					requirePrimoStoragePlaceholder(t, snapshot)
					if _, ok := occurrences[len(occurrences)-1].DecoderKey(); !ok || occurrences[len(occurrences)-1].ModelID() != 713 {
						t.Fatal("walk did not reach the decoded Model 713 after opaque DER blocks")
					}
				}
			})
		}
	}
}

func TestUSLayoutQualifiesAndReplaysMixedRevisionMeasurements(t *testing.T) {
	full, blocks := primoRegionalWords(111, true)
	for _, tc := range []struct {
		name  string
		image []uint16
	}{
		{"full", full},
		{"mixed-revision-excerpt", primoImage([][]uint16{blocks[0], blocks[1], blocks[8], blocks[11]})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snapshot := walkPrimoRegionalImage(t, tc.image, 111)
			observation, err := fronius.NewSunSpecQualificationObservation(sunspecfixture.Registry(t), snapshot)
			if err != nil {
				t.Fatalf("qualification rejected %d words with both legacy and DER decoders: %v", len(tc.image), err)
			}
			replay, err := observation.Replay()
			if err != nil || !slices.Equal(replay.RawWords(), tc.image) {
				t.Fatalf("qualification replay did not preserve the regional image: %v", err)
			}
		})
	}
}

func TestFroniusFamilyObservationHasSeparateWordLimit(t *testing.T) {
	_, blocks := primoRegionalWords(111, true)
	legacy := blocks[:2]
	registry := sunspecfixture.Registry(t)
	for _, td := range []struct {
		blocks       [][]uint16
		words        int
		phaseOne     bool
		familyAccept bool
	}{
		{legacy, 512, true, true},
		{legacy, 513, false, true},
		{blocks, 2048, false, true},
		{blocks, 2049, false, false},
	} {
		t.Run(fmt.Sprint(td.words), func(t *testing.T) {
			// A structurally valid extension supplies the boundary words.
			padding := td.words - len(primoImage(td.blocks)) - 2
			image := primoImage(append(slices.Clone(td.blocks), familyBlock(65000, uint16(padding))))
			snapshot := walkPrimoRegionalImage(t, image, 111)
			if _, _, err := sunspec.ValidateObservationSnapshot(snapshot); (err == nil) != td.phaseOne || err != nil && !strings.Contains(err.Error(), "bounds are invalid") {
				t.Fatalf("Phase One validation at %d words = %v, want accepted=%t", td.words, err, td.phaseOne)
			}
			observation, err := fronius.NewSunSpecQualificationObservation(registry, snapshot)
			if td.familyAccept {
				if err != nil || !slices.Equal(observation.RawWords(), image) {
					t.Fatalf("Fronius rejected the boundary image: %v", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), "bounds are invalid") {
				t.Fatalf("Fronius did not enforce the family bound: %v", err)
			}
		})
	}
}

func TestFroniusMixedRevisionQualificationRejectsInconsistentEvidence(t *testing.T) {
	_, blocks := primoRegionalWords(111, true)
	excerpt := [][]uint16{blocks[0], blocks[1], blocks[8], blocks[11]}
	snapshot := walkPrimoRegionalImage(t, primoImage(excerpt), 111)
	registry := sunspecfixture.Registry(t)
	if _, err := registry.DecodeChain(snapshot); err == nil {
		t.Fatal("single-registry decoding accepted a V2 occurrence")
	}
	if decision := registry.EvaluateThreePhaseMonitoring(snapshot); decision.Reason() != sunspec.CapabilityReasonInvalidChain {
		t.Fatalf("single-registry monitoring lost its strict revision check: %s", decision.Reason())
	}
	withOccurrence := func(index int, mutate func(*sunspec.Occurrence)) sunspec.ChainSnapshot {
		t.Helper()
		occurrences := snapshot.Occurrences()
		mutate(&occurrences[index])
		result, err := sunspec.NewChainSnapshot(snapshot.RawWords(), occurrences, snapshot.SourceViews())
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	mppt := slices.Clone(blocks[6])
	mppt[8] = 3
	for name, invalid := range map[string]sunspec.ChainSnapshot{
		"revision inconsistent with admitted key": withOccurrence(2, func(o *sunspec.Occurrence) {
			o.SchemaRevision = sunspec.ModelsRevisionV1
		}),
		"opaque block marked admitted without a key": withOccurrence(3, func(o *sunspec.Occurrence) {
			o.Disposition = sunspec.ChainDispositionAdmitted
		}),
		"second Common":              walkPrimoRegionalImage(t, primoImage(append(slices.Clone(excerpt), blocks[0])), 111),
		"malformed MPPT group count": walkPrimoRegionalImage(t, primoImage(append(slices.Clone(excerpt), mppt)), 111),
		"terminal removed":           sunspecfixture.WithRaw(t, snapshot, func(raw []uint16) []uint16 { return raw[:len(raw)-2] }),
		"mixed source unit": sunspecfixture.WithRecords(t, snapshot, func(records []modbusreg.LogicalViewRecord) []modbusreg.LogicalViewRecord {
			records[1].UnitID++
			return records
		}),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := fronius.NewSunSpecQualificationObservation(registry, invalid); err == nil {
				t.Fatal("inconsistent evidence was qualified")
			}
		})
	}
}

func requireOpaquePrimoOccurrence(t *testing.T, snapshot sunspec.ChainSnapshot, occurrence sunspec.Occurrence, words []uint16) {
	t.Helper()
	if _, ok := occurrence.DecoderKey(); ok || occurrence.Disposition != sunspec.ChainDispositionUnknownModel {
		t.Fatalf("Model %d/%d disposition=%s decoder=%t, want opaque", words[0], words[1], occurrence.Disposition, ok)
	}
	rebuilt := make([]uint16, 0, len(words))
	views := snapshot.SourceViews()
	for _, span := range occurrence.SourceSpans() {
		i := slices.IndexFunc(views, func(viewRecord modbusreg.LogicalViewSnapshot) bool {
			return viewRecord.Record().LogicalViewID == span.LogicalViewID
		})
		if i < 0 {
			t.Fatalf("Model %d has a source span with no logical view", words[0])
		}
		view := views[i].Record()
		start := int(span.PDUOffset)
		end := start + int(span.WordCount)
		if end > len(view.Words) || int(view.PhysicalOffset)+start != int(occurrence.HeaderOffset)+len(rebuilt) {
			t.Fatalf("Model %d has a source span outside the expected extent: %+v", words[0], span)
		}
		rebuilt = append(rebuilt, view.Words[start:end]...)
	}
	if !slices.Equal(rebuilt, words) {
		t.Fatalf("Model %d source spans did not reproduce raw words", words[0])
	}
}

func requirePrimo701Decode(t *testing.T, snapshot sunspec.ChainSnapshot) {
	t.Helper()
	reg := sunspecfixture.RevisionRegistry(t, sunspec.ModelsRevisionV2)
	occ := snapshot.ByModelID(701)[0]
	if key, ok := occ.DecoderKey(); !ok || key != (sunspec.DecoderKey{ModelID: 701, ModelLength: 153, SchemaRevision: sunspec.ModelsRevisionV2}) {
		t.Fatalf("Model 701 decoder key = %+v, present=%t", key, ok)
	}
	decoded, err := reg.DecodeOccurrence(occ)
	if err != nil {
		t.Fatal(err)
	}
	wiring, ok := decoded.Fact("sunspec.der.v2.701.ACType")
	code, symbol, valid := wiring.Value.Enum()
	if !ok || !valid || code != 1 || symbol != "SPLIT_PHASE" {
		t.Fatalf("Model 701 ACType = %d %q", code, symbol)
	}
	power, ok := decoded.Fact("sunspec.der.v2.701.W")
	if value, valid := power.Value.Decimal(); !ok || !valid || value.Coefficient != 2731 || value.Exponent != 0 ||
		power.Unit != "W" || !slices.Equal(power.Value.RawWords(), []uint16{2731}) {
		t.Fatalf("Model 701 W = %+v, raw=%v", power, power.Value.RawWords())
	}
}

func requirePrimoStoragePlaceholder(t *testing.T, snapshot sunspec.ChainSnapshot) {
	t.Helper()
	storage := snapshot.ByModelID(124)[0]
	decoded, err := sunspecfixture.Registry(t).DecodeOccurrence(storage)
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"storage.control.max_charge_power", "storage.status.state_of_charge", "storage.status.internal_battery_voltage"} {
		point, ok := decoded.Fact(field)
		if !ok || point.Value.State() != sunspec.ValueNotImplemented || !slices.Equal(point.Value.RawWords(), []uint16{0xffff}) {
			t.Fatalf("no-battery Model 124 field %s = %s, raw=%v", field, point.Value.State(), point.Value.RawWords())
		}
	}
}

func primoRegionalWords(model uint16, us bool) ([]uint16, [][]uint16) {
	inverter, _ := familyInverterWords(model, 271, true)
	mppt := familyMPPTWords(48, 2, 2, 183, true)
	if us {
		mppt = append(mppt, make([]uint16, 40)...)
		mppt[1], mppt[8] = 88, 4
		for _, offset := range []int{50, 70} {
			for _, i := range []int{0, 9, 10, 11, 14, 15, 17, 18, 19} {
				mppt[offset+i] = 0xffff
			}
			mppt[offset+16] = 0x8000
		}
	}
	blocks := [][]uint16{
		familyCommonWords("Primo GEN24", "regional-trial"), inverter,
		familyBlock(120, 26), familyBlock(121, 30), familyBlock(122, 44), familyBlock(123, 24), mppt,
	}
	if us {
		storage := familyBlock(124, 24)
		for i := 2; i < 18; i++ {
			storage[i] = 0xffff
		}
		storage[12], storage[13] = 0x8000, 0x8000
		for i := 18; i < len(storage); i++ {
			storage[i] = 0x8000
		}
		measure := familyBlock(701, 153)
		measure[2], measure[3], measure[10], measure[18], measure[115] = 1, 1, 2731, 5997, 0xfffe
		measure[14], measure[41], measure[64], measure[87], measure[113] = 0x8000, 0x8000, 0x8000, 0x8000, 0x8000
		blocks = append(blocks, storage, measure, familyBlock(702, 50), familyBlock(703, 17))
		for i, length := range []uint16{65, 85, 57, 203, 203, 263, 263, 52, 76} {
			block := familyBlock(704+uint16(i), length)
			block[len(block)-1] = 0x1120 + uint16(i)
			blocks = append(blocks, block)
		}
		capacity := familyBlock(713, 7)
		for i := 2; i < len(capacity); i++ {
			capacity[i] = 0xffff
		}
		blocks = append(blocks, capacity)
	}
	return primoImage(blocks), blocks
}

func primoImage(blocks [][]uint16) []uint16 {
	image := []uint16{sunspecfixture.SignatureFirst, sunspecfixture.SignatureSecond}
	for _, block := range blocks {
		image = append(image, block...)
	}
	return append(image, sunspec.EndModelID, 0)
}

func walkPrimoRegionalImage(t *testing.T, image []uint16, model uint16) sunspec.ChainSnapshot {
	t.Helper()
	plan, err := sunspec.NewListedChainPlan([]uint16{1, model, 120, 121, 122, 123, 124, 160, 701, 702, 703, 713},
		[]uint16{sunspecfixture.Base}, sunspec.ChainLimits{MaxTotalWords: uint32(len(image)), MaxOccurrences: 22})
	if err != nil {
		t.Fatal(err)
	}
	walk := sunspec.NewChain(plan)
	id := sunspecfixture.FirstLogicalViewID
	for requests := walk.NextRequests(); len(requests) == 1; requests = walk.NextRequests() {
		request := requests[0]
		start := int(request.Address() - sunspecfixture.Base)
		end := start + int(request.WordCount())
		if end > len(image) {
			t.Fatalf("request for [%d,%d) escaped regional image", start, end)
		}
		snapshot, err := sunspecfixture.AdmitNext(t, walk, &id, image[start:end])
		if err != nil {
			t.Fatal(err)
		}
		if snapshot.RawWordCount() != 0 {
			return snapshot
		}
	}
	t.Fatal("walk ended before the terminal marker")
	return sunspec.ChainSnapshot{}
}
