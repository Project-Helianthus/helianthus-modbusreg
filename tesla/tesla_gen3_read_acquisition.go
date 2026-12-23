package tesla

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
	modbusreg "github.com/Project-Helianthus/helianthus-modbusreg"
)

// This file implements the driver-owned read-path acquisition lifecycle for
// the Tesla Wall Connector Gen3 HSC profile. It follows the public contracts
// in helianthus-docs-modbus: protocols/tesla/gen3-hsc-rtu.md (serial format,
// activation, single-flight qualification), protocols/tesla/tedapi.md (the
// retained FC100 observation pairs and the request state machine),
// protocols/tesla/gen3-current-limit-operation-v1.md (outcome classes, read
// retry allowlist, recovery pins a successor generation in the same epoch),
// and protocols/modbus/private-function-codes.md (the
// production endpoint owns framing, correlation, fencing, and recovery).
//
// Only the five retained observation operations are admitted. Current-limit
// mutation and readback pairs are not acquisition operations here. The legacy
// (pre-Gen3) Wall Connector RS-485 profile is a separate, non-Modbus flow and
// is never reached from this lifecycle. A record is native evidence only: it
// is not a support, hardware, or live-qualification claim.

const (
	// Gen3ReadSourceRTUPrivateFunction identifies records acquired through
	// the helianthus-modbus RTU production private-function exchange.
	Gen3ReadSourceRTUPrivateFunction = "rtu_production_private_function"

	teslaGen3HSCBaud                 = 115200
	maxTeslaGen3ReadAttempts         = 3
	maxTeslaGen3ReadResponses        = 8
	maxTeslaGen3ReadResponseTimeout  = 30 * time.Second
	maxTeslaGen3ReadDeadline         = 5 * time.Minute
	maxTeslaGen3ReadActivationWindow = 60 * time.Second
	maxTeslaGen3ReadRetention        = 24 * time.Hour
)

var (
	// ErrTeslaGen3ReadAcquisitionBusy reports that a periodic read, Start or
	// Restart found the line taken by another call. The caller is not queued.
	ErrTeslaGen3ReadAcquisitionBusy = errors.New("tesla Gen3 read acquisition is busy")
	// ErrTeslaGen3ReadAcquisitionUnavailable reports that the lifecycle has no
	// activated, unfenced endpoint. Restart is required.
	ErrTeslaGen3ReadAcquisitionUnavailable = errors.New("tesla Gen3 read acquisition is unavailable")
	// ErrTeslaGen3ReadAcquisitionClosed reports a closed lifecycle.
	ErrTeslaGen3ReadAcquisitionClosed = errors.New("tesla Gen3 read acquisition is closed")
	// ErrTeslaGen3HSCActivationFailed reports a failed, timed-out, refused, or
	// unexpected activation. The read path stays unready.
	ErrTeslaGen3HSCActivationFailed = errors.New("tesla Gen3 HSC activation failed")
)

// Gen3ReadEvidenceState keeps acknowledgement, rejection, timeout, and
// indeterminate outcomes distinct. Only Gen3ReadEvidenceAck carries a
// terminal value.
type Gen3ReadEvidenceState string

const (
	// Gen3ReadEvidenceAck is a correlated terminal in the active
	// generation that the selected operation decoder accepted.
	Gen3ReadEvidenceAck Gen3ReadEvidenceState = "ack"
	// Gen3ReadEvidenceRejected is a correlated Modbus exception or a
	// TEDAPI application-error terminal. It carries no value.
	Gen3ReadEvidenceRejected Gen3ReadEvidenceState = "rejected"
	// Gen3ReadEvidenceTimeout is an exchange or acquisition deadline
	// expiry after possible transmission. It never claims a value.
	Gen3ReadEvidenceTimeout Gen3ReadEvidenceState = "timeout"
	// Gen3ReadEvidenceIndeterminate is any other failure after possible
	// transmission, or a correlated response the operation decoder rejected.
	Gen3ReadEvidenceIndeterminate Gen3ReadEvidenceState = "indeterminate"
	// Gen3ReadEvidenceNoSend is a proven pre-send rejection.
	Gen3ReadEvidenceNoSend Gen3ReadEvidenceState = "no_send"
)

// Gen3ReadLifecycleState is the externally visible lifecycle state.
type Gen3ReadLifecycleState string

