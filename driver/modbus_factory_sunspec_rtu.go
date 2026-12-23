package driver

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"sync"
	"sync/atomic"
	"time"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/pv"
	"github.com/Project-Helianthus/helianthus-modbusreg/sunspec"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

type sunSpecRTUOptions struct {
	UnitID byte      `json:"unit_id"`
	PV     pvOptions `json:"pv"`
	Pacing struct {
		Cycle time.Duration `json:"cycle"`
	} `json:"pacing"`
}

type resolvedSunSpecRTU struct {
	options sunSpecRTUOptions
	port    modbus.RTUProductionConfig
	chain   sunspec.ChainPlan
}

func planSunSpecRTU(config semdriver.Config, options sunSpecRTUOptions) (semdriver.InstancePlan, resolvedSunSpecRTU, error) {
	var serial serialOperand
	if err := decodeOperand(config.Transport, &serial); err != nil {
		return semdriver.InstancePlan{}, resolvedSunSpecRTU{}, err
	}
	if options.UnitID < 1 || options.UnitID > 247 {
		return semdriver.InstancePlan{}, resolvedSunSpecRTU{}, errors.New("SunSpec RTU requires a configured inverter unit from 1 through 247")
	}
	if err := options.PV.validateFreshness(familySunSpec); err != nil {
		return semdriver.InstancePlan{}, resolvedSunSpecRTU{}, err
	}
	if options.Pacing.Cycle < 0 {
		return semdriver.InstancePlan{}, resolvedSunSpecRTU{}, errors.New("SunSpec RTU cycle cannot be negative")
	}
	timing, err := serial.timing()
	if err != nil {
		return semdriver.InstancePlan{}, resolvedSunSpecRTU{}, err
	}
	chain, err := sunSpecAcquisitionPlan(nil)
	if err != nil {
		return semdriver.InstancePlan{}, resolvedSunSpecRTU{}, err
	}
	port := modbus.RTUProductionConfig{
		Endpoint: config.Instance, Timing: timing, ResponseTimeout: serial.ResponseTimeout, Enabled: true,
		Serial: modbus.RTUSerialConfig{Path: serial.SerialPath, Baud: serial.Baud, DataBits: 8, Parity: serial.Parity, StopBits: serial.StopBits},
	}
	// The zero admission has no pending exchange during planning.
	port.Admission = &sunSpecRTUInstance{}
	if err := modbus.ValidateRTUProductionConfig(port); err != nil {
		return semdriver.InstancePlan{}, resolvedSunSpecRTU{}, err
	}
	plan := semdriver.InstancePlan{
		Driver: modbusKind, Instance: semdriver.InstanceKey(config.Instance),
		Transports: []semdriver.TransportClaim{{
			Provider: "helianthus-modbus", ConfigKey: serial.SerialPath, AccessDomain: "serial", Share: semdriver.ShareExclusive,
		}},
		RetryPolicy: startRetry(0, 0),
	}
	if err := plan.Validate(); err != nil {
		return semdriver.InstancePlan{}, resolvedSunSpecRTU{}, err
	}
	return plan, resolvedSunSpecRTU{options: options, port: port, chain: chain}, nil
}

type sunSpecRTUEndpoint interface {
	growattEndpoint
	Recover(context.Context) error
}

type sunSpecRTUInstance struct {
	instance semdriver.InstanceKey
	config   resolvedSunSpecRTU
	open     func(modbus.RTUProductionConfig) (sunSpecRTUEndpoint, error)

	observeCancel atomic.Pointer[context.CancelFunc]
	pending       atomic.Pointer[modbus.RTUReadAdmissionRequest]

	mu           sync.Mutex
	endpoint     sunSpecRTUEndpoint
	poll         *tcpPoll
	refresh      func(context.Context) error
	fenced       atomic.Bool
	cycle        uint64
	needsRecover bool
	closeErr     error
	points       *retainedPoints
}

