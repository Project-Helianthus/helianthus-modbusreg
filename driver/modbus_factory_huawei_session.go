package driver

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
	modbussession "github.com/Project-Helianthus/helianthus-modbus/session"
	"github.com/Project-Helianthus/helianthus-modbusreg/huawei"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// huaweiProviderSession gives the registry provider one owned TCP generation.
type huaweiProviderSession struct {
	access     *tcpRegisterAccess
	connection modbus.TCPConnectionHandle
	evidence   []string

	// silentLimit, when set, is the number of requests without any reply that
	// ends a cycle. silent counts them and gaveUp says that the limit ended it.
	silentLimit int
	silent      int
	gaveUp      bool

	// answered, unanswered and lost tell a first cycle that reached the device
	// from one that did not. unanswered is the first failed exchange and lost
	// the first one that found the connection closed.
	answered   bool
	unanswered error
	lost       error
	// end stops the running cycle: its connection is lost or silentLimit is
	// reached.
	end func()
}

func (s *huaweiProviderSession) noteFailure(err error) {
	class, _, ok := exchangeFailure(err)
	switch {
	case !ok:
		return
	case class == semdriver.FailureOther:
		// An exception or an invalid reply comes from the device.
		s.answered = true
		return
	case class == semdriver.FailureTransportClosed && s.lost == nil:
		s.lost = err
		s.endCycle()
	}
	if s.unanswered == nil {
		s.unanswered = err
	}
	s.silent++
	if !s.answered && s.silent == s.silentLimit {
		s.gaveUp = true
		s.endCycle()
	}
}

func (s *huaweiProviderSession) endCycle() {
	if s.end != nil {
		s.end()
	}
}

// firstCycleFailure returns the failure of a cycle that lost its connection or
// got no reply at all.
func (s *huaweiProviderSession) firstCycleFailure() error {
	if s.lost != nil {
		return s.lost
	}
	if !s.answered {
		return s.unanswered
	}
	return nil
}

var _ huawei.ProviderSession = (*huaweiProviderSession)(nil)

func newHuaweiProviderSession(access *tcpRegisterAccess) *huaweiProviderSession {
	return &huaweiProviderSession{access: access, connection: access.connection}
}

func (s *huaweiProviderSession) Close() error {
	if s.connection != s.access.connection || s.access.endpoint.Snapshot().ReconnectRequired {
		// The endpoint recovery path already retired this session.
		return nil
	}
	return s.access.endpoint.CloseConnection(s.connection)
}

func (s *huaweiProviderSession) ReadHolding(ctx context.Context, unit byte, req modbus.ReadRegistersRequest) (modbus.ReadRegistersResponse, error) {
	if req.Function() != modbus.FunctionReadHoldingRegisters || req.Quantity() > 123 {
		return modbus.ReadRegistersResponse{}, errors.New("the Huawei provider session admits FC03 only")
	}
	a := s.access
	response, err := s.exchange(ctx, func(sequence uint64) (modbus.TCPRequestHandle, error) {
		return a.endpoint.EnqueueRead(modbus.TCPReadPlan{
			Connection: s.connection, UnitID: unit, AuthorizationScope: a.scope,
			PollGeneration: s.connection.Generation(), DeadlineIdentity: sequence, Timeout: modbussession.SessionTimeout(ctx),
			Reads: []modbus.TCPLogicalRead{{LogicalViewID: sequence, Request: req}},
		})
	}, func(wire modbus.WireProvenance) bool {
		return wire.UnitID == unit && wire.RequestedFunction == req.Function() && wire.Offset == req.Offset() && wire.Quantity == req.Quantity()
	})
	if err != nil {
		return modbus.ReadRegistersResponse{}, err
	}
	return modbus.DecodeReadRegistersResponse(req, response.Bytes()[7:])
}

