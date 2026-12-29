package driver

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/life"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/tree"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// protocolIIPointWords is a synthetic FC04 image with a word in every kind of
// row, the rows without a point included.
func protocolIIPointWords() []uint16 {
	words := make([]uint16, 250)
	for offset, word := range map[int]uint16{
		0: 1, 1: 1, 2: 2, 3: 101, 4: 42, 6: 35, 31: 3333, 32: 7, 33: 1, 34: 4, 36: 325, 37: 5003,
		38: 2301, 39: 12, 41: 777, 42: 2302, 43: 13, 46: 2303, 47: 14, 50: 4001, 51: 4002, 52: 4003,
		54: 75, 55: 1, 56: 25, 58: 9, 60: 11, 62: 12, 88: 13, 90: 14, 92: 26, 93: 255, 94: 412, 97: 3, 98: 3801, 99: 3799,
		100: 9000, 101: 87, 103: 900, 104: 1, 113: 64, 142: 5001, 143: 0xfff6, 172: 5002, 173: 15, 200: 1500, 204: 21,
		207: 31, 208: 32, 209: 33, 211: 5, 216: 41, 217: 42, 218: 43, 220: 6, 225: 51, 226: 52, 227: 53,
		231: 8, 232: 0xffff, 233: 0xfff6, 235: 9, 237: 10,
	} {
		words[offset] = word
	}
	return words
}

// protocolIIPointValues states the points of protocolIIPointWords from the
// scales of the input register table.
var protocolIIPointValues = map[string]wantPoint{
	"inverter/aggregate_pv_input_power": {"6553.8", "unit.watt"}, "inverter/aggregate_output_power": {"32.5", "unit.watt"},
	"inverter/output_power_limit": {"90", "unit.watt"}, "inverter/real_output_power_percent": {"87", "unit.percent"},
	"inverter/grid_frequency":  {"50.03", "unit.hertz"},
	"inverter/phase_1_voltage": {"230.1", "unit.volt"}, "inverter/phase_2_voltage": {"230.2", "unit.volt"}, "inverter/phase_3_voltage": {"230.3", "unit.volt"},
	"inverter/phase_1_current": {"1.2", "unit.ampere"}, "inverter/phase_2_current": {"1.3", "unit.ampere"}, "inverter/phase_3_current": {"1.4", "unit.ampere"},
	"inverter/line_voltage_rs": {"400.1", "unit.volt"}, "inverter/line_voltage_st": {"400.2", "unit.volt"}, "inverter/line_voltage_tr": {"400.3", "unit.volt"},
	"inverter/generated_energy_today": {"7.5", "unit.kilowatt_hour"}, "inverter/generated_energy_total": {"6556.1", "unit.kilowatt_hour"},
	"inverter/pv_energy_total": {"2.6", "unit.kilowatt_hour"}, "inverter/total_work_time": {"4.5", "unit.second"},
	"inverter/inverter_temperature": {"298.65", "unit.kelvin"},
	// Three times 0.1 is no exact float.
	"inverter/battery_voltage": {"0.3", "unit.volt"}, "inverter/positive_bus_voltage": {"380.1", "unit.volt"},
	"inverter/negative_bus_voltage": {"379.9", "unit.volt"}, "inverter/pid_bus_voltage": {"2.1", "unit.volt"},
	"inverter/phase_r_load_current": {"3.1", "unit.ampere"}, "inverter/phase_s_load_current": {"3.2", "unit.ampere"}, "inverter/phase_t_load_current": {"3.3", "unit.ampere"},
	"inverter/phase_r_load_harmonic_current": {"4.1", "unit.ampere"}, "inverter/phase_s_load_harmonic_current": {"4.2", "unit.ampere"},
	"inverter/phase_t_load_harmonic_current": {"4.3", "unit.ampere"}, "inverter/phase_r_compensated_harmonic_current": {"5.1", "unit.ampere"},
	"inverter/phase_s_compensated_harmonic_current": {"5.2", "unit.ampere"}, "inverter/phase_t_compensated_harmonic_current": {"5.3", "unit.ampere"},
	"inverter/pv_input_voltage[1]": {"10.1", "unit.volt"}, "inverter/pv_input_voltage[8]": {"333.3", "unit.volt"},
	"inverter/pv_input_current[1]": {"4.2", "unit.ampere"}, "inverter/pv_input_current[8]": {"0.7", "unit.ampere"},
	"inverter/pv_input_power[1]": {"3.5", "unit.watt"}, "inverter/pv_input_power[8]": {"6554", "unit.watt"},
	"inverter/pv_input_energy_today[1]": {"1.1", "unit.kilowatt_hour"}, "inverter/pv_input_energy_today[8]": {"1.3", "unit.kilowatt_hour"},
	"inverter/pv_input_energy_total[1]": {"1.2", "unit.kilowatt_hour"}, "inverter/pv_input_energy_total[8]": {"1.4", "unit.kilowatt_hour"},
	"inverter/string_voltage[1]": {"500.1", "unit.volt"}, "inverter/string_voltage[16]": {"500.2", "unit.volt"},
	"inverter/string_current[1]": {"-1", "unit.ampere"}, "inverter/string_current[16]": {"1.5", "unit.ampere"},
	// The register map states no sentinel, so a zero word is a value of zero.
	"inverter/pv_input_voltage[2]": {"0", "unit.volt"}, "inverter/string_current[2]": {"0", "unit.ampere"},
}

