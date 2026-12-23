// Package driver composes configured Modbus devices for a SemReg host.
package driver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"sync"
	"sync/atomic"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/storage"
	"github.com/Project-Helianthus/helianthus-modbusreg/growatt"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// Factory plans configured Modbus instances from the host envelope.
type Factory struct {
	mu      sync.Mutex
	planned map[semdriver.InstanceKey]factoryPlan

	huaweiTransport huaweiTransportCounts
}

type factoryPlan struct {
	plan       semdriver.InstancePlan
	enabled    bool
	growatt    *resolvedGrowatt
	tcp        *resolvedTCP
	sunSpecRTU *resolvedSunSpecRTU
	gen3       *gen3Options
	protocolII *resolvedProtocolII
	legacy     *resolvedLegacy
}

var _ semdriver.Factory = (*Factory)(nil)

// Descriptor declares the kind handled by this factory.
func (*Factory) Descriptor() semdriver.Descriptor {
	return semdriver.Descriptor{
		Kinds:    []semdriver.DriverKind{modbusKind},
		Families: declaredModbusFamilies(modbusRegistryVersion()),
	}
}

// Plan resolves the configured transport and options without opening an endpoint.
// A refusal is a rejected configuration, which a host does not retry.
func (f *Factory) Plan(config semdriver.Config) ([]semdriver.InstancePlan, error) {
	plans, err := f.plan(config)
	return plans, rejectedConfiguration(err)
}

func (f *Factory) plan(config semdriver.Config) ([]semdriver.InstancePlan, error) {
	var options factoryOptions
	if err := decodeOperand(config.Options, &options); err != nil {
		return nil, err
	}
	var record factoryPlan
	var err error
	selection := 0
	for _, selected := range []bool{options.hasTCP(), options.SunSpecRTU != nil, options.Growatt != nil, options.TeslaHSC != nil, options.ProtocolII != nil, options.Legacy != nil} {
		if selected {
			selection++
		}
	}
	if selection > 1 {
		return nil, errors.New("select one configured Modbus family")
	}
	if err := validateHeldFreshness(config.Options); err != nil {
		return nil, err
	}
	switch {
	case options.SunSpecRTU != nil:
		var resolved resolvedSunSpecRTU
		record.plan, resolved, err = planSunSpecRTU(config, *options.SunSpecRTU)
		record.sunSpecRTU = &resolved
	case options.Legacy != nil:
		var resolved resolvedLegacy
		record.plan, resolved, err = planLegacy(config, *options.Legacy)
		record.legacy = &resolved
	case options.ProtocolII != nil:
		var resolved resolvedProtocolII
		record.plan, resolved, err = planProtocolII(config, *options.ProtocolII)
		record.protocolII = &resolved
	case options.TeslaHSC != nil:
		record.plan, err = planCharger(config, options.TeslaHSC)
		record.gen3 = options.TeslaHSC
	case options.Growatt != nil:
		var resolved resolvedGrowatt
		record.plan, resolved, err = planGrowatt(config, options.Growatt.withDefaults())
		record.growatt = &resolved
	default:
		var resolved resolvedTCP
		record.plan, resolved, err = planModbus(config, options.tcpOptions)
		record.tcp = &resolved
	}
	if err != nil {
		return nil, err
	}
	record.enabled = config.Enabled
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.planned == nil {
		f.planned = make(map[semdriver.InstanceKey]factoryPlan)
	}
	f.planned[record.plan.Instance] = record
	plan := record.plan
	plan.Transports = append([]semdriver.TransportClaim(nil), plan.Transports...)
	return []semdriver.InstancePlan{plan}, nil
}

