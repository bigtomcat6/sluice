package app

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/catalog"
	"sluice/internal/configured"
	"sluice/internal/control"
	"sluice/internal/credentials"
	"sluice/internal/gateway"
	"sluice/internal/store"
)

// Write accepts bytes into a buffer, but only FlushError can establish delivery.
// Do not embed a Recorder: its Flush would mask the capability being exercised.
type hotFlushWriter struct {
	header                                      http.Header
	body                                        bytes.Buffer
	flushErr                                    error
	status, headers, writes, flushes, deadlines int
}

func (w *hotFlushWriter) Header() http.Header              { return w.header }
func (w *hotFlushWriter) WriteHeader(status int)           { w.status = status; w.headers++ }
func (w *hotFlushWriter) Write(p []byte) (int, error)      { w.writes++; return w.body.Write(p) }
func (w *hotFlushWriter) FlushError() error                { w.flushes++; return w.flushErr }
func (w *hotFlushWriter) SetWriteDeadline(time.Time) error { w.deadlines++; return nil }

type hotFrameBody struct {
	first         string
	rest          *strings.Reader
	reads, closes atomic.Int32
}

func (b *hotFrameBody) Read(p []byte) (int, error) {
	if b.reads.Add(1) == 1 {
		return copy(p, b.first), nil
	}
	return b.rest.Read(p)
}
func (b *hotFrameBody) Close() error { b.closes.Add(1); return nil }

// Swallowing FlushError at the actual logging edge must fail this regression:
// real Relay would read the remaining stream and incorrectly persist success/TTFT.
func TestHotLogDataHandlerFlushDelivery(t *testing.T) {
	const frame = "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"OK\"},\"finish_reason\":null}],\"extension\":{\"opaque\":true}}\n\n"
	const rest = "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"
	for _, failed := range []bool{true, false} {
		t.Run(fmt.Sprint(failed), func(t *testing.T) {
			var calls atomic.Int32
			body := &hotFrameBody{first: frame, rest: strings.NewReader(rest)}
			d, st, q, path, runtime := hotHarnessRT(t, seams{roundTrip: hotRoundTripFunc(func(*http.Request) (*http.Response, error) {
				calls.Add(1)
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: body}, nil
			})})
			var logs bytes.Buffer
			d.logger = newRequestLogger(&logs)
			h := &dataHandler{runtime: runtime, dispatcher: d, hostPort: "127.0.0.1:8787", token: "synthetic-token", limiter: gateway.NewLimiter(8), processCtx: context.Background()}
			req := httptest.NewRequest("POST", "http://127.0.0.1:8787/v1/chat/completions", strings.NewReader(`{"model":"deepseek","messages":[{"role":"user","content":"synthetic-prompt"}],"stream":true}`))
			req.RequestURI = req.URL.RequestURI()
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer synthetic-token")
			req.Header.Set("X-Session-Id", "synthetic-session")
			w := &hotFlushWriter{header: make(http.Header)}
			if failed {
				w.flushErr = errors.New("synthetic-private-flush-error")
			}
			if aborted := serveHTTPAborted(h, w, req); aborted != failed {
				t.Fatalf("HTTP abort=%t, want %t for flush failure", aborted, failed)
			}
			hotShutdown(t, q, false)
			r := hotRecord(t, st, 1)
			wantStatus, wantBody, wantWrites := "completed", frame+rest, 3
			if failed {
				wantStatus, wantBody, wantWrites = "failed", frame, 1
				if body.reads.Load() != 1 {
					t.Errorf("failed flush read further upstream: reads=%d", body.reads.Load())
				}
				if r.ErrorCode == nil || *r.ErrorCode != "downstream_write_failed" || r.TTFTMS != nil {
					t.Errorf("failed delivery error/TTFT: %+v", r)
				}
			} else if r.TTFTMS == nil || r.ErrorCode != nil {
				t.Errorf("successful delivery lost TTFT/success: %+v", r)
			}
			if w.status != 200 || w.headers != 1 || w.writes != wantWrites || w.flushes != wantWrites || w.deadlines != wantWrites || w.body.String() != wantBody || w.Header().Get("Content-Type") != "text/event-stream" {
				t.Errorf("committed stream rewritten/doubled or deadline/flush bypassed: status=%d headers=%d writes=%d flushes=%d deadlines=%d body=%q", w.status, w.headers, w.writes, w.flushes, w.deadlines, w.body.String())
			}
			if calls.Load() != 1 || body.closes.Load() != 1 || r.Status != wantStatus || r.CommitState != "yes" || r.UpstreamStatus == nil || *r.UpstreamStatus != 200 || r.FirstByteAtMS == nil || r.DispatchAtMS == nil || r.FinishedAtMS == nil || r.DurationMS == nil {
				t.Errorf("attempt/close/terminal byte facts: calls=%d closes=%d row=%+v", calls.Load(), body.closes.Load(), r)
			}
			observations := d.router.Observations()
			if len(observations) != 1 || observations[0].Inflight != 0 || h.active != 0 {
				t.Error("End/handler admission activity not released")
			}
			var event map[string]any
			if json.Unmarshal(logs.Bytes(), &event) != nil || event["status"] != wantStatus || event["request_id"] != fmt.Sprintf("%032x", 1) || failed && (event["ttft_ms"] != nil || event["error_code"] != "downstream_write_failed") {
				t.Errorf("actual edge log doubled or false delivery: %s", logs.String())
			}
			for _, sentinel := range []string{"synthetic-private-flush-error", "synthetic-key", "synthetic-token", "synthetic-prompt", "synthetic-session"} {
				if strings.Contains(logs.String(), sentinel) || bytes.Contains(readDurableBytes(t, path), []byte(sentinel)) {
					t.Error("private input persisted/logged", sentinel)
				}
			}
		})
	}
}

