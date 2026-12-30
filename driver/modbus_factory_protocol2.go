package driver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
	modbusreg "github.com/Project-Helianthus/helianthus-modbusreg"
	rows "github.com/Project-Helianthus/helianthus-modbusreg/driver/rows/pv"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/storage"
	"github.com/Project-Helianthus/helianthus-modbusreg/growatt"
	"github.com/Project-Helianthus/helianthus-modbusreg/profiles"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/roweval"
)

type protocolIIOptions struct {
	Family string `json:"family"`
	UnitID byte   `json:"unit_id"`
	// Identity stays encoded until the start of the instance, which alone may
	// refuse it.
	Identity  protocolIIIdentityJSON `json:"identity"`
	Freshness semreg.FreshnessPolicy `json:"freshness"`
	Pacing    serialPacing           `json:"pacing"`
}

// protocolIIIdentityJSON is the encoded identity. The options may state it
// twice. It then holds both, which is no observation, and not the later alone.
type protocolIIIdentityJSON []byte

func (j *protocolIIIdentityJSON) UnmarshalJSON(input []byte) error {
	*j = append(*j, input...)
	return nil
}

// protocolIIIdentityOption is an FC03 identity observation that the host
// already holds. The driver sends no request for it. An observed word is a
// pointer, so that a missing one is not read as zero.
type protocolIIIdentityOption struct {
	UnitID   byte                   `json:"unit_id"`
	Function modbusreg.FunctionCode `json:"function"`
	Profile  struct {
		Schema          string    `json:"schema"`
		Family          string    `json:"family"`
		DeviceType      *uint16   `json:"device_type"`
		ModelBuild      []*uint16 `json:"model_build"`
		ProtocolVersion *uint16   `json:"protocol_version"`
	} `json:"profile"`
	Slices []struct {
		Offset uint16    `json:"offset"`
		Words  []*uint16 `json:"words"`
	} `json:"slices"`
}

// identityObservation returns the zero observation, which is no evidence, when
// the options hold no identity.
func (o protocolIIOptions) identityObservation() (growatt.ProtocolIIIdentityObservation, error) {
	if len(o.Identity) == 0 {
		return growatt.ProtocolIIIdentityObservation{}, nil
	}
	var option *protocolIIIdentityOption
	if err := decodeOperand(json.RawMessage(o.Identity), &option); err != nil {
		return growatt.ProtocolIIIdentityObservation{}, fmt.Errorf("protocol_ii.identity: %w", err)
	}
	if err := refuseRepeatedFields(json.NewDecoder(bytes.NewReader(o.Identity))); err != nil {
		return growatt.ProtocolIIIdentityObservation{}, fmt.Errorf("protocol_ii.identity: %w", err)
	}
	if option == nil {
		return growatt.ProtocolIIIdentityObservation{}, nil
	}
	profile := option.Profile
	if len(profile.ModelBuild) != 2 {
		return growatt.ProtocolIIIdentityObservation{}, errors.New("protocol_ii.identity: model_build is not two words")
	}
	tuple, err := observedWords(append([]*uint16{profile.DeviceType, profile.ProtocolVersion}, profile.ModelBuild...))
	if err != nil {
		return growatt.ProtocolIIIdentityObservation{}, err
	}
	input := growatt.ProtocolIIIdentityInput{UnitID: option.UnitID, Function: option.Function, Profile: growatt.ProtocolIIIdentityProfile{
		Schema: profile.Schema, Family: profile.Family, DeviceType: tuple[0], ProtocolVersion: tuple[1], ModelBuild: [2]uint16(tuple[2:]),
	}}
	for _, slice := range option.Slices {
		words, err := observedWords(slice.Words)
		if err != nil {
			return growatt.ProtocolIIIdentityObservation{}, err
		}
		input.Slices = append(input.Slices, growatt.ProtocolIIIdentitySlice{Offset: slice.Offset, Words: words})
	}
	return growatt.DecodeGrowattProtocolIIIdentity(input)
}

