package driver

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-modbusreg/huawei"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func TestManagedDonglePublishesQualifiedChildThroughTCP(t *testing.T) {
	ctx := managedStepContext(t)
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	transport, err := json.Marshal(tcpOperand{Endpoint: "tcp://" + listener.Addr().String(), DialTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	cfg := dongleReplayConfig(transport)
	factory := new(Factory)
	plans, err := factory.Plan(cfg)
	if err != nil {
		t.Fatal(err)
	}
	instance, err := factory.Construct(ctx, plans[0])
	if err != nil {
		t.Fatal(err)
	}
	provider, err := newDongleReplayProvider()
	if err != nil {
		t.Fatal(err)
	}
	instance.(*huaweiInstance).provider = provider
	defer instance.Stop(context.Background())
	replay := dongleChildReplay(t)
	served := make(chan error, 1)
	go func() {
		peer, err := listener.Accept()
		if err != nil {
			served <- err
			return
		}
		defer func() { _ = peer.Close() }()
		served <- serveHuaweiExchanges(peer, replay)
	}()
	session := &recordingTCPTestSession{
		growattTestSession: growattTestSession{instance: "dongle-east", members: map[string]semdriver.NativeReader{}},
		methods:            map[semdriver.MemberID]semdriver.NativeMethod{},
	}
	if err := instance.Start(ctx, session); err != nil {
		select {
		case wire := <-served:
			t.Fatalf("factory start: %v, wire replay: %v", err, wire)
		default:
			t.Fatal(err)
		}
	}
	raw, err := session.members["read-cycle:last-cycle"](ctx)
	if err != nil {
		t.Fatal(err)
	}
	var cycle huawei.ProviderCycle
	if err := json.Unmarshal(raw, &cycle); err != nil {
		t.Fatal(err)
	}
	if cycle.Outcome != huawei.ProviderCycleComplete || len(cycle.Children) != 1 || cycle.Children[0].Evidence != huawei.ProviderEvidenceCurrent {
		select {
		case wire := <-served:
			t.Fatalf("unqualified dongle cycle: %s (%s), wire replay: %v", cycle.Outcome, cycle.Reason, wire)
		default:
			t.Fatalf("unqualified dongle cycle: %s (%s), children %d, attempts %d", cycle.Outcome, cycle.Reason, len(cycle.Children), len(cycle.Exchanges))
		}
	}
	select {
	case err := <-served:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	requireDongleNameplate(t, session.batches, "8800")
	if !hasDongleFact(session.batches, "pv.system.active_power") || !hasDongleFact(session.batches, "pv.ac.aggregate_active_power") || !hasDongleFact(session.batches, "storage.state.soc") {
		t.Fatalf("qualified dongle replay did not publish plant power, inverter power, and storage SOC: %d batches", len(session.batches))
	}
}

func dongleReplayConfig(transport json.RawMessage) semdriver.Config {
	return semdriver.Config{Instance: "dongle-east", Enabled: true, Transport: transport, Options: json.RawMessage(`{
  "label":"dongle-east","family":"huawei.sdongle","units":[1],
  "pv":{"system":"solar-east","freshness":{"policy_id":"test.solar","version":"1.0.0","fresh_for_ns":"60000000000","retain_for_ns":"120000000000","max_wall_uncertainty_ns":"0"}},
  "huawei_storage":{"system":"storage-east","batteries":[{"unit":1,"battery":"battery-east"}],"freshness":{"policy_id":"test.storage","version":"1.0.0","fresh_for_ns":"60000000000","retain_for_ns":"120000000000","max_wall_uncertainty_ns":"0"}}
 }`)}
}

func newDongleReplayProvider() (*huawei.SDongleReadOnlyProvider, error) {
	// Use the owning provider's clock port so the replay exercises each
	// five-second pacing boundary without waiting on the wall clock.
	now := time.Now()
	return huawei.NewSDongleReadOnlyProvider(huawei.ProviderConfig{
		Source: "dongle-east", AllowedUnits: []uint8{1},
		Clock: func() time.Time { return now },
		Wait:  func(ctx context.Context, gap time.Duration) error { now = now.Add(gap); return ctx.Err() },
	})
}

func hasDongleFact(batches []semreg.PublicationBatch, id semreg.DefinitionID) bool {
	for _, batch := range batches {
		for _, fact := range batch.FactUpserts {
			if fact.Key.FactID == id && fact.Value != nil {
				return true
			}
		}
	}
	return false
}

// requireDongleNameplate checks the nameplate of the one inverter in watts.
func requireDongleNameplate(t *testing.T, batches []semreg.PublicationBatch, watts string) {
	t.Helper()
	found := 0
	for _, batch := range batches {
		for _, fact := range batch.FactUpserts {
			if fact.Key.FactID != "pv.nameplate.production_nominal_maximum" {
				continue
			}
			quantity := fact.Value.Quantity
			got := quantity.Number.Coefficient + strings.Repeat("0", int(quantity.Number.Exponent10))
			if quantity.Unit != "unit.watt" || got != watts {
				t.Fatalf("nameplate %s %s, want %s unit.watt", got, quantity.Unit, watts)
			}
			found++
		}
	}
	if found != 1 {
		t.Fatalf("%d nameplate facts, want one", found)
	}
}

func dongleChildReplay(t *testing.T) []huaweiExchange {
	t.Helper()
	const gateway = 100
	const child = 1
	const model = "SUN2000-8KTL-M1"
	basic := dongleReplayPage(1, 1, dongleIdentityObject(0, "Huawei"), dongleIdentityObject(1, "SUN2000"), dongleIdentityObject(2, "synthetic"))
	entry := "1=" + model + ";2=synthetic;3=synthetic;4=synthetic;5=1;6=0.0;8=SUN2000"
	extended := dongleReplayPage(3, 3, []byte{0x87, 1, 1}, dongleIdentityObject(0x88, entry))
	script := []huaweiExchange{
		dongleWords(gateway, 37410, 4, 0, 7),
		{gateway, []byte{0x2b, 0x0e, 1, 0}, []byte{0xab, 1}},
		dongleWords(gateway, 37411, 0),
		dongleWords(gateway, 30068, 50, 0),
		dongleWords(gateway, 37429, 10),
		dongleText(gateway, 30050, "V100R022C10SPC001"),
		dongleText(child, 30000, model),
		{child, []byte{0x2b, 0x0e, 1, 0}, basic},
		{child, []byte{0x2b, 0x0e, 3, 0x87}, extended},
		dongleWords(gateway, 37410, 4, 0, 7),
		dongleWords(gateway, 37498, 0, 100, 0, 200, 0, 300, 0, 400),
		dongleWords(gateway, 37516, 0, 500),
		dongleWords(child, 30070, 428),
		dongleText(child, 30050, "V100R001C00SPC100"),
		dongleText(child, 30035, "V100R001C00SPC100"),
		// The maximum active power, 8.8 kW, and the rated power, 8 kW.
		dongleWords(child, 30075, 0, 8800),
		dongleWords(child, 30073, 0, 8000),
	}
	profiles := huawei.SUN2000MonitoringProfiles()
	for _, profile := range profiles {
		if profile.ID() != huawei.SUN2000M1MonitoringProfileID {
			continue
		}
		for _, step := range profile.Plan(child) {
			script = append(script, dongleWords(child, step.Offset, make([]uint16, step.Quantity)...))
		}
	}
	profilesWithBattery, err := huawei.CatalogMonitoringProfiles()
	if err != nil {
		t.Fatal(err)
	}
	for _, profile := range profilesWithBattery {
		if profile.Card() != "MA-C00" {
			continue
		}
		for _, step := range profile.Plan(child) {
			if step.Offset >= 37000 && step.Offset <= 38463 {
				words := make([]uint16, step.Quantity)
				if step.Offset == 37000 {
					words[0], words[3], words[4] = 2, 5120, 600
				}
				script = append(script, dongleWords(child, step.Offset, words...))
			}
		}
	}
	script = append(script, dongleWords(child, 37100, 0), dongleWords(child, 37101, make([]uint16, 24)...),
		dongleWords(child, 37125, 0), dongleWords(child, 37126, make([]uint16, 13)...))
	return script
}

func dongleWords(unit byte, offset uint16, words ...uint16) huaweiExchange {
	var payload []byte
	for _, word := range words {
		payload = binary.BigEndian.AppendUint16(payload, word)
	}
	reply := huaweiReadReplay(offset, payload)
	reply.unit = unit
	return reply
}

func dongleText(unit byte, offset uint16, value string) huaweiExchange {
	payload := make([]byte, 30)
	copy(payload, value)
	reply := huaweiReadReplay(offset, payload)
	reply.unit = unit
	return reply
}

func dongleIdentityObject(id byte, value string) []byte {
	return append([]byte{id, byte(len(value))}, value...)
}

func dongleReplayPage(code, conformity byte, objects ...[]byte) []byte {
	payload := []byte{0x2b, 0x0e, code, conformity, 0, 0, byte(len(objects))}
	for _, object := range objects {
		payload = append(payload, object...)
	}
	return payload
}
