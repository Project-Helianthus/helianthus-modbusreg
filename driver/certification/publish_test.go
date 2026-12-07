package certification

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	references "github.com/Project-Helianthus/helianthus-modbusreg/driverdata/certification"
	"github.com/Project-Helianthus/helianthus-modbusreg/huawei"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/life"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/packs/evse"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/packs/infrastructure"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/packs/pv"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/packs/storage"
)

func TestFirmwareFloor(t *testing.T) {
	firmware := references.Firmware{Form: references.FirmwareRange, From: "2.0", To: "2.5"}
	for release, want := range map[string]bool{"1.9": false, "2.0": true, "3.0": true, "": false} {
		if got := covers(firmware, release); got != want {
			t.Errorf("release %q: covers = %v, want %v", release, got, want)
		}
	}
}

func replayReferences(t *testing.T) references.Document {
	t.Helper()
	raw, err := os.ReadFile("testdata/replay.json")
	if err != nil {
		t.Fatal(err)
	}
	doc, err := references.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return doc
}

type replayClock struct {
	life.Clock
}

func (replayClock) Now() time.Time          { return time.Unix(1, 0).UTC() }
func (replayClock) Sample() (uint64, error) { return 100, nil }

func replayOwner(t *testing.T, domain Domain, graphMode bool) (*runtime.Service, *runtime.Session) {
	t.Helper()
	service, err := runtime.NewCutService(runtime.Options{Incarnation: "certification-replay", Clock: replayClock{},
		EvaluateMonotonic: semreg.MonotonicPoint{ClockEpochID: "clock:replay", Nanoseconds: "100"}})
	if err != nil {
		t.Fatal(err)
	}
	validators := map[Domain]semreg.PackValidator{PV: pv.New(), Storage: storage.New(), Meter: infrastructure.New(), EVSE: evse.New()}
	owner, err := service.OpenSession(runtime.SessionSpec{Driver: "example-driver", Instance: "example-instance",
		Asset: "asset:replay", Source: "source:replay", Epoch: "epoch:replay", Generation: "1",
		Validators: []semreg.PackValidator{validators[domain]}, Graph: graphMode})
	if err != nil {
		t.Fatal(err)
	}
	return service, owner
}

func replayTarget() Target {
	subject := driver.NodeRef{Bridge: "bridge:replay", ID: "resource:replay"}
	wall := semreg.TimePoint{ClockID: "clock.utc", UnixNanoseconds: "1000000000", UncertaintyNS: "0"}
	mono := semreg.MonotonicPoint{ClockEpochID: "clock:replay", Nanoseconds: "100"}
	return Target{Domain: PV, Device: references.Query{Driver: "example-driver", Vendor: "Example Vendor",
		Flavor: "example-profile", Model: "EX-1000", Firmware: "1.4.0"}, Subject: subject, Producer: subject,
		Template: &semreg.FactCandidate{Times: semreg.Times{ReceivedAt: wall, EvaluatedAt: wall, ReceiptMonotonic: mono, EvaluateMonotonic: mono},
			Quality: semreg.Quality{Freshness: semreg.FreshnessFresh}, FreshnessPolicy: semreg.FreshnessPolicy{
				PolicyID: "policy:replay", Version: "1.0.0", FreshForNS: "10000", RetainForNS: "20000",
				MaxWallUncertaintyNS: "0"}}}
}

func replayEvidence() semreg.EvidenceRef {
	return semreg.EvidenceRef{Owner: "replay.driver", Kind: "evidence.replay", Digest: semreg.Digest(fmt.Sprintf("sha256:%x", sha256.Sum256([]byte("replay")))),
		Contract: semreg.ContractKernelV1, Access: semreg.EvidenceAccessPublic, Redaction: semreg.RedactionNone}
}

func replayBatch(t *testing.T, owner *runtime.Session) semreg.PublicationBatch {
	t.Helper()
	batch, err := owner.Prepare(func(b *semreg.PublicationBatch) {
		b.SourceUpserts = append(b.SourceUpserts, semreg.SourceDescriptor{SourceID: b.SourceID, SourceEpochID: b.SourceEpochID,
			ProtocolID: "modbus.replay", ProfileID: "replay.driver", ProfileVersion: "1", RegistryEvidence: replayEvidence(),
			StartedAt: b.ObservedAt, State: semreg.SourceCurrent, Revision: b.Sequence})
	})
	if err != nil {
		t.Fatal(err)
	}
	return batch
}

