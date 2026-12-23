package driver

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/Project-Helianthus/helianthus-modbusreg/driver/limits"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/meter"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/pv"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/storage"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// sunSpecInverterUnits reports a list of one or more different Modbus units.
func sunSpecInverterUnits(units []uint8) bool {
	for index, unit := range units {
		if unit < 1 || unit > 247 || slices.Contains(units[:index], unit) {
			return false
		}
	}
	return len(units) != 0
}

// sunSpecUnitLabel names the setting owners of a unit. Unit 1 keeps the label of
// the endpoint.
func sunSpecUnitLabel(label string, unit uint8) string {
	if unit == 1 {
		return label
	}
	return fmt.Sprintf("%s.unit-%d", label, unit)
}

// sunSpecStoragePublishers returns the storage publisher of each unit that
// publishes batteries. A formed block has one for every unit. The segments of a
// block the options hold are positions in the chain of the first unit.
func (i *sunSpecInstance) sunSpecStoragePublishers(session semdriver.Session, identity semdriver.ResourceIdentity, stamp semreg.PublicationBatch) (map[uint8]*storage.Publisher, error) {
	options := i.config.options.Storage
	if options == nil {
		return nil, nil
	}
	units := i.config.options.Units
	if !options.formed {
		units = units[:1]
	}
	publishers := make(map[uint8]*storage.Publisher, len(units))
	for _, unit := range units {
		block := *options
		if block.formed {
			block.formedUnit = unit
		}
		publisher, err := makeSunSpecStoragePublisher(session, identity, stamp, &block)
		if err != nil {
			return nil, err
		}
		publishers[unit] = publisher
	}
	return publishers, nil
}

// observeSunSpec reads and publishes the units one after the other on the one
// connection, and then the meters with their own unit. A unit that fails keeps
// what it has published and the next one is read. The error is the first
// failure when no unit was published.
func (i *sunSpecInstance) observeSunSpec(ctx context.Context, session *endpointPublicationSession, stores map[uint8]*storage.Publisher, solar *pv.Publisher, meters *meter.Publisher, sourceEpoch string) error {
	var failed error
	units, published := i.config.options.Units, 0
	for index, unit := range units {
		if err := i.access.reconnect(ctx, i.config.tcp.DialTimeout); err != nil {
			// The other units share the connection that is not there.
			for _, unread := range units[index:] {
				i.status.record(unread, huaweiReconnectFailed)
			}
			if failed == nil {
				failed = err
			}
			break
		}
		step, err := i.observeSunSpecUnit(ctx, session, stores[unit], solar, meters, sourceEpoch, unit)
		i.status.record(unit, step)
		if err == nil {
			published++
		} else if failed == nil {
			failed = err
		}
	}
	if published == 0 {
		return failed
	}
	if published < len(units) {
		// A unit that did not answer can have cost the connection, which the
		// settings and the meters use.
		_ = i.access.reconnect(ctx, i.config.tcp.DialTimeout)
	}
	return i.publishExternalSunSpecMeters(ctx, session, meters, sourceEpoch)
}

// observeSunSpecUnit reads and publishes one unit. The first chain of a unit
// also starts its native settings. A failure returns the step it ended.
func (i *sunSpecInstance) observeSunSpecUnit(ctx context.Context, session *endpointPublicationSession, store *storage.Publisher, solar *pv.Publisher, meters *meter.Publisher, sourceEpoch string, unit uint8) (string, error) {
	snapshot, err := i.acquireSunSpec(ctx, unit)
	if err != nil {
		return huaweiRefreshFailed, deviceFailure(err)
	}
	receipt := sunSpecReceipt(snapshot, sourceEpoch, time.Now(), i.access.connectedAt)
	if i.writers[unit] == nil {
		settings, err := i.nativeSettingsSnapshot(snapshot)
		if err != nil {
			return huaweiPublicationFailed, err
		}
		writer := limits.NewSunSpecByHand(limits.Config{
			Access: i.access,
			Inverters: []limits.Inverter{{
				Unit: unit, Label: sunSpecUnitLabel(i.config.options.Label, unit), Base: sunSpecBase,
			}},
		})
		if err := limits.StartSunSpecFromChain(ctx, session, writer, settings); err != nil {
			return huaweiPublicationFailed, fmt.Errorf("start SunSpec native settings: %w", err)
		}
		if i.writers == nil {
			i.writers = make(map[uint8]*limits.SunSpecByHand)
		}
		i.writers[unit] = writer
	}
	if err := i.publishSunSpec(ctx, session, store, solar, meters, sourceEpoch, unit, snapshot, receipt); err != nil {
		return huaweiPublicationFailed, err
	}
	return "", nil
}
