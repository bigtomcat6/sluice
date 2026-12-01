package integration

import (
	"bytes"
	"encoding/json"
	"io"
	"sluice/internal/control"
	"sluice/internal/credentials"
	"net/http"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
)

type catalogIntegrationTransport struct {
	delegate http.RoundTripper
	allowed  map[string]bool
	calls    atomic.Int32
}

func (s *catalogIntegrationTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if strings.HasSuffix(r.URL.Path, "/models") && s.allowed[r.URL.Host] {
		s.calls.Add(1)
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"data":[{"id":"catalog-new","name":"Suggested"}],"ignored":"CATALOG_PRIVATE_SENTINEL"}`)), Request: r}, nil
	}
	return s.delegate.RoundTrip(r)
}
func TestCatalogImportEndToEnd(t *testing.T) {
	f := newConfiguredCoreFixture(t, hotConfigTemplate)
	allowed := map[string]bool{}
	for host, kind := range f.spy.destinations {
		if kind == "provider" {
			allowed[host] = true
		}
	}
	spy := &catalogIntegrationTransport{delegate: http.DefaultTransport, allowed: allowed}
	http.DefaultTransport = spy
	_, stop := startConfiguredCore(t, f)
	defer stop()
	before := configuredSnapshot(t, f)
	config := c2Get(t, f)
	if len(config.Providers) == 0 {
		t.Fatal("no fixture provider")
	}
	id := config.Providers[0].ID
	path := "/api/v3/providers/" + id + "/models/"
	code, raw, e := c2HTTP(f, "GET", path+"catalog?limit=1", nil)
	var page control.ModelCatalogPage
	if e != nil || code != 200 || json.Unmarshal(raw, &page) != nil || page.Status != "not_loaded" || spy.calls.Load() != 0 {
		t.Fatalf("unloaded %d %v", code, e)
	}
	code, raw, e = c2HTTP(f, "POST", path+"refresh", nil)
	if e != nil || code != 200 || spy.calls.Load() != 1 {
		t.Fatalf("refresh %d %v %s", code, e, raw)
	}
	code, raw, e = c2HTTP(f, "GET", path+"catalog", nil)
	if e != nil || code != 200 || json.Unmarshal(raw, &page) != nil || len(page.Items) != 1 || page.Items[0].UpstreamID != "catalog-new" || page.Items[0].ContextLimit != nil {
		t.Fatalf("list %d %v %s", code, e, raw)
	}
	if bytes.Contains(raw, []byte("CATALOG_PRIVATE_SENTINEL")) || bytes.Contains(raw, []byte("synthetic-chat-key")) {
		t.Fatal("catalog response leaked raw data")
	}
	doc, e := credentials.ReadRouter(filepath.Join(f.StateDir, "router.json"))
	if e != nil {
		t.Fatal(e)
	}
	doc.Models = append(doc.Models, credentials.RouterModel{ID: "imported", ContextLimit: 10000, OutputLimit: 1000})
	for i := range doc.Providers {
		if doc.Providers[i].ID == id {
			doc.Providers[i].Models = append(doc.Providers[i].Models, credentials.RouterProviderModel{Model: "imported", Upstream: "catalog-new"})
		}
		doc.Providers[i].Auth = credentials.RouterAuth{Type: "keep"}
	}
	body, _ := json.Marshal(control.ConfigUpdate{RouterVersion: doc.Version, BaseRevision: config.Revision, Models: doc.Models, Providers: doc.Providers, Links: doc.Links})
	code, raw, e = c2HTTP(f, "PUT", "/api/v3/config", body)
	if e != nil || code != 200 {
		t.Fatalf("import %d %v %s", code, e, raw)
	}
	after := configuredSnapshot(t, f)
	if !reflect.DeepEqual(before.Selections, after.Selections) || !reflect.DeepEqual(before.Endpoints, after.Endpoints) {
		t.Fatal("import changed current route or selection")
	}
	if spy.calls.Load() != 1 {
		t.Fatal("implicit provider network")
	}
	code, raw, e = c2HTTP(f, "GET", path+"catalog", nil)
	if e != nil || code != 200 || json.Unmarshal(raw, &page) != nil || page.Status != "not_loaded" {
		t.Fatal("configuration identity reused cache")
	}
}
