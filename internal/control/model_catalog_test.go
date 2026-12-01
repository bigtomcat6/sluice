package control

import (
	"context"
	"encoding/json"
	"sluice/internal/modelcatalog"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCatalogControlAuthMethodPathAndBounds(t *testing.T) {
	calls := 0
	h := WithModelCatalog(NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost), ModelCatalogAPI{List: func(context.Context, string, modelcatalog.PageQuery) (ModelCatalogPage, error) {
		calls++
		return ModelCatalogPage{Items: []modelcatalog.CatalogItem{}}, nil
	}, RefreshProvider: func(context.Context, string) (ModelCatalogReceipt, error) { calls++; return ModelCatalogReceipt{}, nil }, RefreshMetadata: func(context.Context) (modelcatalog.MetadataReceipt, error) {
		calls++
		return modelcatalog.MetadataReceipt{}, nil
	}})
	for _, tc := range []struct {
		method, path, body, token string
		want                      int
	}{{"GET", "/api/v3/providers/p/models/catalog?limit=1", "", testToken, 200}, {"POST", "/api/v3/providers/p/models/refresh", "", testToken, 200}, {"POST", "/api/v3/catalog/refresh", "", testToken, 200}, {"GET", "/api/v3/providers/p/models/catalog?limit=0", "", testToken, 400}, {"GET", "/api/v3/providers/p/models/catalog?limit=1&limit=2", "", testToken, 400}, {"GET", "/api/v3/providers/p/models/catalog?secret=PRIVATE_SENTINEL", "", testToken, 400}, {"GET", "/api/v3/providers/p/models/catalog?cursor=" + strings.Repeat("x", 2049), "", testToken, 413}, {"GET", "/api/v3/providers/p/models/catalog", "", "bad", 401}, {"POST", "/api/v3/providers/p/models/catalog", "", testToken, 405}, {"POST", "/api/v3/catalog/refresh", "x", testToken, 400}, {"GET", "/api/v3/providers/%70/models/catalog", "", testToken, 404}, {"POST", "/api/v3/catalog/refresh?x=1", "", testToken, 404}} {
		req := httptest.NewRequest(tc.method, testBaseURL+tc.path, strings.NewReader(tc.body))
		req.RequestURI = req.URL.RequestURI()
		req.Header.Set("Authorization", "Bearer "+tc.token)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != tc.want || strings.Contains(rec.Body.String(), "PRIVATE_SENTINEL") {
			t.Fatalf("%s: %d want%d %s", tc.path, rec.Code, tc.want, rec.Body.String())
		}
	}
	if calls != 3 {
		t.Fatal(calls)
	}
}

func TestCatalogControlProviderSelectionQuery(t *testing.T) {
	var got []modelcatalog.PageQuery
	h := WithModelCatalog(NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost), ModelCatalogAPI{List: func(_ context.Context, _ string, q modelcatalog.PageQuery) (ModelCatalogPage, error) {
		got = append(got, q)
		return ModelCatalogPage{Items: []modelcatalog.CatalogItem{}}, nil
	}})
	request := func(method, path string) int {
		req := httptest.NewRequest(method, testBaseURL+path, nil)
		req.RequestURI = req.URL.RequestURI()
		req.Header.Set("Authorization", "Bearer "+testToken)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	for _, tc := range []struct {
		path string
		want int
	}{
		{"/api/v3/providers/p/models/catalog?limit=50&catalog_provider=openai", 200},
		{"/api/v3/providers/p/models/catalog?catalog_provider=openai&cursor=abc", 200},
		{"/api/v3/providers/p/models/catalog?catalog_provider=", 400},
		{"/api/v3/providers/p/models/catalog?catalog_provider=OpenAI", 400},
		{"/api/v3/providers/p/models/catalog?catalog_provider=open%3A%2F%2Fevil.invalid", 400},
		{"/api/v3/providers/p/models/catalog?catalog_provider=" + strings.Repeat("a", 65), 400},
		{"/api/v3/providers/p/models/catalog?catalog_provider=a&catalog_provider=b", 400},
		{"/api/v3/providers/p/models/refresh?catalog_provider=openai", 404},
	} {
		if code := request("GET", tc.path); code != tc.want {
			t.Fatalf("%s: %d want %d", tc.path, code, tc.want)
		}
	}
	if len(got) != 2 || got[0].CatalogProvider != "openai" || got[1].CatalogProvider != "openai" {
		t.Fatalf("parsed selection: %+v", got)
	}
}

func TestCatalogControlSelectionValidation(t *testing.T) {
	h := WithModelCatalog(NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost), ModelCatalogAPI{List: func(context.Context, string, modelcatalog.PageQuery) (ModelCatalogPage, error) {
		return ModelCatalogPage{}, modelcatalog.ErrSelection
	}})
	req := httptest.NewRequest("GET", testBaseURL+"/api/v3/providers/p/models/catalog?catalog_provider=unknown", nil)
	req.RequestURI = req.URL.RequestURI()
	req.Header.Set("Authorization", "Bearer "+testToken)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "invalid_request") {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
}

func TestCatalogControlReferenceProvidersNeverNull(t *testing.T) {
	h := WithModelCatalog(NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost), ModelCatalogAPI{List: func(context.Context, string, modelcatalog.PageQuery) (ModelCatalogPage, error) {
		return ModelCatalogPage{Items: []modelcatalog.CatalogItem{}}, nil
	}})
	req := httptest.NewRequest("GET", testBaseURL+"/api/v3/providers/p/models/catalog", nil)
	req.RequestURI = req.URL.RequestURI()
	req.Header.Set("Authorization", "Bearer "+testToken)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"reference_providers":[]`) {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
}

func TestCatalogControlEmitsReferencePageFields(t *testing.T) {
	source, provider, updated, version := "models.dev", "p", "2026-10-28T00:00:00Z", strings.Repeat("b", 64)
	h := WithModelCatalog(NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost), ModelCatalogAPI{List: func(context.Context, string, modelcatalog.PageQuery) (ModelCatalogPage, error) {
		return ModelCatalogPage{
			Provider: "p", ConfigRevision: strings.Repeat("a", 64), Status: "loaded",
			Items: []modelcatalog.CatalogItem{}, Total: 1,
			ListSource: &source, ReferenceProvider: &provider, ReferenceUpdatedAt: &updated,
			ReferenceVersion: &version, ReferenceProviders: []modelcatalog.ProviderChoice{{ID: "p", Name: "Provider P"}},
		}, nil
	}})
	req := httptest.NewRequest("GET", testBaseURL+"/api/v3/providers/p/models/catalog", nil)
	req.RequestURI = req.URL.RequestURI()
	req.Header.Set("Authorization", "Bearer "+testToken)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("status %d %s", rec.Code, rec.Body.String())
	}
	var page map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"list_source", "reference_provider", "reference_updated_at", "reference_version", "reference_providers"} {
		if _, ok := page[key]; !ok {
			t.Fatalf("missing %s: %s", key, rec.Body.String())
		}
	}
	if string(page["list_source"]) != `"models.dev"` || string(page["reference_provider"]) != `"p"` || string(page["reference_providers"]) != `[{"id":"p","name":"Provider P"}]` {
		t.Fatalf("wire: %s", rec.Body.String())
	}
}
