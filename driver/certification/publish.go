// Package certification stages certificate-stated accuracy in the owner's
// publication transaction.
package certification

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"

	references "github.com/Project-Helianthus/helianthus-modbusreg/driverdata/certification"
	"github.com/Project-Helianthus/helianthus-modbusreg/huawei"
	"github.com/Project-Helianthus/helianthus-modbusreg/sunspec"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// Target is an identified resource and the accuracy subject its pack defines.
// Template supplies the receipt and freshness policy of the associated
// electrical publication when that publication uses a different dimension.
type Target struct {
	Device   references.Query
	Subject  driver.NodeRef
	Producer driver.NodeRef
	Domain   Domain
	Template *semreg.FactCandidate
}

// Domain identifies the pack that defines the target's accuracy elements.
type Domain string

// Accuracy domains for photovoltaic, storage, meter, and EVSE resources.
const (
	PV      Domain = "pv"
	Storage Domain = "storage"
	Meter   Domain = "infrastructure"
	EVSE    Domain = "evse"
)

var domains = map[Domain]struct {
	version   semreg.SemanticVersion
	dimension string
}{
	PV:      {"1.0.0", "inverter"},
	Storage: {"1.1.0", "pack"},
	Meter:   {"1.0.0", "meter"},
	EVSE:    {"1.0.0", "meter"},
}

var productionEntries = sync.OnceValues(func() ([]references.Entry, error) {
	set, err := references.Load()
	if err != nil {
		return nil, err
	}
	return set.Entries(), nil
})

var production = sync.OnceValues(func() ([]references.Entry, error) {
	entries, err := productionEntries()
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(slices.Clone(entries), func(entry references.Entry) bool {
		return entry.Category != references.CategoryReference
	}), nil
})

// HuaweiInverterDevice resolves the certification driver from records for the
// exact native inverter profile and model. The observed firmware is carried
// through to the reference's separate coverage check.
func HuaweiInverterDevice(child huawei.ProviderChildObservation) (references.Query, error) {
	device := references.Query{Vendor: "Huawei", Flavor: child.Reading.ProfileID(), Model: child.Model}
	if child.Catalog != nil {
		device.Model = child.Catalog.ModelText()
		device.Firmware = child.Catalog.FirmwareText()
	}
	if device.Flavor == "" || device.Model == "" {
		return references.Query{}, nil
	}
	entries, err := productionEntries()
	if err != nil {
		return references.Query{}, err
	}
	for _, entry := range entries {
		if entry.Vendor != device.Vendor || entry.Flavor != device.Flavor || entry.Model != device.Model {
			continue
		}
		if device.Driver != "" && device.Driver != entry.Driver {
			return references.Query{}, nil
		}
		device.Driver = entry.Driver
	}
	return device, nil
}

// Stage adds eligible references to the prepared owner batch and stages their
// declarations and exact samples. The caller stages and commits the batch.
func Stage(tx driver.PublicationTransaction, batch *semreg.PublicationBatch, targets ...Target) error {
	if len(targets) == 0 {
		return nil
	}
	entries, err := production()
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		return nil
	}
	return stage(tx, batch, entries, targets)
}

