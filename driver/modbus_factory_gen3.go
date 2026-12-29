package driver

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"sync/atomic"
	"time"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/evse/reader"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/evse/write"
	"github.com/Project-Helianthus/helianthus-modbusreg/tesla"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

type gen3Options struct {
	Charger    reader.ChargerConfig   `json:"charger"`
	EVSE       string                 `json:"evse"`
	Connector  string                 `json:"connector"`
	Graph      reader.GraphConfig     `json:"graph"`
	Freshness  semreg.FreshnessPolicy `json:"freshness"`
	Activation gen3ActivationBounds   `json:"activation"`
}

type gen3ActivationBounds struct {
	MaxEchoes        int           `json:"max_echoes"`
	TurnaroundBudget time.Duration `json:"turnaround_budget"`
	MaxCapture       int           `json:"max_capture"`
}

func (o gen3Options) activationDriver(fenced *atomic.Bool) gen3ActivationDriver {
	return gen3ActivationDriver{endpoint: o.Charger.Endpoint, window: o.Charger.ActivationTimeout, bounds: o.Activation, fenced: fenced}
}

func planCharger(config semdriver.Config, options *gen3Options) (semdriver.InstancePlan, error) {
	var transport struct {
		SerialPath string `json:"serial_path"`
	}
	if err := decodeOperand(config.Transport, &transport); err != nil {
		return semdriver.InstancePlan{}, err
	}
	if options.Charger.SerialPath != "" {
		return semdriver.InstancePlan{}, errors.New("the charger serial path belongs to the transport operand")
	}
	options.Charger.SerialPath = transport.SerialPath
	var fenced atomic.Bool
	if err := options.Charger.ValidateDeclaration(options.EVSE, options.Connector, options.Graph, options.activationDriver(&fenced)); err != nil {
		return semdriver.InstancePlan{}, err
	}
	if err := options.Freshness.Validate(); err != nil {
		return semdriver.InstancePlan{}, err
	}
	bounds := options.Activation
	if bounds.MaxEchoes < 1 || bounds.MaxEchoes > 16 || bounds.TurnaroundBudget <= 0 || bounds.MaxCapture < 1 || bounds.MaxCapture > 4096 {
		return semdriver.InstancePlan{}, errors.New("the configured Gen3 activation echo bounds must satisfy the transport contract")
	}
	plan := semdriver.InstancePlan{
		Driver: modbusKind, Instance: semdriver.InstanceKey(config.Instance),
		Transports: []semdriver.TransportClaim{{
			Provider: "helianthus-modbus", ConfigKey: transport.SerialPath, AccessDomain: "serial", Share: semdriver.ShareExclusive,
		}},
		RetryPolicy: semdriver.RetryPolicy{
			Budget:       1,
			InitialDelay: time.Second,
			MaxDelay:     5 * time.Second,
			JitterRatio:  -1, // The host treats a negative ratio as zero jitter.
			Persistent: semdriver.PersistentRetry{
				Enabled: true, InitialDelay: time.Second, MaxDelay: 5 * time.Second,
			},
		},
	}
	return plan, plan.Validate()
}

type gen3Instance struct {
	instance semdriver.InstanceKey
	options  gen3Options
	open     tesla.Gen3ReadEndpointOpener
	fenced   atomic.Bool
	reader   atomic.Pointer[reader.ChargerReader]
	writer   atomic.Pointer[write.Writer]
}

var _ semdriver.TerminalFailureSource = (*gen3Instance)(nil)

func (i *gen3Instance) Start(ctx context.Context, session semdriver.Session) error {
	if i.fenced.Load() || i.reader.Load() != nil {
		return errors.New("the Gen3 instance has started or been fenced")
	}
	stamp, err := session.Prepare(nil)
	if err != nil {
		return err
	}
	generation, err := strconv.ParseUint(string(stamp.DriverGeneration), 10, 64)
	if err != nil {
		return err
	}
	options := i.options
	var identity semdriver.ResourceIdentity
	if !options.Graph.IsZero() {
		identity, err = resourceIdentity(session, i.instance)
		if err != nil {
			return err
		}
	}
	charger, err := reader.NewChargerReaderWithTerminalFailure(options.Charger, reader.ChargerPublication{
		Asset: stamp.AssetID, Source: stamp.SourceID, Epoch: stamp.SourceEpochID, Generation: generation, SourceStartedAt: stamp.ObservedAt,
		ClockEpoch: semreg.ClockEpochID(fmt.Sprintf("clock:tesla-gen3:%x", sha256.Sum256([]byte(stamp.SourceEpochID)))),
		EVSE:       options.EVSE, Connector: options.Connector, Policy: options.Freshness, Graph: options.Graph, FirstIncarnation: generation == 1,
	}, reader.ChargerDeps{Activation: options.activationDriver(&i.fenced), Open: i.openEndpoint, Identity: identity})
	if err != nil {
		return err
	}
	if !i.reader.CompareAndSwap(nil, charger) {
		return errors.New("the Gen3 instance has already started")
	}
	if i.fenced.Load() {
		return errors.New("the Gen3 instance has been fenced")
	}
	if !charger.CurrentLimitWritable() || identity == nil {
		if err := charger.Start(ctx, session); err != nil {
			return describeChargerFailure(err)
		}
		return i.registerCharger(ctx, session, charger)
	}
	writer, err := write.NewWriter(write.Config{
		Reader: charger, Publication: charger.Publication(),
		ClockEpoch: semreg.ClockEpochID(fmt.Sprintf("clock:tesla-gen3-writer:%x", sha256.Sum256([]byte(stamp.SourceEpochID)))),
	})
	if err != nil {
		return err
	}
	i.writer.Store(writer)
	if i.fenced.Load() {
		writer.FenceWithdrawal()
		return errors.New("the Gen3 instance has been fenced")
	}
	if err := charger.StartWithSetting(ctx, session, writer.Start); err != nil {
		return describeChargerFailure(err)
	}
	return i.registerCharger(ctx, session, charger)
}

