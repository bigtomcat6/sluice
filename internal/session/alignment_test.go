package session

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"sluice/internal/credentials"
	"sluice/internal/store"
)

// Retained alignment/publication infrastructure is tested directly. C1 exposes
// no account mutation or hot-configuration operation to drive these invariants.
func TestC1AlignmentPersistenceAndFailureBoundaries(t *testing.T) {
	for _, mode := range []string{"reset", "empty", "persist failure", "expired", "overflow"} {
		t.Run(mode, func(t *testing.T) {
			doc := credentials.AccountFile{Version: 1, Accounts: []credentials.Account{{ID: "a", Provider: "commandcode", Auth: mutAPI("fake-a")}, {ID: "b", Provider: "commandcode", Auth: mutAPI("fake-b")}}, Retired: []string{}}
			h := newMutHarness(t, doc, mutOptions{})
			r := h.router
			if _, err := r.Pin(context.Background(), "e1", "b", ""); err != nil {
				t.Fatal(err)
			}
			valid, _ := r.CurrentSelection("e1")
			old, _ := r.CurrentSelection("e2")
			if mode == "overflow" {
				old.Generation = math.MaxInt64
				r.selections["e2"].current.Store(&old)
			}
			accounts := []credentials.Account{doc.Accounts[1]}
			if mode == "empty" {
				accounts = nil
			}
			view, err := mutCompile(h.path)(accounts, strings.Repeat("1", 64))
			if err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			if mode == "expired" {
				var cancel context.CancelFunc
				ctx, cancel = context.WithDeadline(ctx, time.Unix(0, 0))
				defer cancel()
			}
			r.saveSelection = func(ctx context.Context, row store.EndpointSelection) error {
				if row.EndpointID == "e1" {
					t.Fatal("valid non-first selection was rewritten")
				}
				if mode == "persist failure" {
					return errors.New("PRIVATE_PERSIST_ERROR")
				}
				return h.st.PutEndpointSelection(ctx, row)
			}
			r.runtime.MutationMu.Lock()
			r.runtime.DecisionRW.Lock()
			r.runtime.publishCandidateLocked(view)
			warnings := r.alignLocked(ctx, view)
			r.runtime.DecisionRW.Unlock()
			r.runtime.MutationMu.Unlock()
			if mode != "empty" {
				if got, ok := r.CurrentSelection("e1"); !ok || got != valid {
					t.Fatal("valid selection changed")
				}
				if got, err := h.st.LoadEndpointSelection(context.Background(), "e1"); err != nil || got != valid {
					t.Fatal("valid durable selection changed", err)
				}
			}
			got, present := r.CurrentSelection("e2")
			if mode == "reset" {
				persisted, err := h.st.LoadEndpointSelection(context.Background(), "e2")
				if !present || got.ProviderID != "b" || got.Generation != old.Generation+1 || err != nil || persisted != got || len(warnings) != 0 {
					t.Fatal("reset was not persisted before publication", got, err, warnings)
				}
			} else if mode == "empty" {
				if present || len(warnings) != 0 {
					t.Fatal("empty view invented selection", warnings)
				}
				if _, err := h.st.LoadEndpointSelection(context.Background(), "e2"); !storeMissing(err) {
					t.Fatal("empty view kept durable selection", err)
				}
			} else {
				if present || len(warnings) != 1 || warnings[0] != selectionNotPersistedWarning {
					t.Fatal("failed alignment published", warnings)
				}
				persisted, err := h.st.LoadEndpointSelection(context.Background(), "e2")
				if err != nil || persisted.ProviderID != "a" || persisted.Generation != 1 {
					t.Fatal("failed alignment changed disk", persisted, err)
				}
			}
		})
	}
}
