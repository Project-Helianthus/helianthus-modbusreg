package storage

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"

	wire "github.com/Project-Helianthus/helianthus-modbus"
	reg "github.com/Project-Helianthus/helianthus-modbusreg"
	"github.com/Project-Helianthus/helianthus-modbusreg/internal/manifestresult"
	"github.com/Project-Helianthus/helianthus-modbusreg/sunspec"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	storagepack "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/packs/storage"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/roweval"
)

func chain(t *testing.T, revision sunspec.SchemaRevision, keys []sunspec.DecoderKey, blocks ...[]uint16) sunspec.ChainSnapshot {
	t.Helper()
	cells := []uint16{0x5375, 0x6e53}
	for _, b := range blocks {
		cells = append(cells, b...)
	}
	cells = append(cells, 0xffff, 0)
	plan, err := sunspec.NewChainPlan(sunspec.ChainPlanSpec{BaseCandidates: []uint16{0}, SchemaRevision: revision, DecoderKeys: keys,
		Limits: sunspec.ChainLimits{MaxTotalWords: uint32(len(cells)), MaxOccurrences: uint32(len(blocks))}})
	if err != nil {
		t.Fatal(err)
	}
	c := sunspec.NewChain(plan)
	var snap sunspec.ChainSnapshot
	var id uint64
	for next := c.NextRequests(); len(next) > 0; next = c.NextRequests() {
		for _, request := range next {
			id++
			words := append([]uint16(nil), cells[request.Address():int(request.Address())+int(request.WordCount())]...)
			view, err := reg.NewLogicalViewSnapshot(reg.LogicalViewRecord{LogicalViewID: id, WireResponseID: id + 100, PhysicalRequestID: id + 200,
				Endpoint: "fixture-endpoint", ConnectionID: 4, Transport: reg.TransportTCP, TransportGeneration: 5, UnitID: 1,
				RequestedFunction: reg.FunctionReadHoldingRegisters, ReceivedFunction: reg.FunctionReadHoldingRegisters, Table: reg.HoldingRegisters,
				PhysicalOffset: request.Address(), PhysicalWordCount: request.WordCount(), AuthorizationScope: "fixture-read-only", PollGeneration: 6, DeadlineIdentity: 7,
				LogicalOffset: request.Address(), LogicalWordCount: request.WordCount(), SliceWordCount: request.WordCount(), Words: words, WireResponseBytes: []byte{0, byte(id)}})
			if err != nil {
				t.Fatal(err)
			}
			if snap, err = c.AdmitReplay(request, view); err != nil {
				t.Fatalf("admit: %v", err)
			}
		}
	}
	return snap
}

func candidate(policy semreg.PolicyID, received string, raw []byte) semreg.FactCandidate {
	binding, source, epoch, gen := semreg.NativeBindingID("binding.synthetic"), semreg.SourceID("source.synthetic"), semreg.SourceEpochID("epoch.synthetic"), semreg.Uint64("2")
	ev := []semreg.EvidenceRef{{Owner: "test.synthetic", Kind: "evidence.native", Digest: semreg.Digest(fmt.Sprintf("sha256:%x", sha256.Sum256(raw))), Contract: "test.native/v1", Access: semreg.EvidenceAccessPublic, Redaction: semreg.RedactionNone}}
	return semreg.FactCandidate{CandidateID: "candidate.synthetic.1", Revision: "7", BindingID: &binding, SourceEpochID: &epoch, DriverGeneration: &gen,
		Quality:         semreg.Quality{Assertion: semreg.AssertionObserved, Qualification: semreg.QualificationQualified, Promotion: semreg.PromotionPromoted, Validity: semreg.ValidityGood, Availability: semreg.AvailabilityAvailable, Freshness: semreg.FreshnessFresh, Reasons: []semreg.DefinitionID{}},
		Times:           semreg.Times{ReceivedAt: semreg.TimePoint{UnixNanoseconds: semreg.Int64(received), ClockID: "clock.synthetic", UncertaintyNS: "0"}, ReceiptMonotonic: semreg.MonotonicPoint{ClockEpochID: "clock:synthetic", Nanoseconds: "100"}, EvaluatedAt: semreg.TimePoint{UnixNanoseconds: "300", ClockID: "clock.synthetic", UncertaintyNS: "0"}, EvaluateMonotonic: semreg.MonotonicPoint{ClockEpochID: "clock:synthetic", Nanoseconds: "200"}, SourceAt: &semreg.TimePoint{UnixNanoseconds: "90", ClockID: "clock.synthetic", UncertaintyNS: "5"}},
		FreshnessPolicy: semreg.FreshnessPolicy{PolicyID: policy, Version: "1.0.0", FreshForNS: "1000", RetainForNS: "2000", MaxWallUncertaintyNS: "0"},
		Origin:          semreg.OriginRef{OriginID: "origin.synthetic", Kind: semreg.OriginNativeObservation, SourceID: &source, SourceEpochID: &epoch, BindingID: &binding, Evidence: ev}, Evidence: ev}
}

