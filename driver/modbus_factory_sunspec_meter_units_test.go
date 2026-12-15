package driver

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"slices"
	"strings"
	"time"

	"github.com/Project-Helianthus/helianthus-modbusreg/internal/sunspecfixture"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
	"testing"
)

func TestManagedSunSpecMeterUnitPlan(t *testing.T) {
	factory := new(Factory)
	base := sunSpecTestConfig(json.RawMessage(`{"endpoint":"tcp://fixture.invalid:502","dial_timeout":1000000000}`))
	want, err := factory.Plan(base)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name, meters string
		valid        bool
	}{
		{"external unit is independent", `{"unit":240,"position":2,"role":"grid_connection","grid_connection":"grid-east"}`, true},
		{"same position on different units", `{"unit":200,"position":2,"role":"feeder"},{"unit":240,"position":2,"role":"feeder"}`, true},
		{"same unit with different positions", `{"unit":200,"position":2,"role":"feeder"},{"unit":200,"position":3,"role":"feeder"}`, true},
		{"explicit inverter unit", `{"unit":1,"position":6,"role":"grid_connection","grid_connection":"grid-east"}`, true},
		{"zero unit", `{"unit":0,"position":2}`, false},
		{"reserved unit", `{"unit":248,"position":2}`, false},
		{"zero position", `{"unit":200,"position":0}`, false},
		{"common position", `{"unit":200,"position":1}`, false},
		{"duplicate unit and position", `{"unit":200,"position":2,"role":"feeder"},{"unit":200,"position":2}`, false},
		{"duplicate inherited unit and position", `{"position":2},{"unit":1,"position":2}`, false},
		{"duplicate grid assignment", `{"unit":200,"position":2,"role":"grid_connection","grid_connection":"grid-east"},{"unit":240,"position":2,"role":"grid_connection","grid_connection":"grid-east"}`, false},
		{"undeclared grid assignment", `{"unit":200,"position":2,"role":"grid_connection","grid_connection":"other"}`, false},
		{"grid assigned to feeder", `{"unit":200,"position":2,"role":"feeder","grid_connection":"grid-east"}`, false},
		{"unknown role", `{"unit":200,"position":2,"role":"unknown"}`, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			cfg := base
			cfg.Options = meterUnitOptions(c.meters, "")
			got, err := factory.Plan(cfg)
			if !c.valid {
				if err == nil {
					t.Fatal("invalid meter assignment was accepted")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(got[0].Transports) != 1 || got[0].Transports[0] != want[0].Transports[0] {
				t.Fatalf("meter assignment changed the transport claim: %+v", got)
			}
			instance, err := factory.Construct(context.Background(), got[0])
			if err != nil {
				t.Fatal(err)
			}
			units := instance.(*sunSpecInstance).config.options.Units
			if len(units) != 1 || units[0] != 1 {
				t.Fatalf("meter assignment changed the inverter units: %v", units)
			}
		})
	}
}

