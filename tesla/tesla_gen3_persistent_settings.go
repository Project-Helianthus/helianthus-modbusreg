package tesla

import (
	"context"
	"fmt"
	"math"
	"time"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
	modbusreg "github.com/Project-Helianthus/helianthus-modbusreg"
)

// PersistentSettingsRequest states the stored maximum current to write. Identity
// and Deadline bind the local attempt and are never encoded.
type PersistentSettingsRequest struct {
	MaxOutputCurrentAmps int32
	OperationIdentity    string
	Deadline             time.Time
}

// PersistentSettingsResult reports returned settings, not an applied
// current or an acknowledgement. A duplicate is always historical.
type PersistentSettingsResult struct {
	Deadline                     time.Time
	Requested                    PersistentSettingsRequest
	ReturnedMaxOutputCurrentAmps int32
	HasReturnedCurrent           bool
	Outcome                      Gen3ReadEvidenceState
	Comparison                   CurrentLimitComparison
	// Prerequisite is the t5/t6 read of the present settings and Receipt the
	// t7/t8 write. The flags below describe the write.
	Prerequisite, Receipt                                     Gen3ReadRecord
	Executed, Duplicate, Current, NoSend, PossiblyTransmitted bool
	Reason                                                    string
}

type teslaPersistentAttempt struct {
	input    PersistentSettingsRequest
	result   PersistentSettingsResult
	finished time.Time
}

// EncodeTeslaPersistentSettingsBody is a settings body with the current alone,
// as a reply can carry it: a member it omits has its default value
// (TEDAPI Specification §§1.4 and 6.6.2). The write sends all four members.
func EncodeTeslaPersistentSettingsBody(amps int32) []byte {
	settings := appendTeslaFC100Varint([]byte{8}, uint64(int64(amps)))
	return append([]byte{10, byte(len(settings))}, settings...)
}

// teslaStoredSettings is the four settings members of an installation
// (TEDAPI Specification §§6.6.2 and 7.8).
type teslaStoredSettings struct {
	maxOutputCurrentAmps, gmiMode, thirdPartyVehicleMode int32
	country                                              []byte
}

// writeBody is the t7 body. It carries all four members, also a member with its
// default value, because the effect of an omitted member is not specified.
func (settings teslaStoredSettings) writeBody() []byte {
	integer := func(out []byte, key byte, value int32) []byte {
		return appendTeslaFC100Varint(append(out, key), uint64(int64(value)))
	}
	inner := integer(nil, 0x08, settings.maxOutputCurrentAmps)
	inner = integer(inner, 0x10, settings.gmiMode)
	inner = appendTeslaFC100Varint(append(inner, 0x1a), uint64(len(settings.country)))
	inner = append(inner, settings.country...)
	inner = integer(inner, 0x20, settings.thirdPartyVehicleMode)
	return append(appendTeslaFC100Varint([]byte{0x0a}, uint64(len(inner))), inner...)
}

func teslaSettingsInteger(value uint64) (int32, error) {
	if value > math.MaxInt32 && value < uint64(math.MaxUint64)-math.MaxInt32 {
		return 0, fmt.Errorf("Gen3 settings member is not an int32")
	}
	return int32(value), nil
}

// decodeTeslaStoredSettings reads the settings of a t6 body. A member absent
// from the settings has its default value; a reply without settings, as in
// factory state, gives nothing to keep (TEDAPI Specification §§1.4 and 6.4.3).
func decodeTeslaStoredSettings(body []byte) (teslaStoredSettings, bool, error) {
	var settings teslaStoredSettings
	outer, err := decodeTeslaGen3CurrentLimitFields(body, map[uint64]uint8{1: 2})
	if err != nil {
		return settings, false, err
	}
	stored, present := outer[1]
	if !present {
		return settings, false, nil
	}
	members, err := decodeTeslaGen3CurrentLimitFields(stored.bytes, map[uint64]uint8{1: 0, 2: 0, 3: 2, 4: 0})
	if err != nil {
		return settings, false, err
	}
	for number, value := range map[uint64]*int32{1: &settings.maxOutputCurrentAmps, 2: &settings.gmiMode, 4: &settings.thirdPartyVehicleMode} {
		if *value, err = teslaSettingsInteger(members[number].varint); err != nil {
			return settings, false, err
		}
	}
	settings.country = members[3].bytes
	return settings, true, nil
}