// The inferred operand exercises non-nil derivation preservation separately
// from the observed monitoring comparisons.
func setDerivedTemplate(tpl *semreg.FactCandidate) {
	path := semreg.SourcePathRef{BindingID: *tpl.BindingID, SourceID: *tpl.Origin.SourceID, SourceEpochID: *tpl.SourceEpochID, DriverGeneration: *tpl.DriverGeneration}
	tpl.BindingID, tpl.SourceEpochID, tpl.DriverGeneration = nil, nil, nil
	tpl.Quality.Assertion = semreg.AssertionInferred
	tpl.Origin = semreg.OriginRef{OriginID: "origin.synthetic.derived", Kind: semreg.OriginDerived, Evidence: tpl.Evidence}
	tpl.Derivation = &semreg.Derivation{Algorithm: "derivation.synthetic", Version: "2.0.0", Evidence: tpl.Evidence, Inputs: []semreg.DerivationInput{{CandidateID: "candidate.synthetic.input", CandidateRevision: "4", SourcePaths: []semreg.SourcePathRef{path}}}}
}

func storageInput[S any](selector S, role, resource string) roweval.Acquired[S] {
	index := storagepack.New().Definitions()
	tpl := candidate("storage.telemetry.synthetic.v1", "100", []byte{1})
	return roweval.Acquired[S]{Selector: selector, Template: tpl, Roles: roweval.Roles{Catalog: []semreg.DefinitionIndex{index}, Subjects: map[string]roweval.RoleBinding{role: {ServiceInstance: semreg.ServiceInstanceID(resource)}}}, Coordinates: map[string]string{role + "-resource": resource}}
}

func modelBlock(id, size uint16) []uint16 {
	words := make([]uint16, int(size)+2)
	words[0], words[1] = id, size
	return words
}

func storageModels(t *testing.T, blocks ...[]uint16) []sunspec.DecodedModel {
	t.Helper()
	r, err := sunspec.NewStandardSunSpecDecoderRegistry(sunspec.ModelsRevisionV2)
	if err != nil {
		t.Fatal(err)
	}
	common := modelBlock(1, 66)
	common[2], common[18], common[42], common[50] = 0x4100, 0x4200, 0x4300, 0x4400
	blocks = append([][]uint16{common}, blocks...)
	var keys []sunspec.DecoderKey
	for _, b := range blocks {
		keys = append(keys, sunspec.DecoderKey{ModelID: b[0], ModelLength: b[1], SchemaRevision: sunspec.ModelsRevisionV2})
	}
	got, err := r.DecodeChain(chain(t, sunspec.ModelsRevisionV2, keys, blocks...))
	if err != nil {
		t.Fatal(err)
	}
	return got.Models()[1:]
}

