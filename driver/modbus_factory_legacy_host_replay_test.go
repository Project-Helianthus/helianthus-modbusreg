package driver

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-modbus/session"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/evse/reader"
	"github.com/Project-Helianthus/helianthus-modbusreg/tesla"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/life"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/tree"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func TestManagedLegacyHostRetainsPassiveResponderWithoutBinding(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	cfg := semdriver.Config{Instance: "legacy-east", Enabled: true,
		Transport: json.RawMessage(`{"serial_path":"/dev/synthetic-legacy"}`),
		Options:   json.RawMessage(`{"legacy_wall_connector":{"compatibility":"family_compatible"}}`)}
	source := &legacyTestSource{bytes: make(chan byte)}
	factory := legacyHostReplayFactory{Factory: new(Factory), source: source, started: make(chan semdriver.Session, 1)}
	host, err := runtime.OpenHost(ctx, life.Installation{
		Key: "installation.test", Bridge: "bridge.test", StateDir: t.TempDir(),
		Instances: []life.InstanceConfig{{Driver: modbusKind, Instance: "legacy-east", Enabled: true, Config: cfg}},
	}, runtime.HostOptions{}, factory)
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
	if err := host.WaitInitial(ctx); err != nil {
		t.Fatal(err)
	}

	body := []byte{0, 2, 0, 1, 9, 0x04, 0xb0, 0x02, 0x58, 0, 0}
	frame, err := tesla.EncodeTeslaLegacyWallConnectorFrame(tesla.LegacyCommand{Prefix: 0xfd, Opcode: 0xe0}, body)
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range append(bytes.Clone(frame), 0xc0) {
		select {
		case source.bytes <- b:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	waitLegacyHostResponder(t, ctx, host, frame)
	select {
	case started := <-factory.started:
		cut, err := started.SemanticInput().Capture(ctx, semdriver.Filter{})
		if err != nil {
			t.Fatal(err)
		}
		for _, snapshot := range cut.Snapshots {
			if len(snapshot.Facts) != 0 || len(snapshot.IdentityLinks) != 0 {
				t.Fatalf("unbound observation published semantic evidence: %+v", snapshot)
			}
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

type legacyHostReplayFactory struct {
	*Factory
	source  *legacyTestSource
	started chan semdriver.Session
}

func (f legacyHostReplayFactory) Construct(ctx context.Context, plan semdriver.InstancePlan) (semdriver.Instance, error) {
	instance, err := f.Factory.Construct(ctx, plan)
	if err != nil {
		return nil, err
	}
	legacy, ok := instance.(*legacyInstance)
	if !ok {
		return nil, fmt.Errorf("legacy configuration constructed %T", instance)
	}
	legacy.open = func(path string, baud uint32) (session.ByteSource, error) {
		if path != "/dev/synthetic-legacy" || baud != 9600 {
			return nil, fmt.Errorf("unexpected passive transport %q at %d baud", path, baud)
		}
		return f.source, nil
	}
	return legacyHostReplayInstance{legacyInstance: legacy, started: f.started}, nil
}

type legacyHostReplayInstance struct {
	*legacyInstance
	started chan semdriver.Session
}

func (i legacyHostReplayInstance) Start(ctx context.Context, session semdriver.Session) error {
	if err := i.legacyInstance.Start(ctx, session); err != nil {
		return err
	}
	i.started <- session
	return nil
}

func waitLegacyHostResponder(t *testing.T, ctx context.Context, host *runtime.Runtime, frame []byte) {
	t.Helper()
	poll := time.NewTicker(5 * time.Millisecond)
	defer poll.Stop()
	for {
		cut, err := host.Cut(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if readLegacyHostResponder(t, ctx, cut, frame) {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-poll.C:
		}
	}
}

func readLegacyHostResponder(t *testing.T, ctx context.Context, cut *runtime.HostCut, frame []byte) bool {
	t.Helper()
	defer func() {
		if err := cut.Close(); err != nil {
			t.Error(err)
		}
	}()
	root := cut.InstallationRoot()
	path, err := tree.ParseNodePath("/" + string(root.ID))
	if err != nil {
		t.Fatal(err)
	}
	path.Driver, path.Instance, path.Transport = modbusKind, "legacy-east", "observer"
	entries, err := cut.List(ctx, semdriver.NodeRef{Bridge: root.Bridge, ID: path.NodeID()}, tree.Page{Size: 8})
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries.Entries {
		if entry.Local != "heartbeats" {
			continue
		}
		if entry.Mode != "read" || entry.Scope != "diagnostic" || entry.Withdrawn {
			t.Fatalf("heartbeat member = %+v", entry)
		}
		value, err := cut.Read(ctx, tree.AttrRef(entry.Ref), tree.ReadOptions{})
		if err != nil {
			t.Fatal(err)
		}
		var records map[string]legacyNativeRecord
		if err := json.Unmarshal(value.Encoded, &records); err != nil {
			t.Fatalf("heartbeat member %s: %v", value.Encoded, err)
		}
		if len(records) == 0 {
			return false
		}
		got := records["responder"]
		if len(records) != 1 || !bytes.Equal(got.Frame, frame) || got.Direction != tesla.LegacyWallConnectorResponse ||
			got.Disposition != reader.LegacyUnattributed || got.SourceID == nil || *got.SourceID != 2 ||
			got.DestinationID == nil || *got.DestinationID != 1 {
			t.Fatalf("unexpected native responder: %+v", records)
		}
		return true
	}
	t.Fatal("host did not register the heartbeat member")
	return false
}
