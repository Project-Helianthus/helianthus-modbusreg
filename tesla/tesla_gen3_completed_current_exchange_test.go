package tesla

import (
	"bytes"
	"encoding/json"
	"os"
	"testing"
)

func TestCompletedCurrentExchangesMatchRecordedBytes(t *testing.T) {
	exchanges := recordedCompletedCurrentExchanges(t)
	for _, original := range exchanges {
		got, err := ValidateGen3CompletedCurrentExchange(original.Gen3CompletedCurrentIdentity, original.Operation, original)
		if err != nil {
			t.Fatalf("%s epoch %s correlation %d: %v", original.Operation, original.SourceEpoch, original.CorrelationID, err)
		}
		if got.Gen3CompletedCurrentIdentity != original.Gen3CompletedCurrentIdentity ||
			got.Operation != original.Operation || got.CorrelationID != original.CorrelationID ||
			got.ReceiptMonotonic != original.ReceiptMonotonic || !got.ReceiptWall.Equal(original.ReceiptWall) ||
			got.TerminalOutcome != original.TerminalOutcome || len(got.ResponseFrames) != len(original.ResponseFrames) ||
			!bytes.Equal(got.RequestADU, original.RequestADU) || !bytes.Equal(got.RequestPayload, original.RequestPayload) {
			t.Fatalf("%s: validated evidence differs from the original", original.Operation)
		}
		for index, frame := range got.ResponseFrames {
			want := original.ResponseFrames[index]
			if !bytes.Equal(frame.Payload, want.Payload) || !bytes.Equal(frame.ADU, want.ADU) {
				t.Fatalf("%s: response frame %d differs from original evidence", original.Operation, index)
			}
			frame.Payload[0] ^= 0xff
			frame.ADU[0] ^= 0xff
			if bytes.Equal(frame.Payload, want.Payload) || bytes.Equal(frame.ADU, want.ADU) {
				t.Fatal("validated response shares caller-owned bytes")
			}
		}
		got.RequestPayload[0] ^= 0xff
		got.RequestADU[0] ^= 0xff
		if bytes.Equal(got.RequestPayload, original.RequestPayload) || bytes.Equal(got.RequestADU, original.RequestADU) {
			t.Fatal("validated request shares caller-owned bytes")
		}
	}
}

func TestCompletedCurrentExchangeRejectsInvalidEvidence(t *testing.T) {
	for name, mutate := range map[string]func(*Gen3CompletedCurrentExchange){
		"wrong endpoint":      func(v *Gen3CompletedCurrentExchange) { v.EndpointID = "elsewhere" },
		"wrong source":        func(v *Gen3CompletedCurrentExchange) { v.SourceID = "source:elsewhere" },
		"stale source epoch":  func(v *Gen3CompletedCurrentExchange) { v.SourceEpoch = "epoch:retired" },
		"stale generation":    func(v *Gen3CompletedCurrentExchange) { v.DriverGeneration-- },
		"wrong profile":       func(v *Gen3CompletedCurrentExchange) { v.OperationVersion = "another" },
		"wrong node":          func(v *Gen3CompletedCurrentExchange) { v.Node++ },
		"wrong operation":     func(v *Gen3CompletedCurrentExchange) { v.Operation = FC100OperationWCGetProvisional },
		"missing correlation": func(v *Gen3CompletedCurrentExchange) { v.CorrelationID = 0 },
		"invalid receipt":     func(v *Gen3CompletedCurrentExchange) { v.ReceiptMonotonic = -1 },
		"failed terminal":     func(v *Gen3CompletedCurrentExchange) { v.TerminalOutcome = "timeout" },
		"misordered terminal": func(v *Gen3CompletedCurrentExchange) {
			v.ResponseFrames = append(v.ResponseFrames, v.ResponseFrames[0])
		},
		"request CRC":      func(v *Gen3CompletedCurrentExchange) { v.RequestADU[len(v.RequestADU)-1] ^= 1 },
		"response CRC":     func(v *Gen3CompletedCurrentExchange) { v.ResponseFrames[0].ADU[len(v.ResponseFrames[0].ADU)-1] ^= 1 },
		"response payload": func(v *Gen3CompletedCurrentExchange) { v.ResponseFrames[0].Payload[0] ^= 1 },
	} {
		t.Run(name, func(t *testing.T) {
			exchange := recordedCompletedCurrentExchanges(t)[0]
			expected, operation := exchange.Gen3CompletedCurrentIdentity, exchange.Operation
			mutate(&exchange)
			got, err := ValidateGen3CompletedCurrentExchange(expected, operation, exchange)
			if err == nil || len(got.RequestADU) != 0 || len(got.ResponseFrames) != 0 {
				t.Fatalf("invalid evidence produced %+v and error %v", got, err)
			}
		})
	}
}

func TestCompletedCurrentExchangeRejectsRequestForAnotherOperation(t *testing.T) {
	exchanges := recordedCompletedCurrentExchanges(t)
	persistent, provisional := exchanges[0], exchanges[1]
	persistent.RequestPayload = provisional.RequestPayload
	persistent.RequestADU = provisional.RequestADU
	if _, err := ValidateGen3CompletedCurrentExchange(persistent.Gen3CompletedCurrentIdentity, persistent.Operation, persistent); err == nil {
		t.Fatal("an intact provisional request was paired with a persistent terminal")
	}
}

func recordedCompletedCurrentExchanges(t *testing.T) []Gen3CompletedCurrentExchange {
	t.Helper()
	data, err := os.ReadFile("testdata/gen3-completed-current-exchanges.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Exchanges []Gen3CompletedCurrentExchange
	}
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	if len(fixture.Exchanges) != 5 {
		t.Fatalf("recorded exchanges = %d, want five across both generations", len(fixture.Exchanges))
	}
	return fixture.Exchanges
}
