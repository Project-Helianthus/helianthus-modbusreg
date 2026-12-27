package driver

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/Project-Helianthus/helianthus-modbusreg/driver/evse/reader"
	"github.com/Project-Helianthus/helianthus-modbusreg/huawei"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// The failures of the last poll of a Huawei or SunSpec instance. They name the
// step only, because a transport error text carries the endpoint.
const (
	huaweiReconnectFailed   = "reconnect_failed"
	huaweiRefreshFailed     = "refresh_failed"
	huaweiPublicationFailed = "publication_failed"
)

// The reasons a child with current evidence is not published.
const (
	huaweiChildIdentityWithdrawn = "identity_withdrawn"
	huaweiChildNotPublished      = "not_published"
)

// huaweiStatusRecord is the outcome of the last poll. The poll writes it and
// native calls read it.
type huaweiStatusRecord struct {
	mu       sync.Mutex
	cycle    huawei.ProviderCycle
	children huaweiPVChildren
	failure  string
}

func (r *huaweiStatusRecord) fail(reason string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.failure = reason
}

func (r *huaweiStatusRecord) record(cycle huawei.ProviderCycle, session *endpointPublicationSession, publication error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cycle, r.failure = cycle, ""
	if session != nil {
		r.children = session.huaweiPVChildren
	}
	if publication != nil {
		r.failure = huaweiPublicationFailed
	}
}

func (r *huaweiStatusRecord) load() (huawei.ProviderCycle, huaweiPVChildren, string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cycle, r.children, r.failure
}

type huaweiChildStatus struct {
	Unit                uint8             `json:"unit"`
	Family              string            `json:"family"`
	Profile             string            `json:"profile"`
	Evidence            string            `json:"evidence"`
	Reason              string            `json:"reason"`
	Resource            semreg.ResourceID `json:"resource,omitempty"`
	IdentityLinkState   semreg.LinkState  `json:"identity_link_state,omitempty"`
	BindingIncarnations uint64            `json:"binding_incarnations,omitempty"`
	Refusal             string            `json:"refusal,omitempty"`
}

// huaweiInstanceStatus describes the last completed cycle. After a failed
// refresh Failure names the step, Disposition is INCOMPLETE, Qualified is
// false and the children keep the values of the cycle CompletedAt dates.
type huaweiInstanceStatus struct {
	Family             string              `json:"family"`
	Disposition        string              `json:"disposition"`
	Qualified          bool                `json:"qualified"`
	Failure            string              `json:"failure,omitempty"`
	Cycle              uint64              `json:"cycle"`
	CompletedAt        time.Time           `json:"completed_at"`
	Children           []huaweiChildStatus `json:"children"`
	PublishedResources []semreg.ResourceID `json:"published_resources"`
	Loss               []string            `json:"loss"`
}

// huaweiStatusMethod is the method that serves huaweiInstanceStatus.
var huaweiStatusMethod = retainedMethod[huaweiInstanceStatus]{local: "read-instance-status", schema: "modbus.huawei.instance_status/v1", version: "1.0.0"}

func newHuaweiInstanceStatus(family string, cycle huawei.ProviderCycle, children huaweiPVChildren, failure string) huaweiInstanceStatus {
	status := huaweiInstanceStatus{
		Family: family, Disposition: string(cycle.Outcome), Qualified: cycle.Gateway.State == huawei.ProviderGatewayIdentified,
		Failure: failure, Cycle: cycle.Cycle, CompletedAt: cycle.CompletedAt.UTC(),
		Children: []huaweiChildStatus{}, PublishedResources: []semreg.ResourceID{}, Loss: []string{},
	}
	if failure == huaweiReconnectFailed || failure == huaweiRefreshFailed {
		status.Disposition, status.Qualified = string(huawei.ProviderCycleIncomplete), false
	}
	for _, native := range cycle.Children {
		child := huaweiChildStatus{
			Unit: native.UnitID, Family: native.Family, Profile: native.ProfileID,
			Evidence: string(native.Evidence), Reason: string(native.Reason),
		}
		published := children[native.UnitID]
		switch {
		case published.withdrawn:
			child.Resource, child.IdentityLinkState, child.BindingIncarnations = published.inverter, semreg.LinkWithdrawn, published.incarnation
		case len(published.links) != 0:
			child.Resource, child.IdentityLinkState, child.BindingIncarnations = published.inverter, semreg.LinkQualified, published.incarnation+1
		}
		if native.Evidence == huawei.ProviderEvidenceCurrent && child.IdentityLinkState != semreg.LinkQualified {
			child.Refusal = huaweiChildNotPublished
			if published.withdrawn {
				child.Refusal = huaweiChildIdentityWithdrawn
			}
		}
		status.Children = append(status.Children, child)
	}
	slices.SortFunc(status.Children, func(a, b huaweiChildStatus) int { return int(a.Unit) - int(b.Unit) })
	for _, loss := range cycle.Loss {
		status.Loss = append(status.Loss, string(loss.Kind))
	}
	slices.Sort(status.Loss)
	return status
}

