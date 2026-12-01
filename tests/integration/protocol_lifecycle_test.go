package integration

// T25 real-Core lifecycle acceptance. The fixture is the frozen T23 harness:
// every request enters the production data listener, is admitted by the real
// router, masked/prepared, relayed to the owned loopback fake and finalized by
// the real metadata store. The tests below use channel handshakes for ordering
// and count actual upstream sends rather than inferring dispatch from client
// status.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sluice/internal/control"
	"sluice/internal/credentials"
	"sluice/internal/platform"
	"sluice/internal/privacy/journal"
	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
	"sluice/internal/store"
)

func TestProtocolCoreLifecycleFallback(t *testing.T) {
	t.Run("lifecycle", func(t *testing.T) {
		t.Run("cancel_before_first_frame", testProtocolLifecycleCancelBeforeFirstFrame)
		t.Run("cancel_after_commit", testProtocolLifecycleCancelAfterCommit)
		t.Run("truncated_stream_after_commit", testProtocolLifecycleTruncatedStream)
		t.Run("stream_error_after_commit", testProtocolLifecycleStreamError)
		t.Run("drain_finishes_inflight", testProtocolLifecycleDrain)
		t.Run("http200_native_error_no_replay", testProtocolLifecycleHTTP200NativeError)
		t.Run("restart_metadata_no_replay", testProtocolLifecycleRestartMetadata)
		t.Run("restart_interrupted_no_replay", testProtocolLifecycleRestartInterrupted)
		t.Run("privacy_journal_single_fact", testProtocolLifecyclePrivacyJournal)
		t.Run("health_recovery_requires_delivery", testProtocolLifecycleHealthRecovery)
		t.Run("pin_only_later_turn", testProtocolLifecyclePin)
	})
	t.Run("fallback", func(t *testing.T) {
		testProtocolFallback(t)
	})
}

// ---------------------------------------------------------------------------
// Shared T25 helpers. Names stay T25-specific so the concurrently written T24
// and T26 files cannot collide with them.
// ---------------------------------------------------------------------------

func protocolLifecycleJSONReply(status int, body []byte) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write(body)
	}
}

func protocolLifecycleSuccessReply(out protocol.ID, text string) func(http.ResponseWriter, *http.Request) {
	body := protocolUpstreamResponseText(out, false, false, text)
	return protocolLifecycleJSONReply(http.StatusOK, body)
}

// protocolLifecycleRoute replaces the fixture's providers and route with the
// requested provider order. Every provider uses a distinct loopback path prefix
// so the actual target is visible in the fake's recorded URL without reading
// credentials.
func protocolLifecycleRoute(t testing.TB, f *protocolCoreFixture, attempts int, ids ...string) {
	t.Helper()
	f.Configure(t, func(doc *credentials.RouterDocument) {
		if len(ids) == 0 {
			t.Fatal("protocol lifecycle route requires a provider")
		}
		target := doc.Providers[0]
		out := target.Protocol
		providers := make([]credentials.RouterProvider, 0, len(ids))
		for _, id := range ids {
			provider := target
			provider.ID = id
			provider.Name = "Synthetic " + id
			provider.BaseURL = protocolBaseURL(out, f.Upstream.URL+"/"+id)
			provider.Models = append([]credentials.RouterProviderModel(nil), target.Models...)
			providers = append(providers, provider)
		}
		doc.Providers = providers
		doc.Links[0].Route = make([]routepolicy.Card, len(ids))
		for i, id := range ids {
			doc.Links[0].Route[i] = routepolicy.Card{Provider: id}
		}
		doc.Links[0].Providers = nil
		doc.Links[0].Failover = nil
		doc.Links[0].Attempts = attempts
	})
}

// protocolLifecycleProviderForURL maps one recorded send back to the provider
// path prefix installed by protocolLifecycleRoute.
func protocolLifecycleProviderForURL(t testing.TB, ids []string, rawURL string) string {
	t.Helper()
	for _, id := range ids {
		if strings.HasPrefix(rawURL, "/"+id+"/") {
			return id
		}
	}
	t.Fatalf("upstream URL %q does not name a configured provider", rawURL)
	return ""
}

func protocolLifecycleSenders(t testing.TB, f *protocolCoreFixture, ids []string) []string {
	t.Helper()
	sends := f.Upstream.Sends()
	out := make([]string, len(sends))
	for i, send := range sends {
		out[i] = protocolLifecycleProviderForURL(t, ids, send.URL)
	}
	return out
}

