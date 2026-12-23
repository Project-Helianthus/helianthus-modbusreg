package reader

import (
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"
	"time"

	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
)

var evseRefPack = semreg.PackRef{ID: "helianthus.pack.evse", Version: "1.0.0"}

func defRef(id semreg.DefinitionID) semreg.DefinitionRef {
	return semreg.DefinitionRef{Pack: evseRefPack, ID: id, Version: "1.0.0"}
}

// ChargerPublication is the identity a host supplies for one configured charger.
// The dimension values are the configured subject labels; none is taken from
// an asset identifier, an index, a role string or an address.
type ChargerPublication struct {
	Asset      semreg.AssetID
	Source     semreg.SourceID
	Epoch      semreg.SourceEpochID
	Generation uint64
	// ClockEpoch identifies the reader's own clock: an evaluation is stamped
	// with it and with the reader's clock at that instant. It must not be the
	// epoch of the endpoint's receipts, which each record carries itself.
	ClockEpoch semreg.ClockEpochID
	EVSE       string
	Connector  string
	Policy     semreg.FreshnessPolicy
	// Graph is the configured station, EVSE, connectors and meter. A zero
	// Graph states no resource or relation.
	Graph             GraphConfig
	stationResource   semreg.ResourceID
	evseResource      semreg.ResourceID
	connectorResource semreg.ResourceID
	// FirstIncarnation selects the identifiers the gateway minted for the first
	// admission of an asset and source: the binding from the asset and the
	// source, the service and the capability from the asset and their
	// definition, the candidate from the asset, the binding and the element, and
	// the origin from the candidate. A successor incarnation leaves it unset and
	// scopes every identifier by its epoch and generation.
	FirstIncarnation bool
	// SourceStartedAt is the managed session stamp on the first source publication.
	SourceStartedAt semreg.TimePoint
}

// Capability binds one read or setter capability to the service the pack names.
type Capability struct {
	Capability semreg.DefinitionID
	Service    semreg.DefinitionID
}

// The read bindings of the five subjects. The charger's five observations give
// the EVSE and the connector facts; the phase, session and meter bindings apply
// only where a subject exists for them.
var (
	ReadEVSE      = Capability{"evse.capability.read.evse", "evse.service.evse"}
	ReadConnector = Capability{"evse.capability.read.connector", "evse.service.connector"}
	ReadPhase     = Capability{"evse.capability.read.phase", "evse.service.phase"}
	ReadSession   = Capability{"evse.capability.read.session", "evse.service.session"}
	ReadMeter     = Capability{"evse.capability.read.meter", "evse.service.meter"}
	SetAllocated  = Capability{"evse.capability.set_allocated_current", "evse.service.connector"}
	SetSupply     = Capability{"evse.capability.set_supply", "evse.service.evse"}
	// SetAllocatedWithExpiry is the set of an allocated current with its end.
	SetAllocatedWithExpiry = Capability{"evse.capability.set_allocated_current_with_expiry", "evse.service.connector"}
)

// Capabilities lists the read capabilities published for a charger.
func Capabilities(meter bool) []Capability {
	out := []Capability{ReadEVSE, ReadConnector}
	if meter {
		out = append(out, ReadMeter)
	}
	return out
}

func digestOf(parts ...string) semreg.Digest {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return semreg.Digest("sha256:" + hex.EncodeToString(sum[:]))
}

func opaque(prefix string, parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return prefix + ":" + hex.EncodeToString(sum[:16])
}

func (p ChargerPublication) scope() []string {
	return []string{string(p.Asset), string(p.Source), string(p.Epoch), strconv.FormatUint(p.Generation, 10)}
}

func (p ChargerPublication) bindingID() semreg.NativeBindingID {
	if p.FirstIncarnation {
		return semreg.NativeBindingID(opaque("binding:tesla-wc3", string(p.Asset), string(p.Source)))
	}
	return semreg.NativeBindingID(opaque("binding:tesla-wc3", p.scope()...))
}

