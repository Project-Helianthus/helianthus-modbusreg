package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strconv"
	"strings"

	"github.com/Project-Helianthus/helianthus-modbusreg/driver/certification"
	references "github.com/Project-Helianthus/helianthus-modbusreg/driverdata/certification"
	"github.com/Project-Helianthus/helianthus-modbusreg/fronius"
	"github.com/Project-Helianthus/helianthus-modbusreg/sunspec"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

const (
	sunspecProfile  = "sunspec.storage.monitoring"
	sunspecProtocol = "modbus_tcp"
	sunspecNative   = "native.sunspec.storage.observation"
	sunspecRegistry = "registry.sunspec.storage.mapping"

	// Model 160 reports lifetime DC watt-hours per module and model 714 reports
	// injected and absorbed watt-hours per port. The module role is unknown, and
	// a module label does not establish storage charge or discharge. A port that
	// states no type is not established as a storage port. Those watt-hours stay
	// in the namespace; the pack energy elements are withheld.
	reasonModuleRoleUnstated = "the model 160 module role is not stated, and a module label does not establish storage charge or discharge"
	reasonPortTypeUnstated   = "the model 714 port states no type, so the port is not established as a storage port"
)

// SunSpecStorage configures one storage segment of a chain. Position is the
// native position of the segment's Common model in its chain; Pack is the
// operator slot the segment's pack is named by under the configured battery.
type SunSpecStorage struct {
	Position uint32
	Pack     string
}

// SunSpecObservation is the native evaluation of one terminal chain with the
// receipt of its acquisition. The evaluation is the one the sunspec package
// decides; this producer maps it and sends nothing.
type SunSpecObservation struct {
	Decisions []sunspec.CapabilityDecision
	Receipt   Receipt
}

// SunSpecInterface identifies one published storage control interface in the
// driver session, before the host scopes the binding and service identifiers.
type SunSpecInterface struct {
	Resource semreg.ResourceID
	Binding  semreg.NativeBindingID
	Service  semreg.ServiceInstanceID
}

// SunSpecInterfaces returns the interfaces of the last committed SunSpec observation.
func (p *Publisher) SunSpecInterfaces() []SunSpecInterface {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]SunSpecInterface(nil), p.sunSpecInterfaces...)
}

// Attachment is a battery or storage interface of an observation with the place
// it is read at: the routed unit and, on a SunSpec chain, the native position of
// the segment's Common model.
type Attachment struct {
	Unit     uint8
	Position uint32
	Node     driver.NodeRef
}

// SunSpecAttachments returns the configured battery and the interface of each
// segment in which the observation has an admitted storage model. Model 120
// rates every inverter, so alone it shows no storage. A formed pack also shows
// storage by a model 714 port of type storage, and each of its ports is a pack
// with an interface of its own.
func (p *Publisher) SunSpecAttachments(unit uint8, obs SunSpecObservation) ([]Attachment, error) {
	segments := p.sunSpecSegments(obs.Decisions, nil)
	pl, err := p.sunSpecPlan(obs, segments)
	if err != nil {
		return nil, err
	}
	nodes, err := p.allocate(stamp{}, pl)
	if err != nil {
		return nil, err
	}
	var out []Attachment
	for _, cfg := range segments {
		at := Attachment{Unit: unit, Position: cfg.Position}
		switch {
		case p.formsSunSpecPacks():
			for _, node := range nodes {
				if node.decl.kind == kindPack && (node.decl.slot == cfg.Pack || strings.HasPrefix(node.decl.slot, portSlot(cfg.Pack))) {
					out = append(out, attachmentsOf(nodes, at, node.decl.slot)...)
				}
			}
		case storageObserved(obs.Decisions, cfg.Position):
			out = append(out, attachmentsOf(nodes, at, cfg.Pack)...)
		}
	}
	return out, nil
}

// formsSunSpecPacks reports a producer without a configured segment that forms
// the packs the chain shows.
func (p *Publisher) formsSunSpecPacks() bool {
	return p.cfg.SunSpecUnit != 0 && len(p.cfg.SunSpec) == 0
}

// sunSpecSegments returns the configured segments. A producer that forms them
// has one for each Common position that shows storage or is held, in chain
// order: a held pack stays declared, as a configured one does, so that a value
// the chain no longer states is withdrawn.
func (p *Publisher) sunSpecSegments(decisions []sunspec.CapabilityDecision, held map[uint32]bool) []SunSpecStorage {
	if !p.formsSunSpecPacks() {
		return p.cfg.SunSpec
	}
	var positions []uint32
	for position := range held {
		positions = append(positions, position)
	}
	for _, d := range decisions {
		if common, ok := d.CommonOccurrence(); ok && showsStorage(d) {
			positions = append(positions, common.Ordinal)
		}
	}
	slices.Sort(positions)
	var out []SunSpecStorage
	for _, position := range slices.Compact(positions) {
		out = append(out, SunSpecStorage{Position: position, Pack: fmt.Sprintf("unit-%d.position-%d", p.cfg.SunSpecUnit, position)})
	}
	return out
}