// publishedHuaweiResources lists the resources with a qualified identity link
// of this generation, without those of a withdrawn child.
func publishedHuaweiResources(ctx context.Context, out huaweiPublishers, children huaweiPVChildren) ([]semreg.ResourceID, error) {
	published := []semreg.ResourceID{}
	if out.session == nil {
		return published, nil
	}
	cut, err := out.session.SemanticInput().Capture(ctx, semdriver.Filter{Assets: []semreg.AssetID{out.stamp.AssetID}})
	if err != nil {
		return nil, err
	}
	withheld := make(map[semreg.ResourceID]bool)
	for _, child := range children {
		for _, id := range child.withheld {
			withheld[id] = true
		}
	}
	for _, snapshot := range cut.Snapshots {
		current := make(map[semreg.NativeBindingID]bool)
		for _, binding := range snapshot.Bindings {
			current[binding.BindingID] = binding.State == semreg.BindingCurrent &&
				binding.SourceEpochID == out.stamp.SourceEpochID && binding.DriverGeneration == out.stamp.DriverGeneration
		}
		for _, link := range snapshot.IdentityLinks {
			if current[link.BindingID] && link.State == semreg.LinkQualified && link.Resource != nil && !withheld[*link.Resource] {
				published = append(published, *link.Resource)
			}
		}
	}
	slices.Sort(published)
	return slices.Compact(published), nil
}

func (i *huaweiInstance) registerNativeMethods(registry semdriver.NativeRegistry, out huaweiPublishers) error {
	if err := i.calls.open(&i.fenced); err != nil {
		return err
	}
	if err := i.access.registerRead(&i.calls, registry, i.config.tcp.DialTimeout); err != nil {
		return err
	}
	return huaweiStatusMethod.register(registry, func(ctx context.Context) (huaweiInstanceStatus, error) {
		cycle, children, failure := i.status.load()
		status := newHuaweiInstanceStatus(i.config.options.Family, cycle, children, failure)
		published, err := publishedHuaweiResources(ctx, out, children)
		if err != nil {
			return huaweiInstanceStatus{}, err
		}
		status.PublishedResources = published
		return status, nil
	})
}

// sunSpecStatusRecord holds the failed step of each inverter unit in its last
// poll. The poll writes it and native calls read it.
type sunSpecStatusRecord struct {
	mu       sync.Mutex
	failures map[uint8]string
}

// record keeps the outcome of one unit. An empty step is a published unit.
func (r *sunSpecStatusRecord) record(unit uint8, step string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failures == nil {
		r.failures = make(map[uint8]string)
	}
	r.failures[unit] = step
}

type sunSpecUnitStatus struct {
	Unit    uint8  `json:"unit"`
	Failure string `json:"failure,omitempty"`
}

// sunSpecInstanceStatus names every inverter unit in the configured order.
type sunSpecInstanceStatus struct {
	Family string              `json:"family"`
	Units  []sunSpecUnitStatus `json:"units"`
}

// registerInstanceStatus declares the status of an endpoint with several units.
// One unit that fails leaves nothing else published that a status would tell
// apart.
func (i *sunSpecInstance) registerInstanceStatus(registry semdriver.NativeRegistry) error {
	if len(i.config.options.Units) < 2 {
		return nil
	}
	return registerRetainedStatus(registry, "read-instance-status", "modbus.sunspec.instance_status/v1", func(context.Context) (any, error) {
		i.status.mu.Lock()
		defer i.status.mu.Unlock()
		status := sunSpecInstanceStatus{Family: i.config.options.Family}
		for _, unit := range i.config.options.Units {
			status.Units = append(status.Units, sunSpecUnitStatus{Unit: unit, Failure: i.status.failures[unit]})
		}
		return status, nil
	})
}

// registerChargerMethods declares the native methods of a started charger.
func (i *gen3Instance) registerChargerMethods(ctx context.Context, session semdriver.Session, charger *reader.ChargerReader) error {
	if err := registerChargerStatus(session.Native(), charger); err != nil {
		return errors.Join(err, i.Stop(ctx).Err)
	}
	return i.registerPersistentCurrent(ctx, session, charger)
}

func registerChargerStatus(registry semdriver.NativeRegistry, charger *reader.ChargerReader) error {
	if err := registerRetainedStatus(registry, "read-current-limits", "tesla.gen3.current_limits/v1", func(context.Context) (any, error) {
		return charger.CurrentLimits()
	}); err != nil {
		return err
	}
	return registerRetainedStatus(registry, "read-charger-status", "tesla.gen3.charger_status/v1", func(context.Context) (any, error) {
		return charger.Status()
	})
}

// registerRetainedStatus declares a method that takes an empty object and
// answers from retained state. It sends no request.
func registerRetainedStatus(registry semdriver.NativeRegistry, local semdriver.MemberID, schema semdriver.SchemaRef, read func(context.Context) (any, error)) error {
	spec := semdriver.MethodSpec{Local: local, Schema: schema, Scope: "diagnostic"}
	return registry.Method(registry.Root(), spec, func(ctx context.Context, arg []byte) ([]byte, error) {
		var input struct{}
		if decodeMethodInput(arg, &input) != nil {
			return nil, errors.New("the method takes an empty object")
		}
		status, err := read(ctx)
		if err != nil {
			return nil, err
		}
		return json.Marshal(status)
	})
}
