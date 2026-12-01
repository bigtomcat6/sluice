package app

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/catalog"
	"sluice/internal/config"
	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/gateway"
	"sluice/internal/outbound"
	"sluice/internal/session"
	"sluice/internal/store"
)

type hotRoundTripFunc func(*http.Request) (*http.Response, error)

func (f hotRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

const hotOK = `{"choices":[{"index":0,"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":2,"prompt_cache_hit_tokens":3}}`

var hotRC = configured.RequestContext{EndpointID: "deepseek", Resource: "chat"}
var hotBody = json.RawMessage(`{"model":"deepseek","messages":[{"role":"user","content":"synthetic-prompt"}]}`)

// hotConfig is the provider-free schema-3 declaration the migrated hot fixtures
// share. Providers come only from hotCatalog + hotAccounts via hotRuntime.
func hotConfig(t *testing.T) config.Loaded {
	t.Helper()
	return schema3Config(t, "127.0.0.1:8787", "127.0.0.1:8788", oneEndpoint("deepseek"))
}

// hotHarness keeps the historical four-value shape; hotHarnessRT additionally
// returns the single shared Runtime for edge tests.
func hotHarness(t *testing.T, hooks seams) (*Dispatcher, *store.Store, *store.CompletionQueue, string) {
	t.Helper()
	d, st, q, path, _ := hotHarnessRT(t, hooks)
	return d, st, q, path
}

func hotHarnessRT(t *testing.T, hooks seams) (*Dispatcher, *store.Store, *store.CompletionQueue, string, *session.Runtime) {
	t.Helper()
	return hotHarnessCatalogRT(t, hooks, hotCatalog())
}

func hotMediaHarnessRT(t *testing.T, hooks seams) (*Dispatcher, *store.Store, *store.CompletionQueue, string, *session.Runtime) {
	t.Helper()
	return hotHarnessCatalogRT(t, hooks, hotCatalog(), true)
}

// hotHarnessCatalogRT builds the store, queue, runtime and dispatcher over the
// given injected catalog templates, so a caller can change catalog facts (for
// example a per-provider limit) before the single Runtime is compiled. The
// dispatcher, its Router and the returned Runtime share exactly one authority.
// hotHarnessRT delegates here with the default hot catalog.
func hotHarnessCatalogRT(t *testing.T, hooks seams, templates []catalog.Template, images ...bool) (*Dispatcher, *store.Store, *store.CompletionQueue, string, *session.Runtime) {
	t.Helper()
	root := t.TempDir()
	path := filepath.Join(root, "router.db")
	st, err := openFixtureStore(t, path)
	if err != nil {
		t.Fatal(err)
	}
	q := store.NewCompletionQueue(st)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = q.Shutdown(ctx)
		_ = q.Shutdown(context.Background())
		_ = st.Close()
	})
	if hooks.resolveCredential == nil {
		hooks.resolveCredential = func(context.Context, credentials.Ref) (string, error) { return "synthetic-key", nil }
	}
	if hooks.newRequestID == nil {
		var n atomic.Int64
		hooks.newRequestID = func() (string, error) { return fmt.Sprintf("%032x", n.Add(1)), nil }
	}
	if hooks.roundTrip == nil {
		hooks.roundTrip = hotRoundTripFunc(func(*http.Request) (*http.Response, error) { return hotResponse(200, hotOK), nil })
	}
	runtime, _ := testRuntimeFor(t, root, hotConfig(t), templates, hotAccounts())
	if len(images) > 0 && images[0] {
		view := runtime.Load()
		providers := view.Graph().Providers()
		for i := range providers {
			for id, model := range providers[i].Models {
				spec := model.EffectiveSpec()
				spec.Images = true
				value := true
				model.Spec = &spec
				model.ImageSetting = credentials.ImageSetting(nil, &credentials.RouterInstanceSpec{Images: &value})
				providers[i].Models[id] = model
			}
		}
		graph, err := configured.CompileGraph(configured.GraphInput{DataAddr: "127.0.0.1:8787", ControlAddr: "127.0.0.1:8788", Providers: providers, Endpoints: view.Graph().Endpoints()})
		if err != nil {
			t.Fatal(err)
		}
		view, err = configured.NewView(graph, view.Accounts(), view.Revision())
		if err != nil {
			t.Fatal(err)
		}
		runtime = session.NewRuntime(view)
	}
	d, err := newRoutingDispatcher(hotConfig(t), st, q, bytes.Repeat([]byte("s"), 32), runtime, hooks)
	if err != nil {
		t.Fatal(err)
	}
	return d, st, q, path, runtime
}

