package coreruntime_test

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"sluice/internal/coreruntime"
	"sluice/internal/lifecycle"
)

func manifestFixture(t *testing.T, name string) []byte {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime caller unavailable")
	}
	raw, err := os.ReadFile(filepath.Join(filepath.Dir(file), "..", "..", "testdata", "core-lifecycle", "manifests", name))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func decodeManifest(t *testing.T, name string) coreruntime.Manifest {
	t.Helper()
	manifest, err := coreruntime.DecodeManifest(manifestFixture(t, name))
	if err != nil {
		t.Fatal(err)
	}
	return manifest
}

func requireCompatibilityCode(t *testing.T, err error, code string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected %s, got nil", code)
	}
	var compat *coreruntime.CompatibilityError
	if !errors.As(err, &compat) || compat.Code != code {
		t.Fatalf("expected %s, got %v", code, err)
	}
}

func TestManifestFixturesAndStrictDecoding(t *testing.T) {
	source := decodeManifest(t, "source-v1.json")
	target := decodeManifest(t, "target-v1.json")
	// The source/target pair fixtures deliberately preserve the pre-v6 format
	// facts of that historical release pair; formats.json tracks the current
	// build contract instead.
	if source.Formats != target.Formats || source.Formats.RouterJSON != "router-json-v1" {
		t.Fatalf("legacy pair fixture formats drifted: %+v %+v", source.Formats, target.Formats)
	}
	if source.Build.BuildID != "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc" {
		t.Fatalf("source build %+v", source.Build)
	}
	if target.Pairing.SourceBuildID != source.Build.BuildID || target.Pairing.Evidence == "" {
		t.Fatalf("target pairing %+v", target.Pairing)
	}

	contract, err := coreruntime.DecodeAppContract(manifestFixture(t, "app-contract.json"))
	if err != nil {
		t.Fatal(err)
	}
	if contract.Version != target.Build.Version || contract.Commit != target.Build.Commit || contract.CodeSHA256 != target.Build.CodeSHA256 {
		t.Fatalf("app contract identity %+v", contract)
	}
	if contract.Formats != target.Formats || contract.Pairing.Evidence == "" {
		t.Fatalf("app contract metadata %+v", contract)
	}

	bad := []string{
		"manifest-unknown-field.json",
		"manifest-duplicate-key.json",
		"manifest-missing-format.json",
		"app-contract-missing-code.json",
	}
	for _, name := range bad {
		t.Run(name, func(t *testing.T) {
			var err error
			if strings.HasPrefix(name, "app-contract") {
				_, err = coreruntime.DecodeAppContract(manifestFixture(t, name))
			} else {
				_, err = coreruntime.DecodeManifest(manifestFixture(t, name))
			}
			if err == nil {
				t.Fatal("accepted malformed fixture")
			}
		})
	}

	t.Run("unknown fields and illegal app-only fields are rejected", func(t *testing.T) {
		doc := map[string]any{}
		if err := json.Unmarshal(manifestFixture(t, "app-contract.json"), &doc); err != nil {
			t.Fatal(err)
		}
		doc["binary_sha256"] = target.Build.BinarySHA256
		_, err := coreruntime.DecodeAppContract(mustJSON(t, doc))
		if err == nil {
			t.Fatal("app contract accepted final binary digest")
		}
	})

	t.Run("manifest strict required fields", func(t *testing.T) {
		base := map[string]any{}
		if err := json.Unmarshal(manifestFixture(t, "source-v1.json"), &base); err != nil {
			t.Fatal(err)
		}
		mutations := map[string]func(map[string]any){
			"missing auto eligible": func(doc map[string]any) { delete(doc, "auto_eligible") },
			"wrong os":              func(doc map[string]any) { doc["os"] = "linux" },
			"wrong arch":            func(doc map[string]any) { doc["arch"] = "amd64" },
			"wrong minimum system":  func(doc map[string]any) { doc["min_system"] = "15.0" },
			"wrong migration digest": func(doc map[string]any) {
				doc["formats"].(map[string]any)["migration_ledger_sha256"] = "not-a-digest"
			},
			"mismatched build ID": func(doc map[string]any) {
				doc["build"].(map[string]any)["build_id"] = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-" + strings.Repeat("0", 64)
			},
			"unknown control contract": func(doc map[string]any) {
				doc["control_contract"].(map[string]any)["snapshot"] = "snapshot-v2"
			},
		}
		for name, mutate := range mutations {
			t.Run(name, func(t *testing.T) {
				doc := deepCopy(t, base)
				mutate(doc)
				if _, err := coreruntime.DecodeManifest(mustJSON(t, doc)); err == nil {
					t.Fatal("accepted malformed manifest")
				}
			})
		}
	})

	t.Run("oversized manifest is rejected", func(t *testing.T) {
		raw := []byte(`{"schema_version":1,"padding":"` + strings.Repeat("x", lifecycle.MaxFrameBytes) + `"}`)
		if _, err := coreruntime.DecodeManifest(raw); err == nil {
			t.Fatal("accepted oversized manifest")
		}
	})
}

