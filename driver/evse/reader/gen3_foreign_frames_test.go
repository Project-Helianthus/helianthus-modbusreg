package reader

import (
	"bytes"
	"context"
	"slices"
	"testing"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-modbusreg/tesla"
)

func TestReaderKeepsAnswerWhenOtherAddressFramesArrive(t *testing.T) {
	const op = tesla.FC100OperationWCGetVitals
	for _, shape := range []struct {
		name  string
		frame func([]byte) []byte
	}{
		{"whole", func(frame []byte) []byte { return frame }},
		{"truncated", func(frame []byte) []byte { return frame[:3] }},
		{"bad CRC", func(frame []byte) []byte {
			frame[len(frame)-1] ^= 1
			return frame
		}},
	} {
		t.Run(shape.name, func(t *testing.T) {
			// Each transmission is separated by a frame boundary. The last
			// transmission arrives after the first terminal and is retained
			// when the next exchange listens before its write.
			before := shape.frame(meterRequest(t, 16, 1))
			during := shape.frame(meterRequest(t, 32, 2))
			after := shape.frame(meterRequest(t, 64, 4))
			cfg := syntheticConfig(op)
			cfg.Version = identifiedBuild
			reply := terminal(6, 2, vitalsReply([]byte{0x08, 0x01}))
			response, err := modbus.NewPrivateFunctionRequest(100, reply)
			if err != nil {
				t.Fatal(err)
			}
			answer, err := modbus.EncodeRTUPrivateFunctionADU(cfg.Node, response)
			if err != nil {
				t.Fatal(err)
			}

			charger := newCharger(t)
			open := charger.deps.Open
			charger.deps.Open = func(config modbus.RTUProductionConfig) (tesla.Gen3ReadEndpoint, error) {
				endpoint, err := open(config)
				if err != nil {
					return nil, err
				}
				poll := step{echo: true, terminal: reply}
				charger.endpoint.push(poll, poll)
				return &otherAddressReplay{Gen3ReadEndpoint: endpoint, before: before, during: during, after: after}, nil
			}
			reader, err := NewChargerReader(cfg, syntheticPublication(), charger.deps)
			if err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			if err := reader.Start(ctx, &fakeSession{}); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { reader.Stop(ctx) })
			acquisition := reader.Acquisition()
			waitFor(t, "the reader to publish the first answer", func() bool {
				payload, _ := reader.Payload(SlotVitals)
				return payload.Present
			})
			payload, _ := reader.Payload(SlotVitals)
			if !bytes.Equal(payload.Bytes, reply) {
				t.Fatalf("reader payload = %x, want %x", payload.Bytes, reply)
			}
			retained, ok := acquisition.Retained(op)
			if !ok || !retained.Current || !retained.HasLastGood {
				t.Fatal("the first read is not retained and current")
			}
			first := retained.LastGood
			checkAcknowledgedFrames(t, first, before, first.RequestADU(), during, answer)
			if vitals, ok := first.Vitals(); !ok || !vitals.UptimeSeconds.Present || vitals.UptimeSeconds.Value != 1 {
				t.Fatalf("vitals = %+v, want the terminal's uptime of 1 second", vitals)
			}
			if state := acquisition.State(); state != tesla.Gen3ReadLifecycleReady {
				t.Fatalf("lifecycle after the first read = %s", state)
			}

			next, err := acquisition.Acquire(ctx, op)
			if err != nil {
				t.Fatal(err)
			}
			checkAcknowledgedFrames(t, next, after, next.RequestADU(), answer)
			if next.Endpoint != first.Endpoint || next.EndpointInstance != first.EndpointInstance ||
				next.LifecycleEpoch != first.LifecycleEpoch || next.Generation != first.Generation ||
				next.RequestID != first.RequestID+1 || next.Attempt != 1 {
				t.Fatalf("read did not advance on the same endpoint: first %+v, next %+v", first, next)
			}
			if state := acquisition.State(); state != tesla.Gen3ReadLifecycleReady || charger.opens != 1 || len(charger.endpoint.sent()) != 2 {
				t.Fatalf("lifecycle = %s, opens = %d, sends = %d", state, charger.opens, len(charger.endpoint.sent()))
			}
		})
	}
}

func meterRequest(t *testing.T, offset, quantity uint16) []byte {
	t.Helper()
	request, err := modbus.NewReadRegistersRequest(modbus.FunctionReadHoldingRegisters, offset, quantity)
	if err != nil {
		t.Fatal(err)
	}
	frame, err := modbus.EncodeRTUReadADU(1, request)
	if err != nil {
		t.Fatal(err)
	}
	return frame
}

func checkAcknowledgedFrames(t *testing.T, record tesla.Gen3ReadRecord, want ...[]byte) {
	t.Helper()
	if record.State != tesla.Gen3ReadEvidenceAck || !record.IntegrityValid || !slices.EqualFunc(record.ResponseADUs(), want, bytes.Equal) {
		t.Fatalf("read = %s (%s), integrity = %t, frames = %x, want ack and %x",
			record.State, record.Cause, record.IntegrityValid, record.ResponseADUs(), want)
	}
}

// otherAddressReplay supplies the transport's raw transmissions alongside its
// correlated responses. Only the correlated responses reach the classifier.
type otherAddressReplay struct {
	tesla.Gen3ReadEndpoint
	before, during, after []byte
}

func (e *otherAddressReplay) ExchangePrivateFunction(ctx context.Context, unit byte, request modbus.PrivateFunctionRequest, policy modbus.PrivateFunctionResponsePolicy, classifier modbus.RTUPrivateFunctionResponseClassifier) ([]modbus.RTUPrivateFunctionResponseADU, modbus.RTUPrivateFunctionEvidence, error) {
	responses, evidence, err := e.Gen3ReadEndpoint.ExchangePrivateFunction(ctx, unit, request, policy, classifier)
	if err != nil {
		return responses, evidence, err
	}
	switch evidence.RequestID {
	case 1:
		evidence.ResponseADUs = [][]byte{e.before, evidence.ResponseADUs[0], e.during, evidence.ResponseADUs[1]}
	case 2:
		evidence.ResponseADUs = append([][]byte{e.after}, evidence.ResponseADUs...)
	}
	return responses, evidence, nil
}
