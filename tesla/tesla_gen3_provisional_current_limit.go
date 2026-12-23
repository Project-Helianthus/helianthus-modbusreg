package tesla

import (
	"context"
	"fmt"
	"time"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
	modbusreg "github.com/Project-Helianthus/helianthus-modbusreg"
)

// TEDAPIOperationWCProvisionalReadback selects the empty t27 read.
const TEDAPIOperationWCProvisionalReadback = "tesla.wc_get_provisional.v1"

// ProvisionalCurrentLimitReadback retains wire presence separately from numeric values.
type ProvisionalCurrentLimitReadback struct {
	LimitCurrentMaxAmps                                                uint32
	LimitTimeoutSeconds                                                uint32
	InhibitCharging                                                    bool
	ConfiguredCurrentAmps                                              uint32
	HasLimitCurrent, HasLimitTimeout, HasInhibit, HasConfiguredCurrent bool
}

// EffectiveInhibit interprets presence without changing the native readback.
// TEDAPI Specification §§6.4.10–6.4.11 and §7.1.3 leave omission during
// a request-set pause unspecified.
func (readback ProvisionalCurrentLimitReadback) EffectiveInhibit(documented, pause bool) (inhibit, known bool) {
	if readback.HasInhibit {
		return readback.InhibitCharging, true
	}
	return false, documented && !pause && readback.HasLimitCurrent
}

// UsesDocumentedProvisionalReadback reports whether the configured firmware
// uses the current-limit layout of 26.34.0 or 26.42.0.
func (acquisition *Gen3ReadAcquisition) UsesDocumentedProvisionalReadback() bool {
	return acquisition.config.Gen3.documentedCurrentLimitLayout()
}

// ProvisionalReadback returns the typed data of an accepted t28, by value.
func (record Gen3ReadRecord) ProvisionalReadback() (ProvisionalCurrentLimitReadback, bool) {
	if record.Operation != FC100OperationWCGetProvisional || record.State != Gen3ReadEvidenceAck {
		return ProvisionalCurrentLimitReadback{}, false
	}
	return record.provisionalReadback, true
}

func (config Gen3ReadAcquisitionConfig) provisionalReadbackAdmitted() bool {
	return config.Profile.OperationAdmissionFor(TEDAPIOperationWCProvisionalReadback).OutboundAllowed
}

func validTeslaReadWindow(window Gen3ReadWindow) bool {
	return window.Freshness > 0 && window.Retention >= window.Freshness && window.Retention <= maxTeslaGen3ReadRetention
}

// ProvisionalCurrentLimitRequest is one t25: a limit of at least 6 A, a pause
// (0 A) or the release of a limit. LimitTimeoutSeconds is the lifetime of a
// limit or of a pause, 0 to 86399 seconds, and is sent as given. A pause sends
// 6 A with inhibit true whatever InhibitCharging states.
//
// Release asks for the release of the layouts of 26.34.0 and 26.42.0 and takes
// no other member. With the layout of 26.34.0 it sends current 0, a timeout of 0
// and inhibit false. With the layout of 26.42.0 it sends the
// maxOutputCurrentAmps of the installation settings reply that the setter reads
// before the t25, 900 seconds and inhibit false. The layout of 24.44.3 has no
// such request: its release is a limit of the configured current.
type ProvisionalCurrentLimitRequest struct {
	LimitCurrentMaxAmps uint32
	LimitTimeoutSeconds uint32
	InhibitCharging     bool
	Release             bool
}

// teslaReleaseTimeoutSeconds is the lifetime of the release that carries the
// configured current.
const teslaReleaseTimeoutSeconds uint32 = 900

// CurrentLimitComparison compares reported state with encoded intent.
type CurrentLimitComparison string

// Comparison outcomes keep missing scalars distinct from disagreement.
const (
	CurrentLimitUnknown  CurrentLimitComparison = "unknown"
	CurrentLimitMatch    CurrentLimitComparison = "match"
	CurrentLimitMismatch CurrentLimitComparison = "mismatch"
)

