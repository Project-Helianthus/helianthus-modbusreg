package driver

import (
	"context"
	"strconv"

	"github.com/Project-Helianthus/helianthus-modbusreg/driver/limits"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/pv"
	"github.com/Project-Helianthus/helianthus-modbusreg/huawei"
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

	if len(inverters) > 0 {
		owner := &limits.HuaweiActive{Inverters: inverters, Access: i.access}
		if err := owner.Start(ctx, session); err != nil {
			return err
		}
		i.active = owner
	}
	if len(systems) > 0 {
		owner := &limits.HuaweiExport{Systems: systems, Access: i.access}
		if err := owner.Start(ctx, session); err != nil {
			return err
		}
		i.export = owner
	}
	return nil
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
