package driver

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/Project-Helianthus/helianthus-modbusreg/growatt"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/life"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/tree"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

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
