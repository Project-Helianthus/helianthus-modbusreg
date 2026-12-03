package tesla

import (
	"bytes"
	"fmt"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
)

// HSCFC100OperationCompatibilityV1 identifies the firmware-scoped
// operation inventory. It is intentionally distinct from the generic HSC
// profile compatibility identifier.
const HSCFC100OperationCompatibilityV1 = "wc3_24_44_3"

// FC100Operation names one version-scoped FC100 EVSE request/response
// pair. The retained set and public evidence basis are recorded in
// docs/tesla-fc100-evse-scope.md. A catalog entry is not operation admission
// or a qualified live setter; unrelated settings remain outside EVSE scope.
type FC100Operation string

// Retained operations. Each maps to one fixed message family and request and
// response tag in this compatibility contract; FC100RecoveredNames returns
// their message names. See
// https://github.com/Project-Helianthus/helianthus-docs-modbus/blob/main/protocols/tesla/tedapi.md.
const (
	FC100OperationCommonSystemInfo      FC100Operation = "common.system_info"
	FC100OperationWCGetVitals           FC100Operation = "wc.get_vitals"
	FC100OperationWCGetLifetimeStats    FC100Operation = "wc.get_lifetime_stats"
	FC100OperationWCConfigureSettings   FC100Operation = "wc.configure_settings"
	FC100OperationWCGetSystemInfo       FC100Operation = "wc.get_system_info"
	FC100OperationWCGetLoadSharingState FC100Operation = "wc.get_load_sharing_state"
	FC100OperationWCSetProvisional      FC100Operation = "wc.set_provisional"
	FC100OperationWCGetProvisional      FC100Operation = "wc.get_provisional"
)

type teslaFC100OperationSpec struct{ family, requestTag, responseTag uint64 }

// FC100OperationNames provides recovered 24.44.3 message names and the
// field names established for each terminal body. Unknown wire fields remain
// retained in FC100OperationResult.Body.
type FC100OperationNames struct {
	Request  string
	Response string
	Fields   []string
}

var teslaFC100OperationNames = map[FC100Operation]FC100OperationNames{
	FC100OperationCommonSystemInfo:      {"CommonAPIGetSystemInfo", "CommonSystemInfo", []string{"device_id", "din", "firmware_version", "device_type"}},
	FC100OperationWCGetVitals:           {"GetVitals", "WCVitals", nil},
	FC100OperationWCGetLifetimeStats:    {"GetLifetimeStats", "WCLifetimeStats", []string{"uptime_s", "alert_count", "contactor_cycles", "contactor_cycles_loaded", "connector_cycles", "thermal_foldbacks", "avg_startup_temp_c", "charge_starts", "charging_time_s", "charging_energy", "discharging_energy"}},
	FC100OperationWCGetSystemInfo:       {"GetSystemInfo", "WCGenealogy", []string{"region", "handle_type", "hardware_features"}},
	FC100OperationWCGetLoadSharingState: {"GetLoadSharingNetworkState", "WCLoadSharingNetworkState", []string{"devices", "leader_state", "settings", "status", "limits"}},
	FC100OperationWCGetProvisional:      {"GetProvisionalOperationalParams", "WCProvisionalOperationalParams", []string{"limit_current_max_amps", "limit_timeout_s", "inhibit_charging", "configured_current_limit_amps"}},
	FC100OperationWCConfigureSettings:   {"ConfigureSettings", "ConfigureSettingsResponse", []string{"settings"}},
	FC100OperationWCSetProvisional:      {"SetProvisionalOperationalParams", "SetProvisionalOperationalParamsResponse", []string{"prov_op_params"}},
}

// FC100RecoveredNames returns independent recovered names for one
// retained FC100 EVSE operation. It returns false for unsupported operations.
func FC100RecoveredNames(operation FC100Operation) (FC100OperationNames, bool) {
	names, ok := teslaFC100OperationNames[operation]
	names.Fields = append([]string(nil), names.Fields...)
	return names, ok
}

var teslaFC100OperationSpecs = map[FC100Operation]teslaFC100OperationSpec{
	FC100OperationCommonSystemInfo:      {4, 2, 3},
	FC100OperationWCGetVitals:           {6, 1, 2},
	FC100OperationWCGetLifetimeStats:    {6, 3, 4},
	FC100OperationWCConfigureSettings:   {6, 7, 8},
	FC100OperationWCGetSystemInfo:       {6, 9, 10},
	FC100OperationWCGetLoadSharingState: {6, 11, 12},
	FC100OperationWCSetProvisional:      {6, 25, 26},
	FC100OperationWCGetProvisional:      {6, 27, 28},
}

// FC100OperationResultKind distinguishes FC100 phase, terminal data, and
// a TEDAPI application error carried in a normal FC100 response.
type FC100OperationResultKind string

// Result kinds: Intermediate is an exact echo of the request message and may only
// precede the terminal; Terminal carries the opaque response body;
// ApplicationError carries the Common error status. A sequence has exactly one
// terminal or application error, and it is last.
const (
	FC100OperationIntermediate     FC100OperationResultKind = "intermediate"
	FC100OperationTerminal         FC100OperationResultKind = "terminal"
	FC100OperationApplicationError FC100OperationResultKind = "application_error"
)

// FC100OperationResult retains a complete bounded opaque response body.
// Status is set only for the Common ErrorResponse shape.
type FC100OperationResult struct {
	Kind   FC100OperationResultKind
	Body   []byte
	Status uint64
}

