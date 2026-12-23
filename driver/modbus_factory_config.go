package driver

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"time"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
)

type tcpOperand struct {
	Endpoint    string        `json:"endpoint"`
	DialTimeout time.Duration `json:"dial_timeout"`
}

type tcpOptions struct {
	Label         string                 `json:"label"`
	Family        string                 `json:"family"`
	Units         []uint8                `json:"units"`
	SunSpecModels []uint16               `json:"sunspec_models,omitempty"`
	Pacing        *tcpPacing             `json:"pacing"`
	Storage       *sunSpecStorageOptions `json:"storage"`
	PV            *pvOptions             `json:"pv"`
	Meter         *sunSpecMeterOptions   `json:"meter"`
	HuaweiStorage *huaweiStorageOptions  `json:"huawei_storage"`
	HuaweiMeter   *huaweiMeterOptions    `json:"huawei_meter"`
}

type huaweiStorageOptions struct {
	System    string                 `json:"system"`
	Batteries []huaweiBatteryOption  `json:"batteries"`
	EMMASite  string                 `json:"emma_site"`
	Freshness semreg.FreshnessPolicy `json:"freshness"`

	// formed marks a block the options did not hold. It publishes the battery
	// of each child that has one and starts no setting owner.
	formed bool
}

type huaweiBatteryOption struct {
	Unit    uint8  `json:"unit"`
	Battery string `json:"battery"`
}

type huaweiMeterOptions struct {
	Site            string                  `json:"site"`
	GridConnections []string                `json:"grid_connections"`
	Meters          []huaweiMeterOption     `json:"meters"`
	GridPoints      []huaweiGridPointOption `json:"grid_points"`
	Freshness       semreg.FreshnessPolicy  `json:"freshness"`

	// formed marks a block the options did not hold. It publishes each meter
	// that is read, without a role.
	formed bool
}

type huaweiMeterOption struct {
	Unit           uint8  `json:"unit"`
	Slot           string `json:"slot"`
	Role           string `json:"role"`
	GridConnection string `json:"grid_connection"`
}

type huaweiGridPointOption struct {
	Slot           string `json:"slot"`
	GridConnection string `json:"grid_connection"`
}

type pvOptions struct {
	System    string                 `json:"system"`
	Freshness semreg.FreshnessPolicy `json:"freshness"`

	// formed marks a block the options did not hold. It publishes PV values
	// and starts no setting owner.
	formed bool
}

type sunSpecMeterOptions struct {
	Site            string                 `json:"site"`
	GridConnections []string               `json:"grid_connections"`
	Meters          []sunSpecMeterSegment  `json:"meters"`
	Freshness       semreg.FreshnessPolicy `json:"freshness"`

	// formed marks a block the options did not hold. It publishes each meter
	// model of the chain, without a role.
	formed bool
}

type sunSpecMeterSegment struct {
	Unit           *uint8 `json:"unit,omitempty"`
	Position       uint32 `json:"position"`
	Role           string `json:"role"`
	GridConnection string `json:"grid_connection"`
}

type sunSpecStorageOptions struct {
	System    string                  `json:"system"`
	Battery   string                  `json:"battery"`
	Segments  []sunSpecStorageSegment `json:"segments"`
	Freshness semreg.FreshnessPolicy  `json:"freshness"`

	// formed marks a block the options did not hold. It publishes a pack for
	// each device of the chain that shows storage and starts no setting owner.
	formed bool
	// formedUnit is the unit the slots of a formed block name.
	formedUnit uint8
}

type sunSpecStorageSegment struct {
	Position uint32 `json:"position"`
	Pack     string `json:"pack"`
}

type factoryOptions struct {
	tcpOptions
	SunSpecRTU *sunSpecRTUOptions `json:"sunspec_rtu"`
	Growatt    *growattOptions    `json:"growatt_bms_rs485"`
	TeslaHSC   *gen3Options       `json:"tesla_gen3_hsc"`
	ProtocolII *protocolIIOptions `json:"protocol_ii"`
	Legacy     *legacyOptions     `json:"legacy_wall_connector"`
}

func (o tcpOptions) hasTCP() bool {
	return o.Label != "" || o.Family != "" || o.Units != nil || o.SunSpecModels != nil || o.Pacing != nil || o.Storage != nil || o.PV != nil || o.Meter != nil ||
		o.HuaweiStorage != nil || o.HuaweiMeter != nil
}

type tcpPacing struct {
	Gap            time.Duration `json:"gap"`
	Settle         time.Duration `json:"settle"`
	Cycle          time.Duration `json:"cycle"`
	BackoffFloor   time.Duration `json:"backoff_floor"`
	BackoffCeiling time.Duration `json:"backoff_ceiling"`
}

