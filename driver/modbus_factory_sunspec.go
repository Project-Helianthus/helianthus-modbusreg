package driver

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Project-Helianthus/helianthus-modbusreg/driver/limits"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/meter"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/pv"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/storage"
	"github.com/Project-Helianthus/helianthus-modbusreg/sunspec"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

type sunSpecInstance struct {
	instance semdriver.InstanceKey
	config   resolvedTCP

	fenced        atomic.Bool
	mu            sync.Mutex
	access        *tcpRegisterAccess
	writer        *limits.SunSpecByHand
	pvLimits      *limits.SunSpecPv
	storageLimits *limits.SunSpecStorage
	poll          *tcpPoll
	refresh       func(context.Context)
	closeErr      error
	calls         nativeCalls
	cycle         uint64
	observations  sunSpecObservations
}

type endpointPublicationSession struct {
	semdriver.Session
	source           semreg.SourceDescriptor
	sunSpecRevision  sunspec.SchemaRevision
	bindings         map[semreg.NativeBindingID]bool
	facts            map[semreg.CandidateID]semreg.Uint64
	services         map[semreg.ServiceInstanceID]publishedPVService
	huaweiPVReceipts map[semreg.CandidateID]huaweiPVReceipt
	huaweiPVChildren huaweiPVChildren
}

func sunSpecSource(stamp semreg.PublicationBatch, revision sunspec.SchemaRevision) semreg.SourceDescriptor {
	return semreg.SourceDescriptor{
		SourceID: stamp.SourceID, SourceEpochID: stamp.SourceEpochID,
		ProtocolID: "modbus.sunspec", ProfileID: "sunspec.endpoint", ProfileVersion: "1",
		RegistryEvidence: semreg.EvidenceRef{
			Owner: "helianthus-modbusreg", Kind: "registry.sunspec.models",
			Digest:   semreg.Digest(fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(revision)))),
			Contract: "modbus.sunspec/v1", Access: semreg.EvidenceAccessPublic, Redaction: semreg.RedactionNone,
		},
		StartedAt: stamp.ObservedAt, State: semreg.SourceCurrent, Revision: "1",
	}
}

func (s *endpointPublicationSession) Prepare(mutate func(*semreg.PublicationBatch)) (semreg.PublicationBatch, error) {
	if mutate == nil {
		return s.Session.Prepare(nil)
	}
	return s.Session.Prepare(func(batch *semreg.PublicationBatch) {
		mutate(batch)
		if len(batch.SourceUpserts) != 1 {
			return
		}
		ownerEvidence := batch.SourceUpserts[0].RegistryEvidence
		batch.SourceUpserts[0] = s.source
		for index := range batch.IdentityLinkUpserts {
			link := &batch.IdentityLinkUpserts[index]
			link.Basis = withOwnerEvidence(link.Basis, ownerEvidence)
		}
		for index := range batch.CapabilityUpserts {
			capability := &batch.CapabilityUpserts[index]
			capability.ActivationEvidence = withOwnerEvidence(capability.ActivationEvidence, ownerEvidence)
		}
	})
}

func withOwnerEvidence(base []semreg.EvidenceRef, owner semreg.EvidenceRef) []semreg.EvidenceRef {
	if slices.Contains(base, owner) {
		return base
	}
	result := append(slices.Clone(base), owner)
	slices.SortFunc(result, func(a, b semreg.EvidenceRef) int {
		return strings.Compare(evidenceOrder(a), evidenceOrder(b))
	})
	return result
}

func evidenceOrder(e semreg.EvidenceRef) string {
	return string(e.Owner) + "\x00" + string(e.Kind) + "\x00" + string(e.Contract) + "\x00" + string(e.Digest)
}

