package integration

// Multi-protocol provider coverage: one account declares Chat and Responses,
// the inbound path selects the frozen wire, and provider-wide concurrency stays
// shared. Every request enters the real Core data listener and every assertion
// reads the fake upstream's actual wire bytes.

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"sluice/internal/control"
	"sluice/internal/credentials"
	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
)

// multiProtocolCore starts a Chat-primary fixture and adds Responses as a
// second declared protocol through the real control PUT path.
func multiProtocolCore(t *testing.T) *protocolCoreFixture {
	t.Helper()
	f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
	f.Configure(t, func(doc *credentials.RouterDocument) {
		for i := range doc.Providers {
			doc.Providers[i].AdditionalProtocols = []protocol.ID{protocol.OpenAIResponses}
		}
	})
	return f
}

func TestMultiProtocolChatAndResponsesRelay(t *testing.T) {
	f := multiProtocolCore(t)

	// A Chat client keeps the declared inbound protocol, so it stays on the
	// Chat wire instead of converting to a preferred alternative.
	setJSONReply(t, f, protocolUpstreamResponse(protocol.OpenAIChat, false, false))
	status, header, raw := f.SendClient(t, protocol.OpenAIChat, false, "multi-chat", protocolTextRequest(protocol.OpenAIChat, false))
	requireClientSuccess(t, status, raw)
	requireJSONMedia(t, header)
	chat := protocolResponseView(t, protocol.OpenAIChat, raw)
	requireText(t, chat.Text, protocolTextFinal)

	// A Responses client is supported through the additional declaration and
	// relays the stateless body on the Responses wire.
	setJSONReply(t, f, protocolUpstreamResponse(protocol.OpenAIResponses, false, false))
	status, header, raw = f.SendClient(t, protocol.OpenAIResponses, false, "multi-responses", protocolTextRequest(protocol.OpenAIResponses, false))
	requireClientSuccess(t, status, raw)
	requireJSONMedia(t, header)
	responses := protocolResponseView(t, protocol.OpenAIResponses, raw)
	requireText(t, responses.Text, protocolTextFinal)

	sends := f.Upstream.Sends()
	if len(sends) != 2 {
		t.Fatalf("sends=%d want=2", len(sends))
	}
	if sends[0].URL != "/v1/chat/completions" {
		t.Fatalf("chat URL=%q", sends[0].URL)
	}
	if sends[1].URL != "/v1/responses" {
		t.Fatalf("responses URL=%q", sends[1].URL)
	}
	chatReq := protocolRequestView(t, protocol.OpenAIChat, sends[0].Body)
	if chatReq.Model != protocolWireModel || chatReq.Stream {
		t.Fatalf("chat target = %+v", chatReq)
	}
	responsesReq := protocolRequestView(t, protocol.OpenAIResponses, sends[1].Body)
	if responsesReq.Model != protocolWireModel || responsesReq.Stream {
		t.Fatalf("responses target = %+v", responsesReq)
	}
	if !strings.Contains(responsesReq.Text, protocolTextUser) || !strings.Contains(responsesReq.System, protocolTextSystem) {
		t.Fatalf("responses body lost source content: %s", sends[1].Body)
	}

	// The request log carries both the inbound and the actual upsteam wire.
	waitForRequestLog(t, f, `"protocol":"openai-chat"`, `"upstream_protocols":["openai-chat"]`)
	waitForRequestLog(t, f, `"protocol":"openai-responses"`, `"upstream_protocols":["openai-responses"]`)

	// The compiled snapshot reports the same declaration.
	status, raw = f.Control(t, "GET", "/api/v3/snapshot", nil)
	if status != http.StatusOK || !strings.Contains(string(raw), `"additional_protocols":["openai-responses"]`) {
		t.Fatalf("snapshot lost the declaration: status=%d %s", status, raw)
	}

	// An unrelated PUT omits the field and preserves the saved declaration.
	f.Configure(t, func(doc *credentials.RouterDocument) {})
	status, raw = f.Control(t, "GET", "/api/v3/config", nil)
	if status != http.StatusOK || !strings.Contains(string(raw), `"additional_protocols":["openai-responses"]`) {
		t.Fatalf("unrelated PUT lost the declaration: status=%d %s", status, raw)
	}

	// An explicit empty array clears it. A later Responses client then
	// converts to the provider's preferred Chat wire instead of relaying raw.
	// RouterProvider carries omitempty, so the test writes the empty array on
	// the raw wire exactly as the control contract requires.
	status, raw = f.Control(t, "GET", "/api/v3/config", nil)
	if status != http.StatusOK {
		t.Fatalf("config GET before clear: %d %s", status, raw)
	}
	var document map[string]any
	if err := json.Unmarshal(raw, &document); err != nil {
		t.Fatalf("config document: %v", err)
	}
	for _, model := range document["models"].([]any) {
		m := model.(map[string]any)
		delete(m, "thinking_levels")
		delete(m, "thinking_known")
	}
	for _, p := range document["providers"].([]any) {
		provider := p.(map[string]any)
		provider["additional_protocols"] = []any{}
		provider["auth"] = map[string]any{"type": "keep"}
		for _, m := range provider["models"].([]any) {
			entry := m.(map[string]any)
			delete(entry, "thinking_levels")
			if limits, ok := entry["limits"]; !ok || limits == nil {
				delete(entry, "limits")
			}
		}
	}
	document["base_revision"] = document["revision"]
	delete(document, "revision")
	delete(document, "presets")
	document["max_concurrent_requests"] = 32
	document["upstream_account_exclusive"] = false
	for key := range document {
		switch key {
		case "router_version", "base_revision", "models", "providers", "links", "max_concurrent_requests", "upstream_account_exclusive", "schedules", "groups":
		default:
			delete(document, key)
		}
	}
	update, err := json.Marshal(document)
	if err != nil {
		t.Fatalf("clear PUT: %v", err)
	}
	status, raw = f.Control(t, "PUT", "/api/v3/config", update)
	if status != http.StatusOK {
		t.Fatalf("clear PUT status=%d body=%s", status, raw)
	}
	status, raw = f.Control(t, "GET", "/api/v3/config", nil)
	if status != http.StatusOK || strings.Contains(string(raw), "additional_protocols") {
		t.Fatalf("explicit clear stayed on the wire: status=%d %s", status, raw)
	}
	setJSONReply(t, f, protocolUpstreamResponse(protocol.OpenAIChat, false, false))
	status, _, raw = f.SendClient(t, protocol.OpenAIResponses, false, "multi-cleared", protocolTextRequest(protocol.OpenAIResponses, false))
	requireClientSuccess(t, status, raw)
	cleared := protocolResponseView(t, protocol.OpenAIResponses, raw)
	requireText(t, cleared.Text, protocolTextFinal)
	after := f.Upstream.Sends()
	if len(after) != 3 || after[2].URL != "/v1/chat/completions" {
		t.Fatalf("cleared Responses fell back wrong: %+v", after)
	}
}