func decodeTeslaPersistentSettingsBody(body []byte) (int32, bool, error) {
	outer, err := decodeTeslaGen3CurrentLimitFields(body, map[uint64]uint8{1: 2})
	if err != nil {
		return 0, false, err
	}
	scalars, err := decodeTeslaGen3CurrentLimitFields(outer[1].bytes, map[uint64]uint8{1: 0})
	if err != nil {
		return 0, false, err
	}
	value, present := scalars[1]
	if !present {
		return 0, false, nil
	}
	amps, err := teslaSettingsInteger(value.varint)
	if err != nil {
		return 0, false, err
	}
	return amps, true, nil
}

func (result PersistentSettingsResult) reject(err error) (PersistentSettingsResult, error) {
	result.Outcome, result.NoSend, result.Reason = Gen3ReadEvidenceRejected, true, err.Error()
	return result, err
}

// PersistentCurrentQualified reports whether the configured acquisition admits
// the write of the stored maximum current. Each invocation also checks the
// active lifecycle, deadline, and retained operation identities before sending.
func (acquisition *Gen3ReadAcquisition) PersistentCurrentQualified() bool {
	_, hasWindow := acquisition.windows[FC100OperationWCConfigureSettings]
	return hasWindow && acquisition.config.PersistentIdentityCapacity > 0 && acquisition.config.Gen3.persistentCurrentQualified()
}

// The write is admitted under the version rule of the current limit: 24.44.3
// and every later version, always behind a t6 reply that carries the settings.
func (profile Gen3HSCProfile) persistentCurrentQualified() bool {
	_, refusal := profile.currentLimitLayout()
	return refusal == "" &&
		profile.config.PersistentSettingsOperationVersion == HSCFC100OperationCompatibilityV1 &&
		profile.config.PersistentCurrentOnlyQualified
}

// storedSettings reads the present settings for the write, in the reservation
// of the caller, and returns the record of that read with them.
func (acquisition *Gen3ReadAcquisition) storedSettings(ctx context.Context) (teslaStoredSettings, Gen3ReadRecord, error) {
	var settings teslaStoredSettings
	record, err := acquisition.queryInstallationSettings(ctx)
	if err != nil {
		return settings, record, err
	}
	refuse := func(reason string) (teslaStoredSettings, Gen3ReadRecord, error) {
		return settings, record, fmt.Errorf("%w: the settings read %s", modbusreg.ErrQualifiedFunctionNoSend, reason)
	}
	switch {
	case record.HasApplicationStatus:
		return refuse(fmt.Sprintf("was answered with status %d", record.ApplicationStatus))
	case record.HasExceptionStatus:
		return refuse(fmt.Sprintf("was answered with Modbus exception %d", record.ExceptionStatus))
	case record.State != Gen3ReadEvidenceAck:
		return refuse(fmt.Sprintf("failed: %s: %s", record.State, record.Cause))
	}
	settings, present, err := decodeTeslaStoredSettings(record.TerminalBody())
	if err != nil {
		return refuse("reply is invalid: " + err.Error())
	}
	if !present {
		return refuse("returned no stored settings")
	}
	return settings, record, nil
}