func hotResponse(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}
}
func hotDispatch(d *Dispatcher, w http.ResponseWriter, body json.RawMessage) error {
	return d.DispatchRequest(context.Background(), w, hotRC, http.Header{"X-Session-Id": {"synthetic-session"}}, body)
}
func hotShutdown(t *testing.T, q *store.CompletionQueue, degraded bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := q.Shutdown(ctx)
	if degraded {
		assertStoreCode(t, err, store.CodeTelemetryDegraded)
	} else if err != nil {
		t.Fatal(err)
	}
}
func hotRecord(t *testing.T, st *store.Store, id int) store.TurnRequestRecord {
	t.Helper()
	r, err := st.LoadTurnRequest(context.Background(), fmt.Sprintf("%032x", id))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// A future real dispatch writes StartTurn too, so these saturation tests must
// observe the backlog's last terminal row before starting it. Narrow, sparse
// read-only WAL polling avoids competing with the writer's metadata queries.
func waitHotQueueDrain(t *testing.T, path string, lastID int) {
	t.Helper()
	readURL := url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro"}
	reader, err := sql.Open("sqlite", readURL.String())
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	reader.SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		var status string
		if err := reader.QueryRowContext(ctx, `SELECT status FROM request_records WHERE request_id=?`, fmt.Sprintf("%032x", lastID)).Scan(&status); err != nil {
			t.Fatal("drain read failed", err)
		}
		if status == "completed" {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatal("full worker did not drain")
		case <-ticker.C:
		}
	}
}

// Loading selection again after resolving the key would send A's admitted turn to B.
func TestHotDispatchFreezesSelectionBeforeCredential(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	var reqURL, reqBody, reqSession string
	d, st, q, _ := hotHarness(t, seams{resolveCredential: func(ctx context.Context, ref credentials.Ref) (string, error) {
		if ref.Env == "HOT_TEST_A" {
			once.Do(func() { close(entered) })
			select {
			case <-release:
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
		return "synthetic-key", nil
	}, roundTrip: hotRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		reqURL = r.URL.String()
		raw, _ := io.ReadAll(r.Body)
		reqBody = string(raw)
		reqSession = r.Header.Get("X-Session")
		if r.Header.Get("Authorization") != "Bearer synthetic-key" || r.Header.Get("Cookie") != "" || r.Header.Get("X-Session-ID") != "" {
			t.Error("inbound credential/session headers forwarded")
		}
		if r.GetBody != nil || r.Header.Get("Accept-Encoding") != "" {
			return nil, errors.New("replay or explicit encoding")
		}
		return hotResponse(200, hotOK), nil
	})})
	done := make(chan error, 1)
	w := httptest.NewRecorder()
	go func() {
		done <- d.DispatchRequest(ctx, w, hotRC, http.Header{"X-Session-Id": {"synthetic-session"}, "Authorization": {"Bearer inbound-key"}, "Cookie": {"private-cookie"}}, hotBody)
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		close(release)
		<-done
		t.Fatal("credential barrier missing")
	}
	_, switchErr := d.router.Pin(ctx, "deepseek", "b", "")
	close(release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		<-done
		t.Fatal("request did not join")
	}
	if switchErr != nil {
		t.Fatal(switchErr)
	}
	hotShutdown(t, q, false)
	r := hotRecord(t, st, 1)
	if reqURL != "https://a.example.invalid/v1/chat/completions" || !strings.Contains(reqBody, `"model":"model-a"`) || r.ProviderID != "a" || r.UpstreamModel != "model-a" || r.SelectionGeneration != 1 || r.Decision != "new_session" || r.Status != "completed" {
		t.Fatalf("selection was not frozen: %+v URL=%s", r, reqURL)
	}
	if len(reqSession) != 64 || reqSession == "synthetic-session" || r.DispatchAtMS == nil || r.CachedTokens == nil || *r.CachedTokens != 3 {
		t.Fatal("identity, dispatch timing or usage missing")
	}
	current, _ := d.router.CurrentSelection("deepseek")
	if current.ProviderID != "b" || current.Generation != 2 {
		t.Fatal("switch did not use same router")
	}
}

