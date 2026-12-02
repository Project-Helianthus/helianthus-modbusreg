package driver

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"

	"github.com/Project-Helianthus/helianthus-modbusreg/driver/limits"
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
	if err := i.writer.Start(ctx, session); err != nil {
		i.FenceWithdrawal()
		return errors.Join(err, i.close(ctx))
	}
	return nil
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
