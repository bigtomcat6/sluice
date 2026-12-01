package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sluice/internal/catalog"
	"sluice/internal/config"
	"sluice/internal/configured"
	"sluice/internal/control"
	"sluice/internal/credentials"
	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
	"sluice/internal/session"
	"sluice/internal/store"
)

func allocationControlDocument() credentials.RouterDocument {
	doc := credentials.EmptyRouter()
	doc.Version = credentials.RouterVersionCurrent
	doc.Models = []credentials.RouterModel{
		{ID: "m1", ContextLimit: 1000, OutputLimit: 100},
		{ID: "m2", ContextLimit: 2000, OutputLimit: 200},
	}
	for _, id := range []string{"a", "b", "c"} {
		doc.Providers = append(doc.Providers, credentials.RouterProvider{
			ID: id, BaseURL: "https://fake.invalid/" + id + "/v1", Protocol: protocol.OpenAIChat,
			Auth: credentials.RouterAuth{Type: credentials.AuthTypeAPI, Key: "fake-" + id},
			Models: []credentials.RouterProviderModel{
				{Model: "m1", Upstream: id + "-one"},
				{Model: "m2", Upstream: id + "-two"},
			},
		})
	}
	doc.Links = []credentials.RouterLink{
		{ID: "alpha", Model: "m1", Models: []string{"m1", "m2"}, Attempts: 2, Route: []routepolicy.Card{{Group: "outer"}}},
		{ID: "beta", Model: "m1", Models: []string{"m1", "m2"}, Attempts: 2, Route: []routepolicy.Card{{Group: "other"}}},
	}
	doc.Groups = []routepolicy.Group{
		{ID: "inner", Name: "Inner", Kind: routepolicy.KindAllocation, Mode: "sequential",
			Members: []routepolicy.Card{{Provider: "a"}, {Provider: "b"}}},
		{ID: "outer", Name: "Outer", Kind: routepolicy.KindAllocation, Mode: "balanced",
			Members: []routepolicy.Card{{Group: "inner"}, {Provider: "c"}}},
		{ID: "other", Name: "Other", Kind: routepolicy.KindAllocation, Mode: "sequential",
			Members: []routepolicy.Card{{Provider: "b"}, {Provider: "c"}}},
	}
	return doc
}

func allocationAwait[T any](t *testing.T, ch <-chan T, stage string) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", stage)
	}
	var zero T
	return zero
}

type allocationControlFixture struct {
	api     control.ConfigurationAPI
	handler http.Handler
	router  *session.Router
	runtime *session.Runtime
	store   *store.Store
	path    string
	doc     credentials.RouterDocument
}