func (s *huaweiProviderSession) ReadDeviceIdentification(ctx context.Context, unit byte, input huawei.IdentificationRequest) (huawei.IdentificationPage, error) {
	request, err := huaweiDeviceIDRequest(input)
	if err != nil {
		return huawei.IdentificationPage{}, err
	}
	a := s.access
	limits := modbus.DefaultDeviceIDLimits()
	// The native provider owns continuation and its between-request cadence.
	limits.MaxSegments = 1
	response, err := s.exchange(ctx, func(sequence uint64) (modbus.TCPRequestHandle, error) {
		return a.endpoint.EnqueueDeviceID(modbus.TCPDeviceIDPlan{
			Connection: s.connection, UnitID: unit, AuthorizationScope: a.scope,
			PollGeneration: s.connection.Generation(), DeadlineIdentity: sequence, Timeout: modbussession.SessionTimeout(ctx),
			Request: request, Limits: limits, Decoding: modbus.DeviceIDDecodingTolerant,
		})
	}, func(wire modbus.WireProvenance) bool {
		return wire.UnitID == unit && wire.RequestedFunction == modbus.FunctionEncapsulatedInterface
	})
	if err != nil {
		return huawei.IdentificationPage{}, err
	}
	if page, ok := response.DeviceIDPage(); ok {
		return huaweiIdentificationPage(page), nil
	}
	_, err = modbus.DecodeDeviceIDPage(request, response.Bytes()[7:])
	if err == nil {
		err = errors.New("the Modbus endpoint did not retain the identification page")
	}
	return huawei.IdentificationPage{}, err
}

func huaweiDeviceIDRequest(input huawei.IdentificationRequest) (modbus.DeviceIDRequest, error) {
	switch input.ReadDeviceIDCode {
	case 1:
		return modbus.NewDeviceIDRequest(modbus.DeviceIDAccess(input.ReadDeviceIDCode), input.ObjectID)
	case 3:
		return modbus.NewExtendedDeviceIDStreamRequest(input.ObjectID)
	default:
		return modbus.DeviceIDRequest{}, errors.New("the Huawei provider identification code is not admitted")
	}
}

func huaweiIdentificationPage(page modbus.DeviceIDPage) huawei.IdentificationPage {
	out := huawei.IdentificationPage{
		ReadDeviceIDCode: uint8(page.AccessCode), Conformity: uint8(page.Conformity), ResponseBytes: len(page.PDU),
		DeclaredObjects: page.DeclaredObjects, More: page.MoreFollows(), NextObjectID: page.NextObjectID,
	}
	for _, object := range page.Objects {
		out.Objects = append(out.Objects, huawei.GatewayInventoryObject{ObjectID: object.ID, Value: append([]byte(nil), object.Value...)})
	}
	return out
}

func (s *huaweiProviderSession) exchange(ctx context.Context, enqueue func(uint64) (modbus.TCPRequestHandle, error), match func(modbus.WireProvenance) bool) (modbus.WireResponse, error) {
	a := s.access
	if err := a.acquire(ctx); err != nil {
		return modbus.WireResponse{}, err
	}
	defer a.release()
	if a.isFenced() {
		return modbus.WireResponse{}, errors.New("the Huawei provider session is fenced")
	}
	a.logicalID++
	handle, err := enqueue(a.logicalID)
	if err != nil {
		return modbus.WireResponse{}, err
	}
	a.lastRequest = handle
	dispatch, ok := a.endpoint.Dispatch()
	if !ok || dispatch.RequestID() != handle.RequestID() || a.isFenced() {
		_ = a.endpoint.Cancel(handle)
		return modbus.WireResponse{}, errors.New("the Huawei provider read did not dispatch")
	}
	if _, err := a.endpoint.Write(ctx, dispatch); err != nil {
		err = huaweiReadError(err)
		s.noteFailure(err)
		return modbus.WireResponse{}, err
	}
	defer func() {
		// A frame of an earlier request or an ended context can end the wait
		// first. A request left in flight would make a later frame ambiguous.
		if a.endpoint.Snapshot().Resources.WaitingResponses != 0 {
			_ = a.endpoint.Cancel(handle)
		}
	}()
	for ctx.Err() == nil {
		batch, err := a.endpoint.Read(ctx, s.connection)
		if err != nil {
			err = huaweiReadError(err)
			s.noteFailure(err)
			return modbus.WireResponse{}, err
		}
		for _, response := range batch.Responses {
			if response.Deliverable() && match(response.Provenance()) {
				s.answered = true
				s.evidence = append(s.evidence, fmt.Sprintf("sha256:%x", sha256.Sum256(response.Bytes())))
				return response, nil
			}
		}
	}
	s.noteFailure(ctx.Err())
	return modbus.WireResponse{}, ctx.Err()
}

