package app

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"sluice/internal/gateway"
)

type protocolEdgeBody struct {
	reader io.ReadCloser
	bytes  atomic.Int64
}

func (b *protocolEdgeBody) Read(p []byte) (int, error) {
	n, err := b.reader.Read(p)
	b.bytes.Add(int64(n))
	return n, err
}
func (b *protocolEdgeBody) Close() error { return b.reader.Close() }

type protocolEdgeRequest struct {
	request *http.Request
	body    *protocolEdgeBody
}

func newProtocolEdgeRequest(t *testing.T, method, raw string, headers map[string][]string, body string) *protocolEdgeRequest {
	t.Helper()
	req := httptest.NewRequest(method, "http://127.0.0.1:8787/", strings.NewReader(body))
	req.RequestURI = raw
	req.Header.Set("Content-Type", "application/json")
	for key, values := range headers {
		req.Header[key] = append([]string(nil), values...)
	}
	counted := &protocolEdgeBody{reader: req.Body}
	req.Body = counted
	return &protocolEdgeRequest{request: req, body: counted}
}

func (r *protocolEdgeRequest) serve(handler http.Handler) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r.request)
	return w
}

func bearerHeader(token string) map[string][]string {
	return map[string][]string{"Authorization": {"Bearer " + token}}
}

