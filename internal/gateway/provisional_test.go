package gateway

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/configured"
	"sluice/internal/protocol"
	"sluice/internal/reasoningcarry"
	"sluice/internal/upstream"
)

// provisionalWriter is a race-free minimal ResponseWriter: the keepalive timer
// and the relay may write from different goroutines through the shared
// ProvisionalStream, while the test only inspects a locked snapshot.
type provisionalWriter struct {
	mu     sync.Mutex
	header http.Header
	status int
	body   bytes.Buffer
}

func newProvisionalWriter() *provisionalWriter {
	return &provisionalWriter{header: make(http.Header)}
}

func (w *provisionalWriter) Header() http.Header { return w.header }
func (w *provisionalWriter) WriteHeader(status int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.status == 0 {
		w.status = status
	}
}
func (w *provisionalWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.body.Write(p)
}
func (w *provisionalWriter) FlushError() error { return nil }
func (w *provisionalWriter) snapshot() (int, string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.status, w.body.String()
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestCommitGateProvisionalTransitions(t *testing.T) {
	gate := NewCommitGate()
	if gate.HeadersSent() || gate.ClientSawData() || !gate.CanSwitch() {
		t.Fatal("new gate must be switchable with no headers")
	}
	if !gate.StartProvisional() {
		t.Fatal("first provisional start must win")
	}
	if !gate.HeadersSent() || gate.ClientSawData() || !gate.CanSwitch() || gate.Uncommitted() {
		t.Fatal("provisional state must keep switching possible without data")
	}
	if gate.StartProvisional() {
		t.Fatal("a second provisional start must not write headers again")
	}
	if gate.TryAbort() {
		t.Fatal("provisional headers must stop the stalled-watchdog abort")
	}
	if !gate.TryCommit() {
		t.Fatal("first data frame must commit a provisional response")
	}
	if !gate.ClientSawData() || gate.CanSwitch() || gate.HeadersSent() != true {
		t.Fatal("committed data must stop every switch")
	}
}

func TestProvisionalStreamKeepalive(t *testing.T) {
	w := newProvisionalWriter()
	gate := NewCommitGate()
	stream := NewProvisionalStream(w, gate, 5*time.Millisecond)
	defer stream.Stop()
	header := make(http.Header)
	header.Set("Content-Type", "text/event-stream")
	if !stream.StartProvisional(header) {
		t.Fatal("provisional start failed")
	}
	waitFor(t, "keepalive comment", func() bool {
		_, body := w.snapshot()
		return strings.Contains(body, ": keepalive\n\n")
	})
	if gate.TryCommit() != true {
		t.Fatal("commit after provisional failed")
	}
	// No more comments after the first data frame.
	_, before := w.snapshot()
	time.Sleep(15 * time.Millisecond)
	_, after := w.snapshot()
	if strings.Count(after, ": keepalive") != strings.Count(before, ": keepalive") {
		t.Fatal("keepalive continued after the first data frame")
	}
}

func TestRelayProvisionalBuffersChatRoleUntilSemantic(t *testing.T) {
	pr, pw := io.Pipe()
	resp := sseResponse(nil)
	resp.Body = pr
	w := newProvisionalWriter()
	gate := NewCommitGate()
	stream := NewProvisionalStream(w, gate, 5*time.Millisecond)
	defer stream.Stop()
	type outcome struct {
		result RelayResult
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		result, err := Relay(context.Background(), w, resp, RelayOptions{
			RequestID:         testRequestID,
			ExpectedStream:    true,
			CommitGate:        gate,
			Provisional:       true,
			ProvisionalStream: stream,
			ClientProtocol:    protocol.OpenAIChat,
			UpstreamProtocol:  protocol.OpenAIChat,
		})
		done <- outcome{result, err}
	}()
	if _, err := pw.Write([]byte(": upstream-ping\n\ndata: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\"}}]}\n\n")); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "provisional header", func() bool {
		status, _ := w.snapshot()
		return status == http.StatusOK
	})
	time.Sleep(10 * time.Millisecond)
	status, early := w.snapshot()
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
	if strings.Contains(early, "data:") {
		t.Fatalf("role frame was not buffered:\n%s", early)
	}
	if !strings.Contains(early, ": keepalive") || strings.Contains(early, "upstream-ping") {
		t.Fatalf("provisional keepalive/comment handling is wrong:\n%s", early)
	}
	if _, err := pw.Write([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hello\"}}]}\n\ndata: [DONE]\n\n")); err != nil {
		t.Fatal(err)
	}
	_ = pw.Close()
	out := <-done
	if out.err != nil || out.result.TerminalState != TerminalCompleted {
		t.Fatalf("relay = %+v, %v", out.result, out.err)
	}
	_, body := w.snapshot()
	if strings.Count(body, `"role":"assistant"`) != 1 {
		t.Fatalf("role frame count = %d, want 1:\n%s", strings.Count(body, `"role":"assistant"`), body)
	}
	if strings.Contains(body, "upstream-ping") {
		t.Fatalf("upstream comment was forwarded:\n%s", body)
	}
	if !strings.Contains(body, `"content":"hello"`) || !strings.Contains(body, "data: [DONE]") {
		t.Fatalf("buffered role was not written ahead of the semantic frame:\n%s", body)
	}
	if out.result.CommitState != CommitYes {
		t.Fatalf("commit state = %s, want yes", out.result.CommitState)
	}
}

