package tesla

import (
	"context"
	"fmt"
	"strings"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
	modbusreg "github.com/Project-Helianthus/helianthus-modbusreg"
)

// The documented versions whose layout the current limit uses, beside the floor.
var (
	teslaRemovalLayout      = [3]uint64{26, 34, 0}
	teslaInstallationLayout = [3]uint64{26, 42, 0}
)

// CurrentLimitVersionRefusal states why a firmware version has no current-limit
// operation; it is empty for 24.44.3 and every later version.
func CurrentLimitVersionRefusal(version string) string {
	_, refusal := currentLimitLayoutOf(version)
	return refusal
}

// currentLimitLayoutOf is the documented version whose layout a build uses: the
// highest of 24.44.3, 26.34.0 and 26.42.0 that is not above it. A MID label
// follows the same rule (RS-485 Site Controller Protocol §1.5).
func currentLimitLayoutOf(label string) ([3]uint64, string) {
	version, ok := teslaReadFirmware(strings.TrimPrefix(strings.TrimSpace(label), "MID "))
	switch {
	case !ok:
		return [3]uint64{}, "the firmware version is not identified"
	case teslaVersionBelow(version, teslaReadFloor):
		return [3]uint64{}, "the current limit starts at firmware 24.44.3 and this version is below it"
	case !teslaVersionBelow(version, teslaInstallationLayout):
		return teslaInstallationLayout, ""
	case !teslaVersionBelow(version, teslaRemovalLayout):
		return teslaRemovalLayout, ""
	}
	return teslaReadFloor, ""
}

func teslaVersionBelow(version, other [3]uint64) bool {
	for i, v := range version {
		if v != other[i] {
			return v < other[i]
		}
	}
	return false
}

func (profile Gen3HSCProfile) currentLimitLayout() ([3]uint64, string) {
	return currentLimitLayoutOf(profile.Version())
}

// documentedCurrentLimitLayout reports the layout of 26.34.0 or 26.42.0.
func (profile Gen3HSCProfile) documentedCurrentLimitLayout() bool {
	layout, refusal := profile.currentLimitLayout()
	return refusal == "" && layout != teslaReadFloor
}

// provisionalRequestBody is the t25 of a request with its encoded values. A nil
// body without an error is the release whose current the installation settings
// give.
func provisionalRequestBody(layout [3]uint64, input ProvisionalCurrentLimitRequest) (ProvisionalCurrentLimitRequest, []byte, error) {
	refuse := func(reason string) (ProvisionalCurrentLimitRequest, []byte, error) {
		return ProvisionalCurrentLimitRequest{}, nil, fmt.Errorf("%w: %s", modbusreg.ErrQualifiedFunctionNoSend, reason)
	}
	switch {
	case input.Release && input != (ProvisionalCurrentLimitRequest{Release: true}):
		return refuse("a release states no current, lifetime or inhibit")
	case input.Release && layout == teslaInstallationLayout:
		return input, nil, nil
	case input.Release && layout == teslaRemovalLayout:
		removal := ProvisionalCurrentLimitRequest{}
		return removal, encodeTeslaProvisionalBody(removal), nil
	case input.Release:
		return refuse("the release of this layout is a limit of the configured current")
	case input.LimitCurrentMaxAmps == 0:
		input = ProvisionalCurrentLimitRequest{LimitCurrentMaxAmps: teslaGen3MinCurrentAmps, LimitTimeoutSeconds: input.LimitTimeoutSeconds, InhibitCharging: true}
	case input.InhibitCharging:
		return refuse("a positive limit requires inhibit false")
	}
	body, err := EncodeTeslaProvisionalCurrentLimitBody(input)
	return input, body, err
}

// The installation query is reserved to the release and to the write of the
// stored maximum current, not a catalog operation or a poll. TEDAPI
// Specification §§6.4.3, 6.6.2 and 7.8.
const teslaProvisionalInstallationQuery FC100Operation = "wc.get_config"

var teslaInstallationQuerySpec = teslaFC100OperationSpec{6, 5, 6}

func (acquisition *Gen3ReadAcquisition) exchangeSpec(operation FC100Operation) teslaFC100OperationSpec {
	if operation == teslaProvisionalInstallationQuery {
		return teslaInstallationQuerySpec
	}
	spec := teslaFC100OperationSpecs[operation]
	if operation == FC100OperationWCSetProvisional && acquisition.config.Gen3.documentedCurrentLimitLayout() {
		// RS-485 Site Controller Protocol §5.4: the reply can equal the request.
		spec.responseTag = spec.requestTag
	}
	return spec
}

func validateTeslaProvisionalTerminal(record Gen3ReadRecord) error {
	body := record.TerminalBody()
	if record.TerminalTag == record.RequestTag {
		_, err := decodeTeslaProvisionalFields(body, false)
		return err
	}
	if len(body) != 0 {
		return fmt.Errorf("t26 body is not empty")
	}
	return nil
}

// queryInstallationSettings sends one t5 in the reservation of the caller.
func (acquisition *Gen3ReadAcquisition) queryInstallationSettings(ctx context.Context) (Gen3ReadRecord, error) {
	request, err := buildTeslaOperationRequest(teslaInstallationQuerySpec, nil)
	if err != nil {
		return Gen3ReadRecord{}, err
	}
	return acquisition.mutationExchange(ctx, teslaProvisionalInstallationQuery, request, modbus.DefaultPrivateFunctionResponsePolicy()), nil
}

// releaseAtInstallationCurrent reads the installation settings and sends their
// current as the release, in the reservation of the caller. The current of the
// t28 is not the configured current of this layout.
func (acquisition *Gen3ReadAcquisition) releaseAtInstallationCurrent(ctx context.Context, result ProvisionalCurrentLimitResult) (ProvisionalCurrentLimitResult, error) {
	record, err := acquisition.queryInstallationSettings(ctx)
	if err != nil {
		return result.reject(err)
	}
	result.Prerequisite = record
	var amps int32
	var present bool
	if result.Prerequisite.State == Gen3ReadEvidenceAck {
		amps, present, err = decodeTeslaPersistentSettingsBody(result.Prerequisite.TerminalBody())
	}
	input := ProvisionalCurrentLimitRequest{LimitCurrentMaxAmps: uint32(amps), LimitTimeoutSeconds: teslaReleaseTimeoutSeconds}
	if err != nil || !present || amps < int32(teslaGen3MinCurrentAmps) {
		// A query that was never sent asked the station nothing.
		result.NoConfiguredCurrent = result.Prerequisite.RequestID != 0
		return result.reject(fmt.Errorf("%w: the installation settings give no configured current for the release", modbusreg.ErrQualifiedFunctionNoSend))
	}
	body, err := EncodeTeslaProvisionalCurrentLimitBody(input)
	if err != nil {
		return result.reject(err)
	}
	return acquisition.exchangeProvisionalSet(ctx, input, body, result)
}
