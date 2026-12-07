package storage

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	wire "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-modbusreg/huawei"
	"github.com/Project-Helianthus/helianthus-modbusreg/internal/manifestresult"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
)

type emmaPriorInput struct {
	CounterOffsets [4]uint16 `json:"counter_offsets"`
	CurrentTotals  [4]uint64 `json:"current_totals"`
	EnergyWords    []uint16  `json:"energy_words"`
	PowerWords     []uint16  `json:"power_words"`
	PreviousTotals [4]uint64 `json:"previous_totals"`
	ScriptTick     uint64    `json:"script_tick"`
	SOCWords       []uint16  `json:"soc_words"`
	StepSeconds    int       `json:"step_seconds"`
	Table          string    `json:"table"`
	Unit           byte      `json:"unit"`
}

type emmaPriorRead struct {
	offset uint16
	words  []uint16
}

type emmaPriorSession struct {
	t     *testing.T
	unit  byte
	now   time.Time
	reads []emmaPriorRead
}

func (s *emmaPriorSession) ReadHolding(_ context.Context, unit byte, req wire.ReadRegistersRequest) (wire.ReadRegistersResponse, error) {
	s.t.Helper()
	if len(s.reads) == 0 || unit != s.unit || req.Table() != wire.HoldingRegisters || req.Function() != wire.FunctionReadHoldingRegisters {
		s.t.Fatalf("unexpected read unit=%d request=%+v", unit, req)
	}
	read := s.reads[0]
	s.reads = s.reads[1:]
	if req.Offset() != read.offset || int(req.Quantity()) != len(read.words) {
		s.t.Fatalf("read offset=%d count=%d, want offset=%d count=%d", req.Offset(), req.Quantity(), read.offset, len(read.words))
	}
	s.now = s.now.Add(20 * time.Millisecond)
	return wire.ReadRegistersResponse{
		Words: slices.Clone(read.words),
		Provenance: wire.ReadProvenance{
			Function: req.Function(), Table: req.Table(), Offset: req.Offset(), Quantity: req.Quantity(),
		},
	}, nil
}

func (s *emmaPriorSession) ReadDeviceIdentification(_ context.Context, unit byte, req huawei.IdentificationRequest) (huawei.IdentificationPage, error) {
	s.t.Helper()
	if unit != s.unit || req != (huawei.IdentificationRequest{ReadDeviceIDCode: 3, ObjectID: 0x87}) || len(s.reads) != 8 {
		s.t.Fatalf("unexpected identification unit=%d request=%+v", unit, req)
	}
	s.now = s.now.Add(20 * time.Millisecond)
	const self = "1=EMMA-A01;2=V100R025C00SPC102;5=0;8=HEMS"
	const child = "1=SUN2000-SYNTHETIC;5=3;8=SUN2000"
	return huawei.IdentificationPage{
		ReadDeviceIDCode: 3, Conformity: 3, DeclaredObjects: 3, ResponseBytes: 14 + len(self) + len(child),
		Objects: []huawei.GatewayInventoryObject{
			{ObjectID: 0x87, Value: []byte{2}},
			{ObjectID: 0x88, Value: []byte(self)},
			{ObjectID: 0x89, Value: []byte(child)},
		},
	}, nil
}

func (s *emmaPriorSession) Close() error { return nil }

func emmaIdentityWords(text string, count int) []uint16 {
	block := make([]byte, count*2)
	copy(block, text)
	words := make([]uint16, count)
	for i := range words {
		words[i] = binary.BigEndian.Uint16(block[i*2:])
	}
	return words
}

func (input emmaPriorInput) siteReads(energy []uint16) []emmaPriorRead {
	return []emmaPriorRead{
		{30306, energy}, {30354, input.PowerWords}, {30368, input.SOCWords},
		{31639, make([]uint16, 20)}, {31661, make([]uint16, 10)}, {31671, make([]uint16, 4)},
		{31679, make([]uint16, 4)}, {31687, make([]uint16, 4)},
	}
}

