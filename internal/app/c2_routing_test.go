package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"sluice/internal/catalog"
	"sluice/internal/config"
	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/gateway"
	"sluice/internal/session"
	"sluice/internal/store"
)

func TestC2CompilerDispatcherHotLinksAndPinnedModel(t *testing.T) {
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
	defer st.Close()
	q := store.NewCompletionQueue(st)
	defer q.Shutdown(context.Background())
	var models, keys, paths []string
	d, err := newRoutingDispatcher(cfg, st, q, bytes.Repeat([]byte("x"), 32), runtime, seams{
		routerPath: path,
		compileCandidate: func(doc credentials.RouterDocument, revision string) (*configured.View, error) {
			return compileRouterDocument(cfg, path, catalog.Builtins(), doc, revision)
		},
		roundTrip: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			var body struct {
				Model string `json:"model"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
			models = append(models, body.Model)
			keys = append(keys, r.Header.Get("Authorization"))
			paths = append(paths, r.URL.String())
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))}, nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	request, _ := gateway.ValidateRequest([]byte(`{"model":"router","messages":[{"role":"user","content":"x"}]}`))
	sel, _, err := d.router.Begin(context.Background(), "build", strings.Repeat("a", 64), request, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.router.SwitchModel(context.Background(), "build", "small"); err != nil {
		t.Fatal(err)
	}
	if err := d.runFailover(context.Background(), httptest.NewRecorder(), sel); err != nil {
		t.Fatal(err)
	}
	if len(models) != 1 || models[0] != "vendor/large" || keys[0] != "Bearer C1_FAKE_SECRET" {
		t.Fatal("mutation changed in-flight wire route")
	}
	continuation, _ := gateway.ValidateRequest([]byte(`{"model":"router","messages":[{"role":"assistant","content":"x"}]}`))
	sel, _, err = d.router.Begin(context.Background(), "build", strings.Repeat("a", 64), continuation, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if sel.Route.ModelID != "large" || sel.Decision != "turn_continuation" {
		t.Fatal("app compiler lost old model membership")
	}
	d.router.End(sel, time.Now(), nil, false)
	doc.Links[0].Model = "small"
	doc.Links[0].ID = "next"
	doc.Providers[0].Auth = credentials.RouterAuth{Type: "api", Key: "C2_NEW_FAKE_KEY"}
	result, err := d.router.PutConfig(context.Background(), session.ConfigUpdate{BaseRevision: runtime.Load().Revision(), Models: doc.Models, Providers: doc.Providers, Links: doc.Links})
	if err != nil {
		t.Fatal(err)
	}
	if result.Revision == v.Revision() {
		t.Fatal("revision did not change")
	}
	if _, exists := runtime.Load().Graph().Endpoint("build"); exists {
		t.Fatal("removed link still resolves")
	}
	if _, exists := runtime.Load().Graph().Endpoint("next"); !exists {
		t.Fatal("new link unavailable")
	}
	rc := configured.RequestContext{Resource: "chat"}
	header := http.Header{"X-Session-Id": []string{"fake-session"}}
	if err := d.DispatchRequest(context.Background(), httptest.NewRecorder(), rc, header, json.RawMessage(`{"model":"next","messages":[{"role":"user","content":"x"}]}`)); err != nil {
		t.Fatal(err)
	}
	if len(models) != 2 || models[1] != "small" || keys[1] != "Bearer C2_NEW_FAKE_KEY" || !strings.HasPrefix(paths[1], "http://127.0.0.1:12345/") {
		t.Fatal("new link used wrong model/key/address")
	}
}

func TestC2DeletedLinkAdmissionRaceNamesValidatedLink(t *testing.T) {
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
	defer st.Close()
	q := store.NewCompletionQueue(st)
	defer q.Shutdown(context.Background())
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	d, err := newRoutingDispatcher(cfg, st, q, bytes.Repeat([]byte("x"), 32), runtime, seams{routerPath: path, compileCandidate: func(doc credentials.RouterDocument, revision string) (*configured.View, error) {
		return compileRouterDocument(cfg, path, catalog.Builtins(), doc, revision)
	}, validate: func(raw []byte) (gateway.ValidatedRequest, error) {
		close(entered)
		<-release
		return gateway.ValidateRequest(raw)
	}, roundTrip: roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Error("deleted link reached upstream")
		return nil, errors.New("unexpected upstream")
	})})
	if err != nil {
		t.Fatal(err)
	}
	rc := configured.RequestContext{Resource: "chat"}
	w := httptest.NewRecorder()
	done := make(chan error, 1)
	go func() {
		done <- d.DispatchRequest(context.Background(), w, rc, http.Header{"X-Session-Id": []string{"fake-session"}}, json.RawMessage(`{"model":"build","messages":[{"role":"user","content":"x"}]}`))
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("validation barrier not reached")
	}
	doc.Links = []credentials.RouterLink{}
	if _, err := d.router.PutConfig(context.Background(), session.ConfigUpdate{BaseRevision: runtime.Load().Revision(), Models: doc.Models, Providers: doc.Providers, Links: doc.Links}); err != nil {
		t.Fatal(err)
	}
	unblock()
	select {
	case err = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("deleted admission did not finish")
	}
	var appErr *Error
	if !errors.As(err, &appErr) || w.Code != 404 || appErr.Code != "link_not_found" || !strings.Contains(w.Body.String(), "没有路由 build") || !strings.Contains(w.Body.String(), "新建同名路由即可恢复") {
		t.Fatalf("missing named recovery diagnostic: status=%d body=%s err=%v", w.Code, w.Body.String(), err)
	}
}

func TestC2CompilerFieldErrorsAreSafe(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cfg, err := config.ParseLoaded([]byte(c1Server))
	if err != nil {
		t.Fatal(err)
	}
	cfg.OpenCodeAuthFile = filepath.Join(home, "fake-auth.json")
	for _, tc := range []struct {
		name, path string
		change     func(*credentials.RouterDocument)
	}{
		{"address", "providers[0].base_url", func(d *credentials.RouterDocument) { d.Providers[0].BaseURL = "http://PRIVATE_KEY.invalid/v1" }},
		{"name", "providers[0].name", func(d *credentials.RouterDocument) { d.Providers[0].Name = "PRIVATE_KEY\n" }},
		{"body", "links[0].body", func(d *credentials.RouterDocument) {
			d.Links[0].Body = map[string]json.RawMessage{"PRIVATE_KEY": json.RawMessage(`{"broken"`)}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc, _ := credentials.ParseRouter([]byte(c1Document))
			tc.change(&doc)
			_, err := compileRouterDocument(cfg, filepath.Join(home, "router.json"), catalog.Builtins(), doc, strings.Repeat("a", 64))
			var field *credentials.RouterValidationError
			if !errors.As(err, &field) || field.Path != tc.path || strings.Contains(err.Error(), "PRIVATE_KEY") {
				t.Fatalf("unsafe/untyped compile error: %v", err)
			}
		})
	}
	if _, err := os.Stat(filepath.Join(home, "router.json")); !os.IsNotExist(err) {
		t.Fatal("pure compiler performed file writes")
	}
}
