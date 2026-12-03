package app

import (
	"context"
	"errors"
	"io"
	"net/http"
	"sluice/internal/control"
	"sluice/internal/credentials"
	"sluice/internal/modelcatalog"
	"sluice/internal/routepolicy"
	"strings"
	"sync/atomic"
	"testing"
)

type catalogRoundTrip func(*http.Request) (*http.Response, error)

func (f catalogRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func TestCatalogListNoNetworkNoKeyRead(t *testing.T) {
	f := newTask6ControlFixture(t)
	var calls atomic.Int32
	s := modelcatalog.NewService(modelcatalog.Dependencies{Transport: catalogRoundTrip(func(*http.Request) (*http.Response, error) { calls.Add(1); t.Fatal("GET did network"); return nil, nil })})
	api := catalogForControl(f.runtime, s, func(context.Context, credentials.Ref) (string, error) {
		calls.Add(1)
		t.Fatal("GET read key")
		return "", nil
	}, nil, "")
	p, e := api.List(context.Background(), "p1", modelcatalog.PageQuery{})
	if e != nil || p.Status != "not_loaded" || calls.Load() != 0 {
		t.Fatal(p, e)
	}
}
func TestCatalogControlConfigChangedDuringFetch(t *testing.T) {
	f := newTask6ControlFixture(t)
	started := make(chan struct{})
	release := make(chan struct{})
	s := modelcatalog.NewService(modelcatalog.Dependencies{Transport: catalogRoundTrip(func(r *http.Request) (*http.Response, error) {
		close(started)
		<-release
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"data":[{"id":"x"}]}`))}, nil
	})})
	api := catalogForControl(f.runtime, s, func(context.Context, credentials.Ref) (string, error) { return "synthetic", nil }, nil, "")
	done := make(chan error, 1)
	go func() { _, e := api.RefreshProvider(context.Background(), "p1"); done <- e }()
	<-started
	doc, e := f.api.Get(context.Background())
	if e != nil {
		t.Fatal(e)
	}
	models := []credentials.RouterModel{{ID: "large", ContextLimit: 2000, OutputLimit: 200}}
	_, e = f.api.Put(context.Background(), control.ConfigUpdate{BaseRevision: doc.Revision, Models: models, Providers: f.doc.Providers, Links: f.doc.Links})
	if e != nil {
		t.Fatal(e)
	}
	close(release)
	e = <-done
	if ce, ok := e.(*control.ConfigError); !ok || ce.Status != 409 || ce.Code != "config_changed" {
		t.Fatal(e)
	}
	page, e := api.List(context.Background(), "p1", modelcatalog.PageQuery{})
	if e != nil || page.Status != "not_loaded" {
		t.Fatal("old cache published", page, e)
	}
}
func TestCatalogReferenceFallbackUsesCapturedBaseAndValidatesSelection(t *testing.T) {
	f := newTask6ControlFixture(t)
	var network, resolved atomic.Int32
	s := modelcatalog.NewService(modelcatalog.Dependencies{Transport: catalogRoundTrip(func(r *http.Request) (*http.Response, error) {
		network.Add(1)
		if r.URL.String() != modelcatalog.MetadataURL {
			t.Fatalf("GET reached %s", r.URL)
		}
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{
			"p1md":{"name":"P1 Reference","api":"http://127.0.0.1:19001/v1","models":{"e":{"id":"e","name":"Endpoint Entity","limit":{"context":999},"cost":{"input":"1"},"tool_call":true}}},
			"noapi":{"name":"No API","models":{"n":{"id":"n","name":"No API Entity"}}}
		}`))}, nil
	})})
	if _, err := s.RefreshMetadata(context.Background()); err != nil {
		t.Fatal(err)
	}
	api := catalogForControl(f.runtime, s, func(context.Context, credentials.Ref) (string, error) {
		resolved.Add(1)
		t.Fatal("GET resolved a credential")
		return "", nil
	}, nil, "")
	page, err := api.List(context.Background(), "p1", modelcatalog.PageQuery{})
	if err != nil || page.ListSource == nil || *page.ListSource != "models.dev" || page.ReferenceProvider == nil || *page.ReferenceProvider != "p1md" {
		t.Fatalf("endpoint reference: %+v %v", page, err)
	}
	if page.UpdatedAt != nil || len(page.Items) != 1 || page.Items[0].UpstreamID != "e" || page.Items[0].ContextLimit != nil || page.Items[0].Details != nil {
		t.Fatalf("reference row: %+v", page)
	}
	// An api-less provider is retained and explicitly selectable.
	page, err = api.List(context.Background(), "p1", modelcatalog.PageQuery{CatalogProvider: "noapi"})
	if err != nil || page.ReferenceProvider == nil || *page.ReferenceProvider != "noapi" || len(page.Items) != 1 || page.Items[0].UpstreamID != "n" {
		t.Fatalf("api-less selection: %+v %v", page, err)
	}
	if page.ReferenceProviders == nil || len(page.ReferenceProviders) != 2 {
		t.Fatalf("choices: %+v", page.ReferenceProviders)
	}
	_, err = api.List(context.Background(), "p1", modelcatalog.PageQuery{CatalogProvider: "unknown"})
	var ce *control.ConfigError
	if !errors.As(err, &ce) || ce.Status != 400 || ce.Code != "invalid_request" {
		t.Fatalf("unknown selection: %#v", err)
	}
	if network.Load() != 1 || resolved.Load() != 0 {
		t.Fatalf("network=%d resolved=%d", network.Load(), resolved.Load())
	}
}