func TestRelayProvisionalChatErrorEventIsSwitchableWithoutErrorFrame(t *testing.T) {
	w := newProvisionalWriter()
	gate := NewCommitGate()
	stream := NewProvisionalStream(w, gate, 0)
	defer stream.Stop()
	body := []byte("data: {\"error\":{\"message\":\"synthetic\",\"code\":429}}\n\n")
	result, err := Relay(context.Background(), w, sseResponse(body), RelayOptions{
		RequestID:         testRequestID,
		ExpectedStream:    true,
		CommitGate:        gate,
		Provisional:       true,
		ProvisionalStream: stream,
	})
	if err == nil || result.ErrorCode != CodeStreamFailed {
		t.Fatalf("result = %+v, err = %v, want stream_failed", result, err)
	}
	if result.CommitState != CommitProvisional || !result.ProvisionalSwitchable() {
		t.Fatalf("result must stay switchable provisional: %+v", result)
	}
	status, out := w.snapshot()
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
	if strings.Contains(out, "data:") || strings.Contains(out, `"error"`) {
		t.Fatalf("provisional failure wrote a data/error frame:\n%s", out)
	}
}

func TestRelayProvisionalReadFailureIsSwitchable(t *testing.T) {
	pr, pw := io.Pipe()
	resp := sseResponse(nil)
	resp.Body = pr
	w := newProvisionalWriter()
	gate := NewCommitGate()
	stream := NewProvisionalStream(w, gate, 0)
	defer stream.Stop()
	done := make(chan RelayResult, 1)
	go func() {
		result, _ := Relay(context.Background(), w, resp, RelayOptions{
			RequestID:         testRequestID,
			ExpectedStream:    true,
			CommitGate:        gate,
			Provisional:       true,
			ProvisionalStream: stream,
		})
		done <- result
	}()
	if _, err := pw.Write([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\"}}]}\n\n")); err != nil {
		t.Fatal(err)
	}
	_ = pw.CloseWithError(errors.New("synthetic reset"))
	result := <-done
	if result.ErrorCode != CodeUpstreamReadFailed || !result.ProvisionalSwitchable() {
		t.Fatalf("result = %+v, want switchable upstream_read_failed", result)
	}
	status, body := w.snapshot()
	if status != http.StatusOK || strings.Contains(body, "data:") || strings.Contains(body, `"error"`) {
		t.Fatalf("downstream = %d %q, want 200 with no data/error", status, body)
	}
}

func TestRelayProvisionalAbortBeforeSemantic(t *testing.T) {
	pr, pw := io.Pipe()
	resp := sseResponse(nil)
	resp.Body = pr
	w := newProvisionalWriter()
	gate := NewCommitGate()
	stream := NewProvisionalStream(w, gate, 0)
	defer stream.Stop()
	abort := make(chan AbortReason, 1)
	done := make(chan RelayResult, 1)
	go func() {
		result, _ := Relay(context.Background(), w, resp, RelayOptions{
			RequestID:           testRequestID,
			ExpectedStream:      true,
			CommitGate:          gate,
			Provisional:         true,
			ProvisionalStream:   stream,
			AbortBeforeSemantic: abort,
		})
		done <- result
	}()
	if _, err := pw.Write([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\"}}]}\n\n")); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "provisional header", func() bool {
		status, _ := w.snapshot()
		return status == http.StatusOK
	})
	abort <- AbortReason{ErrorCode: "first_token_timeout"}
	result := <-done
	_ = pw.Close()
	if result.ErrorCode != "first_token_timeout" || !result.ProvisionalAbort() || !result.ProvisionalSwitchable() {
		t.Fatalf("result = %+v, want switchable first_token_timeout abort", result)
	}
	status, body := w.snapshot()
	if status != http.StatusOK || strings.Contains(body, "data:") || strings.Contains(body, `"error"`) {
		t.Fatalf("downstream = %d %q, want 200 with no data/error", status, body)
	}
}