const (
	// Gen3ReadLifecycleStopped is the initial state before Start; no
	// endpoint is open and only Start leaves it.
	Gen3ReadLifecycleStopped Gen3ReadLifecycleState = "stopped"
	// Gen3ReadLifecycleActivating means an endpoint is open and the activation
	// exchange is in progress. The only admitted exchange is the readiness probe.
	Gen3ReadLifecycleActivating Gen3ReadLifecycleState = "activating"
	// Gen3ReadLifecycleReady means activation completed in the current
	// lifecycle epoch. Planned reads are admitted.
	Gen3ReadLifecycleReady Gen3ReadLifecycleState = "ready"
	// Gen3ReadLifecycleRecovering means the transport fenced the generation
	// and bounded recovery is in progress. Recovery does not repeat activation.
	Gen3ReadLifecycleRecovering Gen3ReadLifecycleState = "recovering"
	// Gen3ReadLifecycleUnavailable means the lifecycle has no activated,
	// unfenced endpoint; acquisitions fail until Restart succeeds.
	Gen3ReadLifecycleUnavailable Gen3ReadLifecycleState = "unavailable"
	// Gen3ReadLifecycleClosed is terminal: Close was called, or the
	// lifecycle is nil.
	Gen3ReadLifecycleClosed Gen3ReadLifecycleState = "closed"
)

// Gen3ReadEndpoint is the subset of the helianthus-modbus RTU production
// endpoint the lifecycle owns. *modbus.RTUProductionEndpoint satisfies it.
type Gen3ReadEndpoint interface {
	ExchangePrivateFunction(context.Context, byte, modbus.PrivateFunctionRequest, modbus.PrivateFunctionResponsePolicy, modbus.RTUPrivateFunctionResponseClassifier) ([]modbus.RTUPrivateFunctionResponseADU, modbus.RTUPrivateFunctionEvidence, error)
	Recover(context.Context) error
	Close() error
}

// Gen3ReadEndpointOpener opens one production endpoint from the
// configuration the lifecycle constructs.
type Gen3ReadEndpointOpener func(modbus.RTUProductionConfig) (Gen3ReadEndpoint, error)

// OpenTeslaGen3ReadProductionEndpoint is the default opener: the
// helianthus-modbus production endpoint owns the serial stream.
func OpenTeslaGen3ReadProductionEndpoint(config modbus.RTUProductionConfig) (Gen3ReadEndpoint, error) {
	endpoint, err := modbus.OpenRTUProductionEndpoint(config)
	if err != nil {
		return nil, err
	}
	return endpoint, nil
}

// Gen3ReadWindow bounds how long an acknowledged record is fresh and
// how long it is retained as last-known-good evidence.
type Gen3ReadWindow struct {
	Freshness time.Duration
	Retention time.Duration
}

// Gen3ReadAcquisitionConfig is an explicit local configuration. No field
// is discovered or inferred.
type Gen3ReadAcquisitionConfig struct {
	// PersistentIdentityCapacity is the caller-supplied bound on admitted
	// persistent identities for this acquisition, including expired receipts.
	PersistentIdentityCapacity int
	// Endpoint is the public endpoint label carried in evidence.
	Endpoint string
	// LocalPath is passed only to the endpoint opener; it never appears in a
	// record.
	LocalPath       string
	Timing          modbus.RTUTiming
	ResponseTimeout time.Duration
	Profile         HSCProfile
	Gen3            Gen3HSCProfile
	// Operations is the ordered polling set, a subset of the five retained
	// observation operations.
	Operations []FC100Operation
	Windows    map[FC100Operation]Gen3ReadWindow
	// MaxAttempts bounds exchanges per acquisition, 1 through 3.
	MaxAttempts int
	// AcquisitionDeadline bounds one acquisition including retries and
	// recovery.
	AcquisitionDeadline time.Duration
	ActivationTimeout   time.Duration
	PollInterval        time.Duration
	// Activation drives the exchange on the owned endpoint. Nil is NO_SEND.
	Activation HSCActivationDriver
	// ReadinessProbe, when set, admits one planned read of the first configured
	// operation after the driver reports silence for the whole activation
	// timeout. It is off unless set.
	ReadinessProbe bool
	Open           Gen3ReadEndpointOpener
	Now            func() time.Time
}

// Gen3ReadRecord is one acquisition outcome with native identity,
// profile/version, source, timestamps, and evidence state. Byte accessors
// return independent copies.
type Gen3ReadRecord struct {
	Endpoint               string
	Node                   byte
	Operation              FC100Operation
	NativeCommand          string // Set for explicit commands outside the read and EVSE catalog.
	Family                 uint64
	RequestTag             uint64
	TerminalTag            uint64
	Profile                string
	ProfileVersion         string
	OperationVersion       string
	Gen3Version            string
	Gen3VersionDisposition Gen3HSCVersionDisposition
	ReadApplicabilityGrade ReadApplicabilityGrade
	Source                 string
	LifecycleEpoch         uint64
	EndpointInstance       uint64
	Generation             uint64
	RequestID              uint64
	Attempt                int
	MaxAttempts            int
	ObservedAt             time.Time
	ReceiptWall            time.Time
	SentAt                 time.Duration
	ReceivedAt             time.Duration
	ClockEpoch             string
	State                  Gen3ReadEvidenceState
	TransportOutcome       string
	IntegrityValid         bool
	HasExceptionStatus     bool
	ExceptionStatus        byte
	HasApplicationStatus   bool
	ApplicationStatus      uint64
	Cause                  string
	requestADU             []byte
	responseADUs           [][]byte
	results                []FC100OperationResult
	vitals                 *WCVitals
	lifetime               *WCLifetimeStats
	provisionalReadback    ProvisionalCurrentLimitReadback
	persistentCurrent      int32
	hasPersistentCurrent   bool
}

