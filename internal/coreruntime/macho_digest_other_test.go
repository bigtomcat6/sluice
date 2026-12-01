//go:build !darwin

package coreruntime_test

import (
	"os"
	"testing"

	"sluice/internal/coreruntime"
)

func TestSignedCodeSHA256Unsupported(t *testing.T) {
	f, err := os.Open(digestFixture(t, "router-signed"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := coreruntime.CodeSHA256(f); err == nil {
		t.Fatal("signed Mach-O digest unexpectedly succeeded on an unsupported platform")
	}
}