func TestRelayProvisionalReplayedCarryStreamFailureIsSwitchable(t *testing.T) {
	store := testCarryStore(t)
	route := configured.Route{EndpointID: "carry-link", ProviderID: "official", API: "openai-responses", BaseURL: "https://api.openai.com/v1", ModelID: "gpt-5.2", UpstreamModel: "gpt-5.2", Limit: configured.Limit{Output: 16, Context: 1000}}
	id, err := reasoningcarry.NewID()
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Save(reasoningcarry.Record{Version: 1, Replacement: id, Original: "call_original", Chain: "case:carry-link", Endpoint: "carry-link", Model: "carry-link", Round: "round", Issuer: carryIssuer(route), Items: []reasoningcarry.Item{{ID: "rs_1", Ciphertext: "sealed"}}}); err != nil {
		t.Fatal(err)
	}
	owner := func(string) (string, error) { return "case:carry-link", nil }
	body := fmt.Sprintf(`{"model":"carry-link","stream":true,"reasoning_effort":"high","messages":[{"role":"user","content":"u"},{"role":"assistant","content":null,"tool_calls":[{"id":%q,"type":"function","function":{"name":"look","arguments":"{}"}}]},{"role":"tool","tool_call_id":%q,"content":"ok"}]}`, id, id)
	req, err := ValidateRequest([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	if err := AdmitReasoningCarry(&req, store, route.EndpointID, owner); err != nil {
		t.Fatal(err)
	}
	selected, err := ValidateSelectedRequestResult(req, route)
	if err != nil {
		t.Fatal(err)
	}
	capture, _, err := req.Carry.ForSend(route, selected.Body)
	if err != nil {
		t.Fatal(err)
	}
	desc, _ := protocol.Lookup(protocol.OpenAIResponses)
	pr, pw := io.Pipe()
	go func() {
		_, _ = pw.Write([]byte("data: {\"type\":\"response.created\",\"sequence_number\":0,\"response\":{\"id\":\"resp-a\",\"model\":\"gpt-5.2\",\"status\":\"in_progress\",\"output\":[]}}\n\n" +
			"data: {\"type\":\"response.in_progress\",\"sequence_number\":1,\"response\":{\"id\":\"resp-a\",\"model\":\"gpt-5.2\",\"status\":\"in_progress\",\"output\":[]}}\n\n"))
		_ = pw.CloseWithError(errors.New("synthetic reset"))
	}()
	w := newProvisionalWriter()
	gate := NewCommitGate()
	stream := NewProvisionalStream(w, gate, 0)
	defer stream.Stop()
	result, err := Relay(context.Background(), w, &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {desc.StreamContentType}}, Body: pr}, RelayOptions{
		RequestID: testRequestID, ExpectedStream: true, CommitGate: gate,
		Provisional: true, ProvisionalStream: stream,
		ClientProtocol: protocol.OpenAIChat, UpstreamProtocol: protocol.OpenAIResponses,
		Carry: capture, ReplayedCarry: true,
	})
	if err == nil || result.TerminalState == TerminalCompleted || !result.ProvisionalSwitchable() {
		t.Fatalf("replayed carry provisional failure = %+v, %v; want switchable", result, err)
	}
	if result.Failure.Class == upstream.FailureRequest {
		t.Fatal("a stream failure was misclassified as a request veto")
	}
	_, out := w.snapshot()
	if strings.Contains(out, "data:") || strings.Contains(out, "sealed") {
		t.Fatalf("replayed carry leaked buffered output:\n%s", out)
	}
}

func TestProvisionalAbortAndCommitCompeteAtomically(t *testing.T) {
	gate := NewCommitGate()
	if !gate.StartProvisional() {
		t.Fatal("provisional start failed")
	}
	w := newProvisionalWriter()
	c := newCommitter(w)
	c.gate = gate
	c.token = gate.NewAttempt()
	c.markProvisional()
	run := &relayRun{committer: c}
	if !run.abortBeforeData("first_token_timeout") {
		t.Fatal("pre-data abort must win before the first data frame")
	}
	if c.flip() {
		t.Fatal("commit must lose after a pre-data abort won")
	}
	if gate.CanSwitch() == false {
		t.Fatal("a pre-data abort must keep the response switchable")
	}
	if code := run.pendingAbortCode(); code != "first_token_timeout" {
		t.Fatalf("abort code = %q", code)
	}

	// The mirror image: once the first data frame commits, the abort must lose
	// and must not be recorded, so it cannot close the body.
	committed := NewCommitGate()
	if !committed.StartProvisional() || !committed.TryCommit() {
		t.Fatal("commit setup failed")
	}
	c2 := newCommitter(newProvisionalWriter())
	c2.gate = committed
	c2.token = committed.NewAttempt()
	c2.markProvisional()
	run2 := &relayRun{committer: c2}
	if run2.abortBeforeData("first_token_timeout") {
		t.Fatal("abort must lose after the first data frame committed")
	}
	if code := run2.pendingAbortCode(); code != "" {
		t.Fatalf("losing abort recorded code %q", code)
	}
}

