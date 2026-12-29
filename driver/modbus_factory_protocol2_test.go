package driver

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-modbusreg/growatt"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/life"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/tree"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/graph"
)

func protocolIITestConfig(family string) semdriver.Config {
	cfg := growattTestConfig()
	cfg.Options = json.RawMessage(strings.ReplaceAll(`{"protocol_ii":{"family":"FAMILY","unit_id":17,"freshness":{
		"policy_id":"pv.telemetry.fast.v1","version":"1.0.0","fresh_for_ns":"60000000000",
		"retain_for_ns":"300000000000","max_wall_uncertainty_ns":"0"}}}`, "FAMILY", family))
	return cfg
}

func TestProtocolIIRequiresDocumentedConfiguredFamily(t *testing.T) {
	for _, family := range []string{"", "MIN"} {
		if _, err := new(Factory).Plan(protocolIITestConfig(family)); !errors.Is(err, growatt.ErrGrowattNoAdmissibleProfile) {
			t.Errorf("family %q: %v", family, err)
		}
	}
}

func TestManagedProtocolIIRetainsTheTwoConfiguredReadWindows(t *testing.T) {
	ctx := context.Background()
	factory := new(Factory)
	plans, err := factory.Plan(protocolIITestConfig("MID"))
	if err != nil {
		t.Fatal(err)
	}
	instance, err := factory.Construct(ctx, plans[0])
	if err != nil {
		t.Fatal(err)
	}
	endpoint := &protocolIITestEndpoint{t: t}
	instance.(*protocolIIInstance).open = func(config modbus.RTUProductionConfig) (growattEndpoint, error) {
		if config.Serial.Path != "/dev/synthetic-rs485" || config.Endpoint != "battery-east" {
			t.Fatalf("unexpected configured endpoint: %+v", config)
		}
		endpoint.admission = config.Admission
		return endpoint, nil
	}
	session := &growattTestSession{members: map[string]semdriver.NativeReader{}}
	if err := instance.Start(ctx, session); err != nil {
		t.Fatal(err)
	}
	if !session.committed {
		t.Fatal("Protocol II facts were not committed")
	}
	for _, source := range session.batch.SourceUpserts {
		if err := source.Validate(); err != nil {
			t.Fatal(err)
		}
	}
	for _, resource := range session.batch.ResourceUpserts {
		if err := resource.Validate(); err != nil {
			t.Fatal(err)
		}
	}
	for fact, want := range map[semreg.DefinitionID]semreg.Decimal{
		"pv.dc.aggregate_power":        {Coefficient: "12"},
		"pv.ac.aggregate_active_power": {Coefficient: "325", Exponent10: -1},
		"pv.energy.generated":          {Coefficient: "9", Exponent10: 6},
		"pv.temperature.inverter":      {Coefficient: "29865", Exponent10: -2},
		"pv.dc.voltage":                {Coefficient: "101", Exponent10: -1},
		"pv.dc.current":                {Coefficient: "42", Exponent10: -1},
		"pv.dc.power":                  {Coefficient: "35", Exponent10: -1},
	} {
		found := false
		for _, candidate := range session.batch.FactUpserts {
			if candidate.Key.FactID != fact {
				continue
			}
			if fact == "pv.dc.voltage" || fact == "pv.dc.current" || fact == "pv.dc.power" {
				subject := candidate.Key.Dimensions[0].Value.Text
				if subject == nil || !strings.HasSuffix(*subject, ":input-1") {
					continue
				}
			}
			found = true
			if candidate.Value.Quantity == nil || candidate.Value.Quantity.Number != want || candidate.Quality.Promotion != semreg.PromotionPromoted {
				t.Errorf("%s = %+v, want promoted %+v", fact, candidate.Value.Quantity, want)
			}
		}
		if !found {
			t.Errorf("missing %s", fact)
		}
	}
	read := session.members["inverter:registers"]
	if read == nil {
		t.Fatal("no retained FC04 image")
	}
	raw, err := read(ctx)
	var image growatt.ProtocolIIFC04Slice
	if err != nil || json.Unmarshal(raw, &image) != nil || len(image.Words) != 250 || image.Words[125] != 15 || endpoint.reads != 2 {
		t.Fatalf("retained image = %+v, reads = %d, error = %v", image, endpoint.reads, err)
	}
	qualification := session.members["inverter:qualification"]
	if qualification == nil {
		t.Fatal("configured family provenance was not retained")
	}
	state, err := qualification(ctx)
	if err != nil || !strings.Contains(string(state), `"automatic_qualification":"unknown"`) ||
		!strings.Contains(string(state), `"identity_observed":false`) {
		t.Fatalf("qualification = %s, error = %v", state, err)
	}
	instance.FenceWithdrawal()
	if endpoint.admission.AdmitRTURead(modbus.RTUReadAdmissionRequest{
		Endpoint: "battery-east", UnitID: 17, Function: modbus.FunctionReadInputRegisters, Offset: 125, Quantity: 125,
	}) {
		t.Fatal("fenced instance admitted FC04")
	}
	if report := instance.Stop(ctx); !report.Confirmed || !endpoint.closed {
		t.Fatalf("stop = %+v, closed = %t", report, endpoint.closed)
	}
}

type protocolIITestEndpoint struct {
	t         *testing.T
	admission modbus.RTUReadAdmission
	reads     int
	closed    bool
}