func TestSunSpecPackCycleCountAndSelector(t *testing.T) {
	b := modelBlock(802, 62)
	b[15] = 73
	model := storageModels(t, b)[0]
	sel := SunSpecSelector{wire.FunctionReadHoldingRegisters, 802, model.Ordinal(), 14, 2}
	a := storageInput(sel, "pack", "resource:synthetic-pack")
	point, got, err := EvaluateSunSpec(model, a)
	if err != nil || got.Candidate == nil || got.Native == nil || got.Native.Raw != 73 {
		t.Fatalf("cycle count: %+v, %v", got, err)
	}
	assertStorageQuantity(t, got.Candidate, "storage.state.cycle_count", "storage.dimension.pack", "resource:synthetic-pack", "unit.one", "73", 0)
	if caseID := os.Getenv("MANIFEST_CASE"); caseID != "" {
		if caseID != "bb04-sunspec-802-cycle-count" || os.Getenv("MANIFEST_ROW") != "sunspec-802-cycle-count" || os.Getenv("MANIFEST_ASSERTION") != "binding" {
			t.Fatalf("unexpected cycle-count comparison case %q", caseID)
		}
		words := point.Point.Value.RawWords()
		if point.Selector.Occurrence != 2 || len(words) != 2 {
			t.Fatalf("unexpected cycle-count selector %+v with %d raw words", point.Selector, len(words))
		}
		fact := got.Candidate
		resultFile := manifestresult.New(t, "bb04-sunspec-802-cycle-count", manifestresult.Specification)
		t.Log("MANIFEST_RESULT case=bb04-sunspec-802-cycle-count row=sunspec-802-cycle-count assertion=binding")
		t.Logf("MANIFEST_INPUT raw=%04x%04x qualifiers=%s clock=%s state=%s", words[0], words[1], a.Template.Quality.Qualification, a.Template.Times.ReceivedAt.ClockID, a.Template.Quality.Assertion)
		resultFile.Logf(t, "MANIFEST_META origin=%s quality=%s source=%s timing=%s:%s provenance=%s", fact.Origin.OriginID, fact.Quality.Validity, *fact.Origin.SourceID, fact.Times.EvaluateMonotonic.ClockEpochID, fact.Times.EvaluateMonotonic.Nanoseconds, fact.Evidence[0].Kind)
		resultFile.Logf(t, "MANIFEST_FIELD field=native.cycle_count expected=73 observed=%d", got.Native.Raw)
		resultFile.Logf(t, "MANIFEST_FIELD field=binding.key expected=storage.state.cycle_count observed=%s", fact.Key.FactID)
		resultFile.Logf(t, "MANIFEST_FIELD field=binding.subject expected=resource:synthetic-pack observed=%s", *fact.Key.Dimensions[0].Value.Text)
		resultFile.Logf(t, "MANIFEST_FIELD field=binding.value expected=73 observed=%s", fact.Value.Quantity.Number.Coefficient)
	}

	t.Run("subject", func(t *testing.T) {
		changed := a
		const otherPack = "resource:synthetic-other-pack"
		changed.Coordinates = map[string]string{"pack-resource": otherPack}
		_, result, err := EvaluateSunSpec(model, changed)
		if err != nil || result.Native == nil || result.Native.Raw != got.Native.Raw {
			t.Fatalf("subject mutation changed native cycle count: %+v %v", result, err)
		}
		assertStorageQuantity(t, result.Candidate, "storage.state.cycle_count", "storage.dimension.pack", otherPack, "unit.one", "73", 0)
	})

	for name, alter := range map[string]func(*SunSpecSelector){
		"function":   func(s *SunSpecSelector) { s.Function = wire.FunctionReadInputRegisters },
		"model":      func(s *SunSpecSelector) { s.ModelID = 803 },
		"occurrence": func(s *SunSpecSelector) { s.Occurrence++ },
		"offset":     func(s *SunSpecSelector) { s.WordOffset++ },
		"count":      func(s *SunSpecSelector) { s.WordCount = 1 },
	} {
		t.Run(name, func(t *testing.T) {
			changed := a
			alter(&changed.Selector)
			_, result, err := EvaluateSunSpec(model, changed)
			if err != nil || (result.Candidate != nil && result.Candidate.Key.FactID == "storage.state.cycle_count") {
				t.Fatalf("mutated selector matched: %+v %v", result, err)
			}
		})
	}
}

func assertStorageQuantity(t *testing.T, c *semreg.FactCandidate, id, dimension, subject, unit semreg.DefinitionID, coefficient string, exponent int32) {
	t.Helper()
	if c == nil || c.Key.FactID != id || len(c.Key.Dimensions) != 1 || c.Key.Dimensions[0].ID != dimension ||
		c.Key.Dimensions[0].Value.Text == nil || *c.Key.Dimensions[0].Value.Text != string(subject) ||
		c.Value == nil || c.Value.Quantity == nil || c.Value.Quantity.Unit != unit ||
		c.Value.Quantity.Number != (semreg.Decimal{Coefficient: coefficient, Exponent10: exponent}) {
		t.Fatalf("want %s %s=%s: %se%d %s; got %#v", id, dimension, subject, coefficient, exponent, unit, c)
	}
}

