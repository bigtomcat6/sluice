//go:build lifecyclefixture && darwin

package coreruntime

import (
	"runtime/debug"
	"strings"
	"testing"
)

// fixtureBuildInfo returns one build identity whose linker facts name the
// module that actually owns the command path.
func fixtureBuildIdentity(path, module string, metadata fixtureAppMetadata) *debug.BuildInfo {
	return &debug.BuildInfo{Path: path, Settings: []debug.BuildSetting{
		{Key: "CGO_ENABLED", Value: "1"},
		{Key: "vcs.revision", Value: metadata.SourceCommit},
		{Key: "vcs.modified", Value: map[bool]string{true: "true", false: "false"}[metadata.SourceDirty]},
		{Key: "-ldflags", Value: "-X " + module + "/internal/app.Version=" + metadata.Version +
			" -X " + module + "/internal/app.Commit=" + metadata.SourceCommit +
			" -X " + module + "/internal/coreruntime.fixtureSourceSHA256=" + metadata.SourceTreeSHA256},
	}}
}

// TestFixtureBuildIdentityMatrix pins the complete, same-source identities a
// fixture binary may record. The Sluice identity is current; complete
// ModelRouter and LocalLLMRouter identities stay readable as explicit fixture
// history. A path and its module always move together, and a mixture is
// rejected even though every individual value looks plausible.
func TestFixtureBuildIdentityMatrix(t *testing.T) {
	metadata := fixtureAppMetadata{
		Version:          "0.1.0",
		SourceCommit:     strings.Repeat("a", 40),
		SourceTreeSHA256: strings.Repeat("b", 64),
		SourceDirty:      false,
	}
	for _, tc := range []struct {
		path   string
		module string
	}{
		{"sluice/cmd/sluice", "sluice"},
		{"model-router/cmd/model-router", "model-router"},
		{"model-router/cmd/router", "model-router"},
		{"local-llm-router/cmd/router", "local-llm-router"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			info := fixtureBuildIdentity(tc.path, tc.module, metadata)
			if module, ok := fixtureBuildModule(info.Path); !ok || module != tc.module {
				t.Fatalf("module = %q, %v; want %q", module, ok, tc.module)
			}
			if err := validateFixtureCompiledInfo(info, metadata); err != nil {
				t.Fatalf("complete identity rejected: %v", err)
			}
			if err := fixtureNativeBuild(info); err != nil {
				t.Fatalf("native identity rejected: %v", err)
			}
			foreign := fixtureBuildIdentity(tc.path, "model-router", metadata)
			if tc.module == "model-router" {
				foreign = fixtureBuildIdentity(tc.path, "local-llm-router", metadata)
			}
			if err := validateFixtureCompiledInfo(foreign, metadata); err == nil {
				t.Fatal("mixed command path and module identity accepted")
			}
		})
	}
	for _, info := range []*debug.BuildInfo{
		{Path: "local-llm-router/cmd/router", Settings: []debug.BuildSetting{{Key: "CGO_ENABLED", Value: "0"}}},
		{Path: "model-router/cmd/other", Settings: []debug.BuildSetting{{Key: "CGO_ENABLED", Value: "1"}}},
		{Path: "model-router/cmd/model-router"},
	} {
		if err := fixtureNativeBuild(info); err == nil {
			t.Fatalf("native identity %q accepted", info.Path)
		}
	}
}