func TestHotZeroDispatchAdmissionFailures(t *testing.T) {
	for _, tc := range []struct {
		name string
		body json.RawMessage
		key  string
		want int
		code string
	}{
		{"reasoning", json.RawMessage(`{"model":"deepseek","messages":[{"role":"assistant","content":"x","reasoning_content":"x","reasoning":"y"}]}`), "synthetic-key", 400, "invalid_request"},
		{"invalid request", json.RawMessage(`{"model":"deepseek","messages":[{"role":"user","content":"x"}],"n":2}`), "synthetic-key", 400, "unsupported_parameter"},
		{"wrong case", json.RawMessage(`{"Model":"router","messages":[{"role":"user","content":"x"}]}`), "synthetic-key", 400, "invalid_request"},
		{"tool arguments null", json.RawMessage(`{"model":"deepseek","messages":[{"role":"assistant","tool_calls":[{"id":"call_a","type":"function","function":{"name":"read","arguments":null}}]},{"role":"tool","tool_call_id":"call_a","content":"x"}]}`), "synthetic-key", 400, "invalid_tool_history"},
		{"credential", hotBody, "", 503, "credential_unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			d, st, q, _ := hotHarness(t, seams{resolveCredential: func(context.Context, credentials.Ref) (string, error) { return tc.key, nil }, roundTrip: hotRoundTripFunc(func(*http.Request) (*http.Response, error) { calls.Add(1); return hotResponse(200, hotOK), nil })})
			w := httptest.NewRecorder()
			err := hotDispatch(d, w, tc.body)
			if w.Code != tc.want || err == nil || calls.Load() != 0 {
				t.Fatalf("admission=%d attempts=%d err=%v", w.Code, calls.Load(), err)
			}
			assertAppCode(t, err, tc.code)
			hotShutdown(t, q, false)
			if _, err := st.LoadTurnRequest(context.Background(), fmt.Sprintf("%032x", 1)); err == nil {
				t.Fatal("rejected admission wrote row")
			}
			hash, _ := session.IdentifyEndpoint(http.Header{"X-Session-Id": {"synthetic-session"}}, "deepseek", d.secret)
			if _, err := st.LoadTurnBinding(context.Background(), hash, "deepseek"); err == nil {
				t.Fatal("rejected admission changed binding")
			}
			if len(d.router.Observations()) != 0 || q.TelemetryDegraded() {
				t.Fatal("rejected admission queued completion")
			}
		})
	}
}

func TestHotStartWriteFailureNeverDispatches(t *testing.T) {
	var calls atomic.Int32
	d, st, q, _ := hotHarness(t, seams{roundTrip: hotRoundTripFunc(func(*http.Request) (*http.Response, error) { calls.Add(1); return hotResponse(200, hotOK), nil })})
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	err := hotDispatch(d, w, hotBody)
	assertAppCode(t, err, "store_unavailable")
	if w.Code != 503 || calls.Load() != 0 {
		t.Fatal("Start failure dispatched")
	}
	hotShutdown(t, q, false)
}

func TestHotTerminalPathsAndRedaction(t *testing.T) {
	for _, tc := range []struct {
		name         string
		status       int
		body         string
		transportErr error
		wantStatus   int
		wantTerminal string
	}{
		{"success", 200, hotOK, nil, 200, "completed"},
		{"upstream400", 400, `{"error":{"message":"Bearer synthetic-key rejected"}}`, nil, 400, "failed"},
		{"upstream500", 500, "synthetic-key", nil, 502, "failed"},
		{"redaction before truncation", 400, strings.Repeat("x", 2040) + "Bearer synthetic-key rejected", nil, 400, "failed"},
		{"redirect", 307, "", nil, 502, "failed"},
		{"badshape", 200, `{"choices":[]}`, nil, 502, "failed"},
		{"connect", 0, "", errors.New("synthetic-key"), 502, "failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			d, st, q, path := hotHarness(t, seams{roundTrip: hotRoundTripFunc(func(*http.Request) (*http.Response, error) {
				calls.Add(1)
				if tc.transportErr != nil {
					return nil, tc.transportErr
				}
				return hotResponse(tc.status, tc.body), nil
			})})
			w := httptest.NewRecorder()
			err := hotDispatch(d, w, hotBody)
			if w.Code != tc.wantStatus || calls.Load() != 1 {
				t.Fatalf("status=%d attempts=%d err=%v", w.Code, calls.Load(), err)
			}
			if err != nil {
				var appErr *Error
				if !errors.As(err, &appErr) || appErr.Status != tc.wantStatus || bytes.Count(w.Body.Bytes(), []byte(`"error":`)) != 1 {
					t.Fatal("committed error was rewritten or returned with wrong status")
				}
			}
			if strings.Contains(w.Body.String(), "synthetic") || err != nil && strings.Contains(err.Error(), "synthetic") {
				t.Fatal("key escaped error quarantine")
			}
			hotShutdown(t, q, false)
			r := hotRecord(t, st, 1)
			if r.Status != tc.wantTerminal || r.DispatchAtMS == nil || r.FinishedAtMS == nil {
				t.Fatalf("nonterminal metadata: %+v", r)
			}
			for _, o := range d.router.Observations() {
				if o.Inflight != 0 {
					t.Fatal("End missing")
				}
			}
			for _, s := range []string{"synthetic-key", "synthetic-prompt", "synthetic-session", "Bearer synthetic-key rejected"} {
				if bytes.Contains(readDurableBytes(t, path), []byte(s)) {
					t.Fatal("content persisted")
				}
			}
		})
	}
}