func huaweiReadError(err error) error {
	var timeout interface{ Timeout() bool }
	if errors.As(err, &timeout) && timeout.Timeout() {
		return errors.Join(context.DeadlineExceeded, err)
	}
	return err
}

type huaweiTransportKey struct {
	family   string
	function modbus.FunctionCode
	outcome  modbus.TCPTransportEventKind
}

// huaweiTransportCounts holds the counters of the running Huawei instances.
type huaweiTransportCounts struct {
	mu      sync.Mutex
	running map[*huaweiTransportCounter]struct{}
}

// huaweiTransportCounter counts the transport events of one instance.
type huaweiTransportCounter struct {
	owner  *huaweiTransportCounts
	family string
	totals map[huaweiTransportKey]uint64
}

var _ modbus.TCPTransportEventSink = (*huaweiTransportCounter)(nil)

func (c *huaweiTransportCounts) counter(family string) *huaweiTransportCounter {
	return &huaweiTransportCounter{owner: c, family: family, totals: make(map[huaweiTransportKey]uint64)}
}

func (c *huaweiTransportCounter) start() {
	if c == nil {
		return
	}
	c.owner.mu.Lock()
	defer c.owner.mu.Unlock()
	if c.owner.running == nil {
		c.owner.running = make(map[*huaweiTransportCounter]struct{})
	}
	c.owner.running[c] = struct{}{}
}

func (c *huaweiTransportCounter) stop() {
	if c == nil {
		return
	}
	c.owner.mu.Lock()
	defer c.owner.mu.Unlock()
	delete(c.owner.running, c)
}

// RecordTCPTransportEvent counts the read exchanges of the logger and dongle
// families by closed categories: no endpoint, label, unit or raw bytes.
func (c *huaweiTransportCounter) RecordTCPTransportEvent(event modbus.TCPTransportEvent) {
	if c.family != familySmartLogger && c.family != familySDongle {
		return
	}
	if event.RequestedFunction != modbus.FunctionReadHoldingRegisters && event.RequestedFunction != modbus.FunctionEncapsulatedInterface {
		return
	}
	switch event.Kind {
	case modbus.TCPEventWriteInvocation, modbus.TCPEventResponseReceive, modbus.TCPEventResponseTimerFire, modbus.TCPEventCallerCancellation:
	default:
		return
	}
	c.owner.mu.Lock()
	defer c.owner.mu.Unlock()
	addCount(c.totals, huaweiTransportKey{c.family, event.RequestedFunction, event.Kind}, 1)
}

func addCount(totals map[huaweiTransportKey]uint64, key huaweiTransportKey, count uint64) {
	if totals[key] > ^uint64(0)-count {
		totals[key] = ^uint64(0)
		return
	}
	totals[key] += count
}

// TransportMetrics returns the native transport event counts of the running
// Huawei SmartLogger and S-Dongle instances in Prometheus text format, summed
// over the instances of a family. It returns an empty string while nothing has
// been counted.
func (f *Factory) TransportMetrics() string {
	return f.huaweiTransport.text()
}

func (c *huaweiTransportCounts) text() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	totals := make(map[huaweiTransportKey]uint64)
	for counter := range c.running {
		for key, count := range counter.totals {
			addCount(totals, key, count)
		}
	}
	if len(totals) == 0 {
		return ""
	}
	lines := make([]string, 0, len(totals))
	for key, total := range totals {
		function := "fc03"
		if key.function == modbus.FunctionEncapsulatedInterface {
			function = "fc2b_mei0e"
		}
		lines = append(lines, fmt.Sprintf("helianthus_huawei_transport_events_total{family=%q,function=%q,outcome=%q} %d\n", key.family, function, key.outcome, total))
	}
	sort.Strings(lines)
	return "# HELP helianthus_huawei_transport_events_total Read-only Huawei native transport events.\n# TYPE helianthus_huawei_transport_events_total counter\n" + strings.Join(lines, "")
}