func TestProvisionalStartLosesToPreDataAbort(t *testing.T) {
	w := newProvisionalWriter()
	gate := NewCommitGate()
	stream := NewProvisionalStream(w, gate, time.Hour)
	defer stream.Stop()
	attempt := gate.NewAttempt()
	if !attempt.TryAbortBeforeData(AbortReason{ErrorCode: "first_token_timeout"}) {
		t.Fatal("pre-data abort failed")
	}
	if attempt.TryAbort() {
		t.Fatal("first-header watchdog must lose to an external abort winner")
	}
	if stream.startProvisional(http.Header{"Content-Type": {"text/event-stream; source=a"}}, attempt) {
		t.Fatal("header must not be written after a pre-data abort")
	}
	if status, _ := w.snapshot(); status != 0 {
		t.Fatalf("status = %d, want no write", status)
	}
	if got := w.Header().Get("Content-Type"); got != "" {
		t.Fatalf("losing attempt left its header for the next candidate: %q", got)
	}
	if !stream.startProvisional(http.Header{"Content-Type": {"text/event-stream"}}, gate.NewAttempt()) {
		t.Fatal("the next attempt could not claim the untouched header")
	}
}

func TestRelayProvisionalAbortAfterSemanticIsIgnored(t *testing.T) {
	pr, pw := io.Pipe()
	resp := sseResponse(nil)
	resp.Body = pr
	w := newProvisionalWriter()
	gate := NewCommitGate()
	stream := NewProvisionalStream(w, gate, 0)
	defer stream.Stop()
	abort := make(chan AbortReason, 1)
	done := make(chan RelayResult, 1)
	go func() {
		result, _ := Relay(context.Background(), w, resp, RelayOptions{
			RequestID:           testRequestID,
			ExpectedStream:      true,
			CommitGate:          gate,
			Provisional:         true,
			ProvisionalStream:   stream,
			AbortBeforeSemantic: abort,
		})
		done <- result
	}()
	if _, err := pw.Write([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hello\"}}]}\n\n")); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "semantic data", func() bool {
		_, body := w.snapshot()
		return strings.Contains(body, `"content":"hello"`)
	})
	abort <- AbortReason{ErrorCode: "first_token_timeout"}
	if _, err := pw.Write([]byte("data: [DONE]\n\n")); err != nil {
		t.Fatal(err)
	}
	_ = pw.Close()
	result := <-done
	if result.TerminalState != TerminalCompleted || result.ErrorCode != "" {
		t.Fatalf("post-semantic abort changed the result: %+v", result)
	}
	if strings.Count(func() string { _, b := w.snapshot(); return b }(), `"content":"hello"`) != 1 {
		t.Fatal("content not delivered exactly once")
	}
}

func TestRelayProvisionalNativeResponsesKeepsOneStart(t *testing.T) {
	events := []protocol.Event{
		{Kind: protocol.EventStart, ID: "resp-provisional", Model: "m"},
		{Kind: protocol.EventText, ItemIndex: 0, Text: "hello"},
		{Kind: protocol.EventFinish, Finish: protocol.FinishStop},
	}
	body := nativeStreamEvents(t, protocol.OpenAIResponses, events, true)
	w := newProvisionalWriter()
	gate := NewCommitGate()
	stream := NewProvisionalStream(w, gate, 0)
	defer stream.Stop()
	result, err := Relay(context.Background(), w, nativeStreamResponse(t, protocol.OpenAIResponses, body, false), RelayOptions{
		RequestID:         testRequestID,
		ExpectedStream:    true,
		CommitGate:        gate,
		Provisional:       true,
		ProvisionalStream: stream,
		ClientProtocol:    protocol.OpenAIResponses,
		UpstreamProtocol:  protocol.OpenAIResponses,
	})
	if err != nil || result.TerminalState != TerminalCompleted {
		t.Fatalf("relay = %+v, %v", result, err)
	}
	_, out := w.snapshot()
	if strings.Count(out, "event: response.created") != 1 || !strings.Contains(out, "hello") {
		t.Fatalf("client must receive one start and the text:\n%s", out)
	}
}