// protocolLifecycleWaitHistory polls only for asynchronously committed
// completion metadata. It never assumes dispatch order from status.
func protocolLifecycleWaitHistory(t testing.TB, f *protocolCoreFixture, endpoint string, want int) []control.RoutingRequest {
	t.Helper()
	query, err := json.Marshal(control.HistoryQuery{Endpoint: endpoint, Limit: 32})
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(waitBudget(5 * time.Second))
	for {
		status, raw := f.Control(t, "POST", control.HistoryQueryPath, query)
		if status != http.StatusOK {
			t.Fatalf("history query status=%d body=%s", status, raw)
		}
		var page control.HistoryPage
		if err := json.Unmarshal(raw, &page); err != nil {
			t.Fatalf("history page: %v %s", err, raw)
		}
		ready := len(page.Items) >= want
		for i := 0; ready && i < want; i++ {
			ready = page.Items[i].Status != "inflight"
		}
		if ready {
			return page.Items
		}
		if time.Now().After(deadline) {
			t.Fatalf("history retained %d requests, want %d terminal rows", len(page.Items), want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func protocolLifecycleDetail(t testing.TB, f *protocolCoreFixture, id string) control.HistoryDetail {
	t.Helper()
	status, raw := f.Control(t, "GET", "/api/v3/history/requests/"+id, nil)
	if status != http.StatusOK {
		t.Fatalf("history detail status=%d body=%s", status, raw)
	}
	var detail control.HistoryDetail
	if err := json.Unmarshal(raw, &detail); err != nil {
		t.Fatalf("history detail: %v %s", err, raw)
	}
	return detail
}

func protocolLifecycleLatest(t testing.TB, f *protocolCoreFixture, endpoint string, want int) (control.RoutingRequest, control.HistoryDetail) {
	t.Helper()
	items := protocolLifecycleWaitHistory(t, f, endpoint, want)
	return items[0], protocolLifecycleDetail(t, f, items[0].RequestID)
}

func protocolLifecycleRequest(in protocol.ID, model, role string, stream bool) []byte {
	switch in {
	case protocol.OpenAIChat:
		return wireJSON(map[string]any{
			"model": model, "stream": stream, "max_tokens": 128,
			"messages": []any{map[string]any{"role": role, "content": "T25_LIFECYCLE_PRIVATE_" + role}},
		})
	}
	return protocolTextRequest(in, stream)
}

func protocolLifecycleHealth(t testing.TB, f *protocolCoreFixture, provider string) control.ProviderHealth {
	t.Helper()
	status, raw := f.Control(t, "GET", "/api/v3/providers/"+provider+"/health", nil)
	if status != http.StatusOK {
		t.Fatalf("provider %s health status=%d body=%s", provider, status, raw)
	}
	var report control.ProviderHealth
	if err := json.Unmarshal(raw, &report); err != nil {
		t.Fatalf("provider %s health: %v %s", provider, err, raw)
	}
	return report
}

func protocolLifecycleHealthModel(report control.ProviderHealth, model string) (string, bool) {
	for _, observation := range report.Observations {
		if observation.Model == model {
			return observation.State, true
		}
	}
	return "", false
}

// ---------------------------------------------------------------------------
// Lifecycle cases
// ---------------------------------------------------------------------------

func testProtocolLifecycleCancelBeforeFirstFrame(t *testing.T) {
	f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
	protocolLifecycleRoute(t, f, 2, "target", "backup")

	started := make(chan struct{}, 1)
	upstreamDone := make(chan struct{})
	f.Upstream.SetReply(func(_ http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		<-r.Context().Done()
		close(upstreamDone)
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+f.DataAddr+protocolRoutes(protocol.OpenAIChat, false), bytes.NewReader(protocolTextRequest(protocol.OpenAIChat, false)))
	if err != nil {
		t.Fatal(err)
	}
	for name, values := range protocolHeaders(protocol.OpenAIChat, "T25-CANCEL-BEFORE") {
		for _, value := range values {
			req.Header.Add(name, value)
		}
	}
	done := make(chan error, 1)
	go func() {
		resp, err := f.Client.Do(req)
		if resp != nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}
		done <- err
	}()

	select {
	case <-started:
	case <-time.After(waitBudget(5 * time.Second)):
		t.Fatal("fake upstream never received the admitted request")
	}
	cancel()
	if err := <-done; err == nil {
		t.Fatal("cancelled client request reported success")
	}
	select {
	case <-upstreamDone:
	case <-time.After(waitBudget(5 * time.Second)):
		t.Fatal("cancellation did not reach the upstream request context")
	}

	item, detail := protocolLifecycleLatest(t, f, protocolRouteID, 1)
	if item.Status != "cancelled" || item.AttemptCount != 1 || item.CommitState != "no" {
		t.Fatalf("cancelled request projection=%+v", item)
	}
	if len(detail.Attempts) != 1 {
		t.Fatalf("cancelled attempt rows=%+v", detail.Attempts)
	}
	attempt := detail.Attempts[0]
	if attempt.Provider != "target" || attempt.Status != "cancelled" || attempt.CommitState != "no" ||
		attempt.DispatchStarted == nil || !*attempt.DispatchStarted || attempt.UpstreamStatus != nil {
		t.Fatalf("cancelled attempt facts=%+v", attempt)
	}
	if got := protocolLifecycleSenders(t, f, []string{"target", "backup"}); len(got) != 1 || got[0] != "target" {
		t.Fatalf("cancel fell back or replayed: %v", got)
	}
}

func testProtocolLifecycleCancelAfterCommit(t *testing.T) {
	f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
	protocolLifecycleRoute(t, f, 2, "target", "backup")

	started := make(chan struct{}, 1)
	upstreamDone := make(chan struct{})
	const frame = `data: {"id":"chatcmpl-t25","object":"chat.completion.chunk","created":1,"model":"wire-large","choices":[{"index":0,"delta":{"content":"committed"},"finish_reason":null}]}` + "\n\n"
	f.Upstream.SetReply(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, frame)
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		started <- struct{}{}
		<-r.Context().Done()
		close(upstreamDone)
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+f.DataAddr+protocolRoutes(protocol.OpenAIChat, true), bytes.NewReader(protocolTextRequest(protocol.OpenAIChat, true)))
	if err != nil {
		t.Fatal(err)
	}
	for name, values := range protocolHeaders(protocol.OpenAIChat, "T25-CANCEL-AFTER") {
		for _, value := range values {
			req.Header.Add(name, value)
		}
	}
	resp, err := f.Client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(waitBudget(5 * time.Second)):
		_ = resp.Body.Close()
		t.Fatal("committed stream frame was not sent")
	}
	reader := bufio.NewReader(resp.Body)
	for {
		line, readErr := reader.ReadString('\n')
		if readErr != nil {
			_ = resp.Body.Close()
			t.Fatalf("read committed frame: %v", readErr)
		}
		if strings.Contains(line, "committed") {
			break
		}
	}
	cancel()
	_ = resp.Body.Close()
	select {
	case <-upstreamDone:
	case <-time.After(waitBudget(5 * time.Second)):
		t.Fatal("client cancellation did not cancel the committed upstream read")
	}

	item, detail := protocolLifecycleLatest(t, f, protocolRouteID, 1)
	if item.Status == "completed" || item.CommitState != "yes" || item.AttemptCount != 1 {
		t.Fatalf("after-commit cancellation projection=%+v", item)
	}
	if len(detail.Attempts) != 1 {
		t.Fatalf("after-commit attempt rows=%+v", detail.Attempts)
	}
	attempt := detail.Attempts[0]
	if attempt.Provider != "target" || attempt.CommitState != "yes" || attempt.Status != "cancelled" ||
		attempt.UpstreamStatus == nil || *attempt.UpstreamStatus != http.StatusOK {
		t.Fatalf("after-commit attempt facts=%+v", attempt)
	}
	if got := protocolLifecycleSenders(t, f, []string{"target", "backup"}); len(got) != 1 || got[0] != "target" {
		t.Fatalf("committed cancellation replayed or fell back: %v", got)
	}
}

func testProtocolLifecycleTruncatedStream(t *testing.T) {
	f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIResponses)
	protocolLifecycleRoute(t, f, 2, "target", "backup")

	full := protocolUpstreamResponse(protocol.OpenAIResponses, false, true)
	marker := []byte("event: response.output_text.delta")
	start := bytes.Index(full, marker)
	if start < 0 {
		t.Fatal("fixture has no semantic Responses delta")
	}
	end := bytes.Index(full[start:], []byte("\n\n"))
	if end < 0 {
		t.Fatal("fixture delta is unterminated")
	}
	truncated := full[:start+end+2]
	f.Upstream.SetReply(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(truncated)
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
	})

	status, _, raw, readErr := f.DoRaw(t, f.DataAddr, "POST", protocolRoutes(protocol.OpenAIChat, true), protocolHeaders(protocol.OpenAIChat, "T25-TRUNCATED"), protocolTextRequest(protocol.OpenAIChat, true))
	if status != http.StatusOK {
		t.Fatalf("committed truncated stream status=%d body=%s err=%v", status, raw, readErr)
	}
	if bytes.Contains(raw, []byte("[DONE]")) {
		t.Fatalf("truncated upstream produced a successful terminal: %s", raw)
	}
	item, detail := protocolLifecycleLatest(t, f, protocolRouteID, 1)
	if item.AttemptCount != 1 || item.Status != "failed" || item.CommitState != "yes" {
		t.Fatalf("truncated stream projection=%+v", item)
	}
	if len(detail.Attempts) != 1 {
		t.Fatalf("truncated stream attempts=%+v", detail.Attempts)
	}
	attempt := detail.Attempts[0]
	if attempt.Provider != "target" || attempt.Status != "failed" || attempt.CommitState != "yes" ||
		attempt.UpstreamStatus == nil || *attempt.UpstreamStatus != http.StatusOK ||
		attempt.ErrorCode == nil || *attempt.ErrorCode != "stream_truncated" {
		t.Fatalf("truncated stream facts=%+v", attempt)
	}
	if got := protocolLifecycleSenders(t, f, []string{"target", "backup"}); len(got) != 1 || got[0] != "target" {
		t.Fatalf("truncated stream fell back: %v", got)
	}
}

