//go:build linux

package driver

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"syscall"
	"testing"
	"time"
	"unsafe"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/life"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/tree"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// foreignUnitSilence is longer than the inter-frame silence of every serial
// format below, so it separates two transmissions on the line.
const foreignUnitSilence = 20 * time.Millisecond

type foreignUnitDevice struct {
	config   semdriver.Config
	unit     byte
	function modbus.FunctionCode
	// words returns the registers of one read window of the device.
	words func(offset, quantity uint16) ([]uint16, error)
	// again runs a further acquisition of the started instance, where its
	// family has one.
	again func(*testing.T, *runtime.Runtime, startObservation)
}

// publishedFact is what a candidate states about its fact key, without the
// identifiers, receipt times and evidence that differ between two runs.
type publishedFact struct {
	Value            *semreg.Value
	Quality          semreg.Quality
	Freshness        semreg.FreshnessPolicy
	DriverGeneration semreg.Uint64
}

func TestManagedSerialInstancesPublishBesideOtherUnits(t *testing.T) {
	sunSpec := sunSpecRTUImage(t, 103, 123.4, true)
	battery := growattTestEndpoint(t).windows
	for _, tc := range []struct {
		name   string
		device foreignUnitDevice
	}{
		{name: "Growatt RS-485 battery", device: foreignUnitDevice{
			config: growattTestConfig(), unit: 1, function: modbus.FunctionReadHoldingRegisters,
			words: func(offset, quantity uint16) ([]uint16, error) {
				for _, window := range battery {
					if window.Offset == offset && len(window.Words) == int(quantity) {
						return window.Words, nil
					}
				}
				return nil, errors.New("the battery has no such window")
			},
			again: observeGrowattOnHost,
		}},
		{name: "Growatt Protocol II inverter", device: foreignUnitDevice{
			config: protocolIITestConfig("MID"), unit: 17, function: modbus.FunctionReadInputRegisters,
			words: func(offset, quantity uint16) ([]uint16, error) {
				if quantity != modbus.MaxReadRegisters || (offset != 0 && offset != modbus.MaxReadRegisters) {
					return nil, errors.New("the inverter has no such window")
				}
				words := make([]uint16, quantity)
				if offset == 0 {
					words[0], words[2], words[36], words[56], words[93] = 1, 120, 325, 25, 255
					words[3], words[4], words[6] = 101, 42, 35
				} else {
					words[0] = 15
				}
				return words, nil
			},
		}},
		{name: "SunSpec inverter", device: foreignUnitDevice{
			config: sunSpecRTUTestConfig(""), unit: 7, function: modbus.FunctionReadHoldingRegisters,
			words: func(offset, quantity uint16) ([]uint16, error) {
				start := int(offset) - 40000
				if start < 0 || start+int(quantity) > len(sunSpec) {
					return nil, errors.New("the inverter has no such window")
				}
				return sunSpec[start : start+int(quantity)], nil
			},
			again: func(t *testing.T, _ *runtime.Runtime, start startObservation) {
				t.Helper()
				if err := start.instance.(*sunSpecRTUInstance).refresh(managedStepContext(t)); err != nil {
					t.Fatalf("second acquisition: %v", err)
				}
			},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			alone := publishOnSerialLine(t, tc.device, false)
			shared := publishOnSerialLine(t, tc.device, true)
			if len(alone) != len(shared) {
				t.Fatalf("acquisitions = %d alone, %d on the shared line", len(alone), len(shared))
			}
			for index := range alone {
				if len(alone[index]) == 0 {
					t.Fatalf("acquisition %d published no fact", index+1)
				}
				for id, want := range alone[index] {
					if got, ok := shared[index][id]; !ok || !reflect.DeepEqual(got, want) {
						t.Errorf("acquisition %d, %s: %+v on the shared line, want %+v", index+1, id, got, want)
					}
				}
				if len(shared[index]) != len(alone[index]) {
					t.Errorf("acquisition %d: %d facts on the shared line, want %d",
						index+1, len(shared[index]), len(alone[index]))
				}
			}
		})
	}
}

