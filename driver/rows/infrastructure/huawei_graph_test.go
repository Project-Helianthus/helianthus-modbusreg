package infrastructure

import (
	"encoding/binary"
	"fmt"
	"maps"
	"slices"
	"testing"

	"github.com/Project-Helianthus/helianthus-modbusreg/driver/meter"
	publisher "github.com/Project-Helianthus/helianthus-modbusreg/driver/pv"
	rows "github.com/Project-Helianthus/helianthus-modbusreg/driver/rows/pv"
	"github.com/Project-Helianthus/helianthus-modbusreg/huawei"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/identity"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/graph"
	pvpack "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/packs/pv"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/roweval"
)

func TestHuaweiGraphIdentities(t *testing.T) {
	catalog, err := graph.Embedded()
	if err != nil {
		t.Fatal(err)
	}
	profiles, err := huawei.CatalogMonitoringProfiles()
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(profiles, func(p huawei.CatalogMonitoringProfile) bool { return p.StringCount() >= 2 })
	if i < 0 {
		t.Fatal("no two-string profile")
	}
	pack := semreg.PackRef{ID: "helianthus.pack.infrastructure", Version: "1.0.0"}
	meterRelation := semreg.DefinitionRef{Pack: pack, ID: "infrastructure.relation.grid_connection_meter", Version: "1.0.0"}
	siteRelation := semreg.DefinitionRef{Pack: pack, ID: "infrastructure.relation.site_grid_connection", Version: "1.0.0"}
	relation, ok := catalog.RelationDefinition(semreg.PackElement(meterRelation))
	if !ok || !slices.Contains(relation.FromKinds, semreg.DefinitionID("resource.grid_connection")) ||
		!slices.Contains(relation.ToKinds, semreg.DefinitionID("resource.meter")) {
		t.Fatalf("meter link endpoints: %+v", relation)
	}
	type topology struct {
		nodes map[driver.NodeKey]driver.NodeRef
		links map[driver.LinkKey]bool
	}
	run := func(installation string, kind driver.DriverKind, instance driver.InstanceKey, bridge driver.BridgeID, slot string, sample uint16, indices []int) topology {
		t.Helper()
		alloc := newGraphAllocator(t)
		cycle := huawei.ProviderCycle{Path: huawei.ProviderPathSDongle, Cycle: uint64(sample), Meter: []huawei.ProviderMeterGroup{{UnitID: 1, Facts: []huawei.ProviderMeterFact{
			{Key: "import_active_energy", Offset: 37121, Unit: "kWh", Availability: huawei.FactValue, Value: huawei.Decimal{Coefficient: int64(sample), Exponent: -2}},
		}}}}
		infrastructureTemplate := testCandidate("infrastructure.telemetry.v1", []byte{byte(sample)})
		mp, err := meter.New(meter.Config{
			Installation: installation, Driver: kind, Instance: instance, Bridge: bridge, Freshness: infrastructureTemplate.FreshnessPolicy,
			Site:   meter.Site{Slot: "site", GridConnections: []string{"grid"}},
			Huawei: []meter.HuaweiMeter{{Path: meter.PathSDongle, Slot: slot, Unit: 1, Role: meter.RoleGridConnection, GridConnection: "grid"}},
		}, alloc)
		if err != nil {
			t.Fatal(err)
		}
		m, err := mp.Publish(meter.Input{Template: infrastructureTemplate, Huawei: []meter.HuaweiCycle{{Path: meter.PathSDongle, Cycle: cycle}}})
		if err != nil {
			t.Fatal(err)
		}
		result := topology{nodes: map[driver.NodeKey]driver.NodeRef{}, links: map[driver.LinkKey]bool{}}
		for _, n := range m.Nodes {
			result.nodes[n.Key] = n.Ref
		}
		node := func(kindID semreg.DefinitionID, anchor string, parent semreg.ResourceID) driver.NodeRef {
			t.Helper()
			key := driver.NodeKey{Installation: installation, Driver: kind, Instance: instance, Kind: kindID, Anchor: driver.AnchorKey{Slot: anchor, Parent: parent}}
			got, ok := result.nodes[key]
			if !ok || got.Bridge != bridge || got.ID == "" {
				t.Fatalf("missing node for %+v: %+v", key, got)
			}
			return got
		}
		meterRef := node("resource.meter", slot, "")
		site := node("resource.site", "site", "")
		grid := node("resource.grid_connection", "grid", site.ID)
		if len(m.Facts) != 1 || m.Facts[0].Node != meterRef || m.Facts[0].Candidate.Key.FactID != "infrastructure.energy.import" {
			t.Fatalf("meter facts: %+v", m.Facts)
		}

		profile := huawei.SUN2000MonitoringProfiles()[1]
		var groups []huawei.SUN2000GroupReading
		for _, step := range profile.Plan(1) {
			words := make([]uint16, step.Quantity)
			if step.Offset == 32016 {
				copy(words, []uint16{sample, 316, sample + 1, 240})
			}
			groups = append(groups, huawei.SUN2000GroupReading{Offset: step.Offset, Quantity: step.Quantity, Outcome: huawei.SUN2000GroupAnswered, Words: words})
		}
		reading, err := profile.Decode(1, groups)
		if err != nil {
			t.Fatal(err)
		}
		cycle.Children = []huawei.ProviderChildObservation{{UnitID: 1, Evidence: huawei.ProviderEvidenceCurrent, Reading: reading}}
		const policy = "pv.telemetry.fast.v1"
		template := testCandidate(policy, []byte{byte(sample)})
		pp, err := publisher.New(publisher.Config{
			Installation: installation, Driver: kind, Instance: instance, Bridge: bridge, Freshness: template.FreshnessPolicy,
		}, alloc)
		if err != nil {
			t.Fatal(err)
		}
		p, err := pp.Publish(publisher.Input{Template: template, Huawei: []huawei.ProviderCycle{cycle}, Companions: []publisher.Companion{{Unit: 1, Node: meterRef}}})
		if err != nil {
			t.Fatal(err)
		}
		for _, n := range p.Nodes {
			result.nodes[n.Key] = n.Ref
		}
		inverter := node("resource.inverter", string(instance)+"/1#1", "")
		for _, claim := range append(m.Links, p.DongleLinks...) {
			result.links[claim.Key] = true
		}
		for _, key := range []driver.LinkKey{
			{Type: meterRelation, From: grid, To: meterRef},
			{Type: siteRelation, From: site, To: grid},
			{Type: semreg.DefinitionRef{Pack: semreg.PackRef{ID: "helianthus.semantic.kernel", Version: "1.0.0"}, ID: "relation.relays", Version: "1.0.0"}, From: inverter, To: meterRef},
		} {
			if !result.links[key] {
				t.Fatalf("missing directed link %+v", key)
			}
		}

		addStringSubjects(t, alloc, profiles[i], inverter, driver.NodeKey{Installation: installation, Driver: kind, Instance: instance}, template, sample, indices, result.nodes)
		refs := make(map[driver.NodeRef]semreg.DefinitionID, len(result.nodes))
		for key, ref := range result.nodes {
			if other, ok := refs[ref]; ok {
				t.Fatalf("duplicate graph reference %+v for %s and %s", ref, other, key.Kind)
			}
			refs[ref] = key.Kind
		}
		for key := range result.links {
			if refs[key.From] == "" || refs[key.To] == "" || refs[key.From] == "resource.pv_string" || refs[key.To] == "resource.pv_string" {
				t.Fatalf("unexpected graph endpoints: %+v", key)
			}
		}

		return result
	}

	for _, cfg := range []struct {
		installation string
		kind         driver.DriverKind
		instance     driver.InstanceKey
		bridge       driver.BridgeID
		slot         string
	}{
		{"installation.one", "modbus", "instance.one", "bridge.one", "meter-one"},
		{"installation.two", "modbus.synthetic", "instance.two", "bridge.two", "meter-two"},
	} {
		first := run(cfg.installation, cfg.kind, cfg.instance, cfg.bridge, cfg.slot, 3582, []int{1, 2})
		second := run(cfg.installation, cfg.kind, cfg.instance, cfg.bridge, cfg.slot, 4015, []int{2, 1})
		if !maps.Equal(first.nodes, second.nodes) || !maps.Equal(first.links, second.links) {
			t.Fatalf("node or link identities changed across runs: %+v vs %+v", first, second)
		}
	}
}