func newSunSpecRTUInstance(instance semdriver.InstanceKey, config resolvedSunSpecRTU) *sunSpecRTUInstance {
	return &sunSpecRTUInstance{
		instance: instance, config: config,
		open: func(config modbus.RTUProductionConfig) (sunSpecRTUEndpoint, error) {
			return modbus.OpenRTUProductionEndpoint(config)
		},
	}
}

func (i *sunSpecRTUInstance) Start(ctx context.Context, session semdriver.Session) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.fenced.Load() || i.endpoint != nil {
		return errors.New("the SunSpec RTU instance has started or been fenced")
	}
	identity, err := resourceIdentity(session, i.instance)
	if err != nil {
		return err
	}
	stamp, err := session.Prepare(nil)
	if err != nil {
		return err
	}
	revision := i.config.chain.SchemaRevision()
	publication := &endpointPublicationSession{
		Session: newRetainedNativeSession(session), source: sunSpecSource(stamp, revision), sunSpecRevision: revision,
	}
	scope := identity.Scope()
	solar, err := pv.New(i.config.options.PV.configure(familySunSpec, "", pv.Config{
		Installation: scope.Installation, Driver: scope.Driver, Instance: scope.Instance, Bridge: scope.Bridge,
		Endpoint: string(i.instance),
	}), identity)
	if err != nil {
		return rejectedConfiguration(err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	port := i.config.port
	port.Admission = i
	endpoint, err := i.open(port)
	if err != nil {
		var pathError *fs.PathError
		if errors.As(err, &pathError) {
			err = fmt.Errorf("%s SunSpec RTU endpoint: %w", pathError.Op, pathError.Err)
		}
		return serialOpenFailure(err)
	}
	i.endpoint = endpoint
	window := pvWindow(&i.config.options.PV, familySunSpec)
	i.points = newRetainedPoints(session, map[string]pointWindow{classInverter: window,
		classBattery: bothKinds(withDefaultBatteryFreshness(semreg.FreshnessPolicy{})),
		classMeter:   bothKinds(withDefaultMeterFreshness(familySunSpec, semreg.FreshnessPolicy{}))})
	observe := func(ctx context.Context) error {
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		i.observeCancel.Store(&cancel)
		defer i.observeCancel.Store(nil)
		if i.fenced.Load() {
			return context.Canceled
		}
		snapshot, evidence, err := i.acquireSunSpecRTU(ctx)
		if err != nil {
			return deviceFailure(err)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if i.fenced.Load() {
			return context.Canceled
		}
		if err := i.points.holdSunSpec(snapshot, 1, evidence[len(evidence)-1].ReceiptWall); err != nil {
			return err
		}
		return publishSunSpecRTU(ctx, publication, solar, i.config.options.UnitID, snapshot, evidence)
	}
	first := time.Now()
	if err := observe(ctx); err != nil {
		i.FenceWithdrawal()
		i.closeErr = i.endpoint.Close()
		i.endpoint = nil
		return errors.Join(transportFailure(err), i.closeErr)
	}
	i.refresh = observe
	i.poll = startTCPPoll(i.config.options.Pacing.Cycle, first, &i.fenced, nil, func(ctx context.Context) {
		_ = i.refresh(ctx)
	})
	return nil
}

func (i *sunSpecRTUInstance) FenceWithdrawal() {
	i.fenced.Store(true)
	if cancel := i.observeCancel.Load(); cancel != nil {
		(*cancel)()
	}
}

func (i *sunSpecRTUInstance) Stop(ctx context.Context) semdriver.CloseReport {
	i.FenceWithdrawal()
	i.mu.Lock()
	defer i.mu.Unlock()
	if err := i.poll.stop(ctx); err != nil {
		return semdriver.CloseReport{Err: err}
	}
	if i.endpoint != nil {
		i.closeErr = i.endpoint.Close()
		i.endpoint = nil
	}
	return semdriver.CloseReport{Confirmed: i.closeErr == nil, Err: i.closeErr}
}
