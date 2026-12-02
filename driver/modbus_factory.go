// Package driver composes configured Modbus devices for a SemReg host.
package driver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"sync"
	"sync/atomic"
	"time"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
	modbussession "github.com/Project-Helianthus/helianthus-modbus/session"
	modbusreg "github.com/Project-Helianthus/helianthus-modbusreg"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/limits"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/storage"
	"github.com/Project-Helianthus/helianthus-modbusreg/growatt"
	"github.com/Project-Helianthus/helianthus-modbusreg/sunspec"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// Factory plans configured Modbus instances from the host envelope.
type Factory struct {
	mu      sync.Mutex
	planned map[semdriver.InstanceKey]factoryPlan
}

type factoryPlan struct {
	plan    semdriver.InstancePlan
	enabled bool
	growatt *resolvedGrowatt
	tcp     *resolvedTCP
}

var _ semdriver.Factory = (*Factory)(nil)

// Descriptor declares the kind handled by this factory.
func (*Factory) Descriptor() semdriver.Descriptor {
	return semdriver.Descriptor{Kinds: []semdriver.DriverKind{modbusKind}}
}

// Plan resolves the configured transport and options without opening an endpoint.
func (f *Factory) Plan(config semdriver.Config) ([]semdriver.InstancePlan, error) {
	var options factoryOptions
	if err := decodeOperand(config.Options, &options); err != nil {
		return nil, err
	}
	var record factoryPlan
	var err error
	if options.Growatt != nil {
		if options.Label != "" || options.Family != "" || options.Units != nil || options.Pacing != nil || options.Storage != nil || options.PV != nil || options.Meter != nil {
			return nil, errors.New("select one configured Modbus family")
		}
		var resolved resolvedGrowatt
		record.plan, resolved, err = planGrowatt(config, *options.Growatt)
		record.growatt = &resolved
	} else {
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
	if record.growatt != nil {
		return &growattInstance{instance: plan.Instance, config: *record.growatt, open: openGrowatt}, nil
	}
	switch record.tcp.options.Family {
	case "sunspec":
		return &sunSpecInstance{instance: plan.Instance, config: *record.tcp}, nil
	case "huawei.smartlogger", "huawei.sdongle", "huawei.emma":
		return newHuaweiInstance(plan, *record.tcp)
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

	fenced   atomic.Bool
	mu       sync.Mutex
	endpoint growattEndpoint
	closeErr error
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
	i.endpoint, err = i.open(modbus.RTUProductionConfig{
		Endpoint: string(i.instance),
		Serial: modbus.RTUSerialConfig{Path: serial.SerialPath, Baud: serial.Baud,
			DataBits: 8, Parity: serial.Parity, StopBits: serial.StopBits},
		Timing: timing, ResponseTimeout: serial.ResponseTimeout, Enabled: true, Admission: i,
	})
	if err != nil {
		return growattEndpointError(err)
	}
	err = i.observe(ctx, session.Native(), publisher)
	if err == nil {
		return nil
	}
	i.FenceWithdrawal()
	return errors.Join(err, i.closeEndpoint())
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
	return storage.New(storage.Config{
		Installation: scope.Installation, Driver: scope.Driver, Instance: scope.Instance, Bridge: scope.Bridge,
		System: i.config.options.System, Battery: i.config.options.Battery, Freshness: i.config.options.Freshness,
		First: stamp.DriverGeneration == "1",
	}, identity, session)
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

func (i *growattInstance) FenceWithdrawal() { i.fenced.Store(true) }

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
			ObservationID: fmt.Sprintf("%s:%d:%d", evidence.Endpoint, evidence.Generation, evidence.RequestID),
			Wall:          evidence.ReceiptWall, Mono: evidence.ReceivedAt, ClockEpoch: evidence.ClockEpoch,
		}
	}
	return response, err
}

func (i *growattInstance) observe(ctx context.Context, registry semdriver.NativeRegistry, publisher *storage.Publisher) error {
	native := growattReader{endpoint: i.endpoint}
	reader := storage.GrowattReader{
		Session: &native, Unit: i.config.options.UnitID,
		Revision: growatt.BMSRevisionTuple{Family: "1xSxxP ESS", FileRevision: "Rev2.01", HeaderVersion: "V2.0", CumulativeRevision: "2.02"},
		Receipt:  func() storage.Receipt { return native.receipt },
	}
	if err := publisher.ObserveGrowatt(ctx, reader); err != nil {
		return err
	}
	return registerStorageMembers(registry, "native.growatt.bms.rs485.v202.observation", publisher.Members())
}

