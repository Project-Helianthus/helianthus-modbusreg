package driver

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/pv"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/storage"
	"github.com/Project-Helianthus/helianthus-modbusreg/sunspec"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func publishSunSpecRTU(ctx context.Context, session *endpointPublicationSession, owner *pv.Publisher, unit byte, snapshot sunspec.ChainSnapshot, reads []modbus.RTUReadEvidence) error {
	stamp, err := session.Prepare(nil)
	if err != nil {
		return err
	}
	// The receipt clock starts at port open. Namespace it by the host source
	// epoch so a new instance cannot reuse the previous port's time domain.
	last := reads[len(reads)-1]
	epoch := fmt.Sprintf("clock:sunspec-rtu:%x", sha256.Sum256([]byte(string(stamp.SourceEpochID)+"\x00"+last.ClockEpoch)))
	evidence, err := json.Marshal(struct {
		Source      semreg.SourceID          `json:"source_id"`
		SourceEpoch semreg.SourceEpochID     `json:"source_epoch_id"`
		Generation  semreg.Uint64            `json:"driver_generation"`
		ClockEpoch  string                   `json:"clock_epoch"`
		Reads       []modbus.RTUReadEvidence `json:"reads"`
	}{stamp.SourceID, stamp.SourceEpochID, stamp.DriverGeneration, epoch, reads})
	if err != nil {
		return err
	}
	template := tcpFactTemplate(stamp, sunSpecEvidence("evidence.sunspec.rtu.register_acquisition", string(evidence)),
		storage.Receipt{Wall: last.ReceiptWall, Mono: last.ReceivedAt, ClockEpoch: epoch})
	publication, err := owner.Publish(pv.Input{SunSpec: []pv.SunSpecUnit{{Unit: unit, Snapshot: snapshot}}, Template: template})
	if err != nil {
		return err
	}
	if err := stageSunSpecPV(ctx, session, owner, stamp, template, publication); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := owner.Register(session.Native(), publication); err != nil {
		return err
	}
	registry := session.Native()
	node, err := registry.Node(semdriver.NodeSpec{Kind: "native.sunspec.rtu.observation", Local: "sunspec-rtu", Contract: "modbus.sunspec/v1"})
	if err != nil {
		return err
	}
	return registry.ReadMember(node, semdriver.MemberSpec{Local: "registers", Schema: "modbus.sunspec.rtu.reads/v1", Mode: "read", Scope: "diagnostic"},
		func(context.Context) ([]byte, error) { return append([]byte(nil), evidence...), nil })
}
