package driver

import (
	"context"
	"errors"
	"strings"

	"github.com/Project-Helianthus/helianthus-modbusreg/driver/certification"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/meter"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/storage"
	"github.com/Project-Helianthus/helianthus-modbusreg/huawei"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func huaweiSource(stamp semreg.PublicationBatch, family string) semreg.SourceDescriptor {
	registry := sunSpecEvidence("registry.huawei.readonly-provider", family)
	registry.Contract = "modbus.huawei/v1"
	return semreg.SourceDescriptor{
		SourceID: stamp.SourceID, SourceEpochID: stamp.SourceEpochID, ProtocolID: "modbus.huawei",
		ProfileID: semreg.DefinitionID(family), ProfileVersion: "1", RegistryEvidence: registry,
		StartedAt: stamp.ObservedAt, State: semreg.SourceCurrent, Revision: "1",
	}
}

func huaweiMeterPath(family string) meter.Path {
	switch family {
	case "huawei.smartlogger":
		return meter.PathLogger
	case "huawei.emma":
		return meter.PathEMMA
	default:
		return meter.PathSDongle
	}
}

func makeHuaweiStorage(identity semdriver.ResourceIdentity, session semdriver.Session, stamp semreg.PublicationBatch, label string, options *huaweiStorageOptions) (*storage.Publisher, error) {
	childSlot := ""
	if options.formed {
		childSlot = label
	}
	scope := identity.Scope()
	batteries := make([]storage.HuaweiBattery, len(options.Batteries))
	for index, battery := range options.Batteries {
		batteries[index] = storage.HuaweiBattery{Unit: battery.Unit, Battery: battery.Battery}
	}
	return storage.New(storage.Config{
		Installation: scope.Installation, Driver: scope.Driver, Instance: scope.Instance, Bridge: scope.Bridge,
		System: options.System, Huawei: batteries, HuaweiChildSlot: childSlot, EMMASite: options.EMMASite, Freshness: options.Freshness,
		First: stamp.DriverGeneration == "1",
	}, identity, session)
}

func makeHuaweiMeter(identity semdriver.ResourceIdentity, path meter.Path, label string, options *huaweiMeterOptions) (*meter.Publisher, error) {
	childSlot := ""
	if options.formed {
		childSlot = label
	}
	scope := identity.Scope()
	meters := make([]meter.HuaweiMeter, len(options.Meters))
	for index, operand := range options.Meters {
		meters[index] = meter.HuaweiMeter{Path: path, Unit: operand.Unit, Slot: operand.Slot, Role: meter.Role(operand.Role), GridConnection: operand.GridConnection}
	}
	points := make([]meter.HuaweiGridPoint, len(options.GridPoints))
	for index, operand := range options.GridPoints {
		points[index] = meter.HuaweiGridPoint{Path: path, Slot: operand.Slot, GridConnection: operand.GridConnection}
	}
	return meter.New(meter.Config{
		Installation: scope.Installation, Driver: scope.Driver, Instance: scope.Instance, Bridge: scope.Bridge,
		Site: meter.Site{Slot: options.Site, GridConnections: options.GridConnections}, Huawei: meters, HuaweiChildSlot: childSlot, GridPoints: points, Freshness: options.Freshness,
	}, identity)
}

func publishHuaweiMeter(ctx context.Context, session *endpointPublicationSession, owner *meter.Publisher, family string, cycle huawei.ProviderCycle, receipt storage.Receipt) error {
	stamp, err := session.Prepare(nil)
	if err != nil {
		return err
	}
	reading := sunSpecEvidence("evidence.huawei.register_acquisition", strings.Join(receipt.Evidence, "\n"))
	reading.Contract = "modbus.huawei/v1"
	template := tcpFactTemplate(stamp, reading, receipt)
	publication, err := owner.Publish(meter.Input{Huawei: []meter.HuaweiCycle{{Path: huaweiMeterPath(family), Cycle: cycle}}, Template: template})
	if err != nil {
		return err
	}
	if err := owner.Register(session.Native(), publication); err != nil {
		return err
	}
	if len(publication.Nodes) == 0 {
		return nil
	}
	cut, err := session.SemanticInput().Capture(ctx, semdriver.Filter{Assets: []semreg.AssetID{stamp.AssetID}})
	if err != nil {
		return err
	}
	batch, err := session.Prepare(func(batch *semreg.PublicationBatch) {
		registry := sunSpecEvidence("registry.huawei.meter.mapping", cycle.ProviderID)
		registry.Contract = "modbus.huawei/v1"
		graph := tcpPublicationGraph{protocol: "modbus.huawei", family: "meter", profile: semreg.DefinitionID(family), registry: registry}
		for _, node := range publication.Nodes {
			graph.nodes = append(graph.nodes, tcpPublicationNode(node))
		}
		for _, fact := range publication.Facts {
			graph.facts = append(graph.facts, tcpPublicationFact{resource: fact.Node.ID, candidate: fact.Candidate})
		}
		graph.fillBatch(batch, stamp, template.Origin, existingTCPResources(cut))
		session.updateGraph(batch)
		updateMeterRelations(batch, cut, publication.Relations())
		endUnconfiguredMeterRelations(batch, cut, owner)
	})
	if err != nil {
		return err
	}
	tx, err := session.Publisher().Begin(ctx)
	if err != nil {
		return err
	}
	for _, link := range publication.Links {
		if err := tx.StageLink(link); err != nil {
			return errors.Join(err, tx.Abort(ctx))
		}
	}
	if err := certification.StageTakeover(ctx, tx, batch, session.SemanticInput); err != nil {
		return errors.Join(err, tx.Abort(ctx))
	}
	if err := owner.StageAccuracy(tx, &batch, publication, session.Native().Root()); err != nil {
		return errors.Join(err, tx.Abort(ctx))
	}
	if err := tx.Stage(batch); err != nil {
		return errors.Join(err, tx.Abort(ctx))
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	session.rememberGraph(batch)
	return nil
}
