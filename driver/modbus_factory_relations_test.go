package driver

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-modbusreg/driver/meter"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/storage"
	"github.com/Project-Helianthus/helianthus-modbusreg/huawei"
	"github.com/Project-Helianthus/helianthus-modbusreg/internal/sunspecfixture"
	"github.com/Project-Helianthus/helianthus-modbusreg/sunspec"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/life"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

var topologyBasis = map[semreg.DefinitionID]semreg.RelationBasis{
	"pv.relation.system_inverter":                   semreg.RelationGateRule,
	"pv.relation.inverter_input":                    semreg.RelationGateRule,
	"pv.relation.inverter_phase":                    semreg.RelationGateRule,
	"pv.relation.inverter_string":                   semreg.RelationGateRule,
	"infrastructure.relation.site_grid_connection":  semreg.RelationConfiguration,
	"infrastructure.relation.grid_connection_meter": semreg.RelationConfiguration,
}

// topologyRelations lists the system, input, string, phase, site and meter relations of
// a snapshot by the slots of their ends. Each is stated once, is qualified, has
// its basis and, when it is a gate rule, ends with the binding of its inverter.
func topologyRelations(t *testing.T, snapshot semreg.Snapshot) []string {
	t.Helper()
	resources := make(map[semreg.ResourceID]semreg.Resource)
	for _, resource := range snapshot.Resources {
		if resource.State == semreg.ResourceCurrent {
			resources[resource.ResourceID] = resource
		}
	}
	bound := make(map[semreg.NativeBindingID]semreg.ResourceID)
	for _, link := range snapshot.IdentityLinks {
		if link.Resource != nil {
			bound[link.BindingID] = *link.Resource
		}
	}
	seen := make(map[semreg.RelationKey]bool)
	out := []string{}
	for _, relation := range snapshot.Relations {
		basis, ok := topologyBasis[relation.Definition.ID]
		if !ok {
			continue
		}
		from, to := resources[relation.From], resources[relation.To]
		if relation.State != semreg.LinkQualified || relation.BasisClass != basis || from.Anchor.Slot == nil || to.Anchor.Slot == nil {
			t.Fatalf("relation %+v from %q to %q", relation, from.Kind, to.Kind)
		}
		if seen[relationKey(relation)] {
			t.Fatalf("relation stated twice: %+v", relation)
		}
		seen[relationKey(relation)] = true
		if basis == semreg.RelationGateRule {
			inverter := relation.From
			if relation.Definition.ID == "pv.relation.system_inverter" {
				inverter = relation.To
			}
			if relation.Origin.Kind != semreg.OriginNativeObservation || relation.Origin.BindingID == nil || bound[*relation.Origin.BindingID] != inverter {
				t.Fatalf("relation %s does not end with its inverter: %+v", relation.Definition.ID, relation.Origin)
			}
		} else if relation.Origin.Kind != semreg.OriginOperator || relation.Origin.BindingID != nil {
			t.Fatalf("relation %s is not operator configuration: %+v", relation.Definition.ID, relation.Origin)
		}
		out = append(out, string(relation.Definition.ID)+" "+*from.Anchor.Slot+" > "+*to.Anchor.Slot)
	}
	slices.Sort(out)
	return out
}

// publishedTopology is one relation for each current inverter, and for each
// current input, string and phase of an inverter, as the resources of a snapshot state.
func publishedTopology(snapshot semreg.Snapshot, systemOf func(inverter string) string) []string {
	slots := make(map[semreg.ResourceID]string)
	kinds := resourceKinds(snapshot)
	for _, resource := range snapshot.Resources {
		slots[resource.ResourceID] = *resource.Anchor.Slot
	}
	var out []string
	for _, resource := range snapshot.Resources {
		slot, parent := *resource.Anchor.Slot, resource.Anchor.Parent
		switch {
		case resource.Kind == "resource.inverter":
			out = append(out, "pv.relation.system_inverter "+systemOf(slot)+" > "+slot)
		case resource.Kind == "resource.dc_input":
			out = append(out, "pv.relation.inverter_input "+slots[*parent]+" > "+slot)
		case resource.Kind == "resource.pv_string":
			out = append(out, "pv.relation.inverter_string "+slots[*parent]+" > "+slot)
		case resource.Kind == "resource.phase" && kinds[*parent] == "resource.inverter":
			out = append(out, "pv.relation.inverter_phase "+slots[*parent]+" > "+slot)
		}
	}
	slices.Sort(out)
	return out
}