func TestSunSpecRepeatedStorageSubjects(t *testing.T) {
	port, bank, str := modelBlock(714, 68), modelBlock(803, 90), modelBlock(804, 78)
	port[4], bank[2], str[2], str[3] = 2, 2, 7, 2
	bank[32], bank[64] = 73, 89
	str[49], str[65] = 37, 61
	models := storageModels(t, port, bank, str)
	if len(models) != 3 {
		t.Fatalf("models %d", len(models))
	}
	for _, tc := range []struct {
		model           int
		name, role      string
		offsets, values [2]uint16
		parent          [2]uint16
	}{
		{1, "StrSoC", "string", [2]uint16{32, 64}, [2]uint16{73, 89}, [2]uint16{1, 2}},
		{2, "ModSoC", "module", [2]uint16{49, 65}, [2]uint16{37, 61}, [2]uint16{7, 7}},
	} {
		count := 0
		for _, p := range SunSpecPoints(models[tc.model]) {
			if !p.Point.Repeated || p.Point.PointName != tc.name {
				continue
			}
			if count >= 2 || p.Index != uint16(count+1) || p.StringIndex != tc.parent[count] || p.Role != tc.role || p.Selector.WordOffset != tc.offsets[count] {
				t.Fatalf("member placement: %+v", p)
			}
			a := storageInput(p.Selector, "pack", "resource:synthetic-pack")
			_, e, err := EvaluateSunSpec(models[tc.model], a)
			if err != nil || e.Candidate != nil || e.Native == nil || e.Native.Raw != uint64(tc.values[count]) {
				t.Fatalf("member fell through to pack: %+v %v", e, err)
			}
			count++
		}
		if count != 2 {
			t.Fatalf("member count %d", count)
		}
	}
	for _, index := range []uint16{1, 2} {
		names := map[string]bool{"DCA": true, "DCV": true, "DCW": true, "DCWhInj": true, "DCWhAbs": true, "Tmp": true, "DCSta": true, "DCAlrm": true}
		for _, p := range SunSpecPoints(models[0]) {
			if p.Role == "port" && p.Index == index {
				delete(names, p.Point.PointName)
			}
		}
		if len(names) > 0 {
			t.Fatalf("port %d missing %v", index, names)
		}
	}
}

func TestSunSpecCapacityAndPortNativeUnits(t *testing.T) {
	capacity, ports := modelBlock(713, 7), modelBlock(714, 68)
	capacity[2], capacity[3], capacity[4], capacity[5] = 123, 87, 75, 93
	ports[4], ports[30], ports[55] = 2, 120, 340
	ports[15] = 0xffff // DCA scale of -1.
	models := storageModels(t, capacity, ports)
	for _, tc := range []struct {
		offset      uint16
		key, unit   semreg.DefinitionID
		coefficient string
		exponent    int32
	}{
		{2, "storage.energy.nominal_capacity", "unit.joule", "4428", 2},
		{3, "storage.energy.remaining", "unit.joule", "3132", 2},
		{4, "storage.state.soc", "unit.ratio", "75", -2},
		{5, "storage.state.soh", "unit.ratio", "93", -2},
	} {
		at := SunSpecSelector{wire.FunctionReadHoldingRegisters, 713, models[0].Ordinal(), tc.offset, 1}
		_, e, err := EvaluateSunSpec(models[0], storageInput(at, "pack", "resource:synthetic-pack"))
		if err != nil {
			t.Fatal(err)
		}
		assertStorageQuantity(t, e.Candidate, tc.key, "storage.dimension.pack", "resource:synthetic-pack", tc.unit, tc.coefficient, tc.exponent)
	}
	for i, offset := range []uint16{30, 55} {
		at := SunSpecSelector{wire.FunctionReadHoldingRegisters, 714, models[1].Ordinal(), offset, 1}
		p, e, err := EvaluateSunSpec(models[1], storageInput(at, "pack", "resource:synthetic-pack"))
		want := []string{"12", "34"}[i]
		if err != nil || p.Index != uint16(i+1) || e.Candidate != nil || e.Native == nil || e.Native.Unit != "A" ||
			e.Native.Value == nil || e.Native.Value.Quantity == nil || e.Native.Value.Quantity.Number != (semreg.Decimal{Coefficient: want}) {
			t.Fatalf("port %d native points: %+v %+v %v", i+1, p, e, err)
		}
	}
}