// Construct creates an instance from an enabled plan without opening an endpoint.
func (f *Factory) Construct(_ context.Context, plan semdriver.InstancePlan) (semdriver.Instance, error) {
	f.mu.Lock()
	record, ok := f.planned[plan.Instance]
	f.mu.Unlock()
	if !ok || !record.enabled || plan.Driver != record.plan.Driver || plan.RetryPolicy != record.plan.RetryPolicy ||
		len(plan.Transports) != 1 || plan.Transports[0] != record.plan.Transports[0] {
		return nil, errors.New("instance does not match an enabled Modbus plan")
	}
	if record.legacy != nil {
		return newLegacyInstance(*record.legacy), nil
	}
	if record.sunSpecRTU != nil {
		return newSunSpecRTUInstance(plan.Instance, *record.sunSpecRTU), nil
	}
	if record.protocolII != nil {
		return &protocolIIInstance{instance: plan.Instance, config: *record.protocolII, open: openGrowatt}, nil
	}
	if record.growatt != nil {
		return &growattInstance{instance: plan.Instance, config: *record.growatt, open: openGrowatt}, nil
	}
	if record.gen3 != nil {
		return &gen3Instance{instance: plan.Instance, options: *record.gen3}, nil
	}
	switch record.tcp.options.Family {
	case "sunspec":
		return &sunSpecInstance{instance: plan.Instance, config: *record.tcp}, nil
	case "huawei.smartlogger", "huawei.sdongle", "huawei.emma":
		config := *record.tcp
		config.events = f.huaweiTransport.counter(config.options.Family)
		instance, err := newHuaweiInstance(plan, config)
		if err != nil {
			return nil, rejectedConfiguration(err)
		}
		return instance, nil
	}
	return nil, errors.New("the configured Modbus TCP family has no managed composition")
}

type growattEndpoint interface {
	Read(context.Context, byte, modbus.ReadRegistersRequest) (modbus.ReadRegistersResponse, modbus.RTUReadEvidence, error)
	Close() error
}

func openGrowatt(config modbus.RTUProductionConfig) (growattEndpoint, error) {
	return modbus.OpenRTUProductionEndpoint(config)
}

type growattInstance struct {
	instance semdriver.InstanceKey
	config   resolvedGrowatt
	open     func(modbus.RTUProductionConfig) (growattEndpoint, error)

	fenced        atomic.Bool
	observeCancel atomic.Pointer[context.CancelFunc]
	mu            sync.Mutex
	endpoint      growattEndpoint
	points        *retainedPoints
	closeErr      error
}

func (i *growattInstance) Start(ctx context.Context, session semdriver.Session) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.fenced.Load() || i.endpoint != nil {
		return errors.New("the Growatt RS-485 instance has started or been fenced")
	}
	publisher, err := i.publisher(session)
	if err != nil {
		return err
	}
	serial := i.config.serial
	timing, err := serial.timing()
	if err != nil {
		return err
	}
	endpoint, err := i.open(modbus.RTUProductionConfig{
		Endpoint: string(i.instance),
		Serial: modbus.RTUSerialConfig{Path: serial.SerialPath, Baud: serial.Baud,
			DataBits: 8, Parity: serial.Parity, StopBits: serial.StopBits},
		Timing: timing, ResponseTimeout: serial.ResponseTimeout, Enabled: true, Admission: i,
	})
	if err != nil {
		return serialOpenFailure(growattEndpointError(err))
	}
	// A failed open can return a nil endpoint inside a non-nil interface.
	i.endpoint = endpoint
	i.points = newRetainedPoints(session, map[string]pointWindow{classBattery: bothKinds(i.config.options.Freshness)})
	native := newRetainedNativeSession(session).Native()
	_, err = i.observe(ctx, native, publisher)
	if err == nil {
		err = i.registerGrowattObservation(native, publisher)
	}
	if err == nil {
		return nil
	}
	i.FenceWithdrawal()
	return errors.Join(transportFailure(err), i.closeEndpoint())
}

func (i *growattInstance) publisher(session semdriver.Session) (*storage.Publisher, error) {
	identity, err := resourceIdentity(session, i.instance)
	if err != nil {
		return nil, err
	}
	scope := identity.Scope()
	stamp, err := session.Prepare(nil)
	if err != nil {
		return nil, err
	}
	publisher, err := storage.New(storage.Config{
		Installation: scope.Installation, Driver: scope.Driver, Instance: scope.Instance, Bridge: scope.Bridge,
		System: i.config.options.System, Battery: i.config.options.Battery, Freshness: i.config.options.Freshness,
		First: stamp.DriverGeneration == "1",
	}, identity, session)
	return publisher, rejectedConfiguration(err)
}

