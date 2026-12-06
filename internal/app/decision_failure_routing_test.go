package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
)

const (
	decisionSafetyVendorSecret = "SAFETY_VENDOR_DETAIL_SENTINEL"
	decisionOverlaySecret      = "DECISION_OVERLAY_SECRET_SENTINEL"

	geminiSafetyCode = `{"error":{"code":"safety","message":"`
	geminiClose      = `"}}`
)

// decisionClientDispatch sends one decision request through the real Core
// dispatcher without any session header (headerless identity).
func decisionClientDispatch(d *Dispatcher, client protocol.ID, body json.RawMessage) (*httptest.ResponseRecorder, error) {
	t := httptest.NewRecorder()
	err := d.DispatchRequest(context.Background(), t, configured.RequestContext{Resource: string(client), Protocol: client}, nil, body)
	return t, err
}

func decisionClientErrorCode(raw []byte) string {
	var envelope struct {
		Error struct {
			Code json.RawMessage `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return ""
	}
	var code string
	if json.Unmarshal(envelope.Error.Code, &code) != nil {
		return ""
	}
	return code
}

func decisionGeminiBody() json.RawMessage {
	return json.RawMessage(`{"model":"build","input":"decide","questions":{"q":{"type":"noul","instructions":"?"}}}`)
}

func decisionOpenRouterBody() json.RawMessage {
	return json.RawMessage(`{"model":"build","state":"task","questions":{"q":{"type":"noul","instructions":"?"}}}`)
}

func TestDecisionPreflightDiagnosticOmitsConfiguredQuestionName(t *testing.T) {
	var sends atomic.Int64
	rt := roundTripFunc(func(*http.Request) (*http.Response, error) {
		sends.Add(1)
		return hotResponse(200, `{}`), nil
	})
	provider := systemOneDispatchProvider("a", "gemini-decisions", "m1")
	provider.Body = map[string]json.RawMessage{"questions": json.RawMessage(`{
		"q":{"type":"noul","instructions":"?"},
		"` + decisionOverlaySecret + `":{"type":"noul","instructions":"?","criteria":{"true":{"description":"synthetic"}}}
	}`)}
	d, _, _ := newSystemOneDispatchHarness(t, rt, []configured.ProviderSpec{provider},
		[]configured.EndpointSpec{systemOneDispatchEndpoint("build", []string{"a"}, []routepolicy.Card{{Provider: "a"}}, 1)}, routepolicy.Policy{})
	w, err := decisionClientDispatch(d, protocol.OpenRouterDecisions, decisionOpenRouterBody())
	var envelope struct {
		Error struct{ Code, Message string }
	}
	const want = `question 2 field "criteria.true" must be a string on gemini-decisions`
	if decodeErr := json.Unmarshal(w.Body.Bytes(), &envelope); decodeErr != nil || err == nil ||
		w.Code != http.StatusBadRequest || envelope.Error.Code != "unsupported_feature" || envelope.Error.Message != want {
		t.Fatalf("status=%d body=%s err=%v decode=%v", w.Code, w.Body.String(), err, decodeErr)
	}
	if strings.Contains(w.Body.String(), decisionOverlaySecret) || sends.Load() != 0 {
		t.Fatalf("preflight sent %d requests or exposed overlay text: %s", sends.Load(), w.Body.String())
	}
}

// decisionRequestID reads the one request row recorded by the harness.
func decisionRequestID(t *testing.T, db *sql.DB) string {
	t.Helper()
	var id string
	if err := db.QueryRow(`SELECT request_id FROM request_records`).Scan(&id); err != nil {
		t.Fatalf("no request record: %v", err)
	}
	return id
}

// TestDecisionSafetyRejectionIsTerminal proves a documented Gemini safety
// block is terminal: one send only, no second provider, and no health
// penalty even across three distinct headerless decision sessions.
func TestDecisionSafetyRejectionIsTerminal(t *testing.T) {
	var calls atomic.Int64
	var mu sync.Mutex
	var hosts []string
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls.Add(1)
		mu.Lock()
		hosts = append(hosts, req.URL.Host)
		mu.Unlock()
		body := geminiSafetyCode + decisionSafetyVendorSecret + geminiClose
		return &http.Response{StatusCode: http.StatusBadRequest, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	})
	providers := []configured.ProviderSpec{
		systemOneDispatchProvider("a", "gemini-decisions", "m1"),
		systemOneDispatchProvider("b", "gemini-decisions", "m1"),
	}
	route := []routepolicy.Card{{Provider: "a"}, {Provider: "b"}}
	d, _, db := newSystemOneDispatchHarness(t, rt, providers,
		[]configured.EndpointSpec{systemOneDispatchEndpoint("build", []string{"a", "b"}, route, 2)}, routepolicy.Policy{})
	body := decisionGeminiBody()
	for i := 0; i < 3; i++ {
		w, err := decisionClientDispatch(d, protocol.GeminiDecisions, body)
		if err == nil {
			t.Fatalf("request %d succeeded unexpectedly: %s", i+1, w.Body.String())
		}
		if w.Code != http.StatusBadRequest {
			t.Fatalf("request %d status=%d body=%s", i+1, w.Code, w.Body.String())
		}
		if code := decisionClientErrorCode(w.Body.Bytes()); code != "content_blocked" {
			t.Fatalf("request %d code=%q body=%s", i+1, code, w.Body.String())
		}
		if strings.Contains(w.Body.String(), decisionSafetyVendorSecret) {
			t.Fatalf("request %d echoed vendor text: %s", i+1, w.Body.String())
		}
	}
	if got := calls.Load(); got != 3 {
		t.Fatalf("safety rejection used %d sends, want 3 (one per request): %v", got, hosts)
	}
	for _, host := range hosts {
		if host != "a.example.invalid" {
			t.Fatalf("safety block reached an alternate provider: %s", host)
		}
	}
	// Three headerless decision requests are distinct sessions; under the old
	// code the third one cooled provider a as an ordinary 400. A safety block
	// never enters health evidence, so nothing cools.
	state := d.health.State(fakeHealthIdentity(t, d, "a", "m1", "key-SYS_A"))
	if state.State == "cooling" || state.RetryAt != nil {
		t.Fatalf("safety block penalized health: %+v", state)
	}
	_ = db
}

// TestDecisionOversizedBodyIsIncomplete proves a >64KiB decision rejection
// body is never classified: it is treated as an incomplete read, not trusted
// as a complete response, so it does not move candidates or carry health
// evidence. The oversized body below is a valid Gemini safety object of
// exactly maxDecisionFailureBytes+1 bytes, so under the old code it was
// classified as content_blocked and fell through to a second send.
func TestDecisionOversizedBodyIsIncomplete(t *testing.T) {
	var calls atomic.Int64
	var mu sync.Mutex
	var hosts []string
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls.Add(1)
		mu.Lock()
		hosts = append(hosts, req.URL.Host)
		mu.Unlock()
		body := geminiSafetyCode + strings.Repeat("a", maxDecisionFailureBytes+1-len(geminiSafetyCode)-len(geminiClose)) + geminiClose
		if len(body) != maxDecisionFailureBytes+1 {
			body = strings.Repeat("z", maxDecisionFailureBytes+1)
		}
		return &http.Response{StatusCode: http.StatusBadRequest, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	})
	providers := []configured.ProviderSpec{
		systemOneDispatchProvider("a", "gemini-decisions", "m1"),
		systemOneDispatchProvider("b", "gemini-decisions", "m1"),
	}
	route := []routepolicy.Card{{Provider: "a"}, {Provider: "b"}}
	d, _, _ := newSystemOneDispatchHarness(t, rt, providers,
		[]configured.EndpointSpec{systemOneDispatchEndpoint("build", []string{"a", "b"}, route, 2)}, routepolicy.Policy{})
	w, err := decisionClientDispatch(d, protocol.GeminiDecisions, decisionGeminiBody())
	if err == nil {
		t.Fatal("oversized decision rejection succeeded unexpectedly: " + w.Body.String())
	}
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	// An oversized body is unclassified: it must not be attributed to safety.
	if code := decisionClientErrorCode(w.Body.Bytes()); code == "content_blocked" {
		t.Fatalf("oversized body was classified as content_blocked: %s", w.Body.String())
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("oversized body used %d sends, want 1: %v", got, hosts)
	}
	state := d.health.State(fakeHealthIdentity(t, d, "a", "m1", "key-SYS_A"))
	if state.State == "cooling" || state.RetryAt != nil {
		t.Fatalf("oversized body penalized health: %+v", state)
	}
}

// TestDecisionFailureHistoryKeepsTypedMetadataOnly proves a decision failure
// persists only typed metadata in the server-side history cache: no vendor
// body and no provider overlay value echoed by the vendor.
func TestDecisionFailureHistoryKeepsTypedMetadataOnly(t *testing.T) {
	var calls atomic.Int64
	rt := roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		msg := `{"error":{"code":"quota","message":"rejected by ` + decisionOverlaySecret + `"}}`
		return &http.Response{StatusCode: http.StatusBadRequest, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(msg)), Request: nil}, nil
	})
	provider := systemOneDispatchProvider("a", "gemini-decisions", "m1")
	provider.Body = map[string]json.RawMessage{"input": json.RawMessage(strconv.Quote(decisionOverlaySecret))}
	d, st, db := newSystemOneDispatchHarness(t, rt, []configured.ProviderSpec{provider},
		[]configured.EndpointSpec{systemOneDispatchEndpoint("build", []string{"a"}, []routepolicy.Card{{Provider: "a"}}, 1)}, routepolicy.Policy{})
	w, err := decisionClientDispatch(d, protocol.GeminiDecisions, decisionGeminiBody())
	if err == nil {
		t.Fatal("decision failure succeeded unexpectedly: " + w.Body.String())
	}
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if calls.Load() != 1 {
		t.Fatalf("decision failure used %d sends, want 1", calls.Load())
	}
	id := decisionRequestID(t, db)
	failure, ok := st.UpstreamFailure(id, 1)
	if !ok {
		t.Fatal("decision failure was not recorded in history")
	}
	want := decisionFailureDetail(http.StatusBadRequest, "upstream_failed")
	if failure.Message != want {
		t.Fatalf("history detail = %q, want %q", failure.Message, want)
	}
	if strings.Contains(failure.Message, decisionOverlaySecret) {
		t.Fatalf("provider overlay value leaked into history: %s", failure.Message)
	}
	if strings.Contains(w.Body.String(), decisionOverlaySecret) {
		t.Fatalf("vendor overlay echo reached the client: %s", w.Body.String())
	}
}

// TestTranslatedDecisionRefusesCloudflareWrappedTarget proves a decision
// request translated from another wire never touches the Cloudflare /ai/run
// target: typed zero-send refusal.
func TestTranslatedDecisionRefusesCloudflareWrappedTarget(t *testing.T) {
	var calls atomic.Int64
	rt := roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"answers":{"q":{"type":"noul","noul":1}}}`)), Request: nil}, nil
	})
	provider := systemOneDispatchProvider("a", "system-one", "m1")
	provider.SystemOneUpstreamFormat = protocol.SystemOneUpstreamCloudflare
	d, _, db := newSystemOneDispatchHarness(t, rt, []configured.ProviderSpec{provider},
		[]configured.EndpointSpec{systemOneDispatchEndpoint("build", []string{"a"}, []routepolicy.Card{{Provider: "a"}}, 1)}, routepolicy.Policy{})
	w, err := decisionClientDispatch(d, protocol.OpenRouterDecisions, decisionOpenRouterBody())
	if err == nil {
		t.Fatal("translated decision to Cloudflare target succeeded unexpectedly: " + w.Body.String())
	}
	if calls.Load() != 0 {
		t.Fatalf("translated decision sent to Cloudflare target %d times, want 0", calls.Load())
	}
	if w.Code != http.StatusBadRequest || decisionClientErrorCode(w.Body.Bytes()) != "unsupported_feature" {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if got := countDispatchRows(t, db, `SELECT COUNT(*) FROM request_attempts`); got != 0 {
		t.Fatalf("opened %d attempts, want 0", got)
	}
}

