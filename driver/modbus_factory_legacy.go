package driver

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync/atomic"
	"time"

	"github.com/Project-Helianthus/helianthus-modbus/session"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/evse/reader"
	rows "github.com/Project-Helianthus/helianthus-modbusreg/driver/rows/evse"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/storage"
	"github.com/Project-Helianthus/helianthus-modbusreg/sunspec"
	"github.com/Project-Helianthus/helianthus-modbusreg/tesla"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/roweval"
)

type legacyOptions struct {
	Compatibility tesla.LegacyWallConnectorCompatibility `json:"compatibility"`
	Binding       *legacyBindingOptions                  `json:"binding"`
	Freshness     semreg.FreshnessPolicy                 `json:"freshness"`
}

type legacyBindingOptions struct {
	EVSEID      semreg.ResourceID `json:"evse_id"`
	ConnectorID semreg.ResourceID `json:"connector_id"`
	PrimaryID   *uint16           `json:"primary_id"`
	SecondaryID *uint16           `json:"secondary_id"`
}

type resolvedLegacy struct {
	path      string
	profile   tesla.LegacyWallConnectorProfile
	binding   *reader.LegacyBinding
	freshness semreg.FreshnessPolicy
}

func planLegacy(config semdriver.Config, options legacyOptions) (semdriver.InstancePlan, resolvedLegacy, error) {
	var transport struct {
		SerialPath string `json:"serial_path"`
	}
	if err := decodeOperand(config.Transport, &transport); err != nil {
		return semdriver.InstancePlan{}, resolvedLegacy{}, err
	}
	profile, err := tesla.NewLegacyWallConnectorProfile(tesla.LegacyWallConnectorProfileConfig{Enabled: true, Compatibility: options.Compatibility})
	if err != nil {
		return semdriver.InstancePlan{}, resolvedLegacy{}, err
	}
	var binding *reader.LegacyBinding
	if input := options.Binding; input != nil {
		if input.EVSEID.Validate() != nil || input.ConnectorID.Validate() != nil || input.EVSEID == input.ConnectorID ||
			input.PrimaryID == nil || input.SecondaryID == nil || *input.PrimaryID == *input.SecondaryID {
			return semdriver.InstancePlan{}, resolvedLegacy{}, errors.New("legacy Wall Connector binding requires distinct EVSE and connector resources and both routing IDs")
		}
		if err := options.Freshness.Validate(); err != nil {
			return semdriver.InstancePlan{}, resolvedLegacy{}, err
		}
		binding = &reader.LegacyBinding{EVSE: input.EVSEID, Connector: input.ConnectorID, PrimaryID: *input.PrimaryID, SecondaryID: *input.SecondaryID}
	}
	plan := semdriver.InstancePlan{Driver: modbusKind, Instance: semdriver.InstanceKey(config.Instance), Transports: []semdriver.TransportClaim{{
		Provider: "helianthus-modbus", ConfigKey: transport.SerialPath, AccessDomain: "serial", Share: semdriver.ShareExclusive,
	}}, RetryPolicy: startRetry(0, 0)}
	return plan, resolvedLegacy{path: transport.SerialPath, profile: profile, binding: binding, freshness: options.Freshness}, plan.Validate()
}

type legacyInstance struct {
	config     resolvedLegacy
	open       func(string, uint32) (session.ByteSource, error)
	monitor    atomic.Pointer[reader.LegacyMonitor]
	fenced     atomic.Bool
	publishErr atomic.Pointer[string]
	// lost closes when the receive-only source ends while the instance runs.
	lost chan struct{}
}

var (
	_ semdriver.TerminalFailureSource       = (*legacyInstance)(nil)
	_ semdriver.TerminalFailureDetailSource = (*legacyInstance)(nil)
)

func newLegacyInstance(config resolvedLegacy) *legacyInstance {
	return &legacyInstance{config: config, lost: make(chan struct{})}
}

// TerminalFailure closes when the source was lost after it had opened.
func (i *legacyInstance) TerminalFailure() <-chan struct{} { return i.lost }

// TerminalFailureDetail describes the lost source.
func (*legacyInstance) TerminalFailureDetail() semdriver.FailureDetail {
	return semdriver.FailureDetail{Class: semdriver.FailureTransportClosed, Cause: causeSerialLost}
}

