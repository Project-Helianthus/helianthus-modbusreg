package driver

import (
	"context"
	"errors"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
	modbusreg "github.com/Project-Helianthus/helianthus-modbusreg"
	"github.com/Project-Helianthus/helianthus-modbusreg/fronius"
	"github.com/Project-Helianthus/helianthus-modbusreg/sunspec"
)

func (i *sunSpecRTUInstance) AdmitRTURead(candidate modbus.RTUReadAdmissionRequest) bool {
	want := i.pending.Load()
	if want == nil || i.fenced.Load() || candidate.Generation == 0 {
		return false
	}
	return matchesSunSpecRTURead(*want, candidate)
}

func matchesSunSpecRTURead(want, actual modbus.RTUReadAdmissionRequest) bool {
	if want.Generation == 0 {
		want.Generation = actual.Generation
	}
	return want == actual
}

func (i *sunSpecRTUInstance) acquireSunSpecRTU(ctx context.Context) (sunspec.ChainSnapshot, []modbus.RTUReadEvidence, error) {
	if i.needsRecover {
		if err := i.endpoint.Recover(ctx); err != nil {
			return sunspec.ChainSnapshot{}, nil, err
		}
		i.needsRecover = false
	}
	i.cycle++
	chain := sunspec.NewChain(i.config.chain)
	var generation uint64
	var receipts []modbus.RTUReadEvidence
	for {
		requests := chain.NextRequests()
		if len(requests) != 1 {
			return sunspec.ChainSnapshot{}, nil, errors.New("SunSpec RTU requires one pending chain read")
		}
		request := requests[0]
		want := modbus.RTUReadAdmissionRequest{
			Endpoint: string(i.instance), UnitID: i.config.options.UnitID, Generation: generation,
			Function: modbus.FunctionReadHoldingRegisters, Offset: request.Address(), Quantity: request.WordCount(),
		}
		view, receipt, err := i.readSunSpecRTU(ctx, want)
		if err != nil {
			return sunspec.ChainSnapshot{}, nil, err
		}
		if len(receipts) != 0 && receipt.ClockEpoch != receipts[0].ClockEpoch {
			return sunspec.ChainSnapshot{}, nil, errors.New("SunSpec RTU chain has mixed clock epochs")
		}
		generation = receipt.Generation
		receipts = append(receipts, receipt)
		snapshot, err := chain.AdmitReplay(request, view)
		if err != nil {
			return sunspec.ChainSnapshot{}, nil, err
		}
		if _, complete := snapshot.WireChain(); complete {
			return snapshot, receipts, validateSunSpecRTUInverter(snapshot)
		}
	}
}

func (i *sunSpecRTUInstance) readSunSpecRTU(ctx context.Context, want modbus.RTUReadAdmissionRequest) (modbusreg.LogicalViewSnapshot, modbus.RTUReadEvidence, error) {
	if i.fenced.Load() {
		return modbusreg.LogicalViewSnapshot{}, modbus.RTUReadEvidence{}, context.Canceled
	}
	if err := ctx.Err(); err != nil {
		return modbusreg.LogicalViewSnapshot{}, modbus.RTUReadEvidence{}, err
	}
	request, err := modbus.NewReadRegistersRequest(want.Function, want.Offset, want.Quantity)
	if err != nil {
		return modbusreg.LogicalViewSnapshot{}, modbus.RTUReadEvidence{}, err
	}
	i.pending.Store(&want)
	_, receipt, err := i.endpoint.Read(ctx, want.UnitID, request)
	i.pending.Store(nil)
	if err != nil {
		i.needsRecover = receipt.TerminalOutcome == "transport_fault" || receipt.TerminalOutcome == "write_fault"
		return modbusreg.LogicalViewSnapshot{}, receipt, err
	}
	view, err := sunSpecRTUView(want, receipt, i.cycle)
	return view, receipt, err
}

func sunSpecRTUView(want modbus.RTUReadAdmissionRequest, receipt modbus.RTUReadEvidence, cycle uint64) (modbusreg.LogicalViewSnapshot, error) {
	actual := modbus.RTUReadAdmissionRequest{
		Endpoint: receipt.Endpoint, UnitID: receipt.UnitID, Generation: receipt.Generation, Function: receipt.Function,
		Offset: receipt.Offset, Quantity: receipt.Quantity,
	}
	if !matchesSunSpecRTURead(want, actual) || actual.Generation == 0 || !receipt.IntegrityValid || !receipt.Current ||
		receipt.TerminalOutcome != "success" || receipt.ReceiptWall.IsZero() || receipt.ClockEpoch == "" ||
		receipt.ReceivedAt < receipt.SentAt || len(receipt.RequestADU) == 0 {
		return modbusreg.LogicalViewSnapshot{}, errors.New("SunSpec RTU read lacks current matching exchange evidence")
	}
	return modbusreg.NewLogicalViewSnapshot(modbusreg.LogicalViewRecord{
		LogicalViewID: receipt.RequestID, PhysicalRequestID: receipt.RequestID, WireResponseID: receipt.RequestID,
		Endpoint: receipt.Endpoint, Transport: modbusreg.TransportRTU, TransportGeneration: receipt.Generation, UnitID: receipt.UnitID,
		RequestedFunction: receipt.Function, ReceivedFunction: receipt.Function, Table: modbusreg.HoldingRegisters,
		PhysicalOffset: receipt.Offset, PhysicalWordCount: receipt.Quantity, AuthorizationScope: "sunspec-rtu.inverter.read",
		PollGeneration: cycle, DeadlineIdentity: cycle,
		LogicalOffset: receipt.Offset, LogicalWordCount: receipt.Quantity, SliceWordCount: receipt.Quantity,
		Words: receipt.Words, WireResponseBytes: receipt.ResponseADU,
	})
}

func validateSunSpecRTUInverter(snapshot sunspec.ChainSnapshot) error {
	common := snapshot.ByModelID(1)
	if len(common) != 1 || common[0].Ordinal != 1 {
		return errors.New("SunSpec RTU requires one opening Common model")
	}
	decisions, err := fronius.EvaluateSunSpecCapabilities(snapshot)
	if err != nil {
		return err
	}
	for _, decision := range decisions {
		if decision.Admitted() && decision.ProfileID() == sunspec.InverterMonitoringCapabilityID {
			return nil
		}
	}
	return errors.New("SunSpec RTU requires a valid Common identity and inverter monitoring data")
}