func TestRelayProvisionalNativeResponsesErrorHasNoErrorFrame(t *testing.T) {
	start := nativeStreamEvents(t, protocol.OpenAIResponses, []protocol.Event{{Kind: protocol.EventStart, ID: "resp-error", Model: "m"}}, false)
	body := append(start, []byte("data: {\"type\":\"error\",\"code\":\"rate_limit_exceeded\",\"message\":\"synthetic\"}\n\n")...)
	w := newProvisionalWriter()
	gate := NewCommitGate()
	stream := NewProvisionalStream(w, gate, 0)
	defer stream.Stop()
	result, err := Relay(context.Background(), w, nativeStreamResponse(t, protocol.OpenAIResponses, body, false), RelayOptions{
		RequestID:         testRequestID,
		ExpectedStream:    true,
		CommitGate:        gate,
		Provisional:       true,
		ProvisionalStream: stream,
		ClientProtocol:    protocol.OpenAIResponses,
		UpstreamProtocol:  protocol.OpenAIResponses,
	})
	if err == nil || !result.ProvisionalSwitchable() {
		t.Fatalf("result = %+v, err = %v, want switchable stream failure", result, err)
	}
	_, out := w.snapshot()
	if strings.Contains(out, `"type":"error"`) || strings.Contains(out, "event: error") {
		t.Fatalf("native provisional failure wrote an error frame:\n%s", out)
	}
}

func TestRelayProvisionalIdleTimeoutIsSwitchable(t *testing.T) {
	pr, pw := io.Pipe()
	resp := sseResponse(nil)
	resp.Body = pr
	w := newProvisionalWriter()
	gate := NewCommitGate()
	stream := NewProvisionalStream(w, gate, 0)
	defer stream.Stop()
	go func() {
		_, _ = pw.Write([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\"}}]}\n\n"))
	}()
	result, _ := relayWith(context.Background(), w, resp, RelayOptions{
		RequestID: testRequestID, ExpectedStream: true, CommitGate: gate,
		Provisional: true, ProvisionalStream: stream,
	}, relayTimeouts{idle: 10 * time.Millisecond, total: time.Hour, write: time.Second})
	_ = pw.Close()
	if result.ErrorCode != CodeUpstreamTimeout || !result.ProvisionalSwitchable() || !result.ProvisionalTemporary() {
		t.Fatalf("idle timeout = %+v, want switchable temporary", result)
	}
}

func TestRelayProvisionalTotalDeadlineIsNotSwitchable(t *testing.T) {
	pr, pw := io.Pipe()
	resp := sseResponse(nil)
	resp.Body = pr
	w := newProvisionalWriter()
	gate := NewCommitGate()
	stream := NewProvisionalStream(w, gate, 0)
	defer stream.Stop()
	go func() {
		_, _ = pw.Write([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\"}}]}\n\n"))
	}()
	result, _ := relayWith(context.Background(), w, resp, RelayOptions{
		RequestID: testRequestID, ExpectedStream: true, CommitGate: gate,
		Provisional: true, ProvisionalStream: stream,
	}, relayTimeouts{idle: 0, total: 20 * time.Millisecond, write: time.Second})
	_ = pw.Close()
	if result.ErrorCode != CodeUpstreamTimeout || result.ProvisionalSwitchable() {
		t.Fatalf("total deadline = %+v, want non-switchable", result)
	}
}

// rejectingWriter accepts the provisional header but never a data frame.
type rejectingWriter struct {
	header http.Header
}

func (w *rejectingWriter) Header() http.Header { return w.header }
func (w *rejectingWriter) WriteHeader(int)     {}
func (w *rejectingWriter) Write([]byte) (int, error) {
	return 0, errors.New("synthetic downstream failure")
}
func (w *rejectingWriter) FlushError() error { return nil }

func TestRelayProvisionalDownstreamWriteFailureIsNotSwitchable(t *testing.T) {
	w := &rejectingWriter{header: make(http.Header)}
	gate := NewCommitGate()
	stream := NewProvisionalStream(w, gate, 0)
	defer stream.Stop()
	body := []byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hello\"}}]}\n\ndata: [DONE]\n\n")
	result, _ := Relay(context.Background(), w, sseResponse(body), RelayOptions{
		RequestID: testRequestID, ExpectedStream: true, CommitGate: gate,
		Provisional: true, ProvisionalStream: stream,
	})
	if result.ErrorCode != CodeDownstreamWriteFailed || result.ProvisionalSwitchable() || gate.CanSwitch() {
		t.Fatalf("downstream failure = %+v gate=%s, want committed non-switchable", result, gate.State())
	}
}

