package driver

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Project-Helianthus/helianthus-modbusreg/driver/limits"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/storage"
	"github.com/Project-Helianthus/helianthus-modbusreg/sunspec"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

type sunSpecInstance struct {
	instance semdriver.InstanceKey
	config   resolvedTCP

	fenced   atomic.Bool
	mu       sync.Mutex
	access   *tcpRegisterAccess
	writer   *limits.SunSpecByHand
	closeErr error
}

func (i *sunSpecInstance) Start(ctx context.Context, session semdriver.Session) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.fenced.Load() || i.access != nil {
		return errors.New("the SunSpec instance has started or been fenced")
	}
	var storagePublisher *storage.Publisher
	var sourceEpoch string
	if options := i.config.options.Storage; options != nil {
		var err error
		storagePublisher, sourceEpoch, err = i.storagePublisher(session, options)
		if err != nil {
			return err
		}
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
	err = i.writer.Start(ctx, session)
	if err == nil && storagePublisher != nil {
		err = i.observeStorage(ctx, session.Native(), storagePublisher, sourceEpoch)
	}
	if err != nil {
		i.FenceWithdrawal()
		return errors.Join(err, i.close(ctx))
	}
	return nil
}

func (i *sunSpecInstance) storagePublisher(session semdriver.Session, options *sunSpecStorageOptions) (*storage.Publisher, string, error) {
	identity, err := resourceIdentity(session, i.instance)
	if err != nil {
		return nil, "", err
	}
	stamp, err := session.Prepare(nil)
	if err != nil {
		return nil, "", err
	}
	scope := identity.Scope()
	segments := make([]storage.SunSpecStorage, len(options.Segments))
	for index, segment := range options.Segments {
		segments[index] = storage.SunSpecStorage{Position: segment.Position, Pack: segment.Pack}
	}
	publisher, err := storage.New(storage.Config{
		Installation: scope.Installation, Driver: scope.Driver, Instance: scope.Instance, Bridge: scope.Bridge,
		System: options.System, Battery: options.Battery, SunSpec: segments, Freshness: options.Freshness,
		First: stamp.DriverGeneration == "1",
	}, identity, session)
	return publisher, string(stamp.SourceEpochID), err
}

func (i *sunSpecInstance) observeStorage(ctx context.Context, registry semdriver.NativeRegistry, publisher *storage.Publisher, sourceEpoch string) error {
	unit := i.config.options.Units[0]
	snapshot, err := i.access.sunSpecChain(ctx, unit, 1)
	if err != nil {
		return err
	}
	received := time.Now()
	decisions, err := sunspec.EvaluateCapabilities(snapshot)
	if err != nil {
		return err
	}
	views := snapshot.SourceViews()
	evidence := make([]string, len(views))
	for index, source := range views {
		evidence[index] = fmt.Sprintf("sha256:%x", sha256.Sum256(source.Record().WireResponseBytes))
	}
	last := views[len(views)-1].Record()
	receipt := storage.Receipt{
		ObservationID: fmt.Sprintf("%s:%d:%d", sourceEpoch, last.TransportGeneration, last.WireResponseID),
		Wall:          received, Mono: received.Sub(i.access.connectedAt),
		ClockEpoch: fmt.Sprintf("clock:sunspec:%x", sha256.Sum256([]byte(sourceEpoch))), Evidence: evidence,
	}
	if err := publisher.PublishSunSpec(ctx, storage.SunSpecObservation{Decisions: decisions, Receipt: receipt}); err != nil {
		return err
	}
	return registerStorageMembers(registry, "native.sunspec.storage.observation", publisher.Members())
}

func (i *sunSpecInstance) FenceWithdrawal() { i.fenced.Store(true) }

func (i *sunSpecInstance) Stop(ctx context.Context) semdriver.CloseReport {
	i.FenceWithdrawal()
	i.mu.Lock()
	defer i.mu.Unlock()
	err := i.close(ctx)
	return semdriver.CloseReport{Confirmed: err == nil, Err: err}
}

func (i *sunSpecInstance) close(ctx context.Context) error {
	if i.writer != nil {
		i.writer.Stop(ctx)
		i.writer = nil
	}
	if i.access != nil {
		i.closeErr = i.access.endpoint.Close()
		i.access = nil
	}
	return i.closeErr
}
