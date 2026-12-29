package driver

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"math"
	"slices"
	"sync"
	"testing"
	"time"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-modbusreg/tesla"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/tree"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func chargerInteger(number, value uint64) []byte {
	return binary.AppendUvarint(binary.AppendUvarint(nil, number<<3), value)
}

func chargerScalar(number uint64, value float32) []byte {
	return binary.LittleEndian.AppendUint32(binary.AppendUvarint(nil, number<<3|5), math.Float32bits(value))
}

func chargerMessage(number uint64, members ...[]byte) []byte {
	body := slices.Concat(members...)
	return append(binary.AppendUvarint(binary.AppendUvarint(nil, number<<3|2), uint64(len(body))), body...)
}

// chargerFloat is a wrapper member with its scalar.
func chargerFloat(number uint64, value float32) []byte {
	return chargerMessage(number, chargerScalar(1, value))
}

func chargerEnergy(number uint64, wattHours float32, accumulation uint64) []byte {
	return chargerMessage(number, chargerScalar(1, wattHours), chargerInteger(2, accumulation))
}

func chargerTerminal(tag uint64, body []byte) []byte {
	message := chargerMessage(6, chargerMessage(tag, body))
	return append([]byte{byte(len(message))}, message...)
}

func chargerVitals(members ...[]byte) []byte {
	return chargerTerminal(2, chargerMessage(1, members...))
}

func chargerLifetime(members ...[]byte) []byte {
	return chargerTerminal(4, chargerMessage(3, members...))
}

// pointCharger is a synthetic charger that answers the reads of its vitals and
// its lifetime statistics.
type pointCharger struct {
	mu               sync.Mutex
	vitals, lifetime []byte
	delay            time.Duration
	receipts         map[string]time.Time
	replay           *gen3CurrentReplay
}

func (c *pointCharger) set(vitals, lifetime []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.vitals, c.lifetime = vitals, lifetime
}

func (c *pointCharger) received(message string) time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.receipts[message]
}

func (c *pointCharger) requests() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.replay.requests.Load()
}

func (c *pointCharger) open(config modbus.RTUProductionConfig) (tesla.Gen3ReadEndpoint, error) {
	endpoint, err := openChargerCurrentReplay(config)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.replay, c.receipts = endpoint.(*gen3CurrentReplay), map[string]time.Time{}
	c.replay.response = func(request modbus.PrivateFunctionRequest) ([]byte, bool) {
		c.mu.Lock()
		defer c.mu.Unlock()
		switch pointChargerMessage(request) {
		case "vitals":
			return c.vitals, true
		case "lifetime":
			return c.lifetime, true
		}
		return nil, false
	}
	return pointChargerLine{c.replay, c}, nil
}

func pointChargerMessage(request modbus.PrivateFunctionRequest) string {
	for operation, name := range map[tesla.FC100Operation]string{
		tesla.FC100OperationWCGetVitals: "vitals", tesla.FC100OperationWCGetLifetimeStats: "lifetime",
	} {
		read, err := tesla.BuildTeslaFC100OperationRequest(tesla.HSCFC100OperationCompatibilityV1, operation, nil)
		if err == nil && bytes.Equal(read.Payload(), request.Payload()) {
			return name
		}
	}
	return ""
}

// pointChargerLine notes the receipt of each reply.
type pointChargerLine struct {
	*gen3CurrentReplay
	charger *pointCharger
}

func (l pointChargerLine) ExchangePrivateFunction(ctx context.Context, unit byte, request modbus.PrivateFunctionRequest, policy modbus.PrivateFunctionResponsePolicy, classifier modbus.RTUPrivateFunctionResponseClassifier) ([]modbus.RTUPrivateFunctionResponseADU, modbus.RTUPrivateFunctionEvidence, error) {
	responses, evidence, err := l.gen3CurrentReplay.ExchangePrivateFunction(ctx, unit, request, policy, classifier)
	l.charger.mu.Lock()
	defer l.charger.mu.Unlock()
	evidence.ReceiptWall = evidence.ReceiptWall.Add(-l.charger.delay)
	l.charger.receipts[pointChargerMessage(request)] = evidence.ReceiptWall
	return responses, evidence, err
}

// Recover ends a poll that a stop interrupts.
func (pointChargerLine) Recover(context.Context) error { return nil }