func TestTranslatedDecisionCloudflareRefusalPrecedesCredentials(t *testing.T) {
	for _, switching := range []bool{false, true} {
		name := "initial_target"
		if switching {
			name = "failover_target"
		}
		t.Run(name, func(t *testing.T) {
			var sends, cloudflareReads atomic.Int64
			var unavailable atomic.Bool
			rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.Host == "a.example.invalid" {
					t.Error("translated request reached the Cloudflare target")
				}
				sends.Add(1)
				return &http.Response{StatusCode: http.StatusServiceUnavailable, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{}`)), Request: req}, nil
			})
			provider := systemOneDispatchProvider("a", "system-one", "m1")
			provider.SystemOneUpstreamFormat = protocol.SystemOneUpstreamCloudflare
			providers, ids, plan := []configured.ProviderSpec{provider}, []string{"a"}, []routepolicy.Card{{Provider: "a"}}
			wantSends := 0
			if switching {
				providers = append(providers, systemOneDispatchProvider("b", "openrouter-decisions", "m1"))
				ids, plan = []string{"b", "a"}, []routepolicy.Card{{Provider: "b"}, {Provider: "a"}}
				wantSends = 1
			}
			d, _, db := newSystemOneDispatchHarness(t, rt, providers,
				[]configured.EndpointSpec{systemOneDispatchEndpoint("build", ids, plan, len(plan))}, routepolicy.Policy{},
				func(hooks *seams) {
					hooks.resolveCredential = func(_ context.Context, ref credentials.Ref) (string, error) {
						if ref == provider.Credential && unavailable.Load() {
							cloudflareReads.Add(1)
							return "", errors.New("missing synthetic credential")
						}
						return "synthetic-key", nil
					}
				})
			// Establish the administrative primary before making the target
			// credential unavailable. This isolates the selected request's
			// credential lookup from the independent primary reconciliation.
			if err := d.router.EnsurePrimary(context.Background(), "build"); err != nil {
				t.Fatal(err)
			}
			unavailable.Store(true)
			w, err := decisionClientDispatch(d, protocol.OpenRouterDecisions, decisionOpenRouterBody())
			if err == nil || w.Code != http.StatusBadRequest || decisionClientErrorCode(w.Body.Bytes()) != "unsupported_feature" {
				t.Errorf("status=%d body=%s err=%v, want 400 unsupported_feature", w.Code, w.Body.String(), err)
			}
			if got := cloudflareReads.Load(); got != 0 {
				t.Errorf("resolved the Cloudflare credential %d times, want 0", got)
			}
			if got := sends.Load(); got != int64(wantSends) {
				t.Errorf("sends=%d, want %d", got, wantSends)
			}
			if got := countDispatchRows(t, db, `SELECT COUNT(*) FROM request_attempts`); got != wantSends {
				t.Errorf("opened %d attempts, want %d", got, wantSends)
			}
		})
	}
}

// TestNativeSystemOneCloudflareWrapPreserved proves the native System One to
// Cloudflare path keeps its wrapper unchanged: one send to /ai/run with the
// platform body.
func TestNativeSystemOneCloudflareWrapPreserved(t *testing.T) {
	var calls atomic.Int64
	var sent []string
	var mu sync.Mutex
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls.Add(1)
		b, _ := io.ReadAll(req.Body)
		req.Body.Close()
		mu.Lock()
		sent = append(sent, req.URL.Path+"|"+string(b))
		mu.Unlock()
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"success":true,"errors":[],"result":{"model":"wire-a-m1","answers":{"kind":{"type":"noul","noul":1}}}}`)), Request: req}, nil
	})
	provider := systemOneDispatchProvider("a", "system-one", "m1")
	provider.SystemOneUpstreamFormat = protocol.SystemOneUpstreamCloudflare
	d, _, _ := newSystemOneDispatchHarness(t, rt, []configured.ProviderSpec{provider},
		[]configured.EndpointSpec{systemOneDispatchEndpoint("build", []string{"a"}, []routepolicy.Card{{Provider: "a"}}, 1)}, routepolicy.Policy{})
	w, err := systemOneDispatch(d, nil)
	if err != nil || w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s err=%v", w.Code, w.Body.String(), err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("native cloudflare dispatch used %d sends, want 1", got)
	}
	if len(sent) != 1 || !strings.HasSuffix(strings.SplitN(sent[0], "|", 2)[0], "/ai/run") {
		t.Fatalf("native cloudflare dispatch sent to %v, want the /ai/run path", sent)
	}
	if !strings.Contains(sent[0], `"input":{"questions":`) || !strings.Contains(sent[0], `"model":"wire-a-m1"`) {
		t.Fatalf("native cloudflare body was not wrapped: %s", sent[0])
	}
}
