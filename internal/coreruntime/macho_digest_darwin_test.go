//go:build darwin

package coreruntime_test

import (
	"os"
	"testing"

	"sluice/internal/coreruntime"
)

func TestUnsignedCodeSHA256Golden(t *testing.T) {
	f, err := os.Open(digestFixture(t, "router-unsigned"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	got, err := coreruntime.CodeSHA256(f)
	if err != nil {
		t.Fatal(err)
	}
	if got != goldenUnsignedCodeSHA256 {
		t.Fatalf("CodeSHA256 = %s, want %s", got, goldenUnsignedCodeSHA256)
	}
}

func TestSignedCodeSHA256Golden(t *testing.T) {
	f, err := os.Open(digestFixture(t, "router-signed"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	got, err := coreruntime.CodeSHA256(f)
	if err != nil {
		t.Fatal(err)
	}
	if got != goldenSignedCodeSHA256 {
		t.Fatalf("CodeSHA256 = %s, want %s", got, goldenSignedCodeSHA256)
	}
}
