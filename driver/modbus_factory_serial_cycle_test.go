package driver

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/life"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// serialCycleFamily is one serial family with the replies its device gives for
// a value that a test chooses.
type serialCycleFamily struct {
	name   string
	config func() semdriver.Config
	unit   string
	// first is the offset of the read that starts a cycle.
	first uint16
	table modbus.LogicalTable
	// replies answers the reads of the device while it reports value.
	replies func(t *testing.T, value int) func(offset, quantity uint16) []uint16
	// values are successive readings of the fact.
	values   [6]int
	fact     semreg.DefinitionID
	exponent int
	member   semdriver.MemberID
	// shows checks that the native member answers with the reading of value.
	shows func(t *testing.T, payload []byte, value int)
}

func serialCycleBattery() serialCycleFamily {
	return serialCycleFamily{
		name: "growatt_bms_rs485", config: growattTestConfig, unit: `"unit_id":1`, first: 0x0001, table: modbus.HoldingRegisters,
		replies: func(t *testing.T, soc int) func(uint16, uint16) []uint16 {
			windows := growattTestEndpoint(t).windows
			return func(offset, _ uint16) []uint16 {
				for _, window := range windows {
					if window.Offset != offset {
						continue
					}
					words := slices.Clone(window.Words)
					switch offset {
					case 0x000d:
						words[8] = uint16(soc)
					case 0x0100:
						words[0] = uint16(3600 + soc)
					}
					return words
				}
				return nil
			}
		},
		values: [6]int{75, 61, 47, 33, 29, 17}, fact: "storage.state.soc", exponent: -2, member: "continuous_charge_seconds",
		shows: func(t *testing.T, payload []byte, soc int) {
			t.Helper()
			if want := `"` + strconv.Itoa(3600+soc) + `"`; !strings.Contains(string(payload), want) {
				t.Fatalf("native member = %s, want %s", payload, want)
			}
		},
	}
}

func serialCycleProtocolII() serialCycleFamily {
	return serialCycleFamily{
		name: "protocol_ii", config: func() semdriver.Config { return protocolIITestConfig("MID") }, unit: `"unit_id":17`,
		table: modbus.InputRegisters,
		replies: func(_ *testing.T, power int) func(uint16, uint16) []uint16 {
			return protocolIIReplies(1, power)
		},
		values: [6]int{325, 417, 533, 649, 751, 867}, fact: "pv.ac.aggregate_active_power", exponent: -1, member: "registers",
		shows: func(t *testing.T, payload []byte, power int) {
			t.Helper()
			var image struct{ Words []uint16 }
			if err := json.Unmarshal(payload, &image); err != nil || len(image.Words) != 250 || image.Words[36] != uint16(power) {
				t.Fatalf("native member = %s (%v), want output power word %d", payload, err, power)
			}
		},
	}
}

func protocolIIReplies(state, power int) func(uint16, uint16) []uint16 {
	return func(offset, quantity uint16) []uint16 {
		words := make([]uint16, quantity)
		if offset == 0 {
			words[0], words[2], words[36], words[56], words[93] = uint16(state), 120, uint16(power), 25, 255
			words[3], words[4], words[6] = 101, 42, 35
		}
		return words
	}
}

func serialCycleSunSpec() serialCycleFamily {
	return serialCycleFamily{
		name: "sunspec_rtu", config: func() semdriver.Config { return sunSpecRTUTestConfig("/dev/synthetic-rs485") },
		unit: `"unit_id":7`, first: 40000, table: modbus.HoldingRegisters,
		replies: func(t *testing.T, power int) func(uint16, uint16) []uint16 {
			image := sunSpecRTUImage(t, 103, float32(power)/10, true)
			return func(offset, quantity uint16) []uint16 {
				start := int(offset) - 40000
				return slices.Clone(image[start : start+int(quantity)])
			}
		},
		values: [6]int{1234, 2345, 3456, 4567, 5678, 6789}, fact: "pv.ac.aggregate_active_power", exponent: -1, member: "registers",
		shows: func(t *testing.T, payload []byte, power int) {
			t.Helper()
			var record struct{ Reads []modbus.RTUReadEvidence }
			if err := json.Unmarshal(payload, &record); err != nil {
				t.Fatal(err)
			}
			for _, read := range record.Reads {
				if slices.Contains(read.Words, uint16(power)) {
					return
				}
			}
			t.Fatalf("native member holds no read with power word %d", power)
		},
	}
}