// ProvisionalCurrentLimitResult separates caller intent, encoded values,
// and the immutable phase receipts. Prerequisite is the installation query of a
// release with the layout of 26.42.0; no other request reads before its t25.
// NoConfiguredCurrent reports that this query was sent and gave no current that
// a release can carry.
type ProvisionalCurrentLimitResult struct {
	Requested                                                      ProvisionalCurrentLimitRequest
	Encoded                                                        ProvisionalCurrentLimitRequest
	HasEncoded                                                     bool
	Deadline                                                       time.Time
	Outcome                                                        Gen3ReadEvidenceState
	Comparison                                                     CurrentLimitComparison
	NoSend, PossiblyTransmitted, EffectIndeterminate, Acknowledged bool
	NoConfiguredCurrent                                            bool
	Reason                                                         string
	Prerequisite, Set, Readback                                    Gen3ReadRecord
	Validated                                                      Gen3ProvisionalCurrentLimit
	HasValidated                                                   bool
}

// EncodeTeslaProvisionalCurrentLimitBody encodes the t25 request body of a
// current of at least 6 A with a timeout of 0 to 86399 seconds. It does not
// admit a write and encodes no release.
func EncodeTeslaProvisionalCurrentLimitBody(input ProvisionalCurrentLimitRequest) ([]byte, error) {
	switch {
	case input.Release:
		return nil, fmt.Errorf("%w: a release has no body of its own", modbusreg.ErrQualifiedFunctionNoSend)
	case input.LimitCurrentMaxAmps < teslaGen3MinCurrentAmps:
		return nil, fmt.Errorf("%w: limit current %d A is below %d A", modbusreg.ErrQualifiedFunctionNoSend, input.LimitCurrentMaxAmps, teslaGen3MinCurrentAmps)
	case input.LimitTimeoutSeconds > teslaGen3MaxTimeoutS:
		return nil, fmt.Errorf("%w: limit timeout %d s is above %d, the bound of the t25 limitTimeoutS field", modbusreg.ErrQualifiedFunctionNoSend, input.LimitTimeoutSeconds, teslaGen3MaxTimeoutS)
	}
	return encodeTeslaProvisionalBody(input), nil
}

func encodeTeslaProvisionalBody(input ProvisionalCurrentLimitRequest) []byte {
	body := appendTeslaFC100Varint([]byte{8}, uint64(input.LimitCurrentMaxAmps))
	body = appendTeslaFC100Varint(append(body, 16), uint64(input.LimitTimeoutSeconds))
	var inhibit byte
	if input.InhibitCharging {
		inhibit = 1
	}
	body = append(body, 24, inhibit)
	return append([]byte{10, byte(len(body))}, body...)
}

func (result ProvisionalCurrentLimitResult) reject(reason error) (ProvisionalCurrentLimitResult, error) {
	result.Outcome, result.NoSend, result.Reason = Gen3ReadEvidenceRejected, true, reason.Error()
	return result, reason
}

// SetProvisionalCurrentLimit sends one t25 and reads it back in the same
// generation. It is admitted from firmware 24.44.3 on and reads no bound before
// the t25: the station decides about the current and the lifetime, and its
// status reply is the result of the set. A taken line is waited for until
// parent ends; the acquisition deadline starts when the line is taken.
func (acquisition *Gen3ReadAcquisition) SetProvisionalCurrentLimit(parent context.Context, input ProvisionalCurrentLimitRequest) (ProvisionalCurrentLimitResult, error) {
	result := ProvisionalCurrentLimitResult{Requested: input, Comparison: CurrentLimitUnknown}
	if parent == nil {
		return result.reject(modbusreg.ErrQualifiedFunctionNoSend)
	}
	waited, err := acquisition.reserveCommand(parent)
	if err != nil {
		return result.reject(err)
	}
	defer acquisition.release()
	if acquisition.State() != Gen3ReadLifecycleReady {
		return result.reject(ErrTeslaGen3ReadAcquisitionUnavailable)
	}
	layout, refusal := acquisition.config.Gen3.currentLimitLayout()
	if refusal != "" {
		return result.reject(fmt.Errorf("%w: %s", modbusreg.ErrQualifiedFunctionNoSend, refusal))
	}
	if _, ok := acquisition.windows[FC100OperationWCGetProvisional]; !ok {
		return result.reject(fmt.Errorf("%w: t27/t28 capability or window missing", modbusreg.ErrQualifiedFunctionNoSend))
	}
	if end := teslaLineBoundsOf(parent).limitEnd; waited && !end.IsZero() {
		left := time.Until(end)
		if left <= 0 {
			return result.reject(fmt.Errorf("%w: the end of the limit passed while the line was in use", modbusreg.ErrQualifiedFunctionNoSend))
		}
		input.LimitTimeoutSeconds = min(input.LimitTimeoutSeconds, uint32((left+time.Second-1)/time.Second))
	}
	encoded, body, err := provisionalRequestBody(layout, input)
	if err != nil {
		return result.reject(err)
	}
	ctx, cancel := context.WithTimeout(parent, acquisition.config.AcquisitionDeadline)
	defer cancel()
	result.Deadline, _ = ctx.Deadline()
	if ctx.Err() != nil {
		return result.reject(ctx.Err())
	}
	// Only this release has no current before the settings reply, so no body yet.
	if body == nil {
		return acquisition.releaseAtInstallationCurrent(ctx, result)
	}
	return acquisition.exchangeProvisionalSet(ctx, encoded, body, result)
}

