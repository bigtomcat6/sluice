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
// contract so the leaf package cannot drift from config/config.go. The default
// stream frame budget stays at the legacy 1 MiB; only the explicit
// Chat-to-Responses/Messages image routes may opt into the 16 MiB cross-stream
// bound that fits one 5 MiB assistant image as a single ~7 MiB base64 data line.
func TestProtocolResourceLimits(t *testing.T) {
	const (
		wantRequest     = 8 << 20
		wantResponse    = 32 << 20
		wantFrame       = 1 << 20
		wantCrossFrame  = 16 << 20
		wantAccumulated = 32 << 20
	)
	if maxRequestBytes != wantRequest || maxResponseBytes != wantResponse ||
		maxFrameBytes != wantFrame || maxCrossStreamFrameBytes != wantCrossFrame ||
		maxAccumulatedBytes != wantAccumulated {
		t.Fatalf("limits = request %d, response %d, frame %d, cross frame %d, accumulated %d; want %d, %d, %d, %d, %d",
			maxRequestBytes, maxResponseBytes, maxFrameBytes, maxCrossStreamFrameBytes,
			maxAccumulatedBytes, wantRequest, wantResponse, wantFrame, wantCrossFrame,
			wantAccumulated)
	}
}