func TestCoordinationCapabilityFixtures(t *testing.T) {
	contract, err := coreruntime.DecodeAppContract(manifestFixture(t, "coordination/app-contract.json"))
	if err != nil {
		t.Fatal(err)
	}
	manifest := decodeManifest(t, "coordination/runtime-manifest.json")
	declared := lifecycle.RuntimeCapabilities()
	if !reflect.DeepEqual(contract.Capabilities, declared) {
		t.Fatalf("coordination contract capabilities = %v, want %v", contract.Capabilities, declared)
	}
	if !reflect.DeepEqual(manifest.Capabilities, declared) {
		t.Fatalf("coordination manifest capabilities = %v, want %v", manifest.Capabilities, declared)
	}
	if contract.Version != manifest.Build.Version || contract.Commit != manifest.Build.Commit ||
		contract.CodeSHA256 != manifest.Build.CodeSHA256 || contract.Pairing != manifest.Pairing {
		t.Fatalf("coordination fixtures disagree: contract=%+v manifest=%+v", contract, manifest)
	}
	if !manifest.AutoEligible || !manifest.Build.Official() {
		t.Fatalf("coordination fixture is not an eligible official build: %+v", manifest)
	}

	// The pre-coordination fixtures stay a maintenance-only v1 declaration.
	for _, name := range []string{"source-v1.json", "target-v1.json"} {
		old := decodeManifest(t, name)
		for _, capability := range []string{
			lifecycle.CapabilityManagerOwnedCustomV1,
			lifecycle.CapabilityManagerHandoffClaimV1,
			lifecycle.CapabilityManagerOperationResultV1,
		} {
			if hasCapabilityForTest(old.Capabilities, capability) {
				t.Fatalf("legacy fixture %s gained %q", name, capability)
			}
		}
	}
}

func hasCapabilityForTest(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func TestRuntimeCompatibilityRequiresVerifiedPair(t *testing.T) {
	source := decodeManifest(t, "source-v1.json")
	target := decodeManifest(t, "target-v1.json")
	live := target.Formats

	if err := coreruntime.Compatible(source, target, live); err != nil {
		t.Fatalf("verified pair rejected: %v", err)
	}

	t.Run("unknown format", func(t *testing.T) {
		broken := target
		broken.Formats.ConfigTOML = ""
		requireCompatibilityCode(t, coreruntime.Compatible(source, broken, live), coreruntime.CodeFormatUnknown)

		unknown := target
		unknown.Formats.ConfigTOML = "toml-v999"
		requireCompatibilityCode(t, coreruntime.Compatible(source, unknown, live), coreruntime.CodeFormatMismatch)
	})

	t.Run("migration difference", func(t *testing.T) {
		migrated := target
		migrated.Formats.MigrationLedgerSHA256 = strings.Repeat("0", 64)
		requireCompatibilityCode(t, coreruntime.Compatible(source, migrated, live), coreruntime.CodeMigrationRequired)

		sourceMigrated := source
		sourceMigrated.Formats.RouterJSON = "router-json-v2"
		requireCompatibilityCode(t, coreruntime.Compatible(sourceMigrated, target, live), coreruntime.CodeFormatMismatch)
	})

	t.Run("unverified pair", func(t *testing.T) {
		unverified := decodeManifest(t, "target-unverified.json")
		if err := coreruntime.Compatible(source, unverified, live); err == nil {
			t.Fatal("unverified pair accepted")
		}
		requireCompatibilityCode(t, coreruntime.Compatible(source, unverified, live), coreruntime.CodePairUnverified)

		wrongSource := target
		wrongSource.Pairing.SourceBuildID = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb-" + strings.Repeat("0", 64)
		requireCompatibilityCode(t, coreruntime.Compatible(source, wrongSource, live), coreruntime.CodePairUnverified)
	})

	t.Run("same version and API alone do not pass", func(t *testing.T) {
		onlyVersion := target
		onlyVersion.Build.Version = source.Build.Version
		onlyVersion.ManagerIPC = source.ManagerIPC
		onlyVersion.Pairing = lifecycle.Pairing{}
		requireCompatibilityCode(t, coreruntime.Compatible(source, onlyVersion, live), coreruntime.CodePairUnverified)
	})

	t.Run("live format drift requires migration", func(t *testing.T) {
		drifted := live
		drifted.MigrationLedgerSHA256 = strings.Repeat("1", 64)
		requireCompatibilityCode(t, coreruntime.Compatible(source, target, drifted), coreruntime.CodeMigrationRequired)
	})

	t.Run("missing maintenance capability", func(t *testing.T) {
		incapable := target
		incapable.Capabilities = []string{lifecycle.CapabilityIdleStop, lifecycle.CapabilityForceStop}
		requireCompatibilityCode(t, coreruntime.Compatible(source, incapable, live), coreruntime.CodeCapabilityMissing)
	})

	t.Run("custom build is not an automatic candidate", func(t *testing.T) {
		custom := target
		custom.AutoEligible = false
		requireCompatibilityCode(t, coreruntime.Compatible(source, custom, live), coreruntime.CodeNotEligible)
	})
}

func mustJSON(t *testing.T, value any) []byte {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func deepCopy(t *testing.T, value map[string]any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}
