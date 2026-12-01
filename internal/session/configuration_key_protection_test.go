package session

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sluice/internal/credentials"
)

// sessionSyntheticRotatedKey is only written into disposable router documents.
const sessionSyntheticRotatedKey = "session-rotated-fake-provider-key"

func protectSyntheticSessionRouter(t *testing.T, dir string) {
	t.Helper()
	if err := credentials.MigrateRouterKeys(context.Background(), dir, true); err != nil {
		t.Fatalf("protect synthetic router: %v", err)
	}
}

func readProtectedSessionRouter(t *testing.T, path string) credentials.RouterDocument {
	t.Helper()
	doc, err := credentials.ReadRouter(path)
	if err != nil {
		t.Fatalf("read protected router: %v", err)
	}
	if doc.KeyProtection == nil {
		t.Fatal("router document is not protected")
	}
	return doc
}

// assertSealedCandidateChange requires the marker and every unchanged provider
// ciphertext to retain their exact prior bytes, and the one changed provider to
// carry a fresh non-empty ciphertext.
func assertSealedCandidateChange(t *testing.T, before, after credentials.RouterDocument, changed int) {
	t.Helper()
	if after.KeyProtection == nil || after.KeyProtection.Seal != before.KeyProtection.Seal {
		t.Fatal("key protection marker changed on an ordinary save")
	}
	for i := range after.Providers {
		if i == changed {
			if after.Providers[i].Auth.KeyEnc == "" || after.Providers[i].Auth.KeyEnc == before.Providers[i].Auth.KeyEnc {
				t.Fatal("changed provider key was not resealed")
			}
			continue
		}
		if after.Providers[i].Auth.KeyEnc != before.Providers[i].Auth.KeyEnc {
			t.Fatal("retained provider ciphertext changed")
		}
	}
}

func assertNoPlaintextSessionKeys(t *testing.T, path string, keys ...string) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range keys {
		if bytes.Contains(raw, []byte(key)) {
			t.Fatal("plaintext provider key was written")
		}
	}
}

func TestConfigurationMutationSealsChangedKeyOnOrdinaryPath(t *testing.T) {
	h := newConfigHarness(t, c2Document())
	protectSyntheticSessionRouter(t, filepath.Dir(h.path))
	before := readProtectedSessionRouter(t, h.path)

	next := c2Document()
	next.Providers[1].Auth.Key = sessionSyntheticRotatedKey
	h.update(t, next)

	after := readProtectedSessionRouter(t, h.path)
	assertSealedCandidateChange(t, before, after, 1)
	if after.Providers[1].Auth.Key != sessionSyntheticRotatedKey {
		t.Fatal("changed provider key was not saved")
	}
	assertNoPlaintextSessionKeys(t, h.path, "fake-a", "fake-b", sessionSyntheticRotatedKey)
}

func TestConfigurationMutationSealsChangedKeyOnAllocationPath(t *testing.T) {
	h := newAllocationConfigHarness(t, allocationConfigDocument(), strings.Repeat("0", 64))
	protectSyntheticSessionRouter(t, h.dir)
	before := readProtectedSessionRouter(t, h.path)

	next := allocationConfigDocument()
	next.Providers[1].Auth.Key = sessionSyntheticRotatedKey
	h.mustPut(t, next)
	if phase := h.r.AllocationPublication().Phase; phase != AllocationPublicationReady {
		t.Fatalf("allocation publication phase = %q, want ready", phase)
	}

	after := readProtectedSessionRouter(t, h.path)
	assertSealedCandidateChange(t, before, after, 1)
	if after.Providers[1].Auth.Key != sessionSyntheticRotatedKey {
		t.Fatal("changed provider key was not saved")
	}
	assertNoPlaintextSessionKeys(t, h.path, "fake-a", "fake-b", "fake-c", sessionSyntheticRotatedKey)
}
