package driver

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-modbusreg/huawei"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/tree"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// portalPanelDocument is the whole document of a page with one value.
func portalPanelDocument(key, manifest, group, field, service, capability, unit, pack, version string) string {
	packRef := fmt.Sprintf(`{"id":%q,"version":%q}`, pack, version)
	ref := func(id string) string { return fmt.Sprintf(`{"pack":%s,"id":%q,"version":%q}`, packRef, id, version) }
	return fmt.Sprintf(`{"contract":"helianthus.gateway.portal-contribution/v1","manifest_id":"%[2]s","manifest_version":"1.0.0",`+
		`"contributor":{"driver_id":"%[1]s","native_contract":{"owner":"modbusreg","contract":"modbusreg.native","version":"1.0.0"}},`+
		`"requires":{"semantic_kernel":"helianthus.semantic.kernel/v1","packs":[%[5]s]},`+
		`"groups":[{"id":"%[3]s","label":{"key":"%[2]s.group","default":"%[3]s"},"resource_context":"%[3]s","order":0}],`+
		`"fields":[{"id":"%[4]s","group":"%[3]s","label":{"key":"%[2]s.field","default":"%[4]s"},"ref":%[6]s,"service_ref":%[7]s,"capability_ref":%[8]s,"unit_ref":%[9]s,"order":0}],`+
		`"views":[{"id":"%[2]s.summary","group":"%[3]s","label":{"key":"%[2]s.summary","default":"Summary"},"renderer":"summary","slot":"lens","field_ids":["%[4]s"],"diagnostic_ids":[],"order":0}],`+
		`"actions":[],"diagnostics":[]}`,
		key, manifest, group, field, packRef, ref(field), ref(service), ref(capability), ref(unit))
}

func portalInverterDocument(key string) string {
	return portalPanelDocument(key, "portal.pv", "inverter", "pv.ac.frequency", "pv.service.inverter", "pv.capability.read.inverter", "unit.hertz", "helianthus.pack.pv", "1.0.0")
}

func portalBatteryDocument(key string) string {
	return portalPanelDocument(key, "portal.storage", "pack", "storage.state.soc", "storage.service.pack", "storage.capability.read.pack", "unit.ratio", "helianthus.pack.storage", "1.1.0")
}

func portalChargerDocument(key string) string {
	return portalPanelDocument(key, "portal.evse", "evse", "evse.limit.configured_current", "evse.service.evse", "evse.capability.read.evse", "unit.ampere", "helianthus.pack.evse", "1.0.0")
}

func portalHuaweiDocument(key string) string {
	var diagnostics, ids []string
	for order, item := range [][3]string{
		{"gateway_family", "family", "Gateway identity class"},
		{"gateway_qualified", "qualified", "Gateway identified"},
		{"disposition", "disposition", "Cycle disposition"},
		{"child_unit", "children.unit", "Routed unit"},
		{"child_family", "children.family", "Child class"},
		{"child_evidence", "children.evidence", "Child freshness"},
		{"child_reason", "children.reason", "Child withheld reason"},
		{"child_refusal", "children.refusal", "Publication refusal"},
		{"child_resource", "children.resource", "Child resource"},
		{"published_resources", "published_resources", "Published resources"},
		{"loss", "loss", "Withheld items"},
	} {
		diagnostics = append(diagnostics, fmt.Sprintf(`{"id":%q,"group":"instance","label":{"key":"portal.huawei.instance.%s","default":%q},"member_id":%q,"kind":"field","order":%d}`,
			item[0], item[0], item[2], item[1], order))
		ids = append(ids, fmt.Sprintf("%q", item[0]))
	}
	return fmt.Sprintf(`{"contract":"helianthus.gateway.portal-contribution/v1","manifest_id":"portal.huawei.instance","manifest_version":"1.0.0",`+
		`"contributor":{"driver_id":"%s","native_contract":{"owner":"modbusreg","contract":"modbus.huawei.instance_status/v1","version":"1.0.0"}},`+
		`"requires":{"semantic_kernel":"helianthus.semantic.kernel/v1","packs":[{"id":"helianthus.pack.pv","version":"1.0.0"}]},`+
		`"groups":[{"id":"instance","label":{"key":"portal.huawei.instance.group","default":"Instance"},"resource_context":"instance","order":0}],`+
		`"fields":[],"views":[{"id":"portal.huawei.instance.routing","group":"instance","label":{"key":"portal.huawei.instance.routing","default":"Routing"},`+
		`"renderer":"evidence_table","slot":"native_diagnostics","field_ids":[],"diagnostic_ids":[%s],"order":0}],"actions":[],"diagnostics":[%s]}`,
		key, strings.Join(ids, ","), strings.Join(diagnostics, ","))
}

