package driver

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/Project-Helianthus/helianthus-modbusreg/driver/certification"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/meter"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/storage"
	"github.com/Project-Helianthus/helianthus-modbusreg/sunspec"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func makeSunSpecMeterPublisher(identity semdriver.ResourceIdentity, unit uint8, options *sunSpecMeterOptions) (*meter.Publisher, error) {
	scope := identity.Scope()
	segments := make([]meter.SunSpecMeter, len(options.Meters))
	for index, segment := range options.Meters {
		segments[index] = meter.SunSpecMeter{
			Unit: segment.addressedUnit(unit), Position: segment.Position, Role: meter.Role(segment.Role), GridConnection: segment.GridConnection,
		}
	}
	return meter.New(meter.Config{
		Installation: scope.Installation, Driver: scope.Driver, Instance: scope.Instance, Bridge: scope.Bridge,
		Site: meter.Site{Slot: options.Site, GridConnections: options.GridConnections}, SunSpec: segments, Freshness: options.Freshness,
	}, identity)
}

func (i *sunSpecInstance) publishSunSpecMeter(ctx context.Context, session *endpointPublicationSession, owner *meter.Publisher, unit uint8, snapshot sunspec.ChainSnapshot, receipt storage.Receipt, revision sunspec.SchemaRevision) error {
	stamp, err := session.Prepare(nil)
	if err != nil {
		return err
	}
	reading := sunSpecEvidence("evidence.sunspec.register_acquisition", strings.Join(receipt.Evidence, "\n"))
	template := tcpFactTemplate(stamp, reading, receipt)
	publication, err := owner.Publish(meter.Input{SunSpec: []meter.SunSpecUnit{{Unit: unit, Snapshot: snapshot}}, Template: template})
	if err != nil {
		if !slices.Contains(i.config.options.Units, unit) {
			// A rejected external meter evaluation leaves its prior receipt in place.
			return nil
		}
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
		graph := tcpPublicationGraph{sunSpecRevision: revision, family: "meter", profile: "sunspec.meter.monitoring"}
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