// scoped is the identifier material of a service or a capability: the first
// incarnation keeps the asset and the definition only.
func (p ChargerPublication) scoped(definition semreg.DefinitionID) []string {
	if p.FirstIncarnation {
		return []string{string(p.Asset), string(definition)}
	}
	return append(p.scope(), string(definition))
}

func (p ChargerPublication) uint64(n uint64) semreg.Uint64 {
	return semreg.Uint64(strconv.FormatUint(n, 10))
}

func wall(t time.Time) semreg.TimePoint {
	return semreg.TimePoint{UnixNanoseconds: semreg.Int64(strconv.FormatInt(t.UTC().UnixNano(), 10)), ClockID: "wall.utc", UncertaintyNS: "0"}
}

func (p ChargerPublication) wall(t time.Time) semreg.TimePoint {
	point := wall(t)
	if p.SourceStartedAt.ClockID != "" {
		point.ClockID = "clock.utc"
	}
	return point
}

func (p ChargerPublication) mono(epoch semreg.ClockEpochID, d time.Duration) semreg.MonotonicPoint {
	return semreg.MonotonicPoint{ClockEpochID: epoch, Nanoseconds: semreg.Uint64(strconv.FormatInt(d.Nanoseconds(), 10))}
}

// receiptEpoch is the clock epoch of a record's own receipt; a receipt that
// names none is stamped with the reader's own epoch.
func (p ChargerPublication) receiptEpoch(r Receipt) semreg.ClockEpochID {
	if r.ClockEpoch == "" {
		return p.ClockEpoch
	}
	return semreg.ClockEpochID(r.ClockEpoch)
}

func (p ChargerPublication) subject(role Role) (semreg.DefinitionID, string) {
	if role == roleStation {
		return "evse.dimension.asset", string(p.stationResource)
	}
	if role == RoleConnector {
		if p.connectorResource != "" {
			return "evse.dimension.connector", string(p.connectorResource)
		}
		return "evse.dimension.connector", p.Connector
	}
	if p.evseResource != "" {
		return "evse.dimension.evse", string(p.evseResource)
	}
	return "evse.dimension.evse", p.EVSE
}

func (p ChargerPublication) factKey(element string, role Role) semreg.FactKey {
	dim, label := p.subject(role)
	text := label
	return semreg.FactKey{PackID: evseRefPack.ID, PackVersion: evseRefPack.Version, FactID: semreg.DefinitionID(element),
		Dimensions: []semreg.Dimension{{ID: dim, Value: semreg.Value{Kind: semreg.ValueText, Text: &text}}}}
}

func (p ChargerPublication) candidateID(element string, role Role) semreg.CandidateID {
	if p.FirstIncarnation {
		return semreg.CandidateID(opaque("candidate:tesla-wc3", string(p.Asset), string(p.bindingID()), element))
	}
	_, label := p.subject(role)
	return semreg.CandidateID(opaque("candidate:tesla-wc3", append(p.scope(), element, label)...))
}

func (p ChargerPublication) originID(candidate semreg.CandidateID, revision uint64) semreg.OriginID {
	if p.FirstIncarnation {
		return semreg.OriginID("origin:tesla-wc3:" + strings.TrimPrefix(string(candidate), "candidate:tesla-wc3:"))
	}
	return semreg.OriginID(opaque("origin:tesla-wc3", string(candidate), strconv.FormatUint(revision, 10)))
}

func (p ChargerPublication) evidence(kind semreg.DefinitionID, parts ...string) semreg.EvidenceRef {
	return semreg.EvidenceRef{Owner: evseRefPack.ID, Kind: kind, Digest: digestOf(parts...), Contract: semreg.ContractKernelV1,
		Access: semreg.EvidenceAccessAuthorized, Redaction: semreg.RedactionMetadataOnly}
}

func evidenceKind(f Fact) semreg.DefinitionID {
	if f.Role == roleStation {
		return "native.tesla.wc3.lifetime_statistics"
	}
	if f.Element == ElementConnection || f.Element == ElementTotalActivePower {
		return "native.tesla.wc3.vitals"
	}
	if f.Element == ElementConfiguredCurrent {
		return "native.tesla.wc3.current_limit.persistent"
	}
	return "native.tesla.wc3.current_limit.provisional"
}

