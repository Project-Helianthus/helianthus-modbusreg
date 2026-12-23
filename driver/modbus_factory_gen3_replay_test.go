package driver

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/evse/reader"
	"github.com/Project-Helianthus/helianthus-modbusreg/tesla"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func TestManagedChargerPollsQualifiedCurrentEvidence(t *testing.T) {
	ctx := managedStepContext(t)
	factory := new(Factory)
	config := gen3CurrentTestConfig(t)
	plans, err := factory.Plan(config)
	if err != nil {
		t.Fatal(err)
	}
	instance, err := factory.Construct(ctx, plans[0])
	if err != nil {
		t.Fatal(err)
	}
	charger := instance.(*gen3Instance)
	charger.open = openChargerCurrentReplay
	t.Cleanup(func() { instance.Stop(context.Background()) })
	session := chargerTestSession{&growattTestSession{instance: "evse-east", members: map[string]semdriver.NativeReader{}}}
	if err := instance.Start(ctx, session); err != nil {
		t.Fatal(err)
	}
	waitChargerCurrent(t, ctx, charger.reader.Load())
}

// chargerTestSession also takes the source, the routes and the executors of the
// setting owner, which every charger with a setter declares at its start.
type chargerTestSession struct{ *growattTestSession }

func (s chargerTestSession) Publisher() semdriver.Publisher { return s }
func (s chargerTestSession) Begin(context.Context) (semdriver.PublicationTransaction, error) {
	return s, nil
}
func (chargerTestSession) DeclareSource(semdriver.Source) error { return nil }
func (chargerTestSession) DeclareSettingRoute(route semdriver.SettingRoute) error {
	return route.Validate()
}
func (chargerTestSession) RegisterExecutor(semdriver.SettingRoute, semdriver.Executor) (func(), error) {
	return func() {}, nil
}

func gen3CurrentTestConfig(t *testing.T) semdriver.Config {
	t.Helper()
	config := gen3FixtureConfig(t, gen3ActivationBounds{MaxEchoes: 2, MaxCapture: 100, TurnaroundBudget: 30 * time.Millisecond})
	var options factoryOptions
	if err := json.Unmarshal(config.Options, &options); err != nil {
		t.Fatal(err)
	}
	hsc := options.TeslaHSC
	hsc.Freshness.FreshForNS = "60000000000"
	hsc.Freshness.RetainForNS = "120000000000"
	hsc.Charger.Operations = []tesla.FC100Operation{tesla.FC100OperationWCGetProvisional}
	hsc.Charger.Windows[tesla.FC100OperationWCGetProvisional] = tesla.Gen3ReadWindow{Freshness: time.Second, Retention: 2 * time.Second}
	hsc.Graph = reader.GraphConfig{Station: "station-east", EVSE: hsc.EVSE, Connectors: []reader.GraphConnector{{Label: hsc.Connector, Slot: "1"}}}
	var err error
	config.Options, err = json.Marshal(map[string]*gen3Options{"tesla_gen3_hsc": hsc})
	if err != nil {
		t.Fatal(err)
	}
	return config
}

func waitChargerCurrent(t *testing.T, ctx context.Context, charger *reader.ChargerReader) {
	t.Helper()
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		view := charger.View()
		configured, configOK := view.Fact(reader.ElementConfiguredCurrent)
		allocated, allocOK := view.Fact(reader.ElementAllocatedCurrent)
		if configOK && allocOK && configured.Amps == 32 && allocated.Amps == 12 {
			if err := charger.PublicationError(); err != nil {
				t.Fatalf("qualified current could not publish: %v", err)
			}
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("no qualified current readback: %+v (%v)", view, charger.PublicationError())
		case <-tick.C:
		}
	}
}

type gen3CurrentReplay struct {
	*gen3LifecycleEndpoint
	transport modbus.RTUProductionConfig
	requests  atomic.Uint64
	writes    atomic.Uint64
	allocated atomic.Uint32
	opened    time.Time
	response  func(modbus.PrivateFunctionRequest) ([]byte, bool)
}

func openChargerCurrentReplay(config modbus.RTUProductionConfig) (tesla.Gen3ReadEndpoint, error) {
	replay := &gen3CurrentReplay{gen3LifecycleEndpoint: &gen3LifecycleEndpoint{endpoint: config.Endpoint}, transport: config, opened: time.Now()}
	replay.allocated.Store(12)
	return replay, nil
}