func TestMultiProtocolResponsesOnlyRoutesAheadOfInbound(t *testing.T) {
	f := multiProtocolCore(t)
	required := true
	f.Configure(t, func(doc *credentials.RouterDocument) {
		for i := range doc.Providers {
			// Distinct loopback path prefixes make the actual target visible in
			// the fake's recorded URL.
			doc.Providers[i].BaseURL = protocolBaseURL(protocol.OpenAIChat, f.Upstream.URL+"/"+doc.Providers[i].ID)
			doc.Providers[i].Models[0].ResponsesOnly = nil
			if doc.Providers[i].ID == "target" {
				doc.Providers[i].Models[0].ResponsesOnly = &required
			}
		}
		// The first candidate requires Responses even for a Chat client; the
		// sibling backup still carries the declared inbound Chat wire after a
		// fallback-eligible rejection.
		doc.Links[0].Route = []routepolicy.Card{{Provider: "target"}, {Provider: "backup"}}
		doc.Links[0].Attempts = 2
	})
	f.Upstream.SetReply(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/responses") {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"message":"synthetic target unavailable"}}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(protocolUpstreamResponse(protocol.OpenAIChat, false, false))
	})

	status, header, raw := f.SendClient(t, protocol.OpenAIChat, false, "responses-only", protocolTextRequest(protocol.OpenAIChat, false))
	requireClientSuccess(t, status, raw)
	requireJSONMedia(t, header)
	chat := protocolResponseView(t, protocol.OpenAIChat, raw)
	requireText(t, chat.Text, protocolTextFinal)

	sends := f.Upstream.Sends()
	if len(sends) != 2 {
		t.Fatalf("sends=%d want=2: %+v", len(sends), sends)
	}
	if !strings.HasSuffix(sends[0].URL, "/target/v1/responses") {
		t.Fatalf("responses_only target URL=%q", sends[0].URL)
	}
	if !strings.HasSuffix(sends[1].URL, "/backup/v1/chat/completions") {
		t.Fatalf("sibling chat URL=%q", sends[1].URL)
	}

	status, raw = f.Control(t, "GET", "/api/v3/config", nil)
	if status != http.StatusOK || strings.Count(string(raw), `"responses_only":true`) != 1 {
		t.Fatalf("config responses_only projection: status=%d %s", status, raw)
	}
	status, raw = f.Control(t, "GET", "/api/v3/snapshot", nil)
	if status != http.StatusOK || strings.Count(string(raw), `"responses_only":true`) != 1 {
		t.Fatalf("snapshot responses_only projection: status=%d %s", status, raw)
	}
}