// showsStorage reports a decision that establishes a battery behind its Common
// model: an admitted storage model other than the rating model 120, or a model
// 714 with a port of type storage.
func showsStorage(d sunspec.CapabilityDecision) bool {
	source, read := d.SourceOccurrence()
	if !read || !d.Admitted() {
		return false
	}
	switch d.ProfileID() {
	case sunspec.StorageMonitoringCapabilityID:
		return source.ModelID() != 120
	case sunspec.DERMeasurementCapabilityID:
		return source.ModelID() == 714 && slices.ContainsFunc(d.RepeatedEntries(), func(e sunspec.CapabilityEntry) bool {
			typ, typed := portType(e)
			return typed && typ == portTypeStorage
		})
	}
	return false
}

func storageObserved(decisions []sunspec.CapabilityDecision, position uint32) bool {
	for _, d := range decisions {
		common, placed := d.CommonOccurrence()
		source, read := d.SourceOccurrence()
		if placed && read && common.Ordinal == position && d.Admitted() && d.ProfileID() == sunspec.StorageMonitoringCapabilityID && source.ModelID() != 120 {
			return true
		}
	}
	return false
}

// attachmentsOf places the battery and the interfaces of the named pack, or of
// every pack when none is named. A pack without a configured battery has its
// interfaces only.
func attachmentsOf(nodes []allocated, at Attachment, pack string) []Attachment {
	var out []Attachment
	add := func(node allocated) {
		at.Node = node.ref
		if !slices.Contains(out, at) {
			out = append(out, at)
		}
	}
	for index, node := range nodes {
		if node.decl.kind != kindPack || (pack != "" && node.decl.slot != pack) {
			continue
		}
		if node.decl.parent >= 0 {
			add(nodes[node.decl.parent])
		}
		for _, child := range nodes {
			if child.decl.kind == kindInterface && child.decl.parent == index {
				add(child)
			}
		}
	}
	return out
}

// PublishSunSpecReadback updates the interface observation using a setting's
// own readback. Periodic acquisitions continue with the same candidate and
// revision sequence, regardless of which path published the previous value.
func (p *Publisher) PublishSunSpecReadback(ctx context.Context, resource semreg.ResourceID, element semreg.DefinitionID,
	value semreg.Value, receipt Receipt, evidence semreg.EvidenceRef) (driver.SemanticCut, semreg.CandidateID, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	var binding semreg.NativeBindingID
	for _, iface := range p.sunSpecInterfaces {
		if iface.Resource == resource {
			binding = iface.Binding
			break
		}
	}
	if binding == "" {
		return driver.SemanticCut{}, "", fmt.Errorf("SunSpec storage interface %s is absent", resource)
	}
	node := allocated{ref: driver.NodeRef{ID: resource}}
	pl := plan{profile: sunspecProfile, receipt: receipt}
	var candidate semreg.FactCandidate
	batch, err := p.session.Prepare(func(batch *semreg.PublicationBatch) {
		candidate = p.observedCandidate(stampOf(*batch), pl, binding, node, factDecl{element: element, dim: dimInterface, value: value}, []semreg.EvidenceRef{evidence})
		candidate = p.reviseFact(candidate, true)
		batch.FactUpserts = []semreg.FactCandidate{candidate}
	})
	if err != nil {
		return driver.SemanticCut{}, "", err
	}
	tx, err := p.session.Publisher().Begin(ctx)
	if err != nil {
		return driver.SemanticCut{}, "", err
	}
	if err = tx.Stage(batch); err == nil {
		err = tx.Commit(ctx)
	}
	if err != nil {
		return driver.SemanticCut{}, "", errors.Join(err, tx.Abort(ctx))
	}
	p.published[candidate.CandidateID] = candidate
	cut, err := p.session.SemanticInput().Capture(ctx, driver.Filter{Assets: []semreg.AssetID{batch.AssetID}})
	return cut, candidate.CandidateID, err
}

type sunRow struct {
	Model uint16
	Field string
	Row
}