// Inheriting Relay's initial upstream 2xx on an uncommitted failure must fail
// these probes. Only transport/body fixtures are injected; Relay is production.
func TestHotUncommittedRelayFailures(t *testing.T) {
	for _, tc := range []struct {
		name      string
		stream    bool
		payload   string
		readErr   error
		timeout   bool
		want      int
		code      string
		firstByte bool
	}{
		{"premature body EOF", false, `{"choices":[{"message":{"content":"synthetic-private-body`, io.ErrUnexpectedEOF, false, 502, "upstream_read_failed", true},
		{"empty SSE", true, "", nil, false, 502, "stream_truncated", false},
		{"unterminated SSE", true, "data: synthetic-private-body", nil, false, 502, "stream_truncated", true},
		{"precommit timeout", false, "", nil, true, 504, "upstream_timeout", false},
		{"oversize body", false, strings.Repeat("x", gateway.MaxNonStreamResponseBytes+1), nil, false, 502, "nonstream_response_too_large", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			d, st, q, path := hotHarness(t, seams{roundTrip: hotRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				calls.Add(1)
				if req.Context().Err() != nil {
					t.Error("deadline expired before Relay")
				}
				resp := hotResponse(200, tc.payload)
				if tc.stream {
					resp.Header.Set("Content-Type", "text/event-stream")
				}
				if tc.readErr != nil || tc.timeout {
					reader, writer := io.Pipe()
					t.Cleanup(func() { _ = reader.Close(); _ = writer.Close() })
					if tc.readErr != nil {
						_ = writer.CloseWithError(tc.readErr)
						resp.Body = io.NopCloser(io.MultiReader(strings.NewReader(tc.payload), reader))
					} else {
						// Real Relay's context watcher closes the blocked body read.
						resp.Body = reader
					}
				}
				return resp, nil
			})})
			body := hotBody
			if tc.stream {
				body = json.RawMessage(`{"model":"deepseek","messages":[{"role":"user","content":"synthetic-prompt"}],"stream":true}`)
			}
			ctx := context.Background()
			if tc.timeout {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, time.Second)
				defer cancel()
			}
			w := httptest.NewRecorder()
			err := d.DispatchRequest(ctx, w, hotRC, http.Header{"X-Session-Id": {"synthetic-session"}}, body)
			assertAppCode(t, err, tc.code)
			var appErr *Error
			if !errors.As(err, &appErr) || appErr.Status != tc.want || w.Code != tc.want || calls.Load() != 1 {
				t.Errorf("failure status=%d error=%v attempts=%d; want %d", w.Code, err, calls.Load(), tc.want)
			}
			var local struct {
				Error struct {
					Code, Message string
					RequestID     string `json:"request_id"`
				}
			}
			if json.Unmarshal(w.Body.Bytes(), &local) != nil || local.Error.Code != tc.code || local.Error.RequestID != fmt.Sprintf("%032x", 1) || local.Error.Message == "" || w.Header().Get("Content-Type") != "application/json" {
				t.Errorf("missing safe correlated error: %s", w.Body.String())
			}
			if strings.Contains(w.Body.String(), "synthetic") || strings.Contains(err.Error(), "synthetic") || strings.Contains(w.Body.String(), "[DONE]") || w.Body.Len() > 1024 {
				t.Error("raw body/credential escaped or completion was fabricated")
			}
			hotShutdown(t, q, false)
			r := hotRecord(t, st, 1)
			if r.Status != "failed" || r.CommitState != "no" || r.ErrorCode == nil || *r.ErrorCode != tc.code || r.UpstreamStatus == nil || *r.UpstreamStatus != 200 {
				t.Errorf("own row lost actual terminal/upstream facts: %+v", r)
			}
			if r.ProviderID != "a" || r.UpstreamModel != "model-a" || r.Decision != "new_session" || r.SelectionGeneration != 1 || r.DispatchAtMS == nil || r.FinishedAtMS == nil || r.DurationMS == nil || *r.DurationMS < 0 || (r.FirstByteAtMS != nil) != tc.firstByte || r.TTFTMS != nil || r.RecoveredAtMS != nil {
				t.Errorf("frozen facts or nullable timing incorrect: %+v", r)
			}
			if r.PromptTokens != nil || r.CachedTokens != nil || r.OutputTokens != nil || r.UsageState == nil || *r.UsageState != "missing" {
				t.Error("unknown usage fabricated")
			}
			observations := d.router.Observations()
			if len(observations) != 1 || observations[0].Inflight != 0 {
				t.Error("End missing")
			}
			for _, sentinel := range []string{"synthetic-private-body", "synthetic-key", "synthetic-prompt", "synthetic-session"} {
				if bytes.Contains(readDurableBytes(t, path), []byte(sentinel)) {
					t.Error("content persisted")
				}
			}
		})
	}
}