func testProtocolLifecycleStreamError(t *testing.T) {
	f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIResponses)
	protocolLifecycleRoute(t, f, 2, "target", "backup")
	full := protocolUpstreamResponse(protocol.OpenAIResponses, false, true)
	marker := []byte("event: response.output_text.delta")
	start := bytes.Index(full, marker)
	if start < 0 {
		t.Fatal("fixture has no semantic Responses delta")
	}
	end := bytes.Index(full[start:], []byte("\n\n"))
	if end < 0 {
		t.Fatal("fixture delta is unterminated")
	}
	prefix := full[:start+end+2]
	const upstreamError = "event: error\n" +
		`data: {"type":"error","sequence_number":2,"code":"server_error","message":"T25_STREAM_PRIVATE"}` + "\n\n"
	sendError := make(chan struct{})
	f.Upstream.SetReply(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(prefix)
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		<-sendError
		_, _ = io.WriteString(w, upstreamError)
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
	})
	req, err := http.NewRequest(http.MethodPost, "http://"+f.DataAddr+protocolRoutes(protocol.OpenAIChat, true), bytes.NewReader(protocolTextRequest(protocol.OpenAIChat, true)))
	if err != nil {
		t.Fatal(err)
	}
	for name, values := range protocolHeaders(protocol.OpenAIChat, "T25-STREAM-ERROR") {
		for _, value := range values {
			req.Header.Add(name, value)
		}
	}
	resp, err := f.Client.Do(req)
	if err != nil {
		close(sendError)
		t.Fatal(err)
	}
	reader := bufio.NewReader(resp.Body)
	committed := false
	var raw bytes.Buffer
	for !committed {
		line, readErr := reader.ReadString('\n')
		raw.WriteString(line)
		if readErr != nil {
			_ = resp.Body.Close()
			close(sendError)
			t.Fatalf("read committed prefix: %v", readErr)
		}
		committed = strings.Contains(line, "matrix ")
	}
	close(sendError)
	rest, _ := io.ReadAll(reader)
	raw.Write(rest)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || bytes.Contains(raw.Bytes(), []byte("[DONE]")) || bytes.Contains(raw.Bytes(), []byte("T25_STREAM_PRIVATE")) {
		t.Fatalf("stream error produced a success terminal or leaked payload: status=%d body=%s", resp.StatusCode, raw.Bytes())
	}
	item, detail := protocolLifecycleLatest(t, f, protocolRouteID, 1)
	if item.AttemptCount != 1 || item.Status != "failed" || item.CommitState != "yes" {
		t.Fatalf("stream error projection=%+v", item)
	}
	if len(detail.Attempts) != 1 {
		t.Fatalf("stream error attempts=%+v", detail.Attempts)
	}
	attempt := detail.Attempts[0]
	if attempt.Provider != "target" || attempt.Status != "failed" || attempt.CommitState != "yes" ||
		attempt.UpstreamStatus == nil || *attempt.UpstreamStatus != http.StatusOK ||
		attempt.ErrorCode == nil || *attempt.ErrorCode != "stream_failed" {
		t.Fatalf("stream error facts=%+v", attempt)
	}
	if got := protocolLifecycleSenders(t, f, []string{"target", "backup"}); !sameStrings(got, []string{"target"}) {
		t.Fatalf("stream error fell back: %v", got)
	}
}

