package app

import (
	"context"
	"os"
	"testing"

	"sluice/internal/catalog"
	"sluice/internal/control"
	"sluice/internal/credentials"
)

func TestC7ExplicitSelectionDoesNotPreflightUnchangedUnavailableAuth(t *testing.T) {
	calls := 0
	d, runtime, _, path, _ := c2MutationCompositionFull(t, func(h *seams) {
		h.resolveCredential = func(ctx context.Context, ref credentials.Ref) (string, error) {
			calls++
			return credentials.Resolve(ctx, ref)
		}
	})
	api := configurationForControl(d.router, runtime, path, catalog.Builtins(), nil)
	doc, err := credentials.ReadRouter(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("C7_ONLY_FAKE_ENV", "fake-valid-key")
	doc.Providers[0].Auth = credentials.RouterAuth{Type: "env", Env: "C7_ONLY_FAKE_ENV"}
	put := func() error {
		_, err := api.Put(context.Background(), control.ConfigUpdate{BaseRevision: runtime.Load().Revision(), Models: doc.Models, Providers: doc.Providers, Links: doc.Links})
		return err
	}
	if err := put(); err != nil || calls != 1 {
		t.Fatal("changed auth did not get one local preflight", calls, err)
	}
	t.Setenv("C7_ONLY_FAKE_ENV", "")
	calls = 0
	doc.Models[0].Thinking = "high"
	if err := put(); err != nil || calls != 0 {
		t.Fatal("unchanged unavailable auth blocked explicit selection/config save", calls, err)
	}
	doc.Providers[0].Auth.Env = "C7_ONLY_FAKE_MISSING"
	before, _ := os.ReadFile(path)
	view := runtime.Load()
	err = put()
	after, _ := os.ReadFile(path)
	if e, ok := err.(*control.ConfigError); !ok || e.Status != 400 || e.Path != "providers[0].auth" || calls != 1 || string(before) != string(after) || view != runtime.Load() {
		t.Fatal("changed unavailable auth not rejected before publication", calls, err)
	}
}