func TestHotCommittedStreamFailureIsNotRewritten(t *testing.T) {
	const frame = "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"OK\"},\"finish_reason\":null}]}\n\n"
	var calls atomic.Int32
	d, st, q, _ := hotHarness(t, seams{roundTrip: hotRoundTripFunc(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		resp := hotResponse(200, frame)
		resp.Header.Set("Content-Type", "text/event-stream")
		return resp, nil
	})})
	w := httptest.NewRecorder()
	err := hotDispatch(d, w, json.RawMessage(`{"model":"deepseek","messages":[{"role":"user","content":"synthetic-prompt"}],"stream":true}`))
	assertAppCode(t, err, "stream_truncated")
	var appErr *Error
	if !errors.As(err, &appErr) || appErr.Status != 200 || w.Code != 200 || w.Body.String() != frame || calls.Load() != 1 {
		t.Fatal("committed stream rewritten, retried or given fake DONE")
	}
	hotShutdown(t, q, false)
	r := hotRecord(t, st, 1)
	if r.Status != "failed" || r.CommitState != "yes" || r.UpstreamStatus == nil || *r.UpstreamStatus != 200 || r.ErrorCode == nil || *r.ErrorCode != "stream_truncated" || r.DispatchAtMS == nil || r.FinishedAtMS == nil || r.DurationMS == nil || r.FirstByteAtMS == nil || r.TTFTMS == nil || d.router.Observations()[0].Inflight != 0 {
		t.Fatal("committed failure missing actual terminal timing/End")
	}
}

