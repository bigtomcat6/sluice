//go:build darwin

package coreruntime_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"sluice/internal/coreruntime"
	"sluice/internal/credentials"
	"sluice/internal/lifecycle"
)

func TestV6FormatIdentityChain(t *testing.T) {
	formats := formatsFixture(t)
	if formats.RouterJSON != "router-json-v7+system-one-v1+key-enc-v1+routing-ext-v1" || formats.RouterJSON != credentials.FormatIdentity() {
		t.Fatalf("current formats router_json = %q, owner identity = %q", formats.RouterJSON, credentials.FormatIdentity())
	}

	paths := runtimePaths(t)
	router := filepath.Join(t.TempDir(), "router")
	if err := os.WriteFile(router, machoFixture(t, "router-unsigned"), 0o755); err != nil {
		t.Fatal(err)
	}
	settings := filepath.Join(t.TempDir(), "settings.json")
	writeJSON(t, settings, map[string]any{
		"schema_version": 1,
		"revision":       "1",
		"router_path":    router,
	}, 0o600)
	candidate, err := coreruntime.StageCustom(context.Background(), settings, paths)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(candidate.ManifestPath)
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := coreruntime.DecodeManifest(raw)
	if err != nil {
		t.Fatal(err)
	}
	if candidate.Formats != formats || manifest.Formats != formats {
		t.Fatalf("runtime manifest formats = %+v, candidate = %+v, want %+v", manifest.Formats, candidate.Formats, formats)
	}
	if manifest.Pairing != (lifecycle.Pairing{}) {
		t.Fatalf("current runtime manifest carries pairing: %+v", manifest.Pairing)
	}
}

func TestV6FormatCompatibility(t *testing.T) {
	source := decodeManifest(t, "source-v1.json")
	target := decodeManifest(t, "target-v1.json")
	if source.Formats.RouterJSON != "router-json-v1" || target.Formats.RouterJSON != "router-json-v1" {
		t.Fatalf("historical pair fixtures lost their v1 formats: %+v %+v", source.Formats, target.Formats)
	}

	current := formatsFixture(t)
	sourceCurrent := source
	sourceCurrent.Formats = current
	targetCurrent := target
	targetCurrent.Formats = current
	targetCurrent.Pairing = lifecycle.Pairing{SourceBuildID: sourceCurrent.Build.BuildID, Evidence: "pair-v6"}

	if err := coreruntime.Compatible(sourceCurrent, targetCurrent, current); err != nil {
		t.Fatalf("matching v6 formats rejected: %v", err)
	}

	oldSix := current
	oldSix.RouterJSON = "router-json-v6"
	// Hold the live ledger so this case isolates the router_json mismatch;
	// a different ledger is the separate migration_required case.
	oldSix.MigrationLedgerSHA256 = current.MigrationLedgerSHA256
	oldSourceCurrent := source
	oldSourceCurrent.Formats = oldSix
	requireCompatibilityCode(t, coreruntime.Compatible(oldSourceCurrent, targetCurrent, current), coreruntime.CodeFormatMismatch)
	oldTargetCurrent := target
	oldTargetCurrent.Formats = oldSix
	oldTargetCurrent.Pairing = lifecycle.Pairing{SourceBuildID: sourceCurrent.Build.BuildID, Evidence: "pair-v6"}
	requireCompatibilityCode(t, coreruntime.Compatible(sourceCurrent, oldTargetCurrent, current), coreruntime.CodeFormatMismatch)

	oldSource := source
	// A pre-012 ledger is a migration_required case in its own right (see
	// TestV6FormatCompatibility in manifest_test.go); this case isolates the
	// remaining v1 format mismatch on the current ledger.
	oldSource.Formats.MigrationLedgerSHA256 = current.MigrationLedgerSHA256
	requireCompatibilityCode(t, coreruntime.Compatible(oldSource, targetCurrent, current), coreruntime.CodeFormatMismatch)

	targetCurrent.Pairing = lifecycle.Pairing{}
	requireCompatibilityCode(t, coreruntime.Compatible(sourceCurrent, targetCurrent, current), coreruntime.CodePairUnverified)
}

// TestFormatIdentitySwitchRefusedBothDirections proves the compatibility gate
// compares exact format identities rather than assuming one build order. The
// encrypted-key build neither upgrades from nor downgrades to the previous
// router identity, and the previous build likewise refuses the new identity in
// every source, target, and live role.
func TestFormatIdentitySwitchRefusedBothDirections(t *testing.T) {
	source := decodeManifest(t, "source-v1.json")
	target := decodeManifest(t, "target-v1.json")
	current := formatsFixture(t)
	if current.RouterJSON != credentials.FormatIdentity() {
		t.Fatalf("current formats router_json = %q, owner identity = %q", current.RouterJSON, credentials.FormatIdentity())
	}
	previous := current
	previous.RouterJSON = "router-json-v7+system-one-v1"
	if previous == current {
		t.Fatal("encrypted-key format identity was not bumped")
	}

	// The historical fixture pair is already verified; only the format facts
	// change here, so every case isolates the identity rule.
	sourceCurrent := source
	sourceCurrent.Formats = current
	targetCurrent := target
	targetCurrent.Formats = current
	targetCurrent.Pairing = lifecycle.Pairing{SourceBuildID: sourceCurrent.Build.BuildID, Evidence: "pair-format-identity"}
	sourcePrevious := source
	sourcePrevious.Formats = previous
	targetPrevious := target
	targetPrevious.Formats = previous
	targetPrevious.Pairing = lifecycle.Pairing{SourceBuildID: sourcePrevious.Build.BuildID, Evidence: "pair-format-identity"}

	cases := []struct {
		name           string
		source, target coreruntime.Manifest
		live           lifecycle.FormatSet
		code           string
	}{
		{name: "current build accepts current pair", source: sourceCurrent, target: targetCurrent, live: current},
		{name: "previous build accepts previous pair", source: sourcePrevious, target: targetPrevious, live: previous},
		{name: "current build refuses previous target", source: sourceCurrent, target: targetPrevious, live: current, code: coreruntime.CodeFormatMismatch},
		{name: "previous build refuses current target", source: sourcePrevious, target: targetCurrent, live: previous, code: coreruntime.CodeFormatMismatch},
		{name: "current build refuses previous live state", source: sourceCurrent, target: targetCurrent, live: previous, code: coreruntime.CodeFormatMismatch},
		{name: "previous build refuses current live state", source: sourcePrevious, target: targetPrevious, live: current, code: coreruntime.CodeFormatMismatch},
		{name: "current target refuses previous source", source: sourcePrevious, target: targetCurrent, live: current, code: coreruntime.CodeFormatMismatch},
		{name: "previous target refuses current source", source: sourceCurrent, target: targetPrevious, live: previous, code: coreruntime.CodeFormatMismatch},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := coreruntime.Compatible(tc.source, tc.target, tc.live)
			if tc.code == "" {
				if err != nil {
					t.Fatalf("compatible pair rejected: %v", err)
				}
				return
			}
			requireCompatibilityCode(t, err, tc.code)
		})
	}
}