// RequestADU returns the exact request frame, when one was constructed.
func (record Gen3ReadRecord) RequestADU() []byte { return cloneTeslaGen3Bytes(record.requestADU) }

// ResponseADUs returns every received frame in arrival order.
func (record Gen3ReadRecord) ResponseADUs() [][]byte {
	if record.responseADUs == nil {
		return nil
	}
	frames := make([][]byte, len(record.responseADUs))
	for index, frame := range record.responseADUs {
		frames[index] = cloneTeslaGen3Bytes(frame)
	}
	return frames
}

// Results returns the decoded FC100 sequence. It is nil unless a correlated
// sequence reached the operation decoder and was accepted.
func (record Gen3ReadRecord) Results() []FC100OperationResult {
	if record.results == nil {
		return nil
	}
	results := make([]FC100OperationResult, len(record.results))
	for index, result := range record.results {
		results[index] = result
		results[index].Body = cloneTeslaGen3Bytes(result.Body)
	}
	return results
}

// TerminalBody returns the complete bounded native terminal body for an ACK
// record and nil for every other state.
func (record Gen3ReadRecord) TerminalBody() []byte {
	if record.State != Gen3ReadEvidenceAck {
		return nil
	}
	for _, result := range record.results {
		if result.Kind == FC100OperationTerminal {
			return cloneTeslaGen3Bytes(result.Body)
		}
	}
	return nil
}

// Vitals returns a value copy of typed station vitals from an accepted read.
// A non-ACK record never exposes a typed value.
func (record Gen3ReadRecord) Vitals() (WCVitals, bool) {
	if record.State != Gen3ReadEvidenceAck || record.results == nil || record.vitals == nil {
		return WCVitals{}, false
	}
	return *record.vitals, true
}

// LifetimeStats returns a value copy from a firmware-qualified accepted read.
func (record Gen3ReadRecord) LifetimeStats() (WCLifetimeStats, bool) {
	if record.State != Gen3ReadEvidenceAck || record.results == nil || record.lifetime == nil {
		return WCLifetimeStats{}, false
	}
	return *record.lifetime, true
}

func (record *Gen3ReadRecord) decodeTypedStationRead() error {
	body := record.TerminalBody()
	switch record.Operation {
	case FC100OperationWCGetVitals:
		vitals, present, err := decodeWCVitals(body, record.Gen3Version)
		if present {
			record.vitals = &vitals
		}
		return err
	case FC100OperationWCGetLifetimeStats:
		lifetime, present, err := decodeWCLifetime(body, record.Gen3Version)
		if present {
			record.lifetime = &lifetime
		}
		return err
	default:
		return nil
	}
}

func (record Gen3ReadRecord) clone() Gen3ReadRecord {
	record.requestADU = record.RequestADU()
	record.responseADUs = record.ResponseADUs()
	record.results = record.Results()
	return record
}

// Gen3ReadRetained is the retained view of one operation: the last ACK
// (last-known-good) and the last attempt. Fresh is age-based. Current also
// requires ready state and the record's epoch, endpoint instance, and
// generation to be the live ones.
type Gen3ReadRetained struct {
	LastGood       Gen3ReadRecord
	HasLastGood    bool
	LastAttempt    Gen3ReadRecord
	HasLastAttempt bool
	Fresh          bool
	Current        bool
}

type teslaGen3ReadRetention struct {
	lastGood       Gen3ReadRecord
	hasLastGood    bool
	lastAttempt    Gen3ReadRecord
	hasLastAttempt bool
}

type teslaGen3ReadPlan struct {
	function modbus.PrivateFunctionCode
	instance uint64
	payload  []byte
}