func testProtocolLifecycleDrain(t *testing.T) {
	f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
	protocolLifecycleRoute(t, f, 2, "target", "backup")

	started := make(chan struct{}, 1)
	release := make(chan struct{})
	const (
		frame = `data: {"id":"chatcmpl-t25","object":"chat.completion.chunk","created":1,"model":"wire-large","choices":[{"index":0,"delta":{"content":"drain "},"finish_reason":null}]}` + "\n\n"
		done  = "data: [DONE]\n\n"
	)
	f.Upstream.SetReply(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, frame)
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		started <- struct{}{}
		<-release
		_, _ = io.WriteString(w, done)
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
	})

	type result struct {
		status int
		raw    []byte
		err    error
	}
	first := make(chan result, 1)
	go func() {
		status, _, raw, err := f.DoRaw(t, f.DataAddr, "POST", protocolRoutes(protocol.OpenAIChat, true), protocolHeaders(protocol.OpenAIChat, "T25-DRAIN"), protocolTextRequest(protocol.OpenAIChat, true))
		first <- result{status, raw, err}
	}()
	select {
	case <-started:
	case <-time.After(waitBudget(5 * time.Second)):
		t.Fatal("drain fixture never reached the fake upstream")
	}

	status, raw := f.Control(t, "POST", "/api/v3/core/shutdown", nil)
	var shutdown control.ShutdownResult
	if status != http.StatusAccepted || json.Unmarshal(raw, &shutdown) != nil || shutdown.State != "draining" || shutdown.Inflight < 1 {
		t.Fatalf("shutdown receipt status=%d body=%s", status, raw)
	}
	if got := protocolLifecycleSenders(t, f, []string{"target", "backup"}); len(got) != 1 || got[0] != "target" {
		t.Fatalf("drain admission replayed before release: %v", got)
	}
	close(release)
	select {
	case got := <-first:
		if got.err != nil || got.status != http.StatusOK || !bytes.Contains(got.raw, []byte("drain ")) || !bytes.Contains(got.raw, []byte("[DONE]")) {
			t.Fatalf("drain did not finish the admitted request: status=%d err=%v body=%s", got.status, got.err, got.raw)
		}
	case <-time.After(waitBudget(10 * time.Second)):
		t.Fatal("draining Core did not finish the admitted request")
	}
	if got := protocolLifecycleSenders(t, f, []string{"target", "backup"}); len(got) != 1 || got[0] != "target" {
		t.Fatalf("drain replayed or fell back: %v", got)
	}
	f.Stop()
}