// statedProtocolIIIdentity returns the identity of every protocol_ii field in
// the options. A null clears the decoded block with the evidence in it, but
// leaves a block that is no pointer as it is.
func statedProtocolIIIdentity(options json.RawMessage) (protocolIIIdentityJSON, error) {
	var held struct {
		ProtocolII struct {
			Identity protocolIIIdentityJSON `json:"identity"`
		} `json:"protocol_ii"`
	}
	if err := json.Unmarshal(options, &held); err != nil {
		return nil, errors.New("invalid Modbus configuration object")
	}
	return held.ProtocolII.Identity, nil
}

// refuseRepeatedFields reads one JSON value. encoding/json keeps the later of
// two fields with one name and matches names without case, so a contrary
// statement before a matching one would be lost.
func refuseRepeatedFields(decoder *json.Decoder) error {
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	opening, nested := token.(json.Delim)
	if !nested {
		return nil
	}
	var names []string
	for decoder.More() {
		if opening == '{' {
			field, err := decoder.Token()
			if err != nil {
				return err
			}
			name, _ := field.(string)
			if slices.ContainsFunc(names, func(stated string) bool { return strings.EqualFold(stated, name) }) {
				return fmt.Errorf("%q is stated twice", name)
			}
			names = append(names, name)
		}
		if err := refuseRepeatedFields(decoder); err != nil {
			return err
		}
	}
	_, err = decoder.Token()
	return err
}

func observedWords(words []*uint16) ([]uint16, error) {
	out := make([]uint16, len(words))
	for index, word := range words {
		if word == nil {
			return nil, errors.New("protocol_ii.identity: an observed word is missing")
		}
		out[index] = *word
	}
	return out, nil
}

// admit resolves the configured selection against identity.
func (o protocolIIOptions) admit(identity growatt.ProtocolIIIdentityObservation) (growatt.ProtocolIIFC04Applicability, error) {
	entry := profiles.GrowattProtocolIICatalog()
	provider, ok := growatt.LookupProtocolIIProvider([]growatt.ProtocolIICatalogEntry{growatt.ProtocolIICatalogEntry(entry)}, profiles.GrowattProtocolIIRuntimeIdentity)
	if !ok {
		return growatt.ProtocolIIFC04Applicability{}, growatt.ErrGrowattNoAdmissibleProfile
	}
	return provider.Admit(growatt.ProtocolIIAdmissionInput{ConfiguredFamily: o.Family, ConfiguredUnit: o.UnitID, Identity: identity})
}

type resolvedProtocolII struct {
	serial  serialOperand
	options protocolIIOptions
}

func planProtocolII(config semdriver.Config, options protocolIIOptions) (semdriver.InstancePlan, resolvedProtocolII, error) {
	identity, err := statedProtocolIIIdentity(config.Options)
	if err != nil {
		return semdriver.InstancePlan{}, resolvedProtocolII{}, err
	}
	options.Identity = identity
	// The one member cannot carry the three PV policies of a SunSpec endpoint,
	// so an absent one takes their telemetry policy.
	if options.Freshness == (semreg.FreshnessPolicy{}) {
		defaults, _ := defaultPVFreshness(familySunSpec)
		options.Freshness = defaults.Telemetry
	}
	// A host that gets a refused plan opens none of its instances, so the start
	// of this instance judges the identity evidence.
	if _, err := options.admit(growatt.ProtocolIIIdentityObservation{}); err != nil {
		return semdriver.InstancePlan{}, resolvedProtocolII{}, err
	}
	plan, serial, err := planGrowatt(config, growattOptions{UnitID: options.UnitID, Freshness: options.Freshness, Pacing: options.Pacing})
	if err != nil {
		return semdriver.InstancePlan{}, resolvedProtocolII{}, err
	}
	return plan, resolvedProtocolII{serial: serial.serial, options: options}, nil
}

