package pv

import (
	"encoding/binary"
	"encoding/json"
	"os"
	"testing"

	reg "github.com/Project-Helianthus/helianthus-modbusreg"
	"github.com/Project-Helianthus/helianthus-modbusreg/sunspec"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	infra "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/packs/infrastructure"
	pvpack "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/packs/pv"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/roweval"
)

func TestSunSpecDERMeasurementRows(t *testing.T) {
	registry, err := sunspec.NewStandardSunSpecDecoderRegistry(sunspec.ModelsRevisionV2)
	if err != nil {
		t.Fatal(err)
	}
	const policy = "pv.telemetry.fast.v1"
	roles := roweval.Roles{Subjects: map[string]roweval.RoleBinding{}, Catalog: []semreg.DefinitionIndex{pvpack.New().Definitions(), infra.New().Definitions()}}
	for _, role := range []string{"system", "inverter", "phase", "line_pair", "input"} {
		roles.Subjects[role] = roweval.RoleBinding{ServiceInstance: semreg.ServiceInstanceID("service.synthetic." + role)}
	}
	descriptors := SunSpecDescriptors()
	table, err := SunSpecDERACRows(registry, 2, policy)
	if err != nil {
		t.Fatal(err)
	}
	if err := roweval.ValidateTable(table, descriptors, roles); err != nil {
		t.Fatal(err)
	}
	var vectors struct {
		Read []struct {
			Name, Value                      string
			Unit                             semreg.DefinitionID
			Model, Offset, Count, BlockWords uint16
			Occurrence                       uint32
			Words                            map[uint16]uint16
		}
	}
	data, err := os.ReadFile("sunspec_der_vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &vectors); err != nil {
		t.Fatal(err)
	}
	common := make([]uint16, 68)
	common[0], common[1] = 1, 66
	for _, v := range vectors.Read {
		t.Run(v.Name, func(t *testing.T) {
			words := make([]uint16, v.BlockWords)
			for offset, word := range v.Words {
				words[offset] = word
			}
			snap := replayDER(t, common, words)
			model, err := registry.DecodeOccurrence(snap.Occurrences()[1])
			if err != nil {
				t.Fatal(err)
			}
			table, compact, err := SunSpecDERPVPortRows(model, 1, policy)
			if err != nil {
				t.Fatal(err)
			}
			if err := roweval.ValidateTable(table, descriptors, roles); err != nil {
				t.Fatal(err)
			}
			if _, _, err := SunSpecDERPVPortRows(model, 2, policy); err == nil {
				t.Fatal("storage port admitted as PV")
			}
			var payload []byte
			for _, word := range compact {
				payload = binary.BigEndian.AppendUint16(payload, word)
			}
			a := roweval.Acquired[SunSpecSelector]{
				Selector: SunSpecSelector{3, v.Model, v.Occurrence, v.Offset, v.Count}, Payload: payload,
				Roles: roles, Descriptors: descriptors, Template: testCandidate(policy, payload),
				Coordinates: map[string]string{"input-resource": "resource:synthetic-port"},
			}
			got, err := roweval.Evaluate(table, a)
			if err != nil || got.Candidate == nil || got.Candidate.Key.FactID != "pv.dc.voltage" {
				t.Fatalf("reading = %+v, %v", got, err)
			}
			q := got.Candidate.Value.Quantity
			if q == nil || q.Unit != v.Unit || q.Number.Coefficient != v.Value || q.Number.Exponent10 != 0 || got.Native.Raw != 4150 {
				t.Fatalf("quantity = %+v native = %+v", q, got.Native)
			}
		})
	}
}
func replayDER(t *testing.T, blocks ...[]uint16) sunspec.ChainSnapshot {
	t.Helper()
	const base = uint16(40000)
	raw := []uint16{0x5375, 0x6e53}
	ids := make([]uint16, 0, len(blocks))
	for _, b := range blocks {
		raw = append(raw, b...)
		ids = append(ids, b[0])
	}
	raw = append(raw, 0xffff, 0)
	plan, err := sunspec.NewListedChainPlan(ids, []uint16{base}, sunspec.ChainLimits{MaxTotalWords: uint32(len(raw)), MaxOccurrences: uint32(len(blocks))})
	if err != nil {
		t.Fatal(err)
	}
	c := sunspec.NewChain(plan)
	id := uint64(1000)
	for step := 0; step < len(raw)+2; step++ {
		next := c.NextRequests()
		if len(next) != 1 {
			t.Fatalf("pending requests=%d", len(next))
		}
		q := next[0]
		start := int(q.Address()) - int(base)
		view, err := reg.NewLogicalViewSnapshot(reg.LogicalViewRecord{LogicalViewID: id, WireResponseID: id + 100, PhysicalRequestID: id + 200, Endpoint: "fixture-endpoint", ConnectionID: 4,
			Transport: reg.TransportTCP, TransportGeneration: 5, UnitID: 1, RequestedFunction: reg.FunctionReadHoldingRegisters, ReceivedFunction: reg.FunctionReadHoldingRegisters, Table: reg.HoldingRegisters,
			PhysicalOffset: q.Address(), PhysicalWordCount: q.WordCount(), AuthorizationScope: "fixture-read-only", PollGeneration: 6, DeadlineIdentity: 7,
			LogicalOffset: q.Address(), LogicalWordCount: q.WordCount(), SliceWordCount: q.WordCount(), Words: raw[start : start+int(q.WordCount())], WireResponseBytes: []byte{3, byte(q.WordCount() * 2)}})
		if err != nil {
			t.Fatal(err)
		}
		snap, err := c.AdmitReplay(q, view)
		if err != nil {
			t.Fatal(err)
		}
		id++
		if len(snap.RawWords()) != 0 {
			return snap
		}
	}
	t.Fatal("chain did not terminate")
	return sunspec.ChainSnapshot{}
}