func testProtocolLifecycleHTTP200NativeError(t *testing.T) {
	bodies := [][]byte{
		[]byte(`{"type":"error","sequence_number":0,"code":"server_error","message":"T25_NATIVE_PRIVATE"}`),
		[]byte(`{"type":"response.failed","response":{"id":"resp_failed","status":"failed","error":{"code":"server_error","message":"T25_NATIVE_PRIVATE"}}}`),
	}
	for i, body := range bodies {
		t.Run(fmt.Sprintf("body-%d", i), func(t *testing.T) {
			// A verified native error now has its finite health penalty, so a
			// later request could legitimately choose another provider. Each
			// body gets a fresh Core to keep this case about no replay inside
			// the request that saw the HTTP 200 error.
			f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIResponses)
			protocolLifecycleRoute(t, f, 2, "target", "backup")
			f.Upstream.SetReply(protocolLifecycleJSONReply(http.StatusOK, body))
			status, _, raw := f.SendClient(t, protocol.OpenAIChat, false, fmt.Sprintf("T25-HTTP200-%d", i), protocolTextRequest(protocol.OpenAIChat, false))
			if status != http.StatusBadGateway {
				t.Fatalf("HTTP 200 native failure %d client status=%d body=%s", i, status, raw)
			}
			if bytes.Contains(raw, []byte("T25_NATIVE_PRIVATE")) || bytes.Contains(raw, []byte("response.completed")) {
				t.Fatalf("HTTP 200 native failure %d leaked payload or success terminal: %s", i, raw)
			}
			item, detail := protocolLifecycleLatest(t, f, protocolRouteID, 1)
			if item.AttemptCount != 1 || item.Status != "failed" ||
				item.UpstreamStatus == nil || *item.UpstreamStatus != http.StatusOK {
				t.Fatalf("HTTP 200 native failure %d projection=%+v", i, item)
			}
			if len(detail.Attempts) != 1 {
				t.Fatalf("HTTP 200 native failure %d attempts=%+v", i, detail.Attempts)
			}
			attempt := detail.Attempts[0]
			if attempt.Provider != "target" || attempt.Status != "failed" || attempt.UpstreamStatus == nil ||
				*attempt.UpstreamStatus != http.StatusOK || attempt.DispatchStarted == nil || !*attempt.DispatchStarted {
				t.Fatalf("HTTP 200 native failure %d attempt facts=%+v", i, attempt)
			}
			if attempt.ErrorCode == nil || *attempt.ErrorCode != "upstream_protocol_mismatch" {
				t.Fatalf("HTTP 200 native failure %d code=%v", i, attempt.ErrorCode)
			}
			if got := protocolLifecycleSenders(t, f, []string{"target", "backup"}); !sameStrings(got, []string{"target"}) {
				t.Fatalf("HTTP 200 native failure %d fell back: %v", i, got)
			}
		})
	}
}

