package driver

import (
	"encoding/json"
	"runtime/debug"

	"github.com/Project-Helianthus/helianthus-modbusreg/driverdata/families"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/catalog"
)

const modbusRegistryModule = "github.com/Project-Helianthus/helianthus-modbusreg"

func declaredModbusFamilies(moduleVersion string) []catalog.Family {
	records := families.Records()
	families := make([]catalog.Family, 0, len(records))
	for _, record := range records {
		var family catalog.Family
		if err := json.Unmarshal(record, &family); err != nil {
			panic(err) // The compiled source is validated by TestModbusFamilyRecordsValidate.
		}
		if family.FamilyID == "outback-axs" {
			continue // The gateway's 0.7 OutBack status path keeps its existing owner.
		}
		switch family.FamilyID {
		case "huawei-emma", "huawei-sdongle", "huawei-smartlogger", "sunspec-fronius-pv":
			family.FurtherSemanticPacks = []string{family.SemanticPack, "helianthus.pack.storage@1.1.0"}
			family.SemanticPack = "helianthus.pack.infrastructure@1.0.0"
		}
		if moduleVersion != "" && managedModbusFamily(family.FamilyID) {
			family.Composition = catalog.CompositionComposed
			family.CompositionVerified = true
			family.Module = modbusRegistryModule
			family.Version = moduleVersion
		}
		families = append(families, family)
	}
	return families
}

func managedModbusFamily(id string) bool {
	switch id {
	case "growatt-bms-rs485-v202", "growatt-protocol-ii", "huawei-emma", "huawei-sdongle", "huawei-smartlogger",
		"sunspec-fronius-pv", "tesla-gen3-evse", "tesla-legacy-fbe0-fde0":
		return true
	default:
		return false
	}
}

func modbusRegistryVersion() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return ""
	}
	if info.Main.Path == modbusRegistryModule && info.Main.Version != "(devel)" {
		return info.Main.Version
	}
	for _, module := range info.Deps {
		if module.Path == modbusRegistryModule && module.Replace == nil && module.Version != "(devel)" {
			return module.Version
		}
	}
	return ""
}