// publishOnSerialLine starts the device through the public factory on a host,
// with the production serial endpoint on a pseudo-terminal. It returns the facts
// after each acquisition. On a shared line a complete frame of another unit
// precedes every answer.
func publishOnSerialLine(t *testing.T, device foreignUnitDevice, shared bool) []map[string]publishedFact {
	t.Helper()
	ctx := managedStepContext(t)
	peer, path, closeKeeper := sunSpecRTUPTY(t)
	probe, err := os.OpenFile(path, os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() { served <- serveSerialLine(peer, probe, device, shared) }()

	config := device.config
	var transport map[string]any
	if err := json.Unmarshal(config.Transport, &transport); err != nil {
		t.Fatal(err)
	}
	// A slow machine must not use up the response timeout behind the silences.
	transport["serial_path"], transport["response_timeout"] = path, 20*time.Second
	if config.Transport, err = json.Marshal(transport); err != nil {
		t.Fatal(err)
	}

	ref := life.Ref{Driver: modbusKind, Instance: semdriver.InstanceKey(config.Instance)}
	started := make(chan startObservation, 1)
	host, err := runtime.OpenHost(ctx, life.Installation{
		Key: "installation.test", Bridge: "bridge.test", StateDir: t.TempDir(),
		Instances: []life.InstanceConfig{{Driver: ref.Driver, Instance: ref.Instance, Enabled: true, Config: config}},
	}, managedHostOptions(ctx, 128), inspectedFactory{Factory: new(Factory), started: started})
	if err != nil {
		t.Fatal(err)
	}
	closed := false
	defer func() {
		if !closed {
			_ = host.Close(context.Background())
		}
	}()
	if err := host.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := host.WaitInitial(ctx); err != nil {
		t.Fatal(err)
	}
	var start startObservation
	select {
	case start = <-started:
		if start.err != nil {
			t.Fatalf("start (shared line %t): %v", shared, start.err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	status, err := host.Snapshot(ref)
	if err != nil || status.ObservedState != life.ObservedRunning {
		t.Fatalf("instance state %s: %+v (%v)", status.ObservedState, status.Reason, err)
	}
	generation := status.Generation

	capture := func() map[string]publishedFact {
		t.Helper()
		assertSkippedFrames(t, start.instance, shared)
		current, err := host.Snapshot(ref)
		if err != nil || current.ObservedState != life.ObservedRunning || current.Generation != generation {
			t.Fatalf("instance state %s, driver generation %d, want running generation %d (%v)",
				current.ObservedState, current.Generation, generation, err)
		}
		cut, err := start.session.SemanticInput().Capture(managedStepContext(t), semdriver.Filter{})
		if err != nil {
			t.Fatal(err)
		}
		facts := map[string]publishedFact{}
		for _, snapshot := range cut.Snapshots {
			for _, fact := range snapshot.Facts {
				for _, candidate := range fact.Candidates {
					if candidate.DriverGeneration == nil ||
						string(*candidate.DriverGeneration) != fmt.Sprint(generation) {
						t.Fatalf("%s is not of driver generation %d", candidate.CandidateID, generation)
					}
					key, err := json.Marshal(fact.Key)
					if err != nil {
						t.Fatal(err)
					}
					if _, ok := facts[string(key)]; ok {
						t.Fatalf("%s has a second candidate", key)
					}
					facts[string(key)] = publishedFact{
						Value: candidate.Value, Quality: candidate.Quality,
						Freshness: candidate.FreshnessPolicy, DriverGeneration: *candidate.DriverGeneration,
					}
				}
			}
		}
		return facts
	}
	acquisitions := []map[string]publishedFact{capture()}
	if device.again != nil {
		device.again(t, host, start)
		acquisitions = append(acquisitions, capture())
	}

	if err := host.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	closed = true
	// With every terminal side closed, the line ends.
	if err := probe.Close(); err != nil {
		t.Fatal(err)
	}
	closeKeeper()
	select {
	case err := <-served:
		if !errors.Is(err, syscall.EIO) && !errors.Is(err, io.EOF) {
			t.Fatalf("serial line: %v", err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	return acquisitions
}

// assertSkippedFrames checks that the latest exchange of the production endpoint
// passed over the other unit's frame and kept its transport generation.
func assertSkippedFrames(t *testing.T, instance semdriver.Instance, shared bool) {
	t.Helper()
	var endpoint any
	switch typed := instance.(type) {
	case *growattInstance:
		endpoint = typed.endpoint
	case *protocolIIInstance:
		endpoint = typed.endpoint
	case *sunSpecRTUInstance:
		endpoint = typed.endpoint
	}
	production, ok := endpoint.(*modbus.RTUProductionEndpoint)
	if !ok {
		t.Fatalf("instance %T does not own a production serial endpoint", instance)
	}
	evidence, ok := production.LastEvidence()
	if !ok || !evidence.Current || evidence.Generation != 1 {
		t.Fatalf("latest exchange = %+v", evidence)
	}
	// The count is decoded by name, so that this test also builds against a
	// transport without it and fails there on the other unit's frame.
	encoded, err := json.Marshal(evidence)
	if err != nil {
		t.Fatal(err)
	}
	var count struct{ SkippedFrames int }
	if err := json.Unmarshal(encoded, &count); err != nil {
		t.Fatal(err)
	}
	if (count.SkippedFrames > 0) != shared {
		t.Fatalf("skipped frames = %d, shared line %t", count.SkippedFrames, shared)
	}
}

// serveSerialLine answers the reads of the device until the line ends.
func serveSerialLine(peer, probe *os.File, device foreignUnitDevice, shared bool) error {
	// A complete read reply of unit 33. No byte of it is a device unit above.
	foreign := sunSpecRTUResponse(33, []uint16{0x2222, 0x3333})
	if bytes.IndexByte(foreign, device.unit) >= 0 {
		return errors.New("the other unit's frame holds the device unit")
	}
	if err := peer.SetDeadline(time.Now().Add(managedHostTestTimeout)); err != nil {
		return err
	}
	for {
		var request [8]byte
		if _, err := io.ReadFull(peer, request[:]); err != nil {
			return err
		}
		offset, quantity := binary.BigEndian.Uint16(request[2:4]), binary.BigEndian.Uint16(request[4:6])
		header := []byte{device.unit, byte(device.function)}
		want := sunSpecRTUCRC(binary.BigEndian.AppendUint16(binary.BigEndian.AppendUint16(header, offset), quantity))
		if !bytes.Equal(request[:], want) {
			return fmt.Errorf("request %x, want %x", request, want)
		}
		words, err := device.words(offset, quantity)
		if err != nil {
			return fmt.Errorf("offset %d, quantity %d: %w", offset, quantity, err)
		}
		response := []byte{device.unit, byte(device.function), byte(2 * len(words))}
		for _, word := range words {
			response = binary.BigEndian.AppendUint16(response, word)
		}
		if shared {
			if err := sendForeignFrame(peer, probe, foreign); err != nil {
				return err
			}
		}
		if _, err := peer.Write(sunSpecRTUCRC(response)); err != nil {
			return err
		}
	}
}

// sendForeignFrame writes one frame and returns once the driver has read it and
// the line has been silent afterwards, however late the driver was scheduled.
func sendForeignFrame(peer, probe *os.File, frame []byte) error {
	if _, err := peer.Write(frame); err != nil {
		return err
	}
	deadline := time.Now().Add(managedHostTestTimeout)
	// The terminal takes the bytes into its input queue after the write.
	time.Sleep(foreignUnitSilence)
	for {
		var pending int32
		if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, probe.Fd(), syscall.TIOCINQ,
			uintptr(unsafe.Pointer(&pending))); errno != 0 {
			return errno
		}
		if pending == 0 {
			break
		}
		if time.Now().After(deadline) {
			return errors.New("the driver did not read the other unit's frame")
		}
		time.Sleep(time.Millisecond)
	}
	time.Sleep(foreignUnitSilence)
	return nil
}

func observeGrowattOnHost(t *testing.T, host *runtime.Runtime, start startObservation) {
	t.Helper()
	ctx := managedStepContext(t)
	cut, err := host.Cut(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := cut.Close(); err != nil {
			t.Error(err)
		}
	}()
	entries, err := cut.List(ctx, start.session.Native().Root(), tree.Page{Size: 64})
	if err != nil {
		t.Fatal(err)
	}
	var method tree.MethodRef
	for _, entry := range entries.Entries {
		key, err := tree.ParseKey(string(entry.Ref))
		if err != nil || key.Facet != tree.KeywordMethods || key.Domain != tree.KeywordNative {
			continue
		}
		if _, local, err := tree.ParseNativeSegment(key.Segment); err == nil && local == "observe-growatt-storage" {
			method = entry.Ref
			break
		}
	}
	prepared, err := host.Prepare(ctx, cut.ID(), method, tree.Input{Encoded: []byte("{}")})
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := host.Invoke(ctx, prepared)
	if err != nil {
		t.Fatal(err)
	}
	outcome, err := host.Outcome(ctx, receipt.ID)
	if err != nil || outcome.Error != "" {
		t.Fatalf("second acquisition: %+v (%v)", outcome, err)
	}
}
