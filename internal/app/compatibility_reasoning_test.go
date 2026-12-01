package app

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/gateway"
	"sluice/internal/store"
)

// compatibilityReasoningFixture is the same fixed corpus envelope used by
// tests/compatibility, kept in app testdata because only this package can
// compile the unexported serve-time catalog injection that sets a custom
// provider's reasoning field. The request, chunks and preserved_fields are the
// authority; this test asserts the real handler/relay outcome for that case.
type compatibilityReasoningFixture struct {
	ID             string            `json:"id"`
	Request        json.RawMessage   `json:"request"`
	UpstreamStatus int               `json:"upstream_status"`
	UpstreamHeader map[string]string `json:"upstream_headers"`
	Chunks         []string          `json:"chunks"`
	Expect         struct {
		LocalStatus           int               `json:"local_status"`
		UpstreamCalls         int               `json:"upstream_calls"`
		TerminalState         string            `json:"terminal_state"`
		CommitState           string            `json:"commit_state"`
		OrderedSemanticEvents []string          `json:"ordered_semantic_events"`
		PreservedFields       map[string]string `json:"preserved_fields"`
		UsageState            string            `json:"usage_state"`
		ErrorCode             string            `json:"error_code"`
	} `json:"expect"`
}

func loadCompatibilityReasoningFixture(t *testing.T) compatibilityReasoningFixture {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "compatibility-reasoning-mapping.json"))
	if err != nil {
		t.Fatal(err)
	}
	var fixture compatibilityReasoningFixture
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	if fixture.ID != "reasoning-mapping" {
		t.Fatalf("unexpected fixture id %q", fixture.ID)
	}
	return fixture
}