func (e *protocolIITestEndpoint) Read(_ context.Context, unit byte, req modbus.ReadRegistersRequest) (modbus.ReadRegistersResponse, modbus.RTUReadEvidence, error) {
	e.t.Helper()
	admission := modbus.RTUReadAdmissionRequest{Endpoint: "battery-east", UnitID: unit, Function: req.Function(), Offset: req.Offset(), Quantity: req.Quantity()}
	if !e.admission.AdmitRTURead(admission) || unit != 17 || req.Offset() != uint16(125*e.reads) || e.reads >= 2 {
		e.t.Fatalf("unexpected FC04 window: %+v", admission)
	}
	words := make([]uint16, 125)
	if e.reads == 0 {
		words[0], words[2], words[36], words[56], words[93] = 1, 120, 325, 25, 255
		words[3], words[4], words[6] = 101, 42, 35
	} else {
		words[0] = 15
	}
	e.reads++
	return modbus.ReadRegistersResponse{Words: words, Provenance: modbus.ReadProvenance{
		Function: req.Function(), Table: modbus.InputRegisters, Offset: req.Offset(), Quantity: req.Quantity(),
	}}, modbus.RTUReadEvidence{ReceiptWall: time.Unix(1_800_000_000, 0), ReceivedAt: time.Second, ClockEpoch: "test-monotonic"}, nil
}

func (*protocolIITestEndpoint) Recover(context.Context) error { return nil }

func (e *protocolIITestEndpoint) Close() error {
	e.closed = true
	return nil
}

// protocolIITestIdentity is a synthetic FC03 observation of unit 17 for MID.
const protocolIITestIdentity = `{"unit_id":17,"function":3,
	"profile":{"schema":"Protocol II v1.24 TL3-X","family":"MID","device_type":4660,"model_build":[19777,22577],"protocol_version":292},
	"slices":[{"offset":9,"words":[18007,11569,0,0,0,0]},{"offset":23,"words":[21326,11568,12336,12544,0]},
		{"offset":43,"words":[4660]},{"offset":82,"words":[19777,22577]},{"offset":88,"words":[292]}]}`

func editedProtocolIIIdentity(t *testing.T, from, to string) string {
	t.Helper()
	if strings.Count(protocolIITestIdentity, from) != 1 {
		t.Fatalf("%q is not one part of the identity", from)
	}
	return strings.Replace(protocolIITestIdentity, from, to, 1)
}

// protocolIIHostConfig is one inverter at unit 17. Its cycles follow at once
// and a gated port releases them.
func protocolIIHostConfig(instance, family, identity string) semdriver.Config {
	config := protocolIITestConfig(family)
	config.Instance = instance
	config.Transport = json.RawMessage(strings.Replace(string(config.Transport), "/dev/synthetic-rs485", "/dev/synthetic-"+instance, 1))
	operands := `"unit_id":17,"pacing":{"cycle":1000000}`
	if identity != "" {
		operands += `,"identity":` + identity
	}
	config.Options = json.RawMessage(strings.Replace(string(config.Options), `"unit_id":17`, operands, 1))
	return config
}

func protocolIIPort(instance string, power int) *serialReplay {
	port := newSerialReplay(serialCycleProtocolII(), true)
	port.instance, port.replies = instance, protocolIIReplies(1, power)
	return port
}

type protocolIIHostFactory struct {
	inspectedFactory
	ports map[semdriver.InstanceKey]*serialReplay
}

func (f protocolIIHostFactory) Construct(ctx context.Context, plan semdriver.InstancePlan) (semdriver.Instance, error) {
	instance, err := f.inspectedFactory.Construct(ctx, plan)
	if err != nil {
		return nil, err
	}
	switch typed := instance.(inspectedInstance).Instance.(type) {
	case *protocolIIInstance:
		typed.open = f.ports[plan.Instance].open
	case *growattInstance:
		typed.open = f.ports[plan.Instance].open
	}
	return instance, nil
}

type protocolIIHost struct {
	*runtime.Runtime
	starts map[semdriver.InstanceKey]startObservation
}

// startProtocolIIHost runs the instances on one host until each start has
// ended. A SunSpec chain can be one of them.
func startProtocolIIHost(t *testing.T, state string, ports map[semdriver.InstanceKey]*serialReplay, configs ...semdriver.Config) protocolIIHost {
	t.Helper()
	return startProtocolIIHostWithAssets(t, state, ports, nil, managedHostOptions(managedStepContext(t), 512), configs...)
}