func commitReplay(t *testing.T, owner *runtime.Session, batch semreg.PublicationBatch, tx driver.PublicationTransaction) {
	t.Helper()
	digest, err := batch.ComputedDigest()
	if err != nil {
		t.Fatal(err)
	}
	batch.BatchDigest = digest
	if err := tx.Stage(batch); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestOwnerTransaction(t *testing.T) {
	doc := replayReferences(t)
	for _, test := range []struct {
		name     string
		field    string
		value    string
		firmware string
		count    int
	}{
		{name: "floor", count: 3},
		{name: "driver", field: "driver", value: "example-driver-other"},
		{name: "vendor", field: "vendor", value: "Example Vendor Other"},
		{name: "flavor", field: "flavor", value: "example-profile-other"},
		{name: "model", field: "model", value: "EX-1000-other", firmware: "1.4.0"},
		{name: "missing model", field: "model", firmware: "1.4.0"},
		{name: "below floor", field: "firmware", value: "1.3.9"},
		{name: "missing firmware", field: "firmware"},
		{name: "unordered firmware", field: "firmware", value: "unknown"},
		{name: "later release", field: "firmware", value: "1.10", count: 3},
		{name: "past recorded range", field: "model", value: "EX-1100", firmware: "3.0", count: 4},
		{name: "firmware not stated", field: "model", value: "EX-1200", count: 1},
		{name: "gap", field: "model", value: "EX-2000", firmware: "1.4.0"},
		{name: "unavailable", field: "model", value: "EX-3000", firmware: "1.4.0"},
	} {
		t.Run(test.name, func(t *testing.T) {
			target := replayTarget()
			switch test.field {
			case "driver":
				target.Device.Driver = test.value
			case "vendor":
				target.Device.Vendor = test.value
			case "flavor":
				target.Device.Flavor = test.value
			case "model":
				target.Device.Model, target.Device.Firmware = test.value, test.firmware
			case "firmware":
				target.Device.Firmware = test.value
			}
			checkReplay(t, target, doc.Entries, test.count)
		})
	}
	for _, domain := range []Domain{Meter, Storage, EVSE} {
		t.Run(string(domain), func(t *testing.T) {
			target := replayTarget()
			target.Domain = domain
			checkReplay(t, target, doc.Entries, 3)
		})
	}
}

func checkReplay(t *testing.T, target Target, entries []references.Entry, count int) {
	t.Helper()
	ctx := context.Background()
	service, owner := replayOwner(t, target.Domain, true)
	batch := replayBatch(t, owner)
	kind := map[Domain]semreg.DefinitionID{PV: "resource.inverter", Storage: "resource.battery_pack", Meter: "resource.meter", EVSE: "resource.meter"}[target.Domain]
	slot := "test-subject"
	ev := []semreg.EvidenceRef{replayEvidence()}
	resource := semreg.Resource{ResourceID: target.Subject.ID, Kind: kind, State: semreg.ResourceCurrent, Revision: "1",
		Anchor: semreg.ResourceAnchor{Class: semreg.AnchorEquipment, Basis: semreg.AnchorOperatorSlot, Slot: &slot, Evidence: ev},
		Origin: semreg.OriginRef{OriginID: "origin:resource", Kind: semreg.OriginOperator, Evidence: ev}}
	batch.ResourceUpserts = append(batch.ResourceUpserts, resource)
	tx, err := owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := stage(tx, &batch, entries, []Target{target}); err != nil {
		t.Fatal(err)
	}
	if len(batch.FactUpserts) != count {
		t.Fatalf("got %d candidates, want %d", len(batch.FactUpserts), count)
	}
	commitReplay(t, owner, batch, tx)
	if count == 0 {
		return
	}
	view, err := service.CaptureView(ctx, driver.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	for _, fact := range batch.FactUpserts {
		var measurement *semreg.Symbol
		for _, dimension := range fact.Key.Dimensions {
			if dimension.Value.Symbol != nil {
				measurement = dimension.Value.Symbol
			}
		}
		if measurement == nil {
			t.Fatalf("missing measurement dimension for %s", fact.Key.FactID)
		}
		member := strings.TrimPrefix(string(fact.Key.FactID), string(target.Domain)+".accuracy.")
		if member == "measured" {
			if fact.Value.Boolean == nil || !*fact.Value.Boolean {
				t.Fatalf("explicit Measured value lost: %+v", fact.Value)
			}
		} else {
			want := expectedDecimal(target.Device.Model, measurement.Token, member)
			if fact.Value.Quantity == nil || fact.Value.Quantity.Number != want {
				t.Fatalf("%s/%s value %+v, want %+v", measurement.Token, member, fact.Value.Quantity, want)
			}
		}
		line, found := owner.FactLineage(fact.CandidateID, fact.Revision)
		if !found || line.Origin.Kind != driver.OriginDeclared || len(line.Inputs) != 0 ||
			!reflect.DeepEqual(line.Origin.Evidence, fact.Origin.Evidence) || line.Origin.Evidence[0].Kind != semreg.EvidenceKindCertification {
			t.Fatalf("lineage for %s: %+v", fact.CandidateID, line)
		}
		var matched bool
		for _, entry := range entries {
			if entry.StatedValue == nil || entry.Model != target.Device.Model || entry.StatedValue.MeasurementType != measurement.Token {
				continue
			}
			wire, err := json.Marshal(entry)
			if err != nil {
				t.Fatal(err)
			}
			digest := semreg.Digest(fmt.Sprintf("sha256:%x", sha256.Sum256(wire)))
			matched = line.Origin.Evidence[0].Digest == digest
		}
		if !matched {
			t.Fatalf("lineage for %s does not cite its complete reference", fact.Key.FactID)
		}
		state := service.Element(driver.Element{Subject: target.Subject, Key: fact.Key}, view)
		if len(state.States) != 1 || state.States[0].Source.Priority != math.MinInt32 ||
			state.States[0].Latest == nil || !reflect.DeepEqual(state.States[0].Latest.Candidate.Value, fact.Value) {
			t.Fatalf("source/sample for %s: %+v", fact.CandidateID, state)
		}
	}
}

func expectedDecimal(model, measurement, member string) semreg.Decimal {
	if member == "ratio_maximum" {
		if model == "EX-1200" {
			return semreg.Decimal{Coefficient: "5", Exponent10: -3}
		}
		if measurement == "active_current" {
			return semreg.Decimal{Coefficient: "2", Exponent10: -2}
		}
		return semreg.Decimal{Coefficient: "1", Exponent10: -2}
	}
	return map[string]semreg.Decimal{
		"measured_minimum_active_power": {Coefficient: "0"},
		"measured_maximum_active_power": {Coefficient: "5", Exponent10: 3},
		"range_minimum_active_power":    {Coefficient: "1", Exponent10: 2},
		"range_maximum_active_power":    {Coefficient: "45", Exponent10: 2},
	}[member]
}

func TestAmbiguousReferencesNameBoth(t *testing.T) {
	ctx := context.Background()
	target := replayTarget()
	doc := replayReferences(t)
	first := doc.Entries[0]
	second := first
	second.CertificateNumber = "EX-OTHER"
	second.Firmware.Release = "1.3"
	service, owner := replayOwner(t, target.Domain, false)
	batch := replayBatch(t, owner)
	tx, err := owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	err = stage(tx, &batch, []references.Entry{first, second}, []Target{target})
	if err == nil || !strings.Contains(err.Error(), first.CertificateNumber) || !strings.Contains(err.Error(), second.CertificateNumber) ||
		len(batch.FactUpserts) != 0 {
		t.Fatalf("ambiguity chose a candidate or failed to name both references: %v, %v", err, batch.FactUpserts)
	}
	if err := tx.Abort(ctx); err != nil {
		t.Fatal(err)
	}
	view, err := service.CaptureView(ctx, driver.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(view.Sources) != 0 {
		t.Fatal("aborted ambiguity declared a source")
	}
}

func TestDeviceValueTakesPrecedenceOnExactKey(t *testing.T) {
	entry := replayReferences(t).Entries[0]
	target := replayTarget()
	for _, test := range []struct {
		name             string
		mutate           func(*semreg.FactKey)
		wantCertificates int
		commit           bool
	}{
		{name: "same key", wantCertificates: 1, commit: true},
		{name: "pack", mutate: func(k *semreg.FactKey) { k.PackID = "helianthus.pack.other" }, wantCertificates: 2},
		{name: "pack version", mutate: func(k *semreg.FactKey) { k.PackVersion = "1.1.0" }, wantCertificates: 2},
		{name: "element", mutate: func(k *semreg.FactKey) { k.FactID = "pv.accuracy.other" }, wantCertificates: 2},
		{name: "resource dimension", mutate: func(k *semreg.FactKey) {
			id := "resource:other"
			k.Dimensions[0].Value.Text = &id
		}, wantCertificates: 2},
		{name: "measurement dimension", mutate: func(k *semreg.FactKey) {
			k.Dimensions[1].Value.Symbol.Token = "active_current"
		}, wantCertificates: 2, commit: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			service, owner := replayOwner(t, target.Domain, false)
			batch := replayBatch(t, owner)
			binding := semreg.NativeBindingID("binding:replay")
			batch.BindingUpserts = append(batch.BindingUpserts, semreg.NativeBinding{BindingID: binding, AssetID: batch.AssetID,
				SourceID: batch.SourceID, SourceEpochID: batch.SourceEpochID, DriverGeneration: batch.DriverGeneration,
				NativeResource: replayEvidence(), State: semreg.BindingCurrent, Revision: batch.Sequence})
			fact := *target.Template
			fact.CandidateID, fact.Revision = "candidate:device", batch.Sequence
			fact.Key = statedFacts(target, *entry.StatedValue)[0].key
			if test.mutate != nil {
				test.mutate(&fact.Key)
			}
			value := false
			fact.Value = &semreg.Value{Kind: semreg.ValueBoolean, Boolean: &value}
			fact.Quality = semreg.Quality{Assertion: semreg.AssertionObserved, Qualification: semreg.QualificationQualified,
				Promotion: semreg.PromotionPromoted, Validity: semreg.ValidityGood, Availability: semreg.AvailabilityAvailable,
				Freshness: semreg.FreshnessFresh, Reasons: []semreg.DefinitionID{}}
			fact.SourceEpochID, fact.DriverGeneration, fact.BindingID = &batch.SourceEpochID, &batch.DriverGeneration, &binding
			fact.Evidence = []semreg.EvidenceRef{replayEvidence()}
			fact.Origin = semreg.OriginRef{OriginID: "origin:device", Kind: semreg.OriginNativeObservation,
				Evidence: fact.Evidence, SourceID: &batch.SourceID, SourceEpochID: &batch.SourceEpochID, BindingID: &binding}
			batch.FactUpserts = append(batch.FactUpserts, fact)
			tx, err := owner.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if err := stage(tx, &batch, []references.Entry{entry}, []Target{target}); err != nil {
				t.Fatal(err)
			}
			if got := len(batch.FactUpserts) - 1; got != test.wantCertificates {
				t.Fatalf("got %d certificates, want %d", got, test.wantCertificates)
			}
			if !test.commit {
				if err := tx.Abort(ctx); err != nil {
					t.Fatal(err)
				}
				return
			}
			commitReplay(t, owner, batch, tx)
			view, err := service.CaptureView(ctx, driver.Filter{})
			if err != nil {
				t.Fatal(err)
			}
			var deviceFound bool
			for _, member := range view.Members {
				for _, set := range member.Facts {
					if !reflect.DeepEqual(set.Key, fact.Key) {
						continue
					}
					for _, got := range set.Candidates {
						if got.Origin.Kind == semreg.OriginDeclared {
							t.Fatal("certificate published for the device's exact key")
						}
						deviceFound = deviceFound || reflect.DeepEqual(got.Value, fact.Value)
					}
				}
			}
			if !deviceFound {
				t.Fatal("device-published value was lost")
			}
		})
	}
}

func TestHuaweiInverterCertificationDevice(t *testing.T) {
	const profile = "huawei.sun2000.m3.monitoring-readonly@1.0.0"
	const otherProfile = "huawei.sun2000.m1.monitoring-readonly@1.0.0"
	const model = "SUN2000-50KTL-M3"
	const firmware = "V200R023C00SPC100"
	refs, err := references.Load()
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name, profile, model, firmware string
		match                          bool
	}{
		{"exact", profile, model, firmware, true},
		{"firmware unstated in record", profile, model, "", true},
		{"different profile", otherProfile, model, firmware, false},
		{"family flavor only", profile, "SUN2000-50KTL-NHM3", firmware, false},
		{"unknown model", profile, "unknown", firmware, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			var reading huawei.SUN2000MonitoringReading
			for _, native := range huawei.SUN2000MonitoringProfiles() {
				if native.ID() == test.profile {
					decoded, err := native.Decode(1, nil)
					if err != nil {
						t.Fatal(err)
					}
					reading = decoded
				}
			}
			if reading.ProfileID() != test.profile {
				t.Fatal("missing native replay profile")
			}
			id := uint16(471)
			catalog := huawei.DecideHuaweiSUN2000CatalogSelection(huawei.SUN2000CatalogInput{
				Scope: huawei.SUN2000ScopeInverterMap, ModelText: test.model, ModelIdentifier: &id,
				SoftwareText: "V200R023C00SPC128", FirmwareText: test.firmware,
			})
			if test.match {
				row, ok := catalog.Row()
				if !ok || row.Card != "MC" {
					t.Fatalf("expected the M3 catalog card, got %+v", catalog)
				}
			}
			query, err := HuaweiInverterDevice(huawei.ProviderChildObservation{
				Model: "inventory model", ProfileID: "inventory profile", Catalog: &catalog, Reading: reading,
			})
			if err != nil {
				t.Fatal(err)
			}
			want := references.Query{Vendor: "Huawei", Flavor: test.profile, Model: test.model, Firmware: test.firmware}
			if test.match {
				want.Driver = "huawei.sun2000"
			}
			if query != want {
				t.Fatalf("query = %+v, want %+v", query, want)
			}
			matches := refs.Lookup(query)
			if !test.match {
				if len(matches) != 0 {
					t.Fatalf("inexact lookup matched %+v", matches)
				}
				return
			}
			if len(matches) != 1 || matches[0].Coverage != references.NotStated ||
				matches[0].Entry.Category != references.CategoryGap || matches[0].Entry.StatedValue != nil {
				t.Fatalf("expected one exact gap with no stated firmware or value, got %+v", matches)
			}
			target := replayTarget()
			target.Device = query
			checkReplay(t, target, []references.Entry{matches[0].Entry}, 0)
		})
	}
}