func (e *gen3CurrentReplay) ExchangePrivateFunction(_ context.Context, unit byte, request modbus.PrivateFunctionRequest, _ modbus.PrivateFunctionResponsePolicy, classifier modbus.RTUPrivateFunctionResponseClassifier) ([]modbus.RTUPrivateFunctionResponseADU, modbus.RTUPrivateFunctionEvidence, error) {
	admission := modbus.RTUPrivateFunctionAdmissionRequest{Endpoint: e.transport.Endpoint, Generation: 1, UnitID: unit, Function: request.FunctionCode(), Payload: request.Payload()}
	if !e.activated.Load() || !e.transport.PrivateFunction.Admission.AdmitRTUPrivateFunction(admission) {
		return nil, modbus.RTUPrivateFunctionEvidence{}, errors.New("the next read was not admitted")
	}
	requestADU, err := modbus.EncodeRTUPrivateFunctionADU(unit, request)
	if err != nil {
		return nil, modbus.RTUPrivateFunctionEvidence{}, err
	}
	id := e.requests.Add(1)
	receipt := time.Now()
	elapsed := receipt.Sub(e.opened)
	evidence := modbus.RTUPrivateFunctionEvidence{Endpoint: e.transport.Endpoint, Generation: 1, RequestID: id, UnitID: unit,
		Function: request.FunctionCode(), RequestADU: requestADU, SentAt: elapsed - time.Nanosecond, ReceivedAt: elapsed,
		ReceiptWall: receipt, ClockEpoch: "clock:charger-replay", Current: true, IntegrityValid: true, TerminalOutcome: "success",
	}
	payload, err := e.responsePayload(request)
	if err != nil {
		return nil, evidence, err
	}
	terminal, err := modbus.NewPrivateFunctionRequest(request.FunctionCode(), payload)
	if err != nil {
		return nil, evidence, err
	}
	replyADU, err := modbus.EncodeRTUPrivateFunctionADU(unit, terminal)
	if err != nil {
		return nil, evidence, err
	}
	evidence.ResponseADUs = [][]byte{requestADU, replyADU}
	responses := make([]modbus.RTUPrivateFunctionResponseADU, 0, len(evidence.ResponseADUs))
	for _, bytes := range evidence.ResponseADUs {
		response, err := modbus.DecodeRTUPrivateFunctionResponseADU(unit, request, bytes)
		if err != nil {
			return nil, evidence, err
		}
		if _, err := classifier.ClassifyRTUPrivateFunctionResponse(response); err != nil {
			return nil, evidence, err
		}
		responses = append(responses, response)
	}
	return responses, evidence, nil
}

func (e *gen3CurrentReplay) responsePayload(request modbus.PrivateFunctionRequest) ([]byte, error) {
	if e.response != nil {
		if payload, ok := e.response(request); ok {
			return payload, nil
		}
	}

	read, err := tesla.BuildTeslaFC100OperationRequest(tesla.HSCFC100OperationCompatibilityV1, tesla.FC100OperationWCGetProvisional, nil)
	if err != nil {
		return nil, err
	}
	if bytes.Equal(request.Payload(), read.Payload()) {
		return provisionalReadbackPayload(byte(e.allocated.Load())), nil
	}
	body, err := tesla.EncodeTeslaProvisionalCurrentLimitBody(tesla.ProvisionalCurrentLimitRequest{LimitCurrentMaxAmps: 8, LimitTimeoutSeconds: 900})
	if err != nil {
		return nil, err
	}
	setting, err := tesla.BuildTeslaFC100OperationRequest(tesla.HSCFC100OperationCompatibilityV1, tesla.FC100OperationWCSetProvisional, body)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(request.Payload(), setting.Payload()) {
		return nil, errors.New("unexpected request in charger replay")
	}
	e.allocated.Store(8)
	e.writes.Add(1)
	return gen3TerminalPayload(26, nil), nil
}

func provisionalReadbackPayload(allocated byte) []byte {
	// t28 carries a 12 A allocation, a 900-second timeout, an inactive inhibit
	// flag, and a 32 A configured current.
	params := binary.AppendUvarint([]byte{0x08, allocated, 0x10}, 900)
	params = append(params, 0x18, 0)
	body := append([]byte{0x0a, byte(len(params))}, params...)
	body = append(body, 0x10, 32)
	return gen3TerminalPayload(28, body)
}

func gen3TerminalPayload(tag uint64, body []byte) []byte {
	message := binary.AppendUvarint(nil, tag<<3|2)
	message = append(message, byte(len(body)))
	message = append(message, body...)
	return append([]byte{byte(len(message) + 2), 6<<3 | 2, byte(len(message))}, message...)
}
