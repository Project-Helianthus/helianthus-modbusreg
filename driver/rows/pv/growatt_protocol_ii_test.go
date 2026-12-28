package pv

import (
	"encoding/binary"
	"encoding/json"
	"os"
	"strconv"
	"testing"

	"github.com/Project-Helianthus/helianthus-modbusreg/growatt"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	pvpack "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/packs/pv"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/roweval"
)

func TestProtocolIIPVInputsAndTemperature(t *testing.T) {
	var vectors struct {
		Read []struct {
			Name          string
			Input, Offset uint16
			Words         []uint16
			Fact, Unit    semreg.DefinitionID
			Coefficient   string
			Exponent10    int32
		}
	}
	raw, err := os.ReadFile("growatt_protocol_ii_vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &vectors); err != nil {
		t.Fatal(err)
	}
	words := make([]uint16, 250)
	words[0] = 1
	for _, v := range vectors.Read {
		copy(words[v.Offset:], v.Words)
	}
	app, err := growatt.NewProtocolIIFC04Applicability(growatt.ProtocolIIAdmissionInput{ConfiguredFamily: "MAX", ConfiguredUnit: 1})
	if err != nil {
		t.Fatal(err)
	}
	telemetry, err := growatt.DecodeGrowattProtocolIIFC04Telemetry(growatt.ProtocolIIIdentityObservation{}, app, growatt.ProtocolIIFC04Slice{Words: words})
	if err != nil {
		t.Fatal(err)
	}
	const policy = "pv.telemetry.fast.v1"
	table, payload, err := ProtocolIIRows(telemetry, policy)
	if err != nil {
		t.Fatal(err)
	}
	roles := roweval.Roles{
		Subjects: map[string]roweval.RoleBinding{
			"inverter": {ServiceInstance: "service.synthetic.inverter"},
			"input":    {ServiceInstance: "service.synthetic.input"},
			"phase":    {ServiceInstance: "service.synthetic.phase"},
			"system":   {ServiceInstance: "service.synthetic.system"},
		},
		Catalog: []semreg.DefinitionIndex{pvpack.New().Definitions()},
	}
	desc := RegisterReadDescriptors[ProtocolIISelector]()
	if err := roweval.ValidateTable(table, desc, roles); err != nil {
		t.Fatal(err)
	}
	for _, v := range vectors.Read {
		t.Run(v.Name, func(t *testing.T) {
			count := uint16(len(v.Words))
			input := "resource:synthetic-input-" + strconv.Itoa(int(v.Input))
			a := roweval.Acquired[ProtocolIISelector]{
				Selector: ProtocolIISelector{4, v.Offset, count, v.Input},
				Payload:  payload, Descriptors: desc, Roles: roles, Template: testCandidate(policy, payload),
				Coordinates: map[string]string{"input-resource": input, "inverter-resource": "resource:synthetic-inverter"},
			}
			got, err := roweval.Evaluate(table, a)
			if err != nil || got.Candidate == nil || got.Native == nil {
				t.Fatalf("reading = %+v, %v", got, err)
			}
			wantRaw := uint64(v.Words[0])
			if count == 2 {
				wantRaw = wantRaw<<16 | uint64(v.Words[1])
			}
			q := got.Candidate.Value.Quantity
			if got.Native.Raw != wantRaw || q == nil || q.Number.Coefficient != v.Coefficient || q.Number.Exponent10 != v.Exponent10 || q.Unit != v.Unit || got.Candidate.Key.FactID != v.Fact {
				t.Fatalf("candidate = %+v, quantity = %+v, native = %+v", got.Candidate, q, got.Native)
			}
			for field, miss := range map[string]ProtocolIISelector{
				"function": {3, v.Offset, count, v.Input},
				"offset":   {4, 250, count, v.Input},
				"count":    {4, v.Offset, count + 1, v.Input},
				"input":    {4, v.Offset, count, v.Input + 1},
			} {
				a.Selector = miss
				got, err := roweval.Evaluate(table, a)
				if err != nil || got.Reason != roweval.ReasonNoMatch || got.Native != nil {
					t.Errorf("mismatched %s evaluated: %+v, %v", field, got, err)
				}
			}
		})
	}
}

