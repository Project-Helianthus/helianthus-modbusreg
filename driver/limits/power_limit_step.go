package limits

import (
	"context"
	"errors"
	"math/big"
	"reflect"
	"strconv"
	"strings"

	"github.com/Project-Helianthus/helianthus-modbusreg/sunspec"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

const (
	fieldPctScale  = "der.control.scale.active_power_limit"
	fieldStorScale = "storage.scale.charge_discharge_rate"
	reasonOffStep  = "off_step"
)

// powerGrid is the set of watts a percentage register can hold: the whole
// multiples, from zero, of bound x 10^scale / 100.
type powerGrid struct {
	bound  sunspec.Decimal
	scale  int16
	scaled bool
}

func gridOf(decoded sunspec.DecodedModel, scaleField string, bound sunspec.Decimal) powerGrid {
	grid := powerGrid{bound: bound}
	if fact, ok := decoded.Fact(scaleField); ok && fact.Value.State() == sunspec.ValueValid {
		if scale, signed := fact.Value.Signed(); signed {
			grid.scale, grid.scaled = int16(scale), true
		}
	}
	return grid
}

// step is false when the scale is not established or a SemReg decimal cannot
// hold the step.
func (g powerGrid) step() (semreg.Decimal, bool) {
	if !g.scaled || g.bound.Coefficient <= 0 {
		return semreg.Decimal{}, false
	}
	return wattsProduct(sunspec.Decimal{Coefficient: 1, Exponent: g.scale}, g.bound)
}

// holds reports whether a register of this grid can hold exactly watts.
func (g powerGrid) holds(watts semreg.Decimal) bool {
	if !g.scaled || g.bound.Coefficient <= 0 {
		return false
	}
	step := scaledRat(big.NewInt(g.bound.Coefficient), int64(g.bound.Exponent)+int64(g.scale)-2)
	return new(big.Rat).Quo(wattsRat(watts), step).IsInt()
}

func (g powerGrid) limits(material string) *driver.ValueLimits {
	min, top := wattsQuantity(semreg.Decimal{Coefficient: "0"}), wattsQuantity(nativeDecimal(g.bound))
	limits := &driver.ValueLimits{Min: &min, Max: &top, Origin: driver.LimitDeviceQuery, Evidence: ordered(Evidence(semreg.ContractKernelV1, kindRequest, material))}
	if number, ok := g.step(); ok {
		step := wattsQuantity(number)
		limits.Step = &step
	}
	return limits
}

// routeChange replaces the route of one limit after its rating or scale changed.
type routeChange struct {
	index      int
	published  operationRoute
	local      driver.SettingRoute
	capability func(batchStamp, []semreg.EvidenceRef) semreg.CapabilityInstance
}

// operationRoute is one route as the driver declared it and as the host
// published it, with the number of routes it replaced.
type operationRoute struct {
	local, stamped driver.SettingRoute
	replaced       int
}

// changedRoute reports whether next states other limits than the published
// route, and names the capability instance that carries the replacement.
func changedRoute(published operationRoute, next driver.SettingRoute) (driver.SettingRoute, bool) {
	if reflect.DeepEqual(published.local.Limits, next.Limits) {
		return driver.SettingRoute{}, false
	}
	next.Route.CapabilityInstance += semreg.CapabilityInstanceID(":step:" + strconv.Itoa(published.replaced+1))
	return next, true
}

// replaceRoutes publishes the changed routes in one commit and returns each as
// the host published it. SemReg keeps a declared route for the whole driver
// generation, so a second route of the same capability instance would be
// ambiguous. Each replacement therefore belongs to a new capability instance,
// and the earlier instance is withdrawn.
func replaceRoutes(ctx context.Context, session driver.Session, asset semreg.AssetID, changes []routeChange) ([]operationRoute, error) {
	cut, err := session.SemanticInput().Capture(ctx, driver.Filter{Assets: []semreg.AssetID{asset}})
	if err != nil {
		return nil, err
	}
	evidence := make([][]semreg.EvidenceRef, len(changes))
	for i, change := range changes {
		if evidence[i] = activationEvidence(cut, change.published.stamped.Route.CapabilityInstance); evidence[i] == nil {
			return nil, errors.New("sunspec limit capability was not captured")
		}
	}
	probe, err := session.Prepare(nil)
	if err != nil {
		return nil, err
	}
	stamp := batchStamp{asset: probe.AssetID, source: probe.SourceID, epoch: probe.SourceEpochID, generation: probe.DriverGeneration}
	batch, err := session.Prepare(func(b *semreg.PublicationBatch) {
		for i, change := range changes {
			b.CapabilityUpserts = append(b.CapabilityUpserts, change.capability(stamp, evidence[i]))
			b.CapabilityWithdrawals = append(b.CapabilityWithdrawals, change.published.local.Route.CapabilityInstance)
		}
	})
	if err != nil {
		return nil, err
	}
	tx, err := session.Publisher().Begin(ctx)
	if err != nil {
		return nil, err
	}
	stages := []error{tx.Stage(batch)}
	for _, change := range changes {
		route := change.local
		stages = append(stages, tx.DeclareSource(driver.Source{For: route.For, Producer: route.Owner.Producer, PathKey: route.Owner.PathKey, Limits: route.Limits}), tx.DeclareSettingRoute(route))
	}
	if err = errors.Join(stages...); err != nil {
		return nil, errors.Join(err, tx.Abort(ctx))
	}
	if err = tx.Commit(ctx); err != nil {
		return nil, err
	}
	if cut, err = session.SemanticInput().Capture(ctx, driver.Filter{Assets: []semreg.AssetID{asset}}); err != nil {
		return nil, err
	}
	routes := make([]operationRoute, len(changes))
	for i, change := range changes {
		stamped, ok := publishedRoute(cut, change.local.Route.CapabilityInstance)
		if !ok {
			return nil, errors.New("sunspec limit route was not committed")
		}
		routes[i] = operationRoute{local: change.local, stamped: stamped, replaced: change.published.replaced + 1}
	}
	return routes, nil
}

func activationEvidence(cut driver.SemanticCut, id semreg.CapabilityInstanceID) []semreg.EvidenceRef {
	for _, snap := range cut.Snapshots {
		for _, capability := range snap.Capabilities {
			if capability.InstanceID == id {
				return capability.ActivationEvidence
			}
		}
	}
	return nil
}

// publishedRoute finds the route of a capability instance the driver declared.
// The host adds its own suffix after "@".
func publishedRoute(cut driver.SemanticCut, local semreg.CapabilityInstanceID) (driver.SettingRoute, bool) {
	for _, route := range cut.SettingRoutes {
		if id := route.Route.CapabilityInstance; id == local || strings.HasPrefix(string(id), string(local)+"@") {
			return route, true
		}
	}
	return driver.SettingRoute{}, false
}

// registerReplacements moves the executor of each changed route to its
// replacement. The host looks an executor up by the whole route it was
// registered with, limits included. unregister is parallel to the owners.
func registerReplacements(session driver.Session, executor driver.Executor, changes []routeChange, unregister []func()) {
	for _, change := range changes {
		unregister[change.index]()
		next, err := session.RegisterExecutor(change.local, executor)
		if err != nil {
			// Without an executor the host refuses the limit before any send.
			next = func() {}
		}
		unregister[change.index] = next
	}
}

// restate publishes the limits of the latest device read when the route states
// others. A failure leaves the published route, and the next dispatch reads the
// device again.
func (f *SunSpecPv) restate(ctx context.Context, own owner) {
	if f.observed == nil || f.fenced.Load() {
		return
	}
	item, ok, err := f.prepare(*f.observed, own.inv, own.local.For.Subject)
	if err != nil || !ok {
		return
	}
	published := operationRoute{local: own.local, stamped: own.route, replaced: own.replaced}
	next, changed := changedRoute(published, item.local)
	if !changed {
		return
	}
	item.local = next
	for index := range f.owners {
		if f.owners[index].route.Route != own.route.Route {
			continue
		}
		changes := []routeChange{{index: index, published: published, local: next, capability: func(stamp batchStamp, evidence []semreg.EvidenceRef) semreg.CapabilityInstance {
			return pvLimitCapability(item, stamp, evidence)
		}}}
		// The caller's deadline must not separate the commit from the registration.
		routes, err := replaceRoutes(context.WithoutCancel(ctx), f.session, own.asset, changes)
		if err != nil {
			return
		}
		f.owners[index].local, f.owners[index].route, f.owners[index].replaced = routes[0].local, routes[0].stamped, routes[0].replaced
		registerReplacements(f.session, f, changes, f.unreg)
		return
	}
}

// restate publishes the limits of the latest device read for each direction
// whose route states others. A failure leaves the published routes, and the
// next dispatch reads the device again.
func (f *SunSpecStorage) restate(ctx context.Context, battery Battery) {
	if f.observed == nil || f.fenced.Load() {
		return
	}
	var changes []routeChange
	var asset semreg.AssetID
	for index, own := range f.owners {
		if own.battery != battery {
			continue
		}
		items, err := f.prepare(*f.observed, battery, own.local.For.Subject)
		if err != nil {
			return
		}
		published := operationRoute{local: own.local, stamped: own.route, replaced: own.replaced}
		for _, item := range items {
			next, changed := changedRoute(published, item.local)
			if item.owner.direction != own.direction || !changed {
				continue
			}
			item.local, asset = next, own.asset
			changes = append(changes, routeChange{index: index, published: published, local: next, capability: func(stamp batchStamp, evidence []semreg.EvidenceRef) semreg.CapabilityInstance {
				return storageLimitCapability(item, stamp, evidence)
			}})
		}
	}
	if len(changes) == 0 {
		return
	}
	// The caller's deadline must not separate the commit from the registration.
	routes, err := replaceRoutes(context.WithoutCancel(ctx), f.session, asset, changes)
	if err != nil {
		return
	}
	for i, change := range changes {
		own := &f.owners[change.index]
		own.local, own.route, own.replaced = routes[i].local, routes[i].stamped, routes[i].replaced
	}
	registerReplacements(f.session, f, changes, f.unreg)
}
