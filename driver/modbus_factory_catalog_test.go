package driver

import (
	"slices"
	"testing"

	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/catalog"
)

func TestManagedFactoryDeclaresNativeFamilies(t *testing.T) {
	factory := new(Factory)
	descriptor := factory.Descriptor()
	if err := descriptor.Validate(); err != nil {
		t.Fatal(err)
	}
	if len(descriptor.Kinds) != 1 || descriptor.Kinds[0] != modbusKind || len(descriptor.Families) != 8 {
		t.Fatalf("unexpected descriptor: %+v", descriptor)
	}
	original := descriptor.Families[0].Evidence[0].Statement
	descriptor.Families[0].Evidence[0].Statement = "caller replacement"
	if repeated := factory.Descriptor(); repeated.Families[0].Evidence[0].Statement != original {
		t.Fatal("declared family shared its evidence with the prior descriptor")
	}

	const version = "v0.7.0"
	for _, family := range declaredModbusFamilies(version) {
		if err := family.Validate(); err != nil {
			t.Fatalf("%s: %v", family.FamilyID, err)
		}
		switch family.FamilyID {
		case "huawei-emma", "huawei-sdongle", "huawei-smartlogger", "sunspec-fronius-pv":
			if want := []string{"helianthus.pack.infrastructure@1.0.0", "helianthus.pack.pv@1.0.0", "helianthus.pack.storage@1.1.0"}; !slices.Equal(family.Packs(), want) {
				t.Fatalf("%s packs = %v, want %v", family.FamilyID, family.Packs(), want)
			}
		}
		switch family.FamilyID {
		case "outback-axs":
			t.Fatal("the current release published the OutBack family through the managed catalog")
		case "growatt-protocol-ii", "tesla-legacy-fbe0-fde0":
			if family.Composition != catalog.CompositionNotComposed {
				t.Fatalf("unintegrated family %s claimed composition", family.FamilyID)
			}
		default:
			if family.Composition != catalog.CompositionComposed || family.Module != modbusRegistryModule || family.Version != version {
				t.Fatalf("managed declaration lacks registration evidence: %+v", family)
			}
		}
	}
}