func TestSunSpecAmpHourRatingAndIndexedTemperatureExtrema(t *testing.T) {
	base, bank, str, mod := modelBlock(802, 62), modelBlock(803, 26), modelBlock(804, 62), modelBlock(805, 42)
	base[2], base[52] = 1234, 0xffff // 123.4 Ah
	bank[4], bank[7] = 42, 19
	str[2], str[3], str[20], str[22], str[56], str[58] = 7, 1, 44, 18, 41, 16
	mod[2], mod[3], mod[16], mod[18] = 7, 3, 39, 14
	models := storageModels(t, base, bank, str, mod)
	at := SunSpecSelector{wire.FunctionReadHoldingRegisters, 802, models[0].Ordinal(), 2, 1}
	_, rating, err := EvaluateSunSpec(models[0], storageInput(at, "pack", "resource:synthetic-pack"))
	if err != nil || rating.Native == nil || rating.Native.Unit != "Ah" || rating.Native.Raw != 1234 {
		t.Fatalf("native amp-hour rating: %+v %v", rating, err)
	}
	assertStorageQuantity(t, rating.Candidate, "storage.capacity.charge", "storage.dimension.pack", "resource:synthetic-pack", "unit.ampere_hour", "1234", -1)

	for _, tc := range []struct {
		model                        int
		offset, value, index, parent uint16
		name, role                   string
	}{
		{1, 4, 42, 0, 0, "ModTmpMax", "pack"},
		{1, 7, 19, 0, 0, "ModTmpMin", "pack"},
		{2, 20, 44, 7, 7, "ModTmpMax", "string"},
		{2, 22, 18, 7, 7, "ModTmpMin", "string"},
		{2, 56, 41, 1, 7, "ModCellTmpMax", "module"},
		{2, 58, 16, 1, 7, "ModCellTmpMin", "module"},
		{3, 16, 39, 3, 7, "CellTmpMax", "module"},
		{3, 18, 14, 3, 7, "CellTmpMin", "module"},
	} {
		model := models[tc.model]
		selector := SunSpecSelector{wire.FunctionReadHoldingRegisters, model.Key().ModelID, model.Ordinal(), tc.offset, 1}
		p, result, err := EvaluateSunSpec(model, storageInput(selector, tc.role, "resource:synthetic-member"))
		if err != nil || p.Point.PointName != tc.name || p.Role != tc.role || p.Index != tc.index ||
			p.StringIndex != tc.parent || result.Native == nil || result.Native.Raw != uint64(tc.value) ||
			result.Native.Unit != "C" || result.Candidate != nil {
			t.Fatalf("model %d %s: %+v %+v %v", model.Key().ModelID, tc.name, p, result, err)
		}
	}
}

func TestSunSpecModuleCellVoltageExtremaUseIndexedCell(t *testing.T) {
	str, mod := modelBlock(804, 62), modelBlock(805, 42)
	str[2], str[3], str[51], str[52] = 7, 1, 3420, 9
	str[43] = 0xfffd // CellV_SF
	mod[2], mod[3], mod[13], mod[14] = 7, 3, 3170, 4
	mod[42] = 0xfffd // CellV_SF
	models := storageModels(t, str, mod)
	for _, tc := range []struct {
		model                int
		offset, cell, module uint16
		element, resource    semreg.DefinitionID
		coefficient          string
	}{
		{0, 51, 9, 1, "storage.cell.voltage_maximum", "resource:repeated-module-cell", "342"},
		{1, 13, 4, 3, "storage.cell.voltage_minimum", "resource:standalone-module-cell", "317"},
	} {
		model := models[tc.model]
		at := SunSpecSelector{wire.FunctionReadHoldingRegisters, model.Key().ModelID, model.Ordinal(), tc.offset, 1}
		point, got, err := EvaluateSunSpec(model, storageInput(at, "cell", string(tc.resource)))
		if err != nil || point.CellIndex != tc.cell || point.StringIndex != 7 || point.Index != tc.module || point.Role != "module" {
			t.Fatalf("indexed cell evidence: %+v %v", point, err)
		}
		assertStorageQuantity(t, got.Candidate, tc.element, "storage.dimension.cell", tc.resource, "unit.volt", tc.coefficient, -2)
		_, got, err = EvaluateSunSpec(model, storageInput(at, "pack", "resource:synthetic-pack"))
		if err != nil || got.Native == nil || got.Candidate != nil {
			t.Fatalf("module cell fell through to pack: %+v %v", got, err)
		}
	}
}

