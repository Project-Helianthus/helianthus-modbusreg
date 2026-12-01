// Package infrastructure defines Modbus meter and site row batches.
package infrastructure

import (
	"encoding/binary"
	"fmt"
	wire "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-modbusreg/driver/rows/pv"
	"github.com/Project-Helianthus/helianthus-modbusreg/huawei"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/roweval"
	"strconv"
)

// SiteSelector identifies a point relative to the addressed FC03 group.
type SiteSelector struct {
	Function                           wire.FunctionCode
	GroupOffset, WordOffset, WordCount uint16
}

type sitePoint struct {
	id              string
	register, count uint16
	fact            semreg.DefinitionID
	role            string
}

var emmaEnergyPoints = []sitePoint{
	{"consumption_energy_today", 30324, 2, "", ""},
	{"consumption_energy_total", 30326, 4, "infrastructure.load.energy_consumed", "load"},
	{"grid_feed_in_energy_today", 30330, 2, "", ""},
	{"grid_feed_in_energy_total", 30332, 4, "infrastructure.energy.export", "meter"},
	{"grid_supply_energy_today", 30336, 2, "", ""},
	{"grid_supply_energy_total", 30338, 4, "infrastructure.energy.import", "meter"},
}

// EMMAEnergyRows maps cumulative site energy and retains the three daily
// counters as separate native readings. Its payload starts at register 30324.
func EMMAEnergyRows(policy semreg.PolicyID) roweval.Table[SiteSelector] {
	var table roweval.Table[SiteSelector]
	for _, p := range emmaEnergyPoints {
		const start = 30324
		table.Native = append(table.Native, roweval.NativeRow[SiteSelector]{
			ID: p.id, Unit: "kWh", SpecRef: p.id,
			At: SiteSelector{wire.FunctionReadHoldingRegisters, start, p.register - start, p.count},
			Wire: roweval.Layout{
				BitOffset: (p.register - start) * 16, Width: p.count * 16,
				Codec: "uint", ByteOrder: "big", WordOrder: "high-first", BitOrder: "lsb",
			},
			Decode: roweval.Convert{Numeric: &roweval.Affine{Num: 1, Den: 100}},
		})
		if p.fact == "" {
			continue
		}
		binding := infrastructureBinding(p.id, p.id, p.fact, p.role, "unit.joule", policy)
		binding.Read.ToRegistry.Numeric = &roweval.Affine{Num: 3600000, Den: 1}
		table.Bindings = append(table.Bindings, binding)
	}
	return table
}

// SiteDescriptors supplies the read-only codecs for site registers.
func SiteDescriptors() roweval.Descriptors[SiteSelector] {
	return pv.RegisterReadDescriptors[SiteSelector]()
}

// SDonglePlantPowerRows maps consumption and retains native DC and grid power.
func SDonglePlantPowerRows(policy semreg.PolicyID) roweval.Table[SiteSelector] {
	const group = 37498
	table := roweval.Table[SiteSelector]{
		Native: []roweval.NativeRow[SiteSelector]{
			sitePowerRow("plant_dc_input_power", group, 0, "uint"),
			sitePowerRow("plant_consumption_power", group, 2, "uint"),
			sitePowerRow("grid_exchange_power", group, 4, "int"),
		},
	}
	load := infrastructureBinding("plant_consumption_power", "plant_consumption_power", "infrastructure.load.active_power", "load", "unit.watt", policy)
	load.Read.ToRegistry.Numeric = &roweval.Affine{Num: 1000, Den: 1}
	table.Bindings = append(table.Bindings, load)
	return table
}