// sunSpecRows map the native points of the storage models to elements. A point
// whose native unit differs from the row's is not mapped. Model 713 supplies
// the capacity, the state of charge and of health and the available energy;
// model 802 the ratings, states, limits and electrical observations of the
// battery; a row of the cell dimension states the highest or lowest value of one
// cell; model 714 rows apply to a port of type storage only. The rated charge of
// model 802 stays native: storage.capacity.charge is a counter. Values of a whole
// string have no element. The enumerations of models 713 and 802 carry no
// symbol table in the decoder, so their charge state stays native.
var sunSpecRows = []sunRow{
	{120, "storage.rating.energy", Row{Native: "WHRtg", NativeUnit: "Wh", Element: "storage.energy.nominal_capacity", Dimension: dimPack, Unit: unitJoule, Conv: whToJoule}},
	{124, "storage.status.state_of_charge", Row{Native: "ChaState", NativeUnit: "% AhrRtg", Element: "storage.state.soc", Dimension: dimPack, Unit: unitRatio, Conv: percent}},
	{124, "storage.status.internal_battery_voltage", Row{Native: "InBatV", NativeUnit: "V", Element: "storage.pack.voltage", Dimension: dimPack, Unit: unitVolt, Conv: identity}},
	{713, "storage.rating.energy", Row{Native: "WHRtg", NativeUnit: "Wh", Element: "storage.energy.nominal_capacity", Dimension: dimPack, Unit: unitJoule, Conv: whToJoule}},
	{713, "storage.status.available_energy", Row{Native: "WHAvail", NativeUnit: "Wh", Element: "storage.energy.remaining", Dimension: dimPack, Unit: unitJoule, Conv: whToJoule}},
	{713, "storage.status.state_of_charge", Row{Native: "SoC", NativeUnit: "Pct", Element: "storage.state.soc", Dimension: dimPack, Unit: unitRatio, Conv: percent}},
	{713, "storage.status.state_of_health", Row{Native: "SoH", NativeUnit: "Pct", Element: "storage.state.soh", Dimension: dimPack, Unit: unitRatio, Conv: percent}},
	{802, "battery.base.voltage", Row{Native: "V", NativeUnit: "V", Element: "storage.pack.voltage", Dimension: dimPack, Unit: unitVolt, Conv: identity}},
	{802, "battery.base.current", Row{Native: "A", NativeUnit: "A", Element: "storage.pack.current", Dimension: dimPack, Unit: unitAmpere, Conv: identity, Unstated: true}},
	{802, "battery.base.power", Row{Native: "W", NativeUnit: "W", Element: "storage.pack.power", Dimension: dimPack, Unit: unitWatt, Conv: identity, Unstated: true}},
	{802, "battery.base.cycle_count", Row{Native: "NCyc", NativeUnit: "none", Element: "storage.state.cycle_count", Dimension: dimPack, Unit: unitOne, Conv: identity}},
	{802, "storage.status.state_of_charge", Row{Native: "SoC", NativeUnit: "%WHRtg", Element: "storage.state.soc", Dimension: dimPack, Unit: unitRatio, Conv: percent}},
	{802, "storage.status.state_of_health", Row{Native: "SoH", NativeUnit: "%", Element: "storage.state.soh", Dimension: dimPack, Unit: unitRatio, Conv: percent}},
	{802, "storage.rating.energy", Row{Native: "WHRtg", NativeUnit: "Wh", Element: "storage.energy.nominal_capacity", Dimension: dimPack, Unit: unitJoule, Conv: whToJoule}},
	{802, "storage.rating.max_charge_power", Row{Native: "WChaRteMax", NativeUnit: "W", Element: "storage.nameplate.dc_charge_power_maximum", Dimension: dimPack, Unit: unitWatt, Conv: identity}},
	{802, "storage.rating.max_discharge_power", Row{Native: "WDisChaRteMax", NativeUnit: "W", Element: "storage.nameplate.dc_discharge_power_maximum", Dimension: dimPack, Unit: unitWatt, Conv: identity}},
	{802, "battery.base.current.charge_max", Row{Native: "AChaMax", NativeUnit: "A", Element: "storage.limit.charge_current", Dimension: dimPack, Unit: unitAmpere, Conv: identity}},
	{802, "battery.base.current.discharge_max", Row{Native: "ADisChaMax", NativeUnit: "A", Element: "storage.limit.discharge_current", Dimension: dimPack, Unit: unitAmpere, Conv: identity}},
	{802, "battery.base.cell_voltage.max", Row{Native: "CellVMax", NativeUnit: "V", Element: "storage.cell.voltage_maximum", Dimension: dimCell, Unit: unitVolt, Conv: identity}},
	{802, "battery.base.cell_voltage.min", Row{Native: "CellVMin", NativeUnit: "V", Element: "storage.cell.voltage_minimum", Dimension: dimCell, Unit: unitVolt, Conv: identity}},
	{804, "battery.module.cell_voltage.max", Row{Native: "ModCellVMax", NativeUnit: "V", Element: "storage.cell.voltage_maximum", Dimension: dimCell, Unit: unitVolt, Conv: identity}},
	{804, "battery.module.cell_voltage.min", Row{Native: "ModCellVMin", NativeUnit: "V", Element: "storage.cell.voltage_minimum", Dimension: dimCell, Unit: unitVolt, Conv: identity}},
	{804, "battery.module.cell_temperature.max", Row{Native: "ModCellTmpMax", NativeUnit: "C", Element: "storage.temperature.cell", Dimension: dimCell, Unit: unitKelvin, Conv: toKelvin}},
	{804, "battery.module.cell_temperature.min", Row{Native: "ModCellTmpMin", NativeUnit: "C", Element: "storage.temperature.cell", Dimension: dimCell, Unit: unitKelvin, Conv: toKelvin}},
	{805, "battery.module.cell_voltage.max", Row{Native: "CellVMax", NativeUnit: "V", Element: "storage.cell.voltage_maximum", Dimension: dimCell, Unit: unitVolt, Conv: identity}},
	{805, "battery.module.cell_voltage.min", Row{Native: "CellVMin", NativeUnit: "V", Element: "storage.cell.voltage_minimum", Dimension: dimCell, Unit: unitVolt, Conv: identity}},
	{805, "battery.module.cell_temperature.max", Row{Native: "CellTmpMax", NativeUnit: "C", Element: "storage.temperature.cell", Dimension: dimCell, Unit: unitKelvin, Conv: toKelvin}},
	{805, "battery.module.cell_temperature.min", Row{Native: "CellTmpMin", NativeUnit: "C", Element: "storage.temperature.cell", Dimension: dimCell, Unit: unitKelvin, Conv: toKelvin}},
	{714, "der.dc.port.current", Row{Native: "DCA", NativeUnit: "A", Element: "storage.pack.current", Dimension: dimPack, Unit: unitAmpere, Conv: identity, Unstated: true}},
	{714, "der.dc.port.voltage", Row{Native: "DCV", NativeUnit: "V", Element: "storage.pack.voltage", Dimension: dimPack, Unit: unitVolt, Conv: identity}},
	{714, "der.dc.port.power", Row{Native: "DCW", NativeUnit: "W", Element: "storage.pack.power", Dimension: dimPack, Unit: unitWatt, Conv: identity, Unstated: true}},
	{714, "der.dc.port.temperature", Row{Native: "Tmp", NativeUnit: "C", Element: "storage.temperature.pack", Dimension: dimPack, Unit: unitKelvin, Conv: toKelvin}},
	{714, "der.dc.port.energy.injected", Row{Native: "DCWhInj", NativeUnit: "Wh", Element: "storage.energy.discharged", Dimension: dimPack, Unit: unitJoule, Conv: whToJoule, Loss: lossCounter}},
	{714, "der.dc.port.energy.absorbed", Row{Native: "DCWhAbs", NativeUnit: "Wh", Element: "storage.energy.charged", Dimension: dimPack, Unit: unitJoule, Conv: whToJoule, Loss: lossCounter}},
}

