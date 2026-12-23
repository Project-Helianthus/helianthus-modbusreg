package driver

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"time"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
	modbussession "github.com/Project-Helianthus/helianthus-modbus/session"
	modbusreg "github.com/Project-Helianthus/helianthus-modbusreg"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/limits"
	"github.com/Project-Helianthus/helianthus-modbusreg/sunspec"
)

type tcpRegisterAccess struct {
	endpoint    *modbus.TCPEndpoint
	connection  modbus.TCPConnectionHandle
	scope       string
	pacing      *tcpPacing
	sunSpecPlan sunspec.ChainPlan

	run           chan struct{}
	fenced        atomic.Bool
	instanceFence *atomic.Bool
	connectedAt   time.Time
	dialedAt      time.Time
	lastRequest   modbus.TCPRequestHandle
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
		return nil, rejectedConfiguration(err)
	}
	connection, err := endpoint.DialConnection(ctx, resolved.tcp.DialTimeout)
	if err != nil {
		return nil, dialFailure(errors.Join(err, endpoint.Close()))
	}
	connected := time.Now()
	return &tcpRegisterAccess{
		endpoint: endpoint, connection: connection, scope: scope, pacing: resolved.options.Pacing, sunSpecPlan: resolved.sunSpecPlan,
		run: make(chan struct{}, 1), connectedAt: connected, dialedAt: connected,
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

// held runs f while no request or reconnect uses the connection.
func (a *tcpRegisterAccess) held(f func()) {
	a.run <- struct{}{}
	defer func() { <-a.run }()
	f()
}

func (a *tcpRegisterAccess) release() {
	a.completedAt = time.Now()
	<-a.run
}

func (a *tcpRegisterAccess) waitPacing(ctx context.Context) error {
	if a.pacing == nil {
		return ctx.Err()
	}
	ready := a.dialedAt.Add(a.pacing.Settle)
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
	a.lastRequest = handle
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

type tcpReconnectWaiter struct{}

func (tcpReconnectWaiter) Wait(ctx context.Context, duration time.Duration) error {
	return waitProviderCadence(ctx, duration)
}

// reconnect consumes the transport's authorization and restores the socket
// for the next acquisition. No previous read or write is retransmitted.
func (a *tcpRegisterAccess) reconnect(ctx context.Context, dialTimeout time.Duration) error {
	select {
	case a.run <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-a.run }()
	if a.isFenced() {
		return errors.New("the Modbus TCP instance is fenced")
	}
	state := a.endpoint.Snapshot()
	// The transport closes a connection that holds too many abandoned
	// responses without asking for a reconnect.
	if !state.ReconnectRequired && state.Resources.ActiveConnections > 0 {
		return nil
	}
	// The transport may already have retired the failed connection.
	_ = a.endpoint.CloseConnection(a.connection)
	if state.ReconnectRequired && !state.ReconnectReady {
		// The failed read is never retried. A retained one would leave no room
		// for the next, which could then not be waited for. The release event
		// names no function, so the transport event counts stay as they are.
		// There is nothing to release after a write or a read the transport
		// did not retain.
		_ = a.endpoint.Cancel(a.lastRequest)
		if err := a.endpoint.WaitReconnect(ctx, a.lastRequest, tcpReconnectWaiter{}); err != nil {
			return err
		}
	}
	connection, err := a.endpoint.DialConnection(ctx, dialTimeout)
	if err != nil {
		return err
	}
	a.connection, a.dialedAt = connection, time.Now()
	a.lastRequest = modbus.TCPRequestHandle{}
	return nil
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
	reply, err := a.endpoint.WriteMultipleRegisters(ctx, a.connection, unit, address, registers, func(request modbus.RegisterWriteAdmissionRequest) bool {
		return !a.isFenced() && admit != nil && admit(request)
	})
	if modbus.IsRegisterWriteIndeterminate(err) {
		// A zero handle selects the transport's own standalone write
		// recovery, never a request retry.
		a.lastRequest = modbus.TCPRequestHandle{}
	}
	return reply, err
}

const sunSpecBase uint16 = 40000

func sunSpecAcquisitionPlan(models []uint16) (sunspec.ChainPlan, error) {
	bounds := sunspec.ChainLimits{MaxTotalWords: 1024, MaxOccurrences: 32}
	if slices.Contains(models, 701) {
		bounds.MaxTotalWords = sunspec.MaxSunSpecInverterFamilyChainWords
	}
	return sunspec.NewListedChainPlan(models, []uint16{sunSpecBase}, bounds)
}

func (a *tcpRegisterAccess) sunSpecChain(ctx context.Context, unit byte, cycle uint64) (sunspec.ChainSnapshot, error) {
	plan := a.sunSpecPlan
	if plan.SchemaRevision() == "" {
		var err error
		plan, err = sunSpecAcquisitionPlan(nil)
		if err != nil {
			return sunspec.ChainSnapshot{}, err
		}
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