func newAllocationControlFixture(t *testing.T, writeRouter func(context.Context, string, credentials.RouterDocument) (credentials.AccountWriteResult, error)) *allocationControlFixture {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	cfg, err := config.ParseLoaded([]byte(c1Server))
	if err != nil {
		t.Fatal(err)
	}
	doc := allocationControlDocument()
	path := filepath.Join(home, "router.json")
	if _, err := credentials.WriteRouter(path, doc); err != nil {
		t.Fatal(err)
	}
	view, err := compileRouterDocument(cfg, path, catalog.Builtins(), doc, strings.Repeat("a", 64))
	if err != nil {
		t.Fatal(err)
	}
	runtime := session.NewRuntime(view)
	st, err := openFixtureStore(t, filepath.Join(home, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	router, err := session.NewRouter(session.RouterDeps{
		Runtime: runtime, Store: st, RouterPath: path,
		CompileCandidate: func(candidate credentials.RouterDocument, revision string) (*configured.View, error) {
			return compileRouterDocument(cfg, path, catalog.Builtins(), candidate, revision)
		},
		WriteRouter: writeRouter,
	})
	if err != nil {
		t.Fatal(err)
	}
	api := configurationForControl(router, runtime, path, catalog.Builtins(), nil)
	handler := control.NewConfigurationHandler(task6ControlSource{}, "fake-control", "127.0.0.1:8788", switchForControl(router), api)
	return &allocationControlFixture{api: api, handler: handler, router: router, runtime: runtime, store: st, path: path, doc: doc}
}

func decodedConfigGet(t *testing.T, w *httptest.ResponseRecorder) control.ConfigDocument {
	t.Helper()
	if w.Code != http.StatusOK {
		t.Fatalf("GET status %d: %s", w.Code, w.Body.String())
	}
	var out control.ConfigDocument
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func allocationControlCandidate() credentials.RouterDocument {
	doc := allocationControlDocument()
	d := credentials.RouterProvider{
		ID: "d", BaseURL: "https://fake.invalid/d/v1", Protocol: protocol.OpenAIChat,
		Auth: credentials.RouterAuth{Type: credentials.AuthTypeAPI, Key: "fake-d"},
		Models: []credentials.RouterProviderModel{
			{Model: "m1", Upstream: "d-one"},
			{Model: "m2", Upstream: "d-two"},
		},
	}
	doc.Providers = append(doc.Providers, d)
	doc.Groups = append(doc.Groups, routepolicy.Group{
		ID: "extra", Name: "Extra", Kind: routepolicy.KindAllocation, Mode: "sequential",
		Members: []routepolicy.Card{{Provider: "d"}},
	})
	outer := doc.Groups[1]
	outer.Members = []routepolicy.Card{{Group: "inner"}, {Group: "extra"}, {Provider: "c"}}
	doc.Groups[1] = outer
	return doc
}

func allocationControlPut(t *testing.T, f *allocationControlFixture, doc credentials.RouterDocument) []byte {
	t.Helper()
	schedules := append([]routepolicy.Schedule{}, doc.Schedules...)
	groups := append([]routepolicy.Group{}, doc.Groups...)
	body, err := json.Marshal(control.ConfigUpdate{
		RouterVersion: credentials.RouterVersionCurrent,
		BaseRevision:  f.runtime.Load().Revision(),
		Models:        doc.Models, Providers: doc.Providers, Links: doc.Links,
		Schedules: &schedules, Groups: &groups,
	})
	if err != nil {
		t.Fatal(err)
	}
	return body
}

// TestAllocationControlGETUsesPublishedSnapshot publishes a candidate whose
// rename is visible on disk but whose memory view is not yet installed. GET
// must never pair the new document with the old revision/policy.
func TestAllocationControlGETUsesPublishedSnapshot(t *testing.T) {
	renamed := make(chan struct{})
	release := make(chan struct{})
	f := newAllocationControlFixture(t, func(ctx context.Context, path string, doc credentials.RouterDocument) (credentials.AccountWriteResult, error) {
		result, err := credentials.WriteRouterContext(ctx, path, doc)
		if err == nil && result.Committed {
			close(renamed)
			<-release
		}
		return result, err
	})
	initial := f.runtime.Load()
	candidate := allocationControlCandidate()
	body := allocationControlPut(t, f, candidate)

	putDone := make(chan *httptest.ResponseRecorder, 1)
	go func() { putDone <- c2APIRequest(f.handler, "PUT", "/api/v3/config", string(body)) }()
	allocationAwait(t, renamed, "rename boundary")
	if phase := f.router.AllocationPublication().Phase; phase != session.AllocationPublicationPending {
		t.Fatalf("publication phase at rename: %s", phase)
	}
	if !f.runtime.DecisionRW.TryRLock() {
		t.Fatal("decision lock held at the rename boundary")
	}
	f.runtime.DecisionRW.RUnlock()

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := f.api.Get(canceled); err == nil {
		t.Fatal("canceled GET returned a configuration")
	}

	getDone := make(chan *httptest.ResponseRecorder, 1)
	go func() { getDone <- c2APIRequest(f.handler, "GET", "/api/v3/config", "") }()
	select {
	case w := <-getDone:
		t.Fatalf("GET returned during the publication gap: %d %s", w.Code, w.Body.String())
	case <-time.After(100 * time.Millisecond):
	}

	close(release)
	put := allocationAwait(t, putDone, "put")
	if put.Code != http.StatusOK {
		t.Fatalf("PUT status %d: %s", put.Code, put.Body.String())
	}
	var result control.ConfigResult
	if err := json.Unmarshal(put.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if result.Revision == initial.Revision() {
		t.Fatal("PUT did not publish a new revision")
	}
	got := decodedConfigGet(t, allocationAwait(t, getDone, "get"))
	if got.Revision != result.Revision {
		t.Fatalf("GET revision %q != PUT revision %q", got.Revision, result.Revision)
	}
	providers := map[string]bool{}
	for _, p := range got.Providers {
		providers[p.ID] = true
	}
	if !providers["d"] {
		t.Fatalf("GET lost the published provider: %+v", providers)
	}
	groups := map[string]bool{}
	for _, g := range got.Groups {
		groups[g.ID] = true
	}
	if !groups["extra"] {
		t.Fatalf("GET paired new providers with an old policy: %+v", groups)
	}
	again := decodedConfigGet(t, c2APIRequest(f.handler, "GET", "/api/v3/config", ""))
	if again.Revision != result.Revision {
		t.Fatalf("later GET revision %q != %q", again.Revision, result.Revision)
	}
}

// TestAllocationControlGETFailureIsUnavailable keeps a committed-but-unsettled
// candidate on disk. GET must report the defined unavailable state rather than
// mixing those bytes with the still-active view.
func TestAllocationControlGETFailureIsUnavailable(t *testing.T) {
	f := newAllocationControlFixture(t, func(ctx context.Context, path string, doc credentials.RouterDocument) (credentials.AccountWriteResult, error) {
		if _, err := credentials.WriteRouterContext(ctx, path, doc); err != nil {
			return credentials.AccountWriteResult{}, err
		}
		return credentials.AccountWriteResult{}, errors.New("synthetic lost commit acknowledgement")
	})
	before := f.runtime.Load()
	body := allocationControlPut(t, f, allocationControlCandidate())
	put := c2APIRequest(f.handler, "PUT", "/api/v3/config", string(body))
	if put.Code != http.StatusServiceUnavailable {
		t.Fatalf("PUT status %d: %s", put.Code, put.Body.String())
	}
	if f.runtime.Load() != before {
		t.Fatal("failed publication changed the active view")
	}
	if phase := f.router.AllocationPublication().Phase; phase != session.AllocationPublicationPending {
		t.Fatalf("failed publication phase: %s", phase)
	}
	get := c2APIRequest(f.handler, "GET", "/api/v3/config", "")
	if get.Code != http.StatusServiceUnavailable {
		t.Fatalf("GET exposed a mixed configuration: %d %s", get.Code, get.Body.String())
	}
	if !strings.Contains(get.Body.String(), session.CodeConfigMutationUnavailable) {
		t.Fatalf("GET did not return the defined unavailable code: %s", get.Body.String())
	}
}

func TestAllocationConfigurationGetRejectsCosmeticPending(t *testing.T) {
	f := newAllocationControlFixture(t, func(ctx context.Context, path string, doc credentials.RouterDocument) (credentials.AccountWriteResult, error) {
		result, err := credentials.WriteRouterContext(ctx, path, doc)
		// Real rename succeeds, then the real Resolve hits Core's expired
		// finalization deadline. No direct phase mutation bypasses publication.
		if err == nil && result.Committed {
			result.CommittedAt = time.Now().Add(-time.Minute)
		}
		return result, err
	})
	before := f.runtime.Load()
	old := decodedConfigGet(t, c2APIRequest(f.handler, "GET", "/api/v3/config", ""))
	if old.Models[0].Name != "" || old.Revision != before.Revision() {
		t.Fatalf("old configuration: %+v", old.Models[0])
	}
	candidate := allocationControlDocument()
	candidate.Models[0].Name = "Renamed model"
	cfg, err := config.ParseLoaded([]byte(c1Server))
	if err != nil {
		t.Fatal(err)
	}
	compiled, err := compileRouterDocument(cfg, f.path, catalog.Builtins(), candidate, before.Revision())
	if err != nil || compiled.Graph().PrivateRevision() != before.Graph().PrivateRevision() {
		t.Fatalf("cosmetic-only change must keep the routing graph: %v", err)
	}
	put := c2APIRequest(f.handler, "PUT", "/api/v3/config", string(allocationControlPut(t, f, candidate)))
	if put.Code != http.StatusServiceUnavailable {
		t.Fatalf("PUT status %d: %s", put.Code, put.Body.String())
	}
	disk, err := credentials.ReadRouter(f.path)
	if err != nil || disk.Models[0].Name != "Renamed model" {
		t.Fatalf("cosmetic candidate was not renamed onto disk: %v", err)
	}
	if f.runtime.Load() != before || f.router.AllocationPublication().Phase != session.AllocationPublicationPending {
		t.Fatal("failed Resolve did not retain old memory with a pending publication")
	}
	get := c2APIRequest(f.handler, "GET", "/api/v3/config", "")
	if get.Code != http.StatusServiceUnavailable || !strings.Contains(get.Body.String(), session.CodeConfigMutationUnavailable) {
		t.Fatalf("GET exposed cosmetic candidate with old revision: %d %s", get.Code, get.Body.String())
	}
	if strings.Contains(get.Body.String(), "Renamed model") || strings.Contains(get.Body.String(), "fake-a") {
		t.Fatalf("unavailable GET leaked private configuration: %s", get.Body.String())
	}
}