func (p ChargerPublication) value(f Fact) semreg.Value {
	switch {
	case f.Role == roleStation:
		return semreg.Value{Kind: semreg.ValueQuantity, Quantity: &semreg.Quantity{Number: f.joules, Unit: "unit.joule"}}
	case f.Element == ElementTotalActivePower:
		return semreg.Value{Kind: semreg.ValueQuantity, Quantity: &semreg.Quantity{Number: f.watts, Unit: "unit.watt"}}
	case f.Element == ElementAllocatedExpiry:
		tp := p.wall(f.Time)
		return semreg.Value{Kind: semreg.ValueTime, Time: &tp}
	case f.Symbol != "":
		return symbolValue(f.Symbol)
	}
	// A nonzero coefficient has no trailing zero: each power of ten moves to the
	// exponent without rounding, and zero stays at exponent zero.
	number := semreg.Decimal{Coefficient: strconv.FormatUint(uint64(f.Amps), 10)}
	for number.Coefficient != "0" && strings.HasSuffix(number.Coefficient, "0") {
		number.Coefficient = strings.TrimSuffix(number.Coefficient, "0")
		number.Exponent10++
	}
	return semreg.Value{Kind: semreg.ValueQuantity, Quantity: &semreg.Quantity{Number: number, Unit: "unit.ampere"}}
}

func (p ChargerPublication) candidate(f Fact, evaluated At, revision uint64) semreg.FactCandidate {
	binding, epoch, generation := p.bindingID(), p.Epoch, p.uint64(p.Generation)
	source := p.Source
	ev := p.evidence(evidenceKind(f), string(p.Asset), f.Element, strconv.FormatUint(f.Receipt.Lifecycle, 10), strconv.FormatUint(f.Receipt.Generation, 10), strconv.FormatUint(f.Receipt.RequestID, 10))
	key := p.factKey(f.Element, f.Role)
	id := p.candidateID(f.Element, f.Role)
	quality := semreg.Quality{Assertion: semreg.AssertionObserved, Qualification: semreg.QualificationQualified, Promotion: semreg.PromotionPromoted,
		Validity: semreg.ValidityGood, Availability: semreg.AvailabilityAvailable, Freshness: semreg.FreshnessFresh, Reasons: []semreg.DefinitionID{}}
	v := p.value(f)
	value := &v
	return semreg.FactCandidate{
		CandidateID: id, Key: key, Value: value, Quality: quality,
		Times: semreg.Times{ReceivedAt: p.wall(f.Receipt.Wall), ReceiptMonotonic: p.mono(p.receiptEpoch(f.Receipt), f.Receipt.Mono),
			EvaluatedAt: p.wall(evaluated.Wall), EvaluateMonotonic: p.mono(p.ClockEpoch, evaluated.Mono)},
		FreshnessPolicy: p.Policy, BindingID: &binding, SourceEpochID: &epoch, DriverGeneration: &generation,
		Origin: semreg.OriginRef{OriginID: p.originID(id, revision), Kind: semreg.OriginNativeObservation,
			SourceID: &source, SourceEpochID: &epoch, BindingID: &binding, Evidence: []semreg.EvidenceRef{ev}},
		Evidence: []semreg.EvidenceRef{ev}, Revision: p.uint64(revision),
	}
}

// constraints are the values a capability states. The EVSE pack admits the
// supply capability only with one observation of evse.status.supply, and the
// capability is published before any readback: it states charging_enabled. The
// state of the charger is the fact, never this constraint. The set with an expiry
// needs one of evse.limit.allocated_current in the same way: it states the
// minimum limit of 6 A, which admits and refuses no request.
func constraints(c Capability) []semreg.TypedField {
	switch c {
	case SetSupply:
		return []semreg.TypedField{{ID: ElementSupply, Value: symbolValue(SymbolSupplyChargingEnabled)}}
	case SetAllocatedWithExpiry:
		return []semreg.TypedField{{ID: ElementAllocatedCurrent, Value: semreg.Value{Kind: semreg.ValueQuantity,
			Quantity: &semreg.Quantity{Number: semreg.Decimal{Coefficient: "6"}, Unit: "unit.ampere"}}}}
	}
	return []semreg.TypedField{}
}