func TestMultiProtocolResponsesOnlyRejectedWithoutDeclaredResponses(t *testing.T) {
	f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
	status, raw := f.Control(t, "GET", "/api/v3/config", nil)
	if status != http.StatusOK {
		t.Fatalf("config GET status=%d body=%s", status, raw)
	}
	var published control.ConfigDocument
	if err := json.Unmarshal(raw, &published); err != nil {
		t.Fatalf("config document: %v", err)
	}
	f.mu.Lock()
	blob, err := json.Marshal(f.doc)
	f.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	var next credentials.RouterDocument
	if err := json.Unmarshal(blob, &next); err != nil {
		t.Fatal(err)
	}
	required := true
	next.Providers[0].Models[0].ResponsesOnly = &required
	update, err := json.Marshal(control.ConfigUpdate{
		RouterVersion: credentials.RouterVersionCurrent,
		BaseRevision:  published.Revision,
		Models:        next.Models,
		Providers:     next.Providers,
		Links:         next.Links,
	})
	if err != nil {
		t.Fatal(err)
	}
	status, raw = f.Control(t, "PUT", "/api/v3/config", update)
	if status != http.StatusBadRequest || !strings.Contains(string(raw), "responses_only") {
		t.Fatalf("invalid responses_only status=%d body=%s", status, raw)
	}
	status, raw = f.Control(t, "GET", "/api/v3/config", nil)
	if status != http.StatusOK || strings.Contains(string(raw), "responses_only") {
		t.Fatalf("rejected responses_only persisted: status=%d %s", status, raw)
	}
}

