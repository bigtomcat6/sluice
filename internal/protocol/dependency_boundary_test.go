package protocol

import (
	"go/build"
	"testing"
)

// TestProtocolDependencyBoundary keeps protocol independently importable by the
// router-document stack. credentials, configured and config form that stack and
// must be able to refer to protocol.ID; a reverse production import from this
// package would close the cycle credentials→protocol→config→configured→credentials.
func TestProtocolDependencyBoundary(t *testing.T) {
	pkg, err := build.ImportDir(".", 0)
	if err != nil {
		t.Fatalf("inspect production imports: %v", err)
	}
	forbidden := map[string]bool{
		"sluice/internal/config":      true,
		"sluice/internal/configured":  true,
		"sluice/internal/credentials": true,
	}
	for _, path := range pkg.Imports {
		if forbidden[path] {
			t.Errorf("production protocol imports %s; protocol must stay above the configuration stack", path)
		}
	}
}

// TestProtocolResourceLimits pins the duplicated bounds to the approved
// contract so the leaf package cannot drift from config/config.go.
func TestProtocolResourceLimits(t *testing.T) {
	const (
		wantRequest     = 8 << 20
		wantResponse    = 32 << 20
		wantFrame       = 1 << 20
		wantAccumulated = 32 << 20
	)
	if maxRequestBytes != wantRequest || maxResponseBytes != wantResponse ||
		maxFrameBytes != wantFrame || maxAccumulatedBytes != wantAccumulated {
		t.Fatalf("limits = request %d, response %d, frame %d, accumulated %d; want %d, %d, %d, %d",
			maxRequestBytes, maxResponseBytes, maxFrameBytes, maxAccumulatedBytes,
			wantRequest, wantResponse, wantFrame, wantAccumulated)
	}
}