// ConfigurePersistentCurrent writes the stored maximum current: it reads the
// present settings (t5/t6), replaces the current, sends all four members once
// (t7) and retains the correlated t8, in one reservation shared with polling and
// provisional limits. Without the settings of t6 no t7 is sent. A taken line is
// waited for until parent ends or input.Deadline passes.
func (acquisition *Gen3ReadAcquisition) ConfigurePersistentCurrent(parent context.Context, input PersistentSettingsRequest) (PersistentSettingsResult, error) {
	result := PersistentSettingsResult{Requested: input, Comparison: CurrentLimitUnknown}
	noSend := func(reason string) (PersistentSettingsResult, error) {
		return result.reject(fmt.Errorf("%w: %s", modbusreg.ErrQualifiedFunctionNoSend, reason))
	}
	if parent == nil || !modbusreg.ValidIdentity(input.OperationIdentity) {
		return noSend("invalid persistent operation identity or context")
	}
	wait := parent
	if !input.Deadline.IsZero() {
		var stop context.CancelFunc
		wait, stop = context.WithDeadline(parent, input.Deadline)
		defer stop()
	}
	if _, err := acquisition.reserveCommand(wait); err != nil {
		return result.reject(err)
	}
	defer acquisition.release()
	now := acquisition.config.Now()
	window, hasWindow := acquisition.windows[FC100OperationWCConfigureSettings]
	acquisition.expirePersistentReceipts(now, window.Retention)
	if previous, ok := acquisition.persistentAttempts[input.OperationIdentity]; ok {
		if input.MaxOutputCurrentAmps != previous.input.MaxOutputCurrentAmps || !input.Deadline.Equal(previous.input.Deadline) {
			return noSend("persistent identity has different intent")
		}
		if previous.result.Duplicate {
			result.Duplicate, result.NoSend, result.Outcome, result.Reason = true, true, previous.result.Outcome, "historical receipt expired"
			return result, nil
		}
		result = previous.result
		result.Executed, result.Duplicate, result.Current = false, true, false
		return result, nil
	}
	started := time.Now()
	remaining := input.Deadline.Sub(started)
	if parent.Err() != nil || input.Deadline.IsZero() || remaining <= 0 || remaining > acquisition.config.AcquisitionDeadline {
		return noSend("persistent deadline is missing, expired, or outside the acquisition budget")
	}
	if acquisition.State() != Gen3ReadLifecycleReady {
		return result.reject(ErrTeslaGen3ReadAcquisitionUnavailable)
	}
	if !acquisition.config.Gen3.persistentCurrentQualified() {
		return noSend("t7/t8 schema or current-only scope not qualified for this build")
	}
	if !hasWindow || len(acquisition.persistentAttempts) >= acquisition.config.PersistentIdentityCapacity {
		return noSend("persistent retention capacity unavailable")
	}
	ctx, cancel := context.WithDeadline(parent, started.Add(remaining))
	defer cancel()
	result.Deadline, _ = ctx.Deadline()
	// An identity keeps its first result once anything went to the station.
	retain := func(result PersistentSettingsResult) {
		acquisition.persistentAttempts[input.OperationIdentity] = teslaPersistentAttempt{input, result, acquisition.config.Now()}
	}
	settings, read, err := acquisition.storedSettings(ctx)
	result.Prerequisite = read
	var request modbus.PrivateFunctionRequest
	if err == nil {
		settings.maxOutputCurrentAmps = input.MaxOutputCurrentAmps
		request, err = BuildTeslaFC100OperationRequest(HSCFC100OperationCompatibilityV1, FC100OperationWCConfigureSettings, settings.writeBody())
	}
	if err != nil {
		result, err = result.reject(err)
		if read.RequestID != 0 {
			retain(result)
		}
		return result, err
	}
	result.Receipt = acquisition.mutationExchange(ctx, FC100OperationWCConfigureSettings, request, modbus.DefaultPrivateFunctionResponsePolicy())
	result.Outcome, result.Reason = result.Receipt.State, result.Receipt.Cause
	result.PossiblyTransmitted = result.Receipt.RequestID != 0
	result.Executed = result.PossiblyTransmitted
	if result.Outcome == Gen3ReadEvidenceNoSend {
		result.Outcome, result.NoSend = Gen3ReadEvidenceRejected, true
	}
	if result.Outcome == Gen3ReadEvidenceAck {
		result.Current = true
		result.ReturnedMaxOutputCurrentAmps, result.HasReturnedCurrent = result.Receipt.persistentCurrent, result.Receipt.hasPersistentCurrent
		if result.HasReturnedCurrent {
			result.Comparison = CurrentLimitMismatch
			if result.ReturnedMaxOutputCurrentAmps == input.MaxOutputCurrentAmps {
				result.Comparison = CurrentLimitMatch
			}
		}
	}
	retain(result)
	return result, nil
}

func (acquisition *Gen3ReadAcquisition) expirePersistentReceipts(now time.Time, retention time.Duration) {
	for id, attempt := range acquisition.persistentAttempts {
		if !attempt.result.Duplicate && now.Sub(attempt.finished) > retention {
			attempt.result = PersistentSettingsResult{Outcome: attempt.result.Outcome, Duplicate: true}
			acquisition.persistentAttempts[id] = attempt
		}
	}
}
