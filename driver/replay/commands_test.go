package replay

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-modbusreg/huawei"
	"github.com/Project-Helianthus/helianthus-modbusreg/internal/sunspecfixture"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/operation"
)

const limitWriteOffset = 40074

func TestManagedSunSpecLimitRequiresAcceptedRequestAndReadback(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)

	fixture := limitCommandImage(t)
	events := make(chan limitWireEvent, 32)
	failure := make(chan error, 1)
	go func() {
		peer, err := listener.Accept()
		if err != nil {
			failure <- err
			return
		}
		defer func() { _ = peer.Close() }()
		failure <- serveLimitCommand(peer, fixture, map[int]int{limitWriteOffset: 5}, events)
	}()
	config := sunSpecReplayConfig(t, listener, 1, time.Hour)
	session := startManagedFeed(t, ctx, config)

	select {
	case err := <-failure:
		t.Fatalf("command replay setup: %v", err)
	default:
	}
	refused := invokeLimitCommand(t, ctx, session, "pv.operation.set_active_power_limit", semreg.Decimal{Coefficient: "9", Exponent10: 3})
	if refused.Delivery != operation.DeliveryNotSent {
		t.Fatalf("9000 W exceeded source maximum: former delivery was %+v", refused)
	}
	applied := invokeLimitCommand(t, ctx, session, "pv.operation.set_active_power_limit", semreg.Decimal{Coefficient: "4", Exponent10: 3})
	if applied.Status != "readback_confirmed" || applied.KernelOutcome != operation.OutcomeApplied {
		t.Fatalf("4000 W limit lacks native readback: %+v", applied)
	}
	var writes, readbacks [][]uint16
	for len(events) > 0 {
		event := <-events
		if event.write {
			writes = append(writes, event.words)
		} else {
			readbacks = append(readbacks, event.words)
		}
	}
	// Model 121 advertises 8000 W. At the Model 123 scale of -1, 50.0%
	// is word 500. The command keeps window, reversion and ramp unchanged.
	want := []uint16{500, 7, 300, 11, 1}
	if len(writes) != 1 || !slices.Equal(writes[0], want) {
		t.Fatalf("limit writes = %v, want exactly one %v at %d", writes, want, limitWriteOffset)
	}
	if len(readbacks) == 0 || !slices.Equal(readbacks[len(readbacks)-1], want) {
		t.Fatalf("limit readbacks = %v, want final %v", readbacks, want)
	}
	select {
	case err := <-failure:
		t.Fatalf("command replay stopped early: %v", err)
	default:
	}
}

func limitCommandImage(t *testing.T) []uint16 {
	t.Helper()
	registry := sunspecfixture.Registry(t)
	words := []uint16{0x5375, 0x6e53}
	words = append(words, sunspecfixture.CommonWords(t, registry, "Synthetic maker", "Limit replay", "Fixture")...)
	words = append(words, sunspecfixture.ModelWords(t, registry, 123, 24, map[string][]uint16{
		"WMaxLimPct": {750}, "WMaxLimPct_WinTms": {7}, "WMaxLimPct_RvrtTms": {300},
		"WMaxLimPct_RmpTms": {11}, "WMaxLim_Ena": {0}, "WMaxLimPct_SF": {0xffff},
	})...)
	words = append(words, sunspecfixture.InverterWords(t, registry, 103, map[string][]uint16{"W": {2500}})...)
	words = append(words, sunspecfixture.ModelWords(t, registry, 121, 30, map[string][]uint16{"WMax": {8000}})...)
	return append(words, 0xffff, 0)
}

