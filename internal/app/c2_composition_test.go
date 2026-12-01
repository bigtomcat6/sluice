package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sluice/internal/catalog"
	"sluice/internal/config"
	"sluice/internal/credentials"
	"sluice/internal/routepolicy"
	"sluice/internal/session"
	"sluice/internal/store"
)

// Uses exactly the compiler/budget hooks that default serve supplies, without
// opening listeners or starting a service. Every credential source is private.
func c2MutationComposition(t *testing.T) (*Dispatcher, *session.Runtime, config.Loaded, string) {
	d, r, c, p, _ := c2MutationCompositionFull(t)
	return d, r, c, p
}

func c2MutationCompositionFull(t *testing.T, configure ...func(*seams)) (*Dispatcher, *session.Runtime, config.Loaded, string, *SnapshotProducer) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	path := filepath.Join(home, "router.json")
	doc, err := credentials.ParseRouter([]byte(c1Document))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := credentials.WriteRouter(path, doc); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.ParseLoaded([]byte(c1Server))
	if err != nil {
		t.Fatal(err)
	}
	cfg.OpenCodeAuthFile = filepath.Join(home, "fake-auth.json")
	v, err := routerView(cfg, home, catalog.Builtins())
	if err != nil {
		t.Fatal(err)
	}
	runtime := session.NewRuntime(v)
	st, err := openFixtureStore(t, filepath.Join(home, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	q := store.NewCompletionQueue(st)
	t.Cleanup(func() { _ = q.Shutdown(context.Background()); _ = st.Close() })
	var producer *SnapshotProducer
	configPath := filepath.Join(home, "config.toml")
	hooks := routerMutationHooks(cfg, path, configPath, catalog.Builtins(), nil, func() *SnapshotProducer { return producer })
	hooks.roundTrip = roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Error("local configuration validation contacted upstream")
		return nil, errors.New("unexpected upstream")
	})
	for _, fn := range configure {
		fn(&hooks)
	}
	d, err := newRoutingDispatcher(cfg, st, q, bytes.Repeat([]byte("x"), 32), runtime, hooks)
	if err != nil {
		t.Fatal(err)
	}
	producer, err = newRoutingSnapshotProducer(cfg, configPath, st, d, q, runtime)
	if err != nil {
		t.Fatal(err)
	}
	if hooks.now != nil {
		producer.now = hooks.now
	}
	return d, runtime, cfg, path, producer
}

