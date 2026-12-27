package driver

import (
	"encoding/json"
	"errors"
	"fmt"

	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// The driver describes the Portal page of an instance in the gateway's contribution format,
// helianthus.gateway.portal-contribution/v1. The host decodes and admits the document; this repository
// does not import it. An inverter, a battery and a charger show one value of a published service. A Huawei
// endpoint shows members of its read-instance-status reply, named by their JSON path.

const (
	portalContributionContract = "helianthus.gateway.portal-contribution/v1"
	portalSemanticKernel       = "helianthus.semantic.kernel/v1"
	portalContributionVersion  = "1.0.0"
	portalHuaweiContributionID = "portal.huawei.instance"
	portalHuaweiGroup          = "instance"
)

type portalContribution struct {
	Contract        string             `json:"contract"`
	ManifestID      string             `json:"manifest_id"`
	ManifestVersion string             `json:"manifest_version"`
	Contributor     portalContributor  `json:"contributor"`
	Requires        portalRequirements `json:"requires"`
	Groups          []portalGroup      `json:"groups"`
	Fields          []portalField      `json:"fields"`
	Views           []portalView       `json:"views"`
	Actions         []struct{}         `json:"actions"`
	Diagnostics     []portalDiagnostic `json:"diagnostics"`
}

type portalContributor struct {
	DriverID       string               `json:"driver_id"`
	NativeContract portalNativeContract `json:"native_contract"`
}

type portalNativeContract struct {
	Owner    string `json:"owner"`
	Contract string `json:"contract"`
	Version  string `json:"version"`
}

type portalRequirements struct {
	SemanticKernel string           `json:"semantic_kernel"`
	Packs          []semreg.PackRef `json:"packs"`
}

type portalLabel struct {
	Key     string `json:"key"`
	Default string `json:"default"`
}

type portalGroup struct {
	ID              string      `json:"id"`
	Label           portalLabel `json:"label"`
	ResourceContext string      `json:"resource_context"`
	Order           int32       `json:"order"`
}

type portalField struct {
	ID            string               `json:"id"`
	Group         string               `json:"group"`
	Label         portalLabel          `json:"label"`
	Ref           semreg.DefinitionRef `json:"ref"`
	ServiceRef    semreg.DefinitionRef `json:"service_ref"`
	CapabilityRef semreg.DefinitionRef `json:"capability_ref"`
	UnitRef       semreg.DefinitionRef `json:"unit_ref"`
	Order         int32                `json:"order"`
}

type portalView struct {
	ID            string      `json:"id"`
	Group         string      `json:"group"`
	Label         portalLabel `json:"label"`
	Renderer      string      `json:"renderer"`
	Slot          string      `json:"slot"`
	FieldIDs      []string    `json:"field_ids"`
	DiagnosticIDs []string    `json:"diagnostic_ids"`
	Order         int32       `json:"order"`
}

type portalDiagnostic struct {
	ID       string      `json:"id"`
	Group    string      `json:"group"`
	Label    portalLabel `json:"label"`
	MemberID string      `json:"member_id"`
	Kind     string      `json:"kind"`
	Order    int32       `json:"order"`
}

// portalPanel is the summary of one value of a published service. The value, service, capability and unit
// are definitions of the pack.
type portalPanel struct {
	manifest, group, field, service, capability, unit string
	pack                                              semreg.PackRef
}

// The pack versions are those the publications of this module state.
var (
	portalPVPack      = semreg.PackRef{ID: "helianthus.pack.pv", Version: "1.0.0"}
	portalStoragePack = semreg.PackRef{ID: "helianthus.pack.storage", Version: "1.1.0"}
	portalEVSEPack    = semreg.PackRef{ID: "helianthus.pack.evse", Version: "1.0.0"}

	portalInverterPanel = portalPanel{"portal.pv", "inverter", "pv.ac.frequency", "pv.service.inverter", "pv.capability.read.inverter", "unit.hertz", portalPVPack}
	portalBatteryPanel  = portalPanel{"portal.storage", "pack", "storage.state.soc", "storage.service.pack", "storage.capability.read.pack", "unit.ratio", portalStoragePack}
	portalChargerPanel  = portalPanel{"portal.evse", "evse", "evse.limit.configured_current", "evse.service.evse", "evse.capability.read.evse", "unit.ampere", portalEVSEPack}
)

// portalHuaweiDiagnostics lists the members of the read-instance-status reply that the page shows, with
// their labels. The declaration of the reply decides which members exist.
var portalHuaweiDiagnostics = []struct{ id, member, label string }{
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
}

// PortalContribution returns the Portal description of one planned instance as JSON. The instance key is the
// contributing driver's identity and the planned family selects the page. The call reads no instance state
// and sends nothing. An instance that was not planned, and a family without a page, return an error.
func (f *Factory) PortalContribution(key semdriver.InstanceKey) ([]byte, error) {
	f.mu.Lock()
	record, planned := f.planned[key]
	f.mu.Unlock()
	if !planned {
		return nil, errors.New("no Modbus instance is planned under this key")
	}
	switch {
	case record.sunSpecRTU != nil, record.protocolII != nil, record.tcp != nil && record.tcp.options.Family == familySunSpec:
		return portalInverterPanel.contribution(key)
	case record.growatt != nil:
		return portalBatteryPanel.contribution(key)
	case record.gen3 != nil:
		return portalChargerPanel.contribution(key)
	case record.tcp != nil: // The other planned TCP families are the Huawei endpoints.
		return portalHuaweiContribution(key, huaweiStatusMethod.reply())
	}
	return nil, errors.New("this Modbus instance has no Portal description")
}

// newPortalContribution is the part every page has: one group, whose identifier is its resource context.
func newPortalContribution(key semdriver.InstanceKey, manifest, contract, group, label string, pack semreg.PackRef) portalContribution {
	return portalContribution{
		Contract: portalContributionContract, ManifestID: manifest, ManifestVersion: portalContributionVersion,
		Contributor: portalContributor{
			DriverID:       string(key),
			NativeContract: portalNativeContract{Owner: string(modbusKind), Contract: contract, Version: "1.0.0"},
		},
		Requires: portalRequirements{SemanticKernel: portalSemanticKernel, Packs: []semreg.PackRef{pack}},
		Groups:   []portalGroup{{ID: group, Label: portalLabel{Key: manifest + ".group", Default: label}, ResourceContext: group}},
		Fields:   []portalField{}, Actions: []struct{}{}, Diagnostics: []portalDiagnostic{},
	}
}

func (p portalPanel) contribution(key semdriver.InstanceKey) ([]byte, error) {
	ref := func(id string) semreg.DefinitionRef {
		return semreg.DefinitionRef{Pack: p.pack, ID: semreg.DefinitionID(id), Version: p.pack.Version}
	}
	description := newPortalContribution(key, p.manifest, "modbusreg.native", p.group, p.group, p.pack)
	description.Fields = []portalField{{
		ID: p.field, Group: p.group, Label: portalLabel{Key: p.manifest + ".field", Default: p.field},
		Ref: ref(p.field), ServiceRef: ref(p.service), CapabilityRef: ref(p.capability), UnitRef: ref(p.unit),
	}}
	description.Views = []portalView{{
		ID: p.manifest + ".summary", Group: p.group, Label: portalLabel{Key: p.manifest + ".summary", Default: "Summary"},
		Renderer: "summary", Slot: "lens", FieldIDs: []string{p.field}, DiagnosticIDs: []string{},
	}}
	return json.Marshal(description)
}

// portalHuaweiContribution carries diagnostics only. The native contract is the declared reply of
// read-instance-status, whose members the diagnostics name. A member that is not declared returns an error.
func portalHuaweiContribution(key semdriver.InstanceKey, reply NativeReply) ([]byte, error) {
	description := newPortalContribution(key, portalHuaweiContributionID, string(reply.Schema),
		portalHuaweiGroup, "Instance", portalPVPack)
	description.Contributor.NativeContract.Version = reply.Version
	view := portalView{
		ID: portalHuaweiContributionID + ".routing", Group: portalHuaweiGroup,
		Label:    portalLabel{Key: portalHuaweiContributionID + ".routing", Default: "Routing"},
		Renderer: "evidence_table", Slot: "native_diagnostics", FieldIDs: []string{}, DiagnosticIDs: []string{},
	}
	for order, item := range portalHuaweiDiagnostics {
		if _, declared := reply.Member(item.member); !declared {
			return nil, fmt.Errorf("the reply %s declares no member %s", reply.Schema, item.member)
		}
		description.Diagnostics = append(description.Diagnostics, portalDiagnostic{
			ID: item.id, Group: portalHuaweiGroup, Label: portalLabel{Key: portalHuaweiContributionID + "." + item.id, Default: item.label},
			MemberID: item.member, Kind: "field", Order: int32(order),
		})
		view.DiagnosticIDs = append(view.DiagnosticIDs, item.id)
	}
	description.Views = []portalView{view}
	return json.Marshal(description)
}
