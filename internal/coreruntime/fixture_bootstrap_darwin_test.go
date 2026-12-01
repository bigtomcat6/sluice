//go:build lifecyclefixture && darwin

package coreruntime

import (
	"errors"
	"runtime/debug"
	"testing"

	"sluice/internal/fixturecoord"
)

func TestIncrement2BootstrapNativeFactsRequireActualCgo(t *testing.T) {
	for _, cgo := range []string{"", "0", "1"} {
		info := &debug.BuildInfo{Path: "sluice/cmd/sluice", Settings: []debug.BuildSetting{{Key: "CGO_ENABLED", Value: cgo}}}
		err := fixtureNativeBuild(info)
		if (cgo == "1" && err != nil) || (cgo != "1" && !errors.Is(err, fixturecoord.ErrUnsupported)) {
			t.Fatalf("CGO %q: %v", cgo, err)
		}
	}
	if !errors.Is(fixtureNativeBuild(nil), fixturecoord.ErrUnsupported) {
		t.Fatal("nil build facts admitted")
	}
}