func decodeOperand(input json.RawMessage, output any) error {
	decoder := json.NewDecoder(bytes.NewReader(input))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(output); err != nil {
		return errors.New("invalid Modbus configuration object")
	}
	if err := decoder.Decode(new(json.RawMessage)); err != io.EOF {
		return errors.New("trailing data after Modbus configuration object")
	}
	return nil
}

type serialOperand struct {
	SerialPath       string           `json:"serial_path"`
	Baud             uint32           `json:"baud"`
	Parity           modbus.RTUParity `json:"parity"`
	StopBits         uint8            `json:"stop_bits"`
	ResponseTimeout  time.Duration    `json:"response_timeout"`
	MaxResponseDelay time.Duration    `json:"max_response_delay"`
	MaxQuiescence    time.Duration    `json:"max_quiescence"`
}

type growattOptions struct {
	UnitID    byte                   `json:"unit_id"`
	Battery   string                 `json:"battery"`
	System    string                 `json:"system"`
	Freshness semreg.FreshnessPolicy `json:"freshness"`
	Pacing    serialPacing           `json:"pacing"`
}

func (s serialOperand) timing() (modbus.RTUTiming, error) {
	return modbus.NewRTUTiming(modbus.RTUTimingConfig{
		Baud: s.Baud, DataBits: 8, Parity: s.Parity, StopBits: s.StopBits,
		MaxResponseLatency: s.MaxResponseDelay, MaxQuiescence: s.MaxQuiescence,
	})
}

type zeroTCPJitter struct{}

func (zeroTCPJitter) Next(time.Duration) time.Duration { return 0 }

func (c resolvedTCP) endpointConfig() (modbus.TCPEndpointConfig, error) {
	clock := modbus.NewRealTCPMonotonicClock()
	source, err := modbus.NewRuntimeAcquisitionSource(modbus.RuntimeAcquisitionConfig{
		Limits: modbus.RuntimeAcquisitionLimits{
			MaxLiveCapabilities:                        256,
			MaxAttempts:                                64,
			MaxMembersPerAttempt:                       32,
			AttemptKeyMaxUTF8Bytes:                     256,
			SourceEvidenceIDMaxUTF8Bytes:               512,
			NormalizationRecordMaxEncodedBytes:         16 << 10,
			NormalizationRequiredStringMaxUTF8Bytes:    512,
			NormalizationExtensionCountMax:             32,
			NormalizationExtensionKeyMaxUTF8Bytes:      256,
			NormalizationExtensionValueMaxEncodedBytes: 4 << 10,
			RetainedDiagnosticCountPerObjectMax:        32,
			RetainedDiagnosticMaxUTF8Bytes:             512,
			CapabilityTombstoneLimit:                   512,
			CapabilityTombstoneMaxEncodedBytes:         256,
		},
		ClaimLifetime: time.Minute,
		Clock:         clock,
	})
	if err != nil {
		return modbus.TCPEndpointConfig{}, err
	}
	config := modbus.TCPEndpointConfig{
		Endpoint: c.tcp.Endpoint,
		PoolLimits: modbus.EndpointPoolLimits{
			MaxConnections: 1,
			Connection:     modbus.ConnectionLimits{MaxInFlight: 4, MaxTombstones: 32},
		},
		SchedulerLimits: modbus.SchedulerLimits{
			MaxActiveAdmissionKeys:         16,
			ProtectedSlotsPerKey:           1,
			SharedBurstSlots:               16,
			TotalQueued:                    32,
			MaxQueuedPerKey:                8,
			MaxQueuedPerAuthorizationScope: 16,
			MaxCoalescedDependentsPerKey:   8,
			MaxRetryAttempts:               2,
			MaxInFlightRequests:            4,
		},
		Backoff: modbus.BackoffConfig{
			Floor: time.Second, Ceiling: 30 * time.Second, MaxAttempts: 5, Jitter: zeroTCPJitter{},
			JitterAlgorithmID: "gateway-zero-jitter", JitterVersion: "v1", JitterEvidence: "deterministic-zero-schedule",
		},
		MaxBufferedBytes:         260,
		MaxRequestDeadline:       30 * time.Second,
		MaxResponseDeadline:      10 * time.Second,
		Clock:                    clock,
		RuntimeAcquisitionSource: source,
	}
	if c.events != nil {
		config.EventSink = c.events
	}
	switch c.options.Family {
	case "huawei.sdongle", "huawei.smartlogger", "huawei.emma":
		// These native providers qualify padded identification pages after framing.
		config.Framing = modbus.TCPFramingTolerant
		config.MaxBufferedBytes = 7 + modbus.MaxTolerantPDUSize
	}
	if pacing := c.options.Pacing; pacing != nil {
		config.PoolLimits.Connection.MaxInFlight = 1
		config.SchedulerLimits.SharedBurstSlots = 1
		config.SchedulerLimits.MaxInFlightRequests = 1
		config.Backoff.Floor = pacing.BackoffFloor
		config.Backoff.Ceiling = pacing.BackoffCeiling
	}
	return config, nil
}
