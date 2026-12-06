package app

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestDecisionABIMismatchPreventsStartup(t *testing.T) {
	var stdout, stderr strings.Builder
	deps := cliDeps{verifyDecisionABI: func() error {
		return errors.New("decision ABI mismatch: Core requires 1, linked sluice-ffi reports 2; rebuild")
	}}
	code := runWithDeps(context.Background(), []string{"serve"}, &stdout, &stderr, deps)
	if code != ExitInput {
		t.Fatalf("exit=%d want=%d", code, ExitInput)
	}
	if !strings.Contains(stderr.String(), "decision ABI mismatch") || !strings.Contains(stderr.String(), "rebuild") {
		t.Fatalf("stderr=%q", stderr.String())
	}
	if stdout.Len() != 0 {
		t.Fatalf("stdout=%q", stdout.String())
	}
}