func invokeLimitCommand(t *testing.T, ctx context.Context, session semdriver.Session, operationID semreg.DefinitionID, number semreg.Decimal) semdriver.OperationResult {
	t.Helper()
	cut, err := session.SemanticInput().Capture(ctx, semdriver.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	for _, route := range cut.SettingRoutes {
		if route.Operation.ID != operationID {
			continue
		}
		for _, snapshot := range cut.Snapshots {
			for _, capability := range snapshot.Capabilities {
				if capability.InstanceID != route.Route.CapabilityInstance {
					continue
				}
				arg := semreg.TypedField{ID: route.For.Key.FactID, Value: semreg.Value{
					Kind: semreg.ValueQuantity, Quantity: &semreg.Quantity{Number: number, Unit: "unit.watt"},
				}}
				result, err := session.ScopedOperations().Invoke(ctx, semdriver.OperationRequest{
					AssetID: snapshot.AssetID, BindingID: route.Route.BindingID, CapabilityInstanceID: capability.InstanceID,
					Operation: route.Operation, Arguments: []semreg.TypedField{arg}, Preconditions: []operation.Precondition{},
					Timeout: time.Minute, ExpectedSemanticRevision: snapshot.Revisions.Semantic,
					ExpectedCapabilityRevision: snapshot.Revisions.Capabilities, ExpectedCapabilityInstanceRevision: capability.Revision,
					ExpectedDriverGeneration: route.Route.DriverGeneration, ExpectedSourceEpochID: route.Route.SourceEpochID,
				})
				if err != nil {
					t.Fatal(err)
				}
				return result
			}
		}
	}
	t.Fatalf("managed host omitted the %s limit route", operationID)
	return semdriver.OperationResult{}
}

type limitWireEvent struct {
	write   bool
	address int
	words   []uint16
}

func serveLimitCommand(peer net.Conn, image []uint16, ranges map[int]int, events chan<- limitWireEvent) error {
	header := make([]byte, 7)
	for {
		if _, err := io.ReadFull(peer, header); err != nil {
			return err
		}
		length := int(binary.BigEndian.Uint16(header[4:6])) - 1
		if header[6] != 1 || length < 5 || length > 253 {
			return fmt.Errorf("invalid limit request header %x", header)
		}
		request := make([]byte, length)
		if _, err := io.ReadFull(peer, request); err != nil {
			return err
		}
		response, err := applyLimitRequest(request, image, ranges, events)
		if err != nil {
			return err
		}
		binary.BigEndian.PutUint16(header[4:6], uint16(1+len(response)))
		if _, err := peer.Write(append(header, response...)); err != nil {
			return err
		}
	}
}

func applyLimitRequest(request []byte, image []uint16, ranges map[int]int, events chan<- limitWireEvent) ([]byte, error) {
	address := int(binary.BigEndian.Uint16(request[1:3]))
	quantity := int(binary.BigEndian.Uint16(request[3:5]))
	first, end := address-40000, address-40000+quantity
	if first < 0 || quantity == 0 || end > len(image) {
		return nil, fmt.Errorf("outside simulated chain: address %d quantity %d", address, quantity)
	}
	switch request[0] {
	case 3:
		if len(request) != 5 || quantity > 125 {
			return nil, fmt.Errorf("invalid limit read %x", request)
		}
		for target, width := range ranges {
			offset := target - 40000
			if first <= offset && offset+width <= end {
				events <- limitWireEvent{address: target, words: slices.Clone(image[offset : offset+width])}
			}
		}
		response := []byte{3, byte(2 * quantity)}
		for _, word := range image[first:end] {
			response = binary.BigEndian.AppendUint16(response, word)
		}
		return response, nil
	case 16:
		if quantity != ranges[address] || len(request) != 6+2*quantity || int(request[5]) != 2*quantity {
			return nil, fmt.Errorf("unexpected limit write %x", request)
		}
		for index := range image[first:end] {
			image[first+index] = binary.BigEndian.Uint16(request[6+2*index:])
		}
		events <- limitWireEvent{write: true, address: address, words: slices.Clone(image[first:end])}
		return request[:5], nil
	default:
		return nil, fmt.Errorf("unsupported limit function %d", request[0])
	}
}

func TestManagedSunSpecStorageLimitsRequireRateAndModeReadback(t *testing.T) {
	const (
		mode    = 40074
		outRate = 40081
		inRate  = 40082
	)
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)

	registry := sunspecfixture.Registry(t)
	image := []uint16{0x5375, 0x6e53}
	image = append(image, sunspecfixture.CommonWords(t, registry, "Synthetic maker", "Storage limits", "Fixture")...)
	image = append(image, sunspecfixture.ModelWords(t, registry, 124, 24, map[string][]uint16{
		"WChaMax": {8000}, "WChaGra": {1}, "WDisChaGra": {1}, "StorCtl_Mod": {0},
		"VAChaMax": {1}, "ChaState": {7500}, "ChaState_SF": {0xfffe}, "InBatV": {5120}, "InBatV_SF": {0xffff},
		"ChaSt": {1}, "OutWRte": {111}, "InWRte": {222}, "InOutWRte_WinTms": {5},
		"InOutWRte_RvrtTms": {6}, "InOutWRte_RmpTms": {7}, "InOutWRte_SF": {0xffff},
	})...)
	image = append(image, 0xffff, 0)
	events := make(chan limitWireEvent, 64)
	failure := make(chan error, 1)
	go func() {
		peer, err := listener.Accept()
		if err != nil {
			failure <- err
			return
		}
		defer func() { _ = peer.Close() }()
		failure <- serveLimitCommand(peer, image, map[int]int{mode: 1, outRate: 1, inRate: 1}, events)
	}()
	config := sunSpecReplayConfig(t, listener, 1, time.Hour)
	config.Instance = "storage-limits"
	config.Options = json.RawMessage(`{
		"label":"Storage","family":"sunspec","units":[1],
		"pacing":{"cycle":3600000000000,"backoff_floor":1000000000,"backoff_ceiling":30000000000},
		"storage":{"battery":"battery-east","segments":[{"position":1,"pack":"pack-east"}],
		  "freshness":{"policy_id":"test.storage","version":"1.0.0","fresh_for_ns":"60000000000",
		    "retain_for_ns":"120000000000","max_wall_uncertainty_ns":"0"}}
	}`)
	session := startManagedFeed(t, ctx, config)

	for _, item := range []struct {
		operation semreg.DefinitionID
		rate      int
		mode      uint16
	}{
		{"storage.operation.set_charge_limit", inRate, 1},
		{"storage.operation.set_discharge_limit", outRate, 3},
	} {
		refused := invokeLimitCommand(t, ctx, session, item.operation, semreg.Decimal{Coefficient: "-4", Exponent10: 3})
		if refused.Delivery != operation.DeliveryNotSent {
			t.Fatalf("%s negative value delivery: %+v", item.operation, refused)
		}
		applied := invokeLimitCommand(t, ctx, session, item.operation, semreg.Decimal{Coefficient: "4", Exponent10: 3})
		if applied.Status != "readback_confirmed" || applied.KernelOutcome != operation.OutcomeApplied {
			t.Fatalf("%s: %+v", item.operation, applied)
		}
		verifyStorageLimitWire(t, events, item.rate, mode, item.mode)
	}
	select {
	case err := <-failure:
		t.Fatalf("storage replay stopped early: %v", err)
	default:
	}
}