func TestSunSpecModuleTemperatureExtremaUseIndexedCell(t *testing.T) {
	str, mod := modelBlock(804, 62), modelBlock(805, 42)
	str[2], str[3], str[56], str[57], str[58], str[59] = 7, 1, 41, 3, 16, 5
	mod[2], mod[3], mod[16], mod[17], mod[18], mod[19] = 7, 3, 39, 6, 14, 8
	models := storageModels(t, str, mod)
	for _, tc := range []struct {
		model                int
		offset, cell, module uint16
		resource             semreg.DefinitionID
		coefficient          string
	}{
		{0, 56, 3, 1, "resource:repeated-module-cell-max-temp", "31415"},
		{0, 58, 5, 1, "resource:repeated-module-cell-min-temp", "28915"},
		{1, 16, 6, 3, "resource:standalone-module-cell-max-temp", "31215"},
		{1, 18, 8, 3, "resource:standalone-module-cell-min-temp", "28715"},
	} {
		model := models[tc.model]
		at := SunSpecSelector{wire.FunctionReadHoldingRegisters, model.Key().ModelID, model.Ordinal(), tc.offset, 1}
		point, got, err := EvaluateSunSpec(model, storageInput(at, "cell", string(tc.resource)))
		if err != nil || point.CellIndex != tc.cell || point.StringIndex != 7 || point.Index != tc.module || point.Role != "module" ||
			got.Native == nil || got.Native.Unit != "C" {
			t.Fatalf("indexed cell temperature: %+v %+v %v", point, got, err)
		}
		assertStorageQuantity(t, got.Candidate, "storage.temperature.cell", "storage.dimension.cell", tc.resource, "unit.kelvin", tc.coefficient, -2)
	}
}

func TestSunSpecPortsRetainEachNativeMeasurement(t *testing.T) {
	block := modelBlock(714, 68)
	block[4] = 2
	for i, base := range []int{30, 55} {
		n := uint16(i + 1)
		copy(block[base:base+15], []uint16{10 + n, 20 + n, 30 + n, 0, 0, 0, 40 + n, 0, 0, 0, 50 + n, 60 + n, n, 0, n})
	}
	model := storageModels(t, block)[0]
	for i, base := range []uint16{30, 55} {
		n := uint16(i + 1)
		for _, tc := range []struct {
			offset, count uint16
			name, unit    string
			raw           uint16
		}{
			{0, 1, "DCA", "A", 10 + n},
			{1, 1, "DCV", "V", 20 + n},
			{2, 1, "DCW", "W", 30 + n},
			{3, 4, "DCWhInj", "Wh", 40 + n},
			{7, 4, "DCWhAbs", "Wh", 50 + n},
			{11, 1, "Tmp", "C", 60 + n},
			{12, 1, "DCSta", "", n},
			{13, 2, "DCAlrm", "", n},
		} {
			at := SunSpecSelector{wire.FunctionReadHoldingRegisters, 714, model.Ordinal(), base + tc.offset, tc.count}
			p, got, err := EvaluateSunSpec(model, storageInput(at, "pack", "resource:synthetic-pack"))
			if err != nil || p.Role != "port" || p.Index != n || p.Point.PointName != tc.name ||
				got.Candidate != nil || got.Native == nil || got.Native.Raw != uint64(tc.raw) || got.Native.Unit != tc.unit {
				t.Fatalf("port %d %s: %+v %+v %v", n, tc.name, p, got, err)
			}
			if tc.name == "DCSta" || tc.name == "DCAlrm" {
				a := storageInput(at, "storage-port", fmt.Sprintf("resource:synthetic-port-%d", n))
				point, resolved, err := EvaluateSunSpec(model, a)
				if err != nil || resolved.Candidate != nil || resolved.Native == nil ||
					resolved.Native.Raw != uint64(tc.raw) || resolved.Native.Unit != tc.unit {
					t.Fatalf("port %d %s native fallback: %+v %v", n, tc.name, resolved, err)
				}
				caseID := fmt.Sprintf("bb04-sunspec-714-port-%d-dcalrm", n)
				if tc.name == "DCAlrm" && os.Getenv("MANIFEST_CASE") == caseID {
					resultFile := manifestresult.New(t, caseID, manifestresult.Specification)
					logSunSpecPortAbsence(t, resultFile, caseID, "sunspec-714-port-alarm", a, point, resolved,
						[]string{"0000", fmt.Sprintf("%04x", n)}, fmt.Sprint(n), "none", "native-only")
				}
			}
		}
	}
}