func (i *sunSpecInstance) Start(ctx context.Context, session semdriver.Session) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.fenced.Load() || i.access != nil {
		return errors.New("the SunSpec instance has started or been fenced")
	}
	var storagePublisher *storage.Publisher
	var pvPublisher *pv.Publisher
	var meterPublisher *meter.Publisher
	var publication *endpointPublicationSession
	var sourceEpoch string
	if i.config.options.Storage != nil || i.config.options.PV != nil || i.config.options.Meter != nil {
		identity, err := resourceIdentity(session, i.instance)
		if err != nil {
			return err
		}
		stamp, err := session.Prepare(nil)
		if err != nil {
			return err
		}
		if i.config.options.Pacing != nil && i.config.options.Pacing.Cycle > 0 {
			session = newRetainedNativeSession(session)
		}
		revision := i.config.sunSpecPlan.SchemaRevision()
		publication = &endpointPublicationSession{
			Session: session, source: sunSpecSource(stamp, revision), sunSpecRevision: revision,
		}
		session = publication
		if options := i.config.options.Storage; options != nil {
			storagePublisher, err = makeSunSpecStoragePublisher(session, identity, stamp, options)
			if err != nil {
				return rejectedConfiguration(err)
			}
		}
		if options := i.config.options.PV; options != nil {
			scope := identity.Scope()
			pvPublisher, err = pv.New(options.configure(familySunSpec, i.config.options.Label, pv.Config{
				Installation: scope.Installation, Driver: scope.Driver, Instance: scope.Instance, Bridge: scope.Bridge,
				Endpoint: i.config.options.Label,
			}), identity)
			if err != nil {
				return rejectedConfiguration(err)
			}
		}
		if options := i.config.options.Meter; options != nil {
			meterPublisher, err = makeSunSpecMeterPublisher(identity, i.config.options.Units[0], options)
			if err != nil {
				return rejectedConfiguration(err)
			}
		}
		sourceEpoch = string(stamp.SourceEpochID)
	}
	access, err := openTCPRegisterAccess(ctx, i.config, string(i.instance))
	if err != nil {
		return err
	}
	access.instanceFence = &i.fenced
	i.access = access
	i.writer = limits.NewSunSpecByHand(limits.Config{
		Access: access,
		Inverters: []limits.Inverter{{
			Unit: i.config.options.Units[0], Label: i.config.options.Label, Base: sunSpecBase,
		}},
	})
	if err := i.registerNativeMethods(session.Native()); err != nil {
		i.FenceWithdrawal()
		return errors.Join(err, i.close(ctx))
	}
	if sourceEpoch == "" {
		if startErr := i.writer.Start(ctx, session); startErr != nil {
			err = deviceFailure(fmt.Errorf("start SunSpec native settings: %w", startErr))
		}
	} else {
		err = i.startSunSpec(ctx, publication, storagePublisher, pvPublisher, meterPublisher, sourceEpoch)
	}
	if err != nil {
		i.FenceWithdrawal()
		return errors.Join(transportFailure(err), i.close(ctx))
	}
	return nil
}

func (i *sunSpecInstance) startSunSpec(ctx context.Context, session *endpointPublicationSession, store *storage.Publisher, solar *pv.Publisher, meters *meter.Publisher, sourceEpoch string) error {
	first := time.Now()
	snapshot, err := i.acquireSunSpec(ctx)
	if err != nil {
		return deviceFailure(err)
	}
	receipt := sunSpecReceipt(snapshot, sourceEpoch, time.Now(), i.access.connectedAt)
	settings, err := i.nativeSettingsSnapshot(snapshot)
	if err != nil {
		return err
	}
	if err := limits.StartSunSpecFromChain(ctx, session, i.writer, settings); err != nil {
		return fmt.Errorf("start SunSpec native settings: %w", err)
	}
	if err := i.publishSunSpec(ctx, session, store, solar, meters, sourceEpoch, snapshot, receipt); err != nil {
		return err
	}
	if pacing := i.config.options.Pacing; pacing != nil {
		i.refresh = func(ctx context.Context) {
			_ = i.observeSunSpec(ctx, session, store, solar, meters, sourceEpoch)
		}
		i.poll = startTCPPoll(pacing.Cycle, first, &i.fenced, nil, i.refresh)
	}
	return nil
}

