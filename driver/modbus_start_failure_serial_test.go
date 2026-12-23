package driver

import (
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-modbus/session"
	"github.com/Project-Helianthus/helianthus-modbusreg/tesla"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/life"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// startLine is a serial line whose behavior a test changes.
type startLine struct {
	mode  atomic.Int32
	opens atomic.Int32
}

func (l *startLine) current() startPeerMode { return startPeerMode(l.mode.Load()) }

func absentSerialPort() error {
	return &fs.PathError{Op: "open", Path: "/dev/synthetic-rs485", Err: syscall.ENOENT}
}

// failure is the error of a read on a line that stays silent or is lost, in the
// form of the serial transport.
func (l *startLine) failure() error {
	if l.current() == peerStaysSilent {
		return context.DeadlineExceeded
	}
	return &fs.PathError{Op: "read", Path: "/dev/synthetic-rs485", Err: syscall.EIO}
}

type failedSerialEndpoint struct{ err error }

func (e failedSerialEndpoint) Read(context.Context, byte, modbus.ReadRegistersRequest) (modbus.ReadRegistersResponse, modbus.RTUReadEvidence, error) {
	return modbus.ReadRegistersResponse{}, modbus.RTUReadEvidence{}, e.err
}

func (failedSerialEndpoint) Close() error                  { return nil }
func (failedSerialEndpoint) Recover(context.Context) error { return nil }

type quietByteSource struct{ err error }

func (s quietByteSource) ReceiveByte(ctx context.Context) (byte, error) {
	if s.err != nil {
		return 0, s.err
	}
	<-ctx.Done()
	return 0, ctx.Err()
}

func (quietByteSource) Close() error { return nil }

type serialStartFactory struct {
	*Factory
	t    *testing.T
	line *startLine
}

func (f serialStartFactory) Construct(ctx context.Context, plan semdriver.InstancePlan) (semdriver.Instance, error) {
	instance, err := f.Factory.Construct(ctx, plan)
	if err != nil {
		return nil, err
	}
	open := func(answering func() growattEndpoint) (growattEndpoint, error) {
		f.line.opens.Add(1)
		switch f.line.current() {
		case peerRefuses:
			return nil, absentSerialPort()
		case peerAnswers:
			return answering(), nil
		}
		return failedSerialEndpoint{f.line.failure()}, nil
	}
	switch built := instance.(type) {
	case *growattInstance:
		recorded := growattTestEndpoint(f.t)
		built.open = func(config modbus.RTUProductionConfig) (growattEndpoint, error) {
			return open(func() growattEndpoint {
				recorded.admission = config.Admission
				return recorded
			})
		}
	case *protocolIIInstance:
		built.open = func(config modbus.RTUProductionConfig) (growattEndpoint, error) {
			return open(func() growattEndpoint {
				return &protocolIITestEndpoint{t: f.t, admission: config.Admission}
			})
		}
	case *sunSpecRTUInstance:
		image := sunSpecRTUImage(f.t, 103, 123.4, true)
		built.open = func(config modbus.RTUProductionConfig) (sunSpecRTUEndpoint, error) {
			endpoint, err := open(func() growattEndpoint {
				return &sunSpecRTUTestEndpoint{admission: config.Admission, generation: 1, image: image}
			})
			if err != nil {
				return nil, err
			}
			return endpoint.(sunSpecRTUEndpoint), nil
		}
	case *legacyInstance:
		built.open = func(string, uint32) (session.ByteSource, error) {
			f.line.opens.Add(1)
			switch f.line.current() {
			case peerRefuses:
				return nil, absentSerialPort()
			case peerCloses:
				return quietByteSource{err: f.line.failure()}, nil
			}
			return quietByteSource{}, nil
		}
	default:
		f.t.Errorf("no serial line for %T", instance)
	}
	return instance, nil
}

func TestSerialStartRetriesUntilTheDeviceAnswers(t *testing.T) {
	absent := causePortNotOpened + ": " + syscall.ENOENT.Error()
	for _, family := range serialStartFamilies() {
		for _, mode := range []startPeerMode{peerRefuses, peerStaysSilent, peerCloses} {
			// The legacy listener only receives: a silent bus is no failure.
			if family.name == "legacy" && mode != peerRefuses {
				continue
			}
			t.Run(family.name+"/"+mode.String(), func(t *testing.T) {
				t.Parallel()
				class, cause := semdriver.FailureDialFailed, absent
				switch mode {
				case peerStaysSilent:
					class, cause = semdriver.FailureTimeout, causeNoAnswer
				case peerCloses:
					class, cause = semdriver.FailureTransportClosed, causeClosed
				}
				line := &startLine{}
				line.mode.Store(int32(mode))
				ctx := managedStepContext(t)
				host := openStartHost(t, ctx, family.config, serialStartFactory{Factory: new(Factory), t: t, line: line})
				assertStartRetriesUntilAnswered(t, ctx, host, family.config, class, cause, func() {
					line.mode.Store(int32(peerAnswers))
				})
			})
		}
	}
}

func TestLegacyListenerReportsALostLineAndOpensItAgain(t *testing.T) {
	config := serialStartFamilies()[3].config
	line := &startLine{}
	line.mode.Store(int32(peerCloses))
	ctx := managedStepContext(t)
	host := openStartHost(t, ctx, config, serialStartFactory{Factory: new(Factory), t: t, line: line})
	waiting := awaitStartStatus(t, ctx, host, config, func(status life.Status) bool {
		return status.ObservedState == life.ObservedBackoff
	})
	assertStartBackoff(t, waiting, semdriver.FailureTransportClosed, causeSerialLost)
	line.mode.Store(int32(peerStaysSilent))
	opened := line.opens.Load()
	awaitStartStatus(t, ctx, host, config, func(status life.Status) bool {
		return status.ObservedState == life.ObservedRunning && line.opens.Load() > opened
	})
}

// The production openers return a nil endpoint inside their interface when the
// port is absent. The close stays confirmed and the start is retried.
func TestAbsentSerialPortIsRetriedWithTheProductionOpener(t *testing.T) {
	path := filepath.Join(t.TempDir(), "absent")
	transport := func(config semdriver.Config) semdriver.Config {
		config.Transport = json.RawMessage(strings.Replace(string(config.Transport), "/dev/synthetic-rs485", path, 1))
		return config
	}
	families := serialStartFamilies()
	families = append(families, startFamily{"gen3", gen3StartOptions(t, func(*gen3Options) {})})
	for index, family := range families {
		config := transport(family.config)
		if family.name == "gen3" {
			config.Transport, _ = json.Marshal(map[string]string{"serial_path": path})
		}
		t.Run(families[index].name, func(t *testing.T) {
			ctx := managedStepContext(t)
			host := openStartHost(t, ctx, config, new(Factory))
			waiting := awaitStartStatus(t, ctx, host, config, func(status life.Status) bool {
				if status.ObservedState == life.ObservedFailed || status.ObservedState == life.ObservedRunning {
					t.Fatalf("want a retry, got %s (%s)", status.ObservedState, status.Reason)
				}
				return status.ObservedState == life.ObservedBackoff
			})
			if string(waiting.LastFailureClass) != string(semdriver.FailureDialFailed) ||
				!strings.HasPrefix(waiting.LastFailureCause, causePortNotOpened) || strings.Contains(waiting.LastFailureCause, path) {
				t.Fatalf("failure = %s %q", waiting.LastFailureClass, waiting.LastFailureCause)
			}
			if waiting.SafetyQuarantined || waiting.NextAttempt < 1 {
				t.Fatalf("no retry: quarantined %t, next attempt %d", waiting.SafetyQuarantined, waiting.NextAttempt)
			}
		})
	}
}

func TestChargerStartReportsItsFailure(t *testing.T) {
	for _, mode := range []startPeerMode{peerRefuses, peerStaysSilent, peerCloses} {
		t.Run(mode.String(), func(t *testing.T) {
			t.Parallel()
			line := &startLine{}
			line.mode.Store(int32(mode))
			class, cause := semdriver.FailureDialFailed, causePortNotOpened+": "+syscall.ENOENT.Error()
			switch mode {
			case peerStaysSilent:
				class, cause = semdriver.FailureTimeout, causeNoAnswer
			case peerCloses:
				class, cause = semdriver.FailureTransportClosed, causeClosed
			}
			config := gen3StartOptions(t, func(options *gen3Options) {
				options.Charger.ActivationTimeout = 30 * time.Millisecond
			})
			ctx := managedStepContext(t)
			host := startChargerHost(t, ctx, config, func(cfg modbus.RTUProductionConfig) (tesla.Gen3ReadEndpoint, error) {
				current := line.current()
				if current == peerRefuses {
					return nil, absentSerialPort()
				}
				endpoint, err := openChargerCurrentReplay(cfg)
				if err != nil {
					return nil, err
				}
				replay := endpoint.(*gen3CurrentReplay)
				switch current {
				case peerStaysSilent:
					replay.activated.Store(true)
					return &silentRoutedCharger{replay}, nil
				case peerCloses:
					return activationTestEndpoint{Gen3ReadEndpoint: replay, exchange: func(context.Context, modbus.RTUActivationEchoConfig) (modbus.RTUActivationEchoEvidence, error) {
						return modbus.RTUActivationEchoEvidence{}, io.EOF
					}}, nil
				}
				return replay, nil
			})
			assertStartRetriesUntilAnswered(t, ctx, host, config, class, cause, func() {
				line.mode.Store(int32(peerAnswers))
			})
		})
	}
}