func serialCycleFamilies() []serialCycleFamily {
	return []serialCycleFamily{serialCycleBattery(), serialCycleProtocolII(), serialCycleSunSpec()}
}

// paced returns the family's configuration with the pacing operand.
func (f serialCycleFamily) paced(t *testing.T, pacing string) semdriver.Config {
	t.Helper()
	config := f.config()
	edited := strings.Replace(string(config.Options), f.unit, f.unit+`,"pacing":`+pacing, 1)
	if edited == string(config.Options) {
		t.Fatal("configuration mutation made no change")
	}
	config.Options = json.RawMessage(edited)
	return config
}

type serialCycleRun struct {
	family   serialCycleFamily
	port     *serialReplay
	native   *serialCycleNative
	session  semdriver.Session
	instance semdriver.Instance
}

// startSerialCycle runs the instance on a host until its start has ended.
func startSerialCycle(t *testing.T, family serialCycleFamily, config semdriver.Config, port *serialReplay) serialCycleRun {
	t.Helper()
	ctx := managedStepContext(t)
	native := &serialCycleNative{readers: map[semdriver.MemberID]semdriver.NativeReader{}, methods: map[semdriver.MemberID]semdriver.NativeMethod{}}
	started := make(chan startObservation, 1)
	host, err := runtime.OpenHost(ctx, life.Installation{
		Key: "installation.test", Bridge: "bridge.test", StateDir: t.TempDir(),
		Instances: []life.InstanceConfig{{Driver: modbusKind, Instance: semdriver.InstanceKey(config.Instance), Enabled: true, Config: config}},
	}, managedHostOptions(ctx, 128), serialCycleHostFactory{Factory: new(Factory), port: port, native: native, started: started})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := host.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	if err := host.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := host.WaitInitial(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case start := <-started:
		if start.err != nil {
			t.Fatal(start.err)
		}
		return serialCycleRun{family: family, port: port, native: native, session: start.session, instance: start.instance}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	return serialCycleRun{}
}

func (r serialCycleRun) report(t *testing.T, value int) {
	t.Helper()
	replies := r.family.replies(t, value)
	r.port.set(func() { r.port.replies = replies })
}

func (r serialCycleRun) cut(t *testing.T) semreg.Snapshot {
	t.Helper()
	stamp, err := r.session.Prepare(nil)
	if err != nil {
		t.Fatal(err)
	}
	cut, err := r.session.SemanticInput().Capture(managedStepContext(t), semdriver.Filter{Assets: []semreg.AssetID{stamp.AssetID}})
	if err != nil || len(cut.Snapshots) != 1 {
		t.Fatalf("cut: %v, %d snapshots", err, len(cut.Snapshots))
	}
	return cut.Snapshots[0]
}

func candidatesOf(snapshot semreg.Snapshot, id semreg.DefinitionID) []semreg.FactCandidate {
	var candidates []semreg.FactCandidate
	for _, fact := range snapshot.Facts {
		if fact.Key.FactID == id {
			candidates = append(candidates, fact.Candidates...)
		}
	}
	return candidates
}

// holds returns the one candidate of the family's fact, which states value.
func (r serialCycleRun) holds(t *testing.T, value int) semreg.FactCandidate {
	t.Helper()
	candidates := candidatesOf(r.cut(t), r.family.fact)
	if len(candidates) != 1 || candidates[0].Value == nil || candidates[0].Value.Quantity == nil ||
		string(candidates[0].Value.Quantity.Number.Coefficient) != strconv.Itoa(value) ||
		int(candidates[0].Value.Quantity.Number.Exponent10) != r.family.exponent {
		t.Fatalf("%s = %+v, want %d × 10^%d", r.family.fact, candidates, value, r.family.exponent)
	}
	return candidates[0]
}

func (r serialCycleRun) answers(t *testing.T, value int) {
	t.Helper()
	r.native.mu.Lock()
	read := r.native.readers[r.family.member]
	r.native.mu.Unlock()
	if read == nil {
		t.Fatalf("no native member %s", r.family.member)
	}
	payload, err := read(managedStepContext(t))
	if err != nil {
		t.Fatal(err)
	}
	r.family.shows(t, payload, value)
}

func (r serialCycleRun) registrations() int {
	r.native.mu.Lock()
	defer r.native.mu.Unlock()
	return r.native.registrations
}

// identities lists what a later cycle must not replace or add.
func identities(snapshot semreg.Snapshot) []string {
	var out []string
	for _, source := range snapshot.Sources {
		out = append(out, "source "+string(source.SourceID)+" "+string(source.SourceEpochID))
	}
	for _, binding := range snapshot.Bindings {
		out = append(out, "binding "+string(binding.BindingID))
	}
	for _, resource := range snapshot.Resources {
		out = append(out, "resource "+string(resource.ResourceID))
	}
	for _, service := range snapshot.Services {
		out = append(out, "service "+string(service.InstanceID))
	}
	slices.Sort(out)
	return out
}

func newReceipt(before, after semreg.FactCandidate) bool {
	return after.CandidateID == before.CandidateID && after.Revision != before.Revision &&
		after.Times.ReceivedAt != before.Times.ReceivedAt && after.Times.ReceiptMonotonic != before.Times.ReceiptMonotonic
}

func sameReading(before, after semreg.FactCandidate) bool {
	return after.CandidateID == before.CandidateID && after.Revision == before.Revision &&
		after.Times.ReceivedAt == before.Times.ReceivedAt && after.Times.ReceiptMonotonic == before.Times.ReceiptMonotonic &&
		after.FreshnessPolicy == before.FreshnessPolicy
}

func TestSerialValuesFollowTheDeviceWithoutPacing(t *testing.T) {
	for _, family := range serialCycleFamilies() {
		t.Run(family.name, func(t *testing.T) {
			t.Parallel()
			port := newSerialReplay(family, false)
			port.replies = family.replies(t, family.values[0])
			config := family.config()
			if strings.Contains(string(config.Options), "pacing") {
				t.Fatal("the configuration holds a pacing operand")
			}
			run := startSerialCycle(t, family, config, port)
			port.await(t)
			first := run.holds(t, family.values[0])
			held, members := identities(run.cut(t)), run.registrations()
			run.report(t, family.values[1])

			// No method is called: only the read cycle can take the new values.
			port.await(t)
			deadline := managedStepContext(t)
			for {
				candidates := candidatesOf(run.cut(t), family.fact)
				if len(candidates) == 1 && candidates[0].Value != nil && candidates[0].Value.Quantity != nil &&
					string(candidates[0].Value.Quantity.Number.Coefficient) == strconv.Itoa(family.values[1]) {
					break
				}
				select {
				case <-deadline.Done():
					t.Fatalf("the second cycle published nothing: %+v", port.counts())
				case <-time.After(10 * time.Millisecond):
				}
			}
			second := run.holds(t, family.values[1])
			if !newReceipt(first, second) {
				t.Fatalf("second reading %+v has no new receipt after %+v", second.Times, first.Times)
			}
			run.answers(t, family.values[1])
			if got := identities(run.cut(t)); !slices.Equal(got, held) || run.registrations() != members {
				t.Fatalf("identifiers changed: %v, want %v (%d members, want %d)", got, held, run.registrations(), members)
			}
			starts := port.cycleStarts()
			if len(starts) < 2 || starts[1].Sub(starts[0]) < serialDefaultCycle-time.Second {
				t.Fatalf("cycle starts %v, want the second %s after the first", starts, serialDefaultCycle)
			}
		})
	}
}

func TestSerialPacingCycle(t *testing.T) {
	if serialDefaultCycle != 30*time.Second {
		t.Fatalf("default cycle = %s", serialDefaultCycle)
	}
	for _, pacing := range []serialPacing{{}, {Cycle: 0}} {
		if got := pacing.period(); got != 30*time.Second {
			t.Fatalf("period of %+v = %s", pacing, got)
		}
	}
	for _, family := range serialCycleFamilies() {
		t.Run(family.name, func(t *testing.T) {
			for _, refused := range []string{`{"cycle":-1}`, `{"cycle":1,"gap":1}`} {
				if _, err := new(Factory).Plan(family.paced(t, refused)); err == nil {
					t.Fatalf("pacing %s was accepted", refused)
				}
			}
			for _, accepted := range []string{`{}`, `{"cycle":0}`} {
				if _, err := new(Factory).Plan(family.paced(t, accepted)); err != nil {
					t.Fatalf("pacing %s: %v", accepted, err)
				}
			}
			const cycle = 300 * time.Millisecond
			port := newSerialReplay(family, false)
			port.replies = family.replies(t, family.values[0])
			before := time.Now()
			startSerialCycle(t, family, family.paced(t, `{"cycle":300000000}`), port)
			port.await(t)
			port.await(t)
			starts := port.cycleStarts()
			if len(starts) < 2 || starts[1].Sub(before) < cycle || starts[1].Sub(starts[0]) >= serialDefaultCycle {
				t.Fatalf("cycle starts %v after %v, want the second after %s", starts, before, cycle)
			}
		})
	}
}

func TestSerialCycleFailuresAndTransportFaults(t *testing.T) {
	for _, family := range serialCycleFamilies() {
		t.Run(family.name, func(t *testing.T) {
			port := newSerialReplay(family, true)
			port.replies = family.replies(t, family.values[0])
			run := startSerialCycle(t, family, family.paced(t, `{"cycle":1000000}`), port)
			port.await(t) // the start
			port.await(t) // the first polled cycle, which waits
			first := run.holds(t, family.values[0])
			held, members := identities(run.cut(t)), run.registrations()

			// A failed cycle leaves the former values to age.
			run.report(t, family.values[1])
			port.step(t, replayException)
			if got := run.holds(t, family.values[0]); !sameReading(first, got) {
				t.Fatalf("failed cycle changed the reading: %+v, was %+v", got, first)
			}
			port.step(t, "")
			second := run.holds(t, family.values[1])
			if !newReceipt(first, second) || port.counts().recovers != 0 || port.counts().opens != 1 {
				t.Fatalf("good cycle after a failed one: %+v, %+v", second.Times, port.counts())
			}

			// A transport fault recovers the line.
			run.report(t, family.values[2])
			port.step(t, replayFault)
			if got := run.holds(t, family.values[1]); !sameReading(second, got) {
				t.Fatalf("faulted cycle changed the reading: %+v", got)
			}
			port.step(t, "")
			third := run.holds(t, family.values[2])
			if got := port.counts(); !newReceipt(second, third) || got.recovers != 1 || got.opens != 1 || got.closes != 0 {
				t.Fatalf("recovery: %+v, %+v", third.Times, got)
			}

			// A line that cannot recover is opened anew, with its own clock.
			port.set(func() { port.recoverFails = true })
			run.report(t, family.values[3])
			port.step(t, replayFault)
			port.step(t, "")
			fourth := run.holds(t, family.values[3])
			if got := port.counts(); !newReceipt(third, fourth) || got.recovers != 2 || got.opens != 2 || got.closes != 1 ||
				fourth.Times.ReceiptMonotonic.ClockEpochID == third.Times.ReceiptMonotonic.ClockEpochID {
				t.Fatalf("reopen: %+v, %+v", fourth.Times, got)
			}

			// A port that does not open is tried again by the next cycle.
			port.set(func() { port.openFails = 1 })
			run.report(t, family.values[4])
			port.step(t, replayFault)
			port.step(t, "")
			fifth := run.holds(t, family.values[4])
			if got := port.counts(); !newReceipt(fourth, fifth) || got.opens != 4 || got.closes != 2 {
				t.Fatalf("reopen after a failed open: %+v, %+v", fifth.Times, got)
			}
			run.answers(t, family.values[4])
			if got := identities(run.cut(t)); !slices.Equal(got, held) || run.registrations() != members {
				t.Fatalf("identifiers changed: %v, want %v (%d members, want %d)", got, held, run.registrations(), members)
			}

			// Stop during the read of the waiting cycle.
			before := port.counts()
			if report := run.instance.Stop(managedStepContext(t)); !report.Confirmed || report.Err != nil {
				t.Fatalf("stop during a read = %+v", report)
			}
			time.Sleep(20 * time.Millisecond) // many cycle times
			if got := port.counts(); got.reads != before.reads || got.opens != before.opens || got.closes != before.closes+1 {
				t.Fatalf("after stop: %+v, before %+v", got, before)
			}
			select {
			case <-port.arrived:
				t.Fatal("a read followed the stop")
			default:
			}
		})
	}
}

func TestSerialWithdrawalEndsTheCycle(t *testing.T) {
	for _, family := range serialCycleFamilies() {
		t.Run(family.name, func(t *testing.T) {
			port := newSerialReplay(family, true)
			port.replies = family.replies(t, family.values[0])
			run := startSerialCycle(t, family, family.paced(t, `{"cycle":1000000}`), port)
			port.await(t)
			port.await(t)
			before := port.counts()
			// The withdrawal alone cancels the waiting read and no cycle follows.
			run.instance.(interface{ FenceWithdrawal() }).FenceWithdrawal()
			if report := run.instance.Stop(managedStepContext(t)); !report.Confirmed {
				t.Fatalf("stop = %+v", report)
			}
			if got := port.counts(); got.reads != before.reads || got.opens != 1 || got.closes != 1 {
				t.Fatalf("after withdrawal: %+v, before %+v", got, before)
			}
		})
	}
}

func TestGrowattObservationWorksBetweenReadCycles(t *testing.T) {
	family := serialCycleBattery()
	port := newSerialReplay(family, false)
	port.replies = family.replies(t, family.values[0])
	run := startSerialCycle(t, family, family.paced(t, `{"cycle":200000000}`), port)
	observe := run.native.methods["observe-growatt-storage"]
	if observe == nil {
		t.Fatal("Growatt observation method was not registered")
	}
	call := func(soc int) {
		t.Helper()
		value, err := observe(managedStepContext(t), []byte(`{}`))
		var got struct{ Status struct{ SOCPercent int } }
		if err != nil || json.Unmarshal(value, &got) != nil || got.Status.SOCPercent != soc {
			t.Fatalf("observation = %s (%v), want SOC %d", value, err, soc)
		}
		run.holds(t, soc)
		run.answers(t, soc)
	}
	call(family.values[0]) // before the first polled cycle
	for _, soc := range family.values[1:3] {
		run.report(t, soc)
		port.drain()
		port.await(t)
		port.await(t) // the cycle before this one has ended
		run.holds(t, soc)
		call(soc)
	}
}

func TestStopCancelsARunningGrowattObservation(t *testing.T) {
	family := serialCycleBattery()
	port := newSerialReplay(family, true)
	port.replies = family.replies(t, family.values[0])
	run := startSerialCycle(t, family, family.paced(t, `{"cycle":3600000000000}`), port)
	observe := run.native.methods["observe-growatt-storage"]
	port.await(t)
	observed := make(chan error, 1)
	go func() {
		_, err := observe(context.Background(), []byte(`{}`))
		observed <- err
	}()
	port.await(t)
	before := port.counts()
	if report := run.instance.Stop(managedStepContext(t)); !report.Confirmed {
		t.Fatalf("stop = %+v", report)
	}
	if err := <-observed; !errors.Is(err, context.Canceled) {
		t.Fatalf("observation during stop = %v", err)
	}
	if _, err := observe(context.Background(), []byte(`{}`)); err == nil || port.counts().reads != before.reads {
		t.Fatalf("observation after stop = %v, %+v", err, port.counts())
	}
}

func TestProtocolIIRunStateFollowsTheInverter(t *testing.T) {
	family := serialCycleProtocolII()
	port := newSerialReplay(family, true)
	port.replies = protocolIIReplies(1, 325)
	run := startSerialCycle(t, family, family.paced(t, `{"cycle":1000000}`), port)
	port.await(t)
	port.await(t)
	states := func(operating, fault int) {
		t.Helper()
		snapshot := run.cut(t)
		gotOperating, gotFault := candidatesOf(snapshot, "pv.status.operating"), candidatesOf(snapshot, "pv.status.fault")
		if len(gotOperating) != operating || len(gotFault) != fault {
			t.Fatalf("operating %+v and fault %+v, want %d and %d", gotOperating, gotFault, operating, fault)
		}
	}
	states(1, 0)
	for _, reading := range []struct{ state, operating, fault int }{{3, 0, 1}, {1, 1, 0}, {3, 0, 1}} {
		replies := protocolIIReplies(reading.state, 325)
		port.set(func() { port.replies = replies })
		port.step(t, "")
		states(reading.operating, reading.fault)
	}
}