// Keep native setting admission independent of the monitoring declaration.
// Both plans walk the same wire chain, so the existing reads suffice.
func (i *sunSpecInstance) sunSpecSettingsSnapshot(snapshot sunspec.ChainSnapshot) (sunspec.ChainSnapshot, error) {
	if len(i.config.options.SunSpecModels) == 0 {
		return snapshot, nil
	}
	return i.replaySunSpecSettings(snapshot, nil)
}

// nativeSettingsSnapshot returns the chain the native settings owner starts
// from. That owner walks the chain again for battery models qualified by
// another revision. A PV block the options did not hold adds no walk: the reads
// are replayed under the models the owner lists.
func (i *sunSpecInstance) nativeSettingsSnapshot(snapshot sunspec.ChainSnapshot) (sunspec.ChainSnapshot, error) {
	if !i.config.options.connectionOnlySunSpec() {
		return i.sunSpecSettingsSnapshot(snapshot)
	}
	return i.replaySunSpecSettings(snapshot, []uint16{123, 124, 802, 803, 804})
}

func (i *sunSpecInstance) replaySunSpecSettings(snapshot sunspec.ChainSnapshot, models []uint16) (sunspec.ChainSnapshot, error) {
	plan, err := sunspec.NewListedChainPlan(models, []uint16{sunSpecBase}, i.config.sunSpecPlan.Limits())
	if err != nil {
		return sunspec.ChainSnapshot{}, err
	}
	chain := sunspec.NewChain(plan)
	var settings sunspec.ChainSnapshot
	for _, view := range snapshot.SourceViews() {
		requests := chain.NextRequests()
		if len(requests) != 1 {
			return sunspec.ChainSnapshot{}, errors.New("the SunSpec settings replay requires one pending read")
		}
		settings, err = chain.AdmitReplay(requests[0], view)
		if err != nil {
			return sunspec.ChainSnapshot{}, err
		}
	}
	if _, complete := settings.WireChain(); !complete {
		return sunspec.ChainSnapshot{}, errors.New("the SunSpec settings replay did not reach the end of the chain")
	}
	return settings, nil
}

// formedSunSpecSnapshot returns the chain the formed publishers read. The walk
// of an endpoint that declares no model decodes the V1 models, so its reads are
// replayed under every model of both registries, which holds the batteries of
// the 700 and 800 series. No read is added. An endpoint that holds a block or
// declares its models reads the walk as it is.
func (i *sunSpecInstance) formedSunSpecSnapshot(snapshot sunspec.ChainSnapshot) (sunspec.ChainSnapshot, error) {
	if !i.config.options.connectionOnlySunSpec() || len(i.config.options.SunSpecModels) != 0 {
		return snapshot, nil
	}
	var models []uint16
	for _, revision := range []sunspec.SchemaRevision{sunspec.ModelsRevisionV1, sunspec.ModelsRevisionV2} {
		registry, err := sunspec.NewStandardSunSpecDecoderRegistry(revision)
		if err != nil {
			return sunspec.ChainSnapshot{}, err
		}
		for _, key := range registry.DecoderKeys() {
			models = append(models, key.ModelID)
		}
	}
	slices.Sort(models)
	return i.replaySunSpecSettings(snapshot, slices.Compact(models))
}

func hasSeries100Inverter(snapshot sunspec.ChainSnapshot) bool {
	return slices.ContainsFunc([]uint16{101, 102, 103, 111, 112, 113}, func(model uint16) bool {
		return len(snapshot.ByModelID(model)) != 0
	})
}

func makeSunSpecStoragePublisher(session semdriver.Session, identity semdriver.ResourceIdentity, stamp semreg.PublicationBatch, options *sunSpecStorageOptions) (*storage.Publisher, error) {
	scope := identity.Scope()
	segments := make([]storage.SunSpecStorage, len(options.Segments))
	for index, segment := range options.Segments {
		segments[index] = storage.SunSpecStorage{Position: segment.Position, Pack: segment.Pack}
	}
	return storage.New(storage.Config{
		Installation: scope.Installation, Driver: scope.Driver, Instance: scope.Instance, Bridge: scope.Bridge,
		System: options.System, Battery: options.Battery, SunSpec: segments, Freshness: options.Freshness,
		SunSpecUnit: options.formedUnit, First: stamp.DriverGeneration == "1",
	}, identity, session)
}

