package pkgbuild

import (
	"strings"
	"testing"
)

// validManifestFixture is a complete schema-1 manifest that satisfies every
// structural and truthfulness rule without needing packaged bytes.
func validManifestFixture() Manifest {
	checksum := Checksum{SHA256: strings.Repeat("a", 64), Size: 1}
	return Manifest{
		SchemaVersion:    SchemaVersion,
		Product:          ProductName,
		Channel:          "primary",
		Maturity:         "NOT_RUN",
		OS:               "darwin",
		Arch:             "arm64",
		Version:          "0.1.0",
		Commit:           "0123456789abcdef",
		BuildDate:        "2026-01-02T03:04:05Z",
		BunCompileTarget: MustTarget("darwin/arm64").BunCompileTarget(),
		Toolchain: Toolchain{
			Go:            "go1.25.0",
			Bun:           "1.3.14",
			OpenTUICore:   "0.5.11",
			OpenTUISolid:  "0.5.11",
			SolidJS:       "1.9.15",
			NativePackage: "0.5.11",
		},
		Executables: []Executable{
			{Name: "sluice", Path: "sluice", Checksum: checksum},
			{Name: "router-tui", Path: "router-tui", Checksum: checksum},
		},
		Licenses: LicenseInventory{
			Project: LicenseEntry{Name: ProductName, Path: "LICENSE", Checksum: checksum},
			ThirdParty: []LicenseEntry{
				{Name: "@opentui/core", Path: "licenses/opentui-core", Checksum: checksum},
			},
		},
		NativeResources: []NativeResource{{
			Package:  "@opentui/core-darwin-arm64",
			Version:  "0.5.11",
			Path:     "node_modules/@opentui/core-darwin-arm64/libopentui.dylib",
			SHA256:   strings.Repeat("a", 64),
			Size:     1,
			Embedded: true,
		}},
	}
}

// A package built before the rename remains verifiable: only its schema-1
// product string changed, and new packages must still use the current name.
func TestManifestValidateAcceptsLegacySchemaOneProduct(t *testing.T) {
	manifest := validManifestFixture()
	if err := manifest.Validate(); err != nil {
		t.Fatalf("current product must validate: %v", err)
	}
	manifest.Product = "local-llm-router"
	manifest.Executables[0].Name = "router"
	manifest.Executables[0].Path = "router"
	if err := manifest.Validate(); err != nil {
		t.Fatalf("legacy schema-1 product must remain verifiable: %v", err)
	}
	for _, product := range []string{"local-llm-router-next", "Local-LLM-Router", ""} {
		manifest.Product = product
		if err := manifest.Validate(); err == nil {
			t.Fatalf("unknown product %q must be rejected", product)
		}
	}
}
