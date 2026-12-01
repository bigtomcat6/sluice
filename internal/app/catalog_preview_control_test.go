package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sluice/internal/catalog"
	"sluice/internal/control"
	"sluice/internal/credentials"
	"sluice/internal/modelcatalog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

type previewWire struct {
	Status    string                     `json:"status"`
	Items     []modelcatalog.CatalogItem `json:"items"`
	Total     int                        `json:"total"`
	Truncated bool                       `json:"truncated"`
}

func previewHandler(t *testing.T, f *task6ControlFixture, service *modelcatalog.Service, resolver func(context.Context, credentials.Ref) (string, error), templates []catalog.Template, authPath string) http.Handler {
	t.Helper()
	return control.WithModelCatalog(f.handler, catalogForControl(f.runtime, service, resolver, templates, authPath))
}

func previewModelList(t *testing.T, calls *atomic.Int32, expectedKeys ...string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/v1/models" {
			t.Errorf("unexpected preview path %s", r.URL.Path)
		}
		if len(expectedKeys) != 0 {
			got := r.Header.Get("Authorization")
			matched := false
			for _, key := range expectedKeys {
				if got == "Bearer "+key {
					matched = true
					break
				}
			}
			if !matched {
				t.Errorf("credential did not reach upstream: %q", got)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"m1","name":"Model One","context_window":8192,"max_output_tokens":1024,"tool_call":true}]}`))
	}))
}

func TestCatalogPreviewPresetAndCustomAddress(t *testing.T) {
	f := newTask6ControlFixture(t)
	var upstreamCalls atomic.Int32
	server := previewModelList(t, &upstreamCalls, "SENTINEL", "CUSTOM")
	defer server.Close()
	templates := catalog.Builtins()
	for i := range templates {
		if templates[i].ID == "opencode-go" {
			templates[i].BaseURL = server.URL + "/v1"
		}
	}
	var resolves atomic.Int32
	service := modelcatalog.NewService(modelcatalog.Dependencies{})
	defer service.Close()
	resolver := func(context.Context, credentials.Ref) (string, error) {
		resolves.Add(1)
		t.Fatal("inline api key resolved through saved-credential reader")
		return "", nil
	}
	h := previewHandler(t, f, service, resolver, templates, "")
	before, err := f.api.Get(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, body, key string
	}{
		{"preset", `{"protocol":"openai-chat","preset":"opencode-go","credential":{"type":"api","key":"SENTINEL"}}`, "SENTINEL"},
		{"custom", `{"protocol":"anthropic-messages","preset":null,"base_url":"` + server.URL + `/v1","credential":{"type":"api","key":"CUSTOM"}}`, "CUSTOM"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := task6ControlRequest(h, "POST", control.ModelPreviewPath, tc.body)
			if rec.Code != 200 {
				t.Fatalf("%d %s", rec.Code, rec.Body.String())
			}
			if strings.Contains(rec.Body.String(), tc.key) {
				t.Fatal("response leaked credential")
			}
			var got previewWire
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if got.Status != "loaded" || len(got.Items) != 1 || got.Total != 1 || got.Truncated {
				t.Fatalf("wire: %+v", got)
			}
			if got.Items[0].UpstreamID != "m1" || got.Items[0].Details == nil || got.Items[0].Details.ContextWindow == nil || *got.Items[0].Details.ContextWindow != 8192 {
				t.Fatalf("item: %+v", got.Items[0])
			}
		})
	}
	if upstreamCalls.Load() != 2 || resolves.Load() != 0 {
		t.Fatalf("upstream=%d resolves=%d", upstreamCalls.Load(), resolves.Load())
	}
	page, err := catalogForControl(f.runtime, service, resolver, templates, "").List(context.Background(), "p1", modelcatalog.PageQuery{})
	if err != nil || page.Status != "not_loaded" {
		t.Fatalf("preview wrote saved catalog cache: %+v %v", page, err)
	}
	after, err := f.api.Get(context.Background())
	if err != nil || before.Revision != after.Revision {
		t.Fatalf("configuration revision changed: %q %q %v", before.Revision, after.Revision, err)
	}
}

func TestCatalogPreviewRequestValidationBeforeCredentialOrNetwork(t *testing.T) {
	f := newTask6ControlFixture(t)
	var upstreamCalls, resolves atomic.Int32
	service := modelcatalog.NewService(modelcatalog.Dependencies{Transport: catalogRoundTrip(func(*http.Request) (*http.Response, error) {
		upstreamCalls.Add(1)
		return nil, nil
	})})
	defer service.Close()
	templates := catalog.Builtins()
	resolver := func(context.Context, credentials.Ref) (string, error) {
		resolves.Add(1)
		return "", nil
	}
	h := previewHandler(t, f, service, resolver, templates, "")
	base := `"base_url":"https://p.invalid/v1"`
	for _, tc := range []struct {
		name, body, code string
	}{
		{"preset and base_url", `{"protocol":"openai-chat","preset":"opencode-go",` + base + `,"credential":{"type":"api","key":"k"}}`, "invalid_request"},
		{"neither preset nor base_url", `{"protocol":"openai-chat","preset":null,"credential":{"type":"api","key":"k"}}`, "invalid_request"},
		{"system one", `{"protocol":"system-one","preset":null,` + base + `,"credential":{"type":"api","key":"k"}}`, "unsupported_protocol"},
		{"bad url", `{"protocol":"openai-chat","preset":null,"base_url":"ftp://p.invalid/v1","credential":{"type":"api","key":"k"}}`, "invalid_request"},
		{"unknown protocol", `{"protocol":"unknown","preset":null,` + base + `,"credential":{"type":"api","key":"k"}}`, "invalid_request"},
		{"preset not chat", `{"protocol":"anthropic-messages","preset":"opencode-go","credential":{"type":"api","key":"k"}}`, "invalid_request"},
		{"unknown preset", `{"protocol":"openai-chat","preset":"missing","credential":{"type":"api","key":"k"}}`, "invalid_request"},
		{"invalid env", `{"protocol":"openai-chat","preset":null,` + base + `,"credential":{"type":"env","env":"BAD-NAME"}}`, "invalid_request"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := task6ControlRequest(h, "POST", control.ModelPreviewPath, tc.body)
			if rec.Code != 400 || task6ErrorCode(t, rec.Body.Bytes()) != tc.code {
				t.Fatalf("%d %s", rec.Code, rec.Body.String())
			}
			if strings.Contains(rec.Body.String(), "\"key\"") || strings.Contains(rec.Body.String(), "p.invalid") {
				t.Fatalf("error echoed input: %s", rec.Body.String())
			}
		})
	}
	if upstreamCalls.Load() != 0 || resolves.Load() != 0 {
		t.Fatalf("invalid request reached upstream=%d resolver=%d", upstreamCalls.Load(), resolves.Load())
	}
}

func TestCatalogPreviewOpenCodeAndEnvironmentCredentials(t *testing.T) {
	f := newTask6ControlFixture(t)
	var upstreamCalls atomic.Int32
	var keys []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		keys = append(keys, r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"m1"}]}`))
	}))
	defer server.Close()
	service := modelcatalog.NewService(modelcatalog.Dependencies{})
	defer service.Close()
	authPath := t.TempDir() + "/auth.json"
	var refs []credentials.Ref
	resolver := func(_ context.Context, ref credentials.Ref) (string, error) {
		refs = append(refs, ref)
		if ref.Kind == credentials.KindOpenCode && ref.ProviderID == "missing" {
			return "", &credentials.Error{Code: credentials.CodeMissing}
		}
		return "RESOLVED-" + ref.Kind, nil
	}
	h := previewHandler(t, f, service, resolver, catalog.Builtins(), authPath)
	for _, tc := range []struct {
		name, credential string
	}{
		{"env", `{"type":"env","env":"PREVIEW_KEY"}`},
		{"opencode", `{"type":"opencode","ref":"selected"}`},
	} {
		body := `{"protocol":"openai-chat","preset":null,"base_url":"` + server.URL + `/v1","credential":` + tc.credential + `}`
		rec := task6ControlRequest(h, "POST", control.ModelPreviewPath, body)
		if rec.Code != 200 || strings.Contains(rec.Body.String(), "RESOLVED-") {
			t.Fatalf("%s: %d %s", tc.name, rec.Code, rec.Body.String())
		}
	}
	if len(refs) != 2 || refs[0].Kind != credentials.KindEnv || refs[0].Env != "PREVIEW_KEY" ||
		refs[1].Kind != credentials.KindOpenCode || refs[1].ProviderID != "selected" || refs[1].Path != authPath {
		t.Fatalf("resolver refs: %+v", refs)
	}
	if strings.Join(keys, ",") != "Bearer RESOLVED-env,Bearer RESOLVED-opencode" {
		t.Fatalf("upstream credentials: %v", keys)
	}
	if upstreamCalls.Load() != 2 {
		t.Fatalf("upstream calls=%d", upstreamCalls.Load())
	}
	failing := `{"protocol":"openai-chat","preset":null,"base_url":"` + server.URL + `/v1","credential":{"type":"opencode","ref":"missing"}}`
	rec := task6ControlRequest(h, "POST", control.ModelPreviewPath, failing)
	if rec.Code != 503 || task6ErrorCode(t, rec.Body.Bytes()) != "credential_unavailable" || strings.Contains(rec.Body.String(), "missing") {
		t.Fatalf("resolution failure: %d %s", rec.Code, rec.Body.String())
	}
}