func relationsOfDefinition(relations []string, prefix string) []string {
	out := []string{}
	for _, relation := range relations {
		if len(relation) >= len(prefix) && relation[:len(prefix)] == prefix {
			out = append(out, relation)
		}
	}
	return out
}

func sortedRelations(parts ...[]string) []string {
	out := slices.Concat(parts...)
	slices.Sort(out)
	return out
}

// twoInverterImage is a chain of two inverter devices with two DC modules each
// and a meter device.
func twoInverterImage(t *testing.T) []uint16 {
	t.Helper()
	registry := sunspecfixture.Registry(t)
	modules := make([]uint16, 50)
	modules[0], modules[1], modules[8] = 160, 48, 2
	modules[10], modules[21], modules[30], modules[41] = 1, 42, 2, 84
	copy(modules[11:19], sunspecfixture.StringWords("MPPT 1", 8))
	copy(modules[31:39], sunspecfixture.StringWords("MPPT 2", 8))
	image := []uint16{0x5375, 0x6e53}
	for _, name := range []string{"Inverter A", "Inverter B"} {
		image = append(image, sunspecfixture.CommonWords(t, registry, "Maker", name, "")...)
		image = append(image, sunspecfixture.InverterWords(t, registry, 103, map[string][]uint16{"W": {100}, "W_SF": {0}})...)
		image = append(image, modules...)
	}
	return append(append(image, meterModels(t, registry)...), 0xffff, 0)
}

func meterModels(t *testing.T, registry sunspec.DecoderRegistry) []uint16 {
	t.Helper()
	return append(sunspecfixture.CommonWords(t, registry, "Maker", "Meter", ""), sunspecfixture.ModelWords(t, registry, 203, 105, map[string][]uint16{
		"W": {15}, "WphA": {6}, "W_SF": {1}, "PhVphA": {2300}, "V_SF": {0xffff}, "TotWhExp": {0, 20}, "TotWhImp": {0, 100},
	})...)
}

// meterOnlyImage is a chain of a meter device alone, its meter model second.
func meterOnlyImage(t *testing.T) []uint16 {
	t.Helper()
	image := append([]uint16{0x5375, 0x6e53}, meterModels(t, sunspecfixture.Registry(t))...)
	return append(image, 0xffff, 0)
}

const (
	topologyPV = `"pv":{"system":"solar-array",` + couplingPolicy + `},`
	gridMeter  = `"meter":{"site":"site-1","grid_connections":["gc-1"],"meters":[{"position":8,"role":"grid_connection","grid_connection":"gc-1"}]},`
)

var (
	siteRelation        = "infrastructure.relation.site_grid_connection site-1 > gc-1"
	sunSpecMeterOfGrid  = "infrastructure.relation.grid_connection_meter gc-1 > unit-1.position-8"
	sunSpecInfraForGrid = []string{sunSpecMeterOfGrid, siteRelation}
)

// startsOnOneState opens the chain once for each block set on one state and
// returns the snapshot of each start. A later poll of each start must keep the
// relations as they are.
func startsOnOneState(t *testing.T, image []uint16, blocks ...string) []semreg.Snapshot {
	t.Helper()
	peer, state := startNativePeer(t, image), t.TempDir()
	var out []semreg.Snapshot
	for _, block := range blocks {
		host := openNativeTestHost(t, state, couplingSunSpecConfig(t, peer, block), nil)
		first := host.snapshot(t)
		host.instance.(*sunSpecInstance).refresh(managedStepContext(t))
		if later := host.snapshot(t); !observationsRefreshed(observationRevisions(first), later) || !reflect.DeepEqual(later.Relations, first.Relations) {
			t.Fatal("a later poll published nothing or changed the relations")
		}
		out = append(out, first)
		if err := host.Close(managedStepContext(t)); err != nil {
			t.Fatal(err)
		}
	}
	return out
}

