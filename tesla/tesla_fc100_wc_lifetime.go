package tesla

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
)

// TEDAPIOperationWCLifetimeV1 identifies the explicitly qualified FC100 WC
// lifetime-statistics operation; see
// https://github.com/Project-Helianthus/helianthus-docs-modbus/blob/main/protocols/tesla/tedapi.md.
const TEDAPIOperationWCLifetimeV1 = "tesla.hsc.fc100.wc_lifetime.v1"

var teslaFC100WCLifetimeRequestPDU = []byte{0x04, 0x32, 0x02, 0x1a, 0x00}

// FC100WCLifetimeReplayKind distinguishes an echoed FC100 intermediate from
// the opaque terminal lifetime body.
type FC100WCLifetimeReplayKind string

// Replay kinds: Intermediate is the exact echo of the request message and carries
// no snapshot; Terminal carries the length and SHA-256 hex digest of the opaque body.
const (
	FC100WCLifetimeIntermediate FC100WCLifetimeReplayKind = "intermediate"
	FC100WCLifetimeTerminal     FC100WCLifetimeReplayKind = "terminal"
)

// FC100WCLifetimeReplay retains redacted terminal metadata. A firmware-aware
// replay can additionally expose typed station lifetime counters.
type FC100WCLifetimeReplay struct {
	Kind           FC100WCLifetimeReplayKind
	SnapshotLength int
	SnapshotDigest string
	lifetime       *WCLifetimeStats
}

// WCLifetimeStats is the presence-aware lifetime message from TEDAPI §6.4.2.
type WCLifetimeStats struct {
	UptimeSeconds         WCVitalsField[uint64]
	AlertCount            WCVitalsField[uint32]
	ContactorCycles       WCVitalsField[uint32]
	ContactorCyclesLoaded WCVitalsField[uint32]
	ConnectorCycles       WCVitalsField[uint32]
	ThermalFoldbacks      WCVitalsField[uint32]
	AvgStartupTempC       WCVitalsField[float32]
	ChargeStarts          WCVitalsField[uint32]
	ChargingTimeSeconds   WCVitalsField[uint64]
	ChargingEnergy        WCVitalsField[WCLifetimeAccumulatedEnergy]
	DischargingEnergy     WCVitalsField[WCLifetimeAccumulatedEnergy]
}

// WCLifetimeAccumulatedEnergy retains the native unit, provisional code and
// separate wire presence of the optional period wrapper and its scalar.
type WCLifetimeAccumulatedEnergy struct {
	EnergyWh         WCVitalsField[float32]
	AccumulationType WCVitalsField[int32]
	PeriodSeconds    WCVitalsField[WCVitalsField[uint64]]
}

// LifetimeStats returns a value copy of the exact firmware-qualified message.
func (replay FC100WCLifetimeReplay) LifetimeStats() (WCLifetimeStats, bool) {
	if replay.lifetime == nil {
		return WCLifetimeStats{}, false
	}
	return *replay.lifetime, true
}

// TypedValueDisposition distinguishes a typed lifetime member from an opaque terminal.
func (replay FC100WCLifetimeReplay) TypedValueDisposition() string {
	if replay.lifetime != nil {
		return "typed"
	}
	return "unknown"
}

// DecodeTeslaFC100WCLifetimeReplay accepts one FC100 response that is either the
// exact request echo or a terminal family-6/tag-4 body; anything else is an error.
func DecodeTeslaFC100WCLifetimeReplay(payload []byte) (FC100WCLifetimeReplay, error) {
	return DecodeWCLifetimeReplayForFirmware(payload, "")
}

// DecodeWCLifetimeReplayForFirmware interprets family-6/tag-4 lifetime stats
// only on a documented firmware version.
func DecodeWCLifetimeReplayForFirmware(payload []byte, firmware string) (FC100WCLifetimeReplay, error) {
	response, err := DecodeTeslaHSCResponse(teslaHSCFunction100, payload)
	if err != nil {
		return FC100WCLifetimeReplay{}, err
	}
	message := response.Payload()
	if bytes.Equal(message, teslaFC100WCLifetimeRequestPDU[1:]) {
		return FC100WCLifetimeReplay{Kind: FC100WCLifetimeIntermediate}, nil
	}
	wc, err := decodeExactLengthDelimitedField(message, 6)
	if err != nil {
		return FC100WCLifetimeReplay{}, fmt.Errorf("tesla WC lifetime envelope: %w", err)
	}
	body, err := decodeExactLengthDelimitedField(wc, 4)
	if err != nil {
		return FC100WCLifetimeReplay{}, fmt.Errorf("tesla WC lifetime message: %w", err)
	}
	digest := sha256.Sum256(body)
	replay := FC100WCLifetimeReplay{Kind: FC100WCLifetimeTerminal, SnapshotLength: len(body), SnapshotDigest: hex.EncodeToString(digest[:])}
	stats, present, err := decodeWCLifetime(body, firmware)
	if err != nil {
		return FC100WCLifetimeReplay{}, err
	}
	if present {
		replay.lifetime = &stats
	}
	return replay, nil
}

