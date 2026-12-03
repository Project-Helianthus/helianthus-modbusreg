// Package evse maps passive legacy charger observations to native rows and
// connector-scoped SemReg facts.
package evse

import (
	"bytes"
	"fmt"
	"strconv"

	"github.com/Project-Helianthus/helianthus-modbusreg/driver/evse/reader"
	"github.com/Project-Helianthus/helianthus-modbusreg/tesla"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/roweval"
)

// LegacySelector addresses a slice of the complete post-command payload.
type LegacySelector struct {
	Command                              tesla.LegacyCommand
	Direction                            tesla.LegacyDirection
	PayloadLength, ByteOffset, ByteCount uint16
}

var (
	legacyRequest  = tesla.LegacyCommand{Prefix: 0xfb, Opcode: 0xe0}
	legacyResponse = tesla.LegacyCommand{Prefix: 0xfd, Opcode: 0xe0}
	evsePack       = semreg.PackRef{ID: "helianthus.pack.evse", Version: "1.0.0"}
)

// LegacyRows returns the receive-only heartbeat rows for a complete payload length.
func LegacyRows(length uint16, policy semreg.PolicyID) roweval.Table[LegacySelector] {
	var table roweval.Table[LegacySelector]
	if length != 11 && length != 13 {
		return table
	}
	for _, direction := range []tesla.LegacyDirection{tesla.LegacyWallConnectorRequest, tesla.LegacyWallConnectorResponse} {
		command, prefix := legacyRequest, "fbe0"
		if direction == tesla.LegacyWallConnectorResponse {
			command, prefix = legacyResponse, "fde0"
		}
		for _, point := range []struct {
			name, unit    string
			offset, count uint16
		}{
			{"state", "", 4, 1}, {"allocation", "cA", 5, 2}, {"actual_current", "cA", 7, 2},
		} {
			if direction == tesla.LegacyWallConnectorRequest && point.offset == 7 {
				continue
			}
			at := LegacySelector{command, direction, length, point.offset, point.count}
			table.Native = append(table.Native, roweval.NativeRow[LegacySelector]{ID: prefix + "." + point.name, Unit: point.unit, SpecRef: prefix + "." + point.name, At: at, Wire: layout(point.offset, point.count, "uint")})
		}
	}
	table.Bindings = []roweval.BindingRow{
		connectorBinding("fde0.state", "evse.status.charging", "evse.status.charging", policy, "charging", roweval.Convert{Symbols: map[string]string{"9": "evse.status.charging.charging"}}),
		connectorBinding("fde0.allocation", "evse.limit.allocated_current", "unit.ampere", policy, "absolute-allocation", affine(1, 100, "")),
		connectorBinding("fde0.actual_current", "evse.limit.actual_current", "unit.ampere", policy, "", affine(1, 100, "")),
	}
	return table
}

func connectorBinding(native string, fact, unit semreg.DefinitionID, policy semreg.PolicyID, feature string, convert roweval.Convert) roweval.BindingRow {
	b := roweval.BindingRow{NativeID: native, SubjectRole: "connector", SpecRef: native,
		Service: ref(evsePack, "evse.service.connector"), Capability: ref(evsePack, "evse.capability.read.connector"),
		Read: &roweval.ReadRow{Fact: ref(evsePack, fact), Unit: unit, Policy: policy, ToRegistry: convert, Dimensions: map[semreg.DefinitionID]string{"evse.dimension.connector": "connector-resource"}}}
	if feature != "" {
		b.When.Requires = []string{feature}
	}
	return b
}

// LegacyEvaluation keeps the raw heartbeat and any receive-only disposition.
type LegacyEvaluation struct {
	Raw                 []byte
	RequestedAbsoluteCA *uint16
	WithdrawCharging    *semreg.FactKey
	WithdrawalSource    *semreg.SourcePathRef
	roweval.Evaluation
}

