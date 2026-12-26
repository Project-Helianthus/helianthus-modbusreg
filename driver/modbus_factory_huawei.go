package driver

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Project-Helianthus/helianthus-modbusreg/driver/certification"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/limits"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/meter"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/pv"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/storage"
	"github.com/Project-Helianthus/helianthus-modbusreg/huawei"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

type huaweiReadProvider interface {
	Start(huawei.ProviderSession) error
	Refresh(context.Context) (huawei.ProviderCycle, error)
	Close() error
}

type huaweiInstance struct {
	config        resolvedTCP
	plan          semdriver.InstancePlan
	provider      huaweiReadProvider
	active        map[semreg.ResourceID]*limits.HuaweiActive
	export        map[semreg.ResourceID]*limits.HuaweiExport
	storageLimits map[uint8]*limits.Family
	poll          *tcpPoll
	latest        atomic.Pointer[huawei.ProviderCycle]
	fenced        atomic.Bool
	mu            sync.Mutex
	access        *tcpRegisterAccess
	closeErr      error
	calls         nativeCalls
	status        huaweiStatusRecord
	points        *retainedPoints
}

// sharedHuaweiSession is a provider session on a connection that native
// register reads also use and may replace.
type sharedHuaweiSession struct{ *huaweiProviderSession }

func (s sharedHuaweiSession) Close() (err error) {
	s.access.held(func() { err = s.huaweiProviderSession.Close() })
	return err
}

func openHuaweiProviderSession(access *tcpRegisterAccess) (session *huaweiProviderSession) {
	access.held(func() { session = newHuaweiProviderSession(access) })
	return session
}

type huaweiPublishers struct {
	pv       *pv.Publisher
	meter    *meter.Publisher
	storage  *storage.Publisher
	session  *endpointPublicationSession
	identity semdriver.ResourceIdentity
	stamp    semreg.PublicationBatch
}

func newHuaweiInstance(plan semdriver.InstancePlan, config resolvedTCP) (*huaweiInstance, error) {
	provider, err := newHuaweiReadProvider(config)
	if err != nil {
		return nil, err
	}
	return &huaweiInstance{config: config, plan: plan, provider: provider}, nil
}

func newHuaweiReadProvider(config resolvedTCP) (huaweiReadProvider, error) {
	if config.options.Family != familyEMMA {
		return newPacedHuaweiReadProvider(config)
	}
	opts := huawei.ProviderConfig{Source: config.options.Label, AllowedUnits: config.options.Units, Wait: waitProviderCadence}
	return huawei.NewEMMAReadOnlyProvider(opts)
}

type pacedHuaweiReadProvider interface {
	huaweiReadProvider
	StartupReadBudget(settle, transportGap time.Duration) (time.Duration, error)
}

func newPacedHuaweiReadProvider(config resolvedTCP) (pacedHuaweiReadProvider, error) {
	opts := huawei.ProviderConfig{Source: config.options.Label, AllowedUnits: config.options.Units, Wait: waitProviderCadence}
	switch config.options.Family {
	case familySmartLogger:
		return huawei.NewSmartLoggerReadOnlyProvider(opts)
	case familySDongle:
		return huawei.NewSDongleReadOnlyProvider(opts)
	}
	return nil, errors.New("unrecognized Huawei provider family")
}

func waitProviderCadence(ctx context.Context, duration time.Duration) error {
	if duration <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return ctx.Err()
	}
}

func (i *huaweiInstance) Start(ctx context.Context, session semdriver.Session) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.fenced.Load() || i.access != nil {
		return errors.New("the Huawei instance has started or been fenced")
	}
	publishers, err := i.makePublishers(session)
	if err != nil {
		return err
	}
	access, err := openTCPRegisterAccess(ctx, i.config, "huawei.readonly")
	if err != nil {
		return err
	}
	access.instanceFence = &i.fenced
	i.access = access
	i.config.events.start()
	read := openHuaweiProviderSession(access)
	if err := i.provider.Start(sharedHuaweiSession{read}); err != nil {
		return errors.Join(transportFailure(err), i.close(ctx))
	}
	i.points = newRetainedPoints(session, tcpPointWindows(i.config.options))
	if pacing := i.config.options.Pacing; pacing != nil && pacing.Cycle > 0 {
		session = newRetainedNativeSession(session)
		if publishers.session != nil {
			publishers.session.Session = session
		}
	}
	first := time.Now()
	cycle, err := i.readFirstCycle(ctx, read)
	if err != nil {
		return errors.Join(deviceFailure(err), i.close(ctx))
	}
	if err := i.commitHuawei(ctx, session.Native(), publishers, cycle, read); err != nil {
		return errors.Join(transportFailure(err), i.close(ctx))
	}
	if err := i.registerNativeMethods(session.Native(), publishers); err != nil {
		return errors.Join(err, i.close(ctx))
	}
	if pacing := i.config.options.Pacing; pacing != nil {
		var ready func() time.Time
		if provider, ok := i.provider.(interface{ NextRefreshAt() time.Time }); ok {
			ready = provider.NextRefreshAt
		}
		i.poll = startTCPPoll(pacing.Cycle, first, &i.fenced, ready, func(ctx context.Context) {
			read = i.recoverHuawei(ctx, read)
			if read == nil {
				i.status.fail(huaweiReconnectFailed)
				return
			}
			_ = i.observeHuawei(ctx, session.Native(), publishers, read)
		})
	}
	return nil
}

