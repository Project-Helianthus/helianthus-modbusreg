package pv

import (
	"fmt"
	"math/big"
	"strconv"
	"strings"

	"github.com/Project-Helianthus/helianthus-modbusreg/fronius"
	"github.com/Project-Helianthus/helianthus-modbusreg/sunspec"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
)

// inverterModel publishes the facts of an inverter model (101 to 103, 111 to 113).
func (dev *device) inverterModel(d sunspec.CapabilityDecision, state map[string]sunspec.CapabilityFact) error {
	facts := d.Facts()
	byID := map[string]sunspec.CapabilityFact{}
	for _, f := range facts {
		byID[f.FieldID()] = f
	}
	for _, f := range facts {
		if rw, ok := sunSpecRows[f.FieldID()]; ok {
			if err := dev.feed(d, f, rw); err != nil {
				return err
			}
			continue
		}
		switch f.FieldID() {
		case "inverter.operating_state", "inverter.events.1":
		default:
			dev.r.withheld(dev.path(d, f.FieldID()), reasonNoElement)
		}
	}
	if err := dev.status(d, byID["inverter.operating_state"], byID["inverter.events.1"], state); err != nil {
		return err
	}
	return dev.limits(d, state)
}

// status publishes the operating state, the derating, the fault and the state
// sets of the inverter from the state enum, the first event word and the model 122 active
// controls. A value no source states is not published, never zero.
func (dev *device) status(d sunspec.CapabilityDecision, st, evt sunspec.CapabilityFact, state map[string]sunspec.CapabilityFact) error {
	r := dev.r
	stKnown, stFault, stThrottled := false, false, false
	name := ""
	if _, stateSymbol, ok := st.Value().Enum(); ok {
		name = stripVendorPrefix(stateSymbol)
		path := dev.path(d, "inverter.operating_state")
		native := Native{Source: st.FieldID(), Unit: st.Unit()}
		if n, _, ok := st.Value().Enum(); ok {
			native.Value = semreg.Decimal{Coefficient: strconv.FormatUint(n, 10)}
		}
		switch row, listed := sunSpecStates[name]; {
		case name == "FAULT":
			stKnown, stFault = true, true
			r.withheld(path, "fault_state_published_on_pv.status.fault")
		case listed:
			stKnown, stThrottled = true, name == "THROTTLED"
			if err := r.emit(dev.inverter, operatingEl, string(dev.inverter.ID), symbol(operatingEl, row.token), source{path: path, native: native}); err != nil {
				return err
			}
			if row.loss != "" {
				r.withheld(path, "symbol_reduced:"+row.loss)
			}
		default:
			r.withheld(path, reasonStateNotTable)
		}
	}
	ctlKnown, ctlActive := false, false
	if f, ok := state["der.status.active_controls"]; ok {
		if bits, _, ok := f.Value().Bitfield(); ok {
			ctlKnown, ctlActive = true, bits != 0
		}
	}
	if stKnown || ctlKnown {
		token := "clear"
		if stThrottled || ctlActive {
			token = "active"
		}
		if err := r.emit(dev.inverter, deratingEl, string(dev.inverter.ID), symbol(deratingEl, token), source{path: dev.path(d, "inverter.derating"), native: Native{Source: "inverter.operating_state"}}); err != nil {
			return err
		}
	}
	bits, _, evtKnown := evt.Value().Bitfield()
	evtFault := evtKnown && bits&sunSpecFaultEvents != 0
	if err := dev.stateSets(d, name, stKnown, bits, evtKnown); err != nil {
		return err
	}
	if stKnown || evtKnown {
		token := "clear"
		if stFault || evtFault {
			token = "present"
		}
		return r.emit(dev.inverter, faultEl, string(dev.inverter.ID), symbol(faultEl, token), source{path: dev.path(d, "inverter.fault"), native: Native{Source: "inverter.events.1"}})
	}
	return nil
}

