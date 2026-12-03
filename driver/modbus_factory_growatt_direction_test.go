package driver

import (
	"context"
	"encoding/json"
	"os"
	"slices"
	"strconv"
	"testing"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/storage"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

type growattDirectionCase struct {
	Key       string
	Raw       uint16 `json:"raw_0x0013"`
	Native    string `json:"native_label"`
	Coarse    *string
	Direction *string
}

func TestManagedStorageReplaysDirectionTransitions(t *testing.T) {
	steps, counter := growattDirectionInputs(t)
	endpoint := new(recordedGrowattEndpoint)
	template := growattTestEndpoint(t).windows
	for _, step := range steps {
		endpoint.windows = append(endpoint.windows, growattDirectionReadWindows(t, template, counter, step.Raw)...)
	}
	ctx := context.Background()
	factory := new(Factory)
	plans, err := factory.Plan(growattTestConfig())
	if err != nil {
		t.Fatal(err)
	}
	instance, err := factory.Construct(ctx, plans[0])
	if err != nil {
		t.Fatal(err)
	}
	instance.(*growattInstance).open = func(config modbus.RTUProductionConfig) (growattEndpoint, error) {
		endpoint.admission = config.Admission
		return endpoint, nil
	}
	session := &growattTestSession{members: map[string]semdriver.NativeReader{}}
	if err := instance.Start(ctx, session); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { instance.Stop(ctx) })
	observe := session.methods["observe-growatt-storage"]
	if observe == nil {
		t.Fatal("configured storage did not register its observation method")
	}
	var operating, direction semreg.CandidateID
	var pack string
	for index, step := range steps {
		if index > 0 {
			session.committed = false
			reply, err := observe(ctx, []byte(`{}`))
			if index == len(steps)-1 {
				if err == nil || session.committed {
					t.Fatalf("%s: observation error = %v, committed = %v", step.Key, err, session.committed)
				}
				continue
			}
			if err != nil {
				t.Fatalf("%s: %v", step.Key, err)
			}
			var status storage.NativeStatus
			if err := json.Unmarshal(reply, &status); err != nil {
				t.Fatal(err)
			}
			if string(status.Status.OperatingState) != step.Native || status.Status.PackVoltageVolts != 52 {
				t.Fatalf("%s: native operating state %s, pack voltage %v", step.Key, status.Status.OperatingState, status.Status.PackVoltageVolts)
			}
		}
		if !session.committed {
			t.Fatalf("%s: observation did not commit", step.Key)
		}
		batch := session.batch
		nextOperating := checkGrowattDirectionSymbol(t, batch, step.Key, "storage.status.operating", step.Coarse, &pack)
		nextDirection := checkGrowattDirectionSymbol(t, batch, step.Key, "storage.status.charge_direction", step.Direction, &pack)
		if operating != "" && nextOperating == "" && !slices.Contains(batch.FactWithdrawals, operating) {
			t.Fatalf("%s: previous operating candidate %s was not withdrawn", step.Key, operating)
		}
		if direction != "" && nextDirection == "" && !slices.Contains(batch.FactWithdrawals, direction) {
			t.Fatalf("%s: previous direction candidate %s was not withdrawn", step.Key, direction)
		}
		operating, direction = nextOperating, nextDirection
	}
	// A rejected base observation cannot initiate any of the three diagnostic reads.
	const diagnosticWindows = 3
	if want := len(endpoint.windows) - diagnosticWindows; endpoint.reads != want {
		t.Fatalf("read %d windows, want %d including the unresolved base reads", endpoint.reads, want)
	}
}

func growattDirectionInputs(t *testing.T) ([]growattDirectionCase, uint16) {
	t.Helper()
	raw, err := os.ReadFile("storage/testdata/growatt_rs485_direction.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		StateRegister string   `json:"state_register"`
		OrderedPair   []string `json:"ordered_pair"`
		Cases         []growattDirectionCase
		Unresolved    growattDirectionCase
	}
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	address, err := strconv.ParseUint(fixture.StateRegister, 0, 16)
	if err != nil {
		t.Fatal(err)
	}
	keys := append(slices.Clone(fixture.OrderedPair), "discharging", "soft_starting")
	var steps []growattDirectionCase
	for _, key := range keys {
		index := slices.IndexFunc(fixture.Cases, func(step growattDirectionCase) bool { return step.Key == key })
		if index < 0 {
			t.Fatalf("missing direction vector %q", key)
		}
		steps = append(steps, fixture.Cases[index])
	}
	// The original MM02 negative operand is now a documented standby word
	// with a warning. Keep it alongside the still-unresolved reserved word.
	standby := "standby"
	steps = append(steps, growattDirectionCase{Key: "standby_with_warning", Raw: 9, Native: standby, Coarse: &standby}, fixture.Unresolved)
	return steps, uint16(address)
}

func growattDirectionReadWindows(t *testing.T, template []recordedGrowattWindow, address, state uint16) []recordedGrowattWindow {
	t.Helper()
	windows := slices.Clone(template)
	for index, window := range windows {
		if address >= window.Offset && int(address-window.Offset) < len(window.Words) {
			windows[index].Words = slices.Clone(window.Words)
			windows[index].Words[address-window.Offset] = state
			return windows
		}
	}
	t.Fatalf("register %#x is absent from the source windows", address)
	return nil
}

func checkGrowattDirectionSymbol(t *testing.T, batch semreg.PublicationBatch, step string, id semreg.DefinitionID, token *string, pack *string) semreg.CandidateID {
	t.Helper()
	var want *semreg.Symbol
	if token != nil {
		want = &semreg.Symbol{Known: true, Namespace: id, Token: *token}
	}
	candidateID := assertGrowattReplaySymbol(t, batch, step, id, want)
	for _, candidate := range batch.FactUpserts {
		if candidate.CandidateID != candidateID {
			continue
		}
		if len(candidate.Key.Dimensions) != 1 || candidate.Key.Dimensions[0].ID != "storage.dimension.pack" ||
			candidate.Key.Dimensions[0].Value.Text == nil {
			t.Fatalf("%s %s: missing pack dimension", step, id)
		}
		value := *candidate.Key.Dimensions[0].Value.Text
		if *pack != "" && *pack != value {
			t.Fatalf("%s %s: pack changed from %s to %s", step, id, *pack, value)
		}
		*pack = value
	}
	return candidateID
}

func assertGrowattReplaySymbol(t *testing.T, batch semreg.PublicationBatch, step string, id semreg.DefinitionID, want *semreg.Symbol) semreg.CandidateID {
	t.Helper()
	var candidateID semreg.CandidateID
	for _, candidate := range batch.FactUpserts {
		if candidate.Key.FactID != id {
			continue
		}
		if candidateID != "" || want == nil || candidate.Value == nil || candidate.Value.Symbol == nil || *candidate.Value.Symbol != *want {
			t.Errorf("%s %s: unexpected publication %+v", step, id, candidate)
		}
		candidateID = candidate.CandidateID
	}
	if want != nil && candidateID == "" {
		t.Errorf("%s %s: missing symbol %+v", step, id, *want)
	}
	return candidateID
}
