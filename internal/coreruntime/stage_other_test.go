//go:build !darwin

package coreruntime_test

import (
	"context"
	"testing"

	"sluice/internal/coreruntime"
	"sluice/internal/platform"
)

func TestStagingUnsupported(t *testing.T) {
	paths := platform.RuntimePaths{}
	if _, err := coreruntime.Stage(context.Background(), coreruntime.AppSource{Path: "/tmp/app"}, paths, coreruntime.TrustPolicy{}); err == nil {
		t.Fatal("Stage unexpectedly succeeded on an unsupported platform")
	}
	if _, err := coreruntime.StageCustom(context.Background(), "/tmp/settings", paths); err == nil {
		t.Fatal("StageCustom unexpectedly succeeded on an unsupported platform")
	}
	if err := coreruntime.VerifyCandidate(coreruntime.Candidate{}); err == nil {
		t.Fatal("VerifyCandidate unexpectedly succeeded on an unsupported platform")
	}
}
