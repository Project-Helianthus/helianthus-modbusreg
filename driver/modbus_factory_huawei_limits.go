package driver

import (
	"context"
	"errors"
	"strconv"
	"sync/atomic"

	modbus "github.com/Project-Helianthus/helianthus-modbus"

	"github.com/Project-Helianthus/helianthus-modbusreg/driver/limits"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/pv"
	"github.com/Project-Helianthus/helianthus-modbusreg/huawei"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func (i *huaweiInstance) startHuaweiLimits(ctx context.Context, session semdriver.Session, cycle huawei.ProviderCycle, nodes []pv.Node) error {
	var inverters []limits.ActiveInverter
	var systems []limits.ExportSystem
	if cycle.Gateway.State != huawei.ProviderGatewayIdentified || cycle.Gateway.Generation != cycle.Generation {
		return nil
	}
	for _, child := range cycle.Children {
		if child.Evidence != huawei.ProviderEvidenceCurrent || child.IdentifiedGeneration != cycle.Generation || child.Catalog == nil {
			continue
		}
		card, ok := child.Catalog.Row()
		if !ok {
			continue
		}
		label := strconv.Itoa(int(child.UnitID))
		slot := string(i.plan.Instance) + "/" + label
		for _, node := range nodes {
			if node.Key.Kind == "resource.inverter" && node.Key.Anchor.Slot == slot+"#1" {
				inverters = append(inverters, limits.ActiveInverter{
					Unit: child.UnitID, Label: label, Card: card.Card, Path: string(cycle.Path), Resource: node.Ref.ID,
				})
			}
			if node.Key.Kind == "resource.pv_system" && node.Key.Anchor.Slot == slot {
				systems = append(systems, limits.ExportSystem{
					Unit: child.UnitID, Label: label, Card: card.Card, Path: string(cycle.Path), Resource: node.Ref.ID,
				})
			}
		}
	}
	systems = i.gatewayExportSystem(cycle, nodes, systems)
	access := &huaweiSettingAccess{tcpRegisterAccess: i.access, admitted: cycle, latest: &i.latest}

	var startErr error
	for _, inverter := range inverters {
		if i.active[inverter.Resource] != nil {
			continue
		}
		owner := &limits.HuaweiActive{Inverters: []limits.ActiveInverter{inverter}, Access: access}
		if err := owner.Start(ctx, session); err != nil {
			startErr = errors.Join(startErr, err)
			continue
		}
		if i.active == nil {
			i.active = make(map[semreg.ResourceID]*limits.HuaweiActive)
		}
		i.active[inverter.Resource] = owner
	}
	for _, system := range systems {
		if i.export[system.Resource] != nil {
			continue
		}
		owner := &limits.HuaweiExport{Systems: []limits.ExportSystem{system}, Access: access}
		if err := owner.Start(ctx, session); err != nil {
			startErr = errors.Join(startErr, err)
			continue
		}
		if i.export == nil {
			i.export = make(map[semreg.ResourceID]*limits.HuaweiExport)
		}
		i.export[system.Resource] = owner
	}
	return startErr
}

func (i *huaweiInstance) gatewayExportSystem(cycle huawei.ProviderCycle, nodes []pv.Node, systems []limits.ExportSystem) []limits.ExportSystem {
	gateway := cycle.Gateway
	floor, ok := huawei.DecideHuaweiGatewaySelection(huawei.GatewaySelectionInput{
		Family: gateway.Class, Scope: huawei.GatewayScope{Endpoint: huawei.GatewayEndpointSelf, Unit: gateway.UnitID},
		Model: gateway.Model, Software: gateway.Firmware,
	}).Floor()
	if !ok || len(floor.Editions) != 1 {
		return systems
	}
	slot := i.config.options.PV.System
	if slot == "" {
		slot = string(i.plan.Instance)
	}
	for _, node := range nodes {
		if node.Key.Kind == "resource.pv_system" && node.Key.Anchor.Slot == slot {
			return append(systems, limits.ExportSystem{
				Unit: gateway.UnitID, Label: "gateway", Card: floor.Editions[0].ID, Path: string(cycle.Path), Resource: node.Ref.ID,
			})
		}
	}
	return systems
}

// huaweiSettingAccess keeps qualification attached to the original owner
// even while the endpoint refreshes native observations.
type huaweiSettingAccess struct {
	*tcpRegisterAccess
	admitted huawei.ProviderCycle
	latest   *atomic.Pointer[huawei.ProviderCycle]
}

func (a *huaweiSettingAccess) WriteMultiple(ctx context.Context, unit uint8, address uint16, registers []uint16, permit modbus.RegisterWriteAdmission) (modbus.WriteMultipleRegistersAcknowledgement, error) {
	return a.tcpRegisterAccess.WriteMultiple(ctx, unit, address, registers, func(request modbus.RegisterWriteAdmissionRequest) bool {
		return permit != nil && currentHuaweiSettingIdentity(a.admitted, a.latest.Load(), request.UnitID) && permit(request)
	})
}

func currentHuaweiSettingIdentity(admitted huawei.ProviderCycle, latest *huawei.ProviderCycle, unit uint8) bool {
	if latest == nil || latest.Path != admitted.Path || latest.Generation < admitted.Generation ||
		latest.Gateway.State != huawei.ProviderGatewayIdentified || latest.Gateway.Generation != latest.Generation {
		return false
	}
	before, now := admitted.Gateway, latest.Gateway
	if before.CardID != now.CardID || before.Class != now.Class || before.UnitID != now.UnitID || before.Model != now.Model || before.Firmware != now.Firmware {
		return false
	}
	if unit == now.UnitID {
		return true
	}
	prior, ok := admitted.Child(unit)
	if !ok || prior.Catalog == nil {
		return false
	}
	current, ok := latest.Child(unit)
	if !ok || current.Catalog == nil || current.Evidence != huawei.ProviderEvidenceCurrent || current.IdentifiedGeneration != latest.Generation {
		return false
	}
	oldRow, oldFound := prior.Catalog.Row()
	newRow, newFound := current.Catalog.Row()
	oldBuild, _ := prior.Catalog.Build()
	newBuild, _ := current.Catalog.Build()
	return oldFound && newFound && prior.ProfileID == current.ProfileID &&
		oldRow.Card == newRow.Card && oldRow.Identifier == newRow.Identifier && oldBuild == newBuild &&
		prior.Catalog.ModelText() == current.Catalog.ModelText() &&
		prior.Catalog.FirmwareText() == current.Catalog.FirmwareText()
}