func TestRelayProvisionalRestoresPrivacyFrames(t *testing.T) {
	const secret = "synthetic-provisional-secret"
	fixture := newPrivacyWordFixture(t, secret)
	replacement := fixture.replacement[secret]
	body := []byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\"}}]}\n\n" +
		"data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"" + replacement + "\"}}]}\n\n" +
		"data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	w := newProvisionalWriter()
	gate := NewCommitGate()
	stream := NewProvisionalStream(w, gate, 0)
	defer stream.Stop()
	result, err := Relay(context.Background(), w, sseResponse(body), RelayOptions{
		RequestID: testRequestID, ExpectedStream: true, CommitGate: gate,
		Provisional: true, ProvisionalStream: stream, PrivacyRestorer: fixture.restorer,
	})
	if err != nil || result.TerminalState != TerminalCompleted {
		t.Fatalf("relay = %+v, %v", result, err)
	}
	_, out := w.snapshot()
	if strings.Count(out, `"role":"assistant"`) != 1 || !strings.Contains(out, secret) || strings.Contains(out, replacement) {
		t.Fatalf("privacy restoration under provisional is wrong:\n%s", out)
	}
}

func TestProvisionalBufferLimitCommitsBeforeTheFirstHeldFrame(t *testing.T) {
	w := newProvisionalWriter()
	gate := NewCommitGate()
	if !gate.StartProvisional() {
		t.Fatal("provisional start failed")
	}
	c := newCommitter(w)
	c.gate = gate
	c.markProvisional()
	run := &relayRun{
		w: w, resp: sseResponse(nil), committer: c,
		t:   relayTimeouts{write: time.Second, idle: time.Hour, total: time.Hour},
		res: RelayResult{StartedAt: time.Now()},
	}
	run.heldFrames = []heldProvisionalFrame{{frame: privacyFrame{Raw: []byte("data: old\n\n")}}}
	run.heldBytes = MaxNonStreamResponseBytes
	held, err := run.holdProvisional(privacyFrame{Raw: []byte("data: new\n\n")}, false)
	if err != nil || held {
		t.Fatalf("overflow hold = %v, %v; want flushed", held, err)
	}
	if !gate.ClientSawData() {
		t.Fatal("buffer overflow did not commit before the first held frame")
	}
	if _, body := w.snapshot(); !strings.Contains(body, "data: old") || strings.Contains(body, "data: new") {
		t.Fatalf("overflow flush order is wrong:\n%s", body)
	}
}

// orderedProvisionalWriter records when the shared gate is claimed relative to
// the header preparation and the actual status write.
type orderedProvisionalWriter struct {
	*provisionalWriter
	gate             *CommitGate
	headerSawClaimed bool
	statusSawClaimed bool
	flushes          int
	failFlush        bool
	failBodyWrites   atomic.Bool
}

func (w *orderedProvisionalWriter) Header() http.Header {
	w.headerSawClaimed = w.gate.HeadersSent()
	return w.header
}

func (w *orderedProvisionalWriter) WriteHeader(status int) {
	w.statusSawClaimed = w.gate.HeadersSent()
	w.provisionalWriter.WriteHeader(status)
}

func (w *orderedProvisionalWriter) Write(p []byte) (int, error) {
	if w.failBodyWrites.Load() {
		return 0, errors.New("synthetic downstream write")
	}
	return w.provisionalWriter.Write(p)
}

func (w *orderedProvisionalWriter) FlushError() error {
	w.flushes++
	if w.failFlush {
		return errors.New("synthetic downstream flush")
	}
	return nil
}

func TestProvisionalStartClaimsGateBeforeStatusAfterHeaders(t *testing.T) {
	w := &orderedProvisionalWriter{provisionalWriter: newProvisionalWriter()}
	w.header = make(http.Header)
	gate := NewCommitGate()
	w.gate = gate
	stream := NewProvisionalStream(w, gate, time.Hour)
	defer stream.Stop()
	header := make(http.Header)
	header.Set("Content-Type", "text/event-stream")
	if !stream.StartProvisional(header) {
		t.Fatal("provisional start failed")
	}
	if w.headerSawClaimed {
		t.Fatal("gate was claimed before the header map was prepared")
	}
	if !w.statusSawClaimed {
		t.Fatal("gate was not claimed before the 200 status write")
	}
	if w.flushes != 1 {
		t.Fatalf("header flushes = %d, want 1", w.flushes)
	}
	if !gate.HeadersSent() || stream.Terminal() {
		t.Fatalf("gate headers sent=%v terminal=%v", gate.HeadersSent(), stream.Terminal())
	}
}