// EvaluateLegacyRequest validates and maps one initiator slice.
func EvaluateLegacyRequest(table roweval.Table[LegacySelector], spec tesla.LegacyFBE0ObservationSpec, a roweval.Acquired[LegacySelector]) (LegacyEvaluation, error) {
	evidence, err := tesla.NewLegacyFBE0Observation(spec)
	if err != nil {
		return LegacyEvaluation{Raw: bytes.Clone(spec.Raw)}, err
	}
	return evaluateLegacyRequest(table, evidence, a)
}

func evaluateLegacyRequest(table roweval.Table[LegacySelector], evidence tesla.LegacyFBE0Observation, a roweval.Acquired[LegacySelector]) (LegacyEvaluation, error) {
	got, err := evaluateLegacy(table, evidence.Raw(), tesla.LegacyWallConnectorRequest, a)
	if err == nil && got.Native != nil && got.Native.RowID == "fbe0.allocation" {
		if offer, ok := evidence.AbsoluteOfferCA(); ok {
			got.RequestedAbsoluteCA = &offer
		}
	}
	return got, err
}

// EvaluateLegacyResponse validates and maps one responder slice.
func EvaluateLegacyResponse(table roweval.Table[LegacySelector], spec tesla.LegacyFDE0ObservationSpec, a roweval.Acquired[LegacySelector]) (LegacyEvaluation, error) {
	evidence, err := tesla.NewLegacyFDE0Observation(spec)
	if err != nil {
		return LegacyEvaluation{Raw: bytes.Clone(spec.Raw)}, err
	}
	return evaluateLegacyResponse(table, evidence, a)
}

func evaluateLegacyResponse(table roweval.Table[LegacySelector], evidence tesla.LegacyFDE0Observation, a roweval.Acquired[LegacySelector]) (LegacyEvaluation, error) {
	_, absolute := evidence.AbsoluteOfferCA()
	if a.Template.Quality.Freshness != semreg.FreshnessFresh {
		table.Bindings = nil
		return evaluateLegacy(table, evidence.Raw(), tesla.LegacyWallConnectorResponse, a)
	}
	a.Qualifiers.Features = map[string]bool{"charging": evidence.State() == tesla.LegacyFDE0StateCharging, "absolute-allocation": absolute}
	got, err := evaluateLegacy(table, evidence.Raw(), tesla.LegacyWallConnectorResponse, a)
	if err == nil && got.Native != nil && got.Native.RowID == "fde0.state" &&
		evidence.State() == tesla.LegacyFDE0StatePreCharge {
		connector := semreg.ResourceID(a.Coordinates["connector-resource"])
		role, resolved := a.Roles.Subjects["connector"]
		if resolved && role.ServiceInstance.Validate() == nil && connector.Validate() == nil &&
			a.Template.BindingID != nil && a.Template.Origin.SourceID != nil && a.Template.SourceEpochID != nil && a.Template.DriverGeneration != nil &&
			a.Template.Quality.Qualification == semreg.QualificationQualified &&
			a.Template.Quality.Availability == semreg.AvailabilityAvailable &&
			a.Template.Quality.Validity == semreg.ValidityGood {
			path := semreg.SourcePathRef{BindingID: *a.Template.BindingID, SourceID: *a.Template.Origin.SourceID,
				SourceEpochID: *a.Template.SourceEpochID, DriverGeneration: *a.Template.DriverGeneration}
			if err := path.Validate(); err != nil {
				return got, err
			}
			got.WithdrawalSource = &path
			resource := string(connector)
			got.WithdrawCharging = &semreg.FactKey{PackID: evsePack.ID, PackVersion: evsePack.Version,
				FactID: "evse.status.charging", Dimensions: []semreg.Dimension{
					{ID: "evse.dimension.connector", Value: semreg.Value{Kind: semreg.ValueText, Text: &resource}},
				}}
		}
	}
	return got, err
}