func TestSunSpecChainStatesItsTopologyOnTheHost(t *testing.T) {
	t.Parallel()
	starts := startsOnOneState(t, twoInverterImage(t), topologyPV+gridMeter, topologyPV+gridMeter)
	got := topologyRelations(t, starts[0])
	pvWant := publishedTopology(starts[0], func(string) string { return "solar-array" })
	// Two inverters, each with its system, three phases and two inputs.
	for prefix, count := range map[string]int{"pv.relation.system_inverter": 2, "pv.relation.inverter_phase": 6, "pv.relation.inverter_input": 4} {
		if found := relationsOfDefinition(pvWant, prefix); len(found) != count {
			t.Fatalf("%s: %v, want %d", prefix, found, count)
		}
	}
	if want := sortedRelations(pvWant, sunSpecInfraForGrid); !reflect.DeepEqual(got, want) {
		t.Fatalf("relations %v, want %v", got, want)
	}
	if again := topologyRelations(t, starts[1]); !reflect.DeepEqual(again, got) {
		t.Fatalf("relations after a restart %v, want %v", again, got)
	}
}

// A restart under another configuration keeps no site or meter relation that
// the configuration no longer states, and states them again.
func TestSunSpecMeterRelationsFollowTheConfigurationOnTheHost(t *testing.T) {
	t.Parallel()
	grid := sortedRelations([]string{siteRelation, "infrastructure.relation.grid_connection_meter gc-1 > unit-1.position-2"})
	meterBlock := func(site, role string) string {
		return `"meter":{` + site + `"meters":[{"position":2` + role + `}]},`
	}
	const site = `"site":"site-1","grid_connections":["gc-1"],`
	onGrid := meterBlock(site, `,"role":"grid_connection","grid_connection":"gc-1"`)
	for _, tc := range []struct {
		name, meter string
		want        []string
	}{
		{"feeder role", meterBlock(site, `,"role":"feeder"`), []string{siteRelation}},
		{"no site", meterBlock("", ""), []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			starts := startsOnOneState(t, meterOnlyImage(t), onGrid, tc.meter, onGrid)
			for start, want := range [][]string{grid, tc.want, grid} {
				if got := topologyRelations(t, starts[start]); !reflect.DeepEqual(relationsOfDefinition(got, "infrastructure."), want) {
					t.Fatalf("start %d: relations %v, want %v", start, got, want)
				}
			}
		})
	}
}

// A grid meter that the configuration replaces or drops is never bound again;
// the publication of another meter ends its relation. The meter of the other
// grid connection is read in its own publication and keeps its relation.
func TestSunSpecReplacedGridMeterEndsItsRelationOnTheHost(t *testing.T) {
	t.Parallel()
	const own = `{"position":2,"role":"grid_connection","grid_connection":"gc-1"}`
	block := func(external string) string {
		return `"meter":{"site":"site-1","grid_connections":["gc-1","gc-2"],"meters":[` + own + external + `]},`
	}
	external := func(unit string) string {
		return `,{"unit":` + unit + `,"position":2,"role":"grid_connection","grid_connection":"gc-2"}`
	}
	starts := startsOnOneState(t, meterOnlyImage(t), block(external("200")), block(external("201")), block(""))
	stated := []string{
		"infrastructure.relation.grid_connection_meter gc-1 > unit-1.position-2",
		siteRelation,
		"infrastructure.relation.site_grid_connection site-1 > gc-2",
	}
	for start, want := range [][]string{
		sortedRelations(stated, []string{"infrastructure.relation.grid_connection_meter gc-2 > unit-200.position-2"}),
		sortedRelations(stated, []string{"infrastructure.relation.grid_connection_meter gc-2 > unit-201.position-2"}),
		sortedRelations(stated),
	} {
		if got := relationsOfDefinition(topologyRelations(t, starts[start]), "infrastructure."); !reflect.DeepEqual(got, want) {
			t.Fatalf("start %d: relations %v, want %v", start, got, want)
		}
	}
}