// Every family is planned on one factory and nothing is constructed, so there is no instance state to read
// and no endpoint to send to. The document follows the key and the family planned under it.
func TestPortalContributionStatesThePageOfEachPlannedFamily(t *testing.T) {
	tcp := json.RawMessage(`{"endpoint":"tcp://127.0.0.1:1502","dial_timeout":1000000000}`)
	planned := func(key string, config semdriver.Config) semdriver.Config {
		config.Instance = key
		return config
	}
	tcpConfig := func(family string) semdriver.Config {
		return semdriver.Config{Enabled: true, Transport: tcp, Options: json.RawMessage(fmt.Sprintf(`{"label":"east","family":%q,"units":[1]}`, family))}
	}
	cases := []struct {
		key    string
		config semdriver.Config
		want   func(string) string
	}{
		{"solar-tcp", tcpConfig("sunspec"), portalInverterDocument},
		{"solar-second", tcpConfig("sunspec"), portalInverterDocument},
		{"solar-rtu", sunSpecRTUTestConfig("/dev/synthetic-sunspec"), portalInverterDocument},
		{"solar-protocol", protocolIITestConfig("MID"), portalInverterDocument},
		{"battery-west", growattTestConfig(), portalBatteryDocument},
		{"charger-west", gen3CurrentTestConfig(t), portalChargerDocument},
		{"logger-west", tcpConfig("huawei.smartlogger"), portalHuaweiDocument},
		{"dongle-west", tcpConfig("huawei.sdongle"), portalHuaweiDocument},
		{"manager-west", tcpConfig("huawei.emma"), portalHuaweiDocument},
	}
	factory := new(Factory)
	for _, tc := range cases {
		if _, err := factory.Plan(planned(tc.key, tc.config)); err != nil {
			t.Fatalf("%s: %v", tc.key, err)
		}
	}
	// Asked only after all are planned: a page taken from another plan differs.
	for _, tc := range cases {
		got, err := factory.PortalContribution(semdriver.InstanceKey(tc.key))
		if want := tc.want(tc.key); err != nil || string(got) != want {
			t.Errorf("%s: %v\n got %s\nwant %s", tc.key, err, got, want)
		}
	}
	for _, key := range []semdriver.InstanceKey{"", "never-planned"} {
		if got, err := factory.PortalContribution(key); err == nil {
			t.Errorf("key %q gave %s", key, got)
		}
	}
}

// admitPortalDiagnostics resolves the native contract of a page and each member it names, as a host does
// before it admits the page. It returns what the declaration does not hold.
func admitPortalDiagnostics(factory *Factory, description portalContribution) []string {
	contract := description.Contributor.NativeContract
	reply, declared := factory.NativeReply(semdriver.DriverKind(contract.Owner), semdriver.SchemaRef(contract.Contract), contract.Version)
	if !declared {
		return []string{"contract"}
	}
	var refused []string
	for _, diagnostic := range description.Diagnostics {
		if _, found := reply.Member(diagnostic.MemberID); !found || diagnostic.Kind != "field" {
			refused = append(refused, diagnostic.MemberID)
		}
	}
	return refused
}