func TestProductionEntriesAreOnlyGapsAndUnavailable(t *testing.T) {
	ctx := context.Background()
	refs, err := references.Load()
	if err != nil {
		t.Fatal(err)
	}
	gaps, unavailable := 0, 0
	target := replayTarget()
	var targets []Target
	for _, entry := range refs.Entries() {
		switch entry.Category {
		case references.CategoryGap:
			gaps++
		case references.CategoryUnavailable:
			unavailable++
		default:
			t.Fatal("production reference inventory contains a stated record")
		}
		if entry.StatedValue != nil {
			t.Fatal("production gap or unavailable record carries a value")
		}
		target.Device = references.Query{Driver: entry.Driver, Vendor: entry.Vendor, Flavor: entry.Flavor, Model: entry.Model,
			Firmware: entry.Firmware.Release}
		if entry.Firmware.Form == references.FirmwareRange {
			target.Device.Firmware = entry.Firmware.From
		}
		targets = append(targets, target)
	}
	if gaps != 275 || unavailable != 1 {
		t.Fatalf("production inventory: %d gaps and %d unavailable", gaps, unavailable)
	}
	service, owner := replayOwner(t, target.Domain, false)
	batch := replayBatch(t, owner)
	tx, err := owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := Stage(tx, &batch, targets...); err != nil {
		t.Fatal(err)
	}
	if len(batch.FactUpserts) != 0 {
		t.Fatal("production gap or unavailable record generated a candidate")
	}
	commitReplay(t, owner, batch, tx)
	view, err := service.CaptureView(ctx, driver.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(view.Sources) != 0 {
		t.Fatal("production gap or unavailable record declared an accuracy source")
	}
	for _, member := range view.Members {
		if len(member.Facts) != 0 {
			t.Fatal("production gap or unavailable record published an accuracy fact")
		}
	}
}

func TestAccuracyNumbersComeFromReferenceData(t *testing.T) {
	pkgFiles, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range pkgFiles {
		name := file.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(parsed, func(node ast.Node) bool {
			literal, ok := node.(*ast.CompositeLit)
			if !ok {
				return true
			}
			typ, ok := literal.Type.(*ast.SelectorExpr)
			if !ok || (typ.Sel.Name != "Decimal" && typ.Sel.Name != "Quantity" && typ.Sel.Name != "StatedValue") {
				return true
			}
			ast.Inspect(literal, func(member ast.Node) bool {
				basic, ok := member.(*ast.BasicLit)
				if !ok {
					return true
				}
				isNumber := basic.Kind == token.INT || basic.Kind == token.FLOAT
				if basic.Kind == token.STRING {
					_, err := strconv.ParseFloat(strings.Trim(basic.Value, "\""), 64)
					isNumber = err == nil
				}
				if isNumber {
					t.Errorf("%s contains an inline accuracy number %s", name, basic.Value)
				}
				return true
			})
			return false
		})
	}
}

// takeoverHost exposes the ordinary host's driver session to the replay.
type takeoverHost struct {
	session driver.Session
}

func (*takeoverHost) Descriptor() driver.Descriptor { return driver.Descriptor{} }
func (*takeoverHost) Plan(c driver.Config) ([]driver.InstancePlan, error) {
	return []driver.InstancePlan{{Driver: "modbus", Instance: driver.InstanceKey(c.Instance)}}, nil
}
func (h *takeoverHost) Construct(context.Context, driver.InstancePlan) (driver.Instance, error) {
	return h, nil
}
func (h *takeoverHost) Start(_ context.Context, session driver.Session) error {
	h.session = session
	return nil
}
func (*takeoverHost) FenceWithdrawal() {}
func (*takeoverHost) Stop(context.Context) driver.CloseReport {
	return driver.CloseReport{Confirmed: true}
}

func TestHostCertificationTakeoverBoundary(t *testing.T) {
	ctx := context.Background()
	h := &takeoverHost{}
	cfg := life.InstanceConfig{Driver: "modbus", Instance: "modbus.replay", Enabled: true,
		Config: driver.Config{Instance: "modbus.replay", Enabled: true}}
	installation := life.Installation{Key: "installation.replay", Bridge: "bridge.replay",
		StateDir: t.TempDir(), Instances: []life.InstanceConfig{cfg}}
	host, err := runtime.OpenHost(ctx, installation, runtime.HostOptions{}, h)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = host.Close(ctx) })
	if err := host.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := host.WaitInitial(ctx); err != nil {
		t.Fatal(err)
	}
	if h.session == nil {
		t.Fatal("host did not start the replay driver")
	}

	target := replayTarget()
	target.Subject.Bridge = "bridge.replay"
	target.Producer = target.Subject
	sibling := target
	sibling.Subject.ID = "resource:sibling"
	sibling.Producer = sibling.Subject
	targets := []Target{target, sibling}
	entry := replayReferences(t).Entries[0]
	keyFor := func(target Target) semreg.FactKey {
		return statedFacts(target, *entry.StatedValue)[0].key
	}
	initial, err := h.session.Prepare(func(b *semreg.PublicationBatch) {
		ev := []semreg.EvidenceRef{replayEvidence()}
		b.SourceUpserts = []semreg.SourceDescriptor{{SourceID: b.SourceID, SourceEpochID: b.SourceEpochID,
			ProtocolID: "modbus.replay", ProfileID: "replay.driver", ProfileVersion: "1", RegistryEvidence: ev[0],
			StartedAt: b.ObservedAt, State: semreg.SourceCurrent, Revision: b.Sequence}}
		for _, subject := range targets {
			slot := string(subject.Subject.ID)
			b.ResourceUpserts = append(b.ResourceUpserts, semreg.Resource{ResourceID: subject.Subject.ID,
				Kind: "resource.inverter", State: semreg.ResourceCurrent, Revision: b.Sequence,
				Anchor: semreg.ResourceAnchor{Class: semreg.AnchorEquipment, Basis: semreg.AnchorOperatorSlot, Slot: &slot, Evidence: ev},
				Origin: semreg.OriginRef{OriginID: "origin:resource", Kind: semreg.OriginOperator, Evidence: ev}})
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	begin := func() driver.PublicationTransaction {
		t.Helper()
		tx, err := h.session.Publisher().Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return tx
	}
	tx := begin()
	if err := stage(tx, &initial, []references.Entry{entry}, targets); err != nil {
		t.Fatal(err)
	}
	if err := tx.Stage(initial); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	capture := func(t *testing.T, session driver.Session) map[semreg.CandidateID]semreg.FactCandidate {
		t.Helper()
		cut, err := session.SemanticInput().Capture(ctx, driver.Filter{Assets: []semreg.AssetID{initial.AssetID}})
		if err != nil {
			t.Fatal(err)
		}
		facts := make(map[semreg.CandidateID]semreg.FactCandidate)
		for _, snapshot := range cut.Snapshots {
			for _, fact := range snapshot.Facts {
				for _, c := range fact.Candidates {
					facts[c.CandidateID] = c
				}
			}
		}
		return facts
	}
	before := capture(t, h.session)
	var prior semreg.CandidateID
	for id, candidate := range before {
		if reflect.DeepEqual(candidate.Key, keyFor(target)) && candidate.Origin.Kind == semreg.OriginDeclared {
			prior = id
		}
	}
	if prior == "" || len(before) != 4 {
		t.Fatalf("want two certificate members on each inverter, got %d facts and takeover candidate %q", len(before), prior)
	}

	prepareNative := func(session driver.Session) (semreg.PublicationBatch, error) {
		return prepareNativeAccuracy(session.Prepare, initial.SourceUpserts[0], target, keyFor(target))
	}

	takeOver := func(t *testing.T, session driver.Session) {
		t.Helper()
		next, err := prepareNative(session)
		if err != nil {
			t.Fatal(err)
		}
		attempt := func(commitCtx context.Context, batch semreg.PublicationBatch) error {
			t.Helper()
			tx, err := session.Publisher().Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Abort(ctx) }()
			if err := StageTakeover(ctx, tx, batch, session.SemanticInput); err != nil {
				t.Fatal(err)
			}
			if err := tx.Stage(batch); err != nil {
				t.Fatal(err)
			}
			return tx.Commit(commitCtx)
		}
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		if err := attempt(cancelled, next); !errors.Is(err, context.Canceled) {
			t.Fatalf("interrupted commit: %v", err)
		}
		if after := capture(t, session); !reflect.DeepEqual(after, before) {
			t.Fatal("interrupted commit changed the certificate or a sibling")
		}
		if err := attempt(ctx, next); err != nil {
			t.Fatalf("exact retry: %v", err)
		}
		after := capture(t, session)
		if _, exists := after[prior]; exists {
			t.Fatal("takeover retained the committed certificate")
		}
		if len(after) != len(before) {
			t.Fatalf("takeover left %d candidates, want %d", len(after), len(before))
		}
		for id, candidate := range before {
			if id != prior && !reflect.DeepEqual(after[id], candidate) {
				t.Fatalf("takeover changed sibling candidate %s", id)
			}
		}
		for _, candidate := range after {
			if reflect.DeepEqual(candidate.Key, keyFor(target)) && candidate.Origin.Kind == semreg.OriginNativeObservation &&
				candidate.Value != nil && candidate.Value.Boolean != nil && !*candidate.Value.Boolean {
				return
			}
		}
		t.Fatal("takeover did not commit the native value")
	}

	t.Run("durable re-entry", func(t *testing.T) {
		// Copy the committed state before closing the live host so recovery
		// sees the journal as it would after a process loss.
		reopenedDir := t.TempDir()
		err := copyTakeoverState(installation.StateDir, reopenedDir)
		if err != nil {
			t.Fatal(err)
		}
		reopenedInstallation := installation
		reopenedInstallation.StateDir = reopenedDir
		reentered := &takeoverHost{}
		reopened, err := runtime.OpenHost(ctx, reopenedInstallation, runtime.HostOptions{}, reentered)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = reopened.Close(ctx) })
		if err := reopened.Start(ctx); err != nil {
			t.Fatal(err)
		}
		if err := reopened.WaitInitial(ctx); err != nil {
			t.Fatal(err)
		}
		if reentered.session == nil {
			t.Fatal("reopened host did not start the replay driver")
		}
		stamp, err := reentered.session.Prepare(nil)
		if err != nil {
			t.Fatal(err)
		}
		if stamp.SourceEpochID == initial.SourceEpochID {
			t.Fatal("expected a new owner epoch after reopening")
		}
		recovered := capture(t, reentered.session)
		if len(recovered) != len(before) {
			t.Fatalf("reopened host restored %d candidates, want %d", len(recovered), len(before))
		}
		for id, candidate := range before {
			if actual, ok := recovered[id]; !ok || !reflect.DeepEqual(actual.Key, candidate.Key) {
				t.Fatalf("reopened host did not restore candidate %s on its original key", id)
			}
		}
		takeOver(t, reentered.session)
	})
	t.Run("same epoch", func(t *testing.T) { takeOver(t, h.session) })
}