func symbolValue(symbol string) semreg.Value {
	i := strings.LastIndex(symbol, ".")
	return semreg.Value{Kind: semreg.ValueSymbol, Symbol: &semreg.Symbol{Namespace: semreg.DefinitionID(symbol[:i]), Token: symbol[i+1:], Known: true}}
}

// versionToken turns a build label into the lower-case token a definition
// identifier allows: every run of other characters becomes one underscore.
func versionToken(label string) string {
	var out []byte
	for _, c := range []byte(strings.ToLower(strings.TrimSpace(label))) {
		switch {
		case c >= 'a' && c <= 'z' || c >= '0' && c <= '9':
			out = append(out, c)
		case len(out) > 0 && out[len(out)-1] != '_':
			out = append(out, '_')
		}
	}
	return strings.TrimSuffix(string(out), "_")
}

func (p ChargerPublication) binding(version string, node byte, endpoint string) semreg.NativeBinding {
	return semreg.NativeBinding{BindingID: p.bindingID(), AssetID: p.Asset, SourceID: p.Source, SourceEpochID: p.Epoch,
		DriverGeneration: p.uint64(p.Generation),
		NativeResource:   p.evidence(semreg.DefinitionID("registry.tesla.wc3_"+versionToken(version)), endpoint, version, strconv.Itoa(int(node))),
		State:            semreg.BindingCurrent, Revision: "1"}
}

func (p ChargerPublication) sourceDescriptor(binding semreg.NativeBinding, version string) semreg.SourceDescriptor {
	label := strings.TrimPrefix(versionToken(version), "wc3_")
	return semreg.SourceDescriptor{
		SourceID: p.Source, SourceEpochID: p.Epoch,
		ProtocolID: "modbus_fc100", ProfileID: semreg.DefinitionID("tesla.wc3." + label + ".current_limit"), ProfileVersion: semreg.VersionLabel(strings.ReplaceAll(label, "_", ".")),
		RegistryEvidence: binding.NativeResource, StartedAt: p.SourceStartedAt, State: semreg.SourceCurrent, Revision: "1",
	}
}

func (p ChargerPublication) service(service semreg.DefinitionID) semreg.ServiceInstance {
	var resource semreg.ResourceID
	switch service {
	case ReadEVSE.Service:
		resource = p.evseResource
	case ReadConnector.Service:
		resource = p.connectorResource
	case "evse.service.station":
		resource = p.stationResource
	}
	var target *semreg.ResourceID
	if resource != "" {
		target = &resource
	}
	return semreg.ServiceInstance{
		Resource:   target,
		InstanceID: semreg.ServiceInstanceID(opaque("service:tesla-wc3", p.scoped(service)...)),
		AssetID:    p.Asset, Definition: defRef(service), BindingID: p.bindingID(), SourceEpochID: p.Epoch,
		DriverGeneration: p.uint64(p.Generation), Qualification: semreg.QualificationQualified, Availability: semreg.AvailabilityAvailable, Revision: "1",
	}
}

func (p ChargerPublication) capability(c Capability, service semreg.ServiceInstanceID) semreg.CapabilityInstance {
	return semreg.CapabilityInstance{
		InstanceID: semreg.CapabilityInstanceID(opaque("capability:tesla-wc3", p.scoped(c.Capability)...)),
		AssetID:    p.Asset, ServiceInstance: service, Definition: defRef(c.Capability), BindingID: p.bindingID(), SourceEpochID: p.Epoch,
		DriverGeneration: p.uint64(p.Generation), Qualification: semreg.QualificationQualified, Availability: semreg.AvailabilityAvailable,
		Constraints:        constraints(c),
		ActivationEvidence: []semreg.EvidenceRef{p.evidence("native.tesla.wc3.capability", string(p.Asset), string(c.Capability))},
		Revision:           "1",
	}
}