func startProtocolIIHostWithAssets(t *testing.T, state string, ports map[semdriver.InstanceKey]*serialReplay, assets map[semdriver.InstanceKey]semreg.AssetID, options runtime.HostOptions, configs ...semdriver.Config) protocolIIHost {
	t.Helper()
	ctx := managedStepContext(t)
	started := make(chan startObservation, len(configs))
	instances := make([]life.InstanceConfig, 0, len(configs))
	for _, config := range configs {
		key := semdriver.InstanceKey(config.Instance)
		instances = append(instances, life.InstanceConfig{Driver: modbusKind, Instance: key, Enabled: true, Config: config, Asset: assets[key]})
	}
	host, err := runtime.OpenHost(ctx, life.Installation{Key: "installation.test", Bridge: "bridge.test", StateDir: state, Instances: instances},
		options, protocolIIHostFactory{inspectedFactory: inspectedFactory{Factory: new(Factory), started: started}, ports: ports})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := host.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	if err := host.Start(ctx); err != nil {
		t.Fatal(err)
	}
	out := protocolIIHost{Runtime: host, starts: map[semdriver.InstanceKey]startObservation{}}
	for range configs {
		select {
		case start := <-started:
			switch instance := start.instance.(type) {
			case *sunSpecInstance:
				out.starts[instance.instance] = start
			case *growattInstance:
				out.starts[instance.instance] = start
			case *protocolIIInstance:
				out.starts[instance.instance] = start
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	return out
}

// member reads one native member of the inverter from a cut, as a consumer
// does. It returns nil when the instance registered no inverter node.
func (h protocolIIHost) member(t *testing.T, instance semdriver.InstanceKey, local string) []byte {
	t.Helper()
	ctx := managedStepContext(t)
	cut, err := h.Cut(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := cut.Close(); err != nil {
			t.Error(err)
		}
	}()
	root := h.starts[instance].session.Native().Root()
	nodes, err := cut.List(ctx, root, tree.Page{Size: 8, Filter: tree.Filter{Kind: tree.EntryNode, Contract: "modbus.growatt.protocol_ii/v1"}})
	if err != nil || len(nodes.Entries) > 1 {
		t.Fatalf("native nodes = %+v, %v", nodes.Entries, err)
	}
	if len(nodes.Entries) == 0 {
		return nil
	}
	path, err := tree.ParseNodePath(string(nodes.Entries[0].Ref))
	if err != nil {
		t.Fatal(err)
	}
	members, err := cut.List(ctx, semdriver.NodeRef{Bridge: root.Bridge, ID: path.NodeID()}, tree.Page{Size: 8})
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range members.Entries {
		if entry.Local == local {
			got, err := cut.Read(ctx, entry.Ref, tree.ReadOptions{})
			if err != nil {
				t.Fatal(err)
			}
			return got.Encoded
		}
	}
	t.Fatalf("no native member %s in %+v", local, members.Entries)
	return nil
}

// powers returns the published output power of every inverter on the host.
func (h protocolIIHost) powers(t *testing.T, reader semdriver.InstanceKey) []string {
	t.Helper()
	cut, err := h.starts[reader].session.SemanticInput().Capture(managedStepContext(t), semdriver.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, snapshot := range cut.Snapshots {
		for _, candidate := range candidatesOf(snapshot, "pv.ac.aggregate_active_power") {
			out = append(out, string(candidate.Value.Quantity.Number.Coefficient))
		}
	}
	slices.Sort(out)
	return out
}

func assertProtocolIIReads(t *testing.T, port *serialReplay, reads, opens int) {
	t.Helper()
	if got := port.counts(); got.reads != reads || got.opens != opens {
		t.Fatalf("line = %+v, want %d reads and %d opens", got, reads, opens)
	}
}

func TestProtocolIIIdentityEvidenceDecidesAdmissionOfItsInstanceOnly(t *testing.T) {
	t.Parallel()
	other := editedProtocolIIIdentity(t, `"unit_id":17`, `"unit_id":18`)
	contrary := editedProtocolIIIdentity(t, `"family":"MID"`, `"family":"MAX"`)
	// The options after the identity of a first protocol_ii field.
	const cleared = `},"protocol_ii":null,"protocol_ii":{"family":"MID","unit_id":17,"pacing":{"cycle":1000000}`
	for _, test := range []struct {
		name, identity    string
		admitted, matched bool
		refusal           string // The cause when the evidence is no observation.
	}{
		{"absent", "", true, false, ""},
		{"null", "null", true, false, ""},
		{"matching", protocolIITestIdentity, true, true, ""},
		{"contrary MAX", editedProtocolIIIdentity(t, `"family":"MID"`, `"family":"MAX"`), false, false, ""},
		{"contrary MAC", editedProtocolIIIdentity(t, `"family":"MID"`, `"family":"MAC"`), false, false, ""},
		{"other unit, same family", other, true, false, ""},
		{"other unit, other family", strings.Replace(other, `"family":"MID"`, `"family":"MAX"`, 1), true, false, ""},
		{"function as text", editedProtocolIIIdentity(t, `"function":3`, `"function":"3"`), false, false, "invalid Modbus configuration object"},
		{"unknown field", editedProtocolIIIdentity(t, `"unit_id":17`, `"unit_id":17,"source":"host"`), false, false, "invalid Modbus configuration object"},
		{"contrary family, then the configured one", editedProtocolIIIdentity(t, `"family":"MID"`, `"family":"MAX","family":"MID"`), false, false, `"family" is stated twice`},
		{"other unit, then the configured one", editedProtocolIIIdentity(t, `"unit_id":17`, `"unit_id":18,"unit_id":17`), false, false, `"unit_id" is stated twice`},
		{"contrary observation, then a matching one", editedProtocolIIIdentity(t, `"family":"MID"`, `"family":"MAX"`) + `,"identity":` + protocolIITestIdentity, false, false, "trailing data"},
		{"contrary, then null and options without identity", contrary + cleared, false, false, ""},
		{"contrary, then null and a matching one", contrary + cleared + `,"identity":` + protocolIITestIdentity, false, false, "trailing data"},
		{"other unit, then null and options without identity", other + cleared, true, false, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			east, west := protocolIIPort("east", 325), protocolIIPort("west", 417)
			host := startProtocolIIHost(t, t.TempDir(), map[semdriver.InstanceKey]*serialReplay{"east": east, "west": west},
				protocolIIHostConfig("east", "MID", test.identity), protocolIIHostConfig("west", "MAX", ""))
			if err := host.starts["west"].err; err != nil {
				t.Fatalf("sibling start: %v", err)
			}
			west.await(t)
			west.await(t)
			if test.admitted {
				if err := host.starts["east"].err; err != nil {
					t.Fatal(err)
				}
				east.await(t)
				east.await(t)
				if got := host.powers(t, "west"); !slices.Equal(got, []string{"325", "417"}) {
					t.Fatalf("published powers = %v", got)
				}
				var state struct {
					Family    string `json:"configured_family"`
					Unit      int    `json:"configured_unit"`
					Automatic string `json:"automatic_qualification"`
					Observed  bool   `json:"identity_observed"`
				}
				payload := host.member(t, "east", "qualification")
				if err := json.Unmarshal(payload, &state); err != nil || state.Family != "MID" || state.Unit != 17 ||
					state.Automatic != "unknown" || state.Observed != test.matched {
					t.Fatalf("qualification = %s (%v), want identity observed %t", payload, err, test.matched)
				}
				assertProtocolIIReads(t, east, 2, 1)
			} else {
				err := host.starts["east"].err
				if err == nil {
					t.Fatalf("the inverter started: line = %+v", east.counts())
				}
				status := awaitStartStatus(t, managedStepContext(t), host.Runtime, protocolIIHostConfig("east", "MID", ""), func(status life.Status) bool {
					return status.ObservedState == life.ObservedFailed
				})
				refused := errors.Is(err, growatt.ErrGrowattNoAdmissibleProfile)
				if test.refusal != "" {
					refused = err != nil && strings.Contains(err.Error(), test.refusal)
				}
				if !refused || status.Reason != life.ReasonConfigInvalid || status.NextAttempt != 0 {
					t.Fatalf("start = %v, status = %s, next attempt %d", err, status.Reason, status.NextAttempt)
				}
				if payload := host.member(t, "east", "registers"); payload != nil {
					t.Fatalf("a refused inverter has registers: %s", payload)
				}
				assertProtocolIIReads(t, east, 0, 0)
			}

			// The sibling keeps its cycle.
			west.set(func() { west.replies = protocolIIReplies(1, 533) })
			west.step(t, "")
			want := []string{"533"}
			if test.admitted {
				want = []string{"325", "533"}
			}
			if got := host.powers(t, "west"); !slices.Equal(got, want) {
				t.Fatalf("published powers after the sibling's cycle = %v, want %v", got, want)
			}
		})
	}
}

func TestProtocolIIRefusesAnIdentityThatIsNoObservation(t *testing.T) {
	for name, edit := range map[string][2]string{
		"unit":             {`"unit_id":17`, `"unit_id":0`},
		"function":         {`"function":3`, `"function":4`},
		"schema":           {`"schema":"Protocol II v1.24 TL3-X"`, `"schema":"other"`},
		"family":           {`"family":"MID"`, `"family":"MIN"`},
		"device type":      {`"device_type":4660`, `"device_type":4661`},
		"first build word": {`"model_build":[19777,22577]`, `"model_build":[19778,22577]`},
		"last build word":  {`"model_build":[19777,22577]`, `"model_build":[19777,22578]`},
		"third build word": {`"model_build":[19777,22577]`, `"model_build":[19777,22577,1]`},
		"one build word":   {`"model_build":[19777,22577]`, `"model_build":[19777]`},
		"protocol version": {`"protocol_version":292`, `"protocol_version":293`},
		"null word":        {`18007,11569,0,`, `18007,11569,null,`},
		"no slice words":   {`"offset":43,"words":[4660]`, `"offset":43`},
		"slice offset":     {`"offset":43`, `"offset":44`},
		"slice width":      {`"words":[4660]`, `"words":[4660,0]`},
		"missing slice":    {`,{"offset":88,"words":[292]}`, ``},
		"firmware text":    {`18007,11569`, `1,11569`},
		"serial text":      {`21326,11568`, `1,11568`},
		"family and unit":  {protocolIITestIdentity, `{"unit_id":17,"profile":{"family":"MID"}}`},
		"family by case":   {`"family":"MID"`, `"Family":"MAX","family":"MID"`},
		"words twice":      {`"words":[4660]`, `"words":[4661],"words":[4660]`},
		"profile twice":    {`"profile":{`, `"profile":{"family":"MAX"},"profile":{`},
	} {
		t.Run(name, func(t *testing.T) {
			assertProtocolIIIdentityRefused(t, editedProtocolIIIdentity(t, edit[0], edit[1]))
		})
	}
}

// A missing word is refused also where the other statement of it is zero.
func TestProtocolIIRefusesAMissingWordWhoseCounterpartIsZero(t *testing.T) {
	zero := strings.NewReplacer(`4660`, `0`, `[19777,22577]`, `[19777,0]`, `292`, `0`).Replace(protocolIITestIdentity)
	config := protocolIIOptions{Identity: protocolIIIdentityJSON(zero)}
	if _, err := config.identityObservation(); err != nil {
		t.Fatalf("an observation with zero words is refused: %v", err)
	}
	for name, edit := range map[string][2]string{
		"absent device type":      {`"device_type":0,`, ``},
		"null device type":        {`"device_type":0`, `"device_type":null`},
		"null build word":         {`"model_build":[19777,0]`, `"model_build":[19777,null]`},
		"absent protocol version": {`,"protocol_version":0`, ``},
		"null protocol version":   {`"protocol_version":0`, `"protocol_version":null`},
		"null type slice word":    {`"offset":43,"words":[0]`, `"offset":43,"words":[null]`},
		"null build slice word":   {`"words":[19777,0]`, `"words":[19777,null]`},
	} {
		t.Run(name, func(t *testing.T) {
			if strings.Count(zero, edit[0]) != 1 {
				t.Fatalf("%q is not one part of the identity", edit[0])
			}
			assertProtocolIIIdentityRefused(t, strings.Replace(zero, edit[0], edit[1], 1))
		})
	}
}

func assertProtocolIIIdentityRefused(t *testing.T, identity string) {
	t.Helper()
	factory := new(Factory)
	plans, err := factory.Plan(protocolIIHostConfig("east", "MID", identity))
	if err != nil {
		t.Fatal(err)
	}
	instance, err := factory.Construct(context.Background(), plans[0])
	if err != nil {
		t.Fatal(err)
	}
	port := protocolIIPort("east", 325)
	instance.(*protocolIIInstance).open = port.open
	session := &growattTestSession{instance: "east", members: map[string]semdriver.NativeReader{}}
	err = instance.Start(context.Background(), session)
	assertStartErrorDecision(t, err, false)
	if session.committed || len(session.members) != 0 {
		t.Fatal("a refused identity published")
	}
	assertProtocolIIReads(t, port, 0, 0)
	if report := instance.Stop(context.Background()); !report.Confirmed {
		t.Fatalf("stop = %+v", report)
	}
}

func TestProtocolIIStopDuringAReadLeavesTheSibling(t *testing.T) {
	t.Parallel()
	east, west := protocolIIPort("east", 325), protocolIIPort("west", 417)
	host := startProtocolIIHost(t, t.TempDir(), map[semdriver.InstanceKey]*serialReplay{"east": east, "west": west},
		protocolIIHostConfig("east", "MID", protocolIITestIdentity), protocolIIHostConfig("west", "MAX", ""))
	for name, port := range map[semdriver.InstanceKey]*serialReplay{"east": east, "west": west} {
		if err := host.starts[name].err; err != nil {
			t.Fatal(err)
		}
		port.await(t)
		port.await(t)
	}
	// The second cycle of each inverter waits in its first read.
	if report := host.starts["east"].instance.Stop(managedStepContext(t)); !report.Confirmed {
		t.Fatalf("stop = %+v", report)
	}
	if got := east.counts(); got.reads != 2 || got.closes != 1 {
		t.Fatalf("stopped line = %+v", got)
	}
	west.set(func() { west.replies = protocolIIReplies(1, 533) })
	west.step(t, "")
	if got := host.powers(t, "west"); !slices.Contains(got, "533") {
		t.Fatalf("published powers = %v", got)
	}
}

func TestProtocolIICancelledStartPublishesNothing(t *testing.T) {
	factory := new(Factory)
	plans, err := factory.Plan(protocolIIHostConfig("east", "MID", protocolIITestIdentity))
	if err != nil {
		t.Fatal(err)
	}
	instance, err := factory.Construct(context.Background(), plans[0])
	if err != nil {
		t.Fatal(err)
	}
	port := protocolIIPort("east", 325)
	<-port.gate // The first read waits.
	instance.(*protocolIIInstance).open = port.open
	session := &growattTestSession{instance: "east", members: map[string]semdriver.NativeReader{}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ended := make(chan error, 1)
	go func() { ended <- instance.Start(ctx, session) }()
	select {
	case <-port.arrived:
	case err := <-ended:
		t.Fatalf("the start ended before its first read: %v", err)
	}
	cancel()
	select {
	case err := <-ended:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("start = %v", err)
		}
	case <-managedStepContext(t).Done():
		t.Fatal("the cancelled start did not end")
	}
	if got := port.counts(); session.committed || len(session.members) != 0 || got.reads != 0 || got.closes != 1 {
		t.Fatalf("committed = %t, members = %d, line = %+v", session.committed, len(session.members), got)
	}
}

// protocolIIPointImage holds synthetic words. The test states their points by
// hand, from the documented scales and code lists.
func protocolIIPointImage() []uint16 {
	words := make([]uint16, 250)
	for offset, word := range map[int]uint16{
		0: 1, 1: 1, 2: 2, 4: 42, 37: 5003, 41: 2301, 58: 9, 93: 255, 94: 412, 101: 87, 104: 42, 113: 64, 125: 500,
		141: 0x0102, 143: 0xfff6, 174: 0x0002, 177: 0x0009, 198: 2, 200: 1500, 206: 0x2a03, 232: 0xffff, 233: 0xfff6, 238: 9,
	} {
		words[offset] = word
	}
	return words
}

type protocolIITestPoint struct {
	Offset, Width int
	Bit           *int
	Name, Unit    string
	Scale, Value  *float64
	Code          string
	Set           *bool
	Raw           *int
	Validity      string
}

func (p protocolIITestPoint) equal(want protocolIITestPoint) bool {
	near := func(a, b *float64) bool { return (a == nil) == (b == nil) && (a == nil || math.Abs(*a-*b) < 1e-9) }
	same := func(a, b *int) bool { return (a == nil) == (b == nil) && (a == nil || *a == *b) }
	return p.Offset == want.Offset && p.Width == want.Width && p.Name == want.Name && p.Unit == want.Unit && p.Code == want.Code &&
		p.Validity == want.Validity && near(p.Scale, want.Scale) && near(p.Value, want.Value) && same(p.Bit, want.Bit) && same(p.Raw, want.Raw) &&
		(p.Set == nil) == (want.Set == nil) && (p.Set == nil || *p.Set == *want.Set)
}

func TestProtocolIIRegistersStateUnitsScalesAndValidity(t *testing.T) {
	t.Parallel()
	reading := func(offset, width int, name, unit string, scale, value float64) protocolIITestPoint {
		return protocolIITestPoint{Offset: offset, Width: width, Name: name, Unit: unit, Scale: &scale, Value: &value, Validity: "valid"}
	}
	word := func(offset int, name, code string, raw int, validity string) protocolIITestPoint {
		return protocolIITestPoint{Offset: offset, Width: 1, Name: name, Code: code, Raw: &raw, Validity: validity}
	}
	bit := func(offset, bit int, name string, set bool) protocolIITestPoint {
		return protocolIITestPoint{Offset: offset, Width: 1, Bit: &bit, Name: name, Set: &set, Validity: "valid"}
	}
	opaque := func(offset, bit, raw int) protocolIITestPoint {
		set := true
		return protocolIITestPoint{Offset: offset, Width: 1, Bit: &bit, Set: &set, Raw: &raw, Validity: "unknown"}
	}
	common := map[int][]protocolIITestPoint{
		0:   {word(0, "inverter_run_state", "normal", 1, "valid")},
		1:   {reading(1, 2, "aggregate_pv_input_power", "W", 0.1, 6553.8)},
		3:   {reading(3, 1, "pv_input_voltage", "V", 0.1, 0)}, // No sentinel is documented.
		4:   {reading(4, 1, "pv_input_current", "A", 0.1, 4.2)},
		37:  {reading(37, 1, "grid_frequency", "Hz", 0.01, 50.03)},
		40:  {reading(40, 2, "phase_1_apparent_power", "VA", 0.1, 230.1)},
		57:  {reading(57, 2, "total_work_time", "s", 0.5, 4.5)},
		93:  {reading(93, 1, "inverter_temperature", "C", 0.1, 25.5)},
		94:  {word(94, "inverter_ipm_temperature", "", 412, "unknown")},
		101: {reading(101, 1, "real_output_power_percent", "percent", 1, 87)},
		104: {word(104, "derating_code", "", 42, "invalid")},
		125: {word(125, "", "", 500, "absent")},
		141: {word(141, "pid_working_status", "normal", 0x0102, "valid"), opaque(141, 8, 0x0102)},
		143: {reading(143, 1, "string_current", "A", 0.1, -1)},
		177: {bit(177, 0, "output_overvoltage", true), bit(177, 1, "isolation", false), bit(177, 2, "bus_voltage", false), opaque(177, 3, 9)},
		198: {word(198, "aging_test_flag", "", 2, "invalid")},
		200: {reading(200, 1, "pv_isolation", "kilohm", 1, 1500)},
		206: {word(206, "compensation_status", "both", 0x2a03, "valid"), word(206, "compensation_ratio", "", 42, "unknown")},
		232: {reading(232, 2, "output_reactive_power", "W", 0.1, -1)},
		238: {word(238, "arc_fault_status", "", 9, "invalid")},
	}
	for index := range 16 {
		common[174] = append(common[174], bit(174, index, "string_unmatch_bits", index == 1))
	}
	for family, own := range map[string]protocolIITestPoint{
		"MAX": reading(113, 1, "real_output_power_percent", "percent", 1, 64),
		"MID": word(113, "", "", 64, "absent"),
		"MAC": word(113, "", "", 64, "absent"),
	} {
		t.Run(family, func(t *testing.T) {
			t.Parallel()
			image, port := protocolIIPointImage(), protocolIIPort("east", 0)
			port.replies = func(offset, quantity uint16) []uint16 { return slices.Clone(image[offset : offset+quantity]) }
			host := startProtocolIIHost(t, t.TempDir(), map[semdriver.InstanceKey]*serialReplay{"east": port}, protocolIIHostConfig("east", family, ""))
			if err := host.starts["east"].err; err != nil {
				t.Fatal(err)
			}
			var registers struct {
				Offset *int
				Words  []uint16
				Points []protocolIITestPoint
			}
			if err := json.Unmarshal(host.member(t, "east", "registers"), &registers); err != nil {
				t.Fatal(err)
			}
			if registers.Offset == nil || *registers.Offset != 0 || !slices.Equal(registers.Words, image) {
				t.Fatalf("raw image changed: offset %v, words %v", registers.Offset, registers.Words)
			}
			got, covered := map[int][]protocolIITestPoint{}, map[int]bool{}
			for _, point := range registers.Points {
				got[point.Offset] = append(got[point.Offset], point)
				for word := range point.Width {
					covered[point.Offset+word] = true
				}
			}
			if len(covered) != len(image) {
				t.Errorf("points cover %d words, want %d", len(covered), len(image))
			}
			check := func(offset int, want []protocolIITestPoint) {
				if !slices.EqualFunc(got[offset], want, protocolIITestPoint.equal) {
					have, _ := json.Marshal(got[offset])
					expected, _ := json.Marshal(want)
					t.Errorf("offset %d = %s\nwant %s", offset, have, expected)
				}
			}
			for offset, want := range common {
				check(offset, want)
			}
			check(113, []protocolIITestPoint{own})
			assertProtocolIIReads(t, port, 2, 1)
		})
	}
}

func TestProtocolIIAnUndocumentedRunStateKeepsTheLastReading(t *testing.T) {
	t.Parallel()
	port := protocolIIPort("east", 325)
	host := startProtocolIIHost(t, t.TempDir(), map[semdriver.InstanceKey]*serialReplay{"east": port}, protocolIIHostConfig("east", "MID", ""))
	if err := host.starts["east"].err; err != nil {
		t.Fatal(err)
	}
	port.await(t)
	port.await(t)
	before := host.member(t, "east", "registers")
	port.set(func() { port.replies = protocolIIReplies(2, 417) })
	port.step(t, "")
	if after := host.member(t, "east", "registers"); before == nil || string(after) != string(before) {
		t.Fatalf("registers = %s, want %s", after, before)
	}
	if got := host.powers(t, "east"); !slices.Equal(got, []string{"325"}) {
		t.Fatalf("published powers = %v", got)
	}
}

// The published run state is compared with the vocabulary that the same cut
// declares for its fact.
func TestProtocolIIRunStateUsesTheDeclaredVocabulary(t *testing.T) {
	t.Parallel()
	port := protocolIIPort("east", 325)
	host := startProtocolIIHost(t, t.TempDir(), map[semdriver.InstanceKey]*serialReplay{"east": port}, protocolIIHostConfig("east", "MID", ""))
	if err := host.starts["east"].err; err != nil {
		t.Fatal(err)
	}
	port.await(t)
	port.await(t)
	ctx := managedStepContext(t)
	cut, err := host.Cut(ctx)
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := cut.Catalog(ctx)
	if err := errors.Join(err, cut.Close()); err != nil {
		t.Fatal(err)
	}
	const operating, fault = semreg.DefinitionID("pv.status.operating"), semreg.DefinitionID("pv.status.fault")
	declared := map[semreg.DefinitionID][]semreg.Symbol{}
	for _, field := range catalog.FieldMetadata {
		if id := field.Definition.ID; id == operating || id == fault {
			for _, symbol := range field.Symbols.Values {
				declared[id] = append(declared[id], semreg.Symbol{Namespace: symbol.Namespace, Token: symbol.Token, Known: true})
			}
		}
	}
	published := func() semreg.FactCandidate {
		t.Helper()
		captured, err := host.starts["east"].session.SemanticInput().Capture(managedStepContext(t), semdriver.Filter{})
		if err != nil {
			t.Fatal(err)
		}
		var states, powers []semreg.FactCandidate
		for _, snapshot := range captured.Snapshots {
			states = append(append(states, candidatesOf(snapshot, operating)...), candidatesOf(snapshot, fault)...)
			powers = append(powers, candidatesOf(snapshot, "pv.ac.aggregate_active_power")...)
		}
		if len(states) != 1 || states[0].Value == nil || states[0].Value.Symbol == nil || len(powers) != 1 {
			t.Fatalf("run states %+v and powers %+v, want one symbol and one power", states, powers)
		}
		// The state has the scope and the provenance of the other inverter
		// values of its reading.
		type origin struct {
			Dimensions []semreg.Dimension
			Binding    *semreg.NativeBindingID
			Epoch      *semreg.SourceEpochID
			Generation *semreg.Uint64
			Origin     semreg.OriginRef
			Evidence   []semreg.EvidenceRef
			Quality    semreg.Quality
			Times      semreg.Times
		}
		of := func(c semreg.FactCandidate) origin {
			c.Origin.OriginID = "" // names the one fact
			return origin{c.Key.Dimensions, c.BindingID, c.SourceEpochID, c.DriverGeneration, c.Origin, c.Evidence, c.Quality, c.Times}
		}
		if got, want := of(states[0]), of(powers[0]); !reflect.DeepEqual(got, want) {
			t.Fatalf("origin of the run state = %+v, want %+v", got, want)
		}
		return states[0]
	}
	native := func() uint16 {
		t.Helper()
		var image struct{ Words []uint16 }
		if err := json.Unmarshal(host.member(t, "east", "registers"), &image); err != nil || len(image.Words) != 250 {
			t.Fatalf("native image = %+v, %v", image, err)
		}
		return image.Words[0]
	}
	for _, reading := range []struct {
		code  int
		fact  semreg.DefinitionID
		token string
	}{{0, operating, "idle"}, {1, operating, "generating"}, {3, fault, "present"}, {0, operating, "idle"}} {
		port.set(func() { port.replies = protocolIIReplies(reading.code, 325) })
		port.step(t, "")
		got, want := published(), semreg.Symbol{Namespace: reading.fact, Token: reading.token, Known: true}
		if got.Key.FactID != reading.fact || *got.Value.Symbol != want || !slices.Contains(declared[reading.fact], *got.Value.Symbol) {
			t.Errorf("run state %d is published as %s %+v, want %+v of the declared %+v", reading.code, got.Key.FactID, *got.Value.Symbol, want, declared[reading.fact])
		}
		if raw := native(); raw != uint16(reading.code) {
			t.Errorf("native run state = %d, want %d", raw, reading.code)
		}
	}
	before := published()
	port.set(func() { port.replies = protocolIIReplies(2, 417) })
	port.step(t, "")
	if after := published(); after.Key.FactID != before.Key.FactID || *after.Value.Symbol != *before.Value.Symbol || !reflect.DeepEqual(after.Times.ReceivedAt, before.Times.ReceivedAt) {
		t.Errorf("run state after an undocumented code = %+v, want %+v", after, before)
	}
}

// operatorSystem is a PV system that an operator configured, with the relation
// that joins the inverter to it.
func operatorSystem(inverter semreg.RelationKey) (semreg.Resource, semreg.RelationInstance) {
	slot, basis := "plant", []semreg.EvidenceRef{sunSpecEvidence("evidence.operator.configuration", "one plant")}
	origin := semreg.OriginRef{OriginID: "origin:operator:one-plant", Kind: semreg.OriginOperator, Evidence: basis}
	system := semreg.Resource{ResourceID: "resource:operator:one-plant", Kind: "resource.pv_system", State: semreg.ResourceCurrent, Origin: origin, Revision: "1",
		Anchor: semreg.ResourceAnchor{Class: semreg.AnchorFunction, Basis: semreg.AnchorOperatorSlot, Slot: &slot, Evidence: basis}}
	return system, semreg.RelationInstance{Definition: inverter.Definition, From: system.ResourceID, To: inverter.To, State: semreg.LinkQualified,
		BasisClass: semreg.RelationConfiguration, Basis: basis, Origin: origin, Revision: "1"}
}

// assertOperatorPath walks the graph from the operator resource. It must follow
// the operator relation and, with the ones behind it, the wanted number. When
// none is wanted the walk must follow nothing.
func assertOperatorPath(t *testing.T, host *runtime.Runtime, configured semreg.RelationInstance, want int) {
	t.Helper()
	ctx := managedStepContext(t)
	view, err := host.Cut(ctx)
	if err != nil {
		t.Fatal(err)
	}
	walk, err := view.Traverse(ctx, graph.TraversalRequest{Entry: graph.EntryPoint{Kind: graph.EntryResource, Resource: configured.From},
		Planes: []graph.PlaneID{graph.PlanePhysical}, Direction: graph.DirectionOutgoing, Depth: 8, PageSize: 256})
	if err := errors.Join(err, view.Close()); err != nil {
		t.Fatal(err)
	}
	joined := false
	for _, relation := range walk.Page.Relations {
		if relation.State != semreg.LinkQualified {
			t.Fatalf("the walk follows %+v", relation)
		}
		joined = joined || relation.Definition == configured.Definition && relation.From == configured.From && relation.To == configured.To
	}
	if joined != (want != 0) || len(walk.Page.Relations) != want {
		t.Fatalf("the walk from the operator resource follows %+v", walk.Page.Relations)
	}
}

// An operator can join the inverter to another PV system, of this endpoint's
// asset or of another one. The next observations publish their values and leave
// the inverter to that system. The endpoint states its own system again when
// the operator has withdrawn the relation. When the endpoint still holds its own
// relation as the operator states the other, the graph follows neither until the
// next successful poll ends the relation of the endpoint and no other record.
func TestProtocolIIKeepsTheInverterInAnOperatorSystem(t *testing.T) {
	t.Parallel()
	catalog, err := graph.Embedded()
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name string
		home semdriver.InstanceKey
		held bool
	}{{"east", "east", false}, {"west", "west", false}, {"east with the own relation held", "east", true}, {"west with the own relation held", "west", true}} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			home := test.home
			host, east, _ := startProtocolIIPair(t)
			first, sibling := host.graphOf(t, "east"), host.graphOf(t, "west")
			_, own := systemInverterAbsence(t, first)
			system, configured := operatorSystem(own)
			host.commitRelations(t, "east", func(batch *semreg.PublicationBatch) {
				batch.AbsenceUpserts = []semreg.RelationAbsence{{Definition: arrayDefinition, Resource: own.To, Side: semreg.AbsenceFrom, State: semreg.LinkQualified,
					BasisClass: semreg.RelationConfiguration, Basis: configured.Basis, Origin: configured.Origin, Revision: "1"}}
				if !test.held {
					batch.RelationWithdrawals = []semreg.RelationKey{own}
				}
			})
			host.commitRelations(t, home, func(batch *semreg.PublicationBatch) {
				batch.ResourceUpserts, batch.RelationUpserts = []semreg.Resource{system}, []semreg.RelationInstance{configured}
			})
			ownPath := configured
			ownPath.From = own.From
			seeded, producer := host.assetOf(t, "east", first.AssetID), host.assetOf(t, "west", sibling.AssetID)
			want := seeded.Relations
			if test.held {
				east.step(t, replayException) // A failed poll corrects nothing.
				failed := host.assetOf(t, "east", first.AssetID)
				if !reflect.DeepEqual(failed.Relations, seeded.Relations) || len(failed.Relations) < len(first.Relations) {
					t.Fatalf("relations %+v after a failed poll, want %+v", failed.Relations, seeded.Relations)
				}
				cut, err := graph.AssembleCut([]semreg.Snapshot{failed, producer}, catalog, graph.CutPartial)
				if err != nil {
					t.Fatal(err)
				}
				for _, key := range []semreg.RelationKey{own, relationKey(configured)} {
					if relation, ok := cut.Relation(key); !ok || relation.State != semreg.LinkConflict {
						t.Fatalf("relation %+v is not in conflict", relation)
					}
				}
				assertOperatorPath(t, host.Runtime, configured, 0)
				assertOperatorPath(t, host.Runtime, ownPath, 0)
				want = nil
				for _, relation := range seeded.Relations {
					if relation.State == semreg.LinkConflict {
						// The registry revises the record whose conflict ends.
						relation.State, relation.Revision = semreg.LinkQualified, "2"
					}
					if relationKey(relation) != own {
						want = append(want, relation)
					}
				}
				if len(want) != len(seeded.Relations)-1 {
					t.Fatalf("the endpoint does not hold its relation: %+v", seeded.Relations)
				}
			} else {
				assertOperatorPath(t, host.Runtime, configured, len(protocolIIRelations()))
			}
			former := candidatesOf(seeded, "pv.ac.aggregate_active_power")
			for cycle, power := range []int{533, 649, 533} {
				withdrawn := cycle == 2
				if withdrawn {
					host.commitRelations(t, home, func(batch *semreg.PublicationBatch) {
						batch.RelationWithdrawals = []semreg.RelationKey{relationKey(configured)}
					})
				}
				east.set(func() { east.replies = protocolIIReplies(3, power) })
				east.step(t, "")
				next := host.assetOf(t, "east", first.AssetID)
				value := candidatesOf(next, "pv.ac.aggregate_active_power")
				if len(former) != 1 || len(value) != 1 || !newReceipt(former[0], value[0]) {
					t.Fatalf("observation %+v after %+v", value, former)
				}
				former = value
				if len(seeded.RelationAbsences) != 1 || !reflect.DeepEqual(next.RelationAbsences, seeded.RelationAbsences) {
					t.Fatalf("absences %+v, want %+v", next.RelationAbsences, seeded.RelationAbsences)
				}
				if withdrawn {
					if got := topologyRelations(t, next); !slices.Equal(got, protocolIIRelations()) {
						t.Fatalf("relations %v after the operator relation, want %v", got, protocolIIRelations())
					}
					continue
				}
				if !reflect.DeepEqual(next.Relations, want) {
					t.Fatalf("relations %+v after the observation, want %+v", next.Relations, want)
				}
				if got := host.assetOf(t, "west", sibling.AssetID); !reflect.DeepEqual(got.Relations, producer.Relations) {
					t.Fatalf("the observation changed the relations of the other endpoint: %+v, want %+v", got.Relations, producer.Relations)
				}
				assertOperatorPath(t, host.Runtime, configured, len(protocolIIRelations()))
				assertOperatorPath(t, host.Runtime, ownPath, 0)
			}
		})
	}
}

