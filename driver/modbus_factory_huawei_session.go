package driver

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
	modbussession "github.com/Project-Helianthus/helianthus-modbus/session"
	"github.com/Project-Helianthus/helianthus-modbusreg/huawei"
)

// huaweiProviderSession gives the registry provider one owned TCP generation.
type huaweiProviderSession struct {
	access     *tcpRegisterAccess
	connection modbus.TCPConnectionHandle
	evidence   []string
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
		return modbus.WireResponse{}, huaweiReadError(err)
	}
	for ctx.Err() == nil {
		batch, err := a.endpoint.Read(ctx, s.connection)
		if err != nil {
			return modbus.WireResponse{}, huaweiReadError(err)
		}
		for _, response := range batch.Responses {
			if response.Deliverable() && match(response.Provenance()) {
				s.evidence = append(s.evidence, fmt.Sprintf("sha256:%x", sha256.Sum256(response.Bytes())))
				return response, nil
			}
		}
	}
	return modbus.WireResponse{}, ctx.Err()
}

func huaweiReadError(err error) error {
	var timeout interface{ Timeout() bool }
	if errors.As(err, &timeout) && timeout.Timeout() {
		return errors.Join(context.DeadlineExceeded, err)
	}
	return err
}