// sunSpecPrecedence orders the models that state one element about one resource.
// A candidate is identified by binding, resource and element, so two such models
// would produce the same candidate twice. No document says which model wins:
// the first of this order that states a value supplies it, and the others keep
// theirs as native members.
var sunSpecPrecedence = []uint16{713, 802, 805, 804, 124, 120}

// The port types of model 714 run from PV (0) to DC-DC (6).
const (
	portTypeStorage = 1
	portTypeLast    = 6
)

// chargeStates is the symbol table of the Model 124 charge state: the native
// names reduce to the coarser symbols of the element, and the reduction is a
// declared loss. TESTING has no counterpart and stays native.
var chargeStates = map[string]string{
	"CHARGING": "active", "DISCHARGING": "active", "HOLDING": "idle", "FULL": "idle", "OFF": "standby", "EMPTY": "standby",
}

// PublishSunSpec publishes the storage segments of one chain evaluation.
func (p *Publisher) PublishSunSpec(ctx context.Context, obs SunSpecObservation) error {
	return p.publish(ctx, func(st stamp) (plan, error) {
		segments := p.sunSpecSegments(obs.Decisions, p.formedPacks)
		if p.formsSunSpecPacks() {
			for _, segment := range segments {
				p.formedPacks[segment.Position] = true
			}
		}
		return p.sunSpecPlan(obs, segments)
	})
}

type segment struct {
	slot     string
	pack     int
	controls int
	ratio    map[string]*big.Rat
	unit     map[string]string
}

