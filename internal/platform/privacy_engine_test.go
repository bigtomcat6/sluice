package platform

import (
	"runtime"
	"testing"
)

func TestPrivacyORTEngineSupportedMatchesBuildTarget(t *testing.T) {
	want := runtime.GOOS == "darwin" && runtime.GOARCH == "arm64"
	if got := PrivacyORTEngineSupported(); got != want {
		t.Fatalf("PrivacyORTEngineSupported() = %t, want %t for %s/%s", got, want, runtime.GOOS, runtime.GOARCH)
	}
}