func verifyStorageLimitWire(t *testing.T, events <-chan limitWireEvent, rate, mode int, expectedMode uint16) {
	t.Helper()
	var writes [][2]int
	lastRead := make(map[int]uint16)
	for len(events) > 0 {
		event := <-events
		if event.write {
			writes = append(writes, [2]int{event.address, int(event.words[0])})
		} else {
			lastRead[event.address] = event.words[0]
		}
	}
	// 4000 W of the Model 124 maximum of 8000 W is 50.0% at scale -1.
	want := [][2]int{{rate, 500}, {mode, int(expectedMode)}}
	if !slices.Equal(writes, want) || lastRead[rate] != 500 || lastRead[mode] != expectedMode {
		t.Fatalf("storage writes = %v, want %v; final readbacks = %v", writes, want, lastRead)
	}
}

func TestManagedSmartLoggerLimitsUseQualifiedChild(t *testing.T) {
	reply := smartLoggerLimitIdentification(t)
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)

	// These are the FC16 requests for the qualified unit 1 M3 profile at
	// 4500 W. The logger's routed write and re-read keep the child unit.
	writes := []string{"109cbe00020400001194", "10b9370001020006", "10b93800020400001194"}
	server := &smartLoggerLimitPeer{reply: reply, expected: writes}
	served := make(chan error, 1)
	go func() {
		peer, err := listener.Accept()
		if err != nil {
			served <- err
			return
		}
		defer func() { _ = peer.Close() }()
		served <- server.serve(peer)
	}()

	config := sunSpecReplayConfig(t, listener, 1, time.Hour)
	config.Instance = "logger-limits"
	config.Options = json.RawMessage(`{
		"label":"alpha","family":"huawei.smartlogger","units":[1],
		"pacing":{"cycle":3600000000000,"backoff_floor":1000000000,"backoff_ceiling":30000000000},
		"pv":{"system":"solar-east","freshness":{"policy_id":"test.solar","version":"1.0.0",
		   "fresh_for_ns":"60000000000","retain_for_ns":"120000000000","max_wall_uncertainty_ns":"0"}}
	}`)
	session := startManagedFeed(t, ctx, config)
	for _, id := range []semreg.DefinitionID{"pv.operation.set_active_power_limit", "pv.operation.set_export_limit"} {
		refused := invokeLimitCommand(t, ctx, session, id, semreg.Decimal{Coefficient: "5", Exponent10: 9})
		if refused.Delivery != operation.DeliveryNotSent {
			t.Fatalf("%s overflow reached delivery: %+v", id, refused)
		}
		result := invokeLimitCommand(t, ctx, session, id, semreg.Decimal{Coefficient: "45", Exponent10: 2})
		if result.KernelOutcome != operation.OutcomeApplied {
			t.Fatalf("%s did not confirm the requested power: %+v", id, result)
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
}

// The startup exchanges are the existing sanitized MM07 donor. The limit
// requests and replacement readbacks are synthetic companion exchanges.
func smartLoggerLimitIdentification(t *testing.T) map[string]string {
	t.Helper()
	raw, err := os.ReadFile("testdata/logger-tcp.json")
	if err != nil {
		t.Fatal(err)
	}
	var startup struct {
		Sends []struct {
			Step string
			Unit byte
			PDU  string `json:"pdu_hex"`
		}
		Acquisitions []struct {
			PDU string `json:"response_pdu_hex"`
		}
	}
	if err := json.Unmarshal(raw, &startup); err != nil {
		t.Fatal(err)
	}
	reply := map[string]string{
		"0/039e490006": "8302", "0/039e700004": "8302",
		"1/039cbe0002": "030400001388", "1/03b9380002": "030400001388",
		"1/03b9370001": "03020006",
	}
	for index, send := range startup.Sends {
		if send.Step == "refresh-identification" && startup.Acquisitions[index].PDU != "" {
			reply[fmt.Sprintf("%d/%s", send.Unit, send.PDU)] = startup.Acquisitions[index].PDU
		}
	}
	return reply
}

type smartLoggerLimitPeer struct {
	reply    map[string]string
	expected []string
	writes   int
}

func (p *smartLoggerLimitPeer) serve(peer net.Conn) error {
	header := make([]byte, 7)
	for {
		if _, err := io.ReadFull(peer, header); err != nil {
			return err
		}
		length := int(binary.BigEndian.Uint16(header[4:6])) - 1
		if length < 1 || length > 253 {
			return fmt.Errorf("invalid logger request size %d", length)
		}
		request := make([]byte, length)
		if _, err := io.ReadFull(peer, request); err != nil {
			return err
		}
		pdu := hex.EncodeToString(request)
		key := fmt.Sprintf("%d/%s", header[6], pdu)
		wire := p.reply[key]
		if request[0] == 16 {
			if header[6] != 1 || p.writes >= len(p.expected) || pdu != p.expected[p.writes] {
				return fmt.Errorf("unexpected logger write number %d: %s", p.writes+1, key)
			}
			wire = pdu[:10]
			p.writes++
			switch p.writes {
			case 1:
				p.reply["1/039cbe0002"] = "030400001194"
			case 3:
				p.reply["1/03b9380002"] = "030400001194"
			}
		}
		if wire == "" {
			return fmt.Errorf("no scripted logger response for %s", key)
		}
		response, err := hex.DecodeString(wire)
		if err != nil {
			return err
		}
		binary.BigEndian.PutUint16(header[4:6], uint16(1+len(response)))
		if _, err := peer.Write(append(header, response...)); err != nil {
			return err
		}
		if p.writes == len(p.expected) && key == "1/03b9380002" {
			return nil
		}
	}
}

type batteryLimitVector struct {
	Operation semreg.DefinitionID
	Write     string
	Read      string
	Reply     string
}

func TestManagedHuaweiBatteryLimitsConfirmBothRegisters(t *testing.T) {
	const replayBudget = 3 * time.Minute
	ctx, cancel := context.WithTimeout(context.Background(), replayBudget)
	t.Cleanup(cancel)
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	replies := make(chan error, 1)
	wire := huaweiBatteryLimitReplies(t)
	expected := loadNewFeedVectors(t).BatteryLimits
	if len(expected) != 2 || expected[0].Operation == expected[1].Operation {
		t.Fatal("fixture must exercise both Huawei battery limits")
	}
	go func() {
		peer, err := listener.Accept()
		if err != nil {
			replies <- err
			return
		}
		defer func() { _ = peer.Close() }()
		deadline, _ := ctx.Deadline()
		if err := peer.SetDeadline(deadline); err != nil {
			replies <- err
			return
		}
		replies <- serveHuaweiBatteryLimit(peer, wire, expected)
	}()
	config := sunSpecReplayConfig(t, listener, 3, time.Hour)
	config.Instance = "logger-battery-limits"
	config.Options = json.RawMessage(`{
		"label":"battery-east","family":"huawei.smartlogger","units":[3],
		"pacing":{"cycle":3600000000000,"backoff_floor":1000000000,"backoff_ceiling":30000000000},
		"huawei_storage":{"system":"storage-east","batteries":[{"unit":3,"battery":"battery-east"}],
		  "freshness":{"policy_id":"test.storage","version":"1.0.0","fresh_for_ns":"60000000000",
		     "retain_for_ns":"120000000000","max_wall_uncertainty_ns":"0"}}
	}`)
	session := startManagedFeedWithOptions(t, ctx, config, runtime.HostOptions{RetainedObservationCapacity: 118, StartupBudget: replayBudget})
	for _, vector := range expected {
		id := vector.Operation
		refused := invokeLimitCommand(t, ctx, session, id, semreg.Decimal{Coefficient: "5", Exponent10: 9})
		if refused.Delivery != operation.DeliveryNotSent {
			t.Fatalf("%s overflow reached delivery: %+v", id, refused)
		}
		result := invokeLimitCommand(t, ctx, session, id, semreg.Decimal{Coefficient: "45", Exponent10: 2})
		if result.KernelOutcome != operation.OutcomeApplied {
			t.Fatalf("%s did not confirm the requested power: %+v", id, result)
		}
	}
	select {
	case err := <-replies:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

// These are synthetic startup replies for the same MA-V200 card selection
// used in the registry's managed storage fixture. Exact limit requests and
// their later readbacks are asserted independently of the monitoring plan.
func huaweiBatteryLimitReplies(t *testing.T) map[string]string {
	t.Helper()
	const model, software = "SUN2000-12K-MAP0", "V200R024C00SPC100"
	object := func(id byte, value string) []byte {
		return append([]byte{id, byte(len(value))}, value...)
	}
	page := []byte{0x2b, 0x0e, 3, 3, 0, 0, 3}
	page = append(page, 0x87, 1, 2)
	page = append(page, object(0x88, "1=Smart Logger;2=V300R023C10SPC620;5=0;8=SmartLogger")...)
	page = append(page, object(0x89, "1="+model+";2="+software+";5=3;8=SUN2000")...)
	basic := []byte{0x2b, 0x0e, 1, 1, 0, 0, 3}
	basic = append(basic, object(0, "HUAWEI")...)
	basic = append(basic, object(1, "Smart Logger")...)
	basic = append(basic, object(2, "V300R023C10SPC620")...)
	reply := map[string]string{
		"0/03fff10001": "03020007", "0/2b0e0387": hex.EncodeToString(page),
		"0/2b0e0100":   hex.EncodeToString(basic),
		"0/039e490006": "030c00000064000000c80000012c", "0/039e700004": "030800000190000001f4",
		"3/0375760001": "030203ee",
	}
	for addr, identity := range map[uint16]string{30000: model, 30050: software, 30035: software} {
		payload := make([]byte, 32)
		payload[0], payload[1] = 3, 30
		copy(payload[2:], identity)
		reply[fmt.Sprintf("3/03%04x000f", addr)] = hex.EncodeToString(payload)
	}
	profiles, err := huawei.CatalogMonitoringProfiles()
	if err != nil {
		t.Fatal(err)
	}
	for _, profile := range profiles {
		if profile.Card() != "MA-V200" {
			continue
		}
		for _, step := range profile.Plan(3) {
			payload := make([]byte, 2+2*step.Quantity)
			payload[0], payload[1] = 3, byte(2*step.Quantity)
			if step.Offset == 37000 {
				binary.BigEndian.PutUint16(payload[2:], 2)
				binary.BigEndian.PutUint16(payload[8:], 5120)
				binary.BigEndian.PutUint16(payload[10:], 600)
			}
			reply[fmt.Sprintf("3/03%04x%04x", step.Offset, step.Quantity)] = hex.EncodeToString(payload)
		}
	}
	return reply
}

func serveHuaweiBatteryLimit(peer net.Conn, wire map[string]string, expected []batteryLimitVector) error {
	header := make([]byte, 7)
	writes, reads := 0, 0
	for reads < len(expected) {
		if _, err := io.ReadFull(peer, header); err != nil {
			return err
		}
		length := int(binary.BigEndian.Uint16(header[4:6])) - 1
		if length < 1 || length > 253 {
			return fmt.Errorf("invalid Huawei battery request size %d", length)
		}
		request := make([]byte, length)
		if _, err := io.ReadFull(peer, request); err != nil {
			return err
		}
		key := fmt.Sprintf("%d/%x", header[6], request)
		response := wire[key]
		switch {
		case request[0] == 16:
			if writes != reads || writes >= len(expected) || key != expected[writes].Write {
				return fmt.Errorf("unexpected Huawei battery write %d: %s", writes+1, key)
			}
			response = hex.EncodeToString(request[:5])
			writes++
		case reads < writes && key == expected[reads].Read:
			response = expected[reads].Reply
			reads++
		}
		raw, err := hex.DecodeString(response)
		if response == "" || err != nil {
			return fmt.Errorf("no Huawei battery response for %s", key)
		}
		binary.BigEndian.PutUint16(header[4:6], uint16(1+len(raw)))
		if _, err := peer.Write(append(header, raw...)); err != nil {
			return err
		}
	}
	return nil
}
