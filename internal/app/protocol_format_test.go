//go:build darwin

package app

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"sluice/internal/credentials"
	"sluice/internal/lifecycle"
)

func TestV6FormatIdentityChain(t *testing.T) {
	formats, err := lifecycleFormatSet()
	if err != nil {
		t.Fatal(err)
	}
	if formats.RouterJSON != "router-json-v7+system-one-v1+key-enc-v1+routing-ext-v1" || formats.RouterJSON != credentials.FormatIdentity() {
		t.Fatalf("lifecycle RouterJSON = %q, owner identity = %q", formats.RouterJSON, credentials.FormatIdentity())
	}
	if err := formats.Validate(); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr strings.Builder
	code := runWithDeps(context.Background(), []string{"supervise", "describe"}, &stdout, &stderr, cliDeps{})
	if code != ExitSuccess {
		t.Fatalf("supervise describe exit %d stderr %q", code, stderr.String())
	}
	var described struct {
		Formats lifecycle.FormatSet `json:"formats"`
	}
	if err := json.Unmarshal([]byte(stdout.String()), &described); err != nil {
		t.Fatal(err)
	}
	if described.Formats != formats {
		t.Fatalf("supervise describe formats = %+v, want %+v", described.Formats, formats)
	}
}