// The factory plans and constructs an instance of each Huawei family against a listening peer. The peer
// sees no connection while the page is admitted.
func TestHuaweiPageIsAdmittedAgainstTheDeclaredReplyWithoutAConnection(t *testing.T) {
	want := map[string]string{
		"family": "string", "qualified": "boolean", "disposition": "string", "children.unit": "integer",
		"children.family": "string", "children.evidence": "string", "children.reason": "string",
		"children.refusal": "string", "children.resource": "string", "published_resources": "array", "loss": "array",
	}
	for _, family := range []string{familySmartLogger, familySDongle, familyEMMA} {
		t.Run(family, func(t *testing.T) {
			peer := startNativePeer(t, nil)
			config := nativeHuaweiConfig(t, peer, time.Hour)
			config.Options = bytes.Replace(config.Options, []byte(familySmartLogger), []byte(family), 1)
			factory := new(Factory)
			plans, err := factory.Plan(config)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := factory.Construct(context.Background(), plans[0]); err != nil {
				t.Fatal(err)
			}
			description := decodePortalContribution(t, factory, "logger-east")
			if refused := admitPortalDiagnostics(factory, description); len(refused) != 0 {
				t.Fatalf("the declaration refuses %v", refused)
			}
			got := map[string]string{}
			for _, diagnostic := range description.Diagnostics {
				member, _ := huaweiStatusReply().Member(diagnostic.MemberID)
				got[diagnostic.MemberID] = member.Type
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("the page names %v, want %v", got, want)
			}
			for index := range description.Diagnostics {
				changed := decodePortalContribution(t, factory, "logger-east")
				changed.Diagnostics[index].MemberID += "_absent"
				if refused := admitPortalDiagnostics(factory, changed); len(refused) != 1 {
					t.Errorf("an unknown member at %d gave %v", index, refused)
				}
			}
			for _, change := range []func(*portalNativeContract){
				func(c *portalNativeContract) { c.Owner = "other" },
				func(c *portalNativeContract) { c.Contract = "modbus.sunspec.instance_status/v1" },
				func(c *portalNativeContract) { c.Version = "2.0.0" },
			} {
				changed := decodePortalContribution(t, factory, "logger-east")
				change(&changed.Contributor.NativeContract)
				if refused := admitPortalDiagnostics(factory, changed); !slices.Equal(refused, []string{"contract"}) {
					t.Errorf("the contract %+v gave %v", changed.Contributor.NativeContract, refused)
				}
			}
			peer.mu.Lock()
			defer peer.mu.Unlock()
			if peer.connections != 0 || len(peer.requests) != 0 {
				t.Fatalf("admission opened %d connections and sent %d requests", peer.connections, len(peer.requests))
			}
		})
	}
}

// The page takes its contract and its members from the declaration: without one of them there is no page.
func TestHuaweiPageNeedsEveryMemberItNamesDeclared(t *testing.T) {
	for _, item := range portalHuaweiDiagnostics {
		reply := huaweiStatusReply()
		reply.Members = slices.DeleteFunc(reply.Members, func(member NativeReplyMember) bool { return member.Path == item.member })
		if page, err := portalHuaweiContribution("logger-east", reply); err == nil {
			t.Errorf("a reply without %s gave %s", item.member, page)
		}
	}
	reply := huaweiStatusReply()
	reply.Schema, reply.Version = "other/v1", "3.0.0"
	page, err := portalHuaweiContribution("logger-east", reply)
	if err != nil || !bytes.Contains(page, []byte(`"contract":"other/v1","version":"3.0.0"`)) {
		t.Fatalf("the page does not state the declared contract: %v %s", err, page)
	}
}

// The legacy Wall Connector publishes no EVSE service and no configured current, so no page names them.
func TestPortalContributionRefusesAFamilyWithoutAPage(t *testing.T) {
	factory := new(Factory)
	config := semdriver.Config{
		Instance: "wall-east", Enabled: true,
		Transport: json.RawMessage(`{"serial_path":"/dev/synthetic-legacy"}`),
		Options:   json.RawMessage(`{"legacy_wall_connector":{"compatibility":"family_compatible"}}`),
	}
	if _, err := factory.Plan(config); err != nil {
		t.Fatal(err)
	}
	if got, err := factory.PortalContribution("wall-east"); err == nil {
		t.Fatalf("a family without a page gave %s", got)
	}
}

// portalInstance is what one started instance holds: its publication and the replies of its native methods,
// with the owner and schema of the method that gave them.
type portalInstance struct {
	snapshot semreg.Snapshot
	owner    semdriver.DriverKind
	schema   string
	replies  []any
}

func portalHasMember(value any, path []string) bool {
	if len(path) == 0 {
		return true
	}
	switch typed := value.(type) {
	case []any:
		return slices.ContainsFunc(typed, func(item any) bool { return portalHasMember(item, path) })
	case map[string]any:
		next, ok := typed[path[0]]
		return ok && portalHasMember(next, path[1:])
	}
	return false
}

