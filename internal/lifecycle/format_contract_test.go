package lifecycle_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"sluice/internal/config"
	"sluice/internal/credentials"
	"sluice/internal/lifecycle"
	"sluice/internal/session"
	"sluice/internal/store"
)

func TestFormatIdentitiesMatchSharedManifestContract(t *testing.T) {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime caller unavailable")
	}
	raw, err := os.ReadFile(filepath.Join(filepath.Dir(file), "..", "..", "testdata", "core-lifecycle", "manifests", "formats.json"))
	if err != nil {
		t.Fatal(err)
	}
	var frozen lifecycle.FormatSet
	if err := json.Unmarshal(raw, &frozen); err != nil {
		t.Fatal(err)
	}
	current := lifecycle.FormatSet{
		ConfigTOML:            config.FormatIdentity(),
		RouterJSON:            credentials.FormatIdentity(),
		Credentials:           credentials.AccountsFormatIdentity(),
		SessionBinding:        session.FormatIdentity(),
		MigrationLedgerSHA256: store.MigrationLedgerSHA256(),
	}
	if current.RouterJSON != "router-json-v7+system-one-v1+key-enc-v1+routing-ext-v1" {
		t.Fatalf("router JSON identity = %q, want router-json-v7+system-one-v1+key-enc-v1+routing-ext-v1", current.RouterJSON)
	}
	// Both sides of the encrypted-key switch stay syntactically valid format
	// identities, so compatibility refuses them as a mismatch rather than an
	// unknown format.
	previous := current
	previous.RouterJSON = "router-json-v7+system-one-v1"
	if previous.Validate() != nil || current.Validate() != nil || previous == current {
		t.Fatalf("previous/current format identities are not distinct valid sets: %+v %+v", previous, current)
	}
	if current != frozen {
		t.Fatalf("owner identities drifted from frozen contract: got %+v want %+v", current, frozen)
	}
}
