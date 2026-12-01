package control

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestModelPreviewCredentialUnionIsSatisfiable(t *testing.T) {
	schemas, err := parseOpenAPISchemas(readOpenAPI(t))
	if err != nil {
		t.Fatal(err)
	}
	union := schemas["ModelPreviewCredential"]
	if union == nil {
		t.Fatal("missing ModelPreviewCredential")
	}
	if closed, ok := union["additionalProperties"]; ok && closed == false {
		t.Fatal("outer additionalProperties:false would forbid every branch property")
	}
	branches, ok := union["oneOf"].([]any)
	if !ok || len(branches) != 3 {
		t.Fatalf("credential branches: %#v", union["oneOf"])
	}
	for _, raw := range branches {
		branch := raw.(map[string]any)
		if branch["additionalProperties"] != false {
			t.Fatalf("credential branch is not closed: %#v", branch)
		}
	}
}

func TestDecodeModelPreviewStrictUnion(t *testing.T) {
	valid := []string{
		`{"protocol":"openai-chat","preset":null,"base_url":"https://p.invalid/v1","credential":{"type":"api","key":"SECRET"}}`,
		`{"protocol":"openai-chat","preset":"opencode-go","credential":{"type":"opencode","ref":"selected"}}`,
		`{"protocol":"anthropic-messages","preset":null,"base_url":"http://127.0.0.1:19001/v1","credential":{"type":"env","env":"PREVIEW_KEY"}}`,
	}
	for _, raw := range valid {
		if got, err := DecodeModelPreview([]byte(raw)); err != nil || got.Protocol == "" || got.Credential.Type == "" {
			t.Fatalf("valid request rejected: %s %v %+v", raw, err, got)
		}
	}
	for _, raw := range []string{
		``,
		`[]`,
		`{"protocol":"openai-chat","preset":null,"credential":{"type":"api","key":"SECRET"},"unknown":1}`,
		`{"protocol":"openai-chat","preset":null,"credential":{"type":"api","key":"SECRET","key":"OTHER"}}`,
		`{"protocol":"openai-chat","credential":{"type":"api","key":"SECRET"}}`,
		`{"preset":null,"credential":{"type":"api","key":"SECRET"}}`,
		`{"protocol":"openai-chat","preset":null,"base_url":null,"credential":{"type":"api","key":"SECRET"}}`,
		`{"protocol":"openai-chat","preset":null,"base_url":"https://p.invalid","credential":null}`,
		`{"protocol":"openai-chat","preset":null,"credential":{"type":"api"}}`,
		`{"protocol":"openai-chat","preset":null,"credential":{"type":"api","key":""}}`,
		`{"protocol":"openai-chat","preset":null,"credential":{"type":"api","key":"SECRET","env":"X"}}`,
		`{"protocol":"openai-chat","preset":null,"credential":{"type":"opencode","key":"SECRET"}}`,
		`{"protocol":"openai-chat","preset":null,"credential":{"type":"env","ref":"x"}}`,
		`{"protocol":"openai-chat","preset":"","credential":{"type":"api","key":"SECRET"}}`,
		`{"protocol":"openai-chat","preset":null,"credential":{"type":"managed_local","key":"SECRET"}}`,
		`{"protocol":"openai-chat","preset":null,"credential":{"type":"api","key":"SECRET"},"base_url":"a","base_url":"b"}`,
	} {
		if _, err := DecodeModelPreview([]byte(raw)); err == nil || err.Error() != "invalid model preview request" || strings.Contains(err.Error(), "SECRET") {
			t.Fatalf("invalid request accepted or unsafe error: %s %v", raw, err)
		}
	}
}