func copyTakeoverState(source, destination string) error {
	return filepath.Walk(source, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(source, path)
		if err != nil {
			return err
		}
		target := filepath.Join(destination, relative)
		if info.IsDir() {
			return os.MkdirAll(target, 0700)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, 0600)
	})
}

func prepareNativeAccuracy(prepare func(func(*semreg.PublicationBatch)) (semreg.PublicationBatch, error),
	previous semreg.SourceDescriptor, target Target, key semreg.FactKey) (semreg.PublicationBatch, error) {
	return prepare(func(b *semreg.PublicationBatch) {
		binding := semreg.NativeBindingID("binding:replay")
		ev := []semreg.EvidenceRef{replayEvidence()}
		if b.SourceEpochID != previous.SourceEpochID {
			source := previous
			source.SourceID, source.SourceEpochID = b.SourceID, b.SourceEpochID
			source.StartedAt, source.Revision = b.ObservedAt, b.Sequence
			b.SourceUpserts = []semreg.SourceDescriptor{source}
		}
		b.BindingUpserts = []semreg.NativeBinding{{BindingID: binding, AssetID: b.AssetID, SourceID: b.SourceID,
			SourceEpochID: b.SourceEpochID, DriverGeneration: b.DriverGeneration, NativeResource: ev[0],
			State: semreg.BindingCurrent, Revision: b.Sequence}}
		b.IdentityLinkUpserts = []semreg.IdentityLink{{BindingID: binding, AssetID: b.AssetID, Resource: &target.Subject.ID,
			State: semreg.LinkQualified, Basis: ev, Revision: b.Sequence}}
		fact := *target.Template
		fact.CandidateID, fact.Key, fact.Revision = "candidate:device", key, b.Sequence
		value := false
		fact.Value = &semreg.Value{Kind: semreg.ValueBoolean, Boolean: &value}
		fact.Quality = semreg.Quality{Assertion: semreg.AssertionObserved, Qualification: semreg.QualificationQualified,
			Promotion: semreg.PromotionPromoted, Validity: semreg.ValidityGood, Availability: semreg.AvailabilityAvailable,
			Freshness: semreg.FreshnessFresh, Reasons: []semreg.DefinitionID{}}
		fact.SourceEpochID, fact.DriverGeneration, fact.BindingID = &b.SourceEpochID, &b.DriverGeneration, &binding
		fact.Evidence = ev
		fact.Origin = semreg.OriginRef{OriginID: "origin:device", Kind: semreg.OriginNativeObservation,
			Evidence: ev, SourceID: &b.SourceID, SourceEpochID: &b.SourceEpochID, BindingID: &binding}
		b.FactUpserts = []semreg.FactCandidate{fact}
	})
}

