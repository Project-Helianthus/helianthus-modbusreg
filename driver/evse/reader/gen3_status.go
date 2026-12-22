package reader

import (
	"fmt"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-modbusreg/tesla"
)

const chargerOperationFunction modbus.PrivateFunctionCode = 100

// CurrentLimits is the persistent and the provisional current limit of a
// charger, decoded from its retained payloads.
type CurrentLimits struct {
	OperationVersion string           `json:"operation_version"`
	Persistent       PersistentLimit  `json:"persistent"`
	Provisional      ProvisionalLimit `json:"provisional"`
	OutboundAllowed  bool             `json:"outbound_allowed"`
}

// PersistentLimit is the persistent limit. Without Present the payloads that
// were received are still listed, and Reason states why they give no limit.
type PersistentLimit struct {
	Present              bool              `json:"present"`
	Reason               string            `json:"reason,omitempty"`
	MaxOutputCurrentAmps *uint32           `json:"max_output_current_amps,omitempty"`
	RequestPayload       []byte            `json:"request_payload,omitempty"`
	TerminalPayload      []byte            `json:"terminal_payload,omitempty"`
	Receipt              *NamespaceReceipt `json:"receipt,omitempty"`
}

// ProvisionalLimit is the provisional limit, with the receipt of its set and
// the receipt of its readback. Without Present the payloads that were received
// are still listed, and Reason states why they give no limit.
type ProvisionalLimit struct {
	Present                 bool              `json:"present"`
	Reason                  string            `json:"reason,omitempty"`
	LimitCurrentMaxAmps     *uint32           `json:"limit_current_max_amps,omitempty"`
	LimitTimeoutSeconds     *uint32           `json:"limit_timeout_s,omitempty"`
	InhibitCharging         *bool             `json:"inhibit_charging,omitempty"`
	ConfiguredCurrentAmps   *uint32           `json:"configured_current_amps,omitempty"`
	SetRequestPayload       []byte            `json:"set_request_payload,omitempty"`
	AckPayload              []byte            `json:"ack_payload,omitempty"`
	ReadbackRequestPayload  []byte            `json:"readback_request_payload,omitempty"`
	ReadbackTerminalPayload []byte            `json:"readback_terminal_payload,omitempty"`
	SetReceipt              *NamespaceReceipt `json:"set_receipt,omitempty"`
	ReadbackReceipt         *NamespaceReceipt `json:"readback_receipt,omitempty"`
}

// CurrentLimits decodes the retained limit payloads. It sends no request.
func (r *ChargerReader) CurrentLimits() (CurrentLimits, error) {
	profile, err := r.profile()
	if err != nil {
		return CurrentLimits{}, err
	}
	held := make(map[Slot]Payload, len(slotSpecs))
	for _, payload := range r.payloads.all() {
		held[payload.Slot] = payload
	}
	return CurrentLimits{
		OperationVersion: tesla.Gen3CurrentLimitOperationVersion24443,
		Persistent:       persistentLimit(held[SlotPersistentRequest], held[SlotPersistentReadback], r.feed.persistentAt(held[SlotPersistentReadback].Receipt)),
		Provisional:      provisionalLimit(held[SlotProvisionalRequest], held[SlotProvisionalAcknowledgement], held[SlotProvisionalReadback]),
		OutboundAllowed:  profile.OutboundAllowed(),
	}, nil
}

func (r *ChargerReader) profile() (tesla.HSCProfile, error) {
	config, err := r.cfg.acquisitionConfig(ChargerDeps{})
	return config.Profile, err
}

// persistentAt returns the current the settings reply of a receipt returned,
// or zero when the feed does not hold that reply.
func (f *Feed) persistentAt(receipt Receipt) uint32 {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.persistent == nil || f.persistent.receipt != receipt {
		return 0
	}
	return f.persistent.value
}

func persistentLimit(request, readback Payload, claimed uint32) PersistentLimit {
	out := PersistentLimit{RequestPayload: request.Bytes, TerminalPayload: readback.Bytes, Receipt: namespaceMember(readback).Receipt}
	if !request.Present || !readback.Present {
		out.Reason = ReasonNeverReceived
		return out
	}
	limit, err := tesla.NewGen3PersistentCurrentLimit(tesla.Gen3PersistentCurrentLimitSpec{
		OperationVersion: tesla.Gen3CurrentLimitOperationVersion24443, MaxOutputCurrentAmps: claimed,
		RequestPayload: request.Bytes, TerminalPayload: readback.Bytes,
	})
	if err != nil {
		out.Reason = ReasonPayloadMismatch
		return out
	}
	amps := limit.MaxOutputCurrentAmps()
	out.Present, out.MaxOutputCurrentAmps = true, &amps
	return out
}

