package app

import (
	"context"
	"encoding/json"
	"os"
	"testing"

	"sluice/internal/catalog"
	"sluice/internal/control"
	"sluice/internal/credentials"
)

func TestC2HTTPUnchangedUnavailableAuthAllowsEditAndModelSwitch(t *testing.T) {
	for _, kind := range []string{"env", "opencode"} {
		t.Run(kind, func(t *testing.T) {
			calls := 0
			d, runtime, cfg, path, p := c2MutationCompositionFull(t, func(h *seams) {
				h.resolveCredential = func(ctx context.Context, ref credentials.Ref) (string, error) {
					calls++
					return credentials.Resolve(ctx, ref)
				}
			})
			t.Setenv("C2_CORRECTION_FAKE_ENV", "fake-valid-key")
			if err := os.WriteFile(cfg.OpenCodeAuthFile, []byte(`{"fake-entry":{"type":"api","key":"fake-valid-key"}}`), 0600); err != nil {
				t.Fatal(err)
			}
			h := control.NewConfigurationHandler(p, "fake-control", "127.0.0.1:8788", nil, configurationForControl(d.router, runtime, path, catalog.Builtins(), p.generate))
			doc, err := credentials.ReadRouter(path)
			if err != nil {
				t.Fatal(err)
			}
			auth := credentials.RouterAuth{Type: "env", Env: "C2_CORRECTION_FAKE_ENV"}
			if kind == "opencode" {
				auth = credentials.RouterAuth{Type: "opencode", Ref: "fake-entry"}
			}
			doc.Providers[0].Auth = auth
			put := func() {
				t.Helper()
				raw, err := json.Marshal(control.ConfigUpdate{RouterVersion: 6, BaseRevision: runtime.Load().Revision(), Models: doc.Models, Providers: doc.Providers, Links: doc.Links})
				if err != nil {
					t.Fatal(err)
				}
				if w := c2APIRequest(h, "PUT", "/api/v3/config", string(raw)); w.Code != 200 {
					t.Fatal("PUT", w.Code, w.Body.String())
				}
			}
			put()
			if calls != 1 {
				t.Fatalf("changed credential was not preflighted once: %d", calls)
			}
			calls = 0
			t.Setenv("C2_CORRECTION_FAKE_ENV", "")
			if err := os.WriteFile(cfg.OpenCodeAuthFile, []byte(`{}`), 0600); err != nil {
				t.Fatal(err)
			}
			link := doc.Links[0]
			link.ID = "tester"
			doc.Links = append(doc.Links, link)
			put() // Explicitly resubmitting the same union is also unchanged.
			doc.Providers[0].Auth = credentials.RouterAuth{Type: "keep"}
			put()
			if w := c2APIRequest(h, "POST", "/api/v3/endpoints/build/model", `{"model":"small"}`); w.Code != 200 {
				t.Fatal("model switch", w.Code, w.Body.String())
			}
			if calls != 0 {
				t.Fatalf("unchanged sources resolved %d times", calls)
			}
			back, err := credentials.ReadRouter(path)
			if err != nil || back.Providers[0].Auth != auth || back.Links[0].Model != "small" || len(back.Links) != 2 {
				t.Fatal("edit/switch did not preserve and publish document", err)
			}
			// Admission still checks credentials; a successful edit is not a bypass.
			route, err := runtime.Load().Graph().Route("build", "fake")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := d.router.ResolveSelected(context.Background(), route); err == nil {
				t.Fatal("data-plane credential validation was bypassed")
			}
		})
	}
}

func TestC2HTTPNewOrChangedUnavailableAuthIs400BeforeCommit(t *testing.T) {
	for _, mode := range []string{"new", "changed_type", "changed_source"} {
		for _, kind := range []string{"env", "opencode"} {
			t.Run(mode+"/"+kind, func(t *testing.T) {
				d, runtime, cfg, path, p := c2MutationCompositionFull(t)
				t.Setenv("C2_CORRECTION_FAKE_MISSING", "")
				if err := os.WriteFile(cfg.OpenCodeAuthFile, []byte(`{"fake-entry":{"type":"api","key":"fake-valid-key"}}`), 0600); err != nil {
					t.Fatal(err)
				}
				h := control.NewConfigurationHandler(p, "fake-control", "127.0.0.1:8788", nil, configurationForControl(d.router, runtime, path, catalog.Builtins(), p.generate))
				doc, err := credentials.ReadRouter(path)
				if err != nil {
					t.Fatal(err)
				}
				put := func() (int, string) {
					t.Helper()
					raw, err := json.Marshal(control.ConfigUpdate{RouterVersion: 6, BaseRevision: runtime.Load().Revision(), Models: doc.Models, Providers: doc.Providers, Links: doc.Links})
					if err != nil {
						t.Fatal(err)
					}
					w := c2APIRequest(h, "PUT", "/api/v3/config", string(raw))
					return w.Code, w.Body.String()
				}
				if mode == "changed_source" {
					t.Setenv("C2_CORRECTION_FAKE_PRESENT", "fake-valid-key")
					doc.Providers[0].Auth = credentials.RouterAuth{Type: "env", Env: "C2_CORRECTION_FAKE_PRESENT"}
					if kind == "opencode" {
						doc.Providers[0].Auth = credentials.RouterAuth{Type: "opencode", Ref: "fake-entry"}
					}
					if code, body := put(); code != 200 {
						t.Fatal("initial source", code, body)
					}
				}
				index, wantPath := 0, "providers[0].auth"
				if mode == "new" {
					provider := doc.Providers[0]
					provider.ID = "new-provider"
					doc.Providers = append(doc.Providers, provider)
					index, wantPath = 1, "providers[1].auth"
				}
				doc.Providers[index].Auth = credentials.RouterAuth{Type: "env", Env: "C2_CORRECTION_FAKE_MISSING"}
				if kind == "opencode" {
					doc.Providers[index].Auth = credentials.RouterAuth{Type: "opencode", Ref: "fake-missing-entry"}
				}
				before, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				view := runtime.Load()
				selection, _ := d.router.CurrentSelection("build")
				code, body := put()
				var response struct {
					Error struct {
						Path string `json:"path"`
					} `json:"error"`
				}
				if json.Unmarshal([]byte(body), &response) != nil || code != 400 || response.Error.Path != wantPath {
					t.Fatalf("want HTTP 400 at %s, got %d %s", wantPath, code, body)
				}
				after, err := os.ReadFile(path)
				current, _ := d.router.CurrentSelection("build")
				if err != nil || string(before) != string(after) || runtime.Load() != view || current != selection {
					t.Fatal("rejected source changed authority", err)
				}
			})
		}
	}
}
