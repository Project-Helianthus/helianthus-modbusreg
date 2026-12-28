package driver

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"time"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
	modbussession "github.com/Project-Helianthus/helianthus-modbus/session"
	modbusreg "github.com/Project-Helianthus/helianthus-modbusreg"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/limits"
	"github.com/Project-Helianthus/helianthus-modbusreg/sunspec"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// replyGrace lets the transport's own timer end a wait first. That timer keeps
// the connection; the context that bounds the wait closes it.
const replyGrace = 100 * time.Millisecond

// tcpTransactions is how many requests a connection has before the transport
// gives one of them the transaction identifier of an earlier one.
const tcpTransactions = 1 << 16

type tcpRegisterAccess struct {
	endpoint    *modbus.TCPEndpoint
	clock       modbus.TCPMonotonicClock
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
	// requests counts what may have taken a transaction on the connection.
	requests uint64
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
		endpoint: endpoint, clock: config.Clock, connection: connection, scope: scope, pacing: resolved.options.Pacing, sunSpecPlan: resolved.sunSpecPlan,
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
	a.requests++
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

// read runs one request. The timeout begins after the wait for the pacing.
func (a *tcpRegisterAccess) read(ctx context.Context, unit byte, req modbus.ReadRegistersRequest, cycle uint64, timeout time.Duration) (modbusreg.LogicalViewSnapshot, error) {
	if err := a.acquire(ctx); err != nil {
		return modbusreg.LogicalViewSnapshot{}, err
	}
	defer a.release()
	return a.readAcquired(ctx, unit, req, cycle, timeout)
}

// readUntil runs one request whose own deadline is end, the wait for the pacing
// included. The matching reply counts until then. ctx is that of the caller and
// ends the read with its own reason.
func (a *tcpRegisterAccess) readUntil(ctx context.Context, unit byte, req modbus.ReadRegistersRequest, end time.Time) (modbusreg.LogicalViewSnapshot, error) {
	waiting, cancel := context.WithDeadline(ctx, end)
	defer cancel()
	if err := a.acquire(waiting); err != nil {
		return modbusreg.LogicalViewSnapshot{}, err
	}
	defer a.release()
	timeout := time.Until(end)
	if timeout <= 0 {
		return modbusreg.LogicalViewSnapshot{}, context.DeadlineExceeded
	}
	return a.readAcquired(ctx, unit, req, 0, timeout)
}

func (a *tcpRegisterAccess) readAcquired(ctx context.Context, unit byte, req modbus.ReadRegistersRequest, cycle uint64, timeout time.Duration) (modbusreg.LogicalViewSnapshot, error) {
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
	batch, err := a.awaitReply(ctx, handle, unit, req.Function())
	if err != nil {
		return modbusreg.LogicalViewSnapshot{}, err
	}
	return tcpLogicalView(batch, a.logicalID, req.Quantity())
}

// awaitReply waits for the reply to the one request in flight. The transport
// drops a frame that matches no request and keeps the request waiting, so a
// matching reply behind such a frame still counts. Without one, a frame that
// answered this request for another unit states why, unless ctx ended before the
// wait did: the matching reply could still have come. An error beside the view is
// that of another frame, such as a malformed late reply to an earlier request.
func (a *tcpRegisterAccess) awaitReply(ctx context.Context, handle modbus.TCPRequestHandle, unit byte, function modbus.FunctionCode) (modbus.TCPReadBatch, error) {
	var conflict *unitConflictError
	for {
		batch, err := a.readUntilDeadline(ctx, handle)
		for _, response := range batch.Responses {
			frame := response.DiagnosticProvenance()
			if conflict == nil && a.firstTransactions() && answersForAnotherUnit(frame, a.connection.ConnectionID(), a.connection.Generation(), unit, function) {
				conflict = &unitConflictError{frame: frame}
			}
		}
		if len(batch.Views) != 0 {
			return batch, nil
		}
		waiting := a.endpoint.Snapshot().Resources.WaitingResponses != 0
		if waiting && slices.ContainsFunc(batch.Responses, isMalformedReply) {
			// The request still waits, so the malformed reply is not its own.
			if ctx.Err() == nil {
				continue
			}
			err = ctx.Err()
		}
		if err == nil {
			if waiting {
				continue
			}
			// The wait ended while the transport examined the last frame.
			err = context.DeadlineExceeded
		}
		if abandonedRequestsFull(err) {
			// The transport reports only that it could not keep the request.
			ended := ctx.Err()
			if ended == nil {
				ended = context.DeadlineExceeded
			}
			err = errors.Join(ended, err)
		}
		if waiting {
			// A request left in flight would make a later frame ambiguous.
			_ = a.endpoint.Cancel(handle)
		}
		if errors.Is(err, context.Canceled) {
			// The socket timeout is a side effect of interrupting the canceled read.
			return modbus.TCPReadBatch{}, context.Canceled
		}
		if exception := exceptionReply(err); exception != nil {
			// A malformed late reply in the same batch is not the answer.
			return modbus.TCPReadBatch{}, exception
		}
		if conflict != nil && ctx.Err() == nil && endedWithoutReply(err) {
			conflict.err = err
			return modbus.TCPReadBatch{}, conflict
		}
		return modbus.TCPReadBatch{}, err
	}
}

// readUntilDeadline examines the next frames within the deadline of the request.
// Past it, the transport would abandon the request and keep reading for the late
// reply until its longer response deadline. An ended context lets it abandon the
// request and return at once.
func (a *tcpRegisterAccess) readUntilDeadline(ctx context.Context, handle modbus.TCPRequestHandle) (modbus.TCPReadBatch, error) {
	remaining := handle.DeadlineOffset() - a.clock.Now()
	if remaining > 0 {
		remaining += replyGrace
	}
	ctx, cancel := context.WithTimeout(ctx, remaining)
	defer cancel()
	return a.endpoint.Read(ctx, a.connection)
}

// abandonedRequestsFull reports that a request passed its deadline while the
// transport held as many abandoned requests as it can. It then closes the
// connection, and its error need not name the deadline.
func abandonedRequestsFull(err error) bool {
	var protocol *modbus.ProtocolError
	return errors.As(err, &protocol) && protocol.Kind == modbus.ErrorInvalidRange && protocol.Field == "tombstones"
}

func isMalformedReply(response modbus.WireResponse) bool {
	return response.Outcome() == modbus.WireMalformedResponse
}

// exceptionReply returns the Modbus exception among the joined errors of a batch.
// The transport reports one only for the request in flight: a late exception to
// an abandoned request is no error.
func exceptionReply(err error) *modbus.ProtocolError {
	var protocol *modbus.ProtocolError
	if errors.As(err, &protocol) && protocol.Kind == modbus.ErrorExceptionResponse {
		return protocol
	}
	var joined interface{ Unwrap() []error }
	if errors.As(err, &joined) {
		for _, member := range joined.Unwrap() {
			if exception := exceptionReply(member); exception != nil {
				return exception
			}
		}
	}
	return nil
}

// firstTransactions reports that no request of this connection had the
// transaction identifier of an earlier one. After that, a delayed duplicate of an
// old reply can carry the transaction of the read in flight. The transport calls
// both active and does not state the earlier use, so neither proves a conflict.
func (a *tcpRegisterAccess) firstTransactions() bool { return a.requests <= tcpTransactions }

// answersForAnotherUnit reports that a dropped frame carries the transaction of
// the request in flight on this connection generation, answers its function and
// names another unit. The transport owner states what the transaction was when
// the frame arrived. A frame of any other request proves nothing.
func answersForAnotherUnit(frame modbus.DiagnosticFrameProvenance, connection, generation uint64, unit byte, function modbus.FunctionCode) bool {
	return frame.TransactionIDPresent && frame.TransactionDisposition == modbus.TransactionActive &&
		frame.ConnectionID == connection &&
		frame.ReceivedTransportGeneration == generation && frame.ActiveTransportGeneration == generation &&
		frame.RequestedUnitID == unit && frame.RequestedFunction == function &&
		frame.ReceivedFunction&^modbusExceptionBit == function && frame.UnitID != unit
}

const modbusExceptionBit modbus.FunctionCode = 0x80

// endedWithoutReply reports that a wait timed out or lost its connection. A
// canceled wait and a reply of the requested unit have their own reason.
func endedWithoutReply(err error) bool {
	class, _, ok := exchangeFailure(err)
	return ok && !errors.Is(err, context.Canceled) &&
		(class == semdriver.FailureTimeout || class == semdriver.FailureTransportClosed)
}

// unitConflictError is the end of a read that another unit answered. frame is
// the transport's evidence of the dropped reply and err ended the wait for the
// requested unit.
type unitConflictError struct {
	frame modbus.DiagnosticFrameProvenance
	err   error
}

func (e *unitConflictError) cause() string {
	return fmt.Sprintf("the device answered for unit %d instead of unit %d", e.frame.UnitID, e.frame.RequestedUnitID)
}

// Error leaves out the text of err, which can name the endpoint.
func (e *unitConflictError) Error() string {
	return fmt.Sprintf("%s (function %d, transaction %d, connection %d, generation %d)", e.cause(),
		e.frame.RequestedFunction, e.frame.TransactionID, e.frame.ConnectionID, e.frame.ReceivedTransportGeneration)
}

func (e *unitConflictError) Unwrap() error { return e.err }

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
	a.connection, a.dialedAt, a.requests = connection, time.Now(), 0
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