func TestCatalogRefreshAfterProviderRecreate(t *testing.T) {
	f := newTask6ControlFixture(t)
	s := modelcatalog.NewService(modelcatalog.Dependencies{Transport: catalogRoundTrip(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"data":[{"id":"old"}]}`))}, nil
	})})
	api := catalogForControl(f.runtime, s, func(context.Context, credentials.Ref) (string, error) { return "synthetic", nil }, nil, "")
	if _, e := api.RefreshProvider(context.Background(), "p1"); e != nil {
		t.Fatal(e)
	}
	old, e := f.api.Get(context.Background())
	if e != nil {
		t.Fatal(e)
	}
	links := append([]credentials.RouterLink(nil), f.doc.Links...)
	links[0].Route = []routepolicy.Card{{Provider: "p2"}}
	result, e := f.api.Put(context.Background(), control.ConfigUpdate{BaseRevision: old.Revision, Models: f.doc.Models, Providers: f.doc.Providers[1:], Links: links})
	if e != nil {
		t.Fatal(e)
	}
	if _, e = api.List(context.Background(), "p1", modelcatalog.PageQuery{}); e == nil {
		t.Fatal("deleted provider still visible")
	}
	// Existing authority retires deleted IDs. Never weaken it to manufacture a
	// recreated-provider test: the attempted reuse must fail at the config API.
	_, e = f.api.Put(context.Background(), control.ConfigUpdate{BaseRevision: result.Revision, Models: f.doc.Models, Providers: f.doc.Providers, Links: f.doc.Links})
	if e == nil {
		t.Fatal("retired provider ID resurrected")
	}
	replacement := f.doc.Providers[0]
	replacement.ID = "replacement"
	providers := append(append([]credentials.RouterProvider(nil), f.doc.Providers[1:]...), replacement)
	_, e = f.api.Put(context.Background(), control.ConfigUpdate{BaseRevision: result.Revision, Models: f.doc.Models, Providers: providers, Links: links})
	if e != nil {
		t.Fatal(e)
	}
	page, e := api.List(context.Background(), "replacement", modelcatalog.PageQuery{})
	if e != nil || page.Status != "not_loaded" {
		t.Fatal("replacement inherited old cache", page, e)
	}
}

func TestCatalogDescribeUsesLocalMetadataWithoutCredentialOrNetwork(t *testing.T) {
	f := newTask6ControlFixture(t)
	var calls atomic.Int32
	s := modelcatalog.NewService(modelcatalog.Dependencies{Transport: catalogRoundTrip(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"openai":{"name":"OpenAI","api":"https://api.openai.com/v1","models":{"gpt-5":{"id":"gpt-5","limit":{"context":128000,"output":32000}}}}}`))}, nil
	})})
	if _, err := s.RefreshMetadata(context.Background()); err != nil {
		t.Fatal(err)
	}
	calls.Store(0)
	api := catalogForControl(f.runtime, s, func(context.Context, credentials.Ref) (string, error) {
		t.Fatal("describe resolved a credential")
		return "", nil
	}, nil, "")
	result, err := api.Describe(context.Background(), control.ModelDescribeRequest{
		BaseURL: "https://proxy.invalid/v1", IDs: []string{"GPT-5", "unknown"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Items) != 2 ||
		result.Items[0].Match == nil || *result.Items[0].Match != "same_model" ||
		result.Items[0].ContextLimit == nil || *result.Items[0].ContextLimit != 128000 ||
		result.Items[0].OutputLimit == nil || *result.Items[0].OutputLimit != 32000 {
		t.Fatalf("resolved item: %+v", result.Items)
	}
	if result.Items[1].Match != nil || result.Items[1].ContextLimit != nil || result.Items[1].OutputLimit != nil {
		t.Fatalf("unknown item must be null: %+v", result.Items[1])
	}
	if calls.Load() != 0 {
		t.Fatalf("describe contacted the network: calls=%d", calls.Load())
	}
}