// Gen3ReadAcquisition owns one production endpoint, its activation
// state, single-flight scheduling, bounded retries, and retained records.
type Gen3ReadAcquisition struct {
	config     Gen3ReadAcquisitionConfig
	operations []FC100Operation
	windows    map[FC100Operation]Gen3ReadWindow

	mu     sync.Mutex
	state  Gen3ReadLifecycleState
	busy   bool
	closed bool
	// waiters are the commands that wait for the line, in order of arrival,
	// and cycle resumes a polling cycle that gave way to them.
	waiters []chan error
	cycle   chan error
	// restarting is true from a Restart call until it returns; withdrawn is
	// the reason the owner gave to Withdraw.
	restarting bool
	withdrawn  error
	endpoint   Gen3ReadEndpoint
	// instance identifies the owned endpoint; admission callbacks bound to a
	// retired instance deny every candidate.
	instance uint64
	// epoch is opened by activation. Recovery and Restart keep it while
	// readiness is current. Zero before the first successful activation.
	epoch uint64
	// epochGeneration pins the transport generation admitted for the current
	// endpoint instance; zero until the next admission. lastGeneration is the
	// generation that admission must succeed, on this same instance.
	epochGeneration uint64
	lastGeneration  uint64
	plan            *teslaGen3ReadPlan
	retained        map[FC100Operation]*teslaGen3ReadRetention
	// activationObserved is set by the driver or the readiness probe and
	// cleared on station reset or loss of routed mode.
	// activationReport and activationBasis describe that opening.
	activationObserved bool
	activationReport   HSCActivationReport
	activationBasis    HSCActivationBasis
	// activatingProbe admits exactly one planned read while activating.
	activatingProbe    bool
	persistentAttempts map[string]teslaPersistentAttempt
}

// NewGen3ReadAcquisition validates the explicit configuration and every
// profile, version, and operation gate. It performs no I/O.
func NewGen3ReadAcquisition(config Gen3ReadAcquisitionConfig) (*Gen3ReadAcquisition, error) {
	// Every version with a current limit reads it back.
	if _, refusal := config.Gen3.currentLimitLayout(); refusal == "" && config.Profile.config.WCProvisionalReadbackOperationVersion == "" {
		config.Profile.config.WCProvisionalReadbackOperationVersion = HSCFC100OperationCompatibilityV1
	}
	if err := validateTeslaGen3ReadAcquisitionConfig(config); err != nil {
		return nil, err
	}
	if config.Open == nil {
		config.Open = OpenTeslaGen3ReadProductionEndpoint
	}
	if config.Now == nil {
		config.Now = time.Now
	}
	windows := make(map[FC100Operation]Gen3ReadWindow, len(config.Operations))
	retained := make(map[FC100Operation]*teslaGen3ReadRetention, len(config.Operations))
	var operations []FC100Operation
	for _, operation := range config.Operations {
		if operation == FC100OperationWCGetProvisional && !config.provisionalReadbackAdmitted() {
			continue
		}
		operations = append(operations, operation)
		windows[operation] = config.Windows[operation]
		retained[operation] = &teslaGen3ReadRetention{}
	}
	if window := config.Windows[FC100OperationWCGetProvisional]; config.provisionalReadbackAdmitted() && validTeslaReadWindow(window) {
		windows[FC100OperationWCGetProvisional] = window
		retained[FC100OperationWCGetProvisional] = &teslaGen3ReadRetention{}
	}
	if window := config.Windows[FC100OperationWCConfigureSettings]; validTeslaReadWindow(window) {
		windows[FC100OperationWCConfigureSettings] = window
	}
	config.Operations = nil
	config.Windows = nil
	return &Gen3ReadAcquisition{
		config: config, operations: operations, windows: windows,
		state: Gen3ReadLifecycleStopped, retained: retained,
		persistentAttempts: make(map[string]teslaPersistentAttempt),
	}, nil
}

// Validate applies the acquisition and production endpoint configuration
// checks without opening the endpoint.
func (config Gen3ReadAcquisitionConfig) Validate() error {
	if _, err := NewGen3ReadAcquisition(config); err != nil {
		return err
	}
	return modbus.ValidateRTUProductionConfig(config.productionConfig(teslaGen3ReadAdmission{}))
}

