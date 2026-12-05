package driver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-modbus/session"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/evse/reader"
	"github.com/Project-Helianthus/helianthus-modbusreg/tesla"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func TestManagedLegacyOpensOnlyPassiveSourceAndRetainsUnboundHeartbeat(t *testing.T) {
	cfg := semdriver.Config{Instance: "legacy-east", Enabled: true,
		Transport: json.RawMessage(`{"serial_path":"/dev/synthetic-legacy"}`),
		Options:   json.RawMessage(`{"legacy_wall_connector":{"compatibility":"family_compatible"}}`)}
	factory := new(Factory)
	plans, err := factory.Plan(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	instance, err := factory.Construct(ctx, plans[0])
	if err != nil {
		t.Fatal(err)
	}
	source := &legacyTestSource{bytes: make(chan byte)}
	instance.(*legacyInstance).open = func(path string, baud uint32) (session.ByteSource, error) {
		if path != "/dev/synthetic-legacy" || baud != 9600 {
			t.Fatalf("passive open received %q at %d", path, baud)
		}
		return source, nil
	}
	host := &growattTestSession{instance: "legacy-east", members: map[string]semdriver.NativeReader{}}
	if err := instance.Start(ctx, host); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { instance.Stop(ctx) })
	wire, err := tesla.EncodeTeslaLegacyWallConnectorFrame(tesla.LegacyCommand{Prefix: 0xfd, Opcode: 0xe0}, []byte{0, 2, 0, 1, 9, 0x04, 0xb0, 0x02, 0x58, 0, 0})
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range append(bytes.Clone(wire), 0xc0) {
		select {
		case source.bytes <- b:
		case <-time.After(time.Second):
			t.Fatal("passive source did not consume the fixture")
		}
	}
	read := host.members["observer:heartbeats"]
	raw, err := read(ctx)
	var records map[string]legacyNativeRecord
	if err != nil || json.Unmarshal(raw, &records) != nil || records["responder"].Disposition != reader.LegacyUnattributed ||
		!bytes.Equal(records["responder"].Frame, wire) || host.committed {
		t.Fatalf("unbound responder = %s; published = %t; error = %v", raw, host.committed, err)
	}
	if report := instance.Stop(ctx); !report.Confirmed || !source.closed {
		t.Fatalf("stop = %+v, closed = %t", report, source.closed)
	}
}

type legacyTestSource struct {
	bytes  chan byte
	closed bool
}

func (s *legacyTestSource) ReceiveByte(ctx context.Context) (byte, error) {
	select {
	case b := <-s.bytes:
		return b, nil
	case <-ctx.Done():
		return 0, io.EOF
	}
}

func (s *legacyTestSource) Close() error {
	s.closed = true
	return nil
}