func TestSunSpecResolvedStoragePortsPublishElectricalMeasurementsAndTemperature(t *testing.T) {
	block := modelBlock(714, 68)
	block[4] = 2
	block[15], block[16], block[17], block[19] = 0xffff, 0xfffe, 0, 0xffff
	for i, base := range []int{30, 55} {
		n := uint16(i + 1)
		block[base], block[base+1], block[base+2], block[base+11] = 0xfff0+n, 5200+n, 360+n, 200+n
	}
	model := storageModels(t, block)[0]

	for i, base := range []uint16{30, 55} {
		subject := fmt.Sprintf("resource:synthetic-port-%d", i+1)
		for _, tc := range []struct {
			offset       uint16
			id, unit     semreg.DefinitionID
			coefficients [2]string
			exponent     int32
		}{
			{0, "storage.pack.current", "unit.ampere", [2]string{"-15", "-14"}, -1},
			{1, "storage.pack.voltage", "unit.volt", [2]string{"5201", "5202"}, -2},
			{2, "storage.pack.power", "unit.watt", [2]string{"361", "362"}, 0},
			{11, "storage.temperature.pack", "unit.kelvin", [2]string{"29325", "29335"}, -2},
		} {
			at := SunSpecSelector{wire.FunctionReadHoldingRegisters, 714, model.Ordinal(), base + tc.offset, 1}
			p, got, err := EvaluateSunSpec(model, storageInput(at, "storage-port", subject))
			if err != nil || p.Role != "port" || p.Index != uint16(i+1) || got.Native == nil {
				t.Fatalf("port %d %s: %+v %+v %v", i+1, tc.id, p, got, err)
			}
			assertStorageQuantity(t, got.Candidate, tc.id, "storage.dimension.pack", semreg.DefinitionID(subject), tc.unit, tc.coefficients[i], tc.exponent)
		}
	}

	// Model-wide current and power cannot be attributed to a selected port.
	for _, offset := range []uint16{5, 6} {
		at := SunSpecSelector{wire.FunctionReadHoldingRegisters, 714, model.Ordinal(), offset, 1}
		_, got, err := EvaluateSunSpec(model, storageInput(at, "storage-port", "resource:synthetic-port-1"))
		if err != nil || got.Native == nil || got.Candidate != nil {
			t.Fatalf("aggregate measurement matched a port: %+v %v", got, err)
		}
	}
}

func TestSunSpecResolvedStoragePortsPublishSeparateEnergyCounters(t *testing.T) {
	block := modelBlock(714, 68)
	block[4] = 2
	block[36], block[40], block[61], block[65] = 2, 3, 4, 5
	model := storageModels(t, block)[0]

	for _, tc := range []struct {
		offset, index, raw       uint16
		subject, id, coefficient string
		exponent                 int32
	}{
		{33, 1, 2, "resource:synthetic-port-one", "storage.energy.discharged", "72", 2},
		{37, 1, 3, "resource:synthetic-port-one", "storage.energy.charged", "108", 2},
		{58, 2, 4, "resource:synthetic-port-two", "storage.energy.discharged", "144", 2},
		{62, 2, 5, "resource:synthetic-port-two", "storage.energy.charged", "18", 3},
	} {
		at := SunSpecSelector{wire.FunctionReadHoldingRegisters, 714, model.Ordinal(), tc.offset, 4}
		a := storageInput(at, "storage-port", tc.subject)
		point, got, err := EvaluateSunSpec(model, a)
		if err != nil || point.Index != tc.index || point.Role != "port" ||
			got.Native == nil || got.Native.Raw != uint64(tc.raw) || got.Native.Unit != "Wh" {
			t.Fatalf("port counter: %+v %+v %v", point, got, err)
		}
		assertStorageQuantity(t, got.Candidate, semreg.DefinitionID(tc.id), "storage.dimension.pack", semreg.DefinitionID(tc.subject), "unit.joule", tc.coefficient, tc.exponent)
	}

	for _, offset := range []uint16{7, 11} {
		at := SunSpecSelector{wire.FunctionReadHoldingRegisters, 714, model.Ordinal(), offset, 4}
		_, got, err := EvaluateSunSpec(model, storageInput(at, "storage-port", "resource:synthetic-port-one"))
		if err != nil || got.Native == nil || got.Candidate != nil {
			t.Fatalf("aggregate counter matched a port: %+v %v", got, err)
		}
	}
}