func evaluateLegacy(table roweval.Table[LegacySelector], raw []byte, direction tesla.LegacyDirection, a roweval.Acquired[LegacySelector]) (LegacyEvaluation, error) {
	frame, err := tesla.DecodeTeslaLegacyWallConnectorFrame(raw)
	if err != nil {
		return LegacyEvaluation{Raw: raw}, err
	}
	payload := frame.Payload()
	if a.Selector.Command != frame.Command() || a.Selector.Direction != direction || int(a.Selector.PayloadLength) != len(payload) {
		return LegacyEvaluation{Raw: raw, Evaluation: roweval.Evaluation{Reason: roweval.ReasonNoMatch}}, nil
	}
	a.Descriptors = descriptors[LegacySelector]()
	a.Payload = payload
	got, err := roweval.Evaluate(table, a)
	return LegacyEvaluation{Raw: raw, Evaluation: got}, err
}

func ref(pack semreg.PackRef, id semreg.DefinitionID) semreg.DefinitionRef {
	return semreg.DefinitionRef{Pack: pack, ID: id, Version: "1.0.0"}
}

func decimal(n int64, exp int32) semreg.Decimal {
	if n == 0 {
		return semreg.Decimal{Coefficient: "0"}
	}
	for n%10 == 0 {
		n /= 10
		exp++
	}
	return semreg.Decimal{Coefficient: strconv.FormatInt(n, 10), Exponent10: exp}
}

func affine(num, den int64, exponent string) roweval.Convert {
	return roweval.Convert{Numeric: &roweval.Affine{Num: num, Den: den, ExponentRow: exponent}}
}

func descriptors[S any]() roweval.Descriptors[S] {
	identity := func(n uint64, _ uint16) (uint64, error) { return n, nil }
	bigEndian := func(n uint64, width uint16) (uint64, error) {
		var out uint64
		for i := uint16(0); i < width; i += 8 {
			out = out<<8 | n&0xff
			n >>= 8
		}
		return out, nil
	}
	decode := func(n uint64, _ uint16) (semreg.Decimal, error) { return decimal(int64(n), 0), nil }
	encode := func(d semreg.Decimal, width uint16) (uint64, error) {
		n, err := strconv.ParseUint(d.Coefficient, 10, int(width))
		if err != nil || d.Exponent10 != 0 {
			return 0, fmt.Errorf("invalid unsigned word")
		}
		return n, nil
	}
	return roweval.Descriptors[S]{
		Codecs:     map[string]roweval.Codec{"uint": {Decode: decode, Encode: encode}},
		ByteOrders: map[string]roweval.Order{"big": {Decode: bigEndian, Encode: bigEndian}},
		WordOrders: map[string]roweval.Order{"one": {Decode: identity, Encode: identity}},
		BitOrders:  map[string]roweval.Order{"lsb": {Decode: identity, Encode: identity}},
	}
}

func layout(offset, count uint16, codec string) roweval.Layout {
	return roweval.Layout{BitOffset: offset * 8, Width: count * 8, Codec: codec, ByteOrder: "big", WordOrder: "one", BitOrder: "lsb"}
}

// EvaluateLegacyObservation evaluates one slice of a passive reader observation.
// The observation supplies the connector and source; the caller supplies its
// resolved service role and candidate metadata.
func EvaluateLegacyObservation(obs reader.LegacyObservation, a roweval.Acquired[LegacySelector]) (LegacyEvaluation, error) {
	table := LegacyRows(a.Selector.PayloadLength, a.Template.FreshnessPolicy.PolicyID)
	if obs.Disposition != reader.LegacyAttributed || obs.Connector.Validate() != nil ||
		a.Template.Origin.SourceID == nil || *a.Template.Origin.SourceID != obs.Source {
		table.Bindings = nil
		a.Roles.Subjects = nil
	}
	a.Coordinates = map[string]string{"connector-resource": string(obs.Connector)}
	if obs.Primary != nil && obs.Secondary == nil && bytes.Equal(obs.Wire, obs.Primary.Raw()) {
		return evaluateLegacyRequest(table, *obs.Primary, a)
	}
	if obs.Secondary != nil && obs.Primary == nil && bytes.Equal(obs.Wire, obs.Secondary.Raw()) {
		return evaluateLegacyResponse(table, *obs.Secondary, a)
	}
	return LegacyEvaluation{Raw: bytes.Clone(obs.Wire), Evaluation: roweval.Evaluation{Reason: roweval.ReasonNoMatch}}, nil
}
