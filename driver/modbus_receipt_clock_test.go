package driver

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"testing"
	"time"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-modbus/session"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/evse/reader"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/life"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// receiptHostEpoch is the clock epoch of the host that evaluates a cut. No
// receipt of a driver is taken on it, so SemReg has only the clock a receipt
// names to tell its age.
const receiptHostEpoch semreg.ClockEpochID = "clock.epoch.receipt-host"

// liveGrowattEndpoint stamps the recorded serial replies with the local clock,
// as a serial line does.
type liveGrowattEndpoint struct{ growattEndpoint }

func (e liveGrowattEndpoint) Read(ctx context.Context, unit byte, request modbus.ReadRegistersRequest) (modbus.ReadRegistersResponse, modbus.RTUReadEvidence, error) {
	response, evidence, err := e.growattEndpoint.Read(ctx, unit, request)
	evidence.ReceiptWall = time.Now()
	return response, evidence, err
}

// receiptSnapshot returns the snapshot of the first one that holds a candidate
// of every named element.
func receiptSnapshot(t *testing.T, host *nativeTestHost, elements []semreg.DefinitionID) semreg.Snapshot {
	t.Helper()
	ctx := managedStepContext(t)
	for {
		snapshot := host.snapshot(t)
		held := map[semreg.DefinitionID]bool{}
		for _, envelope := range snapshot.Facts {
			held[envelope.Key.FactID] = held[envelope.Key.FactID] || len(envelope.Candidates) != 0
		}
		var missing []semreg.DefinitionID
		for _, element := range elements {
			if !held[element] {
				missing = append(missing, element)
			}
		}
		if len(missing) == 0 {
			return snapshot
		}
		select {
		case <-ctx.Done():
			t.Fatalf("no publication of %v, published %v", missing, held)
		case <-time.After(5 * time.Millisecond):
		}
	}
}