func TestCatalogPreviewFailureDoesNotEchoCredentialOrUpstreamBody(t *testing.T) {
	f := newTask6ControlFixture(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":"SENTINEL upstream prose"}`))
	}))
	defer server.Close()
	service := modelcatalog.NewService(modelcatalog.Dependencies{})
	defer service.Close()
	resolver := func(context.Context, credentials.Ref) (string, error) {
		t.Fatal("api key unexpectedly resolved")
		return "", nil
	}
	api := catalogForControl(f.runtime, service, resolver, catalog.Builtins(), "")
	body := `{"protocol":"openai-chat","preset":null,"base_url":"` + server.URL + `/v1","credential":{"type":"api","key":"SENTINEL"}}`
	preview := control.ModelPreviewRequest{
		Protocol:   "openai-chat",
		BaseURL:    server.URL + "/v1",
		Credential: control.ModelPreviewCredential{Type: "api", Key: "DIRECT-SENTINEL"},
	}
	_, directErr := api.Preview(context.Background(), preview)
	if directErr == nil || strings.Contains(directErr.Error(), "SENTINEL") || strings.Contains(directErr.Error(), "upstream prose") {
		t.Fatalf("direct error: %v", directErr)
	}
	h := control.WithModelCatalog(f.handler, api)
	rec := task6ControlRequest(h, "POST", control.ModelPreviewPath, body)
	if rec.Code != 503 || task6ErrorCode(t, rec.Body.Bytes()) != "catalog_unavailable" ||
		strings.Contains(rec.Body.String(), "SENTINEL") || strings.Contains(rec.Body.String(), "upstream prose") {
		t.Fatalf("control error: %d %s", rec.Code, rec.Body.String())
	}
	var ce *control.ConfigError
	if !errors.As(directErr, &ce) || ce.Message != "HTTP 403" || strings.Contains(ce.Message, "SENTINEL") {
		t.Fatalf("safe detail: %#v", ce)
	}
	if !strings.Contains(rec.Body.String(), `"message":"HTTP 403"`) {
		t.Fatalf("control detail is not the fixed status: %s", rec.Body.String())
	}
}