// registerCharger declares the retained points and the native methods of a
// started charger.
func (i *gen3Instance) registerCharger(ctx context.Context, session semdriver.Session, charger *reader.ChargerReader) error {
	points := newRetainedPoints(session, map[string]pointWindow{classCharger: bothKinds(i.options.Freshness)})
	if err := points.declareCharger(i.options.Charger, charger); err != nil {
		return errors.Join(err, i.Stop(ctx).Err)
	}
	return i.registerChargerMethods(ctx, session, charger)
}

func (i *gen3Instance) TerminalFailure() <-chan struct{} {
	if charger := i.reader.Load(); charger != nil {
		return charger.TerminalFailure()
	}
	return nil
}

type gen3PrivateAdmission struct {
	fenced *atomic.Bool
	inner  modbus.RTUPrivateFunctionAdmission
}

func (a gen3PrivateAdmission) AdmitRTUPrivateFunction(request modbus.RTUPrivateFunctionAdmissionRequest) bool {
	return !a.fenced.Load() && a.inner.AdmitRTUPrivateFunction(request)
}

func (i *gen3Instance) openEndpoint(config modbus.RTUProductionConfig) (tesla.Gen3ReadEndpoint, error) {
	if i.fenced.Load() {
		return nil, reader.ErrChargerFenced
	}
	config.PrivateFunction.Admission = gen3PrivateAdmission{fenced: &i.fenced, inner: config.PrivateFunction.Admission}
	open := i.open
	if open == nil {
		open = tesla.OpenTeslaGen3ReadProductionEndpoint
	}
	return open(config)
}

type persistentCurrentInput struct {
	MaxOutputCurrentAmps *int32    `json:"max_output_current_amps"`
	OperationIdentity    string    `json:"operation_identity"`
	Deadline             time.Time `json:"deadline"`
}

// persistentCurrentReply carries the frames of the settings read and of the
// write with the native result.
type persistentCurrentReply struct {
	Native           tesla.PersistentSettingsResult `json:"native"`
	ReadRequestADU   []byte                         `json:"read_request_adu,omitempty"`
	ReadResponseADUs [][]byte                       `json:"read_response_adus,omitempty"`
	RequestADU       []byte                         `json:"request_adu,omitempty"`
	ResponseADUs     [][]byte                       `json:"response_adus,omitempty"`
	PublicationError string                         `json:"publication_error,omitempty"`
}

func (i *gen3Instance) registerPersistentCurrent(ctx context.Context, session semdriver.Session, charger *reader.ChargerReader) error {
	if !charger.Acquisition().PersistentCurrentQualified() {
		return nil
	}
	registry := session.Native()
	spec := semdriver.MethodSpec{Local: "configure_persistent_current", Schema: "tesla.gen3.persistent_current/v1", Scope: "control"}
	err := registry.Method(registry.Root(), spec, func(ctx context.Context, raw []byte) ([]byte, error) {
		return i.configurePersistentCurrent(ctx, charger, raw)
	})
	if err != nil {
		return errors.Join(err, i.Stop(ctx).Err)
	}
	return nil
}