// huaweiSilentRequestLimit is the number of requests without any reply that
// ends the first cycle of a path that tolerates a dropped first request: that
// one and two more. Its full cadence of repeats lasts longer than the default
// start budget of a host.
const huaweiSilentRequestLimit = 3

// readFirstCycle reads the cycle that Start needs. A lost connection ends it,
// because no later read can use that connection, and so does a silent S-Dongle.
func (i *huaweiInstance) readFirstCycle(ctx context.Context, read *huaweiProviderSession) (huawei.ProviderCycle, error) {
	cycleCtx, end := context.WithCancel(ctx)
	defer end()
	read.end = end
	if i.config.options.Family == familySDongle {
		read.silentLimit = huaweiSilentRequestLimit
	}
	defer func() { read.end, read.silentLimit = nil, 0 }()
	cycle, err := i.refreshHuawei(cycleCtx, read)
	if failure := read.firstCycleFailure(); failure != nil && (err == nil || read.lost != nil || read.gaveUp) {
		return cycle, failure
	}
	return cycle, err
}

func (i *huaweiInstance) recoverHuawei(ctx context.Context, read *huaweiProviderSession) *huaweiProviderSession {
	if read != nil && !i.access.endpoint.Snapshot().ReconnectRequired {
		current := false
		i.access.held(func() { current = read.connection == i.access.connection })
		if current {
			return read
		}
	}
	i.latest.Store(nil)
	if err := i.access.reconnect(ctx, i.config.tcp.DialTimeout); err != nil {
		return nil
	}
	provider, ok := i.provider.(interface {
		Reconnect(huawei.ProviderSession) error
	})
	if !ok {
		return nil
	}
	next := openHuaweiProviderSession(i.access)
	if err := provider.Reconnect(sharedHuaweiSession{next}); err != nil {
		return nil
	}
	return next
}

func (i *huaweiInstance) observeHuawei(ctx context.Context, native semdriver.NativeRegistry, out huaweiPublishers, read *huaweiProviderSession) error {
	cycle, err := i.refreshHuawei(ctx, read)
	if err != nil {
		return err
	}
	return i.commitHuawei(ctx, native, out, cycle, read)
}

func (i *huaweiInstance) refreshHuawei(ctx context.Context, read *huaweiProviderSession) (huawei.ProviderCycle, error) {
	read.evidence = nil
	cycle, err := i.provider.Refresh(ctx)
	if err != nil {
		i.latest.Store(nil)
		i.status.fail(huaweiRefreshFailed)
	}
	return cycle, err
}

func (i *huaweiInstance) commitHuawei(ctx context.Context, native semdriver.NativeRegistry, out huaweiPublishers, cycle huawei.ProviderCycle, read *huaweiProviderSession) error {
	i.latest.Store(&cycle)
	err := registerHuaweiCycle(native, cycle)
	if err == nil {
		err = i.points.holdHuawei(cycle, i.config.options.Units)
	}
	if err == nil {
		err = i.publishCycle(ctx, out, cycle, read.evidence)
	}
	i.status.record(cycle, out.session, err)
	return err
}