func TestCatalogPreviewCLIAllowlist(t *testing.T) {
	body := []byte(`{"protocol":"openai-chat","preset":null,"credential":{"type":"api","key":"k"}}`)
	if !allowedControlRequest(controlRequest{Method: http.MethodPost, Path: control.ModelPreviewPath, Body: body, Limit: control.MaxModelPreviewBytes}) {
		t.Fatal("registered preview request rejected")
	}
	for _, in := range []controlRequest{
		{Method: http.MethodGet, Path: control.ModelPreviewPath, Body: body, Limit: control.MaxModelPreviewBytes},
		{Method: http.MethodPost, Path: control.ModelPreviewPath, Body: body, Limit: control.MaxModelPreviewBytes + 1},
		{Method: http.MethodPost, Path: control.ModelPreviewPath, Body: nil, Limit: control.MaxModelPreviewBytes},
		{Method: http.MethodPost, Path: control.ModelPreviewPath, Body: make([]byte, control.MaxModelPreviewBodyBytes+1), Limit: control.MaxModelPreviewBytes},
		{Method: http.MethodPost, Path: control.ModelPreviewPath + "?x=1", Body: body, Limit: control.MaxModelPreviewBytes},
	} {
		if allowedControlRequest(in) {
			t.Fatalf("unreviewed request accepted: %+v", in)
		}
	}
}

func TestCatalogPreviewTruncatesAboveOneThousand(t *testing.T) {
	f := newTask6ControlFixture(t)
	var body strings.Builder
	body.WriteString(`{"data":[`)
	for i := 0; i < 1001; i++ {
		if i > 0 {
			body.WriteByte(',')
		}
		fmt.Fprintf(&body, `{"id":"m-%d"}`, i)
	}
	body.WriteString(`]}`)
	raw := body.String()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(raw))
	}))
	defer server.Close()
	service := modelcatalog.NewService(modelcatalog.Dependencies{})
	defer service.Close()
	h := previewHandler(t, f, service, func(context.Context, credentials.Ref) (string, error) { return "", nil }, catalog.Builtins(), "")
	request := `{"protocol":"openai-chat","preset":null,"base_url":"` + server.URL + `/v1","credential":{"type":"api","key":"k"}}`
	rec := task6ControlRequest(h, "POST", control.ModelPreviewPath, request)
	if rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	var got previewWire
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Total != 1001 || len(got.Items) != 1000 || !got.Truncated {
		t.Fatalf("truncation: total=%d items=%d truncated=%v", got.Total, len(got.Items), got.Truncated)
	}
}