func (p *Publisher) sunSpecPlan(obs SunSpecObservation, configured []SunSpecStorage) (plan, error) {
	pl := plan{profile: sunspecProfile, protocol: sunspecProtocol, nativeKind: sunspecNative, registryKind: sunspecRegistry,
		profileID: sunspecProfile, receipt: obs.Receipt, identity: -1, accuracy: map[int]references.Query{}, restated: true}
	segments := map[uint32]*segment{}
	for _, cfg := range configured {
		pack, err := p.positioned(&pl, cfg.Pack)
		if err != nil {
			return plan{}, err
		}
		if pl.identity < 0 {
			pl.identity = pack
		}
		pl.service(pack, svcPack)
		segments[cfg.Position] = &segment{slot: cfg.Pack, pack: pack, ratio: map[string]*big.Rat{}, unit: map[string]string{}}
	}
	if pl.identity < 0 {
		// A chain that shows no storage forms no pack and publishes nothing.
		if p.formsSunSpecPacks() {
			return pl, nil
		}
		return plan{}, fmt.Errorf("storage: no SunSpec storage segment is configured")
	}
	batteryReadings := make(map[uint32][]fronius.SunSpecBatteryReading)
	for _, reading := range fronius.SunSpecBatteryReadings(obs.Decisions) {
		batteryReadings[reading.Occurrence] = append(batteryReadings[reading.Occurrence], reading)
	}
	// The reference points of the charge and discharge limits come from the segment's own models.
	for _, d := range obs.Decisions {
		seg, ok := p.segmentOf(d, segments)
		if !ok || !d.Admitted() || d.ProfileID() != sunspec.StorageMonitoringCapabilityID {
			continue
		}
		if common, has := d.CommonOccurrence(); has {
			pl.accuracy[seg.pack] = certification.SunSpecDevice(common, sunspecProfile, d.ProfileID())
		}
		occ, has := d.SourceOccurrence()
		if has && occ.ModelID() == 124 {
			seg.controls++
		}
		for _, f := range d.Facts() {
			if n, numeric := f.Value().Number(); numeric {
				if r, err := ratOf(n); err == nil {
					seg.ratio[f.FieldID()], seg.unit[f.FieldID()] = r, f.Unit()
				}
			}
		}
	}
	var ranks []int
	for _, d := range obs.Decisions {
		seg, ok := p.segmentOf(d, segments)
		if !ok || !d.Admitted() {
			continue
		}
		occ, has := d.SourceOccurrence()
		if !has || !sunSpecAdmitted(d.ProfileID(), occ.ModelID()) {
			continue
		}
		if err := p.sunSpecDecision(&pl, seg, d, occ); err != nil {
			return plan{}, err
		}
		rank := slices.Index(sunSpecPrecedence, occ.ModelID())
		for len(ranks) < len(pl.facts) {
			ranks = append(ranks, rank)
		}
		if d.ProfileID() == sunspec.MPPTMonitoringCapabilityID {
			for _, reading := range batteryReadings[occ.Ordinal] {
				if err := pl.sunSpecBatteryReading(seg.pack, reading); err != nil {
					return plan{}, err
				}
			}
		}
	}
	for _, seg := range segments {
		p.sunSpecLimits(&pl, seg)
	}
	if p.formsSunSpecPacks() {
		// An inverter couples to a battery or to a storage interface. A formed
		// pack has no battery, so each one has its DC interface.
		for index, count := 0, len(pl.nodes); index < count; index++ {
			if pl.nodes[index].kind == kindPack {
				pl.dcInterface(index)
			}
		}
	}
	pl.facts = oneFactEach(pl.facts, ranks)
	return pl, nil
}

// oneFactEach keeps one fact for each resource and element: the one of the
// lowest rank, and of equal ranks the first. Facts past the ranks state an
// element no model shares.
func oneFactEach(facts []factDecl, ranks []int) []factDecl {
	type stated struct {
		node    int
		element semreg.DefinitionID
	}
	chosen := map[stated]int{}
	for i, f := range facts {
		key := stated{f.node, f.element}
		if have, ok := chosen[key]; !ok || i < len(ranks) && ranks[i] < ranks[have] {
			chosen[key] = i
		}
	}
	out := make([]factDecl, 0, len(chosen))
	for i, f := range facts {
		if chosen[stated{f.node, f.element}] == i {
			out = append(out, f)
		}
	}
	return out
}

// Battery-port observations are native members independent of pack facts.
// The retained member is only replaced by a newly qualified value, with its
// own receipt and evidence. The wire member describes the current cycle.
func (pl *plan) sunSpecBatteryReading(pack int, reading fronius.SunSpecBatteryReading) error {
	local := fmt.Sprintf("model_160.occurrence_%d.group_%d.%s", reading.Occurrence, reading.Group, reading.Field)
	metadata, err := json.Marshal(struct {
		fronius.SunSpecBatteryReading
		Receipt Receipt `json:"receipt"`
	}{reading, pl.receipt})
	if err != nil {
		return err
	}
	native := Native{Source: reading.Field, Unit: reading.Unit, Open: reading.Reason, Text: string(metadata)}
	// Preserve the decoded native number when present, including an inactive DCV
	// zero. DCWH raw zero retains its standard not_accumulated state.
	if reading.Native != nil {
		native.Value = semreg.Decimal{Coefficient: strconv.FormatInt(reading.Native.Coefficient, 10), Exponent10: int32(reading.Native.Exponent)}
	}
	if reading.Value != nil {
		native.Value = semreg.Decimal{Coefficient: strconv.FormatInt(reading.Value.Coefficient, 10), Exponent10: int32(reading.Value.Exponent)}
		pl.members = append(pl.members, memberDecl{pack, local + ".last_known_good", native})
	}
	pl.members = append(pl.members, memberDecl{pack, local, native})
	return nil
}