func (i *legacyInstance) Start(ctx context.Context, session semdriver.Session) error {
	if i.fenced.Load() || i.monitor.Load() != nil {
		return errors.New("the legacy Wall Connector instance has started or been fenced")
	}
	stamp, err := session.Prepare(nil)
	if err != nil {
		return err
	}
	cfg := reader.LegacyConfig{SerialPath: i.config.path, Source: stamp.SourceID, Profile: i.config.profile, Binding: i.config.binding}
	if cfg.Binding != nil && cfg.Profile.Compatibility() != tesla.LegacyWallConnectorUnknown {
		publisher := legacyPublisher{session: session, freshness: i.config.freshness, started: time.Now(),
			clock: fmt.Sprintf("clock:tesla-legacy:%x", sha256.Sum256([]byte(stamp.SourceEpochID)))}
		cfg.OnObservation = func(ctx context.Context, obs reader.LegacyObservation) {
			if i.fenced.Load() || obs.Disposition != reader.LegacyAttributed || obs.Secondary == nil {
				return
			}
			if err := publisher.publish(ctx, obs); err != nil {
				message := err.Error()
				i.publishErr.Store(&message)
				return
			}
			i.publishErr.Store(nil)
		}
	}
	cfg.OnSourceLost = func(error) { close(i.lost) }
	var openErr error
	monitor := reader.NewLegacyMonitor(cfg, openPassiveSource(i.open, &openErr))
	if !i.monitor.CompareAndSwap(nil, monitor) || i.fenced.Load() {
		return errors.New("the legacy Wall Connector instance has started or been fenced")
	}
	registry := session.Native()
	node, err := registry.Node(semdriver.NodeSpec{Kind: "native.tesla.legacy.observation", Local: "observer", Contract: "modbus.tesla.legacy/v1"})
	if err != nil {
		return err
	}
	spec := semdriver.MemberSpec{Local: "heartbeats", Schema: "tesla.legacy.heartbeats/v1", Mode: "read", Scope: "diagnostic"}
	if err := registry.ReadMember(node, spec, func(context.Context) ([]byte, error) {
		return json.Marshal(legacyNativeSnapshot(monitor.Snapshot()))
	}); err != nil {
		return err
	}
	status := semdriver.MemberSpec{Local: "publication", Schema: "tesla.legacy.publication/v1", Mode: "read", Scope: "diagnostic"}
	if err := registry.ReadMember(node, status, func(context.Context) ([]byte, error) {
		return json.Marshal(i.publishErr.Load())
	}); err != nil {
		return err
	}
	err = monitor.Start(ctx, session)
	if openErr != nil {
		return serialOpenFailure(err)
	}
	return err
}

// openPassiveSource opens the receive-only source and keeps the error of the
// open in failed.
func openPassiveSource(open func(string, uint32) (session.ByteSource, error), failed *error) func(string, uint32) (session.ByteSource, error) {
	if open == nil {
		open = session.OpenPassiveSerial
	}
	return func(path string, baud uint32) (session.ByteSource, error) {
		source, err := open(path, baud)
		*failed = err
		return source, err
	}
}

type legacyNativeRecord struct {
	Frame         []byte                   `json:"frame"`
	Disposition   reader.LegacyDisposition `json:"disposition"`
	Direction     tesla.LegacyDirection    `json:"direction"`
	SourceID      *uint16                  `json:"source_id,omitempty"`
	DestinationID *uint16                  `json:"destination_id,omitempty"`
}

func legacyRecord(obs *reader.LegacyObservation) legacyNativeRecord {
	record := legacyNativeRecord{Frame: obs.Wire, Disposition: obs.Disposition, Direction: obs.Native.Direction()}
	if obs.Primary != nil {
		src, dst := obs.Primary.SourceID(), obs.Primary.DestinationID()
		record.SourceID, record.DestinationID = &src, &dst
	}
	if obs.Secondary != nil {
		src, dst := obs.Secondary.SourceID(), obs.Secondary.DestinationID()
		record.SourceID, record.DestinationID = &src, &dst
	}
	return record
}

func legacyNativeSnapshot(snapshot reader.LegacySnapshot) map[string]legacyNativeRecord {
	records := make(map[string]legacyNativeRecord, 2)
	if snapshot.Primary != nil {
		records["initiator"] = legacyRecord(snapshot.Primary)
	}
	if snapshot.Secondary != nil {
		records["responder"] = legacyRecord(snapshot.Secondary)
	}
	if snapshot.Unattributed != nil {
		records["unattributed"] = legacyRecord(snapshot.Unattributed)
	}
	return records
}

func (i *legacyInstance) FenceWithdrawal() {
	i.fenced.Store(true)
	if monitor := i.monitor.Load(); monitor != nil {
		monitor.FenceWithdrawal()
	}
}

func (i *legacyInstance) Stop(ctx context.Context) semdriver.CloseReport {
	i.FenceWithdrawal()
	if monitor := i.monitor.Load(); monitor != nil {
		return monitor.Stop(ctx)
	}
	return semdriver.CloseReport{Confirmed: true}
}

type legacyPublisher struct {
	session    semdriver.Session
	freshness  semreg.FreshnessPolicy
	started    time.Time
	clock      string
	registered bool
	charging   semreg.CandidateID
}

