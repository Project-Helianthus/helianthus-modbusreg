package driver

import (
	"context"
	"os"
	"time"

	"github.com/Project-Helianthus/helianthus-modbus/session"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/evse/observe"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/evse/reader"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

var _ semdriver.EarlyDispatcher = (*Factory)(nil)

// DispatchEarly handles the existing Tesla observation command before the host
// reads configuration. Arguments include the program name.
func (*Factory) DispatchEarly(ctx context.Context, argv []string) (bool, int, error) {
	handled, code := dispatchEarlyObserver(argv, func() observe.Ports { return earlyObserverPorts(ctx) })
	return handled, code, nil
}

func earlyObserverPorts(ctx context.Context) observe.Ports {
	return observe.Ports{
		OpenSerial: func(path string) (observe.ByteSource, error) {
			return session.OpenPassiveSerial(path, reader.ChargerBaud)
		},
		Now:    time.Now,
		Stderr: os.Stderr,
		Context: func() (context.Context, context.CancelFunc) {
			return context.WithCancel(ctx)
		},
	}
}

func dispatchEarlyObserver(argv []string, ports func() observe.Ports) (bool, int) {
	if len(argv) < 2 || argv[1] != "tesla-observe" {
		return false, 0
	}
	return true, observe.Run(argv[2:], ports())
}