// stateSets publishes the functional states of the operating state and event
// word 1, and the failure states of event word 1. The operating state FAULT
// names no cause and adds no failure state.
func (dev *device) stateSets(d sunspec.CapabilityDecision, name string, stKnown bool, events uint64, evtKnown bool) error {
	word := Native{Source: "inverter.events.1"}
	if evtKnown {
		word.Value = semreg.Decimal{Coefficient: strconv.FormatUint(events, 10)}
	}
	manual := events&manualShutdownEvent != 0
	if stKnown || manual {
		var states []string
		if state, ok := sunSpecFunctionalStates[name]; ok {
			states = append(states, state)
		}
		if manual {
			states = append(states, manualShutdownState)
		}
		src := source{path: dev.path(d, "inverter.functional_states"), native: word}
		if err := dev.r.emit(dev.inverter, functionalStatesEl, string(dev.inverter.ID), symbolSet(functionalStatesEl, states), src); err != nil {
			return err
		}
	}
	if !evtKnown {
		return nil
	}
	if events&gridDisconnectEvent != 0 {
		dev.r.withheld(dev.path(d, "inverter.events.1")+".bit_4", gridDisconnectReason)
	}
	var failures []string
	for _, failure := range sunSpecFailureStates {
		if events&failure.event != 0 {
			failures = append(failures, failure.state)
		}
	}
	src := source{path: dev.path(d, "inverter.failure_states"), native: word}
	return dev.r.emit(dev.inverter, failureStatesEl, string(dev.inverter.ID), symbolSet(failureStatesEl, failures), src)
}

// limits publishes the model 123 active power limit when it is enabled: as a
// ratio, and as watts of the decoded maximum active power.
func (dev *device) limits(d sunspec.CapabilityDecision, state map[string]sunspec.CapabilityFact) error {
	pct, ok := state["der.control.active_power_limit.percent"]
	if !ok {
		return nil
	}
	path := dev.path(d, "der.control.active_power_limit.percent")
	_, symbol, enum := state["der.control.active_power_limit.enabled"].Value().Enum()
	if !enum || symbol != "ENABLED" {
		dev.r.withheld(path, "limit_not_enabled")
		return nil
	}
	v, ok := numberOf(pct)
	if !ok || pct.Unit() != "% WMax" {
		dev.r.withheld(path, reasonNotNumeric)
		return nil
	}
	ratio := limitRatio
	rw := row{el: ratio, native: "% WMax", convert: by(perHundred)}
	if err := dev.r.publish(dev.inverter, rw, string(dev.inverter.ID), v, source{path: path, native: nativeOf(pct, v)}); err != nil {
		return err
	}
	max, ok := state["der.settings.max_active_power"]
	if !ok {
		return nil
	}
	m, ok := numberOf(max)
	if !ok || max.Unit() != "W" {
		return nil
	}
	watts := new(big.Rat).Mul(perHundred.apply(v), m)
	q, err := quantity(watts, limitPower.unit)
	if err != nil {
		return err
	}
	return dev.r.emit(dev.inverter, limitPower, string(dev.inverter.ID), q, source{path: dev.path(d, "der.control.active_power_limit.watts"), native: nativeOf(pct, v)})
}

// nameplate publishes the active and the apparent power rating of the device on
// its inverter, each from the first model of the chain that states it.
func (dev *device) nameplate(ds []sunspec.CapabilityDecision) error {
	stated := map[string]bool{}
	for _, d := range ds {
		if !d.Admitted() || d.ProfileID() != sunspec.DERStateCapabilityID {
			continue
		}
		for _, f := range d.Facts() {
			id := f.FieldID()
			if id != ratingField && id != apparentRatingField || stated[id] {
				continue
			}
			stated[id] = true
			if err := dev.feed(d, f, sunSpecRows[id]); err != nil {
				return err
			}
		}
		if sourceModel(d) == 702 && !stated[apparentRatingField] {
			found, err := dev.capacityApparentRating(d)
			if err != nil {
				return err
			}
			stated[apparentRatingField] = found
		}
	}
	return nil
}

// capacityApparentRating publishes VAMaxRtg of a model 702 decision and reports
// whether the model states it.
func (dev *device) capacityApparentRating(d sunspec.CapabilityDecision) (bool, error) {
	occurrence, _ := d.SourceOccurrence()
	decoded, err := dev.r.decode(occurrence)
	if err != nil {
		return false, err
	}
	for _, f := range decoded.Facts() {
		if f.PointName != capacityApparentPoint || f.Value.State() != sunspec.ValueValid {
			continue
		}
		v, err := parseNumber(valueText(f.Value))
		if err != nil {
			return false, err
		}
		native, err := decimalOf(v)
		if err != nil {
			return false, err
		}
		src := source{path: dev.path(d, apparentRatingField), native: Native{Source: apparentRatingField, Unit: f.Unit, Value: native}}
		return true, dev.r.publish(dev.inverter, sunSpecRows[apparentRatingField], string(dev.inverter.ID), v, src)
	}
	return false, nil
}