func TestModelPreviewRouteAuthMethodsAndBodyBounds(t *testing.T) {
	calls := 0
	var got ModelPreviewRequest
	const encoded = `{ "status":"loaded", "items":[], "total":0, "truncated":false }`
	h := WithModelCatalog(NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost), ModelCatalogAPI{Preview: func(_ context.Context, in ModelPreviewRequest) (ModelPreviewReceipt, error) {
		calls++
		got = in
		return ModelPreviewReceipt{Encoded: []byte(encoded), Deadline: time.Now().Add(time.Minute)}, nil
	}})
	body := `{"protocol":"openai-chat","preset":null,"base_url":"https://p.invalid/v1","credential":{"type":"api","key":"SECRET"}}`
	do := func(method, path, token, raw string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, testBaseURL+path, strings.NewReader(raw))
		req.RequestURI = req.URL.RequestURI()
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	if rec := do("POST", ModelPreviewPath, testToken, body); rec.Code != 200 || rec.Body.String() != encoded {
		t.Fatalf("preview: %d %s", rec.Code, rec.Body.String())
	}
	if calls != 1 || got.Credential.Key != "SECRET" || got.Preset != nil {
		t.Fatalf("typed callback: calls=%d %+v", calls, got)
	}
	padded := body + strings.Repeat(" ", MaxModelPreviewBodyBytes-len(body))
	if len(padded) != MaxModelPreviewBodyBytes {
		t.Fatal("bad fixture")
	}
	if rec := do("POST", ModelPreviewPath, testToken, padded); rec.Code != 200 || calls != 2 {
		t.Fatalf("exact body bound: %d %s", rec.Code, rec.Body.String())
	}
	for _, tc := range []struct {
		method, path, token, body string
		want                      int
		code                      string
	}{
		{"POST", ModelPreviewPath, testToken, padded + " ", 413, "request_too_large"},
		{"POST", ModelPreviewPath, testToken, `{`, 400, "invalid_request"},
		{"POST", ModelPreviewPath, testToken, `{"protocol":"openai-chat","unknown":1}`, 400, "invalid_request"},
		{"GET", ModelPreviewPath, testToken, "", 405, "method_not_allowed"},
		{"POST", ModelPreviewPath + "?x=1", testToken, body, 404, "not_found"},
		{"POST", ModelPreviewPath, "", body, 401, "unauthorized"},
	} {
		rec := do(tc.method, tc.path, tc.token, tc.body)
		if rec.Code != tc.want || !strings.Contains(rec.Body.String(), tc.code) || strings.Contains(rec.Body.String(), "SECRET") {
			t.Fatalf("%s %s: %d %s", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}
	if calls != 2 {
		t.Fatalf("rejected requests reached callback: %d", calls)
	}
}

func TestModelPreviewErrorAndResponseBoundsAreSafe(t *testing.T) {
	cases := []struct {
		name string
		err  error
		body []byte
		want int
		code string
	}{{
		name: "credential unavailable",
		err:  &ConfigError{Status: 503, Code: "credential_unavailable"},
		want: 503,
		code: "credential_unavailable",
	}, {
		name: "oversized success",
		body: []byte(strings.Repeat("x", MaxModelPreviewBytes+1)),
		want: 503,
		code: "catalog_unavailable",
	}}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := WithModelCatalog(NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost), ModelCatalogAPI{Preview: func(context.Context, ModelPreviewRequest) (ModelPreviewReceipt, error) {
				if tc.err != nil {
					return ModelPreviewReceipt{}, tc.err
				}
				return ModelPreviewReceipt{Encoded: tc.body, Deadline: time.Now().Add(time.Minute)}, nil
			}})
			body := `{"protocol":"openai-chat","preset":null,"base_url":"https://p.invalid/v1","credential":{"type":"api","key":"SECRET"}}`
			req := httptest.NewRequest("POST", testBaseURL+ModelPreviewPath, strings.NewReader(body))
			req.RequestURI = req.URL.RequestURI()
			req.Header.Set("Authorization", "Bearer "+testToken)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.want || !strings.Contains(rec.Body.String(), tc.code) || strings.Contains(rec.Body.String(), "SECRET") {
				t.Fatalf("%d %s", rec.Code, rec.Body.String())
			}
			var wire map[string]json.RawMessage
			if err := json.Unmarshal(rec.Body.Bytes(), &wire); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestModelPreviewDoesNotCommitAfterDeadline(t *testing.T) {
	for _, message := range []string{"timed out", "canceled"} {
		t.Run(message, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			h := WithModelCatalog(NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost), ModelCatalogAPI{Preview: func(context.Context, ModelPreviewRequest) (ModelPreviewReceipt, error) {
				deadline := time.Now().Add(-time.Second)
				if message == "canceled" {
					deadline = time.Now().Add(time.Minute)
					cancel()
				}
				return ModelPreviewReceipt{Encoded: []byte(`{"status":"loaded","items":[],"total":0,"truncated":false}`), Deadline: deadline}, nil
			}})
			body := `{"protocol":"openai-chat","preset":null,"base_url":"https://p.invalid/v1","credential":{"type":"api","key":"SECRET"}}`
			req := httptest.NewRequestWithContext(ctx, "POST", testBaseURL+ModelPreviewPath, strings.NewReader(body))
			req.RequestURI = req.URL.RequestURI()
			req.Header.Set("Authorization", "Bearer "+testToken)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != 503 || !strings.Contains(rec.Body.String(), "catalog_unavailable") || !strings.Contains(rec.Body.String(), message) {
				t.Fatalf("late success: %d %s", rec.Code, rec.Body.String())
			}
		})
	}
}