// waitForRequestLog polls the Core stderr for one request line that carries
// every supplied fragment.
func waitForRequestLog(t *testing.T, f *protocolCoreFixture, fragments ...string) {
	t.Helper()
	deadline := time.Now().Add(waitBudget(3 * time.Second))
	for time.Now().Before(deadline) {
		line := f.stderr.String()
		matched := true
		for _, fragment := range fragments {
			if !strings.Contains(line, fragment) {
				matched = false
				break
			}
		}
		if matched {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("request log missing %v: %s", fragments, f.stderr.String())
}

func TestMultiProtocolSharedProviderConcurrency(t *testing.T) {
	f := multiProtocolCore(t)
	// Publish the provider limit through the private document and restart, so
	// the startup capacity projection is the one this assertion observes.
	f.Stop()
	path := filepath.Join(f.StateDir, "router.json")
	doc, err := credentials.ReadRouter(path)
	if err != nil {
		t.Fatal(err)
	}
	one := 1
	for i := range doc.Providers {
		if doc.Providers[i].ID == "target" {
			doc.Providers[i].Limits = &credentials.RouterLimits{Concurrency: &one}
		}
	}
	// One provider only: a full account has no alternative target, so the
	// second protocol must wait on the same shared provider limit.
	doc.Links[0].Route = []routepolicy.Card{{Provider: "target"}}
	doc.Links[0].Attempts = 1
	if _, err := credentials.WriteRouter(path, doc); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.doc = doc
	f.mu.Unlock()
	f.start(t)

	release := make(chan struct{})
	var releaseOnce sync.Once
	open := func() { releaseOnce.Do(func() { close(release) }) }
	defer open()
	started := make(chan struct{}, 2)
	f.Upstream.SetReply(func(w http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		<-release
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		if strings.HasSuffix(r.URL.Path, "/responses") {
			_, _ = w.Write(protocolUpstreamResponse(protocol.OpenAIResponses, false, false))
			return
		}
		_, _ = w.Write(protocolUpstreamResponse(protocol.OpenAIChat, false, false))
	})

	type result struct {
		status int
		raw    []byte
	}
	firstDone := make(chan result, 1)
	go func() {
		status, _, raw := f.SendClient(t, protocol.OpenAIChat, false, "multi-concurrency-chat", protocolTextRequest(protocol.OpenAIChat, false))
		firstDone <- result{status, raw}
	}()
	select {
	case <-started:
	case <-time.After(waitBudget(5 * time.Second)):
		t.Fatal("first send never reached the upstream")
	}

	secondDone := make(chan result, 1)
	go func() {
		status, _, raw := f.SendClient(t, protocol.OpenAIResponses, false, "multi-concurrency-responses", protocolTextRequest(protocol.OpenAIResponses, false))
		secondDone <- result{status, raw}
	}()
	// The provider-wide limit is one: the Responses request must queue rather
	// than reach the upstream while Chat is in flight.
	time.Sleep(300 * time.Millisecond)
	if sends := f.Upstream.Sends(); len(sends) != 1 {
		t.Fatalf("second request bypassed provider concurrency: %d sends", len(sends))
	}

	open()
	for _, done := range []chan result{firstDone, secondDone} {
		select {
		case got := <-done:
			if got.status < 200 || got.status >= 300 {
				t.Fatalf("status=%d body=%s", got.status, got.raw)
			}
		case <-time.After(waitBudget(10 * time.Second)):
			t.Fatal("request did not finish after capacity was released")
		}
	}
	if sends := f.Upstream.Sends(); len(sends) != 2 {
		t.Fatalf("sends=%d want=2", len(sends))
	}
}

// TestMultiProtocolSingleProtocolCompatibilitySnapshot proves a provider
// without the new field keeps the exact old control and snapshot shape.
func TestMultiProtocolSingleProtocolCompatibilitySnapshot(t *testing.T) {
	f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
	status, raw := f.Control(t, "GET", "/api/v3/config", nil)
	if status != http.StatusOK {
		t.Fatalf("config GET status=%d body=%s", status, raw)
	}
	if strings.Contains(string(raw), "additional_protocols") || strings.Contains(string(raw), "responses_only") {
		t.Fatalf("single-protocol config invented a multi-protocol field: %s", raw)
	}
	status, raw = f.Control(t, "GET", "/api/v3/snapshot", nil)
	if status != http.StatusOK {
		t.Fatalf("snapshot status=%d body=%s", status, raw)
	}
	if strings.Contains(string(raw), "additional_protocols") || strings.Contains(string(raw), "responses_only") {
		t.Fatalf("single-protocol snapshot invented a multi-protocol field: %s", raw)
	}
}