func TestHotLogWriterControllerPreservesUnderlyingFlushError(t *testing.T) {
	want := errors.New("synthetic-flush-error")
	underlying := &hotFlushWriter{header: make(http.Header), flushErr: want}
	w := &requestLogWriter{ResponseWriter: underlying, facts: &requestFacts{}}
	if got := http.NewResponseController(w).Flush(); got != want {
		t.Fatalf("underlying error identity lost: %v", got)
	}
	if err := http.NewResponseController(w).SetWriteDeadline(time.Now()); err != nil || underlying.deadlines != 1 {
		t.Fatal("underlying deadline lost", err)
	}
	legacy := httptest.NewRecorder()
	if err := http.NewResponseController(&requestLogWriter{ResponseWriter: legacy, facts: &requestFacts{}}).Flush(); err != nil || !legacy.Flushed {
		t.Fatal("legacy Flusher lost", err)
	}
	bare := struct{ http.ResponseWriter }{legacy}
	if err := http.NewResponseController(&requestLogWriter{ResponseWriter: bare, facts: &requestFacts{}}).Flush(); !errors.Is(err, http.ErrNotSupported) {
		t.Fatal("unsupported flush capability fabricated", err)
	}
}

func TestHotStatusPerRequestTokenObservations(t *testing.T) {
	s := control.Snapshot{UsageTodayUTC: &control.UsageToday{Providers: []control.ProviderStats{{Provider: "a", CacheHitRate: func() *float64 { v := 0.5; return &v }()}}}}
	for i, u := range []control.Usage{
		{CachedTokens: ptrInt64(0), PromptTokens: ptrInt64(100), OutputTokens: ptrInt64(0)},
		{CachedTokens: ptrInt64(17), PromptTokens: ptrInt64(123), OutputTokens: ptrInt64(4)},
		{},
		{PromptTokens: ptrInt64(50)},
	} {
		s.RecentRequests = append(s.RecentRequests, control.RoutingRequest{RequestID: fmt.Sprintf("%032x", i+1), Endpoint: "deepseek", Provider: "a", Turn: "new_turn", Decision: "new_session", SelectionGeneration: "1", Status: "completed", Usage: u})
	}
	var out bytes.Buffer
	printStatus(&out, s)
	text := out.String()
	if !strings.Contains(text, "cache: 50.0%") {
		t.Fatal("aggregate lost")
	}
	for i, want := range []string{"cached: 0 prompt: 100 output: 0", "cached: 17 prompt: 123 output: 4", "cached: ? prompt: ? output: ?", "cached: ? prompt: 50 output: ?"} {
		start := strings.Index(text, "request: "+fmt.Sprintf("%032x", i+1))
		if start < 0 {
			t.Fatal("request missing", i)
		}
		block := strings.SplitN(text[start:], "\nrequest:", 2)[0]
		for _, fact := range []string{want, "provider: a", "turn: new_turn", "decision: new_session"} {
			if !strings.Contains(block, fact) {
				t.Errorf("request %d missing %q: %s", i+1, fact, block)
			}
		}
	}
}