// A state of a driver that stated no relation can hold the inverter in an
// operator system. The first read on that state leaves it there.
func TestProtocolIIFirstReadKeepsTheInverterInAnOperatorSystem(t *testing.T) {
	t.Parallel()
	state := t.TempDir()
	host := openProtocolIIOnState(t, state)
	first := host.snapshot(t)
	_, own := systemInverterAbsence(t, first)
	system, configured := operatorSystem(own)
	running := protocolIIHost{Runtime: host.Runtime, starts: map[semdriver.InstanceKey]startObservation{"east": host.startObservation}}
	running.commitRelations(t, "east", func(batch *semreg.PublicationBatch) {
		for _, relation := range first.Relations {
			batch.RelationWithdrawals = append(batch.RelationWithdrawals, relationKey(relation))
		}
		sortRelationKeys(batch.RelationWithdrawals)
		batch.ResourceUpserts, batch.RelationUpserts = []semreg.Resource{system}, []semreg.RelationInstance{configured}
	})
	interrupted := copyOfState(t, state)
	if err := host.Close(managedStepContext(t)); err != nil {
		t.Fatal(err)
	}
	for name, state := range map[string]string{"closed": state, "interrupted": interrupted} {
		again := openProtocolIIOnState(t, state)
		if got := again.snapshot(t); len(got.Facts) != len(first.Facts) || len(got.Relations) != len(first.Relations) {
			t.Fatalf("%s: %d values and relations %+v", name, len(got.Facts), got.Relations)
		}
		assertOperatorPath(t, again.Runtime, configured, len(protocolIIRelations()))
	}
}