// portalMissing returns what the description names and the instance does not hold.
func portalMissing(description portalContribution, instance portalInstance) []string {
	var missing []string
	miss := func(kind, id string) { missing = append(missing, kind+" "+id) }
	for _, field := range description.Fields {
		for _, ref := range []semreg.DefinitionRef{field.Ref, field.ServiceRef, field.CapabilityRef, field.UnitRef} {
			if !slices.Contains(description.Requires.Packs, ref.Pack) || ref.Version != ref.Pack.Version {
				miss("pack", string(ref.ID))
			}
		}
		var bindings []semreg.NativeBindingID
		unit := false
		for _, fact := range instance.snapshot.Facts {
			if fact.Key.FactID != field.Ref.ID || fact.Key.PackID != field.Ref.Pack.ID || fact.Key.PackVersion != field.Ref.Pack.Version {
				continue
			}
			for _, candidate := range fact.Candidates {
				bindings = append(bindings, *candidate.BindingID)
				unit = unit || candidate.Value != nil && candidate.Value.Quantity != nil && candidate.Value.Quantity.Unit == field.UnitRef.ID
			}
		}
		if len(bindings) == 0 {
			miss("field", string(field.Ref.ID))
		}
		if !unit {
			miss("unit", string(field.UnitRef.ID))
		}
		service, capability, path := false, false, false
		for _, published := range instance.snapshot.Services {
			if published.Definition != field.ServiceRef || published.Availability != semreg.AvailabilityAvailable {
				continue
			}
			service = true
			for _, read := range instance.snapshot.Capabilities {
				if read.ServiceInstance == published.InstanceID && read.Definition == field.CapabilityRef &&
					read.Availability == semreg.AvailabilityAvailable {
					capability = true
					// The value is on the path of the service that has the capability.
					path = path || slices.Contains(bindings, published.BindingID)
				}
			}
		}
		if !service {
			miss("service", string(field.ServiceRef.ID))
		}
		if !capability {
			miss("capability", string(field.CapabilityRef.ID))
		}
		if !path {
			miss("path", field.ID)
		}
	}
	for _, diagnostic := range description.Diagnostics {
		if !slices.ContainsFunc(instance.replies, func(reply any) bool { return portalHasMember(reply, strings.Split(diagnostic.MemberID, ".")) }) {
			miss("member", diagnostic.MemberID)
		}
	}
	if len(description.Diagnostics) != 0 {
		contract := description.Contributor.NativeContract
		if contract.Owner != string(instance.owner) || contract.Contract != instance.schema {
			miss("contract", contract.Contract)
		}
	}
	named := map[string]bool{}
	for _, field := range description.Fields {
		named["field "+field.ID] = true
	}
	for _, diagnostic := range description.Diagnostics {
		named["diagnostic "+diagnostic.ID] = true
	}
	for _, view := range description.Views {
		for _, id := range view.FieldIDs {
			if !named["field "+id] {
				miss("view field", id)
			}
		}
		for _, id := range view.DiagnosticIDs {
			if !named["diagnostic "+id] {
				miss("view diagnostic", id)
			}
		}
	}
	return missing
}