// receiptLine gives each window of a replayed line a receipt of its own.
type receiptLine struct {
	growattEndpoint
	receipts map[uint16]time.Time
}

func (l receiptLine) Read(ctx context.Context, unit byte, request modbus.ReadRegistersRequest) (modbus.ReadRegistersResponse, modbus.RTUReadEvidence, error) {
	response, evidence, err := l.growattEndpoint.Read(ctx, unit, request)
	evidence.ReceiptWall = l.receipts[request.Offset()]
	return response, evidence, err
}

func TestRetainedPointsOfAProtocolIIInverter(t *testing.T) {
	for _, family := range []string{"MAX", "MID", "MAC"} {
		t.Run(family, func(t *testing.T) {
			words, port := protocolIIPointWords(), protocolIIPort("east", 0)
			port.replies = func(offset, quantity uint16) []uint16 { return slices.Clone(words[offset : offset+quantity]) }
			began := time.Now()
			last := began.Add(-10 * time.Second)
			receipts := map[uint16]time.Time{0: began.Add(-12 * time.Second), 125: last}
			config := protocolIIHostConfig("east", family, "")
			config.Options = []byte(strings.Replace(string(config.Options), `"fresh_for_ns":"60000000000",
		"retain_for_ns":"300000000000"`, `"fresh_for_ns":"3600000000000","retain_for_ns":"7200000000000"`, 1))
			host := openNativeTestHost(t, t.TempDir(), config, func(instance semdriver.Instance) {
				instance.(*protocolIIInstance).open = func(rtu modbus.RTUProductionConfig) (growattEndpoint, error) {
					line, err := port.open(rtu)
					return receiptLine{line, receipts}, err
				}
			})
			points := readPoints(t, host)
			assertPoints(t, points, 10*time.Second, 10*time.Second+time.Since(began), protocolIIPointValues)
			// 32 values of the inverter, five of each PV input and two of each string.
			if want := 32 + 8*5 + 16*2; len(points) != want {
				t.Errorf("%d points, want %d", len(points), want)
			}
			for key, point := range points {
				if !strings.HasPrefix(key, "inverter/") || point.instance != "east" || !point.received.Equal(last) {
					t.Errorf("%s of %s received at %s, want the inverter east at %s", key, point.instance, point.received, last)
				}
			}
			assertNoPoint(t, points, "apparent", "reactive", "isolation", "state", "code", "flag", "ipm", "power_factor", "debug", "17", "synthetic")
			before := port.counts()
			for range 5 {
				readPoints(t, host)
			}
			if after := port.counts(); after != before {
				t.Fatalf("reading the points changed the line from %+v to %+v", before, after)
			}
		})
	}
}