func TestProtocolHTTPAdmission(t *testing.T) {
	var upstream atomic.Int64
	dispatcher, _, _, _, runtime := hotHarnessRT(t, seams{roundTrip: hotRoundTripFunc(func(*http.Request) (*http.Response, error) {
		upstream.Add(1)
		return hotResponse(200, hotOK), nil
	})})
	handler := &dataHandler{runtime: runtime, hostPort: "127.0.0.1:8787", token: testDataTokenSentinel, dispatcher: dispatcher, limiter: gateway.NewLimiter(8)}
	messageBody := `{"model":"deepseek","max_tokens":1,"messages":[{"role":"user","content":"x"}]}`
	geminiBody := `{"contents":[{"role":"user","parts":[{"text":"x"}]}]}`

	t.Run("native auth failure reads no body", func(t *testing.T) {
		for _, tc := range []struct {
			name, path, marker string
			headers            map[string][]string
		}{
			{"responses missing", "/v1/responses", `"error":{`, nil},
			{"messages missing", "/v1/messages", `"type":"error"`, nil},
			{"gemini missing", "/v1beta/models/build:generateContent", `"status":"UNAUTHENTICATED"`, nil},
			{"ollama missing", "/api/chat", `"error":"`, nil},
			{"messages wrong native", "/v1/messages", `"type":"error"`, map[string][]string{"x-goog-api-key": {"wrong"}}},
			{"gemini wrong native", "/v1beta/models/build:generateContent", `"status":"UNAUTHENTICATED"`, map[string][]string{"X-Api-Key": {"wrong"}}},
			{"chat native", "/v1/chat/completions", `"error":{`, map[string][]string{"x-api-key": {"wrong"}}},
			{"models native", "/v1/models", `"error":{`, map[string][]string{"x-api-key": {"wrong"}}},
			{"wrong bearer", "/v1/responses", `"error":{`, bearerHeader("wrong")},
		} {
			t.Run(tc.name, func(t *testing.T) {
				call := newProtocolEdgeRequest(t, http.MethodPost, tc.path, tc.headers, `{"private":"synthetic-body"}`)
				w := call.serve(handler)
				if w.Code != http.StatusUnauthorized || call.body.bytes.Load() != 0 || !strings.Contains(w.Body.String(), tc.marker) || strings.Contains(w.Body.String(), "private") {
					t.Fatalf("status=%d reads=%d body=%s", w.Code, call.body.bytes.Load(), w.Body.String())
				}
			})
		}
	})

	t.Run("native carriers read after auth", func(t *testing.T) {
		for _, tc := range []struct {
			name, path string
			headers    map[string][]string
		}{
			{"messages native", "/v1/messages", map[string][]string{"x-api-key": {testDataTokenSentinel}}},
			{"gemini native", "/v1beta/models/build:generateContent", map[string][]string{"x-goog-api-key": {testDataTokenSentinel}}},
			{"responses bearer", "/v1/responses", bearerHeader(testDataTokenSentinel)},
			{"ollama bearer", "/api/chat", bearerHeader(testDataTokenSentinel)},
		} {
			t.Run(tc.name, func(t *testing.T) {
				call := newProtocolEdgeRequest(t, http.MethodPost, tc.path, tc.headers, `{}`)
				w := call.serve(handler)
				if w.Code != http.StatusBadRequest || call.body.bytes.Load() == 0 || w.Body.String() == "" || strings.Contains(w.Body.String(), testDataTokenSentinel) {
					t.Fatalf("status=%d reads=%d body=%s", w.Code, call.body.bytes.Load(), w.Body.String())
				}
			})
		}
	})

	t.Run("messages version and beta", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			headers map[string][]string
			read    bool
		}{
			{"other version", map[string][]string{"anthropic-version": {"2024-01-01"}}, false},
			{"duplicate version value", map[string][]string{"anthropic-version": {"2023-06-01", "2023-06-01"}}, false},
			{"case variant version", map[string][]string{"Anthropic-Version": {"2024-01-01"}}, false},
			{"beta", map[string][]string{"anthropic-beta": {"synthetic-beta"}}, false},
			{"empty beta", map[string][]string{"Anthropic-Beta": {""}}, false},
			{"fixed version", map[string][]string{"anthropic-version": {"2023-06-01"}}, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				headers := map[string][]string{"x-api-key": {testDataTokenSentinel}}
				for key, values := range tc.headers {
					headers[key] = values
				}
				body := messageBody
				if tc.read {
					body = `{}`
				}
				call := newProtocolEdgeRequest(t, http.MethodPost, "/v1/messages", headers, body)
				w := call.serve(handler)
				if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), `"type":"error"`) ||
					(tc.read && call.body.bytes.Load() == 0) || (!tc.read && call.body.bytes.Load() != 0) {
					t.Fatalf("status=%d reads=%d body=%s", w.Code, call.body.bytes.Load(), w.Body.String())
				}
			})
		}
	})

	t.Run("transport and route boundaries", func(t *testing.T) {
		for _, tc := range []struct {
			name, method, path, body, marker string
			status                           int
			allow                            string
			reads                            bool
		}{
			{"wrong method", http.MethodGet, "/v1/messages", "", `"type":"error"`, http.StatusMethodNotAllowed, http.MethodPost, false},
			{"models wrong method", http.MethodPost, "/v1/models", "", `"error":{`, http.StatusMethodNotAllowed, http.MethodGet, false},
			{"unknown route", http.MethodPost, "/v1/nope", `{}`, `"error":{`, http.StatusNotFound, "", false},
			{"unknown gemini route", http.MethodPost, "/v1beta/models/missing:generateContent", geminiBody, `"status":"NOT_FOUND"`, http.StatusNotFound, "", true},
			{"invalid path", http.MethodPost, "/v1/messages/", messageBody, `"error":{`, http.StatusBadRequest, "", false},
			{"bad content type", http.MethodPost, "/v1/messages", messageBody, `"type":"error"`, http.StatusUnsupportedMediaType, "", false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				headers := bearerHeader(testDataTokenSentinel)
				if tc.name == "bad content type" {
					headers["Content-Type"] = []string{"text/plain"}
				}
				call := newProtocolEdgeRequest(t, tc.method, tc.path, headers, tc.body)
				w := call.serve(handler)
				if w.Code != tc.status || !strings.Contains(w.Body.String(), tc.marker) || w.Header().Get("Allow") != tc.allow ||
					tc.reads && call.body.bytes.Load() == 0 || !tc.reads && call.body.bytes.Load() != 0 {
					t.Fatalf("status=%d allow=%q reads=%d body=%s", w.Code, w.Header().Get("Allow"), call.body.bytes.Load(), w.Body.String())
				}
			})
		}
	})

	t.Run("native error envelopes", func(t *testing.T) {
		for _, tc := range []struct {
			name, path, marker string
		}{
			{"responses", "/v1/responses", `"error":{`},
			{"messages", "/v1/messages", `"type":"error"`},
			{"gemini", "/v1beta/models/build:generateContent", `"status":"INVALID_ARGUMENT"`},
			{"ollama", "/api/chat", `"error":"`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				call := newProtocolEdgeRequest(t, http.MethodPost, tc.path, bearerHeader(testDataTokenSentinel), `{}`)
				w := call.serve(handler)
				if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), tc.marker) || strings.Contains(w.Body.String(), `"choices"`) {
					t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
				}
			})
		}
	})

	t.Run("models health and chat compatibility", func(t *testing.T) {
		w := newProtocolEdgeRequest(t, http.MethodGet, "/v1/models", bearerHeader(testDataTokenSentinel), "").serve(handler)
		var models struct {
			Object string `json:"object"`
			Data   []struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &models) != nil || models.Object != "list" || len(models.Data) != 1 || models.Data[0].ID != "deepseek" {
			t.Fatalf("models: status=%d body=%s", w.Code, w.Body.String())
		}
		both := bearerHeader(testDataTokenSentinel)
		both["x-api-key"] = []string{testDataTokenSentinel}
		if got := newProtocolEdgeRequest(t, http.MethodGet, "/v1/models", both, "").serve(handler); got.Code != http.StatusUnauthorized {
			t.Fatalf("models native fallback: %d", got.Code)
		}
		if got := newProtocolEdgeRequest(t, http.MethodGet, "/healthz", nil, "").serve(handler); got.Code != http.StatusOK || !strings.Contains(got.Body.String(), `"alive":true`) {
			t.Fatalf("health: %d %s", got.Code, got.Body.String())
		}
		chat := newProtocolEdgeRequest(t, http.MethodPost, "/v1/chat/completions", bearerHeader(testDataTokenSentinel), `{}`).serve(handler)
		if chat.Code != http.StatusBadRequest || !strings.Contains(chat.Body.String(), `"request_id"`) {
			t.Fatalf("chat compatibility: %d %s", chat.Code, chat.Body.String())
		}
	})

	t.Run("host origin strict", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			mutate func(*http.Request)
		}{
			{"host", func(r *http.Request) { r.Host = "evil.invalid" }},
			{"origin", func(r *http.Request) { r.Header.Set("Origin", "http://evil.invalid") }},
			{"duplicate origin", func(r *http.Request) {
				r.Header["Origin"] = []string{"http://127.0.0.1:8787", "http://127.0.0.1:8787"}
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				call := newProtocolEdgeRequest(t, http.MethodPost, "/v1/messages", nil, messageBody)
				tc.mutate(call.request)
				w := call.serve(handler)
				if w.Code != http.StatusForbidden || call.body.bytes.Load() != 0 {
					t.Fatalf("status=%d reads=%d", w.Code, call.body.bytes.Load())
				}
			})
		}
	})

	if upstream.Load() != 0 {
		t.Fatalf("rejected admissions reached an upstream %d times", upstream.Load())
	}
}
