package app

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"sluice/internal/catalog"
	"sluice/internal/config"
	"sluice/internal/control"
	"sluice/internal/credentials"
	"sluice/internal/gateway"
	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
	"sluice/internal/session"
)

type configLimitsCase struct {
	doc     credentials.RouterDocument
	path    string
	api     control.ConfigurationAPI
	handler http.Handler
	runtime *session.Runtime
	cfg     config.Loaded
}

func routerLimitIntPtr(value int) *int { return &value }

// configLimitsFixture writes a v6 document with a second synthetic provider.
// Provider "fake" carries a provider limit and a model limit on "large";
// provider "second" carries none. Both serve the same public models.
func configLimitsFixture(t *testing.T, protocols ...protocol.ID) *configLimitsCase {
	t.Helper()
	d, runtime, cfg, path, p := c2MutationCompositionFull(t)
	doc, err := credentials.ReadRouter(path)
	if err != nil {
		t.Fatal(err)
	}
	preset := "deepseek"
	doc.Models = []credentials.RouterModel{
		{ID: "large", ContextLimit: 1000, OutputLimit: 200},
		{ID: "small", ContextLimit: 500, OutputLimit: 100},
	}
	doc.Providers = []credentials.RouterProvider{
		doc.Providers[0],
		{ID: "second", Name: "Second", Preset: &preset, Protocol: protocol.OpenAIChat, Auth: credentials.RouterAuth{Type: credentials.AuthTypeAPI, Key: "LIMITS_SYNTHETIC_SECOND"}, Models: []credentials.RouterProviderModel{{Model: "large"}, {Model: "small"}}},
	}
	doc.Providers[0].Limits = &credentials.RouterLimits{
		Concurrency: routerLimitIntPtr(1),
		Rates:       []credentials.RouterRate{{Unit: "requests", Per: "minute", Limit: 60}},
	}
	doc.Providers[0].Models[0].Limits = &credentials.RouterLimits{Concurrency: routerLimitIntPtr(1)}
	if len(protocols) > 0 {
		doc.Providers[0].Protocol = protocols[0]
	}
	doc.Links[0].Route = []routepolicy.Card{{Provider: doc.Providers[0].ID}, {Provider: "second"}}
	doc.Links[0].Attempts = 2
	if _, err := credentials.WriteRouter(path, doc); err != nil {
		t.Fatal(err)
	}
	api := configurationForControl(d.router, runtime, path, catalog.Builtins(), nil)
	h := control.NewConfigurationHandler(p, "fake-control", "127.0.0.1:8788", switchForControl(d.router), api)
	return &configLimitsCase{doc: doc, path: path, api: api, handler: h, runtime: runtime, cfg: cfg}
}

// cloneWithoutLimits mirrors a current control client: it never saw limits on
// GET, so its PUT body carries none.
func cloneWithoutLimits(doc credentials.RouterDocument) []credentials.RouterProvider {
	out := make([]credentials.RouterProvider, len(doc.Providers))
	for i, p := range doc.Providers {
		p.Limits = nil
		p.Models = append([]credentials.RouterProviderModel(nil), p.Models...)
		for j := range p.Models {
			p.Models[j].Limits = nil
		}
		out[i] = p
	}
	return out
}