func TestHuaweiReplacedGridMeterEndsItsRelationOnTheHost(t *testing.T) {
	t.Parallel()
	replaced := strings.Replace(dongleSite, "meter-one", "meter-two", 1)
	feeder := strings.Replace(replaced, `,"role":"grid_connection","grid_connection":"gc-1"`, `,"role":"feeder"`, 1)
	state := t.TempDir()
	for start, step := range []struct {
		block string
		want  []string
	}{
		{dongleSite, []string{"infrastructure.relation.grid_connection_meter gc-1 > meter-one", siteRelation}},
		{replaced, []string{"infrastructure.relation.grid_connection_meter gc-1 > meter-two", siteRelation}},
		{feeder, []string{siteRelation}},
	} {
		config := addressOnlyConfig(t, familySDongle, "[1,2]", time.Hour, topologyDongleReplies(t))
		config.Options = json.RawMessage(`{"label":"east","family":"huawei.sdongle","units":[1,2],` + step.block + nativePacing(time.Hour) + `}`)
		host := openNativeTestHost(t, state, config, unpacedProvider(t, familySDongle, 1, 2))
		got := relationsOfDefinition(topologyRelations(t, host.snapshot(t)), "infrastructure.")
		if !reflect.DeepEqual(got, sortedRelations(step.want)) {
			t.Fatalf("start %d: relations %v, want %v", start, got, step.want)
		}
		if err := host.Close(managedStepContext(t)); err != nil {
			t.Fatal(err)
		}
	}
}

// The PV publication is the first of its epoch here, so no other publisher ends
// the relations of the earlier one.
func TestSunSpecPVAloneStatesItsRelationsAgainAfterARestart(t *testing.T) {
	t.Parallel()
	peer, state := startNativePeer(t, twoInverterImage(t)), t.TempDir()
	var first []string
	for start := range 2 {
		// Without a configured system, each inverter is its own PV system.
		host := openNativeTestHost(t, state, couplingSunSpecConfig(t, peer, `"pv":{`+couplingPolicy+`},`), nil)
		snapshot := host.snapshot(t)
		got := topologyRelations(t, snapshot)
		if want := publishedTopology(snapshot, func(inverter string) string { return inverter }); len(want) != 12 || !reflect.DeepEqual(got, want) {
			t.Fatalf("start %d: relations %v, want %v", start, got, want)
		}
		if start == 0 {
			first = got
		} else if !reflect.DeepEqual(got, first) {
			t.Fatalf("relations after a restart %v, want %v", got, first)
		}
		if err := host.Close(managedStepContext(t)); err != nil {
			t.Fatal(err)
		}
	}
}

// topologyDongleReplies is two inverters behind one dongle, each with a first
// PV string that shows a voltage and a current. Unit 1 has the meter.
func topologyDongleReplies(t *testing.T) map[string][]byte {
	t.Helper()
	replies := dongleAddressReplies(t, 2, 2)
	setRegisters(t, replies, 1, 32016, 4000, 500)
	setRegisters(t, replies, 2, 32016, 3900, 400)
	return replies
}

const dongleSite = `"huawei_meter":{"site":"site-1","grid_connections":["gc-1"],"meters":[{"unit":1,"slot":"meter-one","role":"grid_connection","grid_connection":"gc-1"}]},`

