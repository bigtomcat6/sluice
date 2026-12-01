package control

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"sluice/internal/quotavalue"
)

func quotaValueTestHandler(now time.Time, api QuotaValueAPI) http.Handler {
	handler := NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost).(*Handler)
	handler.now = func() time.Time { return now }
	return WithQuotaValue(handler, api)
}

func quotaValueRequest(t *testing.T, handler http.Handler, method, target, token, origin, body string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(method, target, strings.NewReader(body))
	request.Host = testHost
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	if origin != "" {
		request.Header.Set("Origin", origin)
	}
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder
}

func TestQuotaValueChoicesAndDetailEnvelope(t *testing.T) {
	now := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	var choicesCalls, detailCalls int
	var gotQuery QuotaValueQuery
	api := QuotaValueAPI{
		Choices: func(context.Context) ([]quotavalue.Choice, error) {
			choicesCalls++
			return []quotavalue.Choice{{Provider: "acme", Vendor: "opencode-go", Window: "rolling"}}, nil
		},
		Detail: func(_ context.Context, query QuotaValueQuery) (quotavalue.Result, error) {
			detailCalls++
			gotQuery = query
			return quotavalue.Result{Provider: query.Provider, Window: query.Window, FromMS: query.FromMS, ToMS: query.ToMS}, nil
		},
	}
	handler := quotaValueTestHandler(now, api)

	response := quotaValueRequest(t, handler, http.MethodGet, QuotaValuePath, testToken, "", "")
	if response.Code != http.StatusOK {
		t.Fatalf("choices status=%d body=%s", response.Code, response.Body.String())
	}
	var choices QuotaValueResponse
	if err := json.Unmarshal(response.Body.Bytes(), &choices); err != nil {
		t.Fatal(err)
	}
	if !choices.Trial || len(choices.Choices) != 1 || choices.Choices[0].Provider != "acme" || choices.Detail != nil {
		t.Fatalf("choices envelope=%+v", choices)
	}
	if !strings.Contains(response.Body.String(), `"detail":null`) || !strings.Contains(response.Body.String(), `"choices":[`) {
		t.Fatalf("choices shape=%s", response.Body.String())
	}
	if choicesCalls != 1 || detailCalls != 0 {
		t.Fatalf("choices calls=%d detail calls=%d", choicesCalls, detailCalls)
	}

	response = quotaValueRequest(t, handler, http.MethodGet, QuotaValuePath+"?provider=acme&window=rolling", testToken, "", "")
	if response.Code != http.StatusOK {
		t.Fatalf("detail status=%d body=%s", response.Code, response.Body.String())
	}
	var detail QuotaValueResponse
	if err := json.Unmarshal(response.Body.Bytes(), &detail); err != nil {
		t.Fatal(err)
	}
	if !detail.Trial || detail.Detail == nil || detail.Detail.Provider != "acme" || detail.Detail.Window != "rolling" {
		t.Fatalf("detail envelope=%+v", detail)
	}
	if len(detail.Choices) != 0 || !strings.Contains(response.Body.String(), `"choices":[]`) {
		t.Fatalf("detail choices=%v body=%s", detail.Choices, response.Body.String())
	}
	wantFrom := now.Add(-93*24*time.Hour).UnixMilli() + 1
	if gotQuery.FromMS != wantFrom || gotQuery.ToMS != now.UnixMilli() {
		t.Fatalf("default query=%+v want from=%d to=%d", gotQuery, wantFrom, now.UnixMilli())
	}

	response = quotaValueRequest(t, handler, http.MethodGet,
		QuotaValuePath+"?provider=acme&window=weekly&from=2026-11-20T00:00:00.000Z&to=2026-11-22T00:00:00.000Z", testToken, "", "")
	if response.Code != http.StatusOK {
		t.Fatalf("custom status=%d body=%s", response.Code, response.Body.String())
	}
	wantFrom = time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC).UnixMilli() + 1
	wantTo := time.Date(2026, 11, 22, 0, 0, 0, 0, time.UTC).UnixMilli()
	if gotQuery.FromMS != wantFrom || gotQuery.ToMS != wantTo {
		t.Fatalf("custom query=%+v want from=%d to=%d", gotQuery, wantFrom, wantTo)
	}

	response = quotaValueRequest(t, handler, http.MethodGet,
		QuotaValuePath+"?provider=acme&window=weekly&to=2026-11-22T00:00:00.000Z", testToken, "", "")
	if response.Code != http.StatusOK {
		t.Fatalf("to-only status=%d body=%s", response.Code, response.Body.String())
	}
	wantTo = time.Date(2026, 11, 22, 0, 0, 0, 0, time.UTC).UnixMilli()
	wantFrom = wantTo - 93*24*time.Hour.Milliseconds() + 1
	if gotQuery.FromMS != wantFrom || gotQuery.ToMS != wantTo {
		t.Fatalf("to-only query=%+v want from=%d to=%d", gotQuery, wantFrom, wantTo)
	}
	if choicesCalls != 1 || detailCalls != 3 {
		t.Fatalf("final calls choices=%d detail=%d", choicesCalls, detailCalls)
	}
}