func (i *gen3Instance) configurePersistentCurrent(ctx context.Context, charger *reader.ChargerReader, raw []byte) ([]byte, error) {
	if i.fenced.Load() {
		return nil, reader.ErrChargerFenced
	}
	var input persistentCurrentInput
	if err := decodeOperand(raw, &input); err != nil {
		return nil, err
	}
	if input.MaxOutputCurrentAmps == nil {
		return nil, errors.New("persistent current is required")
	}
	result, err := charger.Acquisition().ConfigurePersistentCurrent(ctx, tesla.PersistentSettingsRequest{
		MaxOutputCurrentAmps: *input.MaxOutputCurrentAmps, OperationIdentity: input.OperationIdentity, Deadline: input.Deadline,
	})
	if err != nil && !result.NoSend {
		return nil, err
	}
	reply := persistentCurrentReply{Native: result, RequestADU: result.Receipt.RequestADU(), ResponseADUs: result.Receipt.ResponseADUs(),
		ReadRequestADU: result.Prerequisite.RequestADU(), ReadResponseADUs: result.Prerequisite.ResponseADUs()}
	if result.Current && result.HasReturnedCurrent && !result.Duplicate && !result.NoSend {
		if err := charger.IngestPersistent(ctx, result); err != nil {
			reply.PublicationError = err.Error()
		}
	}
	return json.Marshal(reply)
}

func (i *gen3Instance) FenceWithdrawal() {
	i.fenced.Store(true)
	if writer := i.writer.Load(); writer != nil {
		writer.FenceWithdrawal()
	}
	if charger := i.reader.Load(); charger != nil {
		charger.FenceWithdrawal()
	}
}

func (i *gen3Instance) Stop(ctx context.Context) semdriver.CloseReport {
	i.FenceWithdrawal()
	if writer := i.writer.Load(); writer != nil {
		if report := writer.Stop(ctx); !report.Confirmed {
			return report
		}
	}
	if charger := i.reader.Load(); charger != nil {
		return charger.Stop(ctx)
	}
	return semdriver.CloseReport{Confirmed: true}
}

type gen3ActivationDriver struct {
	endpoint string
	window   time.Duration
	bounds   gen3ActivationBounds
	fenced   *atomic.Bool
}

type activationAdmission func(modbus.RTUActivationEchoAdmissionRequest) bool

func (a activationAdmission) AdmitRTUActivationEcho(request modbus.RTUActivationEchoAdmissionRequest) bool {
	return a(request)
}

func (a gen3ActivationDriver) DriveTeslaHSCActivation(ctx context.Context, request tesla.HSCActivationRequest) (tesla.HSCActivationReport, error) {
	endpoint, ok := request.Owned.(interface {
		ExchangeActivationEcho(context.Context, modbus.RTUActivationEchoConfig) (modbus.RTUActivationEchoEvidence, error)
	})
	if !ok || request.Endpoint != a.endpoint || a.fenced.Load() {
		return tesla.HSCActivationReport{}, errors.New("the Gen3 activation lacks the configured owned endpoint")
	}
	greeting := tesla.HSCActivationGreeting()
	evidence, err := endpoint.ExchangeActivationEcho(ctx, modbus.RTUActivationEchoConfig{
		Greeting: greeting, Confirmation: tesla.HSCActivationConfirmation(), Refusal: tesla.HSCActivationRefusal(),
		Admission: activationAdmission(func(candidate modbus.RTUActivationEchoAdmissionRequest) bool {
			return ctx.Err() == nil && !a.fenced.Load() && candidate.Endpoint == a.endpoint && bytes.Equal(candidate.Greeting, greeting)
		}),
		MaxEchoes: a.bounds.MaxEchoes, TurnaroundBudget: a.bounds.TurnaroundBudget, MaxCapture: a.bounds.MaxCapture, Window: a.window,
	})
	if evidence.TerminalOutcome == "window_ended" && errors.Is(err, context.DeadlineExceeded) &&
		len(evidence.Capture) == 0 && !evidence.CaptureTruncated && len(evidence.Events) == 0 && evidence.LoopedBackBytes == 0 {
		return tesla.HSCActivationReport{}, nil
	}
	return gen3ActivationReport(evidence), err
}

func gen3ActivationReport(evidence modbus.RTUActivationEchoEvidence) tesla.HSCActivationReport {
	report := tesla.HSCActivationReport{ClockEpoch: evidence.ClockEpoch}
	for _, event := range evidence.Events {
		observed := tesla.HSCActivationEvent{LastByteOffset: event.Offset}
		switch event.Kind {
		case modbus.RTUActivationEchoEventGreeting:
			observed.Kind, observed.Bytes = tesla.HSCActivationEventGreeting, tesla.HSCActivationGreeting()
		case modbus.RTUActivationEchoEventEcho:
			observed.Kind, observed.Bytes = tesla.HSCActivationEventEcho, tesla.HSCActivationGreeting()
			observed.Turnaround, observed.WriteDuration = event.Turnaround, event.WriteDuration
		case modbus.RTUActivationEchoEventConfirmation:
			if !evidence.Current {
				continue
			}
			observed.Kind, observed.Bytes = tesla.HSCActivationEventConfirmation, tesla.HSCActivationConfirmation()
		case modbus.RTUActivationEchoEventRefusal:
			observed.Kind, observed.Bytes = tesla.HSCActivationEventRefusal, tesla.HSCActivationRefusal()
		default:
			continue
		}
		report.Events = append(report.Events, observed)
	}
	return report
}