// A failed cycle and a cycle with an undocumented run state leave the former
// reading to age. The next good cycle replaces it, also with a zero.
func TestRetainedPointsOfAProtocolIIInverterFollowItsCycles(t *testing.T) {
	const power = "inverter/aggregate_output_power"
	port := protocolIIPort("east", 325)
	host := openNativeTestHost(t, t.TempDir(), protocolIIHostConfig("east", "MID", ""), func(instance semdriver.Instance) {
		instance.(*protocolIIInstance).open = port.open
	})
	port.await(t)
	port.await(t)
	first := readPoints(t, host)[power]
	if first.value != "32.5" || first.received.IsZero() {
		t.Fatalf("first reading = %+v", first)
	}
	for _, outcome := range []struct {
		name, line string
		state      int
	}{{"device exception", replayException, 1}, {"line fault", replayFault, 1}, {"undocumented run state", "", 2}} {
		port.set(func() { port.replies = protocolIIReplies(outcome.state, 417) })
		port.step(t, outcome.line)
		if got := readPoints(t, host)[power]; got.value != "32.5" || !got.received.Equal(first.received) || got.age <= first.age {
			t.Errorf("after a %s the power is %+v, first %+v", outcome.name, got, first)
		}
	}
	port.set(func() { port.replies = protocolIIReplies(0, 0) })
	port.step(t, "")
	if got := readPoints(t, host)[power]; got.value != "0" || got.status != tree.StatusLiveOnly || !got.received.After(first.received) || got.ref != first.ref {
		t.Errorf("after a reading of zero the power is %+v, first %+v", got, first)
	}
}

func TestRetainedPointsOfAProtocolIIInverterGoStale(t *testing.T) {
	const power = "inverter/aggregate_output_power"
	port := protocolIIPort("east", 325)
	config := protocolIIHostConfig("east", "MID", "")
	config.Options = []byte(strings.Replace(string(config.Options), `"fresh_for_ns":"60000000000"`, `"fresh_for_ns":"1000000000"`, 1))
	host := openNativeTestHost(t, t.TempDir(), config, func(instance semdriver.Instance) {
		instance.(*protocolIIInstance).open = port.open
	})
	port.await(t)
	port.await(t)
	stale := awaitPoint(t, host, power, tree.StatusStale)
	if stale.value != "" || !stale.held || stale.age < time.Second || stale.received.IsZero() {
		t.Fatalf("the stale power is %+v, want an age of a second or more and no value", stale)
	}
	port.step(t, "")
	if got := readPoints(t, host)[power]; !got.received.After(stale.received) {
		t.Fatalf("after a new reading the power is %+v, before %+v", got, stale)
	}
}

// openPointHost runs several instances on one host and returns their sessions.
func openPointHost(t *testing.T, adapt func(semdriver.Instance), configs ...semdriver.Config) (*runtime.Runtime, map[semdriver.InstanceKey]semdriver.Session) {
	t.Helper()
	ctx := managedStepContext(t)
	started := make(chan startObservation, 2*len(configs))
	instances := make([]life.InstanceConfig, 0, len(configs))
	for _, config := range configs {
		instances = append(instances, life.InstanceConfig{Driver: modbusKind, Instance: semdriver.InstanceKey(config.Instance), Enabled: true, Config: config})
	}
	host, err := runtime.OpenHost(ctx, life.Installation{Key: "installation.test", Bridge: "bridge.test", StateDir: t.TempDir(), Instances: instances},
		managedHostOptions(ctx, 512), nativeTestFactory{Factory: new(Factory), adapt: adapt, started: started, stopped: make(chan semdriver.CloseReport, 8*len(configs))})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = host.Close(context.Background()) })
	if err := host.Start(ctx); err != nil {
		t.Fatal(err)
	}
	sessions := map[semdriver.InstanceKey]semdriver.Session{}
	for range configs {
		select {
		case start := <-started:
			if start.err != nil {
				t.Fatal(start.err)
			}
			switch instance := start.instance.(type) {
			case *protocolIIInstance:
				sessions[instance.instance] = start.session
			case *gen3Instance:
				sessions[instance.instance] = start.session
			}
		case <-ctx.Done():
			t.Fatal("the instances did not start")
		}
	}
	return host, sessions
}