func (i *huaweiInstance) makePublishers(session semdriver.Session) (huaweiPublishers, error) {
	var publishers huaweiPublishers
	options := i.config.options
	if options.PV == nil && options.HuaweiStorage == nil && options.HuaweiMeter == nil {
		return publishers, nil
	}
	identity, err := resourceIdentity(session, i.plan.Instance)
	if err != nil {
		return publishers, err
	}
	stamp, err := session.Prepare(nil)
	if err != nil {
		return publishers, err
	}
	path := huaweiMeterPath(options.Family)
	source := huaweiSource(stamp, options.Family)
	publishers.stamp = stamp
	publishers.identity = identity
	publishers.session = &endpointPublicationSession{Session: session, source: source}
	scope := identity.Scope()
	if options.PV != nil {
		publishers.pv, err = pv.New(options.PV.configure(options.Family, options.Label, pv.Config{
			Installation: scope.Installation, Driver: scope.Driver, Instance: scope.Instance, Bridge: scope.Bridge,
			LoggerSlot: i.plan.Transports[0].LinkNodeSlot,
		}), identity)
		if err != nil {
			return publishers, rejectedConfiguration(err)
		}
	}
	if options.HuaweiMeter != nil {
		publishers.meter, err = makeHuaweiMeter(identity, path, options.Label, options.HuaweiMeter)
		if err != nil {
			return publishers, rejectedConfiguration(err)
		}
	}
	if options.HuaweiStorage != nil {
		publishers.storage, err = makeHuaweiStorage(identity, publishers.session, stamp, options.Label, options.HuaweiStorage)
	}
	return publishers, rejectedConfiguration(err)
}

func (i *huaweiInstance) FenceWithdrawal() {
	i.fenced.Store(true)
	i.calls.end()
}

func (i *huaweiInstance) Stop(ctx context.Context) semdriver.CloseReport {
	i.FenceWithdrawal()
	i.mu.Lock()
	defer i.mu.Unlock()
	if err := i.poll.stop(ctx); err != nil {
		return semdriver.CloseReport{Err: err}
	}
	err := i.close(ctx)
	return semdriver.CloseReport{Confirmed: err == nil, Err: err}
}

func (i *huaweiInstance) close(ctx context.Context) error {
	if i.access != nil {
		i.FenceWithdrawal()
		i.calls.drain()
		for _, owner := range i.active {
			i.closeErr = errors.Join(i.closeErr, owner.Stop(ctx).Err)
		}
		i.active = nil
		for _, owner := range i.export {
			i.closeErr = errors.Join(i.closeErr, owner.Stop(ctx).Err)
		}
		i.export = nil
		for _, owner := range i.storageLimits {
			i.closeErr = errors.Join(i.closeErr, owner.Stop(ctx).Err)
		}
		i.storageLimits = nil
		i.closeErr = errors.Join(i.closeErr, i.provider.Close(), i.access.endpoint.Close())
		i.config.events.stop()
		i.access = nil
	}
	return i.closeErr
}

func registerHuaweiCycle(native semdriver.NativeRegistry, cycle huawei.ProviderCycle) error {
	ref, err := native.Node(semdriver.NodeSpec{Kind: "native.huawei.provider.cycle", Local: "read-cycle", Contract: "modbus.huawei/v1"})
	if err != nil {
		return err
	}
	member := semdriver.MemberSpec{Local: "last-cycle", Schema: "modbus.huawei.cycle/v1", Mode: "read", Scope: "diagnostic"}
	return native.ReadMember(ref, member, func(context.Context) ([]byte, error) { return json.Marshal(cycle) })
}

func (i *huaweiInstance) publishCycle(ctx context.Context, out huaweiPublishers, cycle huawei.ProviderCycle, evidence []string) error {
	if out.session == nil {
		return nil
	}
	stamp := out.stamp
	var settingErr error
	receipt := storage.Receipt{
		ObservationID: fmt.Sprintf("%s:%d:%d", stamp.SourceEpochID, cycle.Generation, cycle.Cycle),
		Wall:          cycle.CompletedAt, Mono: cycle.CompletedAt.Sub(i.access.connectedAt), Evidence: evidence,
		ClockEpoch: fmt.Sprintf("clock:huawei:%x", sha256.Sum256([]byte(stamp.SourceEpochID))),
	}
	var attached []pv.Attachment
	if out.storage != nil {
		observation := storage.HuaweiFromCycle(cycle, receipt)
		if err := out.storage.PublishHuawei(ctx, observation); err != nil {
			return err
		}
		stored, err := out.storage.HuaweiAttachments(observation)
		if err != nil {
			return err
		}
		attached = pvAttachments(stored)
		if err := registerStorageMembers(out.session.Native(), "native.huawei.storage.observation", out.storage); err != nil {
			return err
		}
		if err := i.startHuaweiStorageLimits(ctx, out, cycle); err != nil {
			settingErr = fmt.Errorf("start Huawei storage setting owners: %w", err)
		}
	}
	if out.meter != nil {
		if err := publishHuaweiMeter(ctx, out.session, out.meter, i.config.options.Family, cycle, receipt); err != nil {
			return err
		}
	}
	if out.pv != nil {
		nodes, err := publishHuaweiPV(ctx, out.session, out.pv, i.config.options.Family, cycle, receipt, attached...)
		if err != nil {
			return fmt.Errorf("publish Huawei PV: %w", err)
		}
		if i.config.options.PV.formed {
			return settingErr
		}
		if err := i.startHuaweiLimits(ctx, out.session, cycle, i.settingNodes(nodes)); err != nil {
			settingErr = errors.Join(settingErr, fmt.Errorf("start Huawei setting owners: %w", err))
		}
	}
	return settingErr
}