func TestProvisionalStartFlushFailureIsTerminal(t *testing.T) {
	w := &orderedProvisionalWriter{provisionalWriter: newProvisionalWriter()}
	w.header = make(http.Header)
	gate := NewCommitGate()
	w.gate = gate
	w.failFlush = true
	stream := NewProvisionalStream(w, gate, time.Hour)
	defer stream.Stop()
	if stream.StartProvisional(make(http.Header)) {
		t.Fatal("start must fail when the header flush fails")
	}
	if !stream.Terminal() || !gate.Terminal() || gate.CanSwitch() {
		t.Fatalf("flush failure must be terminal: stream=%v gate=%v switch=%v", stream.Terminal(), gate.Terminal(), gate.CanSwitch())
	}
}

func TestProvisionalKeepaliveFailureIsTerminal(t *testing.T) {
	w := &orderedProvisionalWriter{provisionalWriter: newProvisionalWriter()}
	w.header = make(http.Header)
	gate := NewCommitGate()
	w.gate = gate
	stream := NewProvisionalStream(w, gate, 5*time.Millisecond)
	defer stream.Stop()
	if !stream.StartProvisional(make(http.Header)) {
		t.Fatal("provisional start failed")
	}
	w.failBodyWrites.Store(true)
	waitFor(t, "terminal keepalive failure", stream.Terminal)
	if !gate.Terminal() || gate.CanSwitch() {
		t.Fatalf("gate after keepalive failure: terminal=%v switch=%v", gate.Terminal(), gate.CanSwitch())
	}
	if !gate.HeadersSent() {
		t.Fatal("headers must stay sent after a keepalive failure")
	}
}

func TestProvisionalKeepaliveFailureWakesPendingRead(t *testing.T) {
	pr, pw := io.Pipe()
	resp := sseResponse(nil)
	resp.Body = pr
	w := &orderedProvisionalWriter{provisionalWriter: newProvisionalWriter()}
	w.header = make(http.Header)
	gate := NewCommitGate()
	w.gate = gate
	stream := NewProvisionalStream(w, gate, 5*time.Millisecond)
	defer stream.Stop()
	done := make(chan RelayResult, 1)
	go func() {
		result, _ := Relay(context.Background(), w, resp, RelayOptions{
			RequestID: testRequestID, ExpectedStream: true, CommitGate: gate,
			Provisional: true, ProvisionalStream: stream,
		})
		done <- result
	}()
	waitFor(t, "provisional header", func() bool {
		status, _ := w.snapshot()
		return status == http.StatusOK
	})
	w.failBodyWrites.Store(true)
	select {
	case result := <-done:
		if result.ErrorCode != CodeDownstreamWriteFailed || result.ProvisionalSwitchable() || gate.CanSwitch() {
			t.Fatalf("keepalive failure result = %+v gate=%s", result, gate.State())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("keepalive failure did not wake the pending upstream read")
	}
	_ = pw.Close()
}

func TestProvisionalTinyHeldFramesChargeFixedOverhead(t *testing.T) {
	w := newProvisionalWriter()
	gate := NewCommitGate()
	if !gate.StartProvisional() {
		t.Fatal("provisional start failed")
	}
	c := newCommitter(w)
	c.gate = gate
	c.markProvisional()
	run := &relayRun{
		w: w, resp: sseResponse(nil), committer: c,
		t:   relayTimeouts{write: time.Second, idle: time.Hour, total: time.Hour},
		res: RelayResult{StartedAt: time.Now()},
	}
	tiny := privacyFrame{Raw: []byte("data: {}\n\n")}
	held, err := run.holdProvisional(tiny, false)
	if err != nil || !held {
		t.Fatalf("tiny hold = %v, %v; want held", held, err)
	}
	if run.heldBytes <= len(tiny.Raw) {
		t.Fatalf("tiny frame charged %d bytes, want more than its %d raw bytes", run.heldBytes, len(tiny.Raw))
	}
	// A tiny frame must not fit just because its raw bytes fit: the fixed
	// per-frame allocation is part of the same 32 MiB bound.
	run.heldBytes = MaxNonStreamResponseBytes - len(tiny.Raw)
	held, err = run.holdProvisional(tiny, false)
	if err != nil || held {
		t.Fatalf("tiny overflow hold = %v, %v; want flushed before retaining", held, err)
	}
	if !gate.ClientSawData() {
		t.Fatal("tiny-frame overflow did not commit")
	}
}

func TestRelayProvisionalPartialSemanticFrameCommitsWithoutSwitch(t *testing.T) {
	body := []byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hello\"}}]}\n\n")
	w := &nonStreamPartialWriter{header: make(http.Header), accept: 3}
	gate := NewCommitGate()
	stream := NewProvisionalStream(w, gate, 0)
	defer stream.Stop()
	result, err := Relay(context.Background(), w, sseResponse(body), RelayOptions{
		RequestID: testRequestID, ExpectedStream: true, CommitGate: gate,
		Provisional: true, ProvisionalStream: stream,
	})
	if err == nil || result.ErrorCode != CodeDownstreamWriteFailed {
		t.Fatalf("partial frame = %+v, %v; want downstream_write_failed", result, err)
	}
	if result.CommitState != CommitYes || result.ProvisionalSwitchable() || gate.CanSwitch() {
		t.Fatalf("partial frame must commit without switch: state=%s gate=%s", result.CommitState, gate.State())
	}
	if w.accepted != 3 {
		t.Fatalf("accepted = %d, want the 3 bytes the writer took", w.accepted)
	}
}