func testProtocolLifecycleRestartMetadata(t *testing.T) {
	f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
	protocolLifecycleRoute(t, f, 2, "target", "backup")
	f.Upstream.SetReply(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/target/") {
			protocolLifecycleJSONReply(http.StatusServiceUnavailable, []byte(`{"error":"T25_RESTART_PRIVATE"}`))(w, r)
			return
		}
		protocolLifecycleSuccessReply(protocol.OpenAIChat, "restart backup")(w, r)
	})
	status, _, raw := f.SendClient(t, protocol.OpenAIChat, false, "T25-RESTART", protocolLifecycleRequest(protocol.OpenAIChat, protocolRouteID, "user", false))
	if status != http.StatusOK {
		t.Fatalf("initial fallback status=%d body=%s", status, raw)
	}
	item, detail := protocolLifecycleLatest(t, f, protocolRouteID, 1)
	if len(detail.Attempts) != 2 {
		t.Fatalf("initial fallback attempts=%+v", detail.Attempts)
	}
	before := len(f.Upstream.Sends())
	f.Stop()
	f.Restart(t)
	if after := len(f.Upstream.Sends()); after != before {
		t.Fatalf("restart replayed upstream sends: %d -> %d", before, after)
	}
	persisted := protocolLifecycleDetail(t, f, item.RequestID)
	if persisted.Request.Status != "completed" || len(persisted.Attempts) != 2 ||
		persisted.Attempts[0].Provider != "target" || persisted.Attempts[1].Provider != "backup" {
		t.Fatalf("restart metadata=%+v", persisted)
	}
	// The successful backup binding is metadata, restored without a network
	// replay; the next real turn alone reaches the upstream.
	f.Upstream.SetReply(protocolLifecycleSuccessReply(protocol.OpenAIChat, "restart continuation"))
	status, _, raw = f.SendClient(t, protocol.OpenAIChat, false, "T25-RESTART", protocolLifecycleRequest(protocol.OpenAIChat, protocolRouteID, "assistant", false))
	if status != http.StatusOK {
		t.Fatalf("post-restart continuation status=%d body=%s", status, raw)
	}
	after := protocolLifecycleSenders(t, f, []string{"target", "backup"})
	if len(after) != before+1 || after[len(after)-1] != "backup" {
		t.Fatalf("post-restart replay or lost binding: %v", after)
	}
}