func validateTeslaGen3ReadAcquisitionConfig(config Gen3ReadAcquisitionConfig) error {
	noSend := func(reason string) error {
		return fmt.Errorf("%w: tesla Gen3 read acquisition %s", modbusreg.ErrQualifiedFunctionNoSend, reason)
	}
	if !modbusreg.ValidIdentity(config.Endpoint) || config.LocalPath == "" {
		return noSend("endpoint is invalid")
	}
	if _, reason := config.Gen3.readApplicability(); reason != "" {
		return noSend(reason)
	}
	if config.Profile.Disposition() != HSCQualifiedReadOnly {
		return noSend("profile is not qualified")
	}
	if config.Activation == nil {
		return noSend("has no activation driver")
	}
	if config.ResponseTimeout <= 0 || config.ResponseTimeout > maxTeslaGen3ReadResponseTimeout ||
		config.AcquisitionDeadline < config.ResponseTimeout || config.AcquisitionDeadline > maxTeslaGen3ReadDeadline ||
		config.ActivationTimeout <= 0 || config.ActivationTimeout > maxTeslaGen3ReadActivationWindow ||
		config.PollInterval <= 0 || config.PollInterval > maxTeslaGen3ReadRetention {
		return noSend("time bound is invalid")
	}
	if config.MaxAttempts < 1 || config.MaxAttempts > maxTeslaGen3ReadAttempts {
		return noSend("attempt bound is invalid")
	}
	if len(config.Operations) == 0 {
		return noSend("has no operations")
	}
	seen := make(map[FC100Operation]bool, len(config.Operations))
	for _, operation := range config.Operations {
		qualified, ok := teslaGen3ReadQualifiedOperation(operation)
		if !ok || seen[operation] {
			return noSend("operation is not an admitted observation")
		}
		seen[operation] = true
		if operation == FC100OperationWCGetProvisional && !config.provisionalReadbackAdmitted() {
			if len(config.Operations) == 1 {
				return noSend("operation is not an admitted observation")
			}
			continue
		}
		if !config.Profile.OperationAdmissionFor(qualified).OutboundAllowed {
			return noSend("operation is not an admitted observation")
		}
		if !validTeslaReadWindow(config.Windows[operation]) {
			return noSend("freshness or retention window is invalid")
		}
	}
	return nil
}

// teslaGen3ReadQualifiedOperation maps a retained observation operation to
// its version-gated qualified request. Mutation pairs have no mapping here.
func teslaGen3ReadQualifiedOperation(operation FC100Operation) (string, bool) {
	switch operation {
	case FC100OperationCommonSystemInfo:
		return TEDAPIOperationCommonSystemInfoV1, true
	case FC100OperationWCGetVitals:
		return TEDAPIOperationWCVitalsV1, true
	case FC100OperationWCGetLifetimeStats:
		return TEDAPIOperationWCLifetimeV1, true
	case FC100OperationWCGetSystemInfo:
		return TEDAPIOperationWCSystemInfoV1, true
	case FC100OperationWCGetLoadSharingState:
		return TEDAPIOperationWCLoadSharingStateV1, true
	case FC100OperationWCGetProvisional:
		return TEDAPIOperationWCProvisionalReadback, true
	default:
		return "", false
	}
}

// State returns the current lifecycle state.
func (acquisition *Gen3ReadAcquisition) State() Gen3ReadLifecycleState {
	if acquisition == nil {
		return Gen3ReadLifecycleClosed
	}
	acquisition.mu.Lock()
	defer acquisition.mu.Unlock()
	return acquisition.state
}

// Start opens the production endpoint and completes activation. It is valid
// only from the stopped state; use Restart afterwards.
func (acquisition *Gen3ReadAcquisition) Start(ctx context.Context) error {
	if ctx == nil {
		return modbusreg.ErrQualifiedFunctionNoSend
	}
	if err := acquisition.reserve(); err != nil {
		return err
	}
	defer acquisition.release()
	acquisition.mu.Lock()
	state := acquisition.state
	acquisition.mu.Unlock()
	if state != Gen3ReadLifecycleStopped {
		return fmt.Errorf("tesla Gen3 read acquisition already started")
	}
	return acquisition.startLocked(ctx)
}

// Restart closes the owned endpoint and opens a successor. Current station
// readiness lets the successor enter ready in the same epoch. Otherwise
// Restart enters activating. Retained records stay historical.
//
// A taken line refuses Restart with ErrTeslaGen3ReadAcquisitionBusy unless a
// command waits for it. Restart then ends every wait with
// ErrTeslaLineWaitRestarted, waits for the running exchange under
// ctx and restarts. A command that finds the line taken during a Restart ends
// with the same error.
func (acquisition *Gen3ReadAcquisition) Restart(ctx context.Context) error {
	if ctx == nil {
		return modbusreg.ErrQualifiedFunctionNoSend
	}
	if err := acquisition.reserveRestart(ctx); err != nil {
		return err
	}
	defer acquisition.releaseRestart()
	return acquisition.startLocked(ctx)
}

// startLocked runs with the single-flight slot held.
func (acquisition *Gen3ReadAcquisition) startLocked(ctx context.Context) error {
	acquisition.retireEndpoint()
	endpoint, err := acquisition.config.Open(acquisition.productionConfig())
	if err != nil || endpoint == nil {
		acquisition.setState(Gen3ReadLifecycleUnavailable)
		if err == nil {
			err = errors.New("tesla Gen3 read endpoint opener returned no endpoint")
		}
		return fmt.Errorf("%w: %w", ErrTeslaGen3ReadAcquisitionUnavailable, err)
	}
	acquisition.mu.Lock()
	if acquisition.closed {
		acquisition.mu.Unlock()
		_ = endpoint.Close()
		return ErrTeslaGen3ReadAcquisitionClosed
	}
	acquisition.endpoint = endpoint
	acquisition.lastGeneration = 0
	acquisition.epochGeneration = 0
	if acquisition.activationObserved {
		acquisition.state = Gen3ReadLifecycleReady
		acquisition.mu.Unlock()
		return nil
	}
	acquisition.mu.Unlock()
	return acquisition.activateOwned(ctx)
}

