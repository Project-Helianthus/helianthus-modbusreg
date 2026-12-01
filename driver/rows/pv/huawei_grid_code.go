package pv

import (
	"strconv"
	"strings"

	wire "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-modbusreg/huawei"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/roweval"
)

// HuaweiGridCodeSelector identifies a card's exact native FC03 read.
type HuaweiGridCodeSelector struct {
	Function                       wire.FunctionCode
	Address, WordCount, Occurrence uint16
	WireType                       string
}

// HuaweiGridCodeRows exposes readable native rows and the original namespace
// settings for manual operations. The settings retain raw block access and
// determine access from the selected card.
func HuaweiGridCodeRows(card string) (roweval.Table[HuaweiGridCodeSelector], []huawei.GridCodeSetting) {
	var table roweval.Table[HuaweiGridCodeSelector]
	var settings []huawei.GridCodeSetting
	for _, setting := range huawei.GridCodeSettings() {
		if setting.Card != card {
			continue
		}
		settings = append(settings, setting)
		fn, address, width, err := setting.ReadSpan()
		if err != nil {
			continue
		}
		codec := "uint"
		if strings.HasPrefix(setting.Type, "I") {
			codec = "int"
		}
		id := setting.Key + "." + strconv.Itoa(int(address))
		if setting.Occurrence != 0 {
			id += "." + strconv.Itoa(int(setting.Occurrence))
		}
		p := roweval.NativeRow[HuaweiGridCodeSelector]{
			ID: id, Unit: setting.Unit, SpecRef: setting.Key,
			At:   HuaweiGridCodeSelector{wire.FunctionCode(fn), address, width, setting.Occurrence, setting.Type},
			Wire: roweval.Layout{Width: 16 * width, Codec: codec, ByteOrder: "big", WordOrder: "high-first", BitOrder: "lsb"},
		}
		switch setting.Type {
		case "MLD", "BYTES":
			addGridCodeRawHook(&table, &p, 0, int(width))
		default:
			if gain, ok := setting.IntegerGain(); ok && gain != 1 {
				p.Decode.Numeric = &roweval.Affine{Num: 1, Den: int64(gain)}
			}
		}
		table.Native = append(table.Native, p)
	}
	return table, settings
}