func (i *sunSpecInstance) observeSunSpec(ctx context.Context, session *endpointPublicationSession, store *storage.Publisher, solar *pv.Publisher, meters *meter.Publisher, sourceEpoch string) error {
	if err := i.access.reconnect(ctx, i.config.tcp.DialTimeout); err != nil {
		return err
	}
	snapshot, err := i.acquireSunSpec(ctx)
	if err != nil {
		return err
	}
	receipt := sunSpecReceipt(snapshot, sourceEpoch, time.Now(), i.access.connectedAt)
	return i.publishSunSpec(ctx, session, store, solar, meters, sourceEpoch, snapshot, receipt)
}

// acquireSunSpec reads one chain. Each acquisition has its own cycle, which
// identifies its sample.
func (i *sunSpecInstance) acquireSunSpec(ctx context.Context) (sunspec.ChainSnapshot, error) {
	i.cycle++
	return i.access.sunSpecChain(ctx, i.config.options.Units[0], i.cycle)
}

func (i *sunSpecInstance) publishSunSpec(ctx context.Context, session *endpointPublicationSession, store *storage.Publisher, solar *pv.Publisher, meters *meter.Publisher, sourceEpoch string, snapshot sunspec.ChainSnapshot, receipt storage.Receipt) error {
	unit := i.config.options.Units[0]
	decoded, err := i.formedSunSpecSnapshot(snapshot)
	if err != nil {
		return err
	}
	// An inverter of the 700 series alone has its PV values in that series only.
	// Beside a 100 series model, admitted or not, model 701 would state a
	// second value for the same element.
	inverterChain := snapshot
	if !hasSeries100Inverter(snapshot) {
		inverterChain = decoded
	}
	var attached []pv.Attachment
	if store != nil {
		if err := publishSunSpecStorage(ctx, session.Native(), store, decoded, receipt); err != nil {
			return fmt.Errorf("publish SunSpec storage: %w", err)
		}
		if attached, err = sunSpecAttachments(store, unit, decoded, receipt); err != nil {
			return fmt.Errorf("place SunSpec storage: %w", err)
		}
		if i.storageLimits == nil && !i.config.options.Storage.formed {
			if err := i.startStorageLimits(ctx, session, store, sourceEpoch, snapshot); err != nil {
				return fmt.Errorf("start SunSpec storage limits: %w", err)
			}
		}
	}
	if meters != nil {
		if err := i.publishSunSpecMeter(ctx, session, meters, unit, decoded, receipt, session.sunSpecRevision); err != nil {
			return fmt.Errorf("publish SunSpec meter: %w", err)
		}
	}
	if solar != nil {
		inverter, err := publishSunSpecPV(ctx, session, solar, unit, inverterChain, receipt, attached...)
		if err != nil {
			return fmt.Errorf("publish SunSpec PV: %w", err)
		}
		if inverter.Resource != "" && i.pvLimits == nil && !i.config.options.PV.formed {
			inverter.Label = i.config.options.Label
			settings, err := i.sunSpecSettingsSnapshot(snapshot)
			if err != nil {
				return err
			}
			i.pvLimits = limits.NewSunSpecPv(limits.Config{Inverters: []limits.Inverter{inverter}, Access: i.access})
			if err := limits.StartSunSpecFromChain(ctx, session, i.pvLimits, settings); err != nil {
				return fmt.Errorf("start SunSpec PV limits: %w", err)
			}
		}
	}
	i.observations.retain(snapshot, receipt, session.source)
	return i.publishExternalSunSpecMeters(ctx, session, meters, sourceEpoch)
}