// derMeasurement publishes the models 701 and 714 values.
func (dev *device) derMeasurement(d sunspec.CapabilityDecision) error {
	if sourceModel(d) == 714 {
		return dev.ports(d)
	}
	for _, f := range d.Facts() {
		if rw, ok := sunSpecRows[f.FieldID()]; ok {
			if err := dev.feed(d, f, rw); err != nil {
				return err
			}
			continue
		}
		dev.r.withheld(dev.path(d, f.FieldID()), reasonNoElement)
	}
	return nil
}

func (dev *device) ports(d sunspec.CapabilityDecision) error {
	for _, f := range d.Facts() {
		dev.r.withheld(dev.path(d, f.FieldID()), reasonNoElement)
	}
	src, _ := d.SourceOccurrence()
	for _, e := range d.RepeatedEntries() {
		if !portIsPV(e) {
			dev.r.withheld(fmt.Sprintf("%s.m714.o%d.port-%d", dev.slot, src.Ordinal, e.Index), "dc_port_not_of_type_pv")
			continue
		}
		if err := dev.input(d, fmt.Sprintf("m714.o%d.port-%d", src.Ordinal, e.Index), e, portRows, "der.dc.port.energy.injected"); err != nil {
			return err
		}
	}
	return nil
}

func (dev *device) mppt(d sunspec.CapabilityDecision, froniusDevice bool) error {
	src, _ := d.SourceOccurrence()
	for _, f := range d.Facts() {
		dev.r.withheld(dev.path(d, f.FieldID()), reasonNoElement)
	}
	for _, e := range d.RepeatedEntries() {
		slot := fmt.Sprintf("m160.o%d.module-%d", src.Ordinal, e.Index)
		if froniusDevice {
			id, role, reported := fronius.SunSpecMPPTIdentity(e)
			if reported && role != "pv" {
				dev.r.withheld(dev.slot+"."+slot, "fronius_mppt_role_"+role)
				continue
			}
			// A group without reported identity uses the standard untyped DC input.
			if reported {
				slot += ".id-" + id
			}
		} else if e.Role == "storage" {
			continue
		}
		if err := dev.input(d, slot, e, mpptRows, "mppt.module.dc_energy"); err != nil {
			return err
		}
	}
	return nil
}

// input publishes the values of one DC input and its relation to the inverter.
// The lifetime DC energy has no element whose dimension admits an input, so it
// is reported and stays in the namespace.
func (dev *device) input(d sunspec.CapabilityDecision, slot string, e sunspec.CapabilityEntry, rows map[string]row, energy string) error {
	node, err := dev.r.node(kindInput, slot, &dev.inverter)
	if err != nil {
		return err
	}
	dev.r.link(false, pvDef("pv.relation.inverter_input"), dev.inverter, node, gateRule, "each_module_or_pv_port_of_the_model_is_a_dc_input_of_the_inverter")
	for _, f := range e.Facts {
		path := dev.slot + "." + slot + "." + f.FieldID()
		if rw, ok := rows[f.FieldID()]; ok {
			v, ok := numberOf(f)
			switch {
			case !ok:
				dev.r.withheld(path, reasonNotNumeric)
			case !sameUnit(f.Unit(), rw.native):
				dev.r.withheld(path, reasonUnit)
			default:
				if err := dev.r.publish(node, rw, string(node.ID), v, source{path: path, native: nativeOf(f, v)}); err != nil {
					return err
				}
			}
			continue
		}
		if strings.HasSuffix(f.FieldID(), ".index") {
			continue
		}
		if f.FieldID() == energy {
			dev.r.withheld(path, "pv.dc.energy_dimension_is_string_not_input")
			continue
		}
		dev.r.withheld(path, reasonNoElement)
	}
	return nil
}