func meterUnitOptions(meters, extra string) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{"label":"east","family":"sunspec","units":[1],%s
		"meter":{"site":"site-east","grid_connections":["grid-east"],"meters":[%s],"freshness":{"policy_id":"test.meter","version":"1.0.0","fresh_for_ns":"60000000000","retain_for_ns":"120000000000","max_wall_uncertainty_ns":"0"}},
		"pv":{"system":"solar-array","freshness":{"policy_id":"test.pv","version":"1.0.0","fresh_for_ns":"60000000000","retain_for_ns":"120000000000","max_wall_uncertainty_ns":"0"}}}`, extra, meters))
}

func TestManagedSunSpecExternalMeterAcquisition(t *testing.T) {
	for _, c := range []struct {
		name    string
		unit    byte
		model   uint16
		startup string
		bad     []string
	}{
		{"Datamanager integer meter", 240, 203, "good", []string{"partial"}},
		{"GEN24 floating-point meter", 200, 213, "unrepresentable", []string{"missing", "wrong unit"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			listener := mixedReplayListener(t)
			inverter := sunSpecStorageTestImage(t)[:207]
			inverter[205], inverter[206] = 0xffff, 0
			phases := append([]string{c.startup, "good"}, c.bad...)
			common := sunspecfixture.CommonWords(t, sunspecfixture.Registry(t), "Fronius", "Meter family", "")
			replay := make(chan meterUnitReplay, 1)
			go func() {
				peer, err := listener.Accept()
				if err != nil {
					replay <- meterUnitReplay{err: err}
					return
				}
				defer func() { _ = peer.Close() }()
				replay <- serveMeterUnit(peer, inverter, common, c.unit, c.model, phases)
			}()
			cfg := sunSpecTestConfig(mixedReplayTransport(t, listener))
			cfg.Options = meterUnitOptions(fmt.Sprintf(`{"unit":%[1]d,"position":3,"role":"feeder"},{"unit":%[1]d,"position":2,"role":"grid_connection","grid_connection":"grid-east"}`, c.unit),
				`"sunspec_models":[1,103,121,123,124],"pacing":{"cycle":3600000000000,"backoff_floor":1000000000,"backoff_ceiling":30000000000},
				"storage":{"battery":"battery-east","segments":[{"position":1,"pack":"pack-east"}],
				"freshness":{"policy_id":"test.storage","version":"1.0.0","fresh_for_ns":"60000000000","retain_for_ns":"120000000000","max_wall_uncertainty_ns":"0"}},`)
			instance, session := startSunSpecTestInstance(t, ctx, cfg)
			running := instance.(*sunSpecInstance)
			pv := meterUnitFact(t, session.batches, "pv.ac.aggregate_active_power")
			first := meterUnitFacts(session.batches, "infrastructure.power.pcc")
			if got := len(first); (c.startup == "good" && got != 1) || (c.startup != "good" && got != 0) {
				t.Fatalf("startup with %s meter published %d PCC readings", c.startup, got)
			}
			if len(first) != 0 {
				assertMeterUnitPower(t, first[0], pv, "15", 1)
			}
			assertMeterUnitSettings(t, ctx, session)
			from := len(session.batches)
			running.refresh(ctx)
			pv = meterUnitFact(t, session.batches[from:], "pv.ac.aggregate_active_power")
			meter := meterUnitFact(t, session.batches[from:], "infrastructure.power.pcc")
			if c.model == 203 {
				assertMeterUnitPower(t, meter, pv, "25", 1)
				if meter.CandidateID != first[0].CandidateID || meter.Times.ReceivedAt == first[0].Times.ReceivedAt || meter.Revision == first[0].Revision {
					t.Fatal("successful refresh did not advance the existing meter candidate")
				}
			} else {
				assertMeterUnitPower(t, meter, pv, "-855", -1)
			}
			local := fmt.Sprintf("unit-%d.position-2:meter.ac.power.active.total", c.unit)
			reader := session.members[local]
			if reader == nil || session.members["unit-1.position-2:meter.ac.power.active.total"] != nil {
				t.Fatalf("native read is not attached to %s", local)
			}
			native, err := reader(ctx)
			if err != nil || !json.Valid(native) {
				t.Fatalf("native meter read = %s (%v)", native, err)
			}
			if !slices.ContainsFunc(session.links, func(link semdriver.LinkClaim) bool {
				return link.Key.Type.ID == "infrastructure.relation.grid_connection_meter"
			}) {
				t.Fatal("configured grid role did not produce the grid to meter relation")
			}

			for _, failed := range c.bad {
				from = len(session.batches)
				running.refresh(ctx)
				pv = assertMeterUnitFailure(t, session.batches[from:], pv, meter, failed)
				after, err := reader(ctx)
				if err != nil || !bytes.Equal(native, after) {
					t.Fatalf("meter failure changed the retained native observation: %s (%v)", after, err)
				}
			}
			if report := instance.Stop(ctx); !report.Confirmed || report.Err != nil {
				t.Fatalf("stop: %+v", report)
			}
			select {
			case outcome := <-replay:
				if outcome.err != nil {
					t.Fatal(outcome.err)
				}
				if len(outcome.digests) != 1+len(first) || outcome.writes != 2 {
					t.Fatalf("replayed %d complete meter walks and %d unit 1 writes", len(outcome.digests), outcome.writes)
				}
				for i, candidate := range append(first, meter) {
					if !slices.ContainsFunc(candidate.Evidence, func(ev semreg.EvidenceRef) bool {
						return ev.Kind == "evidence.sunspec.register_acquisition" && ev.Digest == outcome.digests[i]
					}) {
						t.Fatalf("meter observation %d lost its own response provenance", i)
					}
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		})
	}
}

func assertMeterUnitFailure(t *testing.T, batches []semreg.PublicationBatch, pv, meter semreg.FactCandidate, mode string) semreg.FactCandidate {
	t.Helper()
	current := meterUnitFact(t, batches, "pv.ac.aggregate_active_power")
	if current.Times.ReceivedAt == pv.Times.ReceivedAt || current.Revision == pv.Revision {
		t.Fatal("optional meter failure prevented inverter refresh")
	}
	if len(meterUnitFacts(batches, "infrastructure.power.pcc")) != 0 {
		t.Fatalf("meter failure %q republished the prior PCC value as fresh", mode)
	}
	for _, batch := range batches {
		if slices.Contains(batch.FactWithdrawals, meter.CandidateID) {
			t.Fatal("optional meter failure withdrew the last good candidate")
		}
	}
	return current
}

func assertMeterUnitSettings(t *testing.T, ctx context.Context, session *recordingTCPTestSession) {
	t.Helper()
	for _, operation := range []semreg.DefinitionID{
		"pv.operation.set_active_power_limit", "storage.operation.set_charge_limit", "storage.operation.set_discharge_limit",
	} {
		if !slices.ContainsFunc(session.routes, func(route semdriver.SettingRoute) bool { return route.Operation.ID == operation }) {
			t.Fatalf("unit 1 setting %s was not registered", operation)
		}
	}
	for method, input := range map[semdriver.MemberID]string{
		"east.m123.o2.WMaxLim_Ena": `{"word":1}`,
		"east.m124.o3.InWRte":      `{"coefficient":10,"exponent":0}`,
	} {
		invoke := session.methods[method]
		if invoke == nil {
			t.Fatalf("unit 1 native setting %s was not registered", method)
		}
		if data, err := invoke(ctx, []byte(input)); err != nil || !bytes.Contains(data, []byte(`"readback":"match"`)) {
			t.Fatalf("unit 1 write and readback for %s: %s (%v)", method, data, err)
		}
	}
}

func assertMeterUnitPower(t *testing.T, meter, pv semreg.FactCandidate, coefficient string, exponent int) {
	t.Helper()
	power := meter.Value.Quantity
	if power == nil || power.Unit != "unit.watt" || string(power.Number.Coefficient) != coefficient || int(power.Number.Exponent10) != exponent {
		t.Fatalf("PCC power = %+v, want %s × 10^%d W", power, coefficient, exponent)
	}
	if meter.SourceEpochID == nil || pv.SourceEpochID == nil || *meter.SourceEpochID != *pv.SourceEpochID ||
		meter.Times.ReceiptMonotonic.ClockEpochID != pv.Times.ReceiptMonotonic.ClockEpochID ||
		meter.Times.ReceivedAt == pv.Times.ReceivedAt || meter.Quality.Freshness != semreg.FreshnessFresh {
		t.Fatalf("meter did not carry its own fresh receipt on the shared source: %+v", meter.Times)
	}
}

func meterUnitFacts(batches []semreg.PublicationBatch, element semreg.DefinitionID) []semreg.FactCandidate {
	var facts []semreg.FactCandidate
	for _, batch := range batches {
		for _, fact := range batch.FactUpserts {
			if fact.Key.FactID == element {
				facts = append(facts, fact)
			}
		}
	}
	return facts
}

func meterUnitFact(t *testing.T, batches []semreg.PublicationBatch, element semreg.DefinitionID) semreg.FactCandidate {
	t.Helper()
	facts := meterUnitFacts(batches, element)
	if len(facts) != 1 {
		t.Fatalf("published %d %s readings, want one", len(facts), element)
	}
	return facts[0]
}

type meterUnitReplay struct {
	digests []semreg.Digest
	writes  int
	err     error
}

func serveMeterUnit(peer net.Conn, inverter, common []uint16, unit byte, model uint16, phases []string) (result meterUnitReplay) {
	length := uint16(105)
	if model == 213 {
		length = 124
	}
	meter := make([]uint16, 69+int(length)+4)
	copy(meter, sunSpecTestImage()[:2])
	copy(meter[2:], common)
	meter[69], meter[70], meter[len(meter)-2] = model, length, 0xffff
	if model == 203 {
		meter[87], meter[91] = 15, 1
		meter[108], meter[116] = 20, 100
	}
	windows := [][2]uint16{{0, 2}, {2, 2}, {4, 65}, {69, 2}, {71, length}, {71 + length, 2}}
	var evidence []string
	var request [12]byte
	phase, window := 0, 0
	for {
		if _, err := io.ReadFull(peer, request[:]); err != nil {
			if err != io.EOF || phase != len(phases) {
				result.err = fmt.Errorf("peer closed at meter phase %d of %d: %w", phase, len(phases), err)
			}
			return result
		}
		address, count := binary.BigEndian.Uint16(request[8:10])-40000, binary.BigEndian.Uint16(request[10:12])
		image := inverter
		mode := "good"
		switch request[6] {
		case 1:
			if request[7] == 16 && int(address)+int(count) <= len(inverter) {
				if !ackSunSpecWrite(peer, inverter[address:address+count], request[:]) {
					result.err = fmt.Errorf("failed to acknowledge inverter write")
					return result
				}
				result.writes++
				continue
			}
		case unit:
			if request[7] != 3 || phase >= len(phases) || windows[window] != [2]uint16{address, count} {
				result.err = fmt.Errorf("unexpected meter request in phase %d window %d: %x", phase, window, request)
				return result
			}
			image = meter
			if window == 0 && model == 213 {
				watts := float32(-85.5)
				if phases[phase] == "unrepresentable" {
					watts = 1e-21
				}
				bits := math.Float32bits(watts)
				meter[97], meter[98] = uint16(bits>>16), uint16(bits)
			}
			if phase == 1 && model == 203 {
				meter[87] = 25
			}
			if (phases[phase] == "missing" && window == 0) || window == len(windows)-1 {
				mode = phases[phase]
			}
		default:
			result.err = fmt.Errorf("unexpected unit %d", request[6])
			return result
		}
		if request[7] != 3 || count == 0 || int(address)+int(count) > len(image) {
			result.err = fmt.Errorf("unexpected register read: %x", request)
			return result
		}
		response := slices.Clone(request[:4])
		if mode == "missing" || mode == "partial" {
			response = append(response, 0, 3, request[6], 0x83, 2)
		} else {
			responseUnit := request[6]
			if mode == "wrong unit" {
				responseUnit = 1
			}
			response = binary.BigEndian.AppendUint16(response, 3+count*2)
			response = append(response, responseUnit, 3, byte(count*2))
			for _, word := range image[address : address+count] {
				response = binary.BigEndian.AppendUint16(response, word)
			}
		}
		if _, result.err = peer.Write(response); result.err != nil {
			return result
		}
		if request[6] == unit {
			window++
			evidence = append(evidence, fmt.Sprintf("sha256:%x", sha256.Sum256(response)))
			if window == len(windows) || mode == "missing" {
				if mode == "good" {
					result.digests = append(result.digests, semreg.Digest(fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(strings.Join(evidence, "\n"))))))
				}
				phase, window, evidence = phase+1, 0, nil
			}
		}
	}
}
