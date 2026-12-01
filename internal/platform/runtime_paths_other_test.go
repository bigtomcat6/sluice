//go:build !darwin

package platform_test

import (
	"errors"
	"testing"

	"sluice/internal/platform"
)

func TestRuntimePathsUnsupported(t *testing.T) {
	if _, err := platform.ResolveRuntimePaths(t.TempDir(), ""); err == nil {
		t.Fatal("ResolveRuntimePaths unexpectedly succeeded")
	} else {
		var perr *platform.Error
		if !errors.As(err, &perr) || perr.Code != platform.CodeUnsupported {
			t.Fatalf("ResolveRuntimePaths error %v", err)
		}
	}
	if _, err := platform.AcquireManagerLock(platform.RuntimePaths{}); err == nil {
		t.Fatal("AcquireManagerLock unexpectedly succeeded")
	}
	if err := platform.VerifyRuntimeDir(t.TempDir()); err == nil {
		t.Fatal("VerifyRuntimeDir unexpectedly succeeded")
	}
	if err := platform.VerifyRuntimeExecutable(t.TempDir()); err == nil {
		t.Fatal("VerifyRuntimeExecutable unexpectedly succeeded")
	}
	if _, err := platform.OpenRegularNoFollow(t.TempDir()); err == nil {
		t.Fatal("OpenRegularNoFollow unexpectedly succeeded")
	}
}