func (p *legacyPublisher) publish(ctx context.Context, obs reader.LegacyObservation) error {
	stamp, err := p.session.Prepare(nil)
	if err != nil {
		return err
	}
	cut, err := p.session.SemanticInput().Capture(ctx, semdriver.Filter{Assets: []semreg.AssetID{stamp.AssetID}})
	if err != nil {
		return err
	}
	if !hasLegacyConnector(cut, stamp.AssetID, obs.EVSE, obs.Connector) {
		return errors.New("legacy Wall Connector binding does not resolve a current connector of the configured EVSE")
	}
	evidence := sunSpecEvidence("evidence.tesla.legacy.fde0", string(obs.Wire))
	evidence.Contract = "modbus.tesla.legacy/v1"
	now := time.Now()
	template := tcpFactTemplate(stamp, evidence, storage.Receipt{Wall: now, Mono: now.Sub(p.started), ClockEpoch: p.clock})
	template.FreshnessPolicy = p.freshness
	template.Quality.Reasons = []semreg.DefinitionID{}
	binding := tcpBinding("tesla-legacy", stamp.SourceEpochID, stamp.DriverGeneration, obs.Connector)
	template.BindingID, template.Origin.BindingID = &binding, &binding
	source := sunSpecSource(stamp, sunspec.ModelsRevisionV1)
	source.ProtocolID, source.ProfileID = "modbus.tesla", "tesla.legacy.fbe0_fde0"
	source.RegistryEvidence = sunSpecEvidence("registry.tesla.legacy", string(obs.Native.Compatibility()))
	source.RegistryEvidence.Contract = evidence.Contract
	candidates, charging, withdraw, err := p.evaluate(obs, template)
	if err != nil {
		return err
	}
	batch, err := p.session.Prepare(func(batch *semreg.PublicationBatch) {
		if !p.registered {
			batch.SourceUpserts = append(batch.SourceUpserts, source)
			batch.BindingUpserts = append(batch.BindingUpserts, semreg.NativeBinding{
				BindingID: binding, AssetID: stamp.AssetID, SourceID: stamp.SourceID, SourceEpochID: stamp.SourceEpochID,
				DriverGeneration: stamp.DriverGeneration, NativeResource: evidence, State: semreg.BindingCurrent, Revision: stamp.Sequence,
			})
			batch.IdentityLinkUpserts = append(batch.IdentityLinkUpserts, semreg.IdentityLink{
				AssetID: stamp.AssetID, BindingID: binding, State: semreg.LinkQualified, Resource: &obs.Connector,
				Basis: []semreg.EvidenceRef{evidence}, Revision: stamp.Sequence,
			})
		}
		batch.FactUpserts = append(batch.FactUpserts, candidates...)
		if withdraw && p.charging != "" {
			batch.FactWithdrawals = append(batch.FactWithdrawals, p.charging)
		}
	})
	if err != nil {
		return err
	}
	tx, err := p.session.Publisher().Begin(ctx)
	if err != nil {
		return err
	}
	if err := tx.Stage(batch); err != nil {
		return errors.Join(err, tx.Abort(ctx))
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	p.registered = true
	if withdraw || charging != "" {
		p.charging = charging
	}
	return nil
}

func (p *legacyPublisher) evaluate(obs reader.LegacyObservation, template semreg.FactCandidate) ([]semreg.FactCandidate, semreg.CandidateID, bool, error) {
	length := uint16(len(obs.Native.Payload()))
	table := rows.LegacyRows(length, p.freshness.PolicyID)
	roles := roweval.Roles{Catalog: publicationRowDefinitions(table.Bindings), Subjects: map[string]roweval.RoleBinding{
		"connector": {ServiceInstance: semreg.ServiceInstanceID(fmt.Sprintf("service.%s.evse.dimension.connector", obs.Connector))},
	}}
	var candidates []semreg.FactCandidate
	var charging semreg.CandidateID
	var withdraw bool
	for _, row := range table.Native {
		if row.At.Direction != tesla.LegacyWallConnectorResponse {
			continue
		}
		key := fmt.Sprintf("%s\x00%s\x00%s", *template.SourceEpochID, obs.Connector, row.ID)
		template.CandidateID = semreg.CandidateID(fmt.Sprintf("candidate:tesla-legacy:%x", sha256.Sum256([]byte(key))))
		template.Origin.OriginID = semreg.OriginID(fmt.Sprintf("origin:tesla-legacy:%x", sha256.Sum256([]byte(key))))
		result, err := rows.EvaluateLegacyObservation(obs, roweval.Acquired[rows.LegacySelector]{
			Selector: row.At, Roles: roles, Template: template,
		})
		if err != nil {
			return nil, "", false, err
		}
		if result.Candidate != nil {
			candidates = append(candidates, *result.Candidate)
			if result.Candidate.Key.FactID == "evse.status.charging" {
				charging = result.Candidate.CandidateID
			}
		}
		withdraw = withdraw || result.WithdrawCharging != nil
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].CandidateID < candidates[j].CandidateID })
	return candidates, charging, withdraw, nil
}

func hasLegacyConnector(cut semdriver.SemanticCut, asset semreg.AssetID, evse, connector semreg.ResourceID) bool {
	for _, snapshot := range cut.Snapshots {
		if snapshot.AssetID != asset {
			continue
		}
		var foundEVSE, foundConnector bool
		for _, resource := range snapshot.Resources {
			if resource.State != semreg.ResourceCurrent {
				continue
			}
			foundEVSE = foundEVSE || resource.ResourceID == evse && resource.Kind == "resource.evse"
			foundConnector = foundConnector || resource.ResourceID == connector && resource.Kind == "resource.connector" && resource.Anchor.Parent != nil && *resource.Anchor.Parent == evse
		}
		if foundEVSE && foundConnector {
			return true
		}
	}
	return false
}
