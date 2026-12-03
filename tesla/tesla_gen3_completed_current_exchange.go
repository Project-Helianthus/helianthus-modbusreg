package tesla

import (
	"bytes"
	"errors"
	"time"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
)

// CompletedCurrentIdentity identifies the selected endpoint and lifecycle
// that supplied an already-completed Gen3 current-limit exchange.
type CompletedCurrentIdentity struct {
	EndpointID, SourceID, SourceEpoch string
	DriverGeneration                  uint64
	Node                              byte
	OperationVersion                  string
}

// CompletedCurrentFrame pairs a normal FC100 payload with its complete
// transport response frame.
type CompletedCurrentFrame struct {
	Payload []byte
	ADU     []byte
}

// CompletedCurrentExchange carries the receipt and exact bytes from a
// completed current-limit exchange. This evidence carries no send authority.
type CompletedCurrentExchange struct {
	CompletedCurrentIdentity
	Operation        FC100Operation
	CorrelationID    uint64
	RequestPayload   []byte
	RequestADU       []byte
	ResponseFrames   []CompletedCurrentFrame
	ReceiptWall      time.Time
	ReceiptMonotonic time.Duration
	TerminalOutcome  string
}

// ValidateCompletedCurrentExchange verifies one completed current-limit
// exchange against an independently selected identity and operation. It
// checks the request and response ADUs and the ordered FC100 response
// sequence. The returned receipt is normalized to UTC and all byte slices
// are detached. The caller owns ordering across exchanges and publication.
func ValidateCompletedCurrentExchange(expected CompletedCurrentIdentity, operation FC100Operation, exchange CompletedCurrentExchange) (CompletedCurrentExchange, error) {
	switch operation {
	case FC100OperationWCConfigureSettings, FC100OperationWCSetProvisional, FC100OperationWCGetProvisional:
	default:
		return CompletedCurrentExchange{}, errors.New("unsupported Gen3 completed current operation")
	}
	if expected.EndpointID == "" || expected.SourceID == "" || expected.SourceEpoch == "" || expected.DriverGeneration == 0 ||
		expected.Node == 0 || expected.Node > 247 || expected.OperationVersion != Gen3CurrentLimitOperationVersion24443 ||
		exchange.CompletedCurrentIdentity != expected || exchange.Operation != operation || exchange.CorrelationID == 0 ||
		exchange.TerminalOutcome != "success" || exchange.ReceiptWall.IsZero() || exchange.ReceiptMonotonic < 0 ||
		len(exchange.RequestPayload) == 0 || len(exchange.RequestADU) == 0 || len(exchange.ResponseFrames) == 0 || len(exchange.ResponseFrames) > 8 {
		return CompletedCurrentExchange{}, errors.New("Gen3 completed exchange identity or lifecycle is invalid")
	}
	if _, err := teslaGen3ExactFC100RequestBody(operation, exchange.RequestPayload); err != nil {
		return CompletedCurrentExchange{}, errors.New("Gen3 completed request operation correlation is invalid")
	}
	request, err := modbus.NewPrivateFunctionRequest(teslaHSCFunction100, exchange.RequestPayload)
	if err != nil {
		return CompletedCurrentExchange{}, err
	}
	requestADU, err := modbus.EncodeRTUPrivateFunctionADU(expected.Node, request)
	if err != nil || !bytes.Equal(requestADU, exchange.RequestADU) {
		return CompletedCurrentExchange{}, errors.New("Gen3 completed request ADU correlation is invalid")
	}
	payloads := make([][]byte, 0, len(exchange.ResponseFrames))
	for _, frame := range exchange.ResponseFrames {
		response, err := modbus.DecodeRTUPrivateFunctionResponseADU(expected.Node, request, frame.ADU)
		if err != nil || !bytes.Equal(response.Payload(), frame.Payload) {
			return CompletedCurrentExchange{}, errors.New("Gen3 completed response ADU correlation is invalid")
		}
		payloads = append(payloads, frame.Payload)
	}
	results, err := DecodeTeslaFC100OperationSequence(expected.OperationVersion, operation, exchange.RequestPayload, payloads)
	if err != nil || len(results) == 0 || results[len(results)-1].Kind != FC100OperationTerminal {
		return CompletedCurrentExchange{}, errors.New("Gen3 completed operation outcome correlation is invalid")
	}
	verified := exchange
	verified.ReceiptWall = exchange.ReceiptWall.UTC()
	verified.RequestPayload = bytes.Clone(exchange.RequestPayload)
	verified.RequestADU = bytes.Clone(exchange.RequestADU)
	verified.ResponseFrames = make([]CompletedCurrentFrame, len(exchange.ResponseFrames))
	for i, frame := range exchange.ResponseFrames {
		verified.ResponseFrames[i] = CompletedCurrentFrame{Payload: bytes.Clone(frame.Payload), ADU: bytes.Clone(frame.ADU)}
	}
	return verified, nil
}
