package driver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
	rows "github.com/Project-Helianthus/helianthus-modbusreg/driver/rows/pv"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/storage"
	"github.com/Project-Helianthus/helianthus-modbusreg/growatt"
	"github.com/Project-Helianthus/helianthus-modbusreg/profiles"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/roweval"
)

type protocolIIOptions struct {
	Family    string                 `json:"family"`
	UnitID    byte                   `json:"unit_id"`
	Freshness semreg.FreshnessPolicy `json:"freshness"`
}

type resolvedProtocolII struct {
	serial        serialOperand
	options       protocolIIOptions
	applicability growatt.ProtocolIIFC04Applicability
}

func planProtocolII(config semdriver.Config, options protocolIIOptions) (semdriver.InstancePlan, resolvedProtocolII, error) {
	// The one member cannot carry the three PV policies of a SunSpec endpoint,
	// so an absent one takes their telemetry policy.
	if options.Freshness == (semreg.FreshnessPolicy{}) {
		defaults, _ := defaultPVFreshness(familySunSpec)
		options.Freshness = defaults.Telemetry
	}
	entry := profiles.GrowattProtocolIICatalog()
	provider, ok := growatt.LookupProtocolIIProvider([]growatt.ProtocolIICatalogEntry{growatt.ProtocolIICatalogEntry(entry)}, profiles.GrowattProtocolIIRuntimeIdentity)
	if !ok {
		return semdriver.InstancePlan{}, resolvedProtocolII{}, growatt.ErrGrowattNoAdmissibleProfile
	}
	applicability, err := provider.Admit(growatt.ProtocolIIAdmissionInput{ConfiguredFamily: options.Family, ConfiguredUnit: options.UnitID})
	if err != nil {
		return semdriver.InstancePlan{}, resolvedProtocolII{}, err
	}
	plan, serial, err := planGrowatt(config, growattOptions{UnitID: options.UnitID, Freshness: options.Freshness})
	if err != nil {
		return semdriver.InstancePlan{}, resolvedProtocolII{}, err
	}
	return plan, resolvedProtocolII{serial: serial.serial, options: options, applicability: applicability}, nil
}

type protocolIIInstance struct {
	instance semdriver.InstanceKey
	config   resolvedProtocolII
	open     func(modbus.RTUProductionConfig) (growattEndpoint, error)

	fenced   atomic.Bool
	mu       sync.Mutex
	endpoint growattEndpoint
	closeErr error
	receipt  modbus.RTUReadEvidence
}

func (i *protocolIIInstance) Start(ctx context.Context, session semdriver.Session) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.fenced.Load() || i.endpoint != nil {
		return errors.New("the Growatt Protocol II instance has started or been fenced")
	}
	identity, err := resourceIdentity(session, i.instance)
	if err != nil {
		return err
	}
	serial := i.config.serial
	timing, err := serial.timing()
	if err != nil {
		return err
	}
	endpoint, err := i.open(modbus.RTUProductionConfig{
		Endpoint: string(i.instance),
		Serial: modbus.RTUSerialConfig{Path: serial.SerialPath, Baud: serial.Baud,
			DataBits: 8, Parity: serial.Parity, StopBits: serial.StopBits},
		Timing: timing, ResponseTimeout: serial.ResponseTimeout, Enabled: true, Admission: i,
	})
	if err != nil {
		return serialOpenFailure(growattEndpointError(err))
	}
	// A failed open can return a nil endpoint inside a non-nil interface.
	i.endpoint = endpoint
	err = i.observe(ctx, session, identity)
	if err == nil {
		return nil
	}
	i.FenceWithdrawal()
	return errors.Join(transportFailure(err), i.closeEndpoint())
}

func (i *protocolIIInstance) FenceWithdrawal() { i.fenced.Store(true) }

func (i *protocolIIInstance) Stop(_ context.Context) semdriver.CloseReport {
	i.FenceWithdrawal()
	i.mu.Lock()
	defer i.mu.Unlock()
	err := i.closeEndpoint()
	return semdriver.CloseReport{Confirmed: err == nil, Err: err}
}

func (i *protocolIIInstance) closeEndpoint() error {
	if i.endpoint != nil {
		i.closeErr = growattEndpointError(i.endpoint.Close())
		i.endpoint = nil
	}
	return i.closeErr
}

func (i *protocolIIInstance) AdmitRTURead(request modbus.RTUReadAdmissionRequest) bool {
	return !i.fenced.Load() && request.Endpoint == string(i.instance) && request.UnitID == i.config.options.UnitID &&
		request.Function == modbus.FunctionReadInputRegisters && request.Quantity == modbus.MaxReadRegisters &&
		(request.Offset == 0 || request.Offset == modbus.MaxReadRegisters)
}

func (i *protocolIIInstance) ReadInput(ctx context.Context, unit byte, request modbus.ReadRegistersRequest) (modbus.ReadRegistersResponse, error) {
	response, evidence, err := i.endpoint.Read(ctx, unit, request)
	if err == nil {
		i.receipt = evidence
	}
	return response, err
}

func (i *protocolIIInstance) observe(ctx context.Context, session semdriver.Session, identity semdriver.ResourceIdentity) error {
	observer, err := growatt.NewProtocolIIFC04RTUObserver(growatt.ProtocolIIIdentityObservation{}, i.config.applicability, i)
	if err != nil {
		return err
	}
	telemetry, err := observer.Observe(ctx)
	if err != nil {
		return deviceFailure(err)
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
		return json.Marshal(telemetry.RawSlice())
	}); err != nil {
		return err
	}
	qualification := semdriver.MemberSpec{Local: "qualification", Schema: "modbus.growatt.protocol_ii.qualification/v1", Mode: "read", Scope: "diagnostic"}
	app := i.config.applicability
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
	return publishProtocolII(ctx, session, identity, i.config.options.Freshness, telemetry, i.receipt)
}

func publishProtocolII(ctx context.Context, session semdriver.Session, identity semdriver.ResourceIdentity, freshness semreg.FreshnessPolicy, telemetry growatt.ProtocolIIFC04Telemetry, receipt modbus.RTUReadEvidence) error {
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
	cut, err := session.SemanticInput().Capture(ctx, semdriver.Filter{})
	if err != nil {
		return err
	}
	batch, err := session.Prepare(func(batch *semreg.PublicationBatch) {
		graph.fillBatch(batch, stamp, template.Origin, existingTCPResources(cut))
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
	return tx.Commit(ctx)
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