func currentRevision(t *testing.T, api control.ConfigurationAPI) string {
	t.Helper()
	doc, err := api.Get(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return doc.Revision
}

func putControl(t *testing.T, h http.Handler, body any) *httptest.ResponseRecorder {
	t.Helper()
	if in, ok := body.(control.ConfigUpdate); ok {
		in.RouterVersion = credentials.RouterVersionCurrent
		body = in
	}
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	return c2APIRequest(h, "PUT", "/api/v3/config", string(raw))
}

// GET exposes the declared limits at both scopes and omits unlimited scopes,
// while the private document on disk is untouched by the read.
func TestConfigGETExposesDeclaredLimitsOnly(t *testing.T) {
	f := configLimitsFixture(t)
	w := c2APIRequest(f.handler, "GET", "/api/v3/config", "")
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	var got struct {
		Providers []struct {
			Limits *credentials.RouterLimits `json:"limits"`
			Models []struct {
				Model    string                    `json:"model"`
				Upstream string                    `json:"upstream"`
				Limits   *credentials.RouterLimits `json:"limits"`
			} `json:"models"`
		} `json:"providers"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Providers) != 2 || len(got.Providers[0].Models) != 2 {
		t.Fatalf("providers/models = %d/%d", len(got.Providers), len(got.Providers[0].Models))
	}
	if !reflect.DeepEqual(got.Providers[0].Limits, f.doc.Providers[0].Limits) {
		t.Fatalf("provider limits = %+v, want %+v", got.Providers[0].Limits, f.doc.Providers[0].Limits)
	}
	if got.Providers[0].Models[0].Model != "large" || !reflect.DeepEqual(got.Providers[0].Models[0].Limits, f.doc.Providers[0].Models[0].Limits) {
		t.Fatalf("model limits lost identity or value: %+v", got.Providers[0].Models[0])
	}
	if got.Providers[0].Models[1].Limits != nil || got.Providers[1].Limits != nil || got.Providers[1].Models[0].Limits != nil || got.Providers[1].Models[1].Limits != nil {
		t.Fatal("GET invented limits on an unlimited scope")
	}
	saved, err := credentials.ReadRouter(f.path)
	if err != nil || saved.Providers[0].Limits == nil || saved.Providers[0].Models[0].Limits == nil {
		t.Fatal("GET changed the private limits", err)
	}
}

// An ordinary rename/reorder PUT from a limits-unaware client must keep the
// private limits by provider and public-model identity.
func TestConfigPUTPreservesUnrelatedLimits(t *testing.T) {
	f := configLimitsFixture(t)
	providers := cloneWithoutLimits(f.doc)
	providers[0].Name = "Renamed After GET"
	providers[0], providers[1] = providers[1], providers[0]
	limited := providers[1]
	limited.Models[0], limited.Models[1] = limited.Models[1], limited.Models[0]
	limited.Models[1].Upstream = "different/wire-name"
	w := putControl(t, f.handler, control.ConfigUpdate{
		BaseRevision: currentRevision(t, f.api),
		Models:       f.doc.Models,
		Providers:    providers,
		Links:        f.doc.Links,
	})
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	saved, err := credentials.ReadRouter(f.path)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range saved.Providers {
		if p.ID != "fake" {
			if p.Limits != nil || len(p.Models) != 2 || p.Models[0].Limits != nil || p.Models[1].Limits != nil {
				t.Fatalf("unrelated provider %q gained limits: %+v", p.ID, p)
			}
			continue
		}
		if !reflect.DeepEqual(p.Limits, f.doc.Providers[0].Limits) {
			t.Fatalf("provider limits = %+v, want %+v", p.Limits, f.doc.Providers[0].Limits)
		}
		if p.Name != "Renamed After GET" {
			t.Fatalf("rename not saved: %q", p.Name)
		}
		for _, m := range p.Models {
			switch m.Model {
			case "large":
				if !reflect.DeepEqual(m.Limits, f.doc.Providers[0].Models[0].Limits) {
					t.Fatalf("large limits = %+v", m.Limits)
				}
			case "small":
				if m.Limits != nil {
					t.Fatalf("small gained limits: %+v", m.Limits)
				}
			}
		}
	}
}

// Deleting a limited model scope drops its limits; the retained provider scope
// keeps its own, and a new provider serving the same public model inherits none.
func TestConfigPUTDropsDeletedScopeAndDoesNotInheritNewProvider(t *testing.T) {
	f := configLimitsFixture(t)
	providers := cloneWithoutLimits(f.doc)
	// fake keeps only the limited "large" scope, second is deleted, third is new.
	providers[0].Models = providers[0].Models[:1]
	providers = append(providers, credentials.RouterProvider{
		ID: "third", Name: "Third", Preset: f.doc.Providers[1].Preset, Protocol: protocol.OpenAIChat,
		Auth:   credentials.RouterAuth{Type: credentials.AuthTypeAPI, Key: "LIMITS_SYNTHETIC_THIRD"},
		Models: []credentials.RouterProviderModel{{Model: "large"}},
	})
	links := []credentials.RouterLink{f.doc.Links[0]}
	links[0].Route = []routepolicy.Card{{Provider: "fake"}, {Provider: "third"}}
	w := putControl(t, f.handler, control.ConfigUpdate{
		BaseRevision: currentRevision(t, f.api),
		Models:       f.doc.Models,
		Providers:    []credentials.RouterProvider{providers[0], providers[2]},
		Links:        links,
	})
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	saved, err := credentials.ReadRouter(f.path)
	if err != nil {
		t.Fatal(err)
	}
	if len(saved.Providers) != 2 {
		t.Fatalf("providers = %d", len(saved.Providers))
	}
	for _, p := range saved.Providers {
		switch p.ID {
		case "fake":
			if p.Limits == nil || len(p.Models) != 1 || p.Models[0].Model != "large" || p.Models[0].Limits == nil {
				t.Fatalf("retained scope lost limits: %+v", p)
			}
		case "third":
			if p.Limits != nil || len(p.Models) != 1 || p.Models[0].Limits != nil {
				t.Fatalf("new provider inherited limits: %+v", p)
			}
		default:
			t.Fatalf("unexpected provider %q", p.ID)
		}
	}
}

// A stale revision must not change any limits; the private document stays
// byte-identical.
func TestConfigPUTStaleRevisionKeepsLimits(t *testing.T) {
	f := configLimitsFixture(t)
	providers := cloneWithoutLimits(f.doc)
	providers[0].Name = "Stale Rename"
	before, err := os.ReadFile(f.path)
	if err != nil {
		t.Fatal(err)
	}
	w := putControl(t, f.handler, control.ConfigUpdate{BaseRevision: "stale-revision", Models: f.doc.Models, Providers: providers, Links: f.doc.Links})
	if w.Code != 409 {
		t.Fatal(w.Code, w.Body.String())
	}
	after, err := os.ReadFile(f.path)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("stale PUT changed the private file", err)
	}
	saved, err := credentials.ReadRouter(f.path)
	if err != nil || saved.Providers[0].Limits == nil || saved.Providers[0].Models[0].Limits == nil {
		t.Fatal("stale PUT lost limits", err)
	}
}

// The control wire now carries limits at both scopes. GET must round-trip each
// declared object exactly and omit every unlimited scope; a limits-aware client
// PUT must be able to clear with an empty object or replace with values.
func TestConfigGETExposesLimitsAndPUTClearsOrReplaces(t *testing.T) {
	f := configLimitsFixture(t)
	doc, err := f.api.Get(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if doc.Providers[0].Limits == nil || doc.Providers[0].Models[0].Limits == nil {
		t.Fatalf("GET omitted declared limits: %+v", doc.Providers[0])
	}
	if !reflect.DeepEqual(doc.Providers[0].Limits, f.doc.Providers[0].Limits) ||
		!reflect.DeepEqual(doc.Providers[0].Models[0].Limits, f.doc.Providers[0].Models[0].Limits) {
		t.Fatal("GET changed the declared limits")
	}
	if doc.Providers[1].Limits != nil || doc.Providers[1].Models[0].Limits != nil {
		t.Fatal("GET invented limits on an unlimited provider")
	}

	base := currentRevision(t, f.api)
	clear := &credentials.RouterLimits{}
	replace := &credentials.RouterLimits{Concurrency: routerLimitIntPtr(7)}
	providers := cloneWithoutLimits(f.doc)
	providers[0].Limits = clear
	providers[0].Models[0].Limits = replace
	w := putControl(t, f.handler, control.ConfigUpdate{BaseRevision: base, Models: f.doc.Models, Providers: providers, Links: f.doc.Links})
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	saved, err := credentials.ReadRouter(f.path)
	if err != nil {
		t.Fatal(err)
	}
	if saved.Providers[0].Limits != nil {
		t.Fatalf("empty provider limits did not clear: %+v", saved.Providers[0].Limits)
	}
	if got := saved.Providers[0].Models[0].Limits; got == nil || got.Concurrency == nil || *got.Concurrency != 7 {
		t.Fatalf("model limits = %+v, want concurrency 7", got)
	}
	// A later PUT that omits both objects keeps the replacement and the cleared
	// scope canonical; omission is still keep semantics.
	providers = cloneWithoutLimits(f.doc)
	w = putControl(t, f.handler, control.ConfigUpdate{BaseRevision: currentRevision(t, f.api), Models: f.doc.Models, Providers: providers, Links: f.doc.Links})
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	saved, err = credentials.ReadRouter(f.path)
	if err != nil {
		t.Fatal(err)
	}
	if saved.Providers[0].Limits != nil || saved.Providers[0].Models[0].Limits == nil || saved.Providers[0].Models[0].Limits.Concurrency == nil || *saved.Providers[0].Models[0].Limits.Concurrency != 7 {
		t.Fatalf("omitted PUT changed saved limits: %+v", saved.Providers[0])
	}
}

// GET always reports the effective global concurrency, not the raw presence.
// An omitted PUT keeps the saved value; an explicit value, including the
// default 32, replaces it and survives a restart read.
func TestConfigMaxConcurrentRequestsGETPUT(t *testing.T) {
	f := configLimitsFixture(t)
	doc, err := f.api.Get(context.Background())
	if err != nil || doc.MaxConcurrentRequests != 32 {
		t.Fatalf("default max = %d, err=%v", doc.MaxConcurrentRequests, err)
	}
	value := 24
	w := putControl(t, f.handler, control.ConfigUpdate{BaseRevision: doc.Revision, Models: f.doc.Models, Providers: f.doc.Providers, Links: f.doc.Links, MaxConcurrentRequests: &value})
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	saved, err := credentials.ReadRouter(f.path)
	if err != nil || saved.MaxConcurrentRequests == nil || *saved.MaxConcurrentRequests != 24 {
		t.Fatalf("saved max = %v, err=%v", saved.MaxConcurrentRequests, err)
	}
	if got, _ := f.api.Get(context.Background()); got.MaxConcurrentRequests != 24 {
		t.Fatalf("GET max = %d, want 24", got.MaxConcurrentRequests)
	}
	// Omission keeps the saved 24 rather than resetting to the default.
	doc, _ = f.api.Get(context.Background())
	w = putControl(t, f.handler, control.ConfigUpdate{BaseRevision: doc.Revision, Models: f.doc.Models, Providers: f.doc.Providers, Links: f.doc.Links})
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	if got, _ := f.api.Get(context.Background()); got.MaxConcurrentRequests != 24 {
		t.Fatalf("omitted PUT reset max to %d", got.MaxConcurrentRequests)
	}
	// An explicit default restores 32 and stays declared on disk.
	doc, _ = f.api.Get(context.Background())
	restore := 32
	w = putControl(t, f.handler, control.ConfigUpdate{BaseRevision: doc.Revision, Models: f.doc.Models, Providers: f.doc.Providers, Links: f.doc.Links, MaxConcurrentRequests: &restore})
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	if got, _ := f.api.Get(context.Background()); got.MaxConcurrentRequests != 32 {
		t.Fatalf("GET max = %d, want 32", got.MaxConcurrentRequests)
	}
}

// The manual AMD daily cap is optional display metadata. GET exposes a saved
// value, PUT persists it across a fresh compile from disk, an omitted PUT keeps
// it, and an explicit zero clears it without leaving the field on disk.
func TestConfigAmdDailyPtsLimitGETPUTRoundTrip(t *testing.T) {
	f := configLimitsFixture(t)
	providers := cloneWithoutLimits(f.doc)
	providers[0].AmdDailyPtsLimit = routerLimitIntPtr(500)
	w := putControl(t, f.handler, control.ConfigUpdate{BaseRevision: currentRevision(t, f.api), Models: f.doc.Models, Providers: providers, Links: f.doc.Links})
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	doc, err := f.api.Get(context.Background())
	if err != nil || doc.Providers[0].AmdDailyPtsLimit != 500 || doc.Providers[1].AmdDailyPtsLimit != 0 {
		t.Fatalf("GET caps = %d/%d, err=%v", doc.Providers[0].AmdDailyPtsLimit, doc.Providers[1].AmdDailyPtsLimit, err)
	}
	if body := c2APIRequest(f.handler, "GET", "/api/v3/config", "").Body.String(); !strings.Contains(body, `"amd_daily_pts_limit":500`) {
		t.Fatalf("GET omitted the saved cap: %s", body)
	}
	saved, err := credentials.ReadRouter(f.path)
	if err != nil || saved.Providers[0].AmdDailyPtsLimit == nil || *saved.Providers[0].AmdDailyPtsLimit != 500 {
		t.Fatalf("saved cap = %v, err=%v", saved.Providers[0].AmdDailyPtsLimit, err)
	}
	reopened, err := routerView(f.cfg, filepath.Dir(f.path), catalog.Builtins())
	if err != nil {
		t.Fatal(err)
	}
	if spec, ok := reopened.Graph().Provider(saved.Providers[0].ID); !ok || spec.AmdDailyPtsLimit != 500 {
		t.Fatalf("reopened cap = %+v, found=%v", spec.AmdDailyPtsLimit, ok)
	}

	// A PUT that omits the cap keeps the saved value.
	providers = cloneWithoutLimits(f.doc)
	w = putControl(t, f.handler, control.ConfigUpdate{BaseRevision: currentRevision(t, f.api), Models: f.doc.Models, Providers: providers, Links: f.doc.Links})
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	if doc, err = f.api.Get(context.Background()); err != nil || doc.Providers[0].AmdDailyPtsLimit != 500 {
		t.Fatalf("omitted PUT cap = %d, err=%v", doc.Providers[0].AmdDailyPtsLimit, err)
	}
	if saved, err = credentials.ReadRouter(f.path); err != nil || saved.Providers[0].AmdDailyPtsLimit == nil || *saved.Providers[0].AmdDailyPtsLimit != 500 {
		t.Fatalf("omitted PUT saved cap = %v, err=%v", saved.Providers[0].AmdDailyPtsLimit, err)
	}

	// An explicit zero clears the cap; the private file must not keep a zero.
	providers = cloneWithoutLimits(f.doc)
	providers[0].AmdDailyPtsLimit = routerLimitIntPtr(0)
	w = putControl(t, f.handler, control.ConfigUpdate{BaseRevision: currentRevision(t, f.api), Models: f.doc.Models, Providers: providers, Links: f.doc.Links})
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	if doc, err = f.api.Get(context.Background()); err != nil || doc.Providers[0].AmdDailyPtsLimit != 0 {
		t.Fatalf("cleared GET cap = %d, err=%v", doc.Providers[0].AmdDailyPtsLimit, err)
	}
	if body := c2APIRequest(f.handler, "GET", "/api/v3/config", "").Body.String(); strings.Contains(body, "amd_daily_pts_limit") {
		t.Fatalf("GET kept a cleared cap: %s", body)
	}
	if saved, err = credentials.ReadRouter(f.path); err != nil || saved.Providers[0].AmdDailyPtsLimit != nil {
		t.Fatalf("cleared cap survived on disk: %v, err=%v", saved.Providers[0].AmdDailyPtsLimit, err)
	}
	raw, err := os.ReadFile(f.path)
	if err != nil || strings.Contains(string(raw), "amd_daily_pts_limit") {
		t.Fatalf("cleared cap was written: %v %s", err, raw)
	}
	if reopened, err = routerView(f.cfg, filepath.Dir(f.path), catalog.Builtins()); err != nil {
		t.Fatal(err)
	}
	if spec, ok := reopened.Graph().Provider(saved.Providers[0].ID); !ok || spec.AmdDailyPtsLimit != 0 {
		t.Fatalf("reopened cleared cap = %+v, found=%v", spec.AmdDailyPtsLimit, ok)
	}

	// A stale revision must not resurrect or change the cap.
	providers[0].AmdDailyPtsLimit = routerLimitIntPtr(900)
	before, err := os.ReadFile(f.path)
	if err != nil {
		t.Fatal(err)
	}
	w = putControl(t, f.handler, control.ConfigUpdate{BaseRevision: "stale-revision", Models: f.doc.Models, Providers: providers, Links: f.doc.Links})
	if w.Code != 409 {
		t.Fatal(w.Code, w.Body.String())
	}
	if after, err := os.ReadFile(f.path); err != nil || !bytes.Equal(before, after) {
		t.Fatal("stale PUT changed the private file", err)
	}
	if saved, err = credentials.ReadRouter(f.path); err != nil || saved.Providers[0].AmdDailyPtsLimit != nil {
		t.Fatalf("stale PUT restored a cap: %v, err=%v", saved.Providers[0].AmdDailyPtsLimit, err)
	}
}

// Serve installs the published global concurrency observer on the one limiter;
// this exercises the same wiring without a full listener: an active slot held
// from the startup limit is preserved when a PUT raises the limit, and the new
// capacity becomes usable immediately.
func TestConfigPUTRaisesGatewayLimiterThroughPublication(t *testing.T) {
	f := configLimitsFixture(t)
	limiter := gateway.NewLimiter(1)
	f.runtime.SetGlobalLimitObserver(limiter.SetMax)
	if !limiter.TryAcquire() {
		t.Fatal("startup slot unavailable")
	}
	doc, err := f.api.Get(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	value := 3
	w := putControl(t, f.handler, control.ConfigUpdate{BaseRevision: doc.Revision, Models: f.doc.Models, Providers: f.doc.Providers, Links: f.doc.Links, MaxConcurrentRequests: &value})
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	if !limiter.TryAcquire() || !limiter.TryAcquire() {
		t.Fatal("raised global limit did not admit queued capacity immediately")
	}
	if limiter.TryAcquire() {
		t.Fatal("limiter admitted beyond the published raise")
	}
	limiter.Release()
	limiter.Release()
	limiter.Release()
}

func TestMaxConcurrentRequestsStartupValue(t *testing.T) {
	f := configLimitsFixture(t)
	if got := maxConcurrentRequests(f.runtime.Load()); got != 32 {
		t.Fatalf("default startup max = %d, want 32", got)
	}
	doc := f.doc
	doc.MaxConcurrentRequests = routerLimitIntPtr(20)
	view, err := compileRouterDocument(f.cfg, f.path, catalog.Builtins(), doc, strings.Repeat("1", 64))
	if err != nil {
		t.Fatal(err)
	}
	if got := maxConcurrentRequests(view); got != 20 {
		t.Fatalf("configured startup max = %d, want 20", got)
	}
}

func TestSixProtocolsKeepLimitsByIdentityAndClear(t *testing.T) {
	for _, descriptor := range protocol.All() {
		t.Run(string(descriptor.ID), func(t *testing.T) {
			f := configLimitsFixture(t, descriptor.ID)
			providers := cloneWithoutLimits(f.doc)
			providers[0], providers[1] = providers[1], providers[0]
			providers[1].Models[0], providers[1].Models[1] = providers[1].Models[1], providers[1].Models[0]
			update := control.ConfigUpdate{BaseRevision: currentRevision(t, f.api), Models: f.doc.Models, Providers: providers, Links: f.doc.Links}
			if w := putControl(t, f.handler, update); w.Code != 200 {
				t.Fatal(w.Code, w.Body.String())
			}
			doc, err := f.api.Get(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			p := doc.Providers[1]
			if p.ID != "fake" || p.Protocol != descriptor.ID || !reflect.DeepEqual(p.Limits, f.doc.Providers[0].Limits) || p.Models[1].Model != "large" || !reflect.DeepEqual(p.Models[1].Limits, f.doc.Providers[0].Models[0].Limits) || p.Models[0].Limits != nil {
				t.Fatalf("protocol/limits lost identity: %+v", p)
			}
			providers[1].Limits = &credentials.RouterLimits{}
			providers[1].Models[1].Limits = &credentials.RouterLimits{}
			update.Providers = providers
			before, err := os.ReadFile(f.path)
			if err != nil {
				t.Fatal(err)
			}
			if w := putControl(t, f.handler, update); w.Code != 409 {
				t.Fatalf("stale limits clear status=%d", w.Code)
			}
			if after, err := os.ReadFile(f.path); err != nil || !bytes.Equal(before, after) {
				t.Fatal("stale clear changed private config", err)
			}
			update.BaseRevision = doc.Revision
			if w := putControl(t, f.handler, update); w.Code != 200 {
				t.Fatal(w.Code, w.Body.String())
			}
			doc, err = f.api.Get(context.Background())
			if err != nil || doc.Providers[1].Protocol != descriptor.ID || doc.Providers[1].Limits != nil || doc.Providers[1].Models[1].Limits != nil {
				t.Fatal("explicit clear lost protocol or retained limits", err)
			}
		})
	}
}