func registerStorageMembers(registry semdriver.NativeRegistry, kind semreg.DefinitionID, members []storage.Member) error {
	nodes := make(map[semdriver.NodeID]semdriver.NodeRef)
	for _, member := range members {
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
		if err := registry.ReadMember(node, spec, func(context.Context) ([]byte, error) { return json.Marshal(member.Native) }); err != nil {
			return err
		}
	}
	return nil
}

type tcpRegisterAccess struct {
	endpoint   *modbus.TCPEndpoint
	connection modbus.TCPConnectionHandle
	scope      string
	pacing     *tcpPacing

	run           chan struct{}
	fenced        atomic.Bool
	instanceFence *atomic.Bool
	connectedAt   time.Time
	completedAt   time.Time
	logicalID     uint64
}

var _ limits.Registers = (*tcpRegisterAccess)(nil)

func (a *tcpRegisterAccess) isFenced() bool {
	return a.fenced.Load() || a.instanceFence != nil && a.instanceFence.Load()
}

func openTCPRegisterAccess(ctx context.Context, resolved resolvedTCP, scope string) (*tcpRegisterAccess, error) {
	config, err := resolved.endpointConfig()
	if err != nil {
		return nil, err
	}
	endpoint, err := modbus.NewTCPEndpoint(config)
	if err != nil {
		return nil, err
	}
	connection, err := endpoint.DialConnection(ctx, resolved.tcp.DialTimeout)
	if err != nil {
		return nil, errors.Join(err, endpoint.Close())
	}
	return &tcpRegisterAccess{
		endpoint: endpoint, connection: connection, scope: scope, pacing: resolved.options.Pacing,
		run: make(chan struct{}, 1), connectedAt: time.Now(),
	}, nil
}

func (a *tcpRegisterAccess) acquire(ctx context.Context) error {
	select {
	case a.run <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := a.waitPacing(ctx); err != nil {
		<-a.run
		return err
	}
	return nil
}

func (a *tcpRegisterAccess) release() {
	a.completedAt = time.Now()
	<-a.run
}

func (a *tcpRegisterAccess) waitPacing(ctx context.Context) error {
	if a.pacing == nil {
		return ctx.Err()
	}
	ready := a.connectedAt.Add(a.pacing.Settle)
	if next := a.completedAt.Add(a.pacing.Gap); !a.completedAt.IsZero() && next.After(ready) {
		ready = next
	}
	delay := time.Until(ready)
	if delay <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return ctx.Err()
	}
}

func (a *tcpRegisterAccess) ReadHolding(ctx context.Context, unit byte, offset, quantity uint16) ([]uint16, error) {
	req, err := modbus.NewReadRegistersRequest(modbus.FunctionReadHoldingRegisters, offset, quantity)
	if err != nil {
		return nil, err
	}
	view, err := a.read(ctx, unit, req, 0, modbussession.SessionTimeout(ctx))
	if err != nil {
		return nil, err
	}
	return view.Record().Words, nil
}

func (a *tcpRegisterAccess) read(ctx context.Context, unit byte, req modbus.ReadRegistersRequest, cycle uint64, timeout time.Duration) (modbusreg.LogicalViewSnapshot, error) {
	if err := a.acquire(ctx); err != nil {
		return modbusreg.LogicalViewSnapshot{}, err
	}
	defer a.release()
	if a.isFenced() {
		return modbusreg.LogicalViewSnapshot{}, errors.New("the Modbus TCP instance is fenced")
	}
	a.logicalID++
	if cycle == 0 {
		cycle = a.logicalID
	}
	handle, err := a.endpoint.EnqueueRead(modbus.TCPReadPlan{
		Connection: a.connection, UnitID: unit, AuthorizationScope: a.scope,
		PollGeneration: cycle, DeadlineIdentity: cycle, Timeout: timeout,
		Reads: []modbus.TCPLogicalRead{{LogicalViewID: a.logicalID, Request: req}},
	})
	if err != nil {
		return modbusreg.LogicalViewSnapshot{}, err
	}
	dispatch, ok := a.endpoint.Dispatch()
	if !ok || dispatch.RequestID() != handle.RequestID() || a.isFenced() {
		_ = a.endpoint.Cancel(handle)
		return modbusreg.LogicalViewSnapshot{}, errors.New("the Modbus TCP read did not dispatch")
	}
	if _, err := a.endpoint.Write(ctx, dispatch); err != nil {
		return modbusreg.LogicalViewSnapshot{}, err
	}
	batch, err := a.endpoint.Read(ctx, a.connection)
	if err != nil {
		return modbusreg.LogicalViewSnapshot{}, err
	}
	return tcpLogicalView(batch, a.logicalID, req.Quantity())
}

