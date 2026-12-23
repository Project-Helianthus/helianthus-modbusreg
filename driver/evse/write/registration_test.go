package write

import (
	"context"
	"testing"

	"github.com/Project-Helianthus/helianthus-modbusreg/driver/evse/reader"
	"github.com/Project-Helianthus/helianthus-modbusreg/tesla"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func TestTheExecutorExistsWhileTheWriterRunsAndIsGoneAfterStop(t *testing.T) {
	r := newRig(t)
	live := r.session.live()
	routes := r.session.recordedRoutes()
	sources := r.session.recordedSources()
	if len(live) != 3 || len(routes) != 3 || len(sources) != 2 {
		t.Fatalf("executors %d routes %d sources %d", len(live), len(routes), len(sources))
	}
	route := routes[0]
	source := sources[0]
	want := r.dispatch().Route
	if route.Route != want || route.Operation != definition(OperationID) || live[0].route.Route != want {
		t.Fatalf("route %+v", route)
	}
	if route.Owner.PathKey != PathKey || source.PathKey != PathKey || route.For.Key.FactID != ArgumentID {
		t.Fatalf("owner %+v source %+v", route.Owner, source)
	}
	if text := route.For.Key.Dimensions[0]; text.ID != DimensionID || *text.Value.Text != r.pub.Connector {
		t.Fatalf("the route is not on the connector: %+v", text)
	}
	if route.Limits != nil || source.Limits != nil || source.Priority != 0 {
		t.Fatal("the route declares a limit or a priority of its own")
	}
	if report := r.writer.Stop(context.Background()); !report.Confirmed {
		t.Fatalf("%+v", report)
	}
	if supply := routes[1]; supply.Operation != definition(SupplyOperationID) || live[1].route.Route != supply.Route ||
		supply.For.Key.FactID != SupplyArgumentID || sources[1].For.Key.FactID != SupplyArgumentID || sources[1].PathKey != PathKey ||
		supply.Route.CapabilityInstance != r.pub.CapabilityInstanceIdentifier(reader.SetSupply) ||
		supply.Route.ServiceInstance != r.pub.ServiceInstanceIdentifier(reader.ReadEVSE) {
		t.Fatalf("supply route %+v", supply)
	}
	if dimension := routes[1].For.Key.Dimensions[0]; dimension.ID != SupplyDimensionID || *dimension.Value.Text != r.pub.EVSE {
		t.Fatalf("the supply route is not on the charger: %+v", dimension)
	}
	// The setter with a lifetime writes the element of the allocated current and
	// shares its source.
	if expiry := routes[2]; expiry.Operation != definition(ExpiryOperationID) || live[2].route.Route != expiry.Route || expiry.For.Key.FactID != ArgumentID ||
		expiry.Route.CapabilityInstance != r.pub.CapabilityInstanceIdentifier(reader.SetAllocatedWithExpiry) ||
		expiry.Route.ServiceInstance != r.pub.ServiceInstanceIdentifier(reader.SetAllocatedWithExpiry) {
		t.Fatalf("expiry route %+v", expiry)
	}
	if len(r.session.live()) != 0 {
		t.Fatal("the executor is still registered after stop")
	}
	r.seed(idle(32), 990)
	if result := r.apply(amperes("16", 0)); result.Reason != ReasonStopped {
		t.Fatalf("%q", result.Reason)
	}
	r.wantLog()
}

// The session commits a transaction only with a staged batch. The transaction
// of the start stages one, and the double refuses a commit without it as the
// host does.
func TestTheStartTransactionStagesTheBatchTheSessionRequires(t *testing.T) {
	r := newRig(t)
	routeBatches := r.session.recordedRouteBatches()
	if len(routeBatches) != 1 || routeBatches[0] != 1 {
		t.Fatalf("batches staged with the route: %v", routeBatches)
	}
	tx, err := r.session.Publisher().Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.DeclareSource(r.session.recordedSources()[0]); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(context.Background()); err == nil {
		t.Fatal("a commit with no staged batch was accepted")
	}
}

// A configuration without a t28 window keeps its reads, has no setter, no route
// and no executor, and sends nothing.
func TestAConfigurationWithoutASetterRegistersNoExecutor(t *testing.T) {
	r := newRig(t, withoutReadbackWindow)
	if r.reader.CurrentLimitWritable() {
		t.Fatal("the build is writable")
	}
	live := r.session.live()
	routes := r.session.recordedRoutes()
	sources := r.session.recordedSources()
	if len(live) != 0 || len(routes) != 0 || len(sources) != 0 {
		t.Fatalf("executors %d routes %d sources %d", len(live), len(routes), len(sources))
	}
	waitFor(t, "the reads to be published", func() bool { return len(r.session.publishedBatches()) > 0 })
	result := r.apply(amperes("16", 0))
	if result.Level != LevelFailedNoContact || result.Reason != ReasonNotWritable {
		t.Fatalf("%s %q", result.Level, result.Reason)
	}
	r.wantLog()
}

// The reader does not publish the setter capability, so the writer declares a
// route to a capability instance that the reader has not published. That is the
// named gap of this row, kept as a test of the published batches.
func TestTheReaderStillPublishesNoSetterCapability(t *testing.T) {
	r := newRig(t)
	r.seed(idle(32), 990)
	r.apply(amperes("16", 0))
	for _, batch := range r.session.publishedBatches() {
		for _, c := range batch.CapabilityUpserts {
			if c.Definition.ID == CapabilityID {
				t.Fatal("the setter capability is published")
			}
		}
	}
}

func TestAFailedRouteCommitFailsTheStartAndRegistersNothing(t *testing.T) {
	r := newRig(t)
	w, err := NewWriter(Config{Reader: r.reader, Publication: r.pub, ClockEpoch: "clock:writer", Clock: r.clk})
	if err != nil {
		t.Fatal(err)
	}
	r.session.mu.Lock()
	r.session.routeErr = context.Canceled
	r.session.mu.Unlock()
	before := len(r.session.live())
	if err := w.Start(context.Background(), r.session); err == nil {
		t.Fatal("the start succeeded with no route")
	}
	if len(r.session.live()) != before {
		t.Fatal("an executor was registered without a route")
	}
	var _ driver.Instance = w
}

func withoutReadbackWindow(c *reader.ChargerConfig) {
	delete(c.Windows, tesla.FC100OperationWCGetProvisional)
}