// SDongleGridDirectionRows selects the directional binding using the PCC
// sample from the same plant observation. Positive is import.
func SDongleGridDirectionRows(payload []byte, policy semreg.PolicyID) (roweval.Table[SiteSelector], error) {
	if len(payload) < 12 {
		return roweval.Table[SiteSelector]{}, fmt.Errorf("plant power group is missing the PCC sample")
	}
	sample := int32(binary.BigEndian.Uint32(payload[8:12]))
	const group = 37498
	const id = "grid_exchange_power"
	table := roweval.Table[SiteSelector]{Native: []roweval.NativeRow[SiteSelector]{sitePowerRow(id, group, 4, "int")}}
	fact, watts := semreg.DefinitionID("infrastructure.power.import_active"), int64(1000)
	switch {
	case sample < 0:
		fact, watts = "infrastructure.power.export_active", -1000
	case sample == 0:
		fact = "infrastructure.power.pcc"
	}
	binding := infrastructureBinding(id, id, fact, "grid_connection", "unit.watt", policy)
	binding.Read.ToRegistry.Numeric = &roweval.Affine{Num: watts, Den: 1}
	table.Bindings = []roweval.BindingRow{binding}
	return table, nil
}

func sitePowerRow(id string, group, offset uint16, codec string) roweval.NativeRow[SiteSelector] {
	return roweval.NativeRow[SiteSelector]{
		ID: id, Unit: "kW", SpecRef: id,
		At: SiteSelector{wire.FunctionReadHoldingRegisters, group, offset, 2},
		Wire: roweval.Layout{BitOffset: offset * 16, Width: 32, Codec: codec,
			ByteOrder: "big", WordOrder: "high-first", BitOrder: "lsb",
		},
		Decode: roweval.Convert{Numeric: &roweval.Affine{Num: 1, Den: 1000}},
	}
}

// EMMASitePowerRows projects site consumption and retains the raw signed PCC.
// The optional PCC binding uses the direction of the same cycle's DD05 result.
func EMMASitePowerRows(exchange huawei.EMMASitePowerReading, policy semreg.PolicyID) roweval.Table[SiteSelector] {
	const group = 30354
	const grid = "grid_exchange_power"
	const consumption = "site_consumption_power"
	table := roweval.Table[SiteSelector]{Native: []roweval.NativeRow[SiteSelector]{
		sitePowerRow("site_pv_power", group, 0, "uint"),
		sitePowerRow(consumption, group, 2, "uint"),
		sitePowerRow(grid, group, 4, "int"),
	}}
	load := infrastructureBinding(consumption, consumption, "infrastructure.load.active_power", "load", "unit.watt", policy)
	load.Read.ToRegistry.Numeric = &roweval.Affine{Num: 1000, Den: 1}
	table.Bindings = append(table.Bindings, load)
	if !exchange.Derived || exchange.Availability != huawei.FactValue || exchange.Offset != 30358 {
		return table
	}
	var fact semreg.DefinitionID
	coefficient := exchange.Value.Coefficient
	switch exchange.Direction {
	case huawei.EMMASitePowerImport:
		fact = "infrastructure.power.import_active"
	case huawei.EMMASitePowerExport:
		fact = "infrastructure.power.export_active"
		coefficient = -coefficient
	default:
		return table
	}
	binding := infrastructureBinding(grid, grid, fact, "grid_connection", "unit.watt", policy)
	binding.Read.ToRegistry.Hook = "derived_pcc"
	table.Bindings = append(table.Bindings, binding)
	table.Hooks = map[string]roweval.RowHook{"derived_pcc": func(_ roweval.DetachedInputs, _ roweval.RowID, _ roweval.Direction, _ roweval.TypedValue) (roweval.DerivedValue, roweval.Reason) {
		value := semreg.Decimal{Coefficient: strconv.FormatInt(coefficient, 10), Exponent10: int32(exchange.Value.Exponent) + 3}
		if value.Coefficient == "0" {
			value.Exponent10 = 0
		} else {
			for value.Exponent10 < 18 && value.Coefficient[len(value.Coefficient)-1] == '0' {
				value.Coefficient = value.Coefficient[:len(value.Coefficient)-1]
				value.Exponent10++
			}
		}
		return roweval.DerivedValue{Value: semreg.Value{
			Kind: semreg.ValueQuantity, Quantity: &semreg.Quantity{Number: value, Unit: "unit.watt"},
		}}, ""
	}}
	return table
}
