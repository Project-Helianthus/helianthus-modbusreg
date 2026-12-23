package driver

import (
	"context"
	"errors"
	"strconv"
	"strings"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/limits"
	"github.com/Project-Helianthus/helianthus-modbusreg/huawei"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func (i *huaweiInstance) startHuaweiStorageLimits(ctx context.Context, out huaweiPublishers, cycle huawei.ProviderCycle) error {
	options := i.config.options.HuaweiStorage
	if options.formed || cycle.Gateway.State != huawei.ProviderGatewayIdentified || cycle.Gateway.Generation != cycle.Generation || options.System == "" {
		return nil
	}
	system, err := huaweiStorageSystem(ctx, out.session, options.System)
	if err != nil || system == "" {
		return err
	}
	var startErr error
	for _, cfg := range options.Batteries {
		if i.storageLimits[cfg.Unit] != nil {
			continue
		}
		for _, child := range cycle.Children {
			if child.UnitID != cfg.Unit || child.Evidence != huawei.ProviderEvidenceCurrent || child.IdentifiedGeneration != cycle.Generation ||
				child.Catalog == nil || !huaweiBatteryPresent(child.Reading) {
				continue
			}
			card, ok := child.Catalog.Row()
			if !ok {
				continue
			}
			rows, err := huawei.Bound(card.Card)
			if err != nil {
				startErr = errors.Join(startErr, err)
				continue
			}
			if len(rows) == 0 {
				continue
			}
			if err := i.startHuaweiStorageOwner(ctx, out, cycle, child.UnitID, card.Card, system, rows); err != nil {
				startErr = errors.Join(startErr, err)
				continue
			}
		}
	}
	return startErr
}

func huaweiBatteryPresent(reading huawei.SUN2000MonitoringReading) bool {
	for _, fact := range reading.Facts() {
		if fact.Index == 0 && (strings.HasSuffix(fact.Key, ".storage.37000") || strings.HasSuffix(fact.Key, ".storage.37741")) &&
			fact.Availability == huawei.FactValue && !fact.Retained && fact.Value.Coefficient != 0 {
			return true
		}
	}
	return false
}

func huaweiStorageSystem(ctx context.Context, session semdriver.Session, slot string) (semreg.ResourceID, error) {
	stamp, err := session.Prepare(nil)
	if err != nil {
		return "", err
	}
	cut, err := session.SemanticInput().Capture(ctx, semdriver.Filter{Assets: []semreg.AssetID{stamp.AssetID}})
	if err != nil {
		return "", err
	}
	for _, snapshot := range cut.Snapshots {
		for _, resource := range snapshot.Resources {
			if resource.Kind == "resource.storage_system" && resource.State == semreg.ResourceCurrent &&
				resource.Anchor.Slot != nil && *resource.Anchor.Slot == slot {
				return resource.ResourceID, nil
			}
		}
	}
	return "", nil
}

func (i *huaweiInstance) startHuaweiStorageOwner(ctx context.Context, out huaweiPublishers, cycle huawei.ProviderCycle, unit uint8, card string, system semreg.ResourceID, rows []huawei.StorageRow) error {
	identity := out.identity
	scope := identity.Scope()
	slot := "storage-control-" + strconv.Itoa(int(unit))
	id, err := identity.Allocate(semdriver.NodeKey{
		Installation: scope.Installation, Driver: scope.Driver, Instance: scope.Instance, Kind: "resource.storage_interface",
		Anchor: semdriver.AnchorKey{Parent: system, Slot: slot},
	})
	if err != nil {
		return err
	}
	access := &huaweiSettingAccess{tcpRegisterAccess: i.access, admitted: cycle, latest: &i.latest}
	owner := &limits.Family{
		Card: card, Unit: unit, Path: string(cycle.Path), Image: huaweiStorageRegisterImage{access: access, rows: rows},
		Managed: &limits.HuaweiStorageAttachment{
			Interface: id, System: system, Slot: slot, Freshness: i.config.options.HuaweiStorage.Freshness,
		},
	}
	if err := owner.Start(ctx, out.session); err != nil {
		return err
	}
	if i.storageLimits == nil {
		i.storageLimits = make(map[uint8]*limits.Family)
	}
	i.storageLimits[unit] = owner
	return nil
}

type huaweiStorageRegisterImage struct {
	access limits.Registers
	rows   []huawei.StorageRow
}

func (a huaweiStorageRegisterImage) Write(ctx context.Context, command huawei.ControlWrite, words []uint16) ([]uint16, error) {
	admit := func(req modbus.RegisterWriteAdmissionRequest) bool {
		actual := command
		actual.Unit, actual.Function, actual.Address, actual.Quantity = req.UnitID, uint8(req.Function), req.Address, req.Quantity
		return actual == command && huawei.AdmitStorageControlWrite(actual)
	}
	for _, row := range a.rows {
		if row.Offset != int(command.Address) || row.Quantity != len(words) {
			continue
		}
		if _, err := a.access.WriteMultiple(ctx, command.Unit, command.Address, words, admit); err != nil {
			return nil, err
		}
		if !row.WayBack {
			return nil, nil
		}
		return a.access.ReadHolding(ctx, command.Unit, command.Address, command.Quantity)
	}
	return nil, errors.New("storage setting row was not bound for Huawei")
}