func (acquisition *Gen3ReadAcquisition) activateOwned(ctx context.Context) error {
	if err := acquisition.activate(ctx); err != nil {
		acquisition.retireEndpoint()
		acquisition.setState(Gen3ReadLifecycleUnavailable)
		return err
	}
	return nil
}

// productionConfig builds the production endpoint configuration with the
// documented Gen3 HSC serial format (115200 8N1). The FC03/FC04 read path is
// denied; the private-function path admits only the planned candidate.
func (acquisition *Gen3ReadAcquisition) productionConfig() modbus.RTUProductionConfig {
	acquisition.mu.Lock()
	acquisition.instance++
	admission := teslaGen3ReadAdmission{acquisition: acquisition, instance: acquisition.instance}
	acquisition.mu.Unlock()
	return acquisition.config.productionConfig(admission)
}

func (config Gen3ReadAcquisitionConfig) productionConfig(admission teslaGen3ReadAdmission) modbus.RTUProductionConfig {
	return modbus.RTUProductionConfig{
		Endpoint: config.Endpoint,
		Serial: modbus.RTUSerialConfig{
			Path: config.LocalPath, Baud: teslaGen3HSCBaud, DataBits: 8,
			Parity: modbus.RTUParityNone, StopBits: 1,
		},
		Timing:          config.Timing,
		ResponseTimeout: config.ResponseTimeout,
		Enabled:         true,
		Admission:       teslaGen3ReadDenyRegisterReads{},
		PrivateFunction: modbus.RTUPrivateFunctionConfig{Admission: admission, MaxResponses: maxTeslaGen3ReadResponses},
	}
}

// retireEndpoint closes and forgets the owned endpoint, retiring its
// admission instance. Records from it remain historical.
func (acquisition *Gen3ReadAcquisition) retireEndpoint() {
	acquisition.mu.Lock()
	endpoint := acquisition.endpoint
	acquisition.endpoint = nil
	acquisition.instance++
	acquisition.plan = nil
	acquisition.activatingProbe = false
	acquisition.mu.Unlock()
	if endpoint != nil {
		_ = endpoint.Close()
	}
}

// retireOwned retires endpoint if the lifecycle still owns it and leaves the
// lifecycle unavailable until Restart.
func (acquisition *Gen3ReadAcquisition) retireOwned(endpoint Gen3ReadEndpoint) {
	acquisition.mu.Lock()
	owned := acquisition.endpoint == endpoint
	acquisition.mu.Unlock()
	if owned {
		acquisition.retireEndpoint()
	}
	acquisition.setState(Gen3ReadLifecycleUnavailable)
}

func (acquisition *Gen3ReadAcquisition) setState(state Gen3ReadLifecycleState) {
	acquisition.mu.Lock()
	if !acquisition.closed {
		acquisition.state = state
	}
	acquisition.mu.Unlock()
}

// Close closes the owned endpoint. An in-flight exchange observes endpoint
// loss and completes as an indeterminate record; nothing is resent. Every call
// that waits for the line ends with ErrTeslaGen3ReadAcquisitionClosed.
func (acquisition *Gen3ReadAcquisition) Close() error {
	if acquisition == nil {
		return ErrTeslaGen3ReadAcquisitionClosed
	}
	acquisition.mu.Lock()
	if acquisition.closed {
		acquisition.mu.Unlock()
		return nil
	}
	acquisition.closed = true
	acquisition.state = Gen3ReadLifecycleClosed
	endpoint := acquisition.endpoint
	acquisition.endpoint = nil
	acquisition.instance++
	acquisition.plan = nil
	acquisition.activatingProbe = false
	acquisition.endWaitsLocked(ErrTeslaGen3ReadAcquisitionClosed)
	if acquisition.cycle != nil {
		acquisition.cycle <- ErrTeslaGen3ReadAcquisitionClosed
		acquisition.cycle = nil
	}
	acquisition.mu.Unlock()
	if endpoint != nil {
		return endpoint.Close()
	}
	return nil
}