func newGraphAllocator(t *testing.T) *identity.Allocator {
	t.Helper()
	catalog, err := graph.Embedded()
	if err != nil {
		t.Fatal(err)
	}
	alloc, err := identity.NewAllocator(identity.NewMemoryStore(), catalog)
	if err != nil {
		t.Fatal(err)
	}
	return alloc
}

func addStringSubjects(t *testing.T, alloc *identity.Allocator, profile huawei.CatalogMonitoringProfile, inverter driver.NodeRef, base driver.NodeKey, template semreg.FactCandidate, sample uint16, indices []int, nodes map[driver.NodeKey]driver.NodeRef) {
	t.Helper()
	// Allocate the row subjects under this inverter in the fixture. The
	// catalog has no inverter-to-string edge for a publisher to claim.
	roles := roweval.Roles{
		Subjects: map[string]roweval.RoleBinding{"string": {ServiceInstance: "service.synthetic.string"}},
		Catalog:  []semreg.DefinitionIndex{pvpack.New().Definitions()},
	}
	for _, index := range indices {
		key := base
		key.Kind = "resource.pv_string"
		key.Anchor = driver.AnchorKey{Parent: inverter.ID, Slot: fmt.Sprint(index)}
		id, err := alloc.Allocate(key)
		if err != nil {
			t.Fatal(err)
		}
		ref := driver.NodeRef{Bridge: inverter.Bridge, ID: id}
		offset := uint16(2 * (index - 1))
		payload := make([]byte, 8)
		binary.BigEndian.PutUint16(payload[2*offset:], sample+uint16(index))
		table, err := rows.HuaweiStringRows(profile, index, template.FreshnessPolicy.PolicyID)
		if err != nil {
			t.Fatal(err)
		}
		got, err := roweval.Evaluate(table, roweval.Acquired[rows.HuaweiSelector]{
			Selector: rows.HuaweiSelector{Function: 3, GroupOffset: 32016, WordOffset: offset, WordCount: 1},
			Payload:  payload, Template: template, Coordinates: map[string]string{"string-resource": string(ref.ID)},
			Roles: roles, Descriptors: rows.RegisterReadDescriptors[rows.HuaweiSelector](),
		})
		if err != nil || got.Candidate == nil || got.Candidate.Key.FactID != "pv.string.voltage" ||
			len(got.Candidate.Key.Dimensions) != 1 || got.Candidate.Key.Dimensions[0].ID != "pv.dimension.string" ||
			got.Candidate.Key.Dimensions[0].Value.Text == nil || *got.Candidate.Key.Dimensions[0].Value.Text != string(ref.ID) {
			t.Fatalf("string %d: %+v, %v", index, got, err)
		}
		nodes[key] = ref
	}
}