func TestEMMAPriorProducerComparison(t *testing.T) {
	fixture, err := os.ReadFile("testdata/emma_prior_comparison.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases map[string]emmaPriorInput
	if err := json.Unmarshal(fixture, &cases); err != nil {
		t.Fatal(err)
	}
	requested := os.Getenv("MANIFEST_CASE")
	if _, ok := cases[requested]; requested != "" && !ok {
		t.Fatalf("unknown EMMA comparison case %q", requested)
	}
	for _, name := range []string{"discharge", "ambiguous", "totals-and-soc"} {
		caseID := "bb04-emma-prior-" + name
		if requested != "" && requested != caseID {
			continue
		}
		resultFile := manifestresult.New(t, caseID, manifestresult.Retained)
		t.Run(name, func(t *testing.T) {
			input, ok := cases[caseID]
			if !ok || input.Table != "holding-registers" || input.ScriptTick != 2 || len(input.EnergyWords) != 46 ||
				len(input.PowerWords) != 12 || len(input.SOCWords) != 1 {
				t.Fatalf("invalid replay input %+v", input)
			}
			session := &emmaPriorSession{t: t, unit: input.Unit, now: time.Unix(1_000_000, 0), reads: []emmaPriorRead{
				{30000, emmaIdentityWords("SmartHEMS", 15)},
				{30222, emmaIdentityWords("EMMA-A01", 20)},
				{30035, emmaIdentityWords("SmartHEMS V100R025C00SPC102", 15)},
			}}
			provider, err := huawei.NewEMMAReadOnlyProvider(huawei.ProviderConfig{
				Source: "synthetic-emma", Clock: func() time.Time { return session.now },
				Wait: func(_ context.Context, gap time.Duration) error {
					session.now = session.now.Add(gap)
					return nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := provider.Start(session); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := provider.Close(); err != nil {
					t.Error(err)
				}
			})
			previousWords := slices.Clone(input.EnergyWords)
			for i, offset := range input.CounterOffsets {
				for word := range 4 {
					previousWords[int(offset-30306)+word] = uint16(input.PreviousTotals[i] >> (48 - 16*word))
				}
			}
			session.reads = append(session.reads, input.siteReads(previousWords)...)
			baseline := refreshEMMAPrior(t, provider, session)
			session.now = session.now.Add(time.Duration(input.StepSeconds) * time.Second)
			session.reads = input.siteReads(input.EnergyWords)
			cycle := refreshEMMAPrior(t, provider, session)
			if cycle.Cycle != input.ScriptTick || len(cycle.EMMASitePower) != 2 {
				t.Fatalf("unexpected producer cycle=%d power=%+v", cycle.Cycle, cycle.EMMASitePower)
			}
			grid, battery := cycle.EMMASitePower[0], cycle.EMMASitePower[1]
			if battery.PowerEvidence != cycle.EMMASite[1].ProviderGroupEvidence ||
				battery.Current.Evidence != cycle.EMMASite[0].ProviderGroupEvidence ||
				battery.Previous.Evidence != baseline.EMMASite[0].ProviderGroupEvidence {
				t.Fatalf("power or counter receipt belongs to a different observation: %+v", battery)
			}
			observed := emmaPriorInput{
				CounterOffsets: [4]uint16{grid.CounterOffsets[0], grid.CounterOffsets[1], battery.CounterOffsets[0], battery.CounterOffsets[1]},
				CurrentTotals:  [4]uint64{grid.Current.Totals[0], grid.Current.Totals[1], battery.Current.Totals[0], battery.Current.Totals[1]},
				EnergyWords:    cycle.EMMASite[0].Words,
				PowerWords:     cycle.EMMASite[1].Words,
				PreviousTotals: [4]uint64{grid.Previous.Totals[0], grid.Previous.Totals[1], battery.Previous.Totals[0], battery.Previous.Totals[1]},
				ScriptTick:     cycle.Cycle,
				SOCWords:       cycle.EMMASite[2].Words,
				StepSeconds:    int(cycle.StartedAt.Sub(baseline.CompletedAt) / time.Second),
				Table:          input.Table,
				Unit:           cycle.EMMASite[0].UnitID,
			}
			fields := emmaPriorFields(t, cycle, grid, battery)
			if requested != "" {
				logEMMAPrior(t, caseID, observed, fields, resultFile)
			}
		})
	}
}

func refreshEMMAPrior(t *testing.T, provider *huawei.EMMAReadOnlyProvider, session *emmaPriorSession) huawei.ProviderCycle {
	t.Helper()
	cycle, err := provider.Refresh(context.Background())
	if err != nil || cycle.Outcome != huawei.ProviderCycleComplete || len(cycle.EMMASite) != 3 || len(session.reads) != 0 {
		t.Fatalf("cycle=%d outcome=%s groups=%d unread=%d err=%v", cycle.Cycle, cycle.Outcome, len(cycle.EMMASite), len(session.reads), err)
	}
	return cycle
}

func emmaPriorFields(t *testing.T, cycle huawei.ProviderCycle, grid, battery huawei.EMMASitePowerReading) map[string]any {
	t.Helper()
	origin := battery.Current.Evidence.ReadAt
	fields := map[string]any{
		"producer.grid_direction": grid.Direction, "producer.battery_direction": battery.Direction,
		"producer.availability": battery.Availability, "producer.derived": battery.Derived, "producer.reason": battery.Reason,
		"producer.counter_offsets":          battery.CounterOffsets,
		"producer.counter_receipt":          emmaPriorReceipt(battery.Current.Evidence, origin),
		"producer.previous_counter_receipt": emmaPriorReceipt(battery.Previous.Evidence, origin),
		"producer.power_receipt":            emmaPriorReceipt(battery.PowerEvidence, origin),
	}
	if battery.Derived {
		fields["producer.power_kw"] = battery.Value
	}
	const subject = "resource:synthetic-site-battery"
	for _, tc := range []struct {
		offset, count uint16
		name          string
	}{
		{30308, 4, "charged_total"}, {30314, 4, "discharged_total"}, {30360, 2, "signed_power"}, {30368, 1, "soc"},
	} {
		input := storageInput(RegisterSelector{wire.HoldingRegisters, tc.offset, tc.count}, "pack", subject)
		if tc.offset == 30360 {
			src := semreg.SourcePathRef{BindingID: *input.Template.BindingID, SourceID: *input.Template.Origin.SourceID, SourceEpochID: *input.Template.SourceEpochID, DriverGeneration: *input.Template.DriverGeneration}
			input.Template.BindingID, input.Template.SourceEpochID, input.Template.DriverGeneration = nil, nil, nil
			input.Template.Quality.Assertion = semreg.AssertionInferred
			input.Template.Evidence[0].Kind = "evidence.battery-counters"
			input.Template.Origin = semreg.OriginRef{OriginID: "origin.synthetic.derived", Kind: semreg.OriginDerived, Evidence: input.Template.Evidence}
			input.Template.Derivation = &semreg.Derivation{Algorithm: "derivation.synthetic", Version: "1.0.0", Evidence: input.Template.Evidence,
				Inputs: []semreg.DerivationInput{{CandidateID: "candidate.synthetic.input", CandidateRevision: "1", SourcePaths: []semreg.SourcePathRef{src}}}}
		}
		point, result, err := EvaluateEMMABattery(cycle, input)
		if err != nil || result.Native == nil {
			t.Fatalf("site selector=%+v point=%+v result=%+v err=%v", input.Selector, point, result, err)
		}
		fields["native."+tc.name] = point.Native.Unsigned
		if tc.offset == 30368 {
			fields["native.soc_unit"] = result.Native.Unit
		}
		wantCandidate := true
		if tc.offset == 30360 {
			if point.Power == nil || *point.Power != battery {
				t.Fatalf("row used a different power observation: %+v", point.Power)
			}
			fields["native.signed_power"] = point.Native.Signed
			fields["native.power_sign_unspecified"] = point.Native.PolarityUnknown
			wantCandidate = battery.Derived
		}
		if (result.Candidate != nil) != wantCandidate {
			t.Fatalf("site selector=%+v result=%+v", input.Selector, result)
		}
		nativeValue := comparisonDecimal(t, result.Native.Value.Quantity.Number)
		if result.Candidate == nil {
			t.Logf("selector=%+v cycle=%d source=%s raw=%d native=%s %s semantic-absence=%s (%s) writes=0",
				input.Selector, point.Group.Cycle, cycle.Source, result.Native.Raw, nativeValue, result.Native.Unit, result.Reason, result.Detail)
		} else {
			t.Logf("selector=%+v cycle=%d source=%s raw=%d native=%s %s binding=%s subject=%s value=%s unit=%s provenance=%s writes=0",
				input.Selector, point.Group.Cycle, cycle.Source, result.Native.Raw, nativeValue, result.Native.Unit, result.Candidate.Key.FactID,
				*result.Candidate.Key.Dimensions[0].Value.Text, comparisonDecimal(t, result.Candidate.Value.Quantity.Number),
				result.Candidate.Value.Quantity.Unit, result.Candidate.Evidence[0].Kind)
		}
	}
	return fields
}

func emmaPriorReceipt(e huawei.ProviderGroupEvidence, origin time.Time) map[string]any {
	return map[string]any{"offset": e.Offset, "count": e.Quantity, "outcome": e.Outcome, "cycle": e.Cycle,
		"generation": e.Generation, "retained": e.Retained, "synthetic_sample_offset_ns": e.ReadAt.Sub(origin).Nanoseconds()}
}

func logEMMAPrior(t *testing.T, caseID string, input emmaPriorInput, fields map[string]any, resultFile *manifestresult.Result) {
	t.Helper()
	row := strings.TrimPrefix(caseID, "bb04-")
	if os.Getenv("MANIFEST_ROW") != row || os.Getenv("MANIFEST_ASSERTION") != "native" {
		t.Fatalf("unexpected EMMA comparison identity for %s", caseID)
	}
	// Local-move field pins are JSON values serialized as strings by the comparison tool.
	var expected map[string]string
	if err := json.Unmarshal([]byte(os.Getenv("MANIFEST_PINNED_FIELDS")), &expected); err != nil {
		t.Fatal(err)
	}
	key, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("MANIFEST_RESULT case=%s row=%s assertion=native", caseID, row)
	t.Logf("MANIFEST_INPUT raw=%s", key)
	names := make([]string, 0, len(fields))
	for name := range fields {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		payload, err := json.Marshal(map[string]any{"field": name, "expected": json.RawMessage(expected[name]), "observed": fields[name]})
		if err != nil {
			t.Fatal(err)
		}
		resultFile.Logf(t, "MANIFEST_FIELD %s", payload)
	}
}