// chargerPointConfig reads the vitals and the lifetime statistics once. Change
// can make it read them in every poll.
func chargerPointConfig(t *testing.T, version string, change func(*gen3Options)) semdriver.Config {
	t.Helper()
	config := gen3FixtureConfig(t, gen3ActivationBounds{MaxEchoes: 2, MaxCapture: 100, TurnaroundBudget: 30 * time.Millisecond})
	var options factoryOptions
	if err := json.Unmarshal(config.Options, &options); err != nil {
		t.Fatal(err)
	}
	hsc := options.TeslaHSC
	hsc.Charger.Version, hsc.Charger.PollInterval = version, time.Hour
	hsc.Freshness.FreshForNS, hsc.Freshness.RetainForNS = "3600000000000", "7200000000000"
	hsc.Charger.Operations = append(hsc.Charger.Operations, tesla.FC100OperationWCGetLifetimeStats)
	hsc.Charger.Windows[tesla.FC100OperationWCGetLifetimeStats] = hsc.Charger.Windows[tesla.FC100OperationWCGetVitals]
	if change != nil {
		change(hsc)
	}
	var err error
	if config.Options, err = json.Marshal(map[string]*gen3Options{"tesla_gen3_hsc": hsc}); err != nil {
		t.Fatal(err)
	}
	return config
}

// pollingCharger reads both messages in every poll.
func pollingCharger(options *gen3Options) {
	options.Charger.PollInterval = 10 * time.Millisecond
	for operation := range options.Charger.Windows {
		options.Charger.Windows[operation] = tesla.Gen3ReadWindow{Freshness: time.Nanosecond, Retention: time.Minute}
	}
}

func openPointCharger(t *testing.T, charger *pointCharger, config semdriver.Config) *nativeTestHost {
	t.Helper()
	return openNativeTestHost(t, t.TempDir(), config, func(instance semdriver.Instance) {
		instance.(*gen3Instance).open = charger.open
	})
}

func awaitInstancePoint(t *testing.T, host *runtime.Runtime, session semdriver.Session, key string, ready func(readPoint) bool) map[string]readPoint {
	t.Helper()
	ctx := managedStepContext(t)
	for {
		points := readInstancePoints(t, host, session)
		point, ok := points[key]
		if !ok {
			t.Fatalf("no point %s among %d", key, len(points))
		}
		if ready(point) {
			return points
		}
		select {
		case <-ctx.Done():
			t.Fatalf("%s stays %+v", key, point)
		case <-time.After(5 * time.Millisecond):
		}
	}
}

func syntheticChargerVitals() []byte {
	return chargerVitals(chargerInteger(1, 100), chargerInteger(3, 1), chargerInteger(4, 1),
		chargerScalar(5, 25.5), chargerScalar(6, 20.25), chargerScalar(7, 40), chargerScalar(8, 0.001), chargerScalar(9, 1.5),
		chargerScalar(10, 11.5), chargerScalar(11, -11.5), chargerInteger(12, 60), chargerFloat(15, 229.5), chargerScalar(16, 500),
		chargerScalar(17, 230.5), chargerScalar(18, 0.5), chargerInteger(19, 7), chargerMessage(21, chargerMessage(1, []byte("synthetic"))),
		chargerFloat(22, 7200.5), chargerInteger(23, 1), chargerFloat(24, 24), chargerInteger(25, 3))
}

func syntheticChargerLifetime() []byte {
	return chargerLifetime(chargerInteger(1, 1000), chargerInteger(2, 3), chargerInteger(3, 40), chargerInteger(4, 30), chargerInteger(5, 50),
		chargerInteger(6, 2), chargerScalar(7, 21.5), chargerInteger(8, 12), chargerInteger(9, 36000),
		chargerEnergy(10, 1234.5, 1), chargerMessage(11, chargerInteger(2, 1)))
}