func TestQuotaValueRejectsInvalidQueriesBeforeRead(t *testing.T) {
	now := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	calls := 0
	api := QuotaValueAPI{
		Choices: func(context.Context) ([]quotavalue.Choice, error) {
			calls++
			return []quotavalue.Choice{}, nil
		},
		Detail: func(context.Context, QuotaValueQuery) (quotavalue.Result, error) {
			calls++
			return quotavalue.Result{}, nil
		},
	}
	handler := quotaValueTestHandler(now, api)
	for _, tc := range []struct {
		name, method, target, token, origin, body string
		want                                      int
	}{
		{"unauthenticated", http.MethodGet, QuotaValuePath, "", "", "", 401},
		{"forbidden origin", http.MethodGet, QuotaValuePath, testToken, "https://evil.example", "", 403},
		{"method", http.MethodPost, QuotaValuePath, testToken, "", "", 405},
		{"unknown", http.MethodGet, QuotaValuePath + "?provider=acme&window=rolling&extra=1", testToken, "", "", 400},
		{"duplicate", http.MethodGet, QuotaValuePath + "?provider=acme&provider=other&window=rolling", testToken, "", "", 400},
		{"provider only", http.MethodGet, QuotaValuePath + "?provider=acme", testToken, "", "", 400},
		{"from only", http.MethodGet, QuotaValuePath + "?from=2026-11-20T00:00:00.000Z", testToken, "", "", 400},
		{"empty provider", http.MethodGet, QuotaValuePath + "?provider=&window=rolling", testToken, "", "", 400},
		{"provider slug", http.MethodGet, QuotaValuePath + "?provider=Acme&window=rolling", testToken, "", "", 400},
		{"window slug", http.MethodGet, QuotaValuePath + "?provider=acme&window=..%2Frolling", testToken, "", "", 400},
		{"timestamp precision", http.MethodGet, QuotaValuePath + "?provider=acme&window=rolling&from=2026-11-20T00:00:00Z", testToken, "", "", 400},
		{"timestamp offset", http.MethodGet, QuotaValuePath + "?provider=acme&window=rolling&from=2026-11-20T00:00:00.000%2B08:00", testToken, "", "", 400},
		{"lowercase z", http.MethodGet, QuotaValuePath + "?provider=acme&window=rolling&to=2026-11-20T00:00:00.000z", testToken, "", "", 400},
		{"reversed", http.MethodGet, QuotaValuePath + "?provider=acme&window=rolling&from=2026-11-22T00:00:00.000Z&to=2026-11-20T00:00:00.000Z", testToken, "", "", 400},
		{"equal", http.MethodGet, QuotaValuePath + "?provider=acme&window=rolling&from=2026-11-20T00:00:00.000Z&to=2026-11-20T00:00:00.000Z", testToken, "", "", 400},
		{"future", http.MethodGet, QuotaValuePath + "?provider=acme&window=rolling&to=2026-11-26T00:00:00.000Z", testToken, "", "", 400},
		{"over span", http.MethodGet, QuotaValuePath + "?provider=acme&window=rolling&from=2025-11-01T00:00:00.000Z&to=2026-11-25T00:00:00.000Z", testToken, "", "", 400},
		{"body", http.MethodGet, QuotaValuePath, testToken, "", "x", 400},
		{"encoded path", http.MethodGet, "/api/v3/quota/%76alue", testToken, "", "", 404},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := calls
			response := quotaValueRequest(t, handler, tc.method, tc.target, tc.token, tc.origin, tc.body)
			if response.Code != tc.want {
				t.Fatalf("status=%d want=%d body=%s", response.Code, tc.want, response.Body.String())
			}
			if tc.want != http.StatusOK && calls != before {
				t.Fatal("invalid request reached the API")
			}
		})
	}
}

