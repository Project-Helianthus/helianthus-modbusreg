package replay

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"testing"
	"time"

	modbus "github.com/Project-Helianthus/helianthus-modbusreg/driver"
	sem "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	contract "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

type replayUnusedRead = contract.SemanticInput

type replaySession struct {
	replayUnusedRead
	scope      contract.ResourceScope
	epoch      sem.SourceEpochID
	generation sem.Uint64

	mu           sync.Mutex
	batches      []sem.PublicationBatch
	revision     int
	routes       []contract.SettingRoute
	capabilities map[sem.CapabilityInstanceID]sem.CapabilityInstance
	resources    map[sem.ResourceID]sem.Resource
	facts        map[sem.CandidateID]sem.FactCandidate
	readers      map[contract.MemberKey]contract.NativeReader
	methods      map[contract.MemberID]contract.NativeMethod
	published    chan struct{}
	fenced       bool
}

var _ contract.ResourceIdentitySession = (*replaySession)(nil)

func startReplay(t *testing.T, ctx context.Context, cfg contract.Config, epoch string, generation int) (*replaySession, func() contract.CloseReport) {
	t.Helper()
	session, stop, err := tryStartReplay(t, ctx, cfg, epoch, generation)
	if err != nil {
		t.Fatal(err)
	}
	return session, stop
}

func tryStartReplay(t *testing.T, ctx context.Context, cfg contract.Config, epoch string, generation int) (*replaySession, func() contract.CloseReport, error) {
	t.Helper()
	session := &replaySession{
		scope: contract.ResourceScope{Installation: "replay", Bridge: "replay-bridge", Driver: "modbusreg", Instance: contract.InstanceKey(cfg.Instance)},
		epoch: sem.SourceEpochID(epoch), generation: sem.Uint64(strconv.Itoa(generation)),
		capabilities: make(map[sem.CapabilityInstanceID]sem.CapabilityInstance), resources: make(map[sem.ResourceID]sem.Resource), facts: make(map[sem.CandidateID]sem.FactCandidate),
		readers: make(map[contract.MemberKey]contract.NativeReader), methods: make(map[contract.MemberID]contract.NativeMethod),
		published: make(chan struct{}, 1),
	}
	factory := new(modbus.Factory)
	plans, err := factory.Plan(cfg)
	if err != nil || len(plans) != 1 {
		t.Fatalf("plan: %d instances, %v", len(plans), err)
	}
	instance, err := factory.Construct(ctx, plans[0])
	if err != nil {
		t.Fatal(err)
	}
	stop := sync.OnceValue(func() contract.CloseReport {
		stopCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		session.mu.Lock()
		session.fenced = true
		session.mu.Unlock()
		return instance.Stop(stopCtx)
	})
	t.Cleanup(func() {
		if report := stop(); !report.Confirmed || report.Err != nil {
			t.Errorf("stop: %+v", report)
		}
	})
	return session, stop, instance.Start(ctx, session)
}

func (s *replaySession) Native() contract.NativeRegistry             { return s }
func (s *replaySession) SemanticInput() contract.SemanticInput       { return s }
func (s *replaySession) ScopedOperations() contract.ScopedOperations { return nil }
func (s *replaySession) Calendar() contract.Calendar                 { return nil }
func (s *replaySession) Publisher() contract.Publisher               { return s }
func (s *replaySession) ResourceIdentity() contract.ResourceIdentity { return s }
func (s *replaySession) Scope() contract.ResourceScope               { return s.scope }

func (s *replaySession) Allocate(key contract.NodeKey) (sem.ResourceID, error) {
	if key.Installation != s.scope.Installation || key.Driver != s.scope.Driver || key.Instance != s.scope.Instance {
		return "", fmt.Errorf("resource outside replay scope: %+v", key)
	}
	digest := sha256.Sum256([]byte(fmt.Sprintf("%+v", key)))
	return sem.ResourceID(fmt.Sprintf("resource:%x", digest[:16])), nil
}

func (s *replaySession) Capture(_ context.Context, _ contract.Filter) (contract.SemanticCut, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	snapshot := sem.Snapshot{AssetID: "asset:replay"}
	for _, resource := range s.resources {
		snapshot.Resources = append(snapshot.Resources, resource)
	}
	for _, capability := range s.capabilities {
		snapshot.Capabilities = append(snapshot.Capabilities, capability)
	}
	return contract.SemanticCut{SettingRoutes: append([]contract.SettingRoute(nil), s.routes...), Snapshots: []sem.Snapshot{snapshot}}, nil
}

