package limits

import (
	"context"
	"testing"

	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/operation"
)

// A setting of an unmanaged package publishes no constraint, so the present
// value does not limit the next one. The range of the route does.

func requireAdmitted(t *testing.T, result operation.Outcome, delivery operation.DeliveryState) {
	t.Helper()
	if result != operation.OutcomeApplied || delivery != operation.DeliverySent {
		t.Fatalf("new value: outcome %s delivery %s", result, delivery)
	}
}

func requireOutsideRange(t *testing.T, result operation.Outcome, delivery operation.DeliveryState) {
	t.Helper()
	if result != operation.OutcomeRejected || delivery != operation.DeliveryNotSent {
		t.Fatalf("outside range: outcome %s delivery %s", result, delivery)
	}
}

// The inverter reports 4 kW applied and 8 kW maximum.
func TestSunSpecPvAdmitsANewValueInsideTheRouteRange(t *testing.T) {
	link := listenPair(t, "")
	_, family := openSunSpecPv(t, link)
	for _, outside := range []semreg.TypedField{wattsArg("9", 3), wattsArg("-1", 0)} {
		refused := invokeSunSpec(t, family, outside)
		requireOutsideRange(t, refused.KernelOutcome, refused.Delivery)
	}
	if frames := link.peer.writtenFrames(); len(frames) != 0 {
		t.Fatalf("refused values wrote %d frames", len(frames))
	}
	admitted := invokeSunSpec(t, family, wattsArg("2", 3))
	requireAdmitted(t, admitted.KernelOutcome, admitted.Delivery)
}

// The inverter reports 3 kW. Its queried maximum is 10 kW.
func TestHuaweiActiveAdmitsANewValueInsideTheRouteRange(t *testing.T) {
	link := listenActive(t, "", 3000)
	_, family := openActive(t, link, []ActiveInverter{{Unit: 1, Label: "ma", Card: "MA-V200", Path: "EMMA", QueriedMaximum: watts10000()}})
	for _, outside := range []semreg.TypedField{wattsArg("11", 3), wattsArg("-1", 0)} {
		refused := invokeActive(t, family, outside)
		requireOutsideRange(t, refused.KernelOutcome, refused.Delivery)
	}
	if frames := link.peer.writtenFrames(); len(frames) != 0 {
		t.Fatalf("refused values wrote %d frames", len(frames))
	}
	admitted := invokeActive(t, family, wattsArg("7", 3))
	if admitted.Delivery != operation.DeliverySent || len(link.peer.writtenFrames()) != 1 {
		t.Fatalf("new value: %+v", admitted)
	}
}

// The plant reports 5 kW. The card states a lower end of -1000 kW.
func TestHuaweiExportAdmitsANewValueInsideTheRouteRange(t *testing.T) {
	link, peer := listenExport(t, "", map[byte][]uint16{1: plantImage(5000)}, exportPlantMode, exportPlantPower, -1)
	family := openExport(t, link, []ExportSystem{{Unit: 1, Label: "inverter", Card: "MC", Path: "S-Dongle"}})
	outside := invokeExport(t, context.Background(), family, nil, exportWattsArg("-2", 6))
	requireOutsideRange(t, outside.KernelOutcome, outside.Delivery)
	assertNoExportWrites(t, link, peer)
	admitted := invokeExport(t, context.Background(), family, nil, exportWattsArg("3", 3))
	requireAdmitted(t, admitted.KernelOutcome, admitted.Delivery)
}

// The battery states 8 kW to charge and to discharge.
func TestSunSpecStorageAdmitsANewValueInsideTheRouteRange(t *testing.T) {
	for _, op := range []struct {
		operation, argument semreg.DefinitionID
	}{{opChargeLimit, argChargeLimit}, {opDischargeLimit, argDischargeLimit}} {
		bank := &storageBank{units: map[uint8][]uint16{1: storageCells("controls")}}
		family := openStorage(t, bank, []Battery{storageBattery()})
		for _, watts := range []semreg.Decimal{{Coefficient: "9", Exponent10: 3}, {Coefficient: "-8"}} {
			field := semreg.TypedField{ID: op.argument, Value: wattsValue(watts)}
			refused := invokeStorage(t, family, op.operation, &field)
			requireOutsideRange(t, refused.KernelOutcome, refused.Delivery)
		}
		if frames := bank.written(); len(frames) != 0 {
			t.Fatalf("%s: refused values wrote %d frames", op.operation, len(frames))
		}
		field := semreg.TypedField{ID: op.argument, Value: wattsValue(semreg.Decimal{Coefficient: "2", Exponent10: 3})}
		admitted := invokeStorage(t, family, op.operation, &field)
		requireAdmitted(t, admitted.KernelOutcome, admitted.Delivery)
	}
}