func TestHotLogRealRelayFrozenFactsAndAllPrivateSurfaces(t *testing.T) {
	const key = "RESOLVED_CREDENTIAL_A_PRIVATE_SENTINEL"
	const rawSession = "SESSION_PRIVATE_SENTINEL"
	const message = "MSG_PRIVATE_SENTINEL"
	const upstreamError = "UPSTREAM_PRIVATE_SENTINEL"
	const toolArgs = "TOOL_ARGS_PRIVATE_SENTINEL opaque not JSON"
	const toolResult = "TOOL_RESULT_PRIVATE_SENTINEL"
	const userKey = "USER_KEY_PRIVATE_SENTINEL"
	const privateHeader = "HEADER_PRIVATE_SENTINEL"
	const privateBody = "BODY_PRIVATE_SENTINEL"
	const envA = "HOT_PRIVATE_ENV_A_SENTINEL"
	const envB = "HOT_PRIVATE_ENV_B_SENTINEL"
	const keyB = "KEY_B_PRIVATE_SENTINEL"
	const fileKey = "FILE_KEY_PRIVATE_SENTINEL"
	const fileContent = "FILE_CONTENT_PRIVATE_SENTINEL"
	const urlA = "https://url-private-sentinel.example.invalid/v1"
	t.Setenv(envA, key)
	t.Setenv(envB, keyB)
	root := t.TempDir()
	auth := filepath.Join(root, "private-auth-sentinel.json")
	if err := os.WriteFile(auth, []byte(`{"other":{"type":"api","key":"`+fileKey+`"},"private":"`+fileContent+`"}`), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := hotConfig(t)
	templates := []configured.ProviderSpec{
		{ID: "prof-a", Name: "A", API: "openai-compatible", BaseURL: urlA, ReasoningField: "reasoning", Headers: map[string]string{"X-Session": "{session}", "X-Private": privateHeader}, Body: map[string]json.RawMessage{"private_overlay": json.RawMessage(`"` + privateBody + `"`)}, Models: map[string]configured.ModelSpec{catalog.PublicModel: {Limit: configured.Limit{Context: 8192, Output: 4096}, WireModel: "model-a"}}},
		{ID: "prof-b", Name: "B", API: "openai-compatible", BaseURL: "https://b.example.invalid/v1", ReasoningField: "reasoning", Models: map[string]configured.ModelSpec{catalog.PublicModel: {Limit: configured.Limit{Context: 4096, Output: 2048}, WireModel: "model-b"}}},
		{ID: "prof-c", Name: "C", API: "openai-compatible", BaseURL: "https://c.example.invalid/v1", ReasoningField: "reasoning", Models: map[string]configured.ModelSpec{catalog.PublicModel: {Limit: configured.Limit{Context: 8192, Output: 4096}, WireModel: "model-c"}}},
	}
	accounts := []configured.AccountMetadata{
		{ID: "a", Provider: "prof-a", AuthType: credentials.AuthTypeEnv, Credential: credentials.Ref{Kind: credentials.KindEnv, Env: envA}},
		{ID: "b", Provider: "prof-b", AuthType: credentials.AuthTypeEnv, Credential: credentials.Ref{Kind: credentials.KindEnv, Env: envB}},
		{ID: "c", Provider: "prof-c", AuthType: credentials.AuthTypeOpenCode, OpenCodeRef: "C_PRIVATE_REF_SENTINEL", Credential: credentials.Ref{Kind: credentials.KindOpenCode, Path: auth, ProviderID: "C_PRIVATE_REF_SENTINEL"}},
	}
	runtime := testViewFromProviders(t, cfg, templates, accounts)
	path := filepath.Join(root, "router.db")
	st, err := openFixtureStore(t, path)
	if err != nil {
		t.Fatal(err)
	}
	q := store.NewCompletionQueue(st)
	t.Cleanup(func() { q.Shutdown(context.Background()); st.Close() })
	var logs bytes.Buffer
	entered, release := make(chan struct{}), make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	var calls atomic.Int32
	d, err := newRoutingDispatcher(cfg, st, q, bytes.Repeat([]byte("s"), 32), runtime, seams{roundTrip: hotRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		for _, input := range []string{message, toolArgs, toolResult, userKey} {
			if !bytes.Contains(body, []byte(input)) {
				t.Error("sentinel never reached actual outbound wire", input)
			}
		}
		if strings.Contains(string(body), key) || strings.Contains(string(body), keyB) || strings.Contains(string(body), fileKey) || strings.Contains(string(body), rawSession) {
			t.Error("credential/raw session in outbound body")
		}
		switch calls.Add(1) {
		case 1:
			if r.URL.String() != urlA+"/chat/completions" || r.Header.Get("Authorization") != "Bearer "+key || r.Header.Get("X-Private") != privateHeader || !bytes.Contains(body, []byte(privateBody)) || !bytes.Contains(body, []byte(`"model":"model-a"`)) {
				t.Error("A's needed input not confined to selected provider")
			}
			if len(r.Header.Get("X-Session")) != 64 || strings.Contains(r.Header.Get("X-Session"), rawSession) {
				t.Error("raw session not HMACed")
			}
			close(entered)
			<-release
			return hotResponse(500, `{"error":{"message":"`+upstreamError+` `+key+`"}}`), nil
		case 2:
			if r.URL.Host != "b.example.invalid" || r.Header.Get("Authorization") != "Bearer "+keyB || r.Header.Get("X-Private") != "" || bytes.Contains(body, []byte(privateBody)) || !bytes.Contains(body, []byte(`"model":"model-b"`)) {
				t.Error("A credential/overlay crossed to B")
			}
			return hotResponse(200, hotOK), nil
		default:
			t.Error("unexpected provider attempt")
			return hotResponse(500, `{}`), nil
		}
	})})
	if err != nil {
		t.Fatal(err)
	}
	d.logger = newRequestLogger(&logs)
	h := &dataHandler{runtime: runtime, hostPort: "127.0.0.1:8787", token: "DATA_PRIVATE_SENTINEL", dispatcher: d, limiter: gateway.NewLimiter(8), processCtx: context.Background()}
	// Parallel calls are resolved in reverse order. Arguments remain opaque.
	body := `{"model":"deepseek","user":"` + userKey + `","messages":[{"role":"user","content":"` + message + `"},{"role":"assistant","content":null,"tool_calls":[{"id":"call-1","type":"function","function":{"name":"one","arguments":"` + toolArgs + `"}},{"id":"call-2","type":"function","function":{"name":"two","arguments":"` + toolArgs + `"}}]},{"role":"tool","tool_call_id":"call-2","content":"` + toolResult + `"},{"role":"tool","tool_call_id":"call-1","content":"` + toolResult + `"},{"role":"user","content":"` + message + `"}]}`
	req := httptest.NewRequest("POST", "http://127.0.0.1:8787/v1/chat/completions", strings.NewReader(body))
	req.RequestURI = req.URL.RequestURI()
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer DATA_PRIVATE_SENTINEL")
	req.Header.Set("X-Session-Id", rawSession)
	w := httptest.NewRecorder()
	done := make(chan struct{})
	go func() { h.ServeHTTP(w, req); close(done) }()
	select {
	case <-entered:
	case <-done:
		t.Fatal("edge rejected before real relay", w.Code)
	case <-time.After(2 * time.Second):
		t.Fatal("dispatch did not reach transport")
	}
	if _, err := d.router.Pin(context.Background(), "deepseek", "b", ""); err != nil {
		t.Fatal(err)
	}
	close(release)
	<-done
	if w.Code != 502 || !strings.Contains(w.Body.String(), "上游暂时不可用，请稍后重试") || !strings.Contains(w.Body.String(), "upstream_unavailable") || strings.Contains(w.Body.String(), upstreamError) || strings.Contains(w.Body.String(), key) {
		t.Fatal("client error mapping/redaction", w.Code)
	}
	lines := strings.Split(strings.TrimSpace(logs.String()), "\n")
	if len(lines) != 1 {
		t.Fatal("edge and dispatcher doubled request logs")
	}
	var event map[string]any
	if json.Unmarshal([]byte(lines[0]), &event) != nil {
		t.Fatal("not JSON")
	}
	if event["provider"] != "a" || event["selection_generation"] != "1" || event["upstream_model"] != "model-a" || event["status"] != "failed" || len(event["session"].(string)) != 12 || event["prompt_tokens"] != nil || event["cached_tokens"] != nil || event["output_tokens"] != nil {
		t.Fatal("log guessed/current facts", event)
	}
	allowed := map[string]bool{}
	for _, k := range strings.Fields("ts level msg request_id endpoint session turn protocol provider upstream_model decision selection_generation status upstream_status error_code error_field conversion_losses upstream_conversion_losses duration_ms queue_wait_ms capacity_wait_ms ttft_ms prompt_tokens cached_tokens output_tokens upstream_protocols") {
		allowed[k] = true
	}
	for k := range event {
		if !allowed[k] {
			t.Fatal("unapproved log attribute", k)
		}
	}
	second := httptest.NewRequest("POST", req.URL.String(), strings.NewReader(body))
	second.RequestURI = second.URL.RequestURI()
	second.Header = req.Header.Clone()
	second.Header.Set("X-Session-Id", rawSession+"-second")
	w2 := httptest.NewRecorder()
	h.ServeHTTP(w2, second)
	if w2.Code != 200 || calls.Load() != 2 || strings.Count(logs.String(), `"msg":"request"`) != 2 {
		t.Fatal("real B dispatch/log missing", w2.Code)
	}
	hotShutdown(t, q, false)
	p, err := newRoutingSnapshotProducer(cfg, producerConfigPath, st, d, q, runtime)
	if err != nil {
		t.Fatal(err)
	}
	p.generate(context.Background())
	s, _ := p.Latest(context.Background())
	if s.DataState != "ready" || len(s.Sessions) != 2 || len(s.RecentRequests) != 2 || s.UsageTodayUTC == nil || len(s.UsageTodayUTC.Providers) != 2 {
		t.Fatal("empty privacy projection", s.DataState)
	}
	blob, _ := json.Marshal(s)
	server := startControl(t, p)
	rest := controlGET(t, server, "/api/v3/snapshot")
	restBlob, err := io.ReadAll(rest.Body)
	rest.Body.Close()
	if err != nil || rest.StatusCode != 200 || !bytes.Equal(restBlob, blob) {
		t.Fatal("actual REST not populated current frame", err)
	}
	var decoded control.Snapshot
	if err := json.Unmarshal(restBlob, &decoded); err != nil || len(decoded.RecentRequests) != 2 {
		t.Fatal("actual REST invalid", err)
	}
	events := controlGET(t, server, "/api/v3/events")
	_, frame := readSSE(t, bufio.NewReader(events.Body))
	events.Body.Close()
	if frame != string(blob) {
		t.Fatal("actual SSE not populated current frame")
	}
	// The configured ref is useful only on the real 422 user error surface.
	selectionHandler := control.NewSelectionHandler(p, controlToken, "127.0.0.1:8788", switchForControl(d.router))
	selection := httptest.NewRequest("POST", "http://127.0.0.1:8788/api/v3/endpoints/deepseek/selection", strings.NewReader(`{"provider":"c"}`))
	selection.RequestURI = selection.URL.RequestURI()
	selection.Header.Set("Authorization", "Bearer "+controlToken)
	selection.Header.Set("Content-Type", "application/json")
	w422 := httptest.NewRecorder()
	selectionHandler.ServeHTTP(w422, selection)
	if w422.Code != 422 || !strings.Contains(w422.Body.String(), "{opencode:C_PRIVATE_REF_SENTINEL}") || strings.Contains(w422.Body.String(), fileContent) || strings.Contains(w422.Body.String(), fileKey) {
		t.Fatal("real source diagnostic missing/leaked", w422.Code, w422.Body.String())
	}
	p.generate(context.Background())
	s, _ = p.Latest(context.Background())
	if s.Selections[0].Current != "b" || !s.Status.Ready || s.DataState != "ready" {
		t.Fatal("failed selection changed routing/visibility")
	}
	var status bytes.Buffer
	printStatus(&status, s)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var durable bytes.Buffer
	for _, table := range []string{"schema_migrations", "endpoint_selection", "session_bindings", "request_records"} {
		rows, err := db.Query(`SELECT * FROM ` + table)
		if err != nil {
			t.Fatal(err)
		}
		cols, err := rows.Columns()
		if err != nil {
			t.Fatal(err)
		}
		count := 0
		for rows.Next() {
			count++
			values := make([]any, len(cols))
			dest := make([]any, len(cols))
			for i := range values {
				dest[i] = &values[i]
			}
			if err := rows.Scan(dest...); err != nil {
				t.Fatal(err)
			}
			b, _ := json.Marshal(values)
			durable.Write(b)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		rows.Close()
		if count == 0 || table == "request_records" && count != 2 {
			t.Fatal("empty decoded rows", table, count)
		}
	}
	physical := []string{}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		raw, err := os.ReadFile(path + suffix)
		if err != nil || len(raw) == 0 {
			t.Fatal("missing actual DB/WAL/SHM", suffix, err)
		}
		physical = append(physical, string(raw))
	}
	after, _ := json.Marshal(s)
	for _, surface := range append([]string{logs.String(), string(blob), string(restBlob), frame, string(after), status.String(), durable.String()}, physical...) {
		for _, private := range []string{key, keyB, fileKey, fileContent, auth, "C_PRIVATE_REF_SENTINEL", rawSession, message, toolArgs, toolResult, userKey, privateHeader, privateBody, envA, envB, upstreamError, "DATA_PRIVATE_SENTINEL", "url-private-sentinel", "example.invalid"} {
			// C1 intentionally exposes base_url in snapshots, not logs or SQL.
			if (private == "url-private-sentinel" || private == "example.invalid") && (surface == string(blob) || surface == string(restBlob) || surface == frame || surface == string(after)) {
				continue
			}
			if strings.Contains(surface, private) {
				t.Fatal("private value escaped metadata surface", private)
			}
		}
	}
}