// Acquire performs one bounded acquisition of a configured observation
// operation. It is an on-demand read and waits for a taken line like a command,
// for as long as ctx allows. Exchange outcomes are returned as records; errors report lifecycle or
// admission refusals before any exchange.
func (acquisition *Gen3ReadAcquisition) Acquire(ctx context.Context, operation FC100Operation) (Gen3ReadRecord, error) {
	if ctx == nil {
		return Gen3ReadRecord{}, modbusreg.ErrQualifiedFunctionNoSend
	}
	if _, err := acquisition.reserveCommand(ctx); err != nil {
		return Gen3ReadRecord{}, err
	}
	defer acquisition.release()
	return acquisition.acquireLocked(ctx, operation)
}

// PollOnce performs one bounded polling cycle: each configured operation whose
// last-known-good record is not fresh is acquired once, in configured order. It
// is the periodic read: a taken line returns ErrTeslaGen3ReadAcquisitionBusy at
// once, and before each operation the cycle gives way to the waiting commands.
func (acquisition *Gen3ReadAcquisition) PollOnce(ctx context.Context) ([]Gen3ReadRecord, error) {
	if ctx == nil {
		return nil, modbusreg.ErrQualifiedFunctionNoSend
	}
	if err := acquisition.reserve(); err != nil {
		return nil, err
	}
	held := true
	defer func() {
		if held {
			acquisition.release()
		}
	}()
	var records []Gen3ReadRecord
	var err error
	allTimedOut := true
	for _, operation := range acquisition.operations {
		if err := acquisition.giveWay(ctx); err != nil {
			held = false
			return records, err
		}
		if retained, ok := acquisition.Retained(operation); ok && retained.Fresh && retained.Current {
			continue
		}
		var record Gen3ReadRecord
		record, err = acquisition.acquireLocked(ctx, operation)
		if err != nil {
			break
		}
		records = append(records, record)
		allTimedOut = allTimedOut && record.State == Gen3ReadEvidenceTimeout
		if ctx.Err() != nil {
			return records, ctx.Err()
		}
	}
	if allTimedOut && (err == nil || errors.Is(err, ErrTeslaGen3ReadAcquisitionUnavailable)) {
		acquisition.invalidateAfterTimeoutCycle(records)
	}
	return records, err
}

func (acquisition *Gen3ReadAcquisition) invalidateAfterTimeoutCycle(records []Gen3ReadRecord) {
	if len(records) == 0 {
		return
	}
	acquisition.mu.Lock()
	defer acquisition.mu.Unlock()
	// A probe in the read evidence may already have opened a new epoch.
	if !acquisition.closed && acquisition.epoch == records[0].LifecycleEpoch {
		acquisition.invalidateReadinessLocked()
	}
}

func (acquisition *Gen3ReadAcquisition) invalidateReadinessLocked() {
	acquisition.activationObserved = false
	acquisition.state = Gen3ReadLifecycleUnavailable
}

