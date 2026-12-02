package driver

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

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
	config   resolvedTCP
	plan     semdriver.InstancePlan
	provider huaweiReadProvider
	fenced   atomic.Bool
	mu       sync.Mutex
	access   *tcpRegisterAccess
	closeErr error
}

func newHuaweiInstance(plan semdriver.InstancePlan, config resolvedTCP) (*huaweiInstance, error) {
	opts := huawei.ProviderConfig{Source: config.options.Label, AllowedUnits: config.options.Units, Wait: waitProviderCadence}
	var provider huaweiReadProvider
	var err error
	switch config.options.Family {
	case "huawei.smartlogger":
		provider, err = huawei.NewSmartLoggerReadOnlyProvider(opts)
	case "huawei.sdongle":
		provider, err = huawei.NewSDongleReadOnlyProvider(opts)
	case "huawei.emma":
		provider, err = huawei.NewEMMAReadOnlyProvider(opts)
	}
	if err != nil {
		return nil, err
	}
	return &huaweiInstance{config: config, plan: plan, provider: provider}, nil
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
	var publisher *pv.Publisher
	if options := i.config.options.PV; options != nil {
		identity, err := resourceIdentity(session, i.plan.Instance)
		if err != nil {
			return err
		}
		scope := identity.Scope()
		publisher, err = pv.New(pv.Config{
			Installation: scope.Installation, Driver: scope.Driver, Instance: scope.Instance, Bridge: scope.Bridge,
			System: options.System, LoggerSlot: i.plan.Transports[0].LinkNodeSlot, Freshness: options.Freshness,
		}, identity)
		if err != nil {
			return err
		}
	}
	access, err := openTCPRegisterAccess(ctx, i.config, "huawei.readonly")
	if err != nil {
		return err
	}
	access.instanceFence = &i.fenced
	i.access = access
	read := &huaweiProviderSession{access: access}
	if err := i.provider.Start(read); err != nil {
		return errors.Join(err, i.close())
	}
	cycle, err := i.provider.Refresh(ctx)
	if err != nil {
		return errors.Join(err, i.close())
	}
	if err := registerHuaweiCycle(session.Native(), cycle); err != nil {
		return errors.Join(err, i.close())
	}
	if publisher != nil {
		if err := i.publishPV(ctx, session, publisher, cycle, read.evidence); err != nil {
			return errors.Join(err, i.close())
		}
	}
	return nil
}

func (i *huaweiInstance) FenceWithdrawal() { i.fenced.Store(true) }

func (i *huaweiInstance) Stop(_ context.Context) semdriver.CloseReport {
	i.FenceWithdrawal()
	i.mu.Lock()
	defer i.mu.Unlock()
	err := i.close()
	return semdriver.CloseReport{Confirmed: err == nil, Err: err}
}

func (i *huaweiInstance) close() error {
	if i.access != nil {
		i.FenceWithdrawal()
		i.closeErr = errors.Join(i.provider.Close(), i.access.endpoint.Close())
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

func (i *huaweiInstance) publishPV(ctx context.Context, session semdriver.Session, owner *pv.Publisher, cycle huawei.ProviderCycle, evidence []string) error {
	stamp, err := session.Prepare(nil)
	if err != nil {
		return err
	}
	receipt := storage.Receipt{
		Wall: cycle.CompletedAt, Mono: cycle.CompletedAt.Sub(i.access.connectedAt),
		ClockEpoch: fmt.Sprintf("clock:huawei:%x", sha256.Sum256([]byte(stamp.SourceEpochID))),
	}
	reading := sunSpecEvidence("evidence.huawei.register_acquisition", strings.Join(evidence, "\n"))
	reading.Contract = "modbus.huawei/v1"
	template := tcpFactTemplate(stamp, reading, receipt)
	publication, err := owner.Publish(pv.Input{Huawei: []huawei.ProviderCycle{cycle}, Template: template})
	if err != nil {
		return err
	}
	if err := owner.Register(session.Native(), publication); err != nil {
		return err
	}
	if len(publication.Nodes) == 0 {
		return nil
	}
	cut, err := session.SemanticInput().Capture(ctx, semdriver.Filter{})
	if err != nil {
		return err
	}
	batch, err := session.Prepare(func(batch *semreg.PublicationBatch) {
		registry := sunSpecEvidence("registry.huawei.readonly-provider", cycle.ProviderID)
		registry.Contract = "modbus.huawei/v1"
		graph := tcpPublicationGraph{protocol: "modbus.huawei", family: "pv", profile: semreg.DefinitionID(i.config.options.Family), registry: registry}
		for _, node := range publication.Nodes {
			graph.nodes = append(graph.nodes, tcpPublicationNode(node))
		}
		for _, fact := range publication.Facts {
			graph.facts = append(graph.facts, tcpPublicationFact{resource: fact.Node.ID, candidate: fact.Candidate})
		}
		graph.fillBatch(batch, stamp, template.Origin, existingTCPResources(cut))
	})
	if err != nil {
		return err
	}
	tx, err := session.Publisher().Begin(ctx)
	if err != nil {
		return err
	}
	if err := owner.StageDongle(ctx, tx, batch, publication); err != nil {
		return errors.Join(err, tx.Abort(ctx))
	}
	return tx.Commit(ctx)
}