// StageTakeover stages the retirement of committed certification candidates
// replaced by qualified native accuracy in batch. The issuing owner must
// stage and commit batch on tx, which authorizes each exact retirement.
func StageTakeover(ctx context.Context, tx driver.PublicationTransaction, batch semreg.PublicationBatch, input func() driver.SemanticInput) error {
	nativeKeys := make(map[string]bool)
	for _, fact := range batch.FactUpserts {
		if fact.Origin.Kind != semreg.OriginNativeObservation || fact.Quality.Qualification != semreg.QualificationQualified || fact.Value == nil {
			continue
		}
		for domain := range domains {
			if !strings.HasPrefix(string(fact.Key.FactID), string(domain)+".accuracy.") {
				continue
			}
			key, err := semreg.CanonicalJSON(fact.Key)
			if err != nil {
				return err
			}
			nativeKeys[string(key)] = true
			break
		}
	}
	if len(nativeKeys) == 0 {
		return nil
	}

	cut, err := input().Capture(ctx, driver.Filter{Assets: []semreg.AssetID{batch.AssetID}})
	if err != nil {
		return err
	}
	for _, snapshot := range cut.Snapshots {
		if snapshot.AssetID != batch.AssetID {
			continue
		}
		for _, fact := range snapshot.Facts {
			key, err := semreg.CanonicalJSON(fact.Key)
			if err != nil {
				return err
			}
			if !nativeKeys[string(key)] {
				continue
			}
			for _, candidate := range fact.Candidates {
				if err := retireCandidate(tx, candidate); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// StagePVIdentityWithdrawal retires certification for resources whose
// qualified child links are withdrawn in this batch. The committed cut
// supplies the exact candidate IDs used by the owner retirement operation.
func StagePVIdentityWithdrawal(tx driver.PublicationTransaction, batch semreg.PublicationBatch, cut driver.SemanticCut) error {
	withdrawn := make(map[string]bool)
	for _, link := range batch.IdentityLinkUpserts {
		if link.State == semreg.LinkWithdrawn && link.Resource != nil {
			withdrawn[string(*link.Resource)] = true
		}
	}
	if len(withdrawn) == 0 {
		return nil
	}
	for _, snapshot := range cut.Snapshots {
		if snapshot.AssetID != batch.AssetID {
			continue
		}
		for _, fact := range snapshot.Facts {
			if !strings.HasPrefix(string(fact.Key.FactID), "pv.accuracy.") {
				continue
			}
			if !slices.ContainsFunc(fact.Key.Dimensions, func(d semreg.Dimension) bool {
				return d.ID == "pv.dimension.inverter" && d.Value.Text != nil && withdrawn[*d.Value.Text]
			}) {
				continue
			}
			for _, candidate := range fact.Candidates {
				if err := retireCandidate(tx, candidate); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func retireCandidate(tx driver.PublicationTransaction, candidate semreg.FactCandidate) error {
	if candidate.Origin.Kind != semreg.OriginDeclared || !slices.ContainsFunc(candidate.Origin.Evidence, isCertificationEvidence) {
		return nil
	}
	retirer, ok := tx.(interface {
		RetireOwnedDeclaredCandidate(semreg.FactKey, semreg.CandidateID) error
	})
	if !ok {
		return fmt.Errorf("certification requires owner candidate retirement, unavailable on %T", tx)
	}
	return retirer.RetireOwnedDeclaredCandidate(candidate.Key, candidate.CandidateID)
}

const evidenceOwner = "helianthus.modbusreg"

func isCertificationEvidence(e semreg.EvidenceRef) bool {
	return e.Owner == evidenceOwner && e.Kind == semreg.EvidenceKindCertification && e.Contract == references.Contract
}

// SunSpecDevice reads the exact Common-model identity for one device.
func SunSpecDevice(common sunspec.Occurrence, driverID, flavor string) references.Query {
	key, ok := common.DecoderKey()
	if !ok {
		return references.Query{}
	}
	registry, err := sunspec.NewStandardSunSpecDecoderRegistry(key.SchemaRevision)
	if err != nil {
		return references.Query{}
	}
	decoded, err := registry.DecodeOccurrence(common)
	if err != nil {
		return references.Query{}
	}
	vendor, _ := decoded.TextFact("device.manufacturer")
	model, _ := decoded.TextFact("device.model")
	firmware, _ := decoded.TextFact("device.version")
	return references.Query{Driver: driverID, Vendor: vendor, Flavor: flavor, Model: model, Firmware: firmware}
}

func covers(firmware references.Firmware, release string) bool {
	if firmware.Form == references.FirmwareRange {
		firmware = references.Firmware{Form: references.FirmwareRelease, Release: firmware.From}
	}
	return references.CoverageOf(firmware, release) != references.NotCovered
}

func applies(entry references.Entry, device references.Query) bool {
	return device.Model != "" && (device.Flavor != "" || entry.Category == references.CategoryGap) &&
		entry.Driver == device.Driver && entry.Vendor == device.Vendor &&
		entry.Flavor == device.Flavor && entry.Model == device.Model && covers(entry.Firmware, device.Firmware)
}

type statedFact struct {
	key   semreg.FactKey
	value semreg.Value
}

func statedFacts(target Target, value references.StatedValue) []statedFact {
	spec := domains[target.Domain]
	prefix := string(target.Domain)
	subject := string(target.Subject.ID)
	dims := []semreg.Dimension{
		{ID: semreg.DefinitionID(prefix + ".dimension." + spec.dimension), Value: semreg.Value{Kind: semreg.ValueText, Text: &subject}},
		{ID: semreg.DefinitionID(prefix + ".dimension.measurement_type"), Value: semreg.Value{Kind: semreg.ValueSymbol,
			Symbol: &semreg.Symbol{Namespace: semreg.DefinitionID(prefix + ".dimension.measurement_type"), Token: value.MeasurementType, Known: true}}},
	}
	slices.SortFunc(dims, func(a, b semreg.Dimension) int { return strings.Compare(string(a.ID), string(b.ID)) })
	var facts []statedFact
	add := func(member string, v semreg.Value) {
		facts = append(facts, statedFact{semreg.FactKey{PackID: semreg.DefinitionID("helianthus.pack." + prefix),
			PackVersion: spec.version, FactID: semreg.DefinitionID(prefix + ".accuracy." + member), Dimensions: dims}, v})
	}
	if value.Measured != nil {
		add("measured", semreg.Value{Kind: semreg.ValueBoolean, Boolean: value.Measured})
	}
	addQuantity := func(member string, decimal *references.Decimal, unit semreg.DefinitionID) {
		if decimal != nil {
			add(member, semreg.Value{Kind: semreg.ValueQuantity, Quantity: &semreg.Quantity{
				Number: semreg.Decimal{Coefficient: decimal.Coefficient, Exponent10: int32(decimal.Exponent)}, Unit: unit}})
		}
	}
	addQuantity("ratio_maximum", value.RatioMaximum, "unit.ratio")
	switch value.MeasurementType {
	case "active_current", "active_power":
		unit := semreg.DefinitionID("unit.ampere")
		if value.MeasurementType == "active_power" {
			unit = "unit.watt"
		}
		addQuantity("measured_minimum_"+value.MeasurementType, value.MeasuredMinimum, unit)
		addQuantity("measured_maximum_"+value.MeasurementType, value.MeasuredMaximum, unit)
		addQuantity("range_minimum_"+value.MeasurementType, value.RangeMinimum, unit)
		addQuantity("range_maximum_"+value.MeasurementType, value.RangeMaximum, unit)
	}
	return facts
}

type declaration struct {
	source driver.Source
	fact   semreg.FactCandidate
}

func stage(tx driver.PublicationTransaction, batch *semreg.PublicationBatch, entries []references.Entry, targets []Target) error {
	deviceKeys := make(map[string]bool)
	for _, fact := range batch.FactUpserts {
		if fact.Value != nil && fact.Origin.Kind == semreg.OriginNativeObservation {
			key, err := semreg.CanonicalJSON(fact.Key)
			if err != nil {
				return err
			}
			deviceKeys[string(key)] = true
		}
	}
	var declarations []declaration
	type resourceKey struct {
		subject driver.NodeRef
		domain  Domain
		device  references.Query
	}
	seen := make(map[resourceKey]bool)
	selected := make(map[driver.NodeRef]map[string]references.Entry)
	for _, target := range targets {
		id := resourceKey{target.Subject, target.Domain, target.Device}
		if seen[id] {
			continue
		}
		seen[id] = true
		for _, entry := range entries {
			if entry.Category != references.CategoryReference || entry.StatedValue == nil || !applies(entry, target.Device) {
				continue
			}
			template := target.Template
			if template == nil {
				template = publicationTemplate(batch.FactUpserts, target)
			}
			if template == nil {
				continue
			}
			for _, fact := range statedFacts(target, *entry.StatedValue) {
				key, err := semreg.CanonicalJSON(fact.key)
				if err != nil {
					return err
				}
				if deviceKeys[string(key)] {
					continue
				}
				if prior, exists := selected[target.Subject][string(key)]; exists {
					return fmt.Errorf("ambiguous certification for %s %s: %s %s (%s) and %s %s (%s)", target.Subject.ID, fact.key.FactID,
						prior.Issuer, prior.CertificateNumber, prior.URL, entry.Issuer, entry.CertificateNumber, entry.URL)
				}
				if selected[target.Subject] == nil {
					selected[target.Subject] = make(map[string]references.Entry)
				}
				selected[target.Subject][string(key)] = entry
				record, err := json.Marshal(entry)
				if err != nil {
					return err
				}
				declarations = append(declarations, declared(target, *template, batch, fact, key, record))
			}
		}
	}
	if len(declarations) == 0 {
		return nil
	}
	for _, declaration := range declarations {
		if err := tx.DeclareSource(declaration.source); err != nil {
			return err
		}
		if err := tx.StageSample(driver.Sample{From: declaration.source, Candidate: declaration.fact}); err != nil {
			return err
		}
		batch.FactUpserts = append(batch.FactUpserts, declaration.fact)
	}
	slices.SortFunc(batch.FactUpserts, func(a, b semreg.FactCandidate) int {
		return strings.Compare(string(a.CandidateID), string(b.CandidateID))
	})
	digest, err := batch.ComputedDigest()
	if err == nil {
		batch.BatchDigest = digest
	}
	return err
}

func publicationTemplate(facts []semreg.FactCandidate, target Target) *semreg.FactCandidate {
	dimension := semreg.DefinitionID(string(target.Domain) + ".dimension." + domains[target.Domain].dimension)
	for i := range facts {
		fact := &facts[i]
		if fact.Value == nil || fact.Value.Kind != semreg.ValueQuantity || fact.Origin.Kind == semreg.OriginDeclared {
			continue
		}
		for _, d := range fact.Key.Dimensions {
			if d.ID == dimension && d.Value.Text != nil && *d.Value.Text == string(target.Subject.ID) {
				return fact
			}
		}
	}
	return nil
}

func declared(target Target, template semreg.FactCandidate, batch *semreg.PublicationBatch, fact statedFact, key, record []byte) declaration {
	evidence := []semreg.EvidenceRef{{
		Owner: evidenceOwner, Kind: semreg.EvidenceKindCertification,
		Digest: semreg.Digest(fmt.Sprintf("sha256:%x", sha256.Sum256(record))), Contract: references.Contract,
		Access: semreg.EvidenceAccessPublic, Redaction: semreg.RedactionNone,
	}}
	path := fmt.Sprintf("certification:%x", sha256.Sum256(key))
	id := fmt.Sprintf("%x", sha256.Sum256([]byte(string(batch.SourceEpochID)+"\x00"+path)))
	times := template.Times
	times.PhenomenonAt, times.SourceAt = nil, nil
	candidate := semreg.FactCandidate{
		CandidateID: semreg.CandidateID("candidate:certification:" + id),
		Key:         fact.key, Value: &fact.value, Revision: batch.Sequence,
		Times: times, FreshnessPolicy: template.FreshnessPolicy,
		Quality: semreg.Quality{Assertion: semreg.AssertionInferred, Qualification: semreg.QualificationQualified,
			Promotion: semreg.PromotionPromoted, Validity: semreg.ValidityGood,
			Availability: semreg.AvailabilityAvailable, Freshness: template.Quality.Freshness, Reasons: []semreg.DefinitionID{}},
		Origin:   semreg.OriginRef{OriginID: semreg.OriginID("origin:certification:" + id), Kind: semreg.OriginDeclared, Evidence: evidence},
		Evidence: evidence,
	}
	return declaration{source: driver.Source{For: driver.Element{Subject: target.Subject, Key: fact.key}, Producer: target.Producer,
		PathKey: path, Priority: math.MinInt32}, fact: candidate}
}