func TestRelayProvisionalBufferOverflowPartialHeldFrameCommitsWithoutSwitch(t *testing.T) {
	w := &nonStreamPartialWriter{header: make(http.Header), accept: 2}
	gate := NewCommitGate()
	stream := NewProvisionalStream(w, gate, 0)
	defer stream.Stop()
	if !stream.StartProvisional(make(http.Header)) {
		t.Fatal("provisional start failed")
	}
	c := newCommitter(stream)
	c.gate = gate
	c.markProvisional()
	run := &relayRun{
		w: stream, resp: sseResponse(nil), committer: c,
		t:   relayTimeouts{write: time.Second, idle: time.Hour, total: time.Hour},
		res: RelayResult{StartedAt: time.Now()},
	}
	run.heldFrames = []heldProvisionalFrame{{frame: privacyFrame{Raw: []byte("data: old\n\n")}}}
	run.heldBytes = MaxNonStreamResponseBytes
	held, err := run.holdProvisional(privacyFrame{Raw: []byte("data: new\n\n")}, false)
	if err == nil || held {
		t.Fatalf("overflow partial write = %v, %v; want a committed failure", held, err)
	}
	if !gate.ClientSawData() || gate.CanSwitch() {
		t.Fatalf("overflow must commit before its first held frame: state=%s switch=%v", gate.State(), gate.CanSwitch())
	}
	if w.accepted != 2 {
		t.Fatalf("accepted = %d, want the 2 bytes of the first held frame the writer took", w.accepted)
	}
}

func TestRelayProvisionalSentFieldSSEVeto(t *testing.T) {
	const absent = `{"model":"m","messages":[{"role":"user","content":"x"}],"stream":true}`
	const present = `{"model":"m","messages":[{"role":"user","content":"x"}],"stream":true,"stream_options":{"include_usage":true}}`
	const unsupported = `{"error":{"code":"unsupported_parameter","param":"stream_options"}}`
	for _, client := range []protocol.ID{protocol.OpenAIChat, protocol.OpenAIResponses} {
		for _, tc := range []struct {
			name, sent, frame string
			veto              bool
		}{
			{"sent", present, unsupported, true},
			{"absent", absent, unsupported, false},
			{"contradictory_value_error", present, `{"error":{"type":"invalid_value","code":"unsupported_parameter","param":"stream_options"}}`, false},
			{"non_exact_location", present, `{"error":{"code":"unsupported_parameter","param":"stream_options","loc":["body","nested","stream_options"]}}`, false},
		} {
			t.Run(string(client)+"/"+tc.name, func(t *testing.T) {
				body := []byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\"}}]}\n\ndata: " + tc.frame + "\n\n")
				w := newProvisionalWriter()
				gate := NewCommitGate()
				stream := NewProvisionalStream(w, gate, 0)
				defer stream.Stop()
				result, err := Relay(context.Background(), w, sseResponse(body), RelayOptions{
					RequestID: testRequestID, ExpectedStream: true, CommitGate: gate,
					Provisional: true, ProvisionalStream: stream, SentBody: []byte(tc.sent),
					ClientProtocol: client, UpstreamProtocol: protocol.OpenAIChat,
				})
				if err == nil || (result.Failure.Class == upstream.FailureRequest) != tc.veto || SwitchableFailure(result, gate, nil) == tc.veto || result.ProvisionalTemporary() == tc.veto {
					t.Fatalf("SSE field rejection = %+v, %v; want veto=%t", result, err, tc.veto)
				}
				if status, out := w.snapshot(); status != http.StatusOK || out != "" {
					t.Fatalf("downstream = %d %q, want 200 without any data frame", status, out)
				}
			})
		}
	}
}