func TestC2CompositionResolvesOnlyLocalCandidateReferences(t *testing.T) {
	for _, tc := range []struct {
		name, kind, value, auth string
		valid                   bool
	}{
		{"api", "api", "C2_API_FAKE_KEY", "{}", true},
		{"env", "env", "C2_ENV_FAKE_KEY", "{}", true},
		{"env_missing", "env", "", "{}", false},
		{"env_unsafe", "env", "C2_PRIVATE INVALID_KEY", "{}", false},
		{"opencode", "opencode", "", `{"fake-entry":{"type":"api","key":"C2_AUTH_FAKE_KEY"}}`, true},
		{"opencode_missing", "opencode", "", "{}", false},
		{"opencode_empty", "opencode", "", `{"fake-entry":{"type":"api","key":""}}`, false},
		{"opencode_unsafe", "opencode", "", `{"fake-entry":{"type":"api","key":"C2_PRIVATE INVALID_KEY"}}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, runtime, cfg, path := c2MutationComposition(t)
			t.Setenv("C2_FAKE_ENV", tc.value)
			if err := os.WriteFile(cfg.OpenCodeAuthFile, []byte(tc.auth), 0600); err != nil {
				t.Fatal(err)
			}
			doc, err := credentials.ReadRouter(path)
			if err != nil {
				t.Fatal(err)
			}
			doc.Providers[0].ID = "new-provider"
			switch tc.kind {
			case "api":
				doc.Providers[0].Auth = credentials.RouterAuth{Type: "api", Key: tc.value}
			case "env":
				doc.Providers[0].Auth = credentials.RouterAuth{Type: "env", Env: "C2_FAKE_ENV"}
			default:
				doc.Providers[0].Auth = credentials.RouterAuth{Type: "opencode", Ref: "fake-entry"}
			}
			doc.Links[0].Route = []routepolicy.Card{{Provider: "new-provider"}}
			before, _ := os.ReadFile(path)
			view := runtime.Load()
			result, err := d.router.PutConfig(context.Background(), session.ConfigUpdate{BaseRevision: view.Revision(), Models: doc.Models, Providers: doc.Providers, Links: doc.Links})
			if !tc.valid {
				var field *credentials.RouterValidationError
				if !errors.As(err, &field) || field.Path != "providers[0].auth" || strings.Contains(err.Error(), "C2_PRIVATE") {
					t.Fatalf("unsafe or missing local credential validation: %v", err)
				}
				after, _ := os.ReadFile(path)
				if string(before) != string(after) || runtime.Load() != view {
					t.Fatal("unavailable reference changed authority")
				}
				return
			}
			if err != nil || result.Revision == view.Revision() {
				t.Fatal("valid local candidate refused", err)
			}
			route, err := runtime.Load().Graph().Route("build", "new-provider")
			if err != nil {
				t.Fatal(err)
			}
			key, err := d.router.ResolveSelected(context.Background(), route)
			want := tc.value
			if tc.kind == "opencode" {
				want = "C2_AUTH_FAKE_KEY"
			}
			if err != nil || key != want {
				t.Fatal("wrong candidate reference/key", err)
			}
			raw, _ := json.Marshal(struct {
				Accounts  any
				Providers any
				Endpoints any
			}{runtime.Load().Accounts(), runtime.Load().Graph().Providers(), runtime.Load().Graph().Endpoints()})
			if strings.Contains(string(raw), want) {
				t.Fatal("view contains resolved key")
			}
			// The source is still live after publication: no key is cached in View.
			if tc.kind == "env" {
				t.Setenv("C2_FAKE_ENV", "C2_ENV_REPLACED")
				want = "C2_ENV_REPLACED"
			} else if tc.kind == "opencode" {
				if err := os.WriteFile(cfg.OpenCodeAuthFile, []byte(`{"fake-entry":{"type":"api","key":"C2_AUTH_REPLACED"}}`), 0600); err != nil {
					t.Fatal(err)
				}
				want = "C2_AUTH_REPLACED"
			}
			key, err = d.router.ResolveSelected(context.Background(), route)
			if err != nil || key != want {
				t.Fatal("reference was cached", err)
			}
			back, err := credentials.ReadRouter(path)
			if err != nil {
				t.Fatal(err)
			}
			auth := back.Providers[0].Auth
			back.Providers[0].Auth = credentials.RouterAuth{Type: "keep"}
			if _, err = d.router.PutConfig(context.Background(), session.ConfigUpdate{BaseRevision: runtime.Load().Revision(), Models: back.Models, Providers: back.Providers, Links: back.Links}); err != nil {
				t.Fatal("keep lost a valid credential union", err)
			}
			back, err = credentials.ReadRouter(path)
			if err != nil || back.Providers[0].Auth != auth {
				t.Fatal("keep changed stored union", err)
			}
		})
	}
}

func TestC2CompositionBudgetIsPrecommitAndAcceptsAlignedCandidates(t *testing.T) {
	d, runtime, _, path := c2MutationComposition(t)
	doc, err := credentials.ReadRouter(path)
	if err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(path)
	view := runtime.Load()
	selection, _ := d.router.CurrentSelection("build")
	// Legal int64 document limits beyond the existing snapshot safe-integer
	// boundary must be rejected by the real precommit budget, not published.
	doc.Models[0].ContextLimit = 9007199254740992
	_, err = d.router.PutConfig(context.Background(), session.ConfigUpdate{BaseRevision: view.Revision(), Models: doc.Models, Providers: doc.Providers, Links: doc.Links})
	var se *session.Error
	if !errors.As(err, &se) || se.Code != session.CodeConfigInvalid {
		t.Fatalf("candidate budget did not reject: %v", err)
	}
	after, _ := os.ReadFile(path)
	current, _ := d.router.CurrentSelection("build")
	if string(before) != string(after) || runtime.Load() != view || current != selection {
		t.Fatal("budget failure changed committed state")
	}
	doc, err = credentials.ReadRouter(path)
	if err != nil {
		t.Fatal(err)
	}
	added := doc.Links[0]
	added.ID = "added"
	doc.Links = append(doc.Links, added)
	if _, err = d.router.PutConfig(context.Background(), session.ConfigUpdate{BaseRevision: view.Revision(), Models: doc.Models, Providers: doc.Providers, Links: doc.Links}); err != nil {
		t.Fatal("budget refused new aligned cell", err)
	}
	if row, ok := d.router.CurrentSelection("added"); !ok || row.ProviderID != "fake" || row.Generation != 1 {
		t.Fatal("new cell did not align")
	}
	if _, err = d.router.SwitchModel(context.Background(), "added", "small"); err != nil {
		t.Fatal("budget refused model switch", err)
	}
	// A surviving link becoming unassigned needs nullable selection, not an
	// invented upstream or a blanket rejection by the old non-empty budget.
	doc, err = credentials.ReadRouter(path)
	if err != nil {
		t.Fatal(err)
	}
	doc.Providers[0].Models = []credentials.RouterProviderModel{{Model: "small"}}
	doc.Links[0].Route = []routepolicy.Card{}
	if _, err = d.router.PutConfig(context.Background(), session.ConfigUpdate{BaseRevision: runtime.Load().Revision(), Models: doc.Models, Providers: doc.Providers, Links: doc.Links}); err != nil {
		t.Fatal("budget refused unassigned link", err)
	}
	if _, ok := d.router.CurrentSelection("build"); ok {
		t.Fatal("unassigned link kept a selection")
	}
}

func TestC2MissingLinkMessageDoesNotEchoUnvalidatedNames(t *testing.T) {
	for _, name := range []string{"PRIVATE\nKEY", "../PRIVATE_KEY", "API"} {
		if strings.Contains(linkNotFoundMessage(name), name) {
			t.Fatal("unvalidated link name echoed")
		}
	}
}
