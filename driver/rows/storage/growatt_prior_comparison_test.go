package storage

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"os"
	"slices"
	"sort"
	"strings"
	"testing"

	wire "github.com/Project-Helianthus/helianthus-modbus"
	producer "github.com/Project-Helianthus/helianthus-modbusreg/driver/storage"
	"github.com/Project-Helianthus/helianthus-modbusreg/growatt"
	"github.com/Project-Helianthus/helianthus-modbusreg/internal/manifestresult"
)

type growattPriorInput struct {
	Base       []growattPriorSlice      `json:"base_slices"`
	Diagnostic []growattPriorSlice      `json:"diagnostic_slices"`
	Receipt    producer.Receipt         `json:"receipt"`
	Revision   growatt.BMSRevisionTuple `json:"revision"`
	Unit       byte                     `json:"unit"`
}

type growattPriorSlice struct {
	Offset uint16 `json:"pdu_offset"`
	Words  string `json:"words"`
}

func TestGrowattNativePriorComparison(t *testing.T) {
	raw, err := os.ReadFile("testdata/growatt_prior_comparison.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases map[string]growattPriorInput
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	requested := os.Getenv("MANIFEST_CASE")
	names := make([]string, 0, len(cases))
	for name := range cases {
		names = append(names, name)
	}
	sort.Strings(names)
	if requested != "" {
		if _, ok := cases[requested]; !ok {
			t.Fatalf("unknown Growatt prior comparison case %q", requested)
		}
		names = []string{requested}
	}
	for _, name := range names {
		resultFile := manifestresult.New(t, name, manifestresult.Retained)
		t.Run(name, func(t *testing.T) {
			input := cases[name]
			bus := &diagnosticBus{words: map[uint16][]uint16{}}
			for _, group := range [][]growattPriorSlice{input.Base, input.Diagnostic} {
				for _, slice := range group {
					encoded, err := hex.DecodeString(slice.Words)
					if err != nil || len(encoded)%2 != 0 {
						t.Fatalf("invalid words at %d: %v", slice.Offset, err)
					}
					for i := 0; i < len(encoded); i += 2 {
						bus.words[slice.Offset] = append(bus.words[slice.Offset], binary.BigEndian.Uint16(encoded[i:i+2]))
					}
				}
			}
			reader := producer.GrowattReader{Session: bus, Unit: input.Unit, Revision: input.Revision, Receipt: func() producer.Receipt { return input.Receipt }}
			status, err := reader.Acquire(context.Background())
			var observedError any
			if err != nil {
				observedError = err.Error()
				if len(status.Slices) != 0 || status.Diagnostic != nil {
					t.Fatalf("failed base acquisition produced status: %+v", status)
				}
			} else if len(status.Slices) != 4 {
				t.Fatalf("complete base lost slices: %+v", status.Slices)
			}
			if requested == "" {
				return
			}
			reads := make([][3]uint16, 0, len(bus.reads))
			for i, read := range bus.reads {
				reads = append(reads, [3]uint16{uint16(bus.units[i]), read.Offset, read.Count})
			}
			fields := map[string]any{
				"native.base_slices": status.Slices, "native.diagnostic": status.Diagnostic, "native.error": observedError,
				"native.reads": reads, "native.receipt": status.Receipt, "native.status_words": GrowattStatusWords(status),
			}
			if status.Diagnostic != nil {
				fields["native.raw_diagnostic_slices"] = status.Diagnostic.Typed.RawSlices()
			}
			logGrowattPrior(t, name, input, fields, resultFile)
		})
	}
}

func TestGrowattNativeMCPPriorSourceComparison(t *testing.T) {
	const caseID = "bb04-growatt-prior-native-mcp"
	const tool = "modbus_v1_growatt_bms_rs485_status_get"
	data, err := os.ReadFile("testdata/growatt_native_mcp_comparison.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Unit  byte                `json:"unit"`
		Words map[uint16][]uint16 `json:"reply_words"`
	}
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	revision := growatt.BMSRevisionTuple{Family: "1xSxxP ESS", FileRevision: "Rev2.01", HeaderVersion: "V2.0", CumulativeRevision: "2.02"}
	wantReads := []RegisterSelector{
		{wire.HoldingRegisters, 1, 7}, {wire.HoldingRegisters, 13, 29},
		{wire.HoldingRegisters, 256, 12}, {wire.HoldingRegisters, 269, 2},
	}
	observe := func(t *testing.T, unit byte, replies map[uint16][]uint16) (growatt.BMSTypedReadOnlyStatus, map[string]any) {
		t.Helper()
		bus := &diagnosticBus{words: replies}
		observer, err := growatt.NewBMSRS485RTUObserver(revision, unit, bus)
		if err != nil {
			t.Fatal(err)
		}
		status, err := observer.Observe(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		observation := status.NativeObservation()
		if observation.UnitID() != unit || observation.Revision() != revision || status.OutboundAllowed() {
			t.Fatalf("unexpected native identity: unit=%d revision=%+v outbound=%t", observation.UnitID(), observation.Revision(), status.OutboundAllowed())
		}
		if !slices.Equal(bus.reads, wantReads) {
			t.Fatalf("unexpected read sequence: %+v", bus.reads)
		}
		native := observation.Slices()
		if len(native) != len(wantReads) {
			t.Fatalf("observed %d slices, want %d", len(native), len(wantReads))
		}
		calls := make([][2]uint16, len(bus.reads))
		words := make(map[uint16][]uint16, len(native))
		for i, read := range bus.reads {
			slice := native[i]
			if bus.units[i] != unit || slice.Offset != read.Offset || !slices.Equal(slice.Words, replies[read.Offset]) {
				t.Fatalf("read %d lost unit, slice identity or reply words: unit=%d slice=%+v", i, bus.units[i], slice)
			}
			calls[i] = [2]uint16{read.Offset, read.Count}
			words[slice.Offset] = slice.Words
		}
		return status, map[string]any{"calls": calls, "reply_words": words, "tool": tool, "unit": observation.UnitID()}
	}
	status, input := observe(t, fixture.Unit, fixture.Words)
	if status.OperatingState != growatt.BMSStateCharging || status.SOCPercent != 75 {
		t.Fatalf("unexpected typed operating state: state=%s SOC=%d", status.OperatingState, status.SOCPercent)
	}
	if os.Getenv("MANIFEST_CASE") == caseID {
		logGrowattPrior(t, caseID, input, nil, nil)
		typed, err := json.Marshal(status)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("native.typed=%s native.read_count=%d native.write_count=0", typed, len(wantReads))
	}
	t.Run("alternate-unit-and-replies", func(t *testing.T) {
		replies := make(map[uint16][]uint16, len(wantReads))
		for _, read := range wantReads {
			words := slices.Clone(fixture.Words[read.Offset])
			words[len(words)-1] ^= 1
			replies[read.Offset] = words
		}
		observe(t, 8, replies)
	})
}

func logGrowattPrior(t *testing.T, caseID string, input any, fields map[string]any, resultFile *manifestresult.Result) {
	t.Helper()
	row := strings.TrimPrefix(caseID, "bb04-")
	if os.Getenv("MANIFEST_ROW") != row || os.Getenv("MANIFEST_ASSERTION") != "native" {
		t.Fatalf("unexpected Growatt prior comparison identity for %s", caseID)
	}
	var expected map[string]string
	if err := json.Unmarshal([]byte(os.Getenv("MANIFEST_PINNED_FIELDS")), &expected); err != nil {
		t.Fatalf("Growatt prior comparison requires independent expected fields: %v", err)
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
	sort.Strings(names)
	for _, name := range names {
		payload, err := json.Marshal(map[string]any{"field": name, "expected": json.RawMessage(expected[name]), "observed": fields[name]})
		if err != nil {
			t.Fatal(err)
		}
		resultFile.Logf(t, "MANIFEST_FIELD %s", payload)
	}
}