func TestHotPostStartPrepareFailureHasNullDispatch(t *testing.T) {
	d, st, q, _ := hotHarness(t, seams{})
	request, err := gateway.ValidateRequest(hotBody)
	if err != nil {
		t.Fatal(err)
	}
	hash, _ := session.IdentifyEndpoint(http.Header{"X-Session-Id": {"synthetic-session"}}, "deepseek", d.secret)
	sel, _, err := d.router.Begin(context.Background(), "deepseek", hash, request, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	// A corrupted post-Start frozen body exercises the real Prepare failure exit.
	sel.Body = json.RawMessage(`{"stream":null}`)
	w := httptest.NewRecorder()
	assertAppCode(t, d.runFailover(context.Background(), w, sel), "internal_error")
	hotShutdown(t, q, false)
	r := hotRecord(t, st, 1)
	if r.DispatchAtMS != nil || r.Status != "failed" || r.CommitState != "no" {
		t.Fatal("pre-dispatch failure fabricated dispatch")
	}
	if d.router.Observations()[0].Inflight != 0 {
		t.Fatal("End missing")
	}
}

func hotHealth(t *testing.T, d *Dispatcher, q *store.CompletionQueue, runtime *session.Runtime) {
	t.Helper()
	h := &dataHandler{runtime: runtime, hostPort: "127.0.0.1:8787", dispatcher: d, telemetryDegraded: q.TelemetryDegraded}
	w := httptest.NewRecorder()
	r := httptest.NewRequest("GET", "http://127.0.0.1:8787/healthz", nil)
	r.RequestURI = "/healthz"
	h.ServeHTTP(w, r)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"ready":true`) {
		t.Fatalf("degraded blocked health: %d %s", w.Code, w.Body.String())
	}
}

func TestHotCompletionWriteFailureKeepsServing(t *testing.T) {
	var calls atomic.Int32
	d, st, q, _, runtime := hotHarnessRT(t, seams{roundTrip: hotRoundTripFunc(func(*http.Request) (*http.Response, error) { calls.Add(1); return hotResponse(200, hotOK), nil })})
	if err := q.Enqueue(store.Completion{RequestID: "invalid-completion"}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for !q.TelemetryDegraded() && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if !q.TelemetryDegraded() {
		t.Fatal("metadata failure did not latch degraded")
	}
	hotHealth(t, d, q, runtime)
	w := httptest.NewRecorder()
	if err := hotDispatch(d, w, hotBody); err != nil {
		t.Fatal(err)
	}
	if w.Code != 200 || calls.Load() != 1 {
		t.Fatal("telemetry blocked request")
	}
	hotShutdown(t, q, true)
	if hotRecord(t, st, 1).Status != "completed" {
		t.Fatal("worker stopped after bad item")
	}
}

func TestHotCompletionQueueFullKeepsReady(t *testing.T) {
	var calls atomic.Int32
	d, st, q, path, runtime := hotHarnessRT(t, seams{roundTrip: hotRoundTripFunc(func(*http.Request) (*http.Response, error) { calls.Add(1); return hotResponse(200, hotOK), nil })})
	// Legal, durable inflight rows precede the lock and the actual bounded fill.
	inputs := make([]store.TurnStartInput, 0, 1026)
	for i := 0; i < 1026; i++ {
		inputs = append(inputs, store.TurnStartInput{RequestID: fmt.Sprintf("%032x", i+100), Binding: store.TurnBinding{ModelID: "deepseek-v4.1-flash", SessionHash: strings.Repeat("a", 64), EndpointID: "deepseek", ProviderID: "a", CreatedAtMS: 1, LastActivityAtMS: 1}, UpstreamModel: "model-a", ConfigRevision: strings.Repeat("b", 64), TurnKind: "new_turn", Decision: "new_session", SelectionGeneration: 1, StartedAtMS: 1})
	}
	if err := st.StartTurnBatch(context.Background(), inputs); err != nil {
		t.Fatal(err)
	}
	release := acquireAppWriteLock(t, path)
	defer release()
	var full error
	accepted := 0
	started := time.Now()
	for i := 0; i < 1026; i++ {
		full = q.Enqueue(store.Completion{RequestID: fmt.Sprintf("%032x", i+100), FinishedAtMS: ptrInt64(2), Status: "completed", CommitState: "yes"})
		if full != nil {
			break
		}
		accepted++
	}
	assertStoreCode(t, full, store.CodeTelemetryUnavailable)
	if accepted < 1024 || accepted > 1025 || time.Since(started) >= 5*time.Second {
		t.Fatal("did not fill real queue before busy timeout")
	}
	hotHealth(t, d, q, runtime)
	release()
	waitHotQueueDrain(t, path, 100+accepted-1)
	w := httptest.NewRecorder()
	if err := hotDispatch(d, w, hotBody); err != nil {
		t.Fatal(err)
	}
	if w.Code != 200 || calls.Load() != 1 {
		t.Fatal("future admission blocked")
	}
	hotShutdown(t, q, true)
	for i := 0; i < accepted; i++ {
		if hotRecord(t, st, 100+i).Status != "completed" {
			t.Fatal("accepted backlog not wholly terminal", i)
		}
	}
	if hotRecord(t, st, 1).Status != "completed" {
		t.Fatal("future completion did not persist")
	}
	dropped := hotRecord(t, st, 100+accepted)
	if dropped.Status != "inflight" {
		t.Fatal("full item was replayed")
	}
	if err := st.RecoverInterrupted(context.Background()); err != nil {
		t.Fatal(err)
	}
	if hotRecord(t, st, 100+accepted).Status != "interrupted" || calls.Load() != 1 {
		t.Fatal("recovery replayed discarded completion")
	}
}

func TestHotStartTransactionFailurePreservesBinding(t *testing.T) {
	var calls atomic.Int32
	d, st, q, _ := hotHarness(t, seams{
		newRequestID: func() (string, error) { return fmt.Sprintf("%032x", 1), nil },
		roundTrip: hotRoundTripFunc(func(*http.Request) (*http.Response, error) {
			calls.Add(1)
			return hotResponse(200, hotOK), nil
		}),
	})
	if err := hotDispatch(d, httptest.NewRecorder(), hotBody); err != nil {
		t.Fatal(err)
	}
	if _, err := d.router.Pin(context.Background(), "deepseek", "b", ""); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	assertAppCode(t, hotDispatch(d, w, hotBody), "store_unavailable")
	if w.Code != 503 || calls.Load() != 1 {
		t.Fatal("duplicate Start transaction dispatched")
	}
	hash, _ := session.IdentifyEndpoint(http.Header{"X-Session-Id": {"synthetic-session"}}, "deepseek", d.secret)
	binding, err := st.LoadTurnBinding(context.Background(), hash, "deepseek")
	if err != nil || binding.ProviderID != "a" {
		t.Fatal("failed Start changed existing binding", err)
	}
	hotShutdown(t, q, false)
	r := hotRecord(t, st, 1)
	if r.ProviderID != "a" || r.SelectionGeneration != 1 || r.Status != "completed" || d.router.Observations()[0].Inflight != 0 {
		t.Fatal("failed Start rewrote the frozen request or leaked activity")
	}
}

func TestHotCredentialFailurePreservesExistingTurn(t *testing.T) {
	var unavailable atomic.Bool
	var calls atomic.Int32
	d, st, q, _ := hotHarness(t, seams{
		resolveCredential: func(context.Context, credentials.Ref) (string, error) {
			if unavailable.Load() {
				return "", errors.New("synthetic-private-reason")
			}
			return "synthetic-key", nil
		},
		roundTrip: hotRoundTripFunc(func(*http.Request) (*http.Response, error) {
			calls.Add(1)
			return hotResponse(200, hotOK), nil
		}),
	})
	if err := hotDispatch(d, httptest.NewRecorder(), hotBody); err != nil {
		t.Fatal(err)
	}
	if _, err := d.router.Pin(context.Background(), "deepseek", "b", ""); err != nil {
		t.Fatal(err)
	}
	unavailable.Store(true)
	w := httptest.NewRecorder()
	assertAppCode(t, hotDispatch(d, w, hotBody), "credential_unavailable")
	if w.Code != 503 || calls.Load() != 1 || strings.Contains(w.Body.String(), "synthetic-private-reason") {
		t.Fatal("credential failure dispatched or exposed raw reason")
	}
	hash, _ := session.IdentifyEndpoint(http.Header{"X-Session-Id": {"synthetic-session"}}, "deepseek", d.secret)
	binding, err := st.LoadTurnBinding(context.Background(), hash, "deepseek")
	if err != nil || binding.ProviderID != "a" {
		t.Fatal("credential failure changed existing binding", err)
	}
	hotShutdown(t, q, false)
	if _, err := st.LoadTurnRequest(context.Background(), fmt.Sprintf("%032x", 2)); err == nil {
		t.Fatal("credential failure wrote request/completion")
	}
}

func TestHotCancellationAndTimeoutTerminalCompletion(t *testing.T) {
	for _, cancelled := range []bool{false, true} {
		t.Run(fmt.Sprint(cancelled), func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var calls atomic.Int32
			d, st, q, _ := hotHarness(t, seams{roundTrip: hotRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls.Add(1)
				deadline, ok := r.Context().Deadline()
				if !ok || time.Until(deadline) > gateway.TotalTimeout {
					t.Error("total upstream deadline missing")
				}
				if cancelled {
					cancel()
					return nil, context.Canceled
				}
				return nil, context.DeadlineExceeded
			})})
			w := httptest.NewRecorder()
			err := d.DispatchRequest(ctx, w, hotRC, http.Header{"X-Session-Id": {"synthetic-session"}}, hotBody)
			want := "upstream_timeout"
			if cancelled {
				want = "cancelled"
				if w.Body.Len() != 0 {
					t.Fatal("cancelled client received local body")
				}
			} else if w.Code != 504 {
				t.Fatal("timeout not 504")
			}
			assertAppCode(t, err, want)
			hotShutdown(t, q, false)
			r := hotRecord(t, st, 1)
			if r.ErrorCode == nil || *r.ErrorCode != want || r.DispatchAtMS == nil || r.Status == "inflight" || calls.Load() != 1 || d.router.Observations()[0].Inflight != 0 {
				t.Fatal("transport exit missing terminal metadata/End")
			}
		})
	}
}

func TestHotFinishReasonAndContinuationUseSameRouter(t *testing.T) {
	var calls atomic.Int32
	d, st, q, _ := hotHarness(t, seams{roundTrip: hotRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		index := calls.Add(1)
		if index == 1 {
			return hotResponse(200, `{"choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{"id":"call_a","type":"function","function":{"name":"read","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`), nil
		}
		if index == 2 && r.URL.Host != "a.example.invalid" || index == 3 && r.URL.Host != "b.example.invalid" {
			t.Error("turn switched incorrectly")
		}
		return hotResponse(200, hotOK), nil
	})})
	if err := hotDispatch(d, httptest.NewRecorder(), hotBody); err != nil {
		t.Fatal(err)
	}
	sw, err := d.router.Pin(context.Background(), "deepseek", "b", "")
	if err != nil || sw.FinishingSessions["a"] != 1 {
		t.Fatal("idle tool_calls finish reason was not handed to End", err)
	}
	continuation := json.RawMessage(`{"model":"deepseek","messages":[{"role":"assistant","tool_calls":[{"id":"call_a","type":"function","function":{"name":"read","arguments":"{}"}}]},{"role":"tool","tool_call_id":"call_a","content":"result"}]}`)
	if err := hotDispatch(d, httptest.NewRecorder(), continuation); err != nil {
		t.Fatal(err)
	}
	if len(d.router.FinishingSessions("deepseek", "b")) != 0 {
		t.Fatal("terminal stop did not release finishing observation")
	}
	if err := hotDispatch(d, httptest.NewRecorder(), hotBody); err != nil {
		t.Fatal(err)
	}
	hotShutdown(t, q, false)
	second, third := hotRecord(t, st, 2), hotRecord(t, st, 3)
	if second.ProviderID != "a" || second.Decision != "turn_continuation" || second.SelectionGeneration != 2 || third.ProviderID != "b" || third.Decision != "follow_selection" || calls.Load() != 3 {
		t.Fatal("completion or dispatch reread/followed current selection mid-turn")
	}
}

func TestHotDispatchAtIsActualAttemptAndCompletionOnly(t *testing.T) {
	receipt := time.Unix(100, 0).UTC()
	attempt := receipt.Add(time.Minute)
	clock := &fakeClock{at: receipt}
	var st *store.Store
	d, owned, q, _ := hotHarness(t, seams{
		now: clock.now,
		resolveCredential: func(context.Context, credentials.Ref) (string, error) {
			clock.set(attempt)
			return "synthetic-key", nil
		},
		roundTrip: hotRoundTripFunc(func(*http.Request) (*http.Response, error) {
			r := hotRecord(t, st, 1)
			if r.DispatchAtMS != nil || r.StartedAtMS != receipt.UnixMilli() || r.Status != "inflight" {
				t.Error("admission fabricated/wrote dispatch instant")
			}
			return hotResponse(200, hotOK), nil
		}),
	})
	st = owned
	if err := hotDispatch(d, httptest.NewRecorder(), hotBody); err != nil {
		t.Fatal(err)
	}
	hotShutdown(t, q, false)
	r := hotRecord(t, st, 1)
	if r.DispatchAtMS == nil || *r.DispatchAtMS != attempt.UnixMilli() || r.StartedAtMS != receipt.UnixMilli() {
		t.Fatal("dispatch instant did not come from actual attempt")
	}
}

func TestHotWholeAssembledDepthRejectedBeforeKeyOrStart(t *testing.T) {
	cfg := hotConfig(t)
	templates := hotCatalog()
	templates[0].Body = map[string]json.RawMessage{"deep": json.RawMessage(strings.Repeat("[", 64) + "0" + strings.Repeat("]", 64))}
	runtime, _ := testRuntimeFor(t, t.TempDir(), cfg, templates, hotAccounts())
	st, err := openFixtureStore(t, filepath.Join(t.TempDir(), "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	q := store.NewCompletionQueue(st)
	t.Cleanup(func() { hotShutdown(t, q, false); _ = st.Close() })
	var resolves, calls atomic.Int32
	d, err := newRoutingDispatcher(cfg, st, q, bytes.Repeat([]byte("s"), 32), runtime, seams{
		resolveCredential: func(context.Context, credentials.Ref) (string, error) {
			resolves.Add(1)
			return "synthetic-key", nil
		},
		roundTrip: hotRoundTripFunc(func(*http.Request) (*http.Response, error) {
			calls.Add(1)
			return hotResponse(200, hotOK), nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	assertAppCode(t, hotDispatch(d, w, hotBody), "invalid_request")
	if w.Code != 400 || resolves.Load() != 0 || calls.Load() != 0 || len(d.router.Observations()) != 0 {
		t.Fatal("over-depth assembled body reached key resolution or Start")
	}
}

func TestHotRoutingTransportClonesDirectBounds(t *testing.T) {
	base := http.DefaultTransport.(*http.Transport).Clone()
	defer base.CloseIdleConnections()
	d, _, _, _ := hotHarness(t, seams{roundTrip: base})
	// The dispatcher's transport must be the outbound wrapper around the direct
	// bounded transport, not the base and not a bare wrapper.
	inner := outbound.Unwrap(d.roundTrip)
	if d.roundTrip == nil || inner == d.roundTrip {
		t.Fatal("routing transport missing or not wrapped by the outbound transport")
	}
	tr, ok := inner.(*http.Transport)
	if !ok || tr == base || tr.Proxy != nil || tr.TLSHandshakeTimeout != upstreamTLSHandshakeTimeout || tr.ResponseHeaderTimeout != upstreamResponseHeaderTimeout || tr.DisableCompression {
		t.Fatal("routing transport did not preserve direct bounded transparent decompression")
	}
	defer tr.CloseIdleConnections()
	if base.Proxy == nil {
		t.Fatal("base process transport was mutated")
	}
}

// A committed successful response is already on the wire when terminal
// metadata persistence fails. The response must stay intact, the request must
// remain recoverable as inflight, and only metadata may retry later; the
// upstream network send is never replayed.
func TestHotCommittedResponseSurvivesFinalizationBarrier(t *testing.T) {
	var calls atomic.Int32
	d, st, q, path, runtime := hotHarnessRT(t, seams{roundTrip: hotRoundTripFunc(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return hotResponse(200, hotOK), nil
	})})
	auxURL := url.URL{Scheme: "file", Path: path, RawQuery: url.Values{"_pragma": []string{"busy_timeout(5000)"}}.Encode()}
	db, err := sql.Open("sqlite", auxURL.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec(`CREATE TRIGGER fail_terminal BEFORE UPDATE OF finalization_hash ON request_records BEGIN SELECT RAISE(ABORT,'test'); END`); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	// R4 removes the response's wait for the worker. An accepted handoff has no
	// synchronous store result; observe the actual failure off the reply path.
	if err := hotDispatch(d, w, hotBody); err != nil {
		t.Fatal(err)
	}
	waitCommittedWork(t, d, q.TelemetryDegraded)
	if w.Code != 200 || w.Body.String() != hotOK || !q.TelemetryDegraded() || d.router.Observations()[0].Inflight != 0 {
		t.Fatal("barrier failure rewrote committed response or leaked runtime activity")
	}
	if hotRecord(t, st, 1).Status != "inflight" {
		t.Fatal("failed terminal barrier did not retain a recoverable inflight row")
	}
	hotHealth(t, d, q, runtime)
	if _, err := db.Exec(`DROP TRIGGER fail_terminal`); err != nil {
		t.Fatal(err)
	}
	waitHotQueueDrain(t, path, 1)
	if hotRecord(t, st, 1).Status != "completed" {
		t.Fatal("metadata-only retry did not finalize the committed request")
	}
	if err := hotDispatch(d, httptest.NewRecorder(), hotBody); err != nil {
		t.Fatal(err)
	}
	waitCompletionIdle(t, q)
	if calls.Load() != 2 || hotRecord(t, st, 1).Status != "completed" || hotRecord(t, st, 2).Status != "completed" {
		t.Fatal("metadata retry replayed the upstream or dropped a future completion")
	}
	hotShutdown(t, q, true)
}