func publishHuaweiPV(ctx context.Context, session *endpointPublicationSession, owner *pv.Publisher, family string, cycle huawei.ProviderCycle, receipt storage.Receipt, attached ...pv.Attachment) ([]pv.Node, error) {
	stamp, err := session.Prepare(nil)
	if err != nil {
		return nil, err
	}
	reading := sunSpecEvidence("evidence.huawei.register_acquisition", strings.Join(receipt.Evidence, "\n"))
	reading.Contract = "modbus.huawei/v1"
	template := tcpFactTemplate(stamp, reading, receipt)
	publication, err := owner.Publish(pv.Input{Huawei: []huawei.ProviderCycle{cycle}, Template: template})
	if err != nil {
		return nil, err
	}
	if err := owner.Register(session.Native(), publication); err != nil {
		return nil, err
	}
	if err := owner.Attach(&publication, attached...); err != nil {
		return nil, err
	}
	units := make(map[semreg.ResourceID]uint8)
	for _, node := range publication.Nodes {
		if unit := publication.HuaweiChildUnit(node.Ref.ID); unit != 0 {
			units[node.Ref.ID] = unit
		}
	}
	children := planHuaweiPVChildren(session.huaweiPVChildren, cycle, units)
	for _, node := range publication.Nodes {
		if unit := units[node.Ref.ID]; unit != 0 && node.Key.Kind == "resource.inverter" {
			children.inverters[unit] = node.Ref.ID
		}
	}
	if len(publication.Nodes) == 0 && len(children.withdraw) == 0 {
		return nil, nil
	}
	cut, err := session.SemanticInput().Capture(ctx, semdriver.Filter{Assets: []semreg.AssetID{stamp.AssetID}})
	if err != nil {
		return nil, err
	}
	publication.DongleLinks = slices.DeleteFunc(publication.DongleLinks, func(link semdriver.LinkClaim) bool {
		return children.withheld[link.Key.From.ID] || children.withheld[link.Key.To.ID]
	})
	batch, err := session.Prepare(func(batch *semreg.PublicationBatch) {
		registry := sunSpecEvidence("registry.huawei.readonly-provider", cycle.ProviderID)
		registry.Contract = "modbus.huawei/v1"
		graph := tcpPublicationGraph{protocol: "modbus.huawei", family: "pv", profile: semreg.DefinitionID(family), registry: registry, bindingIncarnations: children.incarnations}
		for _, node := range publication.Nodes {
			// The installation already owns the configured logger link node.
			if (cycle.Path == huawei.ProviderPathSmartLogger && node.Key.Kind == "resource.equipment") || children.withheld[node.Ref.ID] {
				continue
			}
			graph.nodes = append(graph.nodes, tcpPublicationNode(node))
		}
		for _, fact := range publication.Facts {
			if !children.withheld[fact.Node.ID] {
				graph.facts = append(graph.facts, tcpPublicationFact{resource: fact.Node.ID, candidate: fact.Candidate})
			}
		}
		graph.fillBatch(batch, stamp, template.Origin, existingTCPResources(cut))
		batch.FactUpserts = preserveHuaweiPVReceipts(batch.FactUpserts, session.huaweiPVReceipts, cycle.Generation)
		session.updateGraph(batch)
		session.suspendServices(batch, children.withdraw)
		children.updateBatch(batch)
		withdrawn := make(map[semreg.ResourceID]bool, len(children.withdraw))
		for _, child := range children.withdraw {
			withdrawn[child.inverter] = true
		}
		updateRelations(batch, cut, graph.relations(stamp, publication), withdrawn)
	})
	if err != nil {
		return nil, err
	}
	tx, err := session.Publisher().Begin(ctx)
	if err != nil {
		return nil, err
	}
	if err := certification.StageTakeover(ctx, tx, batch, session.SemanticInput); err != nil {
		return nil, errors.Join(err, tx.Abort(ctx))
	}
	if err := certification.StagePVIdentityWithdrawal(tx, batch, cut); err != nil {
		return nil, errors.Join(err, tx.Abort(ctx))
	}
	if err := owner.StageDongle(ctx, tx, batch, publication); err != nil {
		return nil, errors.Join(err, tx.Abort(ctx))
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	session.rememberGraph(batch)
	session.rememberHuaweiPVReceipts(batch.FactUpserts, cycle.Generation)
	session.commitHuaweiPVChildren(batch, children)
	return publication.Nodes, nil
}