// BuildTeslaFC100OperationRequest constructs the FC100 length envelope for a
// matrix-confirmed request pair. The caller supplies opaque body bytes when a
// field-level schema is not fixed by the compatibility contract. Construction
// does not grant send authority or validate safe current-only mutation scope;
// the current-limit operation admission contract must be enforced separately.
func BuildTeslaFC100OperationRequest(version string, operation FC100Operation, body []byte) (modbus.PrivateFunctionRequest, error) {
	if version != HSCFC100OperationCompatibilityV1 {
		return modbus.PrivateFunctionRequest{}, fmt.Errorf("tesla FC100 operation compatibility is unsupported")
	}
	spec, ok := teslaFC100OperationSpecs[operation]
	if !ok {
		return modbus.PrivateFunctionRequest{}, fmt.Errorf("tesla FC100 operation is unsupported")
	}
	return buildTeslaOperationRequest(spec, body)
}

func buildTeslaOperationRequest(spec teslaFC100OperationSpec, body []byte) (modbus.PrivateFunctionRequest, error) {
	inner := appendTeslaFC100Varint(nil, spec.requestTag<<3|2)
	inner = appendTeslaFC100Varint(inner, uint64(len(body)))
	inner = append(inner, body...)
	message := appendTeslaFC100Varint(nil, spec.family<<3|2)
	message = appendTeslaFC100Varint(message, uint64(len(inner)))
	message = append(message, inner...)
	if len(message) > 251 {
		return modbus.PrivateFunctionRequest{}, fmt.Errorf("tesla FC100 operation message exceeds bound")
	}
	payload := append([]byte{byte(len(message))}, message...)
	return modbus.NewPrivateFunctionRequest(teslaHSCFunction100, payload)
}

// DecodeTeslaFC100OperationSequence classifies one bounded FC100 normal-response sequence. Generic Modbus exceptions are deliberately not converted into TEDAPI application errors.
func DecodeTeslaFC100OperationSequence(version string, operation FC100Operation, requestPayload []byte, payloads [][]byte) ([]FC100OperationResult, error) {
	if version != HSCFC100OperationCompatibilityV1 {
		return nil, fmt.Errorf("tesla FC100 operation compatibility is unsupported")
	}
	spec, ok := teslaFC100OperationSpecs[operation]
	if !ok {
		return nil, fmt.Errorf("tesla FC100 operation sequence is invalid")
	}
	return decodeTeslaOperationSequence(spec, requestPayload, payloads)
}

func decodeTeslaOperationSequence(spec teslaFC100OperationSpec, requestPayload []byte, payloads [][]byte) ([]FC100OperationResult, error) {
	if spec.family == 0 || len(payloads) == 0 || len(payloads) > 8 {
		return nil, fmt.Errorf("tesla FC100 operation sequence is invalid")
	}
	request, err := DecodeTeslaHSCEnvelope(teslaHSCFunction100, requestPayload)
	if err != nil {
		return nil, err
	}
	results := make([]FC100OperationResult, 0, len(payloads))
	terminal := false
	for _, payload := range payloads {
		response, err := DecodeTeslaHSCResponse(teslaHSCFunction100, payload)
		if err != nil {
			return nil, err
		}
		message := response.Payload()
		if spec.requestTag != spec.responseTag && bytes.Equal(message, request.Payload()) {
			if terminal {
				return nil, fmt.Errorf("tesla FC100 operation echo follows terminal")
			}
			results = append(results, FC100OperationResult{Kind: FC100OperationIntermediate})
			continue
		}
		if terminal {
			return nil, fmt.Errorf("tesla FC100 operation has multiple terminals")
		}
		if status, ok := decodeTeslaFC100ApplicationError(message); ok {
			results = append(results, FC100OperationResult{Kind: FC100OperationApplicationError, Status: status})
			terminal = true
			continue
		}
		family, err := decodeExactLengthDelimitedField(message, spec.family)
		if err != nil {
			return nil, fmt.Errorf("tesla FC100 operation envelope: %w", err)
		}
		body, err := decodeExactLengthDelimitedField(family, spec.responseTag)
		if err != nil {
			return nil, fmt.Errorf("tesla FC100 operation terminal: %w", err)
		}
		results = append(results, FC100OperationResult{Kind: FC100OperationTerminal, Body: body})
		terminal = true
	}
	if !terminal {
		return nil, fmt.Errorf("tesla FC100 operation has no terminal")
	}
	return results, nil
}

func decodeTeslaFC100ApplicationError(message []byte) (uint64, bool) {
	common, err := decodeExactLengthDelimitedField(message, 4)
	if err != nil {
		return 0, false
	}
	body, err := decodeExactLengthDelimitedField(common, 1)
	if err != nil {
		return 0, false
	}
	// TEDAPI Specification §§5 and 9: ErrorResponse wraps a Status message.
	if status, err := decodeTeslaGen3CurrentLimitFields(body, map[uint64]uint8{1: 2}); err == nil {
		if wrapped, ok := status[1]; ok {
			if fields, err := decodeTeslaGen3CurrentLimitFields(wrapped.bytes, map[uint64]uint8{1: 0}); err == nil {
				if code, ok := fields[1]; ok {
					return code.varint, true
				}
			}
		}
	}
	key, width, err := decodeTeslaFC100Varint(body)
	if err != nil || key != 8 {
		return 0, false
	}
	status, consumed, err := decodeTeslaFC100Varint(body[width:])
	if err != nil || width+consumed != len(body) {
		return 0, false
	}
	return status, true
}

func appendTeslaFC100Varint(out []byte, value uint64) []byte {
	for value >= 0x80 {
		out = append(out, byte(value)|0x80)
		value >>= 7
	}
	return append(out, byte(value))
}