func resourceIdentity(session semdriver.Session, instance semdriver.InstanceKey) (semdriver.ResourceIdentity, error) {
	scoped, ok := session.(semdriver.ResourceIdentitySession)
	if !ok {
		return nil, errors.New("the Modbus instance requires a session resource identity port")
	}
	identity := scoped.ResourceIdentity()
	if identity == nil {
		return nil, errors.New("the Modbus session resource identity port is unavailable")
	}
	scope := identity.Scope()
	if scope.Driver != modbusKind || scope.Instance != instance {
		return nil, errors.New("the Modbus session is for another instance")
	}
	return identity, nil
}

func (i *growattInstance) FenceWithdrawal() {
	i.fenced.Store(true)
	if cancel := i.observeCancel.Load(); cancel != nil {
		(*cancel)()
	}
}

func (i *growattInstance) Stop(_ context.Context) semdriver.CloseReport {
	i.FenceWithdrawal()
	i.mu.Lock()
	defer i.mu.Unlock()
	err := i.closeEndpoint()
	return semdriver.CloseReport{Confirmed: err == nil, Err: err}
}

func (i *growattInstance) closeEndpoint() error {
	if i.endpoint != nil {
		i.closeErr = growattEndpointError(i.endpoint.Close())
		i.endpoint = nil
	}
	return i.closeErr
}

func growattEndpointError(err error) error {
	var pathError *fs.PathError
	if errors.As(err, &pathError) {
		return fmt.Errorf("%s Growatt RS-485 endpoint: %w", pathError.Op, pathError.Err)
	}
	return err
}

func (i *growattInstance) AdmitRTURead(request modbus.RTUReadAdmissionRequest) bool {
	if i.fenced.Load() || request.Endpoint != string(i.instance) || request.UnitID != i.config.options.UnitID ||
		request.Function != modbus.FunctionReadHoldingRegisters {
		return false
	}
	switch request.Offset {
	case 0x0001:
		return request.Quantity == 7
	case 0x000d:
		return request.Quantity == 29
	case 0x0100:
		return request.Quantity == 12
	case 0x010d:
		return request.Quantity == 2
	case 0x0070:
		return request.Quantity == 1
	case 0x0071, 0x0081:
		return request.Quantity == 16
	default:
		return false
	}
}

type growattReader struct {
	endpoint growattEndpoint
	receipt  storage.Receipt
}

func (r *growattReader) ReadHolding(ctx context.Context, unit byte, request modbus.ReadRegistersRequest) (modbus.ReadRegistersResponse, error) {
	response, evidence, err := r.endpoint.Read(ctx, unit, request)
	if err == nil {
		r.receipt = storage.Receipt{
			Wall: evidence.ReceiptWall, Mono: evidence.ReceivedAt, ClockEpoch: evidence.ClockEpoch,
		}
		if evidence.Endpoint != "" && evidence.Generation != 0 && evidence.RequestID != 0 {
			r.receipt.ObservationID = fmt.Sprintf("%s:%d:%d", evidence.Endpoint, evidence.Generation, evidence.RequestID)
		}
	}
	return response, err
}

type growattObservationResult struct {
	storage.NativeStatus
	UnitID    byte
	Profile   string
	Qualified bool
}