func TestQuotaValueExplicitOversizeAndErrorMapping(t *testing.T) {
	now := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	handler := quotaValueTestHandler(now, QuotaValueAPI{Detail: func(context.Context, QuotaValueQuery) (quotavalue.Result, error) {
		return quotavalue.Result{Limitations: []string{strings.Repeat("x", MaxQuotaValueResponseBytes)}}, nil
	}})
	response := quotaValueRequest(t, handler, http.MethodGet, QuotaValuePath+"?provider=acme&window=rolling", testToken, "", "")
	if response.Code != http.StatusServiceUnavailable || !strings.Contains(response.Body.String(), "quota_value_too_large") {
		t.Fatalf("oversize status=%d body=%s", response.Code, response.Body.String())
	}

	handler = quotaValueTestHandler(now, QuotaValueAPI{Detail: func(context.Context, QuotaValueQuery) (quotavalue.Result, error) {
		return quotavalue.Result{}, &ConfigError{Status: http.StatusNotFound, Code: "quota_value_not_found"}
	}})
	response = quotaValueRequest(t, handler, http.MethodGet, QuotaValuePath+"?provider=acme&window=rolling", testToken, "", "")
	if response.Code != http.StatusNotFound || !strings.Contains(response.Body.String(), "quota_value_not_found") {
		t.Fatalf("not found status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestQuotaValueOpenAPIPath(t *testing.T) {
	var document struct {
		Paths map[string]map[string]any `json:"paths"`
	}
	if err := json.Unmarshal(readOpenAPI(t), &document); err != nil {
		t.Fatal(err)
	}
	path := document.Paths[QuotaValuePath]
	get, ok := path["get"].(map[string]any)
	if !ok || get["operationId"] != "getQuotaValue" {
		t.Fatalf("quota value path=%+v", path)
	}
	parameters, _ := get["parameters"].([]any)
	names := map[string]bool{}
	for _, raw := range parameters {
		parameter, _ := raw.(map[string]any)
		name, _ := parameter["name"].(string)
		names[name] = true
		if name == "provider" || name == "window" || name == "from" || name == "to" {
			if _, ok := parameter["schema"].(map[string]any)["pattern"].(string); !ok {
				t.Fatalf("%s has no pattern", name)
			}
		}
	}
	for _, name := range []string{"provider", "window", "from", "to"} {
		if !names[name] {
			t.Fatalf("quota value OpenAPI is missing %s", name)
		}
	}
	responses, _ := get["responses"].(map[string]any)
	okResponse, _ := responses["200"].(map[string]any)
	content, _ := okResponse["content"].(map[string]any)
	media, _ := content["application/json"].(map[string]any)
	schema, _ := media["schema"].(map[string]any)
	if schema["$ref"] != "#/components/schemas/QuotaValueResponse" {
		t.Fatalf("quota value 200 schema=%+v", schema)
	}
}
