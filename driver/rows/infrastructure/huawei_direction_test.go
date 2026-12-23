package infrastructure

import (
	"encoding/binary"
	"fmt"
	"math/big"
	"slices"
	"testing"

	"github.com/Project-Helianthus/helianthus-modbusreg/huawei"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	infra "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/packs/infrastructure"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/roweval"
)

// Every signed meter row reads one sign for one flow: positive into the
// premises. A group whose sign is not stated keeps the register's value and
// carries the mark.
func TestHuaweiMeterRowsDirection(t *testing.T) {
	const policy = "infrastructure.telemetry.v1"
	roles := roweval.Roles{Subjects: map[string]roweval.RoleBinding{}, Catalog: []semreg.DefinitionIndex{infra.New().Definitions()}}
	coordinates := map[string]string{}
	for _, role := range []string{"grid_connection", "meter", "phase", "line_pair"} {
		roles.Subjects[role] = roweval.RoleBinding{ServiceInstance: semreg.ServiceInstanceID("service.synthetic." + role)}
		coordinates[role+"-resource"] = "resource:synthetic-" + role
	}
	stated, unknown := []huawei.MeterPolarity{huawei.MeterPolarityExportPositive}, []huawei.MeterPolarity{huawei.MeterPolarityUnknown}
	for _, tc := range []struct {
		name                  string
		group, address, words uint16
		polarity              []huawei.MeterPolarity
		// value is the published value of a register of 1500.
		value    string
		unstated bool
	}{
		{"child-meter-power", 37101, 37113, 2, nil, "-1500", false},
		{"child-meter-power-factor", 37101, 37117, 1, nil, "-1.5", false},
		{"child-meter-phase-a", 37126, 37132, 2, nil, "-1500", false},
		{"child-meter-phase-b", 37126, 37134, 2, nil, "-1500", false},
		{"child-meter-phase-c", 37126, 37136, 2, nil, "-1500", false},
		{"logger-power-stated", 32260, 32278, 2, stated, "-1500", false},
		{"logger-power-factor-stated", 32260, 32284, 1, stated, "-1.5", false},
		{"logger-phase-a-stated", 32335, 32335, 2, stated, "-1500", false},
		{"logger-phase-b-stated", 32335, 32337, 2, stated, "-1500", false},
		{"logger-phase-c-stated", 32335, 32339, 2, stated, "-1500", false},
		{"logger-power-unknown", 32260, 32278, 2, unknown, "1500", true},
		{"logger-power-without-grade", 32260, 32278, 2, nil, "1500", true},
		{"logger-power-factor-unknown", 32260, 32284, 1, unknown, "1.5", true},
		{"logger-phase-a-unknown", 32335, 32335, 2, unknown, "1500", true},
		{"sensor-power", 31639, 31657, 2, stated, "1500", true},
		{"sensor-power-factor", 31661, 31661, 2, nil, "1.5", true},
		{"sensor-phase-a", 31661, 31665, 2, nil, "1500", true},
		{"sensor-phase-b", 31661, 31667, 2, nil, "1500", true},
		{"sensor-phase-c", 31661, 31669, 2, nil, "1500", true},
	} {
		for _, register := range []int32{1500, -1500} {
			t.Run(fmt.Sprintf("%s/%d", tc.name, register), func(t *testing.T) {
				offset := tc.address - tc.group
				payload := make([]byte, 2*int(offset+tc.words))
				if tc.words == 1 {
					binary.BigEndian.PutUint16(payload[2*offset:], uint16(int16(register)))
				} else {
					binary.BigEndian.PutUint32(payload[2*offset:], uint32(register))
				}
				got, err := EvaluateHuaweiMeter(tc.group, roweval.Acquired[SiteSelector]{
					Selector: SiteSelector{3, tc.group, offset, tc.words}, Payload: payload,
					Template: testCandidate(policy, payload), Coordinates: coordinates, Roles: roles, Descriptors: SiteDescriptors(),
				}, tc.polarity...)
				if err != nil || got.Candidate == nil {
					t.Fatalf("%+v %v", got, err)
				}
				number := got.Candidate.Value.Quantity.Number
				value, ok := new(big.Rat).SetString(fmt.Sprintf("%se%d", number.Coefficient, number.Exponent10))
				want, _ := new(big.Rat).SetString(tc.value)
				if register < 0 {
					want.Neg(want)
				}
				if !ok || value.Cmp(want) != 0 {
					t.Fatalf("value %+v, want %s", number, want.RatString())
				}
				if marked := slices.Contains(got.Candidate.Quality.Reasons, semreg.ReasonDirectionUnstated); marked != tc.unstated {
					t.Fatalf("reasons %v", got.Candidate.Quality.Reasons)
				}
			})
		}
	}
}
