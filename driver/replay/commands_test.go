package replay

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"slices"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-modbusreg/internal/sunspecfixture"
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
		failure <- serveLimitCommand(peer, fixture, events)
	}()
	config := sunSpecReplayConfig(t, listener, 1, time.Hour)
	session := startManagedFeed(t, ctx, config)

	select {
	case err := <-failure:
		t.Fatalf("command replay setup: %v", err)
	default:
	}
	refused := invokeLimitCommand(t, ctx, session, semreg.Decimal{Coefficient: "9", Exponent10: 3})
	if refused.KernelOutcome == operation.OutcomeApplied {
		t.Fatalf("9000 W exceeded source maximum but was applied: %+v", refused)
	}
	applied := invokeLimitCommand(t, ctx, session, semreg.Decimal{Coefficient: "4", Exponent10: 3})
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

func invokeLimitCommand(t *testing.T, ctx context.Context, session semdriver.Session, number semreg.Decimal) semdriver.OperationResult {
	t.Helper()
	cut, err := session.SemanticInput().Capture(ctx, semdriver.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	for _, route := range cut.SettingRoutes {
		if route.Operation.ID != "pv.operation.set_active_power_limit" {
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
	t.Fatal("managed host omitted the active-power limit route")
	return semdriver.OperationResult{}
}

type limitWireEvent struct {
	write bool
	words []uint16
}

func serveLimitCommand(peer net.Conn, image []uint16, events chan<- limitWireEvent) error {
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
		response, err := applyLimitRequest(request, image, events)
		if err != nil {
			return err
		}
		binary.BigEndian.PutUint16(header[4:6], uint16(1+len(response)))
		if _, err := peer.Write(append(header, response...)); err != nil {
			return err
		}
	}
}

func applyLimitRequest(request []byte, image []uint16, events chan<- limitWireEvent) ([]byte, error) {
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
		offset := limitWriteOffset - 40000
		if first <= offset && offset+5 <= end {
			events <- limitWireEvent{words: slices.Clone(image[offset : offset+5])}
		}
		response := []byte{3, byte(2 * quantity)}
		for _, word := range image[first:end] {
			response = binary.BigEndian.AppendUint16(response, word)
		}
		return response, nil
	case 16:
		if address != limitWriteOffset || quantity != 5 || len(request) != 16 || request[5] != 10 {
			return nil, fmt.Errorf("unexpected limit write %x", request)
		}
		for index := range image[first:end] {
			image[first+index] = binary.BigEndian.Uint16(request[6+2*index:])
		}
		events <- limitWireEvent{write: true, words: slices.Clone(image[first:end])}
		return request[:5], nil
	default:
		return nil, fmt.Errorf("unsupported limit function %d", request[0])
	}
}