// hostFreshness evaluates a snapshot as the host does, on its own clock epoch
// and at the given instant of clock.utc.
func hostFreshness(t *testing.T, snapshot semreg.Snapshot, at time.Time) map[semreg.CandidateID]semreg.Freshness {
	t.Helper()
	view, err := semreg.EvaluateSnapshot(snapshot, semreg.EvaluationContext{
		EvaluatedAt: semreg.TimePoint{UnixNanoseconds: semreg.Int64(strconv.FormatInt(at.UnixNano(), 10)),
			ClockID: "clock.utc", UncertaintyNS: "0"},
		EvaluateMonotonic: semreg.MonotonicPoint{ClockEpochID: receiptHostEpoch, Nanoseconds: "1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	out := make(map[semreg.CandidateID]semreg.Freshness, len(view.Facts))
	for _, fact := range view.Facts {
		out[fact.CandidateID] = fact.Freshness
	}
	return out
}

// assertReceiptsAge checks every current candidate with a freshness window: it
// is fresh after the cycle and stale at the end of its window.
func assertReceiptsAge(t *testing.T, snapshot semreg.Snapshot) {
	t.Helper()
	now := hostFreshness(t, snapshot, time.Now())
	later := map[int64]map[semreg.CandidateID]semreg.Freshness{}
	checked := 0
	for _, envelope := range snapshot.Facts {
		for _, candidate := range envelope.Candidates {
			if candidate.FreshnessPolicy.FreshForNS == "" {
				continue
			}
			checked++
			element, times := candidate.Key.FactID, candidate.Times
			if times.ReceivedAt.ClockID != "clock.utc" || times.EvaluatedAt.ClockID != "clock.utc" {
				t.Errorf("%s: receipt clock %q, evaluation clock %q", element, times.ReceivedAt.ClockID, times.EvaluatedAt.ClockID)
				continue
			}
			if times.ReceiptMonotonic.ClockEpochID == receiptHostEpoch {
				t.Fatalf("%s: the receipt is on the host epoch", element)
			}
			if got := now[candidate.CandidateID]; got != semreg.FreshnessFresh {
				t.Errorf("%s: %q after the cycle, want fresh", element, got)
			}
			received, err := strconv.ParseInt(string(times.ReceivedAt.UnixNanoseconds), 10, 64)
			if err != nil {
				t.Fatal(err)
			}
			window, err := strconv.ParseInt(string(candidate.FreshnessPolicy.FreshForNS), 10, 64)
			if err != nil {
				t.Fatal(err)
			}
			end := received + window
			if later[end] == nil {
				later[end] = hostFreshness(t, snapshot, time.Unix(0, end))
			}
			if got := later[end][candidate.CandidateID]; got != semreg.FreshnessStale {
				t.Errorf("%s: %q at the end of its window, want stale", element, got)
			}
		}
	}
	if checked == 0 {
		t.Fatal("no current candidate has a freshness window")
	}
}

func receiptSunSpec(t *testing.T, image []uint16, blocks string) semdriver.Config {
	t.Helper()
	peer := startNativePeer(t, image)
	return semdriver.Config{Instance: "solar-east", Enabled: true, Transport: mixedReplayTransport(t, peer.listener),
		Options: json.RawMessage(`{"label":"east","family":"sunspec","units":[1],` + blocks + defaultsPacing + `}`)}
}

func receiptHuawei(t *testing.T, family, units, blocks string, replies map[string][]byte) semdriver.Config {
	t.Helper()
	listener := mixedReplayListener(t)
	go serveDongleReplies(listener, replies)
	return semdriver.Config{Instance: "endpoint-east", Enabled: true, Transport: mixedReplayTransport(t, listener),
		Options: json.RawMessage(fmt.Sprintf(`{"label":"east","family":%q,"units":%s,%s%s}`, family, units, blocks, defaultsPacing))}
}

// connectorSession gives the older charger the station, charger and connector it
// is bound to: its cut names them and its publication states them.
type connectorSession struct{ semdriver.Session }

func connectorResources() []semreg.Resource {
	station, evse := semreg.ResourceID("resource:legacy-station"), semreg.ResourceID("resource:legacy-evse")
	basis := sunSpecEvidence("evidence.configuration", "receipt-clock-connector")
	origin := semreg.OriginRef{OriginID: "origin:receipt-clock-connector", Kind: semreg.OriginOperator, Evidence: []semreg.EvidenceRef{basis}}
	slot := "1"
	resources := []semreg.Resource{
		{ResourceID: "resource:legacy-connector", Kind: reader.KindConn, Anchor: semreg.ResourceAnchor{Class: semreg.AnchorComponent, Parent: &evse}},
		{ResourceID: evse, Kind: reader.KindEVSE, Anchor: semreg.ResourceAnchor{Class: semreg.AnchorComponent, Parent: &station}},
		{ResourceID: station, Kind: reader.KindStation, Anchor: semreg.ResourceAnchor{Class: semreg.AnchorEquipment}},
	}
	for index := range resources {
		resource := &resources[index]
		resource.Anchor.Basis, resource.Anchor.Slot, resource.Anchor.Evidence = semreg.AnchorOperatorSlot, &slot, origin.Evidence
		resource.State, resource.Origin, resource.Revision = semreg.ResourceCurrent, origin, "1"
	}
	return resources
}

func (s connectorSession) Prepare(mutate func(*semreg.PublicationBatch)) (semreg.PublicationBatch, error) {
	if mutate == nil {
		return s.Session.Prepare(nil)
	}
	return s.Session.Prepare(func(batch *semreg.PublicationBatch) {
		mutate(batch)
		batch.ResourceUpserts = append(batch.ResourceUpserts, connectorResources()...)
	})
}

func (s connectorSession) SemanticInput() semdriver.SemanticInput {
	return connectorInput{SemanticInput: s.Session.SemanticInput()}
}

type connectorInput struct{ semdriver.SemanticInput }

func (connectorInput) Capture(_ context.Context, filter semdriver.Filter) (semdriver.SemanticCut, error) {
	return semdriver.SemanticCut{Snapshots: []semreg.Snapshot{{AssetID: filter.Assets[0], Resources: connectorResources()}}}, nil
}

// olderChargerFactory starts the older charger with a fed receive-only source.
type olderChargerFactory struct {
	*Factory
	source  *legacyTestSource
	started chan startObservation
}

func (f olderChargerFactory) Construct(ctx context.Context, plan semdriver.InstancePlan) (semdriver.Instance, error) {
	instance, err := f.Factory.Construct(ctx, plan)
	if err != nil {
		return nil, err
	}
	instance.(*legacyInstance).open = func(string, uint32) (session.ByteSource, error) { return f.source, nil }
	return olderChargerInstance{Instance: instance, started: f.started}, nil
}

type olderChargerInstance struct {
	semdriver.Instance
	started chan startObservation
}

func (i olderChargerInstance) Start(ctx context.Context, host semdriver.Session) error {
	err := i.Instance.Start(ctx, connectorSession{host})
	i.started <- startObservation{session: host, instance: i.Instance, err: err}
	return err
}

// startOlderCharger starts the older charger on its own host and feeds it one
// heartbeat of its bound connector.
func startOlderCharger(t *testing.T, config semdriver.Config) *nativeTestHost {
	t.Helper()
	ctx := managedStepContext(t)
	source := &legacyTestSource{bytes: make(chan byte)}
	started := make(chan startObservation, 1)
	key := semdriver.InstanceKey(config.Instance)
	host, err := runtime.OpenHost(ctx, life.Installation{Key: "installation.test", Bridge: "bridge.test", StateDir: t.TempDir(),
		Instances: []life.InstanceConfig{{Driver: modbusKind, Instance: key, Enabled: true, Config: config}},
	}, managedHostOptions(ctx, 512), olderChargerFactory{Factory: new(Factory), source: source, started: started})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = host.Close(context.Background()) })
	if err := host.Start(ctx); err != nil {
		t.Fatal(err)
	}
	opened := &nativeTestHost{Runtime: host, started: started}
	opened.awaitStart(t)
	if err := host.WaitInitial(ctx); err != nil {
		t.Fatal(err)
	}
	feedLegacyHeartbeat(t, ctx, source, 0xfd, 2, 1, 9)
	return opened
}

func TestEveryModbusFamilyValueIsFreshForItsWindowOnTheHost(t *testing.T) {
	t.Parallel()
	for _, family := range []struct {
		name     string
		config   func(*testing.T) semdriver.Config
		adapt    func(*testing.T) func(semdriver.Instance)
		start    func(*testing.T, semdriver.Config) *nativeTestHost
		elements []semreg.DefinitionID
	}{
		{name: "SunSpec inverter", config: func(t *testing.T) semdriver.Config {
			return receiptSunSpec(t, twoInverterImage(t), topologyPV)
		}, elements: []semreg.DefinitionID{"pv.ac.aggregate_active_power"}},
		{name: "SunSpec meter", config: func(t *testing.T) semdriver.Config {
			return receiptSunSpec(t, meterOnlyImage(t), "")
		}, elements: []semreg.DefinitionID{"infrastructure.ac.active_power"}},
		{name: "SunSpec battery", config: func(t *testing.T) semdriver.Config {
			return receiptSunSpec(t, addressImage(t), "")
		}, elements: []semreg.DefinitionID{"storage.state.soc"}},
		{name: "Huawei inverter", config: func(t *testing.T) semdriver.Config {
			return receiptHuawei(t, familySmartLogger, "[3,11]", "", loggerAddressReplies(t))
		}, elements: []semreg.DefinitionID{"pv.ac.aggregate_active_power"}},
		{name: "Huawei battery and grid connection", config: func(t *testing.T) semdriver.Config {
			return receiptHuawei(t, familyEMMA, "[3]",
				`"huawei_meter":{"site":"site-1","grid_connections":["gc-1"],"grid_points":[{"slot":"emma-grid","grid_connection":"gc-1"}]},`,
				emmaAddressReplies(t))
		}, elements: []semreg.DefinitionID{"storage.state.soc", "infrastructure.energy.import"}},
		{name: "Growatt inverter", config: func(*testing.T) semdriver.Config {
			return protocolIITestConfig("MID")
		}, adapt: func(t *testing.T) func(semdriver.Instance) {
			endpoint := &protocolIITestEndpoint{t: t}
			return func(instance semdriver.Instance) {
				instance.(*protocolIIInstance).open = func(config modbus.RTUProductionConfig) (growattEndpoint, error) {
					endpoint.admission = config.Admission
					return liveGrowattEndpoint{endpoint}, nil
				}
			}
		}, elements: []semreg.DefinitionID{"pv.ac.aggregate_active_power"}},
		{name: "Growatt battery", config: func(*testing.T) semdriver.Config {
			return growattTestConfig()
		}, adapt: func(t *testing.T) func(semdriver.Instance) {
			endpoint := growattTestEndpoint(t)
			return func(instance semdriver.Instance) {
				instance.(*growattInstance).open = func(config modbus.RTUProductionConfig) (growattEndpoint, error) {
					endpoint.admission = config.Admission
					return liveGrowattEndpoint{endpoint}, nil
				}
			}
		}, elements: []semreg.DefinitionID{"storage.state.soc"}},
		{name: "Gen 3 charger", config: chargerSettingReplayConfig, adapt: func(*testing.T) func(semdriver.Instance) {
			return func(instance semdriver.Instance) { instance.(*gen3Instance).open = openChargerCurrentReplay }
		}, elements: []semreg.DefinitionID{"evse.limit.allocated_current", "evse.limit.configured_current"}},
		{name: "older charger", config: func(*testing.T) semdriver.Config {
			return semdriver.Config{Instance: "legacy-east", Enabled: true,
				Transport: json.RawMessage(`{"serial_path":"/dev/synthetic-legacy"}`),
				Options: json.RawMessage(`{"legacy_wall_connector":{"compatibility":"family_compatible",
					"binding":{"evse_id":"resource:legacy-evse","connector_id":"resource:legacy-connector","primary_id":1,"secondary_id":2},
					"freshness":{"policy_id":"evse.telemetry.fast.v1","version":"1.0.0","fresh_for_ns":"60000000000",
					"retain_for_ns":"300000000000","max_wall_uncertainty_ns":"0"}}}`)}
		}, start: startOlderCharger,
			elements: []semreg.DefinitionID{"evse.status.charging", "evse.limit.allocated_current", "evse.limit.actual_current"}},
	} {
		t.Run(family.name, func(t *testing.T) {
			t.Parallel()
			var host *nativeTestHost
			if family.start != nil {
				host = family.start(t, family.config(t))
			} else {
				var adapt func(semdriver.Instance)
				if family.adapt != nil {
					adapt = family.adapt(t)
				}
				host = openNativeTestHost(t, t.TempDir(), family.config(t), adapt)
			}
			assertReceiptsAge(t, receiptSnapshot(t, host, family.elements))
		})
	}
}