func TestHotLogDegradedOnceFutureCompletionAndAdmissionStayIndependent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "router.db")
	st, err := openFixtureStore(t, path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var logs bytes.Buffer
	logger := newRequestLogger(&logs)
	var callbacks atomic.Int32
	q := store.NewCompletionQueue(st, func() { callbacks.Add(1); logger.Warn("telemetry_degraded") })
	defer q.Shutdown(context.Background())
	for i := 0; i < 2; i++ {
		q.Enqueue(store.Completion{RequestID: "invalid"})
	}
	deadline := time.Now().Add(2 * time.Second)
	for !q.TelemetryDegraded() {
		if time.Now().After(deadline) {
			t.Fatal("not degraded")
		}
		time.Sleep(time.Millisecond)
	}
	runtime, _ := hotRuntime(t)
	d, err := newRoutingDispatcher(hotConfig(t), st, q, bytes.Repeat([]byte("s"), 32), runtime, seams{resolveCredential: func(context.Context, credentials.Ref) (string, error) { return "synthetic-key", nil }, roundTrip: hotRoundTripFunc(func(*http.Request) (*http.Response, error) { return hotResponse(200, hotOK), nil })})
	if err != nil {
		t.Fatal(err)
	}
	d.logger = logger
	h := &dataHandler{dispatcher: d, runtime: runtime, telemetryDegraded: q.TelemetryDegraded}
	if !h.ready() {
		t.Fatal("display callback influenced ready")
	}
	if _, err := d.router.Pin(context.Background(), "deepseek", "b", ""); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	if err := hotDispatch(d, w, hotBody); err != nil || w.Code != 200 {
		t.Fatal("fault gated future dispatch", err)
	}
	if err := q.Shutdown(context.Background()); err == nil {
		t.Fatal("lost degraded latch")
	}
	data, err := st.ReadRoutingSnapshot(context.Background(), time.Now().UnixMilli())
	if err != nil || len(data.RecentRequests) != 1 || data.RecentRequests[0].Status != "completed" || data.RecentRequests[0].ProviderID != "b" {
		t.Fatal("future completion not persisted", err)
	}
	if callbacks.Load() != 1 || strings.Count(logs.String(), `"msg":"telemetry_degraded"`) != 1 || strings.Count(logs.String(), `"msg":"request"`) != 1 {
		t.Fatal("duplicate callback/log")
	}
	p, err := newRoutingSnapshotProducer(hotConfig(t), producerConfigPath, st, d, q, runtime)
	if err != nil {
		t.Fatal(err)
	}
	p.generate(context.Background())
	s, _ := p.Latest(context.Background())
	if !s.Status.Ready || !s.Status.TelemetryDegraded || s.DataState != "ready" {
		t.Fatal("telemetry changed durable/ready")
	}
	var text bytes.Buffer
	printStatus(&text, s)
	if !strings.Contains(text.String(), "provider: b") || !strings.Contains(text.String(), "turn: new_turn") || !strings.Contains(text.String(), "decision: new_session") || !strings.Contains(text.String(), "telemetry_degraded: true") {
		t.Fatal("final status missing facts", text.String())
	}
}