func (i *growattInstance) observe(ctx context.Context, registry semdriver.NativeRegistry, publisher *storage.Publisher) (growattObservationResult, error) {
	if err := ctx.Err(); err != nil {
		return growattObservationResult{}, err
	}
	native := growattReader{endpoint: i.endpoint}
	reader := storage.GrowattReader{
		Session: &native, Unit: i.config.options.UnitID,
		Revision: growatt.BMSRevisionTuple{Family: "1xSxxP ESS", FileRevision: "Rev2.01", HeaderVersion: "V2.0", CumulativeRevision: "2.02"},
		Receipt:  func() storage.Receipt { return native.receipt },
	}
	status, err := publisher.NativeStatus(ctx, reader)
	if err != nil {
		return growattObservationResult{}, deviceFailure(err)
	}
	if i.fenced.Load() {
		return growattObservationResult{}, errors.New("the Growatt RS-485 instance is fenced")
	}
	if err := ctx.Err(); err != nil {
		return growattObservationResult{}, err
	}
	unit, profile, qualified := status.ReadOnlyQualification()
	if !qualified {
		return growattObservationResult{}, deviceFailure(errors.New("the Growatt RS-485 base observation has no valid receipt"))
	}
	observation := storage.GrowattObservation{Status: status.Status, Receipt: status.Receipt}
	if status.Diagnostic != nil {
		observation.Diagnostic = &status.Diagnostic.Typed
	}
	if err := publisher.PublishGrowatt(ctx, observation); err != nil {
		return growattObservationResult{}, err
	}
	if err := registerStorageMembers(registry, growattStorageKind, publisher); err != nil {
		return growattObservationResult{}, err
	}
	if err := i.points.holdGrowatt(status.Status, observation.Diagnostic, status.Receipt.Wall); err != nil {
		return growattObservationResult{}, err
	}
	return growattObservationResult{NativeStatus: status, UnitID: unit, Profile: profile, Qualified: qualified}, nil
}

func (i *growattInstance) registerGrowattObservation(registry semdriver.NativeRegistry, publisher *storage.Publisher) error {
	lifetime, cancel := context.WithCancel(context.Background())
	i.observeCancel.Store(&cancel)
	if i.fenced.Load() {
		cancel()
		return errors.New("the Growatt RS-485 instance is fenced")
	}
	spec := semdriver.MethodSpec{Local: "observe-growatt-storage", Schema: "modbus.storage.growatt.observe/v1", Scope: "diagnostic"}
	return registry.Method(registry.Root(), spec, func(ctx context.Context, arg []byte) ([]byte, error) {
		var input struct{}
		arg = bytes.TrimSpace(arg)
		if len(arg) == 0 || arg[0] != '{' || decodeOperand(arg, &input) != nil {
			return nil, errors.New("the Growatt observation takes an empty object")
		}
		i.mu.Lock()
		defer i.mu.Unlock()
		if i.fenced.Load() || i.endpoint == nil {
			return nil, errors.New("the Growatt RS-485 instance is fenced")
		}
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		stop := context.AfterFunc(lifetime, cancel)
		defer stop()
		status, err := i.observe(ctx, registry, publisher)
		if err != nil {
			return nil, err
		}
		return json.Marshal(status)
	})
}

const growattStorageKind semreg.DefinitionID = "native.growatt.bms.rs485.v202.observation"

func registerStorageMembers(registry semdriver.NativeRegistry, kind semreg.DefinitionID, publisher *storage.Publisher) error {
	nodes := make(map[semdriver.NodeID]semdriver.NodeRef)
	for _, member := range publisher.Members() {
		node, ok := nodes[member.Key.Node]
		if !ok {
			var err error
			node, err = registry.Node(semdriver.NodeSpec{
				Kind: kind, Local: member.Key.Node, Contract: "modbus.storage/v1",
			})
			if err != nil {
				return err
			}
			nodes[member.Key.Node] = node
		}
		spec := semdriver.MemberSpec{Local: member.Key.Local, Schema: "modbus.storage.native/v1", Mode: "read", Scope: "diagnostic"}
		if err := registry.ReadMember(node, spec, func(context.Context) ([]byte, error) {
			native := member.Native
			if kind == growattStorageKind {
				var ok bool
				native, ok = publisher.CurrentGrowattMember(member.Key)
				if !ok {
					return nil, errors.New("this diagnostic is absent from the latest Growatt observation")
				}
			}
			return json.Marshal(native)
		}); err != nil {
			return err
		}
	}
	return nil
}