func tcpLogicalView(batch modbus.TCPReadBatch, logicalID uint64, quantity uint16) (modbusreg.LogicalViewSnapshot, error) {
	for _, view := range batch.Views {
		if view.LogicalViewID() != logicalID || len(view.Words()) != int(quantity) {
			continue
		}
		for _, response := range batch.Responses {
			if response.WireResponseID() == view.WireResponseID() {
				return tcpViewRecord(view, response.Bytes())
			}
		}
	}
	return modbusreg.LogicalViewSnapshot{}, errors.New("the Modbus TCP read did not return its exact view and wire evidence")
}

func tcpViewRecord(view modbus.LogicalReadView, wire []byte) (modbusreg.LogicalViewSnapshot, error) {
	provenance := view.Provenance()
	return modbusreg.NewLogicalViewSnapshot(modbusreg.LogicalViewRecord{
		LogicalViewID: view.LogicalViewID(), WireResponseID: view.WireResponseID(),
		PhysicalRequestID: provenance.PhysicalRequestID, Endpoint: provenance.Wire.Endpoint,
		ConnectionID: provenance.Wire.ConnectionID, Transport: provenance.Wire.Transport,
		TransportGeneration: provenance.Wire.TransportGeneration, UnitID: provenance.Wire.UnitID,
		RequestedFunction: provenance.Wire.RequestedFunction, ReceivedFunction: provenance.Wire.ReceivedFunction,
		Table: provenance.Wire.Table, PhysicalOffset: provenance.Wire.Offset,
		PhysicalWordCount: provenance.Wire.Quantity, AuthorizationScope: provenance.AuthorizationScope,
		PollGeneration: provenance.PollGeneration, DeadlineIdentity: provenance.DeadlineIdentity,
		LogicalOffset: provenance.LogicalOffset, LogicalWordCount: provenance.LogicalWordCount,
		SliceOffset: provenance.SliceOffset, SliceWordCount: provenance.SliceWordCount,
		Words: view.Words(), WireResponseBytes: wire,
	})
}

func (a *tcpRegisterAccess) WriteMultiple(ctx context.Context, unit byte, address uint16, registers []uint16, admit modbus.RegisterWriteAdmission) (modbus.WriteMultipleRegistersAcknowledgement, error) {
	if err := a.acquire(ctx); err != nil {
		return modbus.WriteMultipleRegistersAcknowledgement{}, err
	}
	defer a.release()
	return a.endpoint.WriteMultipleRegisters(ctx, a.connection, unit, address, registers, func(request modbus.RegisterWriteAdmissionRequest) bool {
		return !a.isFenced() && admit != nil && admit(request)
	})
}

const sunSpecBase uint16 = 40000

func (a *tcpRegisterAccess) sunSpecChain(ctx context.Context, unit byte, cycle uint64) (sunspec.ChainSnapshot, error) {
	registry, err := sunspec.NewStandardSunSpecDecoderRegistry(sunspec.ModelsRevisionV1)
	if err != nil {
		return sunspec.ChainSnapshot{}, err
	}
	plan, err := sunspec.NewChainPlan(sunspec.ChainPlanSpec{
		SchemaRevision: sunspec.ModelsRevisionV1,
		BaseCandidates: []uint16{sunSpecBase},
		Limits:         sunspec.ChainLimits{MaxTotalWords: 1024, MaxOccurrences: 32},
		DecoderKeys:    registry.DecoderKeys(),
	})
	if err != nil {
		return sunspec.ChainSnapshot{}, err
	}
	chain := sunspec.NewChain(plan)
	for {
		requests := chain.NextRequests()
		if len(requests) == 0 {
			return sunspec.ChainSnapshot{}, errors.New("the SunSpec chain ended before its terminal observation")
		}
		for _, request := range requests {
			req, err := modbus.NewReadRegistersRequest(modbus.FunctionReadHoldingRegisters, request.Address(), request.WordCount())
			if err != nil {
				return sunspec.ChainSnapshot{}, err
			}
			view, err := a.read(ctx, unit, req, cycle, 2*time.Second)
			if err != nil {
				return sunspec.ChainSnapshot{}, err
			}
			snapshot, err := chain.AdmitReplay(request, view)
			if err != nil {
				return sunspec.ChainSnapshot{}, err
			}
			if len(snapshot.RawWords()) != 0 {
				return snapshot, nil
			}
		}
	}
}