func decodeWCLifetime(body []byte, firmware string) (WCLifetimeStats, bool, error) {
	version, ok := teslaReadFirmware(firmware)
	if !ok || (version != [3]uint64{26, 34, 0} && version != [3]uint64{26, 42, 0}) {
		return WCLifetimeStats{}, false, nil
	}
	response, err := readWCFields(body, map[uint64]uint8{3: 2})
	if err != nil || !response[3].Present {
		return WCLifetimeStats{}, false, err
	}
	fields, err := readWCFields(response[3].Value, map[uint64]uint8{1: 0, 2: 0, 3: 0, 4: 0, 5: 0, 6: 0, 7: 5, 8: 0, 9: 0, 10: 2, 11: 2})
	if err != nil {
		return WCLifetimeStats{}, false, err
	}
	for _, tag := range []uint64{2, 3, 4, 5, 6, 8} {
		if wcVitalsVarint(fields[tag]) > math.MaxUint32 {
			return WCLifetimeStats{}, false, fmt.Errorf("WC lifetime counter %d exceeds uint32", tag)
		}
	}
	stats := WCLifetimeStats{
		UptimeSeconds: wcVitalsInteger[uint64](fields[1]), AlertCount: wcVitalsInteger[uint32](fields[2]),
		ContactorCycles: wcVitalsInteger[uint32](fields[3]), ContactorCyclesLoaded: wcVitalsInteger[uint32](fields[4]),
		ConnectorCycles: wcVitalsInteger[uint32](fields[5]), ThermalFoldbacks: wcVitalsInteger[uint32](fields[6]),
		AvgStartupTempC: wcVitalsFloat(fields[7]), ChargeStarts: wcVitalsInteger[uint32](fields[8]),
		ChargingTimeSeconds: wcVitalsInteger[uint64](fields[9]),
	}
	stats.ChargingEnergy, err = decodeWCLifetimeEnergy(fields[10])
	if err != nil {
		return WCLifetimeStats{}, false, err
	}
	stats.DischargingEnergy, err = decodeWCLifetimeEnergy(fields[11])
	return stats, err == nil, err
}

func decodeWCLifetimeEnergy(field WCVitalsField[[]byte]) (WCVitalsField[WCLifetimeAccumulatedEnergy], error) {
	if !field.Present {
		return WCVitalsField[WCLifetimeAccumulatedEnergy]{}, nil
	}
	fields, err := readWCFields(field.Value, map[uint64]uint8{1: 5, 2: 0, 3: 2})
	if err != nil {
		return WCVitalsField[WCLifetimeAccumulatedEnergy]{}, err
	}
	accumulation := wcVitalsVarint(fields[2])
	if accumulation > math.MaxInt32 && accumulation < math.MaxUint64-math.MaxInt32 {
		return WCVitalsField[WCLifetimeAccumulatedEnergy]{}, fmt.Errorf("WC lifetime accumulation type is outside int32 range")
	}
	period, err := decodeWCVitalsMember(fields[3], map[uint64]uint8{1: 0}, func(value WCVitalsField[[]byte]) (WCVitalsField[uint64], error) {
		return wcVitalsInteger[uint64](value), nil
	})
	energy := WCLifetimeAccumulatedEnergy{
		EnergyWh: wcVitalsFloat(fields[1]), AccumulationType: wcVitalsInteger[int32](fields[2]), PeriodSeconds: period,
	}
	return WCVitalsField[WCLifetimeAccumulatedEnergy]{Value: energy, Present: true}, err
}

// DecodeTeslaFC100WCLifetimeReplaySequence accepts one or two responses: at most
// one echo, followed by exactly one terminal. Any other order or count is rejected.
func DecodeTeslaFC100WCLifetimeReplaySequence(payloads [][]byte) ([]FC100WCLifetimeReplay, error) {
	if len(payloads) == 0 || len(payloads) > 2 {
		return nil, fmt.Errorf("tesla WC lifetime response count is invalid")
	}
	results := make([]FC100WCLifetimeReplay, 0, len(payloads))
	seenIntermediate, seenTerminal := false, false
	for _, payload := range payloads {
		replay, err := DecodeTeslaFC100WCLifetimeReplay(payload)
		if err != nil {
			return nil, err
		}
		if seenTerminal || replay.Kind == FC100WCLifetimeIntermediate && seenIntermediate || replay.Kind == FC100WCLifetimeTerminal && seenTerminal {
			return nil, fmt.Errorf("tesla WC lifetime response sequence is invalid")
		}
		if replay.Kind == FC100WCLifetimeIntermediate {
			seenIntermediate = true
		} else {
			seenTerminal = true
		}
		results = append(results, replay)
	}
	if !seenTerminal {
		return nil, fmt.Errorf("tesla WC lifetime response has no terminal")
	}
	return results, nil
}