// sunSpecAdmitted is the storage segment's own monitoring profile, plus the
// model 160 module monitor and the model 714 port monitor. Model 701 shares
// the port monitor's profile and is not a storage port.
func sunSpecAdmitted(profile string, model uint16) bool {
	switch profile {
	case sunspec.StorageMonitoringCapabilityID:
		return true
	case sunspec.MPPTMonitoringCapabilityID:
		return model == 160
	case sunspec.DERMeasurementCapabilityID:
		return model == 714
	default:
		return false
	}
}

func (p *Publisher) segmentOf(d sunspec.CapabilityDecision, segments map[uint32]*segment) (*segment, bool) {
	common, ok := d.CommonOccurrence()
	if !ok {
		return nil, false
	}
	seg, ok := segments[common.Ordinal]
	return seg, ok
}

// dcInterface declares the DC interface of a pack.
func (pl *plan) dcInterface(pack int) int {
	iface := pl.node(nodeDecl{kind: kindInterface, slot: "dc", parent: pack})
	pl.link(relPackInterface, pack, iface)
	pl.service(iface, svcInterface)
	return iface
}

// portSlot is the slot prefix of the storage ports of a segment's pack.
func portSlot(pack string) string { return pack + "-port-" }

// positioned declares a pack under the configured battery at its native
// position, with the battery and system the configuration names.
func (p *Publisher) positioned(pl *plan, slot string) (int, error) {
	if slot == "" {
		return 0, fmt.Errorf("storage: a configured pack slot is required")
	}
	parent := -1
	if p.cfg.Battery != "" {
		parent = pl.node(nodeDecl{kind: kindBattery, slot: p.cfg.Battery, parent: -1, operator: true})
	}
	pack := pl.node(nodeDecl{kind: kindPack, slot: slot, parent: parent})
	if parent >= 0 {
		pl.link(relBatteryPack, parent, pack)
		if p.cfg.System != "" {
			system := pl.node(nodeDecl{kind: kindSystem, slot: p.cfg.System, parent: -1, operator: true})
			pl.link(relSystemBattery, system, parent)
		}
	}
	return pack, nil
}

func (p *Publisher) sunSpecDecision(pl *plan, seg *segment, d sunspec.CapabilityDecision, occ sunspec.Occurrence) error {
	model := occ.ModelID()
	prefix := fmt.Sprintf("model_%d.occurrence_%d.", model, occ.Ordinal)
	for _, f := range d.Facts() {
		if err := p.sunSpecFact(pl, seg, model, prefix, f); err != nil {
			return err
		}
	}
	if err := pl.sunSpecCells(seg.pack, model, d.Facts(), d.RepeatedEntries()); err != nil {
		return err
	}
	lifetime := false
	for _, e := range d.RepeatedEntries() {
		group := fmt.Sprintf("%sgroup_%d.", prefix, e.Index)
		typ, typed := portType(e)
		for _, f := range e.Facts {
			if err := p.sunSpecMember(pl, seg.pack, group, f); err != nil {
				return err
			}
			if wattHoursUnassigned(model, f) && (model != 714 || !typed) {
				lifetime = true
			}
		}
		pl.members = append(pl.members, memberDecl{seg.pack, group + "raw_span", Native{Source: "raw_span", Text: rawSpan(occ)}})
		if model == 714 && typed && typ == portTypeStorage {
			if err := p.sunSpecStoragePort(pl, seg, e); err != nil {
				return err
			}
		}
	}
	if lifetime {
		reason := reasonModuleRoleUnstated
		if model == 714 {
			reason = reasonPortTypeUnstated
		}
		p.withholdEnergy(pl, seg.pack, reason)
	}
	return nil
}

// portType is the DC port type a model 714 port states.
func portType(e sunspec.CapabilityEntry) (uint64, bool) {
	for _, f := range e.Facts {
		if f.FieldID() == "der.dc.port.type" {
			n, _, ok := f.SourceValue().Enum()
			return uint64(n), ok && uint64(n) <= portTypeLast
		}
	}
	return 0, false
}

