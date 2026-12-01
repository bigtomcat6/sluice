package store_test

import (
	"testing"

	"sluice/internal/store"
)

func TestFormatIdentity(t *testing.T) {
	if got := store.FormatIdentity(); got != "sqlite-schema-v17" {
		t.Fatalf("store format identity = %q", got)
	}
	const wantLedger = "d734c3be9b30cb7d17300bd9a374910b98cf729ee3f589cdc35c3b4c435584cd"
	if got := store.MigrationLedgerSHA256(); got != wantLedger {
		t.Fatalf("migration ledger digest = %q", got)
	}
}