func decodePortalContribution(t *testing.T, factory *Factory, key semdriver.InstanceKey) portalContribution {
	t.Helper()
	data, err := factory.PortalContribution(key)
	if err != nil {
		t.Fatal(err)
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var description portalContribution
	if err := decoder.Decode(&description); err != nil {
		t.Fatal(err)
	}
	return description
}

// assertPortalHeld proves the description against the instance, then that a description which names something
// else fails: each mutation renames one thing and must be reported.
func assertPortalHeld(t *testing.T, factory *Factory, key semdriver.InstanceKey, instance portalInstance) {
	t.Helper()
	description := decodePortalContribution(t, factory, key)
	if len(description.Fields)+len(description.Diagnostics) == 0 {
		t.Fatal("the description names nothing")
	}
	if missing := portalMissing(description, instance); len(missing) != 0 {
		t.Fatalf("%s names what the instance does not hold: %v", key, missing)
	}
	reports := func(want string, mutate func(*portalContribution)) {
		t.Helper()
		changed := decodePortalContribution(t, factory, key)
		mutate(&changed)
		if missing := portalMissing(changed, instance); !slices.Contains(missing, want) {
			t.Errorf("%s: a description with a wrong name passed: want %q in %v", key, want, missing)
		}
	}
	for index := range description.Fields {
		reports("field pv.absent", func(d *portalContribution) { d.Fields[index].Ref.ID = "pv.absent" })
		reports("service pv.service.absent", func(d *portalContribution) { d.Fields[index].ServiceRef.ID = "pv.service.absent" })
		reports("capability pv.capability.absent", func(d *portalContribution) { d.Fields[index].CapabilityRef.ID = "pv.capability.absent" })
		reports("unit unit.absent", func(d *portalContribution) { d.Fields[index].UnitRef.ID = "unit.absent" })
		reports("pack "+string(description.Fields[index].ServiceRef.ID), func(d *portalContribution) { d.Fields[index].ServiceRef.Version = "9.0.0" })
		reports("view field "+description.Fields[index].ID, func(d *portalContribution) { d.Fields[index].ID = "renamed" })
	}
	for index := range description.Diagnostics {
		member := description.Diagnostics[index].MemberID + "_absent"
		reports("member "+member, func(d *portalContribution) { d.Diagnostics[index].MemberID = member })
		reports("view diagnostic "+description.Diagnostics[index].ID, func(d *portalContribution) { d.Diagnostics[index].ID = "renamed" })
	}
	if len(description.Diagnostics) != 0 {
		reports("contract other/v1", func(d *portalContribution) { d.Contributor.NativeContract.Contract = "other/v1" })
		reports("contract "+description.Contributor.NativeContract.Contract, func(d *portalContribution) { d.Contributor.NativeContract.Owner = "other" })
	}
}

// awaitPortalValue waits for the publication that holds the value of the page.
func awaitPortalValue(t *testing.T, input semdriver.SemanticInput, fact semreg.DefinitionID) semreg.Snapshot {
	t.Helper()
	ctx := managedStepContext(t)
	for {
		cut, err := input.Capture(ctx, semdriver.Filter{})
		if err != nil {
			t.Fatal(err)
		}
		for _, snapshot := range cut.Snapshots {
			for _, published := range snapshot.Facts {
				if published.Key.FactID == fact {
					return snapshot
				}
			}
		}
		select {
		case <-ctx.Done():
			t.Fatalf("no %s was published", fact)
		case <-time.After(5 * time.Millisecond):
		}
	}
}

// Each instance starts on recorded replies on a managed host.
func TestPortalContributionNamesOnlyWhatAStartedInstanceHolds(t *testing.T) {
	// start opens one instance and proves its page against its publication.
	start := func(t *testing.T, config semdriver.Config, fact semreg.DefinitionID, adapt func(semdriver.Instance)) {
		t.Helper()
		host := openNativeTestHost(t, t.TempDir(), config, adapt)
		factory := new(Factory)
		if _, err := factory.Plan(config); err != nil {
			t.Fatal(err)
		}
		key := semdriver.InstanceKey(config.Instance)
		assertPortalHeld(t, factory, key, portalInstance{snapshot: awaitPortalValue(t, host.session.SemanticInput(), fact)})
	}
	t.Run("sunspec", func(t *testing.T) {
		peer := startNativePeer(t, nativeSunSpecImage(t))
		config := nativeSunSpecConfig(t, peer, time.Hour)
		host := openNativeTestHost(t, t.TempDir(), config, nil)
		factory := new(Factory)
		if _, err := factory.Plan(config); err != nil {
			t.Fatal(err)
		}
		instance := portalInstance{snapshot: host.snapshot(t)}
		requests := peer.count()
		assertPortalHeld(t, factory, "solar-east", instance)
		if got := peer.count(); got != requests {
			t.Fatalf("the description sent %d requests", got-requests)
		}
	})
	t.Run("sunspec rtu", func(t *testing.T) {
		endpoint := &sunSpecRTUTestEndpoint{generation: 1, image: sunSpecRTUImage(t, 103, 123.4, false)}
		start(t, sunSpecRTUStepConfig("/dev/synthetic-sunspec"), "pv.ac.frequency", func(instance semdriver.Instance) {
			instance.(*sunSpecRTUInstance).open = func(config modbus.RTUProductionConfig) (sunSpecRTUEndpoint, error) {
				endpoint.admission = config.Admission
				return endpoint, nil
			}
		})
	})
	t.Run("protocol ii", func(t *testing.T) {
		config := protocolIITestConfig("MID")
		config.Options = json.RawMessage(strings.Replace(string(config.Options), `"unit_id":17`, `"unit_id":17,"pacing":{"cycle":3600000000000}`, 1))
		start(t, config, "pv.ac.frequency", func(instance semdriver.Instance) {
			instance.(*protocolIIInstance).open = func(port modbus.RTUProductionConfig) (growattEndpoint, error) {
				return &protocolIITestEndpoint{t: t, admission: port.Admission}, nil
			}
		})
	})
	t.Run("battery", func(t *testing.T) {
		config := growattTestConfig()
		config.Options = bytes.Replace(config.Options, []byte(`"unit_id":1`), []byte(`"unit_id":1,"pacing":{"cycle":3600000000000}`), 1)
		endpoint := growattTestEndpoint(t)
		start(t, config, "storage.state.soc", func(instance semdriver.Instance) {
			instance.(*growattInstance).open = func(port modbus.RTUProductionConfig) (growattEndpoint, error) {
				endpoint.admission = port.Admission
				return endpoint, nil
			}
		})
	})
	t.Run("charger", func(t *testing.T) {
		testManagedChargerHost(t, t.TempDir(), func(_ *runtime.Runtime, factory gen3ReplayFactory, current chargerReplayState) {
			// The recorded readback that follows a setting states the configured current.
			checkChargerSetting(t, current.start, current.endpoint, current.cut)
			snapshot := awaitPortalValue(t, current.start.session.SemanticInput(), "evse.limit.configured_current")
			assertPortalHeld(t, factory.Factory, "evse-east", portalInstance{snapshot: snapshot})
		})
	})
	t.Run("huawei", func(t *testing.T) {
		peer, provider := startNativePeer(t, nil), newReadingHuaweiProvider(t)
		config := nativeHuaweiConfig(t, peer, 200*time.Millisecond)
		host := openNativeTestHost(t, t.TempDir(), config, func(instance semdriver.Instance) {
			instance.(*huaweiInstance).provider = provider
		})
		factory := new(Factory)
		if _, err := factory.Plan(config); err != nil {
			t.Fatal(err)
		}
		instance := portalInstance{}
		instance.owner, instance.schema = portalMethod(t, host, "read-instance-status")
		reply := func() {
			raw, failure := host.invoke(t, "read-instance-status", `{}`)
			if failure != "" {
				t.Fatal(failure)
			}
			var decoded any
			if err := json.Unmarshal(raw, &decoded); err != nil {
				t.Fatal(err)
			}
			instance.replies = append(instance.replies, decoded)
		}
		reply()
		// A child states a refusal only when it answers and is not published: after its identity was refused,
		// an incomplete cycle cannot admit it again.
		healthy := provider.cycle.Children[0]
		provider.set(func(p *readingHuaweiProvider) {
			p.cycle.Children = []huawei.ProviderChildObservation{{UnitID: 1, Evidence: huawei.ProviderEvidenceWithheld, Reason: huawei.ProviderReasonIdentityMismatch}}
		})
		awaitHuaweiStatus(t, host, func(status huaweiInstanceStatus) bool {
			return len(status.Children) == 1 && status.Children[0].IdentityLinkState == semreg.LinkWithdrawn
		})
		provider.set(func(p *readingHuaweiProvider) {
			p.cycle.Outcome, p.cycle.Children = huawei.ProviderCycleIncomplete, []huawei.ProviderChildObservation{healthy}
		})
		awaitHuaweiStatus(t, host, func(status huaweiInstanceStatus) bool {
			return len(status.Children) == 1 && status.Children[0].Refusal != ""
		})
		reply()
		assertPortalHeld(t, factory, "logger-east", instance)
	})
}

// portalMethod returns the owner and schema of a method of the started instance.
func portalMethod(t *testing.T, host *nativeTestHost, local string) (semdriver.DriverKind, string) {
	t.Helper()
	ctx := context.Background()
	cut, err := host.Cut(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cut.Close() }()
	entries, err := cut.List(ctx, host.session.Native().Root(), tree.Page{Size: 64, Filter: tree.Filter{Kind: tree.EntryMethod}})
	if err != nil {
		t.Fatal(err)
	}
	owners := map[semdriver.NamespaceID]semdriver.DriverKind{}
	for _, entry := range cut.Roster() {
		owners[entry.Key] = entry.Owner
	}
	for _, entry := range entries.Entries {
		described, err := cut.Describe(ctx, entry.Ref)
		if err != nil {
			t.Fatal(err)
		}
		if string(described.Local) == local && !described.Withdrawn {
			return owners[described.Namespace], string(described.Schema)
		}
	}
	t.Fatalf("the instance has no method %s", local)
	return "", ""
}
