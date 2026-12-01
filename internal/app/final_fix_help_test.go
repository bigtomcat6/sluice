package app

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"sluice/internal/platform"
)

func TestConfiguredHelpMatchesInspectionSyntaxWithoutIO(t *testing.T) {
	var stdout, stderr bytes.Buffer
	deps := cliDeps{
		defaultPaths: func() (platform.Paths, error) { t.Fatal("help read state paths"); return platform.Paths{}, nil },
		controlFetch: func(context.Context, string, string) ([]byte, error) {
			t.Fatal("help contacted server")
			return nil, nil
		},
	}
	if code := runWithDeps(context.Background(), []string{"--config", "never-read", "--state-dir", "never-created", "help"}, &stdout, &stderr, deps); code != 0 || stderr.Len() != 0 {
		t.Fatal("help not stdout-only")
	}
	for _, text := range []string{"use <ACCOUNT>", "status [--json]", "status --brief", "requests [--failed]", "request <REQUEST_ID>", "routes [--endpoint ID]", "provider list [--json]", "migrate", "keys unprotect --confirm", "router.json", "offline", "doctor --live [--provider ID]", "may incur cost"} {
		if !strings.Contains(stdout.String(), text) {
			t.Errorf("help missing %q", text)
		}
	}
	for _, text := range []string{"--source", "offering", "model list", "endpoint list", "show", "registry", "price", "calendar", "ttl", "aliases", "--context", "keys protect"} {
		if strings.Contains(stdout.String(), text) {
			t.Errorf("obsolete help %q", text)
		}
	}
}
