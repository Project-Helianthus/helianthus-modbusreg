package write

import (
	"context"
	"errors"
	"fmt"

	"github.com/Project-Helianthus/helianthus-modbusreg/driver/evse/reader"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/operation"
)

// PathKey is the durable key of the sources this writer declares for the
// allocated current of its connector and the supply state of its charger.
const PathKey = "tesla.wc3.provisional_current_limit"

func (w *Writer) element(node driver.NodeRef) driver.Element {
	text := w.cfg.Publication.ConnectorSettingSubject()
	return driver.Element{Subject: node, Key: semreg.FactKey{
		PackID: evsePack.ID, PackVersion: evsePack.Version, FactID: ArgumentID,
		Dimensions: []semreg.Dimension{{ID: DimensionID, Value: semreg.Value{Kind: semreg.ValueText, Text: &text}}},
	}}
}

func (w *Writer) supplyElement(node driver.NodeRef) driver.Element {
	text := w.cfg.Publication.EVSESettingSubject()
	return driver.Element{Subject: node, Key: semreg.FactKey{
		PackID: evsePack.ID, PackVersion: evsePack.Version, FactID: SupplyArgumentID,
		Dimensions: []semreg.Dimension{{ID: SupplyDimensionID, Value: semreg.Value{Kind: semreg.ValueText, Text: &text}}},
	}}
}

func (w *Writer) routeOf(node driver.NodeRef, element driver.Element, operationID semreg.DefinitionID, capability reader.Capability) driver.SettingRoute {
	p := w.cfg.Publication
	return driver.SettingRoute{
		For: element, Operation: definition(operationID),
		Owner: driver.SourceRef{For: element, Producer: node, PathKey: PathKey},
		Route: operation.Route{
			CapabilityInstance: p.CapabilityInstanceIdentifier(capability), ServiceInstance: p.ServiceInstanceIdentifier(capability),
			BindingID: p.BindingIdentifier(), SourceID: p.Source, SourceEpochID: p.Epoch, DriverGeneration: w.generation(),
		},
	}
}

// Start declares the sources of the allocated current of the connector and of
// the supply state of the charger and the setting routes of the three operations
// in its own transaction on the session of the reader, then registers the
// executor of each. It starts after the reader. Where the setter is not
// available for the configuration, nothing is declared and no executor is registered;
// the reads of the reader are unchanged.
func (w *Writer) Start(ctx context.Context, session driver.Session) (err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	switch {
	case ctx == nil || session == nil:
		return errors.New("charger writer requires a context and a session")
	case w.running || w.fenced.Load():
		return errors.New("charger writer already started or stopped")
	}
	w.session, w.running = session, true
	defer func() {
		// A writer whose start failed has no registered executor to command
		// through and sends nothing.
		if err != nil {
			w.running, w.session = false, nil
		}
	}()
	if !w.cfg.Reader.CurrentLimitWritable() {
		return nil
	}
	// The session stamps its own asset, source, epoch and generation on the
	// route and on what the reader published; the writer compares guards and
	// finds its candidate against them.
	stamp, err := session.Prepare(nil)
	if err != nil {
		return fmt.Errorf("charger writer session: %w", err)
	}
	w.id = identity{asset: stamp.AssetID, source: stamp.SourceID, epoch: stamp.SourceEpochID, generation: stamp.DriverGeneration}
	node := session.Native().Root()
	routes := []driver.SettingRoute{
		w.routeOf(node, w.element(node), OperationID, reader.SetAllocated),
		w.routeOf(node, w.supplyElement(node), SupplyOperationID, reader.SetSupply),
		w.routeOf(node, w.element(node), ExpiryOperationID, reader.SetAllocatedWithExpiry),
	}
	tx, err := session.Publisher().Begin(ctx)
	if err != nil {
		return fmt.Errorf("charger writer route: %w", err)
	}
	// The session commits a transaction only with a staged batch, so the
	// transaction stages the session's own batch, which carries no record: the
	// sources and the routes are what it declares. The two operations of the
	// allocated current write one element and share its source.
	stages := []error{tx.Stage(stamp)}
	for _, route := range routes[:2] {
		stages = append(stages, tx.DeclareSource(driver.Source{For: route.For, Producer: route.Owner.Producer, PathKey: PathKey}))
	}
	for _, route := range routes {
		stages = append(stages, tx.DeclareSettingRoute(route))
	}
	for _, stage := range stages {
		if stage != nil {
			return fmt.Errorf("charger writer route: %w", errors.Join(stage, tx.Abort(ctx)))
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("charger writer route: %w", err)
	}
	var registered []func()
	unregisterAll := func() {
		for _, unregister := range registered {
			unregister()
		}
	}
	for _, route := range routes {
		unregister, err := session.RegisterExecutor(route, w)
		if err != nil {
			unregisterAll()
			return fmt.Errorf("charger writer executor: %w", err)
		}
		registered = append(registered, unregister)
	}
	w.unregister = unregisterAll
	return nil
}

// FenceWithdrawal ends every later send and renewal without blocking.
func (w *Writer) FenceWithdrawal() {
	w.fenced.Store(true)
	w.runCancel()
}

// Stop removes the executors, ends the renewal and the wait of an end time and
// drains them.
func (w *Writer) Stop(ctx context.Context) driver.CloseReport {
	w.FenceWithdrawal()
	w.mu.Lock()
	w.running = false
	w.disarm()
	w.cancelEnd()
	unregister := w.unregister
	w.unregister = nil
	w.mu.Unlock()
	if unregister != nil {
		unregister()
	}
	drained := make(chan struct{})
	go func() { w.wg.Wait(); close(drained) }()
	select {
	case <-drained:
		return driver.CloseReport{Confirmed: true}
	case <-ctx.Done():
		return driver.CloseReport{Err: ctx.Err()}
	}
}
