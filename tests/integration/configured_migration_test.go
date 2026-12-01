package integration

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sluice/internal/store"
)

// Spec R1.2 section 3.3: remove historical 001/002/003 upgrades and the old
// binary drill. Retain the independent incompatible-database non-mutation
// oracle using only synthetic private state and the actual production store.
func TestHotSwitchIncompatibleDatabasePreservesBytesSidecarsAndModes(t *testing.T) {
	for _, tc := range []struct{ name, sql, code string }{
		{"checksum", `UPDATE schema_migrations SET checksum=printf('%064d',0)`, store.CodeSchemaChecksumMismatch},
		{"old_surface", `ALTER TABLE session_bindings RENAME COLUMN provider_id TO target_id`, store.CodeSchemaMalformed},
		{"invalid_row", `PRAGMA ignore_check_constraints=ON; UPDATE request_records SET upstream_model=x'61'`, store.CodeSchemaMalformed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "router.db")
			st, err := store.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			in := store.TurnStartInput{RequestID: strings.Repeat("1", 32), Binding: store.TurnBinding{ModelID: "deepseek-v4.1-flash", SessionHash: strings.Repeat("a", 64), EndpointID: "deepseek", ProviderID: "a", CreatedAtMS: 1000, LastActivityAtMS: 1000}, UpstreamModel: "model", ConfigRevision: strings.Repeat("b", 64), TurnKind: "new_turn", Decision: "new_session", SelectionGeneration: 1, StartedAtMS: 1000}
			if err := st.StartTurn(context.Background(), in); err != nil {
				t.Fatal(err)
			}
			foreign, err := sql.Open("sqlite", path)
			if err != nil {
				t.Fatal(err)
			}
			defer foreign.Close()
			if _, err := foreign.Exec(tc.sql); err != nil {
				t.Fatal(err)
			}
			type image struct {
				data []byte
				mode os.FileMode
			}
			capture := func() map[string]image {
				result := map[string]image{}
				for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
					b, err := os.ReadFile(path + suffix)
					if errors.Is(err, os.ErrNotExist) {
						continue
					}
					if err != nil {
						t.Fatal(err)
					}
					info, err := os.Stat(path + suffix)
					if err != nil {
						t.Fatal(err)
					}
					result[suffix] = image{b, info.Mode()}
				}
				return result
			}
			before := capture()
			if _, ok := before["-wal"]; !ok {
				t.Fatal("fixture has no live WAL")
			}
			opened, err := store.Open(path)
			if opened != nil {
				opened.Close()
			}
			var se *store.Error
			if !errors.As(err, &se) || se.Code != tc.code {
				t.Fatal("incompatible database not refused", err)
			}
			after := capture()
			if len(before) != len(after) {
				t.Fatal("sidecar set changed")
			}
			for name, b := range before {
				a, ok := after[name]
				if !ok || a.mode != b.mode || !bytes.Equal(a.data, b.data) {
					t.Fatal("rejected open mutated original", name)
				}
			}
		})
	}
}