// sunSpecStoragePort publishes a port of type storage on a pack of its own
// under the configured battery, named by the port number.
func (p *Publisher) sunSpecStoragePort(pl *plan, seg *segment, e sunspec.CapabilityEntry) error {
	pack, err := p.positioned(pl, portSlot(seg.slot)+strconv.Itoa(int(e.Index)))
	if err != nil {
		return err
	}
	pl.service(pack, svcPack)
	if query, ok := pl.accuracy[seg.pack]; ok {
		pl.accuracy[pack] = query
	}
	for _, f := range e.Facts {
		for _, row := range sunSpecRows {
			if row.Model != 714 || row.Field != f.FieldID() || row.NativeUnit != f.Unit() {
				continue
			}
			if r, ok, err := numberOf(f); err != nil {
				return err
			} else if ok {
				if err := pl.fact(pack, row.Row, r, fmt.Sprintf("port_index=%d", e.Index)); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// numberOf is the exact number a capability fact states.
func numberOf(f sunspec.CapabilityFact) (*big.Rat, bool, error) {
	n, ok := f.Value().Number()
	if !ok {
		return nil, false, nil
	}
	r, err := ratOf(n)
	return r, err == nil, err
}

// sunSpecCells publishes the highest and lowest values the battery models state
// for cells. Model 802 names the string and module of its two voltages, which
// stay evidence; models 804 and 805 name the cell of each module value.
func (pl *plan) sunSpecCells(pack int, model uint16, facts []sunspec.CapabilityFact, entries []sunspec.CapabilityEntry) error {
	switch model {
	case 802:
		for _, row := range sunSpecRows {
			if row.Model != model || row.Dimension != dimCell {
				continue
			}
			var where []string
			for _, at := range []string{"string", "module"} {
				if index, ok := indexOf(facts, row.Field+"_"+at); ok {
					where = append(where, at+"_index="+index)
				}
			}
			slot := "cell-" + strings.ReplaceAll(strings.TrimPrefix(string(row.Element), "storage.cell."), "_", "-")
			if err := pl.sunSpecCell(pack, row.Row, facts, row.Field, slot, strings.Join(where, " ")); err != nil {
				return err
			}
		}
	case 804:
		str, ok := indexOf(facts, "battery.string.index")
		if !ok {
			return nil
		}
		for _, e := range entries {
			if err := pl.sunSpecModuleCells(pack, model, str, strconv.Itoa(int(e.Index)), e.Facts); err != nil {
				return err
			}
		}
	case 805:
		str, hasString := indexOf(facts, "battery.module.string_index")
		module, hasModule := indexOf(facts, "battery.module.index")
		if hasString && hasModule {
			return pl.sunSpecModuleCells(pack, model, str, module, facts)
		}
	}
	return nil
}

// sunSpecModuleCells publishes each value of a module on the cell the model
// names for it. A value without a cell number, or with number 0, stays native.
func (pl *plan) sunSpecModuleCells(pack int, model uint16, str, module string, facts []sunspec.CapabilityFact) error {
	for _, row := range sunSpecRows {
		if row.Model != model || row.Dimension != dimCell {
			continue
		}
		cell, ok := indexOf(facts, row.Field+"_cell")
		if !ok || cell == "0" {
			continue
		}
		slot := "string-" + str + ".module-" + module + ".cell-" + cell
		where := "string_index=" + str + " module_index=" + module + " cell_index=" + cell
		if err := pl.sunSpecCell(pack, row.Row, facts, row.Field, slot, where); err != nil {
			return err
		}
	}
	return nil
}

// sunSpecCell declares the cell resource of one stated value and its fact.
func (pl *plan) sunSpecCell(pack int, row Row, facts []sunspec.CapabilityFact, field, slot, where string) error {
	for _, f := range facts {
		if f.FieldID() != field || f.Unit() != row.NativeUnit {
			continue
		}
		r, ok, err := numberOf(f)
		if err != nil || !ok {
			return err
		}
		return pl.fact(pl.node(nodeDecl{kind: kindCell, slot: slot, parent: pack}), row, r, where)
	}
	return nil
}

// indexOf is the number of a string, module or cell, as the model states it.
func indexOf(facts []sunspec.CapabilityFact, field string) (string, bool) {
	for _, f := range facts {
		if f.FieldID() == field {
			return f.Value().Number()
		}
	}
	return "", false
}

// wattHoursUnassigned is a lifetime or per-port watt-hour the model states
// without saying whether it is storage charge or storage discharge.
func wattHoursUnassigned(model uint16, f sunspec.CapabilityFact) bool {
	if f.Unit() != "Wh" {
		return false
	}
	if _, ok := f.Value().Number(); !ok {
		return false
	}
	switch model {
	case 160:
		return f.FieldID() == "mppt.module.dc_energy"
	case 714:
		return f.FieldID() == "der.dc.port.energy.injected" || f.FieldID() == "der.dc.port.energy.absorbed"
	default:
		return false
	}
}

// withholdEnergy records both pack energy elements as unknown. A later fact
// for the same element replaces the unknown; a second observation of the same
// gap does not add another record.
func (p *Publisher) withholdEnergy(pl *plan, node int, reason string) {
	for _, element := range []semreg.DefinitionID{"storage.energy.charged", "storage.energy.discharged"} {
		seen := false
		for _, u := range pl.unknown {
			if u.node == node && u.element == element && u.dim == dimPack {
				seen = true
				break
			}
		}
		if !seen {
			pl.unknown = append(pl.unknown, unknownDecl{node, element, dimPack, reason})
		}
	}
}

func rawSpan(o sunspec.Occurrence) string {
	var b strings.Builder
	for i, s := range o.SourceSpans() {
		if i > 0 {
			b.WriteByte(';')
		}
		fmt.Fprintf(&b, "view=%d,pdu_offset=%d,words=%d", s.LogicalViewID, s.PDUOffset, s.WordCount)
	}
	return b.String()
}

func (p *Publisher) sunSpecMember(pl *plan, node int, prefix string, f sunspec.CapabilityFact) error {
	n := Native{Source: f.FieldID(), Unit: f.Unit()}
	if num, ok := f.Value().Number(); ok {
		r, err := ratOf(num)
		if err != nil {
			return err
		}
		n.Value = decimalOf(r, 6)
	} else if _, sym, ok := f.Value().Enum(); ok {
		n.Text = sym
	} else if text, ok := f.Value().Text(); ok {
		n.Text = text
	} else {
		n.Text = fmt.Sprintf("raw_words=%v", f.SourceValue().RawWords())
	}
	pl.members = append(pl.members, memberDecl{node, prefix + f.FieldID(), n})
	return nil
}

func (p *Publisher) sunSpecFact(pl *plan, seg *segment, model uint16, prefix string, f sunspec.CapabilityFact) error {
	if err := p.sunSpecMember(pl, seg.pack, prefix, f); err != nil {
		return err
	}
	if model == 124 && f.FieldID() == "storage.status.charge_state" {
		if _, symbolName, ok := f.Value().Enum(); ok {
			if token, mapped := chargeStates[symbolName]; mapped {
				pl.facts = append(pl.facts, factDecl{seg.pack, elementOperating, dimPack, symbol(elementOperating, token),
					Native{Source: "ChaSt", Unit: "none", Text: symbolName}, lossSymbolCoarse})
			}
		}
		return nil
	}
	for _, row := range sunSpecRows {
		if row.Model != model || row.Field != f.FieldID() || row.NativeUnit != f.Unit() || row.Dimension != dimPack {
			continue
		}
		r, ok, err := numberOf(f)
		if err != nil || !ok {
			return err
		}
		return pl.fact(seg.pack, row.Row, r, "")
	}
	return nil
}

// sunSpecLimits publishes the charge and discharge limits of the segment's DC
// interface: the scaled percent of the rate times its own reference. The
// charge limit is InWRte of WChaMax; the discharge limit is OutWRte of the
// maximum discharge rate where the device reports one, else of WChaMax. A
// negative rate or a missing reference states no limit.
func (p *Publisher) sunSpecLimits(pl *plan, seg *segment) {
	if seg.controls == 0 {
		return
	}
	iface := pl.dcInterface(seg.pack)
	maxCharge := seg.ratio["storage.control.max_charge_power"]
	if maxCharge == nil || seg.unit["storage.control.max_charge_power"] != "W" {
		return
	}
	maxDischarge, source := seg.ratio["storage.rating.max_discharge_power"], "MaxDisChaRte"
	if maxDischarge == nil || seg.unit["storage.rating.max_discharge_power"] != "W" {
		maxDischarge, source = maxCharge, "WChaMax"
	}
	for _, l := range []struct {
		rate, element, reference string
		max                      *big.Rat
	}{
		{"storage.control.charge_rate", "storage.limit.charge_power", "WChaMax", maxCharge},
		{"storage.control.discharge_rate", "storage.limit.discharge_power", source, maxDischarge},
	} {
		rate := seg.ratio[l.rate]
		if rate == nil || rate.Sign() < 0 {
			continue
		}
		value := new(big.Rat).Mul(rate, l.max)
		value.Quo(value, big.NewRat(100, 1))
		pl.facts = append(pl.facts, factDecl{iface, semreg.DefinitionID(l.element), dimInterface, quantity(decimalOf(value, 6), unitWatt),
			Native{Source: l.rate + " of " + l.reference, Unit: "percent of W", Value: decimalOf(rate, 6), Text: strconv.Quote(l.reference)}, ""})
	}
}
