package reasoningcarry

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"sluice/internal/platform"
)

func TestCarryStoreRestartExpiryAndCorruption(t *testing.T) {
	state := filepath.Join(t.TempDir(), "state")
	if err := platform.EnsurePrivateDir(state); err != nil {
		t.Fatal(err)
	}
	store, err := Open(state)
	if err != nil {
		t.Fatal(err)
	}
	id, err := NewID()
	if err != nil || !ValidID(id) || len(id) > 40 || ValidID(id[:len(id)-1]) {
		t.Fatal("replacement ID must be short, checksummed and reject truncation")
	}
	record := Record{Version: 1, Replacement: id, Original: "synthetic-call", Chain: "test-chain", Model: "test-link", Endpoint: "test-link", Round: "test-round",
		Items: []Item{{ID: "rs_test", Ciphertext: "opaque"}}, Issuer: Issuer{ProviderID: "issuer", Protocol: "openai-responses", CanonicalURL: "https://api.openai.com/v1/responses", WireModel: "test-model"}}
	if err := store.Save(record); err != nil {
		t.Fatal(err)
	}
	path, _ := store.path(id)
	if runtime.GOOS != "windows" {
		for path, want := range map[string]os.FileMode{store.Dir(): 0700, path: 0600} {
			st, err := os.Stat(path)
			if err != nil || st.Mode().Perm() != want {
				t.Fatalf("carry storage permissions: %v", err)
			}
		}
	}
	reopened, err := Open(state)
	if err != nil {
		t.Fatal(err)
	}
	got, err := reopened.Load(id)
	if err != nil || got.Original != record.Original || len(got.Items) != 1 || got.Items[0].Ciphertext != "opaque" {
		t.Fatal("reopening private state must recover the sealed record")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, bytes.ReplaceAll(raw, []byte(`"opaque"`), []byte(`"broken"`)), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := reopened.Load(id); err == nil {
		t.Fatal("valid JSON with corrupted ciphertext was accepted")
	}
	if err := os.WriteFile(path, []byte(`{"replacement":`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := reopened.Load(id); err == nil {
		t.Fatal("corrupt record was accepted")
	}
	if err := reopened.Save(record); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-91 * 24 * time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	if _, err := reopened.Load(id); err == nil {
		t.Fatal("expired record was refreshed before retention maintenance")
	}
	decoy := filepath.Join(store.Dir(), "unrelated")
	if err := os.WriteFile(decoy, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if n, err := reopened.Prune(time.Now()); n != 1 || err != nil {
		t.Fatalf("prune removed %d: %v", n, err)
	}
	if _, err := os.Stat(decoy); err != nil {
		t.Fatal("prune removed unrelated state")
	}
}