// TestCompatibilityReasoningMapping keeps the mapped-response corpus case while
// staying out of the schema-4 router document: the test compiles the same
// configured.ProviderSpec the catalog would produce with reasoning_field set,
// then runs the real dataHandler, relay, dispatcher, store and completion queue
// against a loopback fake upstream. No production test hook or environment
// override exists.
func TestCompatibilityReasoningMapping(t *testing.T) {
	fixture := loadCompatibilityReasoningFixture(t)
	const (
		modelID = "chat"
		wireID  = "compat-wire-model"
		keyEnv  = "COMPAT_REASONING_MAPPING_SYNTHETIC_KEY"
	)
	t.Setenv(keyEnv, "compat-synthetic-key")
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	t.Setenv("no_proxy", "127.0.0.1,localhost")

	var calls atomic.Int32
	var captureMu sync.Mutex
	var gotAuth, gotPath, gotBody string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		body, _ := io.ReadAll(r.Body)
		captureMu.Lock()
		gotAuth, gotPath, gotBody = r.Header.Get("Authorization"), r.URL.Path, string(body)
		captureMu.Unlock()
		for name, value := range fixture.UpstreamHeader {
			w.Header().Set(name, value)
		}
		w.WriteHeader(fixture.UpstreamStatus)
		for _, chunk := range fixture.Chunks {
			if _, err := io.WriteString(w, chunk); err != nil {
				return
			}
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
		}
	}))
	t.Cleanup(upstream.Close)

	cfg := schema3Config(t, "127.0.0.1:8787", "127.0.0.1:8788",
		configured.EndpointSpec{ID: modelID, Model: modelID},
	)
	runtime := testViewFromProviders(t, cfg, []configured.ProviderSpec{{
		ID:             "compat",
		Name:           "Synthetic Upstream",
		API:            "openai-compatible",
		BaseURL:        upstream.URL + "/v1",
		ReasoningField: "reasoning",
		Models: map[string]configured.ModelSpec{
			modelID: {WireModel: wireID, Limit: configured.Limit{Context: 1_000_000, Output: 384_000}},
		},
	}}, []configured.AccountMetadata{{
		ID:         "compat",
		Provider:   "compat",
		AuthType:   credentials.AuthTypeEnv,
		Credential: credentials.Ref{Kind: credentials.KindEnv, Env: keyEnv},
	}})
	if route, err := runtime.Load().Graph().Route(modelID, "compat"); err != nil || route.ReasoningField != "reasoning" || route.UpstreamModel != wireID {
		t.Fatalf("configured reasoning route = %+v, %v", route, err)
	}

	root := t.TempDir()
	st, err := openFixtureStore(t, filepath.Join(root, "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	q := store.NewCompletionQueue(st)
	t.Cleanup(func() { _ = q.Shutdown(context.Background()); _ = st.Close() })
	d, err := newRoutingDispatcher(cfg, st, q, testSecret(), runtime, seams{
		roundTrip:         http.DefaultTransport,
		resolveCredential: defaultResolver,
		newRequestID:      func() (string, error) { return strings.Repeat("0", 31) + "1", nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	h := &dataHandler{
		runtime:    runtime,
		hostPort:   cfg.Server.DataAddr,
		token:      testDataTokenSentinel,
		dispatcher: d,
		limiter:    gateway.NewLimiter(gateway.MaxConcurrentRequests),
	}

	w := configuredRequest(h, http.MethodPost, "/v1/chat/completions", testDataTokenSentinel, string(fixture.Request))
	if w.Code != fixture.Expect.LocalStatus {
		t.Fatalf("local_status = %d, want %d; body=%q", w.Code, fixture.Expect.LocalStatus, w.Body.String())
	}
	if got := int(calls.Load()); got != fixture.Expect.UpstreamCalls {
		t.Fatalf("upstream_calls = %d, want %d", got, fixture.Expect.UpstreamCalls)
	}
	captureMu.Lock()
	auth, path, upstreamBody := gotAuth, gotPath, gotBody
	captureMu.Unlock()
	if path != "/v1/chat/completions" {
		t.Fatalf("upstream path = %q", path)
	}
	if auth != "Bearer KEY-"+keyEnv {
		t.Fatalf("upstream authorization = %q", auth)
	}
	var upstreamRequest map[string]json.RawMessage
	if err := json.Unmarshal([]byte(upstreamBody), &upstreamRequest); err != nil {
		t.Fatal(err)
	}
	if got := string(upstreamRequest["model"]); got != `"`+wireID+`"` {
		t.Fatalf("upstream model = %s, want %q", got, wireID)
	}

	body := w.Body.String()
	frames := strings.Split(body, "\n\n")
	if len(frames) != 4 || frames[3] != "" {
		t.Fatalf("downstream frames = %#v", frames)
	}
	event0 := reasoningEventData(t, frames[0])
	event1 := reasoningEventData(t, frames[1])
	if frames[2] != "data: [DONE]" {
		t.Fatalf("downstream terminator = %q", frames[2])
	}

	delta0 := reasoningDelta(t, event0)
	if got, want := string(delta0["role"]), `"assistant"`; got != want {
		t.Fatalf("event 0 role = %s, want %s", got, want)
	}
	if _, renamed := delta0["reasoning"]; renamed {
		t.Fatal("configured upstream reasoning field was not renamed")
	}
	for _, field := range []string{"reasoning_content", "reasoning_details", "vendor_extension"} {
		want := fixture.Expect.PreservedFields["downstream_event_0.choices[0].delta."+field]
		if got := string(delta0[field]); got != want {
			t.Fatalf("event 0 delta.%s = %s, want %s", field, got, want)
		}
	}

	delta1 := reasoningDelta(t, event1)
	wantContent := fixture.Expect.PreservedFields["downstream_event_1.choices[0].delta.content"]
	if got := string(delta1["content"]); got != wantContent {
		t.Fatalf("event 1 content = %s, want %s", got, wantContent)
	}
	if got := reasoningChoice(t, event1)["finish_reason"]; string(got) != `"stop"` {
		t.Fatalf("event 1 finish_reason = %s", got)
	}

	hotShutdown(t, q, false)
	record := hotRecord(t, st, 1)
	if record.Status != fixture.Expect.TerminalState || record.CommitState != fixture.Expect.CommitState {
		t.Fatalf("durable outcome = %s/%s, want %s/%s", record.Status, record.CommitState, fixture.Expect.TerminalState, fixture.Expect.CommitState)
	}
	if record.UsageState == nil || *record.UsageState != fixture.Expect.UsageState {
		t.Fatalf("durable usage_state = %v, want %q", record.UsageState, fixture.Expect.UsageState)
	}
	if record.ErrorCode != nil {
		t.Fatalf("durable error_code = %q, want empty", *record.ErrorCode)
	}
	if record.EndpointID != modelID || record.ProviderID != "compat" || record.UpstreamModel != wireID {
		t.Fatalf("durable route = %s/%s/%s", record.EndpointID, record.ProviderID, record.UpstreamModel)
	}
}

func reasoningEventData(t *testing.T, frame string) map[string]json.RawMessage {
	t.Helper()
	const prefix = "data: "
	if !strings.HasPrefix(frame, prefix) {
		t.Fatalf("event frame = %q", frame)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal([]byte(strings.TrimPrefix(frame, prefix)), &top); err != nil {
		t.Fatal(err)
	}
	return top
}

func reasoningChoice(t *testing.T, event map[string]json.RawMessage) map[string]json.RawMessage {
	t.Helper()
	var choices []map[string]json.RawMessage
	if err := json.Unmarshal(event["choices"], &choices); err != nil || len(choices) != 1 {
		t.Fatalf("choices = %s, %v", event["choices"], err)
	}
	return choices[0]
}

func reasoningDelta(t *testing.T, event map[string]json.RawMessage) map[string]json.RawMessage {
	t.Helper()
	var delta map[string]json.RawMessage
	if err := json.Unmarshal(reasoningChoice(t, event)["delta"], &delta); err != nil {
		t.Fatal(err)
	}
	return delta
}