// Run polls every PollInterval until ctx ends. An unavailable lifecycle is
// restarted at most once per interval. It returns ctx's error.
func (acquisition *Gen3ReadAcquisition) Run(ctx context.Context) error {
	if ctx == nil {
		return modbusreg.ErrQualifiedFunctionNoSend
	}
	ticker := time.NewTicker(acquisition.config.PollInterval)
	defer ticker.Stop()
	for {
		_, err := acquisition.PollOnce(ctx)
		switch {
		case errors.Is(err, ErrTeslaGen3ReadAcquisitionClosed):
			return err
		case errors.Is(err, ErrTeslaGen3ReadAcquisitionUnavailable):
			_ = acquisition.Restart(ctx)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func (acquisition *Gen3ReadAcquisition) acquireLocked(parent context.Context, operation FC100Operation) (Gen3ReadRecord, error) {
	qualified, ok := teslaGen3ReadQualifiedOperation(operation)
	if _, configured := acquisition.windows[operation]; !ok || !configured {
		return Gen3ReadRecord{}, modbusreg.ErrQualifiedFunctionNoSend
	}
	request, policy, err := acquisition.config.Profile.EncodeQualifiedFunction(qualified)
	if err != nil {
		return Gen3ReadRecord{}, modbusreg.ErrQualifiedFunctionNoSend
	}
	ctx, cancel := context.WithTimeout(parent, acquisition.config.AcquisitionDeadline)
	defer cancel()
	var record Gen3ReadRecord
	for attempt := 1; attempt <= acquisition.config.MaxAttempts; attempt++ {
		acquisition.mu.Lock()
		closed, state, endpoint := acquisition.closed, acquisition.state, acquisition.endpoint
		acquisition.mu.Unlock()
		if closed {
			if attempt == 1 {
				return Gen3ReadRecord{}, ErrTeslaGen3ReadAcquisitionClosed
			}
			return record, nil
		}
		if state != Gen3ReadLifecycleReady || endpoint == nil {
			if attempt == 1 {
				return Gen3ReadRecord{}, ErrTeslaGen3ReadAcquisitionUnavailable
			}
			return record, nil
		}
		var followUp teslaGen3ReadFollowUp
		record, followUp = acquisition.exchange(ctx, endpoint, operation, request, policy, attempt)
		if record.containsStartUpProbe() {
			return acquisition.activateAfterStartUpProbe(ctx, endpoint, record, followUp), nil
		}
		if record.State == Gen3ReadEvidenceAck && (operation == FC100OperationWCGetVitals || operation == FC100OperationWCGetLifetimeStats) {
			acquisition.mu.Lock()
			current := acquisition.endpoint == endpoint && acquisition.recordCurrentLocked(record)
			acquisition.mu.Unlock()
			if current {
				err := record.decodeTypedStationRead()
				if err != nil {
					record.State, record.Cause = Gen3ReadEvidenceIndeterminate, err.Error()
					record.results = nil
					followUp = teslaGen3ReadFollowUpRetire
				}
			}
		}
		record = acquisition.publish(record, endpoint)
		switch followUp {
		case teslaGen3ReadFollowUpRecover:
			if !acquisition.recover(ctx, endpoint) {
				return record, nil
			}
		case teslaGen3ReadFollowUpRetire:
			acquisition.retireOwned(endpoint)
			return record, nil
		}
		switch record.State {
		case Gen3ReadEvidenceAck, Gen3ReadEvidenceRejected, Gen3ReadEvidenceNoSend:
			return record, nil
		}
		if ctx.Err() != nil {
			return record, nil
		}
	}
	return record, nil
}

// teslaGen3ReadFollowUp is the lifecycle action an exchange outcome requires.
type teslaGen3ReadFollowUp uint8

const (
	teslaGen3ReadFollowUpNone teslaGen3ReadFollowUp = iota
	// teslaGen3ReadFollowUpRecover: the transport fenced the generation.
	teslaGen3ReadFollowUpRecover
	// teslaGen3ReadFollowUpRetire: the transport reported success for a
	// sequence the operation decoder rejected; the endpoint is not fenced,
	// so it is retired instead of being reused in the same generation.
	teslaGen3ReadFollowUpRetire
)

type teslaGen3ReadAdmission struct {
	acquisition *Gen3ReadAcquisition
	instance    uint64
}

func (admission teslaGen3ReadAdmission) AdmitRTUPrivateFunction(candidate modbus.RTUPrivateFunctionAdmissionRequest) bool {
	return admission.acquisition != nil && admission.acquisition.admit(admission.instance, candidate)
}

// teslaGen3ReadDenyRegisterReads satisfies the production endpoint's required
// FC03/FC04 admission while admitting no register read.
type teslaGen3ReadDenyRegisterReads struct{}

func (teslaGen3ReadDenyRegisterReads) AdmitRTURead(modbus.RTUReadAdmissionRequest) bool { return false }

// teslaGen3ReadClassifier marks an exact request echo as intermediate except
// when the selected exchange specifies a same-tag terminal. Any other frame
// is terminal only when it is the
// selected operation's exact family/terminal-tag container or a TEDAPI
// application error; every other frame is a classifier fault, which fences
// the transport generation so no later request can be satisfied by it.
type teslaGen3ReadClassifier struct {
	spec    teslaFC100OperationSpec
	request []byte
}

func (classifier teslaGen3ReadClassifier) ClassifyRTUPrivateFunctionResponse(response modbus.RTUPrivateFunctionResponseADU) (modbus.RTUPrivateFunctionDisposition, error) {
	payload := response.Payload()
	if classifier.spec.requestTag != classifier.spec.responseTag && bytes.Equal(payload, classifier.request) {
		return modbus.RTUPrivateFunctionContinue, nil
	}
	envelope, err := DecodeTeslaHSCEnvelope(teslaHSCFunction100, payload)
	if err != nil {
		return 0, err
	}
	message := envelope.Payload()
	if _, ok := decodeTeslaFC100ApplicationError(message); ok {
		return modbus.RTUPrivateFunctionTerminal, nil
	}
	spec := classifier.spec
	if spec.family == 0 {
		return 0, fmt.Errorf("tesla Gen3 read operation is not correlated")
	}
	family, err := decodeExactLengthDelimitedField(message, spec.family)
	if err != nil {
		return 0, fmt.Errorf("tesla Gen3 read terminal family is not correlated: %w", err)
	}
	if _, err := decodeExactLengthDelimitedField(family, spec.responseTag); err != nil {
		return 0, fmt.Errorf("tesla Gen3 read terminal tag is not correlated: %w", err)
	}
	return modbus.RTUPrivateFunctionTerminal, nil
}

func cloneTeslaGen3Bytes(value []byte) []byte {
	if value == nil {
		return nil
	}
	return append([]byte(nil), value...)
}