func TestRetainedPointsOfACharger(t *testing.T) {
	for _, version := range []string{"26.34.0", "26.42.0"} {
		t.Run(version, func(t *testing.T) {
			charger := &pointCharger{vitals: syntheticChargerVitals(), lifetime: syntheticChargerLifetime(), delay: 10 * time.Second}
			began := time.Now()
			host := openPointCharger(t, charger, chargerPointConfig(t, version, nil))
			awaitInstancePoint(t, host.Runtime, host.session, "charger/vitals.uptime", func(point readPoint) bool { return point.held })
			points := awaitInstancePoint(t, host.Runtime, host.session, "charger/lifetime.uptime", func(point readPoint) bool { return point.held })
			assertPoints(t, points, charger.delay, charger.delay+time.Since(began), map[string]wantPoint{
				"charger/vitals.uptime": {"100", "unit.second"}, "charger/vitals.session_duration": {"60", "unit.second"},
				"charger/vitals.pcba_temperature": {"298.65", "unit.kelvin"}, "charger/vitals.handle_temperature": {"293.4", "unit.kelvin"},
				"charger/vitals.mcu_temperature": {"313.15", "unit.kelvin"}, "charger/vitals.input_thermopile_voltage": {"0.001", "unit.volt"},
				"charger/vitals.prox_voltage": {"1.5", "unit.volt"}, "charger/vitals.pilot_high_voltage": {"11.5", "unit.volt"},
				"charger/vitals.pilot_low_voltage": {"-11.5", "unit.volt"}, "charger/vitals.vehicle_voltage": {"229.5", "unit.volt"},
				"charger/vitals.line_earth_voltage": {"230.5", "unit.volt"}, "charger/vitals.neutral_earth_voltage": {"0.5", "unit.volt"},
				"charger/vitals.instantaneous_power": {"7200.5", "unit.watt"},
				"charger/lifetime.uptime":            {"1000", "unit.second"}, "charger/lifetime.charging_time": {"36000", "unit.second"},
				"charger/lifetime.alert_count": {"3", "unit.count"}, "charger/lifetime.contactor_cycles": {"40", "unit.count"},
				"charger/lifetime.contactor_cycles_loaded": {"30", "unit.count"}, "charger/lifetime.thermal_foldbacks": {"2", "unit.count"},
				"charger/lifetime.charge_starts": {"12", "unit.count"}, "charger/lifetime.average_startup_temperature": {"294.65", "unit.kelvin"},
				"charger/lifetime.charging_energy": {"4.4442e+06", "unit.joule"},
			})
			// The reply states no discharged energy. That is no zero.
			if got := points["charger/lifetime.discharging_energy"]; got.status != tree.StatusAbsent || got.held || got.value != "" || got.unit != "unit.joule" {
				t.Errorf("an energy the reply leaves out = %+v", got)
			}
			if len(points) != 23 {
				t.Errorf("%d points, want 13 of the vitals and 10 of the lifetime statistics", len(points))
			}
			for key, point := range points {
				message := "vitals"
				if len(key) > len("charger/lifetime.") && key[:len("charger/lifetime.")] == "charger/lifetime." {
					message = "lifetime"
				}
				if point.instance != "evse-east" || point.held && !point.received.Equal(charger.received(message)) {
					t.Errorf("%s of %s received at %s, want %s", key, point.instance, point.received, charger.received(message))
				}
			}
			assertNoPoint(t, points, "current", "limit", "vin", "ground", "status", "connector", "contactor_closed", "synthetic", "[")
			before := charger.requests()
			for range 5 {
				readPoints(t, host)
			}
			if after := charger.requests(); after != before || charger.replay.writes.Load() != 0 {
				t.Fatalf("reading the points sent %d requests and %d writes", after-before, charger.replay.writes.Load())
			}
		})
	}
}