func setPointInstance(t *testing.T, host *runtime.Runtime, instance semdriver.InstanceKey, method life.Method, state life.ObservedState) {
	t.Helper()
	(protocolIIHost{Runtime: host}).setDesired(t, instance, method, state)
}

// drawn reports whether a host still draws a point of an earlier cut.
func drawn(t *testing.T, host *runtime.Runtime, point readPoint) bool {
	t.Helper()
	ctx := managedStepContext(t)
	cut, err := host.Cut(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cut.Close() }()
	descriptor, err := cut.Describe(ctx, point.ref)
	return err == nil && !descriptor.Withdrawn
}

func TestRetainedPointsBelongToTheirInstanceAndEndWithIt(t *testing.T) {
	ports := map[semdriver.InstanceKey]*serialReplay{"east": protocolIIPort("east", 325), "west": protocolIIPort("west", 417)}
	charger := &pointCharger{vitals: chargerVitals(chargerFloat(22, 7200))}
	host, sessions := openPointHost(t, func(instance semdriver.Instance) {
		switch typed := instance.(type) {
		case *protocolIIInstance:
			typed.open = ports[typed.instance].open
		case *gen3Instance:
			typed.open = charger.open
		}
	}, protocolIIHostConfig("east", "MID", ""), protocolIIHostConfig("west", "MAX", ""), chargerPointConfig(t, "26.42.0", nil))
	const inverterPower, chargerPower = "inverter/aggregate_output_power", "charger/vitals.instantaneous_power"
	awaitInstancePoint(t, host, sessions["evse-east"], chargerPower, func(point readPoint) bool { return point.held })
	held := map[semdriver.InstanceKey]readPoint{}
	for instance, want := range map[semdriver.InstanceKey]struct{ key, value, foreign string }{
		"east": {inverterPower, "32.5", "charger/"}, "west": {inverterPower, "41.7", "charger/"}, "evse-east": {chargerPower, "7200", "inverter/"},
	} {
		points := readInstancePoints(t, host, sessions[instance])
		if got := points[want.key]; got.value != want.value || got.instance != instance {
			t.Errorf("%s of %s = %+v, want %s", want.key, instance, got, want.value)
		}
		assertNoPoint(t, points, want.foreign)
		held[instance] = points[want.key]
	}
	if held["east"].ref == held["west"].ref {
		t.Fatal("two inverters share one point")
	}
	setPointInstance(t, host, "east", life.MethodStop, life.ObservedStopped)
	if drawn(t, host, held["east"]) || !drawn(t, host, held["west"]) || !drawn(t, host, held["evse-east"]) {
		t.Fatal("the stop of one inverter did not end its points alone")
	}
	setPointInstance(t, host, "evse-east", life.MethodStop, life.ObservedStopped)
	if drawn(t, host, held["evse-east"]) || !drawn(t, host, held["west"]) {
		t.Fatal("the stop of the charger did not end its points alone")
	}
	ports["east"].gate <- struct{}{} // The first read of the new start.
	setPointInstance(t, host, "east", life.MethodStart, life.ObservedRunning)
	if !drawn(t, host, held["east"]) {
		t.Fatal("the next start of the inverter does not declare the same point")
	}
}