func TestHuaweiCycleWithTwoInvertersStatesItsTopologyOnTheHost(t *testing.T) {
	t.Parallel()
	system := func(inverter string) string { return inverter[:len(inverter)-len("#1")] }
	for _, tc := range []struct {
		name, blocks string
		infra        []string
	}{
		{"site", dongleSite, []string{siteRelation, "infrastructure.relation.grid_connection_meter gc-1 > meter-one"}},
		{"no site", "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := t.TempDir()
			var first []string
			for start := range 2 {
				config := addressOnlyConfig(t, familySDongle, "[1,2]", time.Hour, topologyDongleReplies(t))
				config.Options = json.RawMessage(`{"label":"east","family":"huawei.sdongle","units":[1,2],` + tc.blocks + nativePacing(time.Hour) + `}`)
				host := openNativeTestHost(t, state, config, unpacedProvider(t, familySDongle, 1, 2))
				snapshot := host.snapshot(t)
				got := topologyRelations(t, snapshot)
				pvWant := publishedTopology(snapshot, system)
				for prefix, count := range map[string]int{"pv.relation.system_inverter": 2, "pv.relation.inverter_phase": 6, "pv.relation.inverter_string": 2, "pv.relation.inverter_input": 0} {
					if found := relationsOfDefinition(pvWant, prefix); len(found) != count {
						t.Fatalf("%s: %v, want %d", prefix, found, count)
					}
				}
				if want := sortedRelations(pvWant, tc.infra); !reflect.DeepEqual(got, want) {
					t.Fatalf("start %d: relations %v, want %v", start, got, want)
				}
				if start == 0 {
					first = got
				} else if !reflect.DeepEqual(got, first) {
					t.Fatalf("relations after a restart %v, want %v", got, first)
				}
				if err := host.Close(managedStepContext(t)); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

// The export and supply counters of an EMMA site both claim the relation of
// the grid point's meter. The graph holds it once.
func TestEMMAGridPointStatesItsMeterRelationOnceOnTheHost(t *testing.T) {
	t.Parallel()
	config := addressOnlyConfig(t, familyEMMA, "[3]", time.Hour, emmaAddressReplies(t))
	config.Options = json.RawMessage(`{"label":"east","family":"huawei.emma","units":[3],` +
		`"huawei_meter":{"site":"site-1","grid_connections":["gc-1"],"grid_points":[{"slot":"emma-grid","grid_connection":"gc-1"}]},` + nativePacing(time.Hour) + `}`)
	host := openNativeTestHost(t, t.TempDir(), config, unpacedProvider(t, familyEMMA, 3))
	got := topologyRelations(t, host.snapshot(t))
	want := []string{"infrastructure.relation.grid_connection_meter gc-1 > emma-grid", siteRelation}
	if found := relationsOfDefinition(got, "infrastructure."); !reflect.DeepEqual(found, want) {
		t.Fatalf("relations %v, want %v", found, want)
	}
}

// An inverter that is lost takes its system, phase and string relations with it;
// its sibling keeps its own, and the returned inverter states them again.
func TestTopologyRelationsFollowTheIdentityOfTheInverter(t *testing.T) {
	t.Parallel()
	listener := mixedReplayListener(t)
	go serveDongleReplies(listener, topologyDongleReplies(t))
	recorded := constructDefault(t, new(Factory), couplingDongleConfig(t, listener))
	adaptCoupledDongle(t, recorded)
	startDefaultInstance(t, recorded, newGatewaySession(t, "dongle-east"))
	cycle := coupledDongleCycle(t, recorded)

	ctx, config := managedStepContext(t), couplingDongleConfig(t, mixedReplayListener(t))
	factory := huaweiPVReplayFactory{Factory: new(Factory), publishers: make(chan huaweiPublishers, 1)}
	host, err := runtime.OpenHost(ctx, life.Installation{Key: "installation.test", Bridge: "bridge.test", StateDir: t.TempDir(),
		Instances: []life.InstanceConfig{{Driver: modbusKind, Instance: semdriver.InstanceKey(config.Instance), Enabled: true, Config: config}},
	}, managedHostOptions(ctx, 512), factory)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = host.Close(context.Background()) }()
	if err := host.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := host.WaitInitial(ctx); err != nil {
		t.Fatal(err)
	}
	owners := <-factory.publishers
	run := func(children ...huawei.ProviderChildObservation) semreg.Snapshot {
		t.Helper()
		cycle.Cycle++
		cycle.Children = children
		receipt := storage.Receipt{Wall: time.Now(), Mono: time.Duration(cycle.Cycle) * time.Second, ClockEpoch: "clock:huawei:test", Evidence: []string{"test"}}
		if _, err := publishHuaweiPV(ctx, owners.session, owners.pv, familySDongle, cycle, receipt); err != nil {
			t.Fatal(err)
		}
		cut, err := owners.session.SemanticInput().Capture(ctx, semdriver.Filter{Assets: []semreg.AssetID{owners.stamp.AssetID}})
		if err != nil || len(cut.Snapshots) != 1 {
			t.Fatalf("capture: %v, %d snapshots", err, len(cut.Snapshots))
		}
		return cut.Snapshots[0]
	}
	one, two := cycle.Children[0], cycle.Children[1]
	lost := huawei.ProviderChildObservation{UnitID: 2, Evidence: huawei.ProviderEvidenceWithheld, Reason: huawei.ProviderReasonIdentityMismatch}
	first := run(one, two)
	initial := topologyRelations(t, first)
	// Two inverters, each with its system, three phases and one string.
	sibling := []string{
		"pv.relation.inverter_phase dongle-east/1#1 > L1",
		"pv.relation.inverter_phase dongle-east/1#1 > L2",
		"pv.relation.inverter_phase dongle-east/1#1 > L3",
		"pv.relation.inverter_string dongle-east/1#1 > 1",
		"pv.relation.system_inverter dongle-east/1 > dongle-east/1#1",
	}
	if len(initial) != 10 || !reflect.DeepEqual(relationsOfDefinition(initial, "pv.relation.system_inverter"),
		[]string{"pv.relation.system_inverter dongle-east/1 > dongle-east/1#1", "pv.relation.system_inverter dongle-east/2 > dongle-east/2#1"}) {
		t.Fatalf("relations %v", initial)
	}
	if repeated := run(one, two); !reflect.DeepEqual(repeated.Relations, first.Relations) {
		t.Fatalf("a repeated cycle changed the relations: %v", topologyRelations(t, repeated))
	}
	for _, step := range []struct {
		name     string
		children []huawei.ProviderChildObservation
		want     []string
	}{
		{"identity lost", []huawei.ProviderChildObservation{one, lost}, sibling},
		{"identity still lost", []huawei.ProviderChildObservation{one, lost}, sibling},
		{"identity returned", []huawei.ProviderChildObservation{one, two}, initial},
		{"repeated after the return", []huawei.ProviderChildObservation{one, two}, initial},
	} {
		if got := topologyRelations(t, run(step.children...)); !reflect.DeepEqual(got, step.want) {
			t.Fatalf("%s: relations %v, want %v", step.name, got, step.want)
		}
	}
}

// Each definition ends only on its own end: a withdrawn or newly bound resource
// at the other end, or a relation the batch still states, ends nothing.
func TestUpdateRelationsEndsEachDefinitionOnTheResourceItNames(t *testing.T) {
	const from, to = semreg.ResourceID("from"), semreg.ResourceID("to")
	ref := func(id semreg.DefinitionID) semreg.ElementRef {
		return semreg.PackElement(semreg.DefinitionRef{Pack: semreg.PackRef{ID: "helianthus.pack.test", Version: "1.0.0"}, ID: id, Version: "1.0.0"})
	}
	type ends struct{ withdrawnFrom, withdrawnTo, boundFrom, boundTo bool }
	for _, tc := range []struct {
		definition semreg.DefinitionID
		want       ends
	}{
		{"pv.relation.system_inverter", ends{withdrawnTo: true}},
		{"pv.relation.inverter_input", ends{withdrawnFrom: true}},
		{"pv.relation.inverter_phase", ends{withdrawnFrom: true}},
		{"pv.relation.inverter_string", ends{withdrawnFrom: true}},
		{"pv.relation.inverter_array", ends{withdrawnFrom: true, boundFrom: true}},
		{"relation.storage_coupling", ends{withdrawnFrom: true}},
		{"infrastructure.relation.grid_connection_meter", ends{withdrawnTo: true, boundTo: true}},
		{"infrastructure.relation.site_grid_connection", ends{}},
		{"storage.relation.battery_pack", ends{}},
		{"relation.relays", ends{}},
	} {
		relation := semreg.RelationInstance{Definition: ref(tc.definition), From: from, To: to}
		cut := semdriver.SemanticCut{Snapshots: []semreg.Snapshot{{Relations: []semreg.RelationInstance{relation}}}}
		apply := func(resource semreg.ResourceID, withdrawn bool, stated ...semreg.RelationInstance) bool {
			batch := semreg.PublicationBatch{}
			var gone map[semreg.ResourceID]bool
			if withdrawn {
				gone = map[semreg.ResourceID]bool{resource: true}
			} else {
				batch.IdentityLinkUpserts = []semreg.IdentityLink{{Resource: &resource, State: semreg.LinkQualified}}
			}
			updateRelations(&batch, cut, stated, gone)
			if len(batch.RelationUpserts) != 0 || len(batch.RelationWithdrawals) > 1 {
				t.Fatalf("%s: added %+v, ended %+v", tc.definition, batch.RelationUpserts, batch.RelationWithdrawals)
			}
			return len(batch.RelationWithdrawals) == 1 && batch.RelationWithdrawals[0] == relationKey(relation)
		}
		got := ends{apply(from, true), apply(to, true), apply(from, false), apply(to, false)}
		if got != tc.want {
			t.Errorf("%s ends on %+v, want %+v", tc.definition, got, tc.want)
		}
		if apply(from, true, relation) || apply(to, true, relation) || apply(from, false, relation) || apply(to, false, relation) {
			t.Errorf("%s: a stated relation ended", tc.definition)
		}
	}
}

// A meter publication that binds nothing new ends no site relation; one that
// does ends each site relation it does not state.
func TestUpdateMeterRelationsEndsAnUnstatedSiteRelation(t *testing.T) {
	definition := semreg.PackElement(semreg.DefinitionRef{Pack: semreg.PackRef{ID: "helianthus.pack.infrastructure", Version: "1.0.0"},
		ID: "infrastructure.relation.site_grid_connection", Version: "1.0.0"})
	held := semreg.RelationInstance{Definition: definition, From: "site", To: "gc"}
	cut := semdriver.SemanticCut{Snapshots: []semreg.Snapshot{{Relations: []semreg.RelationInstance{held}}}}
	other := semreg.RelationInstance{Definition: definition, From: "site", To: "gc-other"}
	otherSite := semreg.RelationInstance{Definition: definition, From: "site-other", To: "gc"}
	otherDefinition := semreg.RelationInstance{Definition: definition, From: "site", To: "gc"}
	otherDefinition.Definition.ID = "infrastructure.relation.grid_connection_meter"
	bound := semreg.ResourceID("meter")
	for _, tc := range []struct {
		name   string
		binds  bool
		stated []semreg.RelationInstance
		ends   bool
	}{
		{"nothing bound", false, nil, false},
		{"stated", true, []semreg.RelationInstance{held}, false},
		{"no site", true, nil, true},
		{"another grid connection", true, []semreg.RelationInstance{other}, true},
		{"another site", true, []semreg.RelationInstance{otherSite}, true},
		{"another definition", true, []semreg.RelationInstance{otherDefinition}, true},
	} {
		batch := semreg.PublicationBatch{}
		if tc.binds {
			batch.IdentityLinkUpserts = []semreg.IdentityLink{{Resource: &bound, State: semreg.LinkQualified}}
		}
		updateMeterRelations(&batch, cut, tc.stated)
		if ended := slices.Equal(batch.RelationWithdrawals, []semreg.RelationKey{relationKey(held)}); ended != tc.ends || !tc.ends && len(batch.RelationWithdrawals) != 0 {
			t.Errorf("%s: ended %+v", tc.name, batch.RelationWithdrawals)
		}
	}
}

func TestMeterRelationsStateEachClaimOnce(t *testing.T) {
	claim := func(definition semreg.DefinitionID, from, to semreg.ResourceID) semdriver.LinkClaim {
		return semdriver.LinkClaim{
			Key: semdriver.LinkKey{Type: semreg.DefinitionRef{Pack: semreg.PackRef{ID: "helianthus.pack.infrastructure", Version: "1.0.0"}, ID: definition, Version: "1.0.0"},
				From: semdriver.NodeRef{Bridge: "bridge.test", ID: from}, To: semdriver.NodeRef{Bridge: "bridge.test", ID: to}},
			Basis: []semreg.EvidenceRef{sunSpecEvidence("evidence.configuration", string(definition))},
		}
	}
	const meterOf, siteOf = "infrastructure.relation.grid_connection_meter", "infrastructure.relation.site_grid_connection"
	// Each claim differs from the first in one field of the relation key.
	relations := meter.Publication{Links: []semdriver.LinkClaim{
		claim(meterOf, "a", "b"), claim(meterOf, "a", "b"), claim(siteOf, "a", "b"), claim(meterOf, "c", "b"), claim(meterOf, "a", "c"),
	}}.Relations()
	ids := map[semreg.OriginID]bool{}
	var got []string
	for _, relation := range relations {
		if err := relation.Validate(); err != nil {
			t.Fatal(err)
		}
		ids[relation.Origin.OriginID] = true
		got = append(got, string(relation.Definition.ID)+" "+string(relation.From)+" "+string(relation.To))
	}
	want := []string{meterOf + " a b", meterOf + " a c", meterOf + " c b", siteOf + " a b"}
	if !slices.Equal(got, want) || len(ids) != len(want) {
		t.Fatalf("relations %v with %d origins, want %v", got, len(ids), want)
	}
}