func TestSunSpecUnavailableStoragePortCounterRetainsExactWords(t *testing.T) {
	block := modelBlock(714, 43)
	block[4] = 1
	copy(block[33:37], []uint16{0xffff, 0xffff, 0xffff, 0xffff})
	model := storageModels(t, block)[0]
	at := SunSpecSelector{wire.FunctionReadHoldingRegisters, 714, model.Ordinal(), 33, 4}
	a := storageInput(at, "storage-port", "resource:synthetic-port")
	point, got, err := EvaluateSunSpec(model, a)
	if err != nil || point.Index != 1 || point.Point.PointName != "DCWhInj" ||
		got.Candidate != nil || got.Reason != roweval.Reason(string(point.Point.Value.State())) ||
		got.Native == nil || got.Native.RowID != "DCWhInj" || got.Native.Unit != "Wh" ||
		got.Native.Raw != ^uint64(0) || got.Native.Value != nil || got.Native.Reason != got.Reason ||
		!reflect.DeepEqual(got.Native.Evidence, a.Template.Evidence) {
		t.Fatalf("unavailable port counter: point=%+v evaluation=%+v error=%v", point, got, err)
	}
	const caseID = "bb04-sunspec-714-port-counter-unavailable"
	resultFile := manifestresult.New(t, caseID, manifestresult.Specification)
	if os.Getenv("MANIFEST_CASE") == caseID {
		logSunSpecPortAbsence(t, resultFile, caseID, "sunspec-714-port-counter", a, point, got,
			[]string{"ffff", "ffff", "ffff", "ffff"}, nil, "Wh", "not-implemented")
	}
}

func logSunSpecPortAbsence(t *testing.T, resultFile *manifestresult.Result, caseID, row string, a roweval.Acquired[SunSpecSelector], point SunSpecPoint, result roweval.Evaluation, wantWords []string, wantValue any, wantUnit, wantAbsence string) {
	t.Helper()
	if os.Getenv("MANIFEST_ROW") != row || os.Getenv("MANIFEST_ASSERTION") != "native" {
		t.Fatalf("unexpected Model 714 comparison identity for %s", caseID)
	}
	var words []string
	for _, word := range point.Point.Value.RawWords() {
		words = append(words, fmt.Sprintf("%04x", word))
	}
	var value any
	if result.Native.Value != nil && result.Native.Value.Quantity != nil {
		value = result.Native.Value.Quantity.Number.Coefficient
	}
	unit := result.Native.Unit
	if unit == "" {
		unit = "none"
	}
	absence := strings.ReplaceAll(string(result.Reason), "_", "-")
	if result.Reason == roweval.ReasonNoBinding {
		absence = "native-only"
	}
	if result.Candidate != nil || absence != wantAbsence || value != wantValue || unit != wantUnit || !reflect.DeepEqual(words, wantWords) {
		t.Fatalf("port evidence words=%v value=%v unit=%s absence=%s, result=%+v", words, value, unit, absence, result)
	}
	t.Logf("MANIFEST_RESULT case=%s row=%s assertion=native", caseID, row)
	t.Logf("MANIFEST_INPUT raw=%s qualifiers=%s clock=%s state=%s", strings.Join(words, ""), a.Template.Quality.Qualification, a.Template.Times.ReceivedAt.ClockID, a.Template.Quality.Assertion)
	for _, field := range []struct {
		name           string
		want, observed any
	}{
		{"native.raw_words", wantWords, words},
		{"native.value", wantValue, value},
		{"native.unit", wantUnit, unit},
		{"semantic.absence", wantAbsence, absence},
	} {
		payload, err := json.Marshal(map[string]any{"field": field.name, "expected": field.want, "observed": field.observed})
		if err != nil {
			t.Fatal(err)
		}
		resultFile.Logf(t, "MANIFEST_FIELD %s", payload)
	}
	t.Logf("observed selector=%+v point=%s index=%d role=%s subject=%s source=%s provenance=%s",
		point.Selector, point.Point.PointName, point.Index, point.Role, a.Coordinates["storage-port-resource"], *a.Template.Origin.SourceID, result.Native.Evidence[0].Kind)
}