func TestCertificationTakeoverRetirementAuthority(t *testing.T) {
	ctx := context.Background()
	target := replayTarget()
	service, owner := replayOwner(t, target.Domain, true)
	initial := replayBatch(t, owner)
	slot := string(target.Subject.ID)
	ev := []semreg.EvidenceRef{replayEvidence()}
	initial.ResourceUpserts = []semreg.Resource{{ResourceID: target.Subject.ID, Kind: "resource.inverter",
		State: semreg.ResourceCurrent, Revision: initial.Sequence, Anchor: semreg.ResourceAnchor{
			Class: semreg.AnchorEquipment, Basis: semreg.AnchorOperatorSlot, Slot: &slot, Evidence: ev},
		Origin: semreg.OriginRef{OriginID: "origin:resource", Kind: semreg.OriginOperator, Evidence: ev}}}
	entry := replayReferences(t).Entries[0]
	tx, err := owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := stage(tx, &initial, []references.Entry{entry}, []Target{target}); err != nil {
		t.Fatal(err)
	}
	commitReplay(t, owner, initial, tx)
	key := statedFacts(target, *entry.StatedValue)[0].key
	element := driver.Element{Subject: target.Subject, Key: key}
	read := func() (runtime.View, int) {
		t.Helper()
		view, err := service.CaptureView(ctx, driver.Filter{Assets: []semreg.AssetID{initial.AssetID}})
		if err != nil {
			t.Fatal(err)
		}
		samples := 0
		for _, state := range service.Element(element, view).States {
			if state.Latest != nil {
				samples++
			}
		}
		return view, samples
	}
	before, samples := read()
	if samples != 1 {
		t.Fatalf("initial certification samples: %d", samples)
	}
	attempt := func(session *runtime.Session, batch semreg.PublicationBatch, commitCtx context.Context) error {
		t.Helper()
		tx, err := session.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Abort(ctx) }()
		if err := StageTakeover(ctx, tx, batch, session.Input); err != nil {
			t.Fatal(err)
		}
		if err := tx.Stage(batch); err != nil {
			t.Fatal(err)
		}
		return tx.Commit(commitCtx)
	}
	foreign, err := service.OpenSession(runtime.SessionSpec{Driver: "example-driver", Instance: "other-instance",
		Asset: initial.AssetID, Source: "source:other", Epoch: "epoch:other", Generation: "1",
		Validators: []semreg.PackValidator{pv.New()}, Graph: true})
	if err != nil {
		t.Fatal(err)
	}
	foreignBatch, err := prepareNativeAccuracy(foreign.Prepare, initial.SourceUpserts[0], target, key)
	if err != nil {
		t.Fatal(err)
	}
	err = attempt(foreign, foreignBatch, ctx)
	var refusal *semreg.Error
	if !errors.As(err, &refusal) || refusal.ID != semreg.InvalidValue || !strings.Contains(refusal.Detail, "issuing owner") {
		t.Fatalf("different instance sharing the asset: %v", err)
	}
	checkUnchanged := func() {
		t.Helper()
		after, samples := read()
		if !reflect.DeepEqual(after.Ref, before.Ref) || samples != 1 {
			t.Fatalf("rejected commit changed the cut or certification sample: %d samples", samples)
		}
	}
	checkUnchanged()
	replacement, err := prepareNativeAccuracy(owner.Prepare, initial.SourceUpserts[0], target, key)
	if err != nil {
		t.Fatal(err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := attempt(owner, replacement, cancelled); !errors.Is(err, context.Canceled) {
		t.Fatalf("interrupted commit: %v", err)
	}
	checkUnchanged()
	if err := attempt(owner, replacement, ctx); err != nil {
		t.Fatalf("exact retry: %v", err)
	}
	after, samples := read()
	if samples != 0 {
		t.Fatalf("retired sample still resolves: %d", samples)
	}
	for _, member := range after.Members {
		for _, fact := range member.Facts {
			if reflect.DeepEqual(fact.Key, key) {
				if len(fact.Candidates) != 1 || fact.Candidates[0].Origin.Kind != semreg.OriginNativeObservation {
					t.Fatalf("takeover candidates: %+v", fact.Candidates)
				}
				return
			}
		}
	}
	t.Fatal("replacement missing")
}

func TestFroniusFlavorlessCertificationGapsPublishNoValue(t *testing.T) {
	refs, err := references.Load()
	if err != nil {
		t.Fatal(err)
	}
	query := references.Query{Driver: "sunspec-fronius-pv", Vendor: "Fronius", Model: "Symo GEN24 10.0", Firmware: "synthetic-next"}
	matches := refs.Lookup(query)
	if len(matches) != 2 {
		t.Fatalf("expected both certification gaps, got %+v", matches)
	}
	for _, firmware := range []string{"", "different-build"} {
		other := query
		other.Firmware = firmware
		if got := refs.Lookup(other); !reflect.DeepEqual(got, matches) {
			t.Fatalf("firmware %q changed gaps: %+v", firmware, got)
		}
		for _, match := range matches {
			if !applies(match.Entry, other) {
				t.Fatalf("firmware %q excluded a gap with an unstated scope", firmware)
			}
		}
	}
	target := replayTarget()
	target.Device = query
	var entries []references.Entry
	for _, match := range matches {
		if match.Coverage != references.NotStated || match.Entry.Category != references.CategoryGap ||
			match.Entry.StatedValue != nil || !applies(match.Entry, query) {
			t.Fatalf("expected an applicable gap with no stated firmware or value, got %+v", match)
		}
		entries = append(entries, match.Entry)
	}
	checkReplay(t, target, entries, 0)
	for name, other := range map[string]references.Query{
		"driver": {Driver: "other-driver", Vendor: query.Vendor, Model: query.Model, Firmware: query.Firmware},
		"vendor": {Driver: query.Driver, Vendor: "Other Vendor", Model: query.Model, Firmware: query.Firmware},
		"model":  {Driver: query.Driver, Vendor: query.Vendor, Model: "Other Model", Firmware: query.Firmware},
		"flavor": {Driver: query.Driver, Vendor: query.Vendor, Model: query.Model, Firmware: query.Firmware, Flavor: "other-profile"},
	} {
		t.Run(name, func(t *testing.T) {
			if got := refs.Lookup(other); len(got) != 0 {
				t.Fatalf("unexpected match %+v", got)
			}
			for _, entry := range entries {
				if applies(entry, other) {
					t.Fatalf("unexpected applicability for %+v", other)
				}
			}
		})
	}
}