// A later reply replaces the former one: a member it leaves out has no
// observation, a wrapper without its scalar is a zero, and a member without a
// usable number holds none.
func TestRetainedPointsOfAChargerDistinguishAbsentInvalidAndZero(t *testing.T) {
	charger := &pointCharger{vitals: chargerVitals(chargerInteger(1, 1), chargerFloat(22, 7200)), lifetime: chargerLifetime(chargerInteger(1, 1), chargerEnergy(10, 5, 1))}
	host := openPointCharger(t, charger, chargerPointConfig(t, "26.42.0", pollingCharger))
	const power, temperature, energy = "charger/vitals.instantaneous_power", "charger/vitals.pcba_temperature", "charger/lifetime.charging_energy"
	absent := func(point readPoint) bool {
		return point.status == tree.StatusAbsent && !point.held && point.value == ""
	}
	invalid := func(point readPoint) bool { return point.status == tree.StatusStale && point.held && point.value == "" }
	value := func(want string) func(readPoint) bool {
		return func(point readPoint) bool {
			return point.status == tree.StatusLiveOnly && point.held && point.value == want
		}
	}
	nan, infinite := float32(math.NaN()), float32(math.Inf(1))
	for _, step := range []struct {
		name             string
		vitals, lifetime []byte
		want             map[string]func(readPoint) bool
	}{
		{"values", chargerVitals(chargerInteger(1, 2), chargerScalar(5, 0), chargerFloat(22, 11)), chargerLifetime(chargerInteger(1, 2), chargerEnergy(10, 0, 1)),
			map[string]func(readPoint) bool{power: value("11"), temperature: value("273.15"), energy: value("0")}},
		{"left out", chargerVitals(chargerInteger(1, 3)), chargerLifetime(chargerInteger(1, 3)),
			map[string]func(readPoint) bool{power: absent, temperature: absent, energy: absent}},
		{"wrapper without a scalar", chargerVitals(chargerInteger(1, 4), chargerMessage(22)), chargerLifetime(chargerInteger(1, 4), chargerEnergy(10, 6, 2)),
			map[string]func(readPoint) bool{power: value("0"), energy: invalid}},
		{"not finite", chargerVitals(chargerInteger(1, 5), chargerScalar(5, nan), chargerFloat(22, infinite)), chargerLifetime(chargerInteger(1, 5), chargerEnergy(10, -1, 1)),
			map[string]func(readPoint) bool{power: invalid, temperature: invalid, energy: invalid}},
		{"energy without a type", chargerVitals(chargerInteger(1, 6)), chargerLifetime(chargerInteger(1, 6), chargerFloat(10, 6)),
			map[string]func(readPoint) bool{energy: invalid}},
		{"energy of a period", chargerVitals(chargerInteger(1, 7)),
			chargerLifetime(chargerInteger(1, 7), chargerMessage(10, chargerScalar(1, 6), chargerInteger(2, 1), chargerMessage(3, chargerInteger(1, 60)))),
			map[string]func(readPoint) bool{energy: invalid}},
	} {
		charger.set(step.vitals, step.lifetime)
		for key, want := range step.want {
			t.Run(step.name+" "+key, func(t *testing.T) { awaitInstancePoint(t, host.Runtime, host.session, key, want) })
		}
	}
}

// A vitals reply without its message leaves the former reading to age.
func TestRetainedPointsOfAChargerGoStale(t *testing.T) {
	charger := &pointCharger{vitals: chargerVitals(chargerFloat(22, 7200)), lifetime: chargerLifetime(chargerInteger(1, 1))}
	host := openPointCharger(t, charger, chargerPointConfig(t, "26.42.0", func(options *gen3Options) {
		pollingCharger(options)
		options.Freshness.FreshForNS = "1000000000"
	}))
	const power = "charger/vitals.instantaneous_power"
	awaitInstancePoint(t, host.Runtime, host.session, power, func(point readPoint) bool { return point.held })
	charger.set(chargerTerminal(2, nil), chargerLifetime(chargerInteger(1, 1)))
	stale := awaitPoint(t, host, power, tree.StatusStale)
	if stale.value != "" || !stale.held || stale.age < time.Second || stale.received.IsZero() {
		t.Fatalf("the stale power is %+v, want an age of a second or more and no value", stale)
	}
	charger.set(chargerVitals(chargerFloat(22, 7300)), chargerLifetime(chargerInteger(1, 1)))
	awaitInstancePoint(t, host.Runtime, host.session, power, func(point readPoint) bool { return point.received.After(stale.received) })
}

// Only a configured read declares points, and a firmware without a documented
// layout of the message states no value.
func TestRetainedPointsOfAChargerNeedAReadAndALayout(t *testing.T) {
	charger := &pointCharger{vitals: syntheticChargerVitals(), lifetime: syntheticChargerLifetime()}
	host := openPointCharger(t, charger, chargerPointConfig(t, "wc3_24_44_3", func(options *gen3Options) {
		options.Charger.Operations = []tesla.FC100Operation{tesla.FC100OperationWCGetVitals}
	}))
	ctx := managedStepContext(t)
	for charger.received("vitals").IsZero() {
		select {
		case <-ctx.Done():
			t.Fatal("the charger was not read")
		case <-time.After(5 * time.Millisecond):
		}
	}
	points := readPoints(t, host)
	if len(points) != 13 {
		t.Errorf("%d points, want the 13 of the vitals", len(points))
	}
	for key, point := range points {
		if point.status != tree.StatusAbsent || point.held || point.value != "" {
			t.Errorf("%s = %+v, want no observation", key, point)
		}
	}
	assertNoPoint(t, points, "lifetime")
}