func TestHotLogEdgeErrorsExactlyOnceNotDescriptorOrHealth(t *testing.T) {
	d, _, _, _, runtime := hotHarnessRT(t, seams{})
	var logs bytes.Buffer
	d.logger = newRequestLogger(&logs)
	h := &dataHandler{runtime: runtime, dispatcher: d, hostPort: "127.0.0.1:8787", token: "synthetic-token", limiter: gateway.NewLimiter(8)}
	for _, tc := range []struct {
		method, path, contentType string
		wantLog                   bool
		wantCode                  string
	}{{"POST", "/v1/chat/completions", "text/plain", true, "unsupported_media_type"}, {"GET", "/v1/chat/completions", "", true, "method_not_allowed"}, {"POST", "/v1/chat/completions?private=PATH_SENTINEL", "application/json", true, "invalid_path"}, {"GET", "/v1/models", "", false, ""}, {"POST", "/v1/models", "", false, ""}, {"POST", "/healthz", "", false, ""}} {
		logs.Reset()
		r := httptest.NewRequest(tc.method, tc.path, strings.NewReader(`{"model":"deepseek","provider":"BODY_SENTINEL"}`))
		r.Host = "127.0.0.1:8787"
		r.Header.Set("Authorization", "Bearer synthetic-token")
		r.Header.Set("Content-Type", tc.contentType)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if !tc.wantLog {
			if logs.Len() != 0 {
				t.Fatal("non-model operation logged as model request", tc.path)
			}
			continue
		}
		var event map[string]any
		if json.Unmarshal(logs.Bytes(), &event) != nil || event["error_code"] != tc.wantCode || event["provider"] != "" || event["request_id"] != "" || event["session"] != "" || event["prompt_tokens"] != nil {
			t.Fatal("edge rejection missing/duplicated/guessed", tc.path, logs.String())
		}
		if strings.Contains(logs.String(), "SENTINEL") || strings.Contains(logs.String(), "synthetic-token") {
			t.Fatal("raw edge value logged")
		}
	}
}

func TestHotLogPostStartUnknownDurationStaysNull(t *testing.T) {
	d, st, q, _ := hotHarness(t, seams{})
	var logs bytes.Buffer
	d.logger = newRequestLogger(&logs)
	request, err := d.validate(hotBody)
	if err != nil {
		t.Fatal(err)
	}
	sel, _, err := d.router.Begin(context.Background(), "deepseek", strings.Repeat("a", 64), request, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	ctx, facts, finish := beginRequestLog(context.Background(), d.logger, "deepseek")
	facts.selectRequest(sel)
	sel.Body = json.RawMessage(`{"stream":null}`)
	d.runFailover(ctx, httptest.NewRecorder(), sel)
	finish()
	hotShutdown(t, q, false)
	var event map[string]any
	if json.Unmarshal(logs.Bytes(), &event) != nil {
		t.Fatal("JSON log")
	}
	if event["duration_ms"] != nil || event["ttft_ms"] != nil || event["upstream_status"] != nil {
		t.Fatal("unknown metrics fabricated", event)
	}
	record, err := st.LoadTurnRequest(context.Background(), sel.RequestID)
	if err != nil || record.DispatchAtMS != nil || record.DurationMS != nil {
		t.Fatal("unknown durable metrics", err)
	}
}