func (acquisition *Gen3ReadAcquisition) exchangeProvisionalSet(ctx context.Context, input ProvisionalCurrentLimitRequest, body []byte, result ProvisionalCurrentLimitResult) (ProvisionalCurrentLimitResult, error) {
	request, err := BuildTeslaFC100OperationRequest(HSCFC100OperationCompatibilityV1, FC100OperationWCSetProvisional, body)
	if err != nil {
		return result.reject(err)
	}
	result.Encoded, result.HasEncoded = input, true
	result.Set = acquisition.mutationExchange(ctx, FC100OperationWCSetProvisional, request, modbus.DefaultPrivateFunctionResponsePolicy())
	result.Outcome, result.Reason = result.Set.State, result.Set.Cause
	result.PossiblyTransmitted = result.Set.RequestID != 0
	if result.Set.State == Gen3ReadEvidenceNoSend {
		result.Outcome, result.NoSend = Gen3ReadEvidenceRejected, true
		return result, nil
	}
	result.EffectIndeterminate = result.Set.State != Gen3ReadEvidenceRejected
	if result.Set.State != Gen3ReadEvidenceAck {
		return result, nil
	}
	result.Acknowledged = true
	result.Readback = acquisition.mutationReadback(ctx)
	result.Reason = result.Readback.Cause
	if result.Readback.State == Gen3ReadEvidenceTimeout || (result.Readback.State != Gen3ReadEvidenceAck && ctx.Err() == context.DeadlineExceeded) {
		result.Outcome = Gen3ReadEvidenceTimeout
		return result, nil
	}
	readback, ok := result.Readback.ProvisionalReadback()
	if !ok || !sameTeslaReceiptGeneration(result.Set, result.Readback) {
		result.Outcome = Gen3ReadEvidenceIndeterminate
		return result, nil
	}
	layout, _ := acquisition.config.Gen3.currentLimitLayout()
	result.Comparison = compareTeslaProvisional(input, readback, acquisition.UsesDocumentedProvisionalReadback(), layout == teslaRemovalLayout)
	result.EffectIndeterminate = result.Comparison == CurrentLimitUnknown
	if result.Comparison == CurrentLimitMatch && result.Set.TerminalTag == 26 {
		result.Validated, err = NewGen3ProvisionalCurrentLimit(Gen3ProvisionalCurrentLimitSpec{
			OperationVersion:    HSCFC100OperationCompatibilityV1,
			LimitCurrentMaxAmps: input.LimitCurrentMaxAmps, LimitTimeoutSeconds: input.LimitTimeoutSeconds, InhibitCharging: input.InhibitCharging,
			SetRequestPayload: request.Payload(), AckPayload: result.Set.terminalPayload(),
			ReadbackRequestPayload: privateFunctionPayload(result.Readback.requestADU), ReadbackTerminalPayload: result.Readback.terminalPayload(),
		})
		result.HasValidated = err == nil
	}
	return result, nil
}