func TestProtocolIIInverterStateVectors(t *testing.T) {
	var vectors struct {
		State []struct {
			Code  uint16
			Fact  semreg.DefinitionID
			Token string
		}
	}
	raw, err := os.ReadFile("growatt_protocol_ii_vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &vectors); err != nil {
		t.Fatal(err)
	}
	app, err := growatt.NewProtocolIIFC04Applicability(growatt.ProtocolIIAdmissionInput{ConfiguredFamily: "MAX", ConfiguredUnit: 1})
	if err != nil {
		t.Fatal(err)
	}
	roles := roweval.Roles{Subjects: map[string]roweval.RoleBinding{"inverter": {ServiceInstance: "service.synthetic.inverter"}}, Catalog: []semreg.DefinitionIndex{pvpack.New().Definitions()}}
	const policy = "pv.telemetry.fast.v1"
	for _, v := range vectors.State {
		t.Run(v.Token, func(t *testing.T) {
			words := make([]uint16, 250)
			words[0] = v.Code
			telemetry, err := growatt.DecodeGrowattProtocolIIFC04Telemetry(growatt.ProtocolIIIdentityObservation{}, app, growatt.ProtocolIIFC04Slice{Words: words})
			if err != nil {
				t.Fatal(err)
			}
			table, payload, err := ProtocolIIRows(telemetry, policy)
			if err != nil {
				t.Fatal(err)
			}
			got, err := roweval.Evaluate(table, roweval.Acquired[ProtocolIISelector]{
				Selector: ProtocolIISelector{4, 0, 1, 0}, Payload: payload, Roles: roles, Descriptors: RegisterReadDescriptors[ProtocolIISelector](),
				Template: testCandidate(policy, payload), Coordinates: map[string]string{"inverter-resource": "resource:synthetic-inverter"},
			})
			if err != nil || got.Native == nil || got.Native.Raw != uint64(v.Code) || got.Candidate == nil || got.Candidate.Key.FactID != v.Fact || got.Candidate.Value.Symbol == nil {
				t.Fatalf("state = %+v, %v", got, err)
			}
			if symbol, want := *got.Candidate.Value.Symbol, (semreg.Symbol{Namespace: v.Fact, Token: v.Token, Known: true}); symbol != want {
				t.Fatalf("published symbol = %+v, want %+v", symbol, want)
			}
		})
	}
}

func TestProtocolIIUndocumentedRunStateHasNoSymbol(t *testing.T) {
	app, err := growatt.NewProtocolIIFC04Applicability(growatt.ProtocolIIAdmissionInput{ConfiguredFamily: "MAX", ConfiguredUnit: 1})
	if err != nil {
		t.Fatal(err)
	}
	const policy = "pv.telemetry.fast.v1"
	roles := roweval.Roles{Subjects: map[string]roweval.RoleBinding{"inverter": {ServiceInstance: "service.synthetic.inverter"}}, Catalog: []semreg.DefinitionIndex{pvpack.New().Definitions()}}
	for _, documented := range []uint16{0, 1, 3} {
		words := make([]uint16, 250)
		words[0] = documented
		telemetry, err := growatt.DecodeGrowattProtocolIIFC04Telemetry(growatt.ProtocolIIIdentityObservation{}, app, growatt.ProtocolIIFC04Slice{Words: words})
		if err != nil {
			t.Fatal(err)
		}
		table, payload, err := ProtocolIIRows(telemetry, policy)
		if err != nil {
			t.Fatal(err)
		}
		for _, code := range []uint16{2, 4, 0xffff} {
			words[0] = code
			if _, err := growatt.DecodeGrowattProtocolIIFC04Telemetry(growatt.ProtocolIIIdentityObservation{}, app, growatt.ProtocolIIFC04Slice{Words: words}); err == nil {
				t.Errorf("run state %d gives telemetry", code)
			}
			binary.BigEndian.PutUint16(payload, code)
			got, err := roweval.Evaluate(table, roweval.Acquired[ProtocolIISelector]{
				Selector: ProtocolIISelector{4, 0, 1, 0}, Payload: payload, Roles: roles, Descriptors: RegisterReadDescriptors[ProtocolIISelector](),
				Template: testCandidate(policy, payload), Coordinates: map[string]string{"inverter-resource": "resource:synthetic-inverter"},
			})
			if err != nil || got.Native == nil || got.Native.Raw != uint64(code) || got.Candidate != nil || got.Reason != roweval.ReasonConversion {
				t.Errorf("run state %d in the table of %d = %+v, %v", code, documented, got, err)
			}
		}
	}
}