type protocolIIInstance struct {
	instance semdriver.InstanceKey
	config   resolvedProtocolII
	open     func(modbus.RTUProductionConfig) (growattEndpoint, error)

	identity      growatt.ProtocolIIIdentityObservation
	applicability growatt.ProtocolIIFC04Applicability
	receipt       modbus.RTUReadEvidence
	points        *retainedPoints
	serialInstance
}

func (i *protocolIIInstance) Start(ctx context.Context, session semdriver.Session) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.fenced.Load() || i.endpoint != nil || i.poll.Load() != nil {
		return errors.New("the Growatt Protocol II instance has started or been fenced")
	}
	identity, err := resourceIdentity(session, i.instance)
	if err != nil {
		return err
	}
	if i.identity, err = i.config.options.identityObservation(); err != nil {
		return rejectedConfiguration(err)
	}
	if i.applicability, err = i.config.options.admit(i.identity); err != nil {
		return rejectedConfiguration(err)
	}
	serial := i.config.serial
	timing, err := serial.timing()
	if err != nil {
		return err
	}
	port := modbus.RTUProductionConfig{
		Endpoint: string(i.instance),
		Serial: modbus.RTUSerialConfig{Path: serial.SerialPath, Baud: serial.Baud,
			DataBits: 8, Parity: serial.Parity, StopBits: serial.StopBits},
		Timing: timing, ResponseTimeout: serial.ResponseTimeout, Enabled: true, Admission: i,
	}
	i.name, i.dial = "Growatt RS-485", func() (growattEndpoint, error) { return i.open(port) }
	if err := i.openPort(); err != nil {
		return serialOpenFailure(err)
	}
	// The cycles publish through one session, which keeps the native members and
	// the records that are already published.
	publication := &endpointPublicationSession{Session: newRetainedNativeSession(session)}
	i.points = newRetainedPoints(session, map[string]pointWindow{classInverter: bothKinds(i.config.options.Freshness)})
	read := func(ctx context.Context) error { return i.observe(ctx, publication, identity) }
	first := time.Now()
	if err = i.run(ctx, read); err == nil {
		i.every(i.config.options.Pacing.period(), first, read)
		return nil
	}
	i.FenceWithdrawal()
	return errors.Join(transportFailure(err), i.closePort())
}

func (i *protocolIIInstance) AdmitRTURead(request modbus.RTUReadAdmissionRequest) bool {
	return !i.fenced.Load() && request.Endpoint == string(i.instance) && request.UnitID == i.config.options.UnitID &&
		request.Function == modbus.FunctionReadInputRegisters && request.Quantity == modbus.MaxReadRegisters &&
		(request.Offset == 0 || request.Offset == modbus.MaxReadRegisters)
}

func (i *protocolIIInstance) ReadInput(ctx context.Context, unit byte, request modbus.ReadRegistersRequest) (modbus.ReadRegistersResponse, error) {
	response, evidence, err := i.read(ctx, unit, request)
	if err == nil {
		i.receipt = evidence
	}
	return response, err
}

