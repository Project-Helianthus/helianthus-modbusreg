package replay

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-modbusreg/sunspec"
	sem "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/graph"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/packs/equipment"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/packs/infrastructure"
	pvpack "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/packs/pv"
)

// A refresh in which one value of an inverter is invalid beside a valid one:
// the valid power stays current with its new value, and the frequency the
// device no longer implements is not served as current. The inverter is a DER
// AC measurement (model 701), whose frequency is optional.
func TestSunSpecRefreshWithAnInvalidFrequencyBesideAValidPower(t *testing.T) {
	const base = 40000
	layouts, err := sunspec.NewStandardSunSpecDecoderRegistry(sunspec.ModelsRevisionV2)
	if err != nil {
		t.Fatal(err)
	}
	block := func(model, length uint16, values map[string][]uint16) []uint16 {
		words := make([]uint16, int(length)+2)
		words[0], words[1] = model, length
		for name, value := range values {
			point, _, ok := layouts.FixedPointLayout(sunspec.DecoderKey{ModelID: model, ModelLength: length, SchemaRevision: sunspec.ModelsRevisionV2}, fmt.Sprintf("sunspec.der.v2.%d.%s", model, name))
			if !ok || int(point.WordWidth) != len(value) {
				t.Fatalf("model %d point %s", model, name)
			}
			copy(words[point.WordOffset:], value)
		}
		return words
	}
	common := make([]uint16, 68)
	common[0], common[1], common[2], common[18], common[42], common[50], common[66] = 1, 66, 0x4100, 0x4200, 0x4300, 0x4400, 0x8000
	image := func(power uint16, frequency []uint16) []uint16 {
		words := append([]uint16{0x5375, 0x6e53}, common...)
		words = append(words, block(701, 153, map[string][]uint16{"ACType": {2}, "W": {power}, "W_SF": {0}, "Hz": frequency, "Hz_SF": {0}})...)
		return append(words, 0xffff, 0)
	}
	images := [][]uint16{image(2500, []uint16{0, 50}), image(2600, []uint16{0xffff, 0xffff})}
	var cycle int
	listener := replayTCP(t, func(peer net.Conn) error {
		for {
			header, pdu, err := readTCP(peer)
			if errors.Is(err, io.EOF) {
				return nil
			}
			if err != nil {
				return err
			}
			if len(pdu) != 5 || pdu[0] != 3 {
				return fmt.Errorf("unexpected SunSpec request %x", pdu)
			}
			offset, count := int(binary.BigEndian.Uint16(pdu[1:3])), int(binary.BigEndian.Uint16(pdu[3:5]))
			if offset == base {
				cycle++
			}
			words := images[max(0, min(cycle, len(images))-1)]
			if offset < base || offset-base+count > len(words) {
				return fmt.Errorf("unexpected SunSpec read %x", pdu)
			}
			reply := []byte{3, byte(2 * count)}
			for _, word := range words[offset-base:][:count] {
				reply = binary.BigEndian.AppendUint16(reply, word)
			}
			if err := replyTCP(peer, header, reply); err != nil {
				return err
			}
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	session, stop := startSunSpecReplay(t, ctx, tcpConfig(t, listener, "inverter", map[string]any{"family": "sunspec", "label": "inverter", "units": []int{1}, "sunspec_models": []int{1, 701},
		"pv": map[string]any{"system": "pv", "freshness": replayFreshness()}, "pacing": tcpPacing(time.Second)}), "epoch:refresh", 1, len(images))
	defer stop()

	upserts := func(batch sem.PublicationBatch, element sem.DefinitionID) []sem.FactCandidate {
		var out []sem.FactCandidate
		for _, fact := range batch.FactUpserts {
			if fact.Key.FactID == element {
				out = append(out, fact)
			}
		}
		return out
	}
	only := func(batch sem.PublicationBatch, element sem.DefinitionID) sem.FactCandidate {
		t.Helper()
		facts := upserts(batch, element)
		if len(facts) != 1 {
			t.Fatalf("%s: %d candidates", element, len(facts))
		}
		return facts[0]
	}
	first := session.batch(t, ctx, 0)
	frequency, power := only(first, "pv.ac.frequency"), only(first, "pv.ac.aggregate_active_power")
	second := session.batch(t, ctx, 1)
	refreshed := only(second, "pv.ac.aggregate_active_power")
	if refreshed.CandidateID != power.CandidateID || refreshed.Value.Quantity == nil || refreshed.Value.Quantity.Number.Coefficient != "26" ||
		refreshed.Quality.Validity != sem.ValidityGood || refreshed.Quality.Availability != sem.AvailabilityAvailable || refreshed.Quality.Freshness != sem.FreshnessFresh ||
		refreshed.Times.ReceivedAt == power.Times.ReceivedAt {
		t.Fatalf("the valid power did not stay current: %+v", refreshed)
	}
	// The refresh reissues nothing for the frequency, so the earlier candidate
	// keeps its first receipt and ages from it.
	if facts := upserts(second, "pv.ac.frequency"); len(facts) != 0 {
		t.Fatalf("the invalid frequency was published again: %+v", facts)
	}
	catalog, err := graph.Embedded()
	if err != nil {
		t.Fatal(err)
	}
	kernel, err := sem.NewGraphPublicationKernel(first.AssetID, catalog, pvpack.New(), infrastructure.New(), equipment.New())
	if err != nil {
		t.Fatal(err)
	}
	var snapshot sem.Snapshot
	for _, batch := range []sem.PublicationBatch{first, second} {
		// The replay session stages only what the driver sets; the kernel also
		// requires the contract, an identifier and every collection.
		batch.Contract, batch.BatchID = sem.ContractKernelV1, sem.BatchID("batch:refresh-"+string(batch.Sequence))
		fields := reflect.ValueOf(&batch).Elem()
		for i := range fields.NumField() {
			if f := fields.Field(i); f.Kind() == reflect.Slice && f.IsNil() && fields.Type().Field(i).Tag.Get("json") != "" {
				f.Set(reflect.MakeSlice(f.Type(), 0, 0))
			}
		}
		if batch.BatchDigest, err = batch.ComputedDigest(); err != nil {
			t.Fatal(err)
		}
		if snapshot, _, err = kernel.Apply(batch, only(batch, "pv.ac.aggregate_active_power").Times.ReceiptMonotonic); err != nil {
			t.Fatal(err)
		}
	}
	// One freshness window after the first receipt, less a nanosecond, after
	// the second one.
	at := refreshed.Times.ReceivedAt
	monotonic := refreshed.Times.ReceiptMonotonic
	window, err := strconv.ParseInt(string(refreshed.FreshnessPolicy.FreshForNS), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	wall, err := strconv.ParseInt(string(at.UnixNanoseconds), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	ticks, err := strconv.ParseInt(string(monotonic.Nanoseconds), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	at.UnixNanoseconds = sem.Int64(strconv.FormatInt(wall+window-1, 10))
	monotonic.Nanoseconds = sem.Uint64(strconv.FormatInt(ticks+window-1, 10))
	view, err := sem.EvaluateSnapshot(snapshot, sem.EvaluationContext{EvaluatedAt: at, EvaluateMonotonic: monotonic})
	if err != nil {
		t.Fatal(err)
	}
	served := map[sem.CandidateID]sem.Freshness{}
	for _, fact := range view.Facts {
		served[fact.CandidateID] = fact.Freshness
	}
	if served[power.CandidateID] != sem.FreshnessFresh || served[frequency.CandidateID] == sem.FreshnessFresh {
		t.Fatalf("power %q, frequency %q", served[power.CandidateID], served[frequency.CandidateID])
	}
}
