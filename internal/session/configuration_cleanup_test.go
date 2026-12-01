package session

import (
	"context"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/routepolicy"
)

func TestConfigFailedDeletionCannotCommitRecreationWithOldAffinity(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(map[bool]string{false: "same_core", true: "restarted_core"}[restart], func(t *testing.T) {
			h := newConfigHarness(t, c2Document())
			old := h.begin(t, "user")
			if _, err := h.db.Exec(`CREATE TRIGGER fail_link_cleanup BEFORE DELETE ON session_bindings BEGIN SELECT RAISE(ABORT,'synthetic cleanup failure'); END`); err != nil {
				t.Fatal(err)
			}
			doc := c2Document()
			doc.Links = []credentials.RouterLink{}
			if result := h.update(t, doc); !slices.Contains(result.Warnings, selectionNotPersistedWarning) {
				t.Fatal("cleanup failure was not reported")
			}
			if restart {
				var err error
				h.r, err = NewRouter(RouterDeps{Runtime: h.r.runtime, Store: h.st, RouterPath: h.path, Now: func() time.Time { return h.now }, CompileCandidate: func(d credentials.RouterDocument, revision string) (*configured.View, error) {
					return c2Compile(h.path, d, revision)
				}})
				if err != nil {
					t.Fatal(err)
				}
			}
			before, _ := os.ReadFile(h.path)
			view := h.r.runtime.Load()
			doc.Links = c2Document().Links
			doc.Links[0].Model = "m2"
			doc.Links[0].Route = []routepolicy.Card{{Provider: "b"}}
			doc.Providers[0], doc.Providers[1] = doc.Providers[1], doc.Providers[0]
			_, err := h.r.PutConfig(context.Background(), ConfigUpdate{BaseRevision: view.Revision(), Models: doc.Models, Providers: doc.Providers, Links: doc.Links})
			hotCode(t, err, CodeConfigMutationUnavailable)
			after, _ := os.ReadFile(h.path)
			if string(before) != string(after) || h.r.runtime.Load() != view {
				t.Fatal("failed cleanup committed a recreated link")
			}
			// A conflicting edit must not even perform cleanup of the old link.
			if _, err := h.db.Exec(`DROP TRIGGER fail_link_cleanup`); err != nil {
				t.Fatal(err)
			}
			_, err = h.r.PutConfig(context.Background(), ConfigUpdate{BaseRevision: strings.Repeat("f", 64), Models: doc.Models, Providers: doc.Providers, Links: doc.Links})
			hotCode(t, err, CodeConfigConflict)
			if _, err := h.st.LoadTurnBinding(context.Background(), old.SessionHMAC, "build"); err != nil {
				t.Fatal("conflict changed old durable state", err)
			}
			h.update(t, doc)
			// A second Core startup must not rediscover the pre-deletion pair,
			// even though provider a and model m1 are valid on the recreated link.
			h.r, err = NewRouter(RouterDeps{Runtime: h.r.runtime, Store: h.st, Now: func() time.Time { return h.now }})
			if err != nil {
				t.Fatal(err)
			}
			next := h.begin(t, "assistant")
			if next.Route.ProviderID != "b" || next.Route.ModelID != "m2" || next.Decision != "forced_switch" {
				t.Fatal("restarted recreated link inherited old affinity")
			}
			binding, err := h.st.LoadTurnBinding(context.Background(), next.SessionHMAC, "build")
			if err != nil || binding.ProviderID != "b" || binding.ModelID != "m2" {
				t.Fatal("recreated durable pair wrong", err)
			}
		})
	}
}