func (s *replaySession) Root() contract.NodeRef {
	return contract.NodeRef{Bridge: s.scope.Bridge, ID: sem.ResourceID("resource:" + string(s.scope.Instance))}
}
func (s *replaySession) Node(spec contract.NodeSpec) (contract.NodeRef, error) {
	parent := s.Root()
	if spec.Parent != nil {
		parent = *spec.Parent
	}
	digest := sha256.Sum256([]byte(string(parent.ID) + "/" + string(spec.Local)))
	return contract.NodeRef{Bridge: s.scope.Bridge, ID: sem.ResourceID(fmt.Sprintf("resource:%x", digest[:16]))}, nil
}
func (s *replaySession) ReadMember(node contract.NodeRef, spec contract.MemberSpec, reader contract.NativeReader) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.readers[contract.MemberKey{Node: contract.NodeID(node.ID), Local: spec.Local}] = reader
	return nil
}
func (s *replaySession) Method(_ contract.NodeRef, spec contract.MethodSpec, call contract.NativeMethod) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.methods[spec.Local] = call
	return nil
}
func (*replaySession) View(contract.ViewSpec) error { return nil }
func (*replaySession) RegisterExecutor(contract.SettingRoute, contract.Executor) (func(), error) {
	return func() {}, nil
}

func (s *replaySession) Prepare(mutate func(*sem.PublicationBatch)) (sem.PublicationBatch, error) {
	s.mu.Lock()
	count := s.revision
	s.mu.Unlock()
	batch := sem.PublicationBatch{
		AssetID: "asset:replay", SourceID: "source:replay", SourceEpochID: s.epoch, DriverGeneration: s.generation,
		Sequence: sem.Uint64(strconv.Itoa(count + 1)), ExpectedSemanticRevision: sem.Uint64(strconv.Itoa(count)),
		ObservedAt: sem.TimePoint{UnixNanoseconds: sem.Int64(strconv.FormatInt(time.Now().UnixNano(), 10)), ClockID: "clock.utc", UncertaintyNS: "0"},
	}
	if mutate != nil {
		mutate(&batch)
	}
	return batch, nil
}

type replayTransaction struct {
	session *replaySession
	batch   *sem.PublicationBatch
	routes  []contract.SettingRoute
}

func (s *replaySession) Begin(context.Context) (contract.PublicationTransaction, error) {
	return &replayTransaction{session: s}, nil
}
func (*replayTransaction) OperatorLinks([]sem.NativeBinding) []sem.IdentityLink { return nil }
func (*replayTransaction) AdmitManufacturerSerial(c contract.ManufacturerSerialClaim) error {
	return c.Validate()
}
func (*replayTransaction) StageLink(c contract.LinkClaim) error { return c.Validate() }
func (*replayTransaction) DeclareSource(contract.Source) error  { return nil }
func (tx *replayTransaction) DeclareSettingRoute(route contract.SettingRoute) error {
	tx.routes = append(tx.routes, route)
	return nil
}
func (*replayTransaction) StageSample(contract.Sample) error         { return nil }
func (tx *replayTransaction) Abort(context.Context) error            { tx.batch = nil; return nil }
func (tx *replayTransaction) Stage(batch sem.PublicationBatch) error { tx.batch = &batch; return nil }

func (tx *replayTransaction) Commit(ctx context.Context) error {
	s := tx.session
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.fenced {
		return errors.New("publication outside active replay generation")
	}
	s.routes = append(s.routes, tx.routes...)
	if tx.batch == nil {
		return nil
	}
	batch := *tx.batch
	if batch.SourceEpochID != s.epoch || batch.DriverGeneration != s.generation {
		return errors.New("publication has a different ownership stamp")
	}
	s.revision++
	for _, capability := range batch.CapabilityUpserts {
		s.capabilities[capability.InstanceID] = capability
	}
	for _, resource := range batch.ResourceUpserts {
		s.resources[resource.ResourceID] = resource
	}
	for _, id := range batch.FactWithdrawals {
		delete(s.facts, id)
	}
	for _, fact := range batch.FactUpserts {
		s.facts[fact.CandidateID] = fact
	}
	if len(batch.FactUpserts) == 0 && len(batch.FactWithdrawals) == 0 {
		return nil
	}
	s.batches = append(s.batches, batch)
	select {
	case s.published <- struct{}{}:
	default:
	}
	return nil
}

func (s *replaySession) batch(t *testing.T, ctx context.Context, index int) sem.PublicationBatch {
	t.Helper()
	for {
		s.mu.Lock()
		if index < len(s.batches) {
			batch := s.batches[index]
			s.mu.Unlock()
			return batch
		}
		s.mu.Unlock()
		select {
		case <-s.published:
		case <-ctx.Done():
			t.Fatalf("publication %d: %v", index, ctx.Err())
		}
	}
}

func (s *replaySession) reader(member contract.MemberID) contract.NativeReader {
	s.mu.Lock()
	defer s.mu.Unlock()
	var result contract.NativeReader
	for key, reader := range s.readers {
		if key.Local == member {
			if result != nil {
				return nil
			}
			result = reader
		}
	}
	return result
}