func (i *protocolIIInstance) observe(ctx context.Context, session *endpointPublicationSession, identity semdriver.ResourceIdentity) error {
	observer, err := growatt.NewProtocolIIFC04RTUObserver(i.identity, i.applicability, i)
	if err != nil {
		return err
	}
	telemetry, err := observer.Observe(ctx)
	if err != nil {
		return deviceFailure(err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	registers, err := newProtocolIIRegisters(i.applicability, telemetry)
	if err != nil {
		return err
	}
	registry := session.Native()
	node, err := registry.Node(semdriver.NodeSpec{
		Kind: "native.growatt.protocol_ii.fc04.observation", Local: "inverter", Contract: "modbus.growatt.protocol_ii/v1",
	})
	if err != nil {
		return err
	}
	spec := semdriver.MemberSpec{Local: "registers", Schema: "modbus.growatt.protocol_ii.fc04/v1", Mode: "read", Scope: "diagnostic"}
	if err := registry.ReadMember(node, spec, func(context.Context) ([]byte, error) {
		return json.Marshal(registers)
	}); err != nil {
		return err
	}
	qualification := semdriver.MemberSpec{Local: "qualification", Schema: "modbus.growatt.protocol_ii.qualification/v1", Mode: "read", Scope: "diagnostic"}
	app := i.applicability
	if err := registry.ReadMember(node, qualification, func(context.Context) ([]byte, error) {
		return json.Marshal(struct {
			Family                 string `json:"configured_family"`
			Unit                   byte   `json:"configured_unit"`
			AutomaticQualification string `json:"automatic_qualification"`
			IdentityObserved       bool   `json:"identity_observed"`
		}{app.Family(), app.ExecutionUnit(), app.AutomaticQualification(), app.IdentityEvidence()})
	}); err != nil {
		return err
	}
	if err := i.points.holdProtocolII(telemetry, i.receipt.ReceiptWall); err != nil {
		return err
	}
	return publishProtocolII(ctx, session, identity, i.config.options.Freshness, telemetry, i.receipt)
}

// The validity of a register point. The register map states no sentinel, so a
// zero is a valid value.
const (
	// protocolIIValid marks a point that the decoder gives a typed value. The
	// decoder checks no documented range.
	protocolIIValid = "valid"
	// protocolIIInvalid marks a documented code whose word is not in its list.
	protocolIIInvalid = "invalid"
	// protocolIIUnknown marks a named word or a set bit without a typed value.
	protocolIIUnknown = "unknown"
	// protocolIIAbsent marks a word that no row of the configured family types.
	protocolIIAbsent = "absent"
)

// protocolIIRegisters is the raw FC04 image with the native points in it.
type protocolIIRegisters struct {
	growatt.ProtocolIIFC04Slice
	Points []protocolIIRegisterPoint `json:"points"`
}

// protocolIIRegisterPoint is one reading, code, bit or untyped word. Value is
// the native integer times Scale, in Unit.
type protocolIIRegisterPoint struct {
	Offset   uint16   `json:"offset"`
	Width    uint16   `json:"width"`
	Bit      *uint8   `json:"bit,omitempty"`
	Name     string   `json:"name,omitempty"`
	Unit     string   `json:"unit,omitempty"`
	Scale    *float64 `json:"scale,omitempty"`
	Value    *float64 `json:"value,omitempty"`
	Code     string   `json:"code,omitempty"`
	Set      *bool    `json:"set,omitempty"`
	Raw      *uint16  `json:"raw,omitempty"`
	Validity string   `json:"validity"`
}

func newProtocolIIRegisters(app growatt.ProtocolIIFC04Applicability, telemetry growatt.ProtocolIIFC04Telemetry) (protocolIIRegisters, error) {
	out := protocolIIRegisters{ProtocolIIFC04Slice: telemetry.RawSlice()}
	// The decoder gives a scaled value without its scale. An image that holds a
	// one in every point decodes to the scales, and to each documented code.
	ones := telemetry.RawSlice()
	for offset := range ones.Words {
		ones.Words[offset] = 1
	}
	for _, reading := range telemetry.Readings {
		if reading.Width == 2 {
			ones.Words[reading.Offset] = 0
		}
	}
	unit, err := growatt.DecodeGrowattProtocolIIFC04Telemetry(growatt.ProtocolIIIdentityObservation{}, app, ones)
	if err != nil {
		return protocolIIRegisters{}, err
	}
	scales := make(map[uint16]float64, len(unit.Readings))
	for _, reading := range unit.Readings {
		scales[reading.Offset] = reading.Value
	}
	codes := make(map[uint16]string, len(unit.Codes))
	for _, code := range unit.Codes {
		codes[code.Offset] = code.Name
	}
	for _, reading := range telemetry.Readings {
		scale := scales[reading.Offset]
		out.Points = append(out.Points, protocolIIRegisterPoint{Offset: reading.Offset, Width: reading.Width, Name: reading.Name,
			Unit: reading.Unit, Scale: &scale, Value: &reading.Value, Validity: protocolIIValid})
	}
	for _, code := range telemetry.Codes {
		out.Points = append(out.Points, protocolIIRegisterPoint{Offset: code.Offset, Width: 1, Name: code.Name, Code: code.Code, Raw: &code.Raw, Validity: protocolIIValid})
	}
	for _, flag := range telemetry.Flags {
		out.Points = append(out.Points, protocolIIRegisterPoint{Offset: flag.Offset, Width: 1, Bit: &flag.Bit, Name: flag.Name, Set: &flag.Set, Validity: protocolIIValid})
	}
	set := true
	for _, bit := range telemetry.RawBits {
		out.Points = append(out.Points, protocolIIRegisterPoint{Offset: bit.Offset, Width: 1, Bit: &bit.Bit, Set: &set, Raw: &bit.Word, Validity: protocolIIUnknown})
	}
	for _, word := range telemetry.NamedRaw {
		point := protocolIIRegisterPoint{Offset: word.Offset, Width: 1, Name: word.Name, Raw: &word.Word, Validity: protocolIIUnknown}
		if word.Name == "" {
			point.Validity = protocolIIAbsent
			if name, documented := codes[word.Offset]; documented {
				point.Name, point.Validity = name, protocolIIInvalid
			}
		}
		out.Points = append(out.Points, point)
	}
	slices.SortStableFunc(out.Points, func(a, b protocolIIRegisterPoint) int { return int(a.Offset) - int(b.Offset) })
	return out, nil
}

func publishProtocolII(ctx context.Context, session *endpointPublicationSession, identity semdriver.ResourceIdentity, freshness semreg.FreshnessPolicy, telemetry growatt.ProtocolIIFC04Telemetry, receipt modbus.RTUReadEvidence) error {
	table, payload, err := rows.ProtocolIIRows(telemetry, freshness.PolicyID)
	if err != nil {
		return err
	}
	stamp, err := session.Prepare(nil)
	if err != nil {
		return err
	}
	evidence := sunSpecEvidence("evidence.growatt.protocol_ii.fc04", string(payload))
	evidence.Contract = "modbus.growatt.protocol_ii/v1"
	template := tcpFactTemplate(stamp, evidence, storage.Receipt{
		Wall: receipt.ReceiptWall, Mono: receipt.ReceivedAt, ClockEpoch: receipt.ClockEpoch,
	})
	template.FreshnessPolicy = freshness
	template.Quality.Reasons = []semreg.DefinitionID{}
	graph := tcpPublicationGraph{protocol: "modbus.rtu", family: "growatt-protocol-ii", profile: profiles.GrowattProtocolIIRuntimeIdentity,
		registry: sunSpecEvidence("registry.growatt.protocol_ii", profiles.GrowattProtocolIICatalog().Schema)}
	graph.registry.Contract = evidence.Contract
	if err := fillProtocolIIGraph(&graph, identity, table, payload, template); err != nil {
		return err
	}
	stated := graph.relations(stamp, protocolIITopology(graph))
	cut, err := session.captureRelations(ctx, stamp.AssetID, stated)
	if err != nil {
		return err
	}
	batch, err := session.Session.Prepare(func(batch *semreg.PublicationBatch) {
		graph.fillBatch(batch, stamp, template.Origin, existingTCPResources(cut.SemanticCut))
		// A later cycle states the source as the first one did.
		if session.source.SourceID != "" {
			batch.SourceUpserts[0] = session.source
		}
		session.updateGraph(batch)
		session.withdrawUnstated(batch)
		// The options configure no array, so an array relation is not this
		// endpoint's to end.
		cut.state(batch, stated)
	})
	if err != nil {
		return err
	}
	tx, err := session.Publisher().Begin(ctx)
	if err != nil {
		return err
	}
	if err := tx.Stage(batch); err != nil {
		return errors.Join(err, tx.Abort(ctx))
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	session.source = batch.SourceUpserts[0]
	session.rememberGraph(batch)
	for _, id := range batch.FactWithdrawals {
		delete(session.facts, id)
	}
	return nil
}

// withdrawUnstated withdraws each value of the former reading that this one no
// longer states. The run state of an inverter is either its operating status or
// its fault.
func (s *endpointPublicationSession) withdrawUnstated(batch *semreg.PublicationBatch) {
	stated := make(map[semreg.CandidateID]bool, len(batch.FactUpserts))
	for _, fact := range batch.FactUpserts {
		stated[fact.CandidateID] = true
	}
	for id := range s.facts {
		if !stated[id] {
			batch.FactWithdrawals = append(batch.FactWithdrawals, id)
		}
	}
	slices.Sort(batch.FactWithdrawals)
}

func fillProtocolIIGraph(graph *tcpPublicationGraph, identity semdriver.ResourceIdentity, table roweval.Table[rows.ProtocolIISelector], payload []byte, template semreg.FactCandidate) error {
	scope := identity.Scope()
	nodes := map[semdriver.AnchorKey]semdriver.NodeRef{}
	alloc := func(kind semreg.DefinitionID, slot string, parent semreg.ResourceID) (semdriver.NodeRef, error) {
		anchor := semdriver.AnchorKey{Slot: slot, Parent: parent}
		if ref, ok := nodes[anchor]; ok {
			return ref, nil
		}
		key := semdriver.NodeKey{Installation: scope.Installation, Driver: scope.Driver, Instance: scope.Instance, Kind: kind, Anchor: anchor}
		id, err := identity.Allocate(key)
		if err != nil {
			return semdriver.NodeRef{}, err
		}
		ref := semdriver.NodeRef{Bridge: scope.Bridge, ID: id}
		nodes[anchor] = ref
		graph.nodes = append(graph.nodes, tcpPublicationNode{key, ref})
		return ref, nil
	}
	inverter, err := alloc("resource.inverter", "inverter", "")
	if err != nil {
		return err
	}
	nativeByID := make(map[string]roweval.NativeRow[rows.ProtocolIISelector], len(table.Native))
	for _, native := range table.Native {
		nativeByID[native.ID] = native
	}
	descriptors := rows.RegisterReadDescriptors[rows.ProtocolIISelector]()
	catalog := publicationRowDefinitions(table.Bindings)
	for _, binding := range table.Bindings {
		native := nativeByID[binding.NativeID]
		node := inverter
		switch binding.SubjectRole {
		case "system":
			node, err = alloc("resource.pv_system", "system", "")
		case "input":
			node, err = alloc("resource.dc_input", fmt.Sprintf("input-%d", native.At.Input), inverter.ID)
		case "phase":
			node, err = alloc("resource.phase", fmt.Sprintf("phase-%d", 1+(native.At.WordOffset-38)/4), inverter.ID)
		}
		if err != nil {
			return err
		}
		role := binding.SubjectRole
		template.CandidateID = semreg.CandidateID("candidate:protocol-ii:" + native.ID)
		roles := roweval.Roles{Catalog: catalog, Subjects: map[string]roweval.RoleBinding{
			role: {ServiceInstance: semreg.ServiceInstanceID(fmt.Sprintf("service.%s.pv.dimension.%s", node.ID, role))},
		}}
		out, err := roweval.Evaluate(table, roweval.Acquired[rows.ProtocolIISelector]{
			Selector: native.At, Payload: payload, Descriptors: descriptors, Roles: roles, Template: template,
			Coordinates: map[string]string{role + "-resource": string(node.ID)},
		})
		if err != nil {
			return err
		}
		if out.Candidate != nil {
			graph.facts = append(graph.facts, tcpPublicationFact{node.ID, *out.Candidate})
		}
	}
	return nil
}
