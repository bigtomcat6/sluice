package session

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"strings"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/store"
)

func TestNoSelectionDoesNotPersistEmptyID(t *testing.T) {
	ctx := context.Background()
	st, db := hotStore(t)
	r := hotNew(t, hotRuntime(t, hotInput()), st)
	hash := strings.Repeat("a", 64)
	hotSeed(t, r, hash, "deepseek", "a", hotTime)
	var beforeBindings, beforeRequests int
	if err := db.QueryRow("SELECT count(*) FROM session_bindings").Scan(&beforeBindings); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow("SELECT count(*) FROM request_records").Scan(&beforeRequests); err != nil {
		t.Fatal(err)
	}
	in := hotInput()
	in.Providers = nil
	in.Endpoints[0] = configured.EndpointSpec{ID: "deepseek", Model: "deepseek"}
	in.DefaultLimit = configured.Limit{Context: 1000000, Output: 384000}
	v, err := configured.CompileView(in, nil, strings.Repeat("d", 64))
	if err != nil {
		t.Fatal(err)
	}
	resolves := 0
	empty, err := NewRouter(RouterDeps{Runtime: NewRuntime(v), Store: st, ResolveCredential: func(context.Context, credentials.Ref) (string, error) {
		resolves++
		return "", errors.New("must not resolve")
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := empty.CurrentSelection("deepseek"); ok {
		t.Fatal("invented selection")
	}
	_, _, err = empty.Begin(ctx, "deepseek", hash, hotRequest(t, "user"), hotTime)
	hotCode(t, err, CodeNoAccount)
	var bindings, requests, selections int
	if err := db.QueryRow("SELECT count(*) FROM session_bindings").Scan(&bindings); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow("SELECT count(*) FROM request_records").Scan(&requests); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow("SELECT count(*) FROM endpoint_selection").Scan(&selections); err != nil {
		t.Fatal(err)
	}
	if bindings != beforeBindings || requests != beforeRequests || selections != 0 || resolves != 0 {
		t.Fatal("no-account path changed history or resolved a key", bindings, requests, selections, resolves)
	}
	if err := st.PutEndpointSelection(ctx, store.EndpointSelection{EndpointID: "deepseek", ProviderID: "", Generation: 1, SelectedAtMS: hotTime.UnixMilli()}); err == nil {
		t.Fatal("Go empty ID guard lost")
	}
	if _, err := db.Exec("INSERT INTO endpoint_selection(endpoint_id, provider_id, generation, selected_at_ms) VALUES ('deepseek','',1,1)"); err == nil {
		t.Fatal("SQLite empty ID guard lost")
	}
	t.Run("alignment write failure remains absent until switch restores", func(t *testing.T) {
		st, db := hotStore(t)
		fail := true
		resolves := 0
		r, err := NewRouter(RouterDeps{Runtime: hotRuntime(t, hotInput()), Store: st, ResolveCredential: func(context.Context, credentials.Ref) (string, error) {
			resolves++
			return "synthetic-key", nil
		}, SaveSelection: func(ctx context.Context, row store.EndpointSelection) error {
			if fail {
				return errors.New("write failure")
			}
			return st.PutEndpointSelection(ctx, row)
		}})
		if err != nil {
			t.Fatal("alignment failure should leave no selection, not destroy the router", err)
		}
		if _, ok := r.CurrentSelection("deepseek"); ok {
			t.Fatal("uncommitted selection published")
		}
		// Seed durable history that the unaligned Begin must not touch.
		existingID := strings.Repeat("9", 32)
		if err := st.StartTurn(ctx, store.TurnStartInput{RequestID: existingID, Binding: store.TurnBinding{SessionHash: hash, EndpointID: "deepseek", ProviderID: "a", ModelID: "deepseek", CreatedAtMS: hotTime.UnixMilli(), LastActivityAtMS: hotTime.UnixMilli()}, UpstreamModel: "deepseek", ConfigRevision: strings.Repeat("e", 64), TurnKind: "new_turn", Decision: "new_session", SelectionGeneration: 1, StartedAtMS: hotTime.UnixMilli()}); err != nil {
			t.Fatal(err)
		}
		beforeRow, err := st.LoadTurnRequest(ctx, existingID)
		if err != nil {
			t.Fatal(err)
		}
		beforeBindings, beforeRequests := countSessionRows(t, db)
		_, _, err = r.Begin(ctx, "deepseek", hash, hotRequest(t, "user"), hotTime)
		hotCode(t, err, "store_unavailable")
		afterRow, err := st.LoadTurnRequest(ctx, existingID)
		if err != nil || !reflect.DeepEqual(beforeRow, afterRow) {
			t.Fatal("unaligned Begin changed durable history", err)
		}
		afterBindings, afterRequests := countSessionRows(t, db)
		if beforeBindings != afterBindings || beforeRequests != afterRequests {
			t.Fatal("unaligned Begin wrote binding/request rows", beforeBindings, afterBindings, beforeRequests, afterRequests)
		}
		if resolves != 0 {
			t.Fatal("unaligned Begin resolved a credential", resolves)
		}
		fail = false
		result, err := r.Pin(ctx, "deepseek", "b", "")
		if err != nil || result.Previous != "" || result.Current != "b" || result.Generation != 1 {
			t.Fatal(result, err)
		}
	})
}

// countSessionRows returns the durable binding and request row counts. It is the
// test-only read connection, not a second persistence seam.
func countSessionRows(t *testing.T, db *sql.DB) (bindings, requests int) {
	t.Helper()
	if err := db.QueryRow("SELECT count(*) FROM session_bindings").Scan(&bindings); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow("SELECT count(*) FROM request_records").Scan(&requests); err != nil {
		t.Fatal(err)
	}
	return bindings, requests
}