func compareTeslaProvisional(input ProvisionalCurrentLimitRequest, observed ProvisionalCurrentLimitReadback, documented, countdown bool) CurrentLimitComparison {
	// The removal form, the only t25 with current 0: the matching t28 carries
	// the default limit alone, with no timeout and no inhibit.
	if input.LimitCurrentMaxAmps == 0 {
		switch {
		case !observed.HasLimitCurrent:
			return CurrentLimitUnknown
		case observed.HasLimitTimeout || observed.InhibitCharging:
			return CurrentLimitMismatch
		}
		return CurrentLimitMatch
	}
	inhibit, known := observed.EffectiveInhibit(documented, input.InhibitCharging)
	if !observed.HasLimitCurrent || !observed.HasLimitTimeout || !known {
		return CurrentLimitUnknown
	}
	timeoutDiffers := observed.LimitTimeoutSeconds != input.LimitTimeoutSeconds
	// TEDAPI Specification §7.1.1: on 26.34.0 t28 reports remaining time.
	if countdown {
		timeoutDiffers = observed.LimitTimeoutSeconds > input.LimitTimeoutSeconds
	}
	if observed.LimitCurrentMaxAmps != input.LimitCurrentMaxAmps || timeoutDiffers || inhibit != input.InhibitCharging {
		return CurrentLimitMismatch
	}
	return CurrentLimitMatch
}

func sameTeslaReceiptGeneration(a, b Gen3ReadRecord) bool {
	return a.Generation != 0 && a.Generation == b.Generation && a.EndpointInstance == b.EndpointInstance && a.LifecycleEpoch == b.LifecycleEpoch
}

func privateFunctionPayload(adu []byte) []byte {
	if len(adu) < 4 {
		return nil
	}
	return cloneTeslaGen3Bytes(adu[2 : len(adu)-2])
}

func (record Gen3ReadRecord) terminalPayload() []byte {
	if len(record.responseADUs) == 0 {
		return nil
	}
	return privateFunctionPayload(record.responseADUs[len(record.responseADUs)-1])
}

func (acquisition *Gen3ReadAcquisition) mutationReadback(ctx context.Context) Gen3ReadRecord {
	request, policy, err := acquisition.config.Profile.EncodeQualifiedFunction(TEDAPIOperationWCProvisionalReadback)
	if err != nil {
		return Gen3ReadRecord{Operation: FC100OperationWCGetProvisional, State: Gen3ReadEvidenceNoSend, Cause: err.Error()}
	}
	return acquisition.mutationExchange(ctx, FC100OperationWCGetProvisional, request, policy)
}

func (acquisition *Gen3ReadAcquisition) mutationExchange(ctx context.Context, operation FC100Operation, request modbus.PrivateFunctionRequest, policy modbus.PrivateFunctionResponsePolicy) Gen3ReadRecord {
	return acquisition.mutationExchangeWithCommand(ctx, operation, request, policy, nil)
}

func (acquisition *Gen3ReadAcquisition) mutationExchangeWithCommand(ctx context.Context, operation FC100Operation, request modbus.PrivateFunctionRequest, policy modbus.PrivateFunctionResponsePolicy, command *teslaNativeCommand) Gen3ReadRecord {
	var name string
	if command != nil {
		name = command.name
	}
	acquisition.mu.Lock()
	endpoint, state := acquisition.endpoint, acquisition.state
	acquisition.mu.Unlock()
	if ctx.Err() != nil {
		return Gen3ReadRecord{Operation: operation, NativeCommand: name, State: Gen3ReadEvidenceNoSend, Cause: ctx.Err().Error()}
	}
	if endpoint == nil || state != Gen3ReadLifecycleReady {
		return Gen3ReadRecord{Operation: operation, NativeCommand: name, State: Gen3ReadEvidenceNoSend, Cause: ErrTeslaGen3ReadAcquisitionUnavailable.Error()}
	}
	record, followUp := acquisition.exchangeWithCommand(ctx, endpoint, operation, request, policy, 1, command)
	record.MaxAttempts = 1
	if err := ctx.Err(); record.State == Gen3ReadEvidenceAck && err != nil {
		record.State, record.Cause = Gen3ReadEvidenceIndeterminate, err.Error()
		if err == context.DeadlineExceeded {
			record.State = Gen3ReadEvidenceTimeout
		}
		followUp = teslaGen3ReadFollowUpRetire
	}
	record = acquisition.publish(record, endpoint)
	if followUp != teslaGen3ReadFollowUpNone {
		acquisition.retireOwned(endpoint)
	}
	return record
}