func testProtocolLifecycleRestartInterrupted(t *testing.T) {
	f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
	protocolLifecycleRoute(t, f, 2, "target", "backup")
	status, raw := f.Control(t, "GET", "/api/v3/config", nil)
	var published control.ConfigDocument
	if status != http.StatusOK || json.Unmarshal(raw, &published) != nil || published.Revision == "" {
		t.Fatalf("config GET status=%d body=%s", status, raw)
	}
	f.Stop()

	st, err := store.Open(filepath.Join(f.StateDir, platform.DatabaseName))
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().UnixMilli()
	id := strings.Repeat("e", 32)
	in := store.TurnStartInput{
		RequestID: id,
		Binding: store.TurnBinding{
			SessionHash: strings.Repeat("d", 64), EndpointID: protocolRouteID, ProviderID: "target",
			ModelID: protocolPublicModel, CreatedAtMS: at, LastActivityAtMS: at,
		},
		UpstreamModel: protocolWireModel, ConfigRevision: published.Revision,
		TurnKind: "new_turn", Decision: "new_session", SelectionGeneration: 1, StartedAtMS: at,
	}
	if err := st.StartTurn(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	if err := st.StartAttempt(context.Background(), store.AttemptStart{
		RequestID: id, Number: 1, ProviderID: "target", ModelID: protocolPublicModel,
		UpstreamModel: protocolWireModel, ConfigRevision: published.Revision,
		Reason: "initial", StartedAtMS: at,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	f.Restart(t)
	if sends := f.Upstream.Sends(); len(sends) != 0 {
		t.Fatalf("interrupted recovery replayed upstream: %+v", sends)
	}
	detail := protocolLifecycleDetail(t, f, id)
	if detail.Request.Status != "interrupted" || len(detail.Attempts) != 1 ||
		detail.Attempts[0].Status != "interrupted" || detail.Attempts[0].FinishedAtMS != nil ||
		detail.Attempts[0].CommitState != "unknown" || len(detail.Skips) != 0 {
		t.Fatalf("interrupted recovery invented outcome: %+v", detail)
	}
}

func testProtocolLifecyclePrivacyJournal(t *testing.T) {
	f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
	protocolLifecycleRoute(t, f, 2, "target", "backup")
	protocolEnablePrivacy(t, f, nil)
	const secret = protocolPrivacySecretA
	f.Upstream.SetReply(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/target/") {
			protocolLifecycleJSONReply(http.StatusServiceUnavailable, []byte(`{"error":"T25_PRIVACY_FAILURE"}`))(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		placeholder := protocolPlaceholderValue(body)
		protocolLifecycleJSONReply(http.StatusOK, protocolFallbackChatResponse("journal "+placeholder))(w, r)
	})
	body := wireJSON(map[string]any{
		"model": protocolRouteID, "stream": false, "max_tokens": 128,
		"messages": []any{map[string]any{"role": "user", "content": "please handle " + secret + " carefully"}},
	})
	status, _, raw := f.SendClient(t, protocol.OpenAIChat, false, "T25-PRIVACY-JOURNAL", body)
	if status != http.StatusOK || !bytes.Contains(raw, []byte(secret)) {
		t.Fatalf("privacy fallback status=%d body=%s", status, raw)
	}
	sends := f.Upstream.Sends()
	if len(sends) != 2 || !sameStrings(protocolLifecycleSenders(t, f, []string{"target", "backup"}), []string{"target", "backup"}) {
		t.Fatalf("privacy fallback sends=%d", len(sends))
	}
	for i, send := range sends {
		if bytes.Contains(send.Body, []byte(secret)) || protocolPlaceholderValue(send.Body) == "" {
			t.Fatalf("privacy send %d was not masked: %s", i, send.Body)
		}
	}
	deadline := time.Now().Add(waitBudget(3 * time.Second))
	var summary journal.Summary
	for time.Now().Before(deadline) {
		status, raw = f.Control(t, "GET", "/api/v3/privacy/masking/summary", nil)
		if status != http.StatusOK || json.Unmarshal(raw, &summary) != nil {
			t.Fatalf("masking summary status=%d body=%s", status, raw)
		}
		if summary.Counts.Masked >= 1 && summary.Counts.Restored >= 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if summary.Counts.Masked < 1 || summary.Counts.Restored < 1 {
		t.Fatalf("privacy journal summary=%+v", summary.Counts)
	}
	status, raw = f.Control(t, "GET", "/api/v3/privacy/masking/records?limit=50", nil)
	var page journal.Page
	if status != http.StatusOK || json.Unmarshal(raw, &page) != nil {
		t.Fatalf("masking records status=%d body=%s", status, raw)
	}
	if len(page.Records) != 1 {
		t.Fatalf("fallback journal logical records=%d want one: %s", len(page.Records), raw)
	}
	record := page.Records[0]
	if record.Provider != "backup" || record.Link != protocolRouteID || !record.DispatchAttempted ||
		record.UpstreamStatus == nil || *record.UpstreamStatus != http.StatusOK ||
		record.DownstreamStatus == nil || *record.DownstreamStatus != http.StatusOK ||
		record.Counts.Masked == 0 || record.Counts.Restored == 0 {
		t.Fatalf("fallback journal facts=%+v", record)
	}
	if bytes.Contains(raw, []byte(secret)) || bytes.Contains(raw, []byte("T25PRIV")) {
		t.Fatalf("fallback journal leaked masked content: %s", raw)
	}
}

func testProtocolLifecycleHealthRecovery(t *testing.T) {
	f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIResponses)
	protocolLifecycleRoute(t, f, 2, "target", "backup")
	const authError = `{"error":{"code":"invalid_api_key"}}`
	f.Upstream.SetReply(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/target/") {
			protocolLifecycleJSONReply(http.StatusUnauthorized, []byte(authError))(w, r)
			return
		}
		protocolLifecycleSuccessReply(protocol.OpenAIResponses, "auth fallback")(w, r)
	})
	for i := 0; i < 2; i++ {
		status, _, raw := f.SendClient(t, protocol.OpenAIChat, false, "T25-HEALTH-WARM-"+string(rune('A'+i)), protocolLifecycleRequest(protocol.OpenAIChat, protocolRouteID, "user", false))
		if status != http.StatusOK {
			t.Fatalf("auth fallback %d status=%d body=%s", i, status, raw)
		}
	}
	protocolLifecycleWaitHistory(t, f, protocolRouteID, 2)
	if report := protocolLifecycleHealth(t, f, "target"); len(report.Observations) != 1 || report.Observations[0].State != "cooling" {
		t.Fatalf("two native 401s did not cool the candidate: %+v", report.Observations)
	}

	// N=1 with only the cooled start point now takes the existing bypass. A
	// shape-valid but empty native response is a completion, not business
	// delivery, so it must not clear the recovery owner or the cooldown.
	protocolLifecycleRoute(t, f, 1, "target")
	const emptyResponse = `{"id":"resp_empty","object":"response","created_at":1,"status":"completed","model":"wire-large","output":[],"usage":{"input_tokens":0,"output_tokens":0}}`
	f.Upstream.SetReply(protocolLifecycleJSONReply(http.StatusOK, []byte(emptyResponse)))
	status, _, raw := f.SendClient(t, protocol.OpenAIChat, false, "T25-HEALTH-EMPTY", protocolLifecycleRequest(protocol.OpenAIChat, protocolRouteID, "user", false))
	if status != http.StatusOK {
		t.Fatalf("empty native success status=%d body=%s", status, raw)
	}
	protocolLifecycleWaitHistory(t, f, protocolRouteID, 3)
	if report := protocolLifecycleHealth(t, f, "target"); len(report.Observations) != 1 || report.Observations[0].State != "cooling" {
		t.Fatalf("non-delivering HTTP 200 cleared recovery: %+v", report.Observations)
	}

	f.Upstream.SetReply(protocolLifecycleSuccessReply(protocol.OpenAIResponses, "delivered recovery"))
	status, _, raw = f.SendClient(t, protocol.OpenAIChat, false, "T25-HEALTH-REAL", protocolLifecycleRequest(protocol.OpenAIChat, protocolRouteID, "user", false))
	if status != http.StatusOK || !bytes.Contains(raw, []byte("delivered recovery")) {
		t.Fatalf("delivered native success status=%d body=%s", status, raw)
	}
	protocolLifecycleWaitHistory(t, f, protocolRouteID, 4)
	if report := protocolLifecycleHealth(t, f, "target"); len(report.Observations) != 1 || report.Observations[0].State != "healthy" {
		t.Fatalf("verified delivery did not recover health: %+v", report.Observations)
	}
}

func testProtocolLifecyclePin(t *testing.T) {
	f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
	protocolLifecycleRoute(t, f, 2, "target", "backup")
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	f.Upstream.SetReply(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/target/") {
			started <- struct{}{}
			<-release
		}
		protocolLifecycleSuccessReply(protocol.OpenAIChat, "pinned so far")(w, r)
	})
	done := make(chan struct {
		status int
		raw    []byte
		err    error
	}, 1)
	go func() {
		status, _, raw, err := f.DoRaw(t, f.DataAddr, "POST", protocolRoutes(protocol.OpenAIChat, false), protocolHeaders(protocol.OpenAIChat, "T25-PIN"), protocolLifecycleRequest(protocol.OpenAIChat, protocolRouteID, "user", false))
		done <- struct {
			status int
			raw    []byte
			err    error
		}{status, raw, err}
	}()
	select {
	case <-started:
	case <-time.After(waitBudget(5 * time.Second)):
		t.Fatal("pinned fixture never reached the admitted target")
	}
	status, raw := f.Control(t, "POST", "/api/v3/endpoints/"+protocolRouteID+"/selection", []byte(`{"provider":"backup"}`))
	var selection control.SelectionResult
	if status != http.StatusOK || json.Unmarshal(raw, &selection) != nil || selection.Current != "backup" {
		t.Fatalf("pin receipt status=%d body=%s", status, raw)
	}
	close(release)
	first := <-done
	if first.err != nil || first.status != http.StatusOK || !bytes.Contains(first.raw, []byte("pinned so far")) {
		t.Fatalf("in-flight turn changed target at pin publication: status=%d err=%v body=%s", first.status, first.err, first.raw)
	}
	f.Upstream.SetReply(protocolLifecycleSuccessReply(protocol.OpenAIChat, "pinned next"))
	status, _, raw = f.SendClient(t, protocol.OpenAIChat, false, "T25-PIN-NEXT", protocolLifecycleRequest(protocol.OpenAIChat, protocolRouteID, "user", false))
	if status != http.StatusOK {
		t.Fatalf("post-pin turn status=%d body=%s", status, raw)
	}
	got := protocolLifecycleSenders(t, f, []string{"target", "backup"})
	if len(got) != 2 || got[0] != "target" || got[1] != "backup" {
		t.Fatalf("pin rewrote the in-flight candidate order: %v", got)
	}
	sends := f.Upstream.Sends()
	for i, send := range sends {
		request := protocolRequestView(t, protocol.OpenAIChat, send.Body)
		if request.Model != protocolWireModel || send.Header.Get("Authorization") != "Bearer "+protocolProviderKey {
			t.Fatalf("pin publication rewrote frozen model/protocol/key on send %d: %+v %v", i, request, send.Header)
		}
	}
	items := protocolLifecycleWaitHistory(t, f, protocolRouteID, 2)
	detail := protocolLifecycleDetail(t, f, items[0].RequestID)
	if detail.Request.Provider != "backup" || detail.Request.AttemptCount != 1 {
		t.Fatalf("post-pin request did not start at the pinned provider: %+v", detail.Request)
	}
}

// ---------------------------------------------------------------------------
// T25 fallback cases live in protocol_fallback_test.go.
// ---------------------------------------------------------------------------