func provisionalLimit(request, acknowledgement, readback Payload) ProvisionalLimit {
	out := ProvisionalLimit{
		SetRequestPayload: request.Bytes, AckPayload: acknowledgement.Bytes, ReadbackRequestPayload: readback.request, ReadbackTerminalPayload: readback.Bytes,
		SetReceipt: namespaceMember(acknowledgement).Receipt, ReadbackReceipt: namespaceMember(readback).Receipt,
	}
	if !request.Present || !acknowledgement.Present || !readback.Present {
		out.Reason = ReasonNeverReceived
		return out
	}
	limit, err := tesla.NewGen3ProvisionalCurrentLimit(tesla.Gen3ProvisionalCurrentLimitSpec{
		OperationVersion:    tesla.Gen3CurrentLimitOperationVersion24443,
		LimitCurrentMaxAmps: readback.provisional.LimitCurrentMaxAmps, LimitTimeoutSeconds: readback.provisional.LimitTimeoutSeconds,
		InhibitCharging: readback.provisional.InhibitCharging, SetRequestPayload: request.Bytes, AckPayload: acknowledgement.Bytes,
		ReadbackRequestPayload: readback.request, ReadbackTerminalPayload: readback.Bytes,
	})
	if err != nil {
		out.Reason = ReasonPayloadMismatch
		return out
	}
	amps, timeout, inhibit, configured := limit.LimitCurrentMaxAmps(), limit.LimitTimeoutSeconds(), limit.InhibitCharging(), limit.ConfiguredCurrentAmps()
	out.Present, out.LimitCurrentMaxAmps, out.LimitTimeoutSeconds, out.InhibitCharging, out.ConfiguredCurrentAmps = true, &amps, &timeout, &inhibit, &configured
	return out
}

// ChargerStatus is the profile state of a charger with its retained payloads
// as native records.
type ChargerStatus struct {
	Disposition     string         `json:"disposition"`
	Version         string         `json:"version"`
	Compatibility   string         `json:"compatibility"`
	OutboundAllowed bool           `json:"outbound_allowed"`
	NativeRecords   []NativeRecord `json:"native_records"`
}

// NativeRecord is one retained payload. Provenance is the digest of the
// payload.
type NativeRecord struct {
	Slot             string           `json:"slot"`
	Function         byte             `json:"function"`
	Payload          []byte           `json:"payload"`
	Compatibility    string           `json:"compatibility"`
	Provenance       string           `json:"provenance"`
	Operation        string           `json:"operation"`
	OperationVersion string           `json:"operation_version"`
	Direction        string           `json:"direction"`
	Outcome          string           `json:"outcome"`
	RequestName      string           `json:"request_name,omitempty"`
	ResponseName     string           `json:"response_name,omitempty"`
	FieldNames       []string         `json:"field_names,omitempty"`
	Receipt          NamespaceReceipt `json:"receipt"`
}

// Status describes the profile and every retained payload. It sends no request.
func (r *ChargerReader) Status() (ChargerStatus, error) {
	profile, err := r.profile()
	if err != nil {
		return ChargerStatus{}, err
	}
	status := ChargerStatus{
		Disposition: string(profile.Disposition()), Version: r.cfg.Version, Compatibility: tesla.HSCCompatibilityV1,
		OutboundAllowed: profile.OutboundAllowed(), NativeRecords: []NativeRecord{},
	}
	for _, payload := range r.payloads.all() {
		if !payload.Present {
			continue
		}
		record, err := nativeRecord(profile.Node(), payload)
		if err != nil {
			return ChargerStatus{}, fmt.Errorf("retained payload %s: %w", payload.Slot, err)
		}
		status.NativeRecords = append(status.NativeRecords, record)
	}
	return status, nil
}

func nativeRecord(node byte, payload Payload) (NativeRecord, error) {
	direction := tesla.Gen3HSCResponseDirection
	if payload.Slot == SlotPersistentRequest || payload.Slot == SlotProvisionalRequest {
		direction = tesla.Gen3HSCRequestDirection
	}
	record, err := tesla.NewGen3HSCNativeOperationRecord(tesla.Gen3HSCNativeOperationRecordConfig{
		Profile: tesla.HSCProfileName, ProfileVersion: tesla.HSCCompatibilityV1, OperationVersion: tesla.HSCFC100OperationCompatibilityV1,
		Operation: payload.Operation, Function: chargerOperationFunction, Direction: direction, Outcome: tesla.Gen3HSCNormalOutcome, Payload: payload.Bytes,
	})
	if err != nil {
		return NativeRecord{}, err
	}
	names, _ := tesla.FC100RecoveredNames(record.Operation())
	provenance := tesla.NewHSCProvenance(record.ProfileVersion(), node, record.Function(), record.Payload())
	return NativeRecord{
		Slot: string(payload.Slot), Function: byte(record.Function()), Payload: record.Payload(), Compatibility: record.ProfileVersion(),
		Provenance: "sha256:" + provenance.PayloadDigest(), Operation: string(record.Operation()), OperationVersion: record.OperationVersion(),
		Direction: string(record.Direction()), Outcome: string(record.Outcome()),
		RequestName: names.Request, ResponseName: names.Response, FieldNames: names.Fields, Receipt: *namespaceMember(payload).Receipt,
	}, nil
}