func (i *sunSpecInstance) startStorageLimits(ctx context.Context, session semdriver.Session, store *storage.Publisher, sourceEpoch string, snapshot sunspec.ChainSnapshot) error {
	interfaces := store.SunSpecInterfaces()
	if len(interfaces) != 1 {
		return nil
	}
	settings, err := i.sunSpecSettingsSnapshot(snapshot)
	if err != nil {
		return err
	}
	selected := interfaces[0]
	i.storageLimits = limits.NewSunSpecStorage(limits.StorageConfig{
		Access: i.access,
		Batteries: []limits.Battery{{Unit: i.config.options.Units[0], Base: sunSpecBase, Label: i.config.options.Label,
			Interface: selected.Resource, Binding: selected.Binding, Service: selected.Service}},
		PublishReadback: func(ctx context.Context, resource semreg.ResourceID, element semreg.DefinitionID, value semreg.Value, received time.Time, evidence semreg.EvidenceRef) (semdriver.SemanticCut, semreg.CandidateID, error) {
			return store.PublishSunSpecReadback(ctx, resource, element, value, sunSpecClock(sourceEpoch, received, i.access.connectedAt), evidence)
		},
	})
	return limits.StartSunSpecFromChain(ctx, session, i.storageLimits, settings)
}

func sunSpecReceipt(snapshot sunspec.ChainSnapshot, sourceEpoch string, received, connected time.Time) storage.Receipt {
	views := snapshot.SourceViews()
	evidence := make([]string, len(views))
	for index, source := range views {
		evidence[index] = fmt.Sprintf("sha256:%x", sha256.Sum256(source.Record().WireResponseBytes))
	}
	last := views[len(views)-1].Record()
	receipt := sunSpecClock(sourceEpoch, received, connected)
	receipt.ObservationID = fmt.Sprintf("%s:%d:%d", sourceEpoch, last.TransportGeneration, last.WireResponseID)
	receipt.Evidence = evidence
	return receipt
}

func sunSpecClock(sourceEpoch string, received, connected time.Time) storage.Receipt {
	return storage.Receipt{Wall: received, Mono: received.Sub(connected), ClockEpoch: fmt.Sprintf("clock:sunspec:%x", sha256.Sum256([]byte(sourceEpoch)))}
}

func publishSunSpecStorage(ctx context.Context, registry semdriver.NativeRegistry, publisher *storage.Publisher, snapshot sunspec.ChainSnapshot, receipt storage.Receipt) error {
	decisions, err := sunspec.EvaluateCapabilities(snapshot)
	if err != nil {
		return err
	}
	if err := publisher.PublishSunSpec(ctx, storage.SunSpecObservation{Decisions: decisions, Receipt: receipt}); err != nil {
		return err
	}
	return registerStorageMembers(registry, "native.sunspec.storage.observation", publisher)
}

func sunSpecAttachments(publisher *storage.Publisher, unit uint8, snapshot sunspec.ChainSnapshot, receipt storage.Receipt) ([]pv.Attachment, error) {
	decisions, err := sunspec.EvaluateCapabilities(snapshot)
	if err != nil {
		return nil, err
	}
	stored, err := publisher.SunSpecAttachments(unit, storage.SunSpecObservation{Decisions: decisions, Receipt: receipt})
	return pvAttachments(stored), err
}

func (i *sunSpecInstance) FenceWithdrawal() {
	i.fenced.Store(true)
	i.calls.end()
}

func (i *sunSpecInstance) Stop(ctx context.Context) semdriver.CloseReport {
	i.FenceWithdrawal()
	i.mu.Lock()
	defer i.mu.Unlock()
	if err := i.poll.stop(ctx); err != nil {
		return semdriver.CloseReport{Err: err}
	}
	err := i.close(ctx)
	return semdriver.CloseReport{Confirmed: err == nil, Err: err}
}

func (i *sunSpecInstance) close(ctx context.Context) error {
	if i.storageLimits != nil {
		i.storageLimits.Stop(ctx)
		i.storageLimits = nil
	}
	if i.pvLimits != nil {
		i.pvLimits.Stop(ctx)
		i.pvLimits = nil
	}
	if i.writer != nil {
		i.writer.Stop(ctx)
		i.writer = nil
	}
	if i.access != nil {
		i.calls.drain()
		i.closeErr = i.access.endpoint.Close()
		i.access = nil
	}
	return i.closeErr
}