func TestManagedLegacyPublishesResponderAndWithdrawsOnlyTheMatchingConnector(t *testing.T) {
	cfg := semdriver.Config{Instance: "legacy-east", Enabled: true,
		Transport: json.RawMessage(`{"serial_path":"/dev/synthetic-legacy"}`),
		Options: json.RawMessage(`{"legacy_wall_connector":{"compatibility":"family_compatible",
			"binding":{"evse_id":"resource:legacy-evse","connector_id":"resource:legacy-connector","primary_id":1,"secondary_id":2},
			"freshness":{"policy_id":"evse.telemetry.fast.v1","version":"1.0.0","fresh_for_ns":"60000000000",
			"retain_for_ns":"300000000000","max_wall_uncertainty_ns":"0"}}}`)}
	factory := new(Factory)
	plans, err := factory.Plan(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	instance, err := factory.Construct(ctx, plans[0])
	if err != nil {
		t.Fatal(err)
	}
	source := &legacyTestSource{bytes: make(chan byte)}
	instance.(*legacyInstance).open = func(string, uint32) (session.ByteSource, error) { return source, nil }
	host := &boundLegacyTestSession{
		growattTestSession: growattTestSession{instance: "legacy-east", members: map[string]semdriver.NativeReader{}},
		batches:            make(chan semreg.PublicationBatch, 8),
	}
	if err := instance.Start(ctx, host); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { instance.Stop(context.Background()) })
	feedLegacyHeartbeat(t, ctx, source, 0xfd, 2, 1, 9)
	first := takeLegacyBatch(t, ctx, host)
	facts := map[semreg.DefinitionID]semreg.FactCandidate{}
	for _, fact := range first.FactUpserts {
		facts[fact.Key.FactID] = fact
	}
	charge, ok := facts["evse.status.charging"]
	allocation, actual := facts["evse.limit.allocated_current"], facts["evse.limit.actual_current"]
	if !ok || charge.Value.Symbol == nil || charge.Value.Symbol.Token != "evse.status.charging.charging" ||
		allocation.Value == nil || allocation.Value.Quantity.Number.Coefficient != "12" ||
		actual.Value == nil || actual.Value.Quantity.Number.Coefficient != "6" ||
		len(first.IdentityLinkUpserts) != 1 || *first.IdentityLinkUpserts[0].Resource != "resource:legacy-connector" {
		t.Fatalf("unexpected responder publication: %+v", facts)
	}
	feedLegacyHeartbeat(t, ctx, source, 0xfb, 1, 2, 9)
	feedLegacyHeartbeat(t, ctx, source, 0xfd, 3, 1, 5)
	select {
	case unexpected := <-host.batches:
		t.Fatalf("request or unbound responder changed publication: %+v", unexpected)
	default:
	}
	feedLegacyHeartbeat(t, ctx, source, 0xfd, 2, 1, 5)
	precharge := takeLegacyBatch(t, ctx, host)
	if len(precharge.FactWithdrawals) != 1 || precharge.FactWithdrawals[0] != charge.CandidateID {
		t.Fatalf("withdrawals = %v, want only %v", precharge.FactWithdrawals, charge.CandidateID)
	}
	read := host.members["observer:heartbeats"]
	raw, err := read(ctx)
	var records map[string]legacyNativeRecord
	if err != nil || json.Unmarshal(raw, &records) != nil || records["unattributed"].Disposition != reader.LegacyUnattributed ||
		records["initiator"].Direction != tesla.LegacyWallConnectorRequest || records["responder"].Direction != tesla.LegacyWallConnectorResponse {
		t.Fatalf("retained records = %s, error = %v", raw, err)
	}
}

func feedLegacyHeartbeat(t *testing.T, ctx context.Context, source *legacyTestSource, prefix, from, to, state byte) {
	t.Helper()
	wire, err := tesla.EncodeTeslaLegacyWallConnectorFrame(tesla.LegacyCommand{Prefix: prefix, Opcode: 0xe0}, []byte{0, from, 0, to, state, 0x04, 0xb0, 0x02, 0x58, 0, 0})
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range append(wire, 0xc0) {
		select {
		case source.bytes <- b:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
}

func takeLegacyBatch(t *testing.T, ctx context.Context, host *boundLegacyTestSession) semreg.PublicationBatch {
	t.Helper()
	select {
	case batch := <-host.batches:
		return batch
	case <-ctx.Done():
		reader := host.members["observer:publication"]
		status, _ := reader(context.Background())
		t.Fatalf("no publication: %s (%v)", status, ctx.Err())
		return semreg.PublicationBatch{}
	}
}

type boundLegacyTestSession struct {
	growattTestSession
	batches chan semreg.PublicationBatch
}

func (s *boundLegacyTestSession) SemanticInput() semdriver.SemanticInput { return s }
func (s *boundLegacyTestSession) Publisher() semdriver.Publisher         { return s }
func (s *boundLegacyTestSession) Begin(context.Context) (semdriver.PublicationTransaction, error) {
	return s, nil
}
func (*boundLegacyTestSession) Capture(_ context.Context, filter semdriver.Filter) (semdriver.SemanticCut, error) {
	if len(filter.Assets) != 1 {
		return semdriver.SemanticCut{}, errors.New("legacy publication requires one asset")
	}
	evse := semreg.ResourceID("resource:legacy-evse")
	return semdriver.SemanticCut{Snapshots: []semreg.Snapshot{{
		AssetID: filter.Assets[0], Resources: []semreg.Resource{
			{ResourceID: evse, Kind: "resource.evse", State: semreg.ResourceCurrent},
			{ResourceID: "resource:legacy-connector", Kind: "resource.connector", State: semreg.ResourceCurrent, Anchor: semreg.ResourceAnchor{Parent: &evse}},
		},
	}}}, nil
}
func (s *boundLegacyTestSession) Commit(ctx context.Context) error {
	select {
	case s.batches <- s.batch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
