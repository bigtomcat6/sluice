package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"net/http/httptest"

	"sluice/internal/configured"
	"sluice/internal/gateway"
	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
	"sluice/internal/session"
)

const chatRoleFrame = "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\"}}]}\n\n"
const chatContentFrame = "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hello-from-b\"}}]}\n\n"
const chatFinishFrame = "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n"
const chatDoneFrame = "data: [DONE]\n\n"

func sseUpstream(body string) *http.Response {
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(body))}
}

func nativeUpstream(t *testing.T, id protocol.ID, events []protocol.Event, end bool) *http.Response {
	t.Helper()
	encoder, err := protocol.NewEncoder(id)
	if err != nil {
		t.Fatal(err)
	}
	var body strings.Builder
	for _, event := range events {
		encoded, err := encoder.Encode(event)
		if err != nil {
			t.Fatal(err)
		}
		body.Write(encoded)
	}
	if end {
		encoded, err := encoder.End()
		if err != nil {
			t.Fatal(err)
		}
		body.Write(encoded)
	}
	descriptor, _ := protocol.Lookup(id)
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {descriptor.StreamContentType}}, Body: io.NopCloser(strings.NewReader(body.String()))}
}

func TestProvisionalSwitchChatReadFailure(t *testing.T) {
	var calls atomic.Int32
	d, st := attemptDispatcher(t, 2, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			pr, pw := io.Pipe()
			go func() {
				_, _ = pw.Write([]byte(chatRoleFrame))
				time.Sleep(10 * time.Millisecond)
				_ = pw.CloseWithError(errors.New("synthetic reset"))
			}()
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: pr}, nil
		}
		return sseUpstream(chatRoleFrame + chatContentFrame + chatFinishFrame + chatDoneFrame), nil
	}), func(s *seams) { s.keepaliveInterval = 5 * time.Millisecond })
	w, err := failoverDispatch(d, context.Background(), true)
	if err != nil || w.Code != http.StatusOK {
		rows, _ := st.ReadAttempts(context.Background(), requestIDOne())
		t.Fatalf("terminal: status=%d err=%v body=%q rows=%+v calls=%d", w.Code, err, w.Body.String(), rows, calls.Load())
	}
	body := w.Body.String()
	if strings.Count(body, `"role":"assistant"`) != 1 || strings.Count(body, "hello-from-b") != 1 {
		t.Fatalf("client saw a duplicate or missing frame:\n%s", body)
	}
	if strings.Contains(body, `"error"`) {
		t.Fatalf("provisional failure leaked an error frame:\n%s", body)
	}
	waitCompletionIdle(t, d.queue)
	rows, readErr := st.ReadAttempts(context.Background(), requestIDOne())
	if readErr != nil || len(rows) != 2 {
		t.Fatalf("attempt rows: %+v %v", rows, readErr)
	}
	if rows[0].Status != "failed" || rows[0].CommitState != "no" || rows[0].ErrorCode == nil || *rows[0].ErrorCode != gateway.CodeUpstreamReadFailed {
		t.Fatalf("first attempt = %+v", rows[0])
	}
	if rows[1].Status != "completed" || rows[1].CommitState != "yes" {
		t.Fatalf("second attempt = %+v", rows[1])
	}
	state := d.health.State(fakeHealthIdentity(t, d, "fake", "large", "C1_FAKE_SECRET"))
	if state.State != "cooling" || state.RetryAt == nil || state.Errors != 1 {
		t.Fatalf("first upstream was not cooled T30: %+v", state)
	}
}

func TestProvisionalSingleCandidateErrorKeepsLocal502(t *testing.T) {
	d, st := attemptDispatcher(t, 1, roundTripFunc(func(*http.Request) (*http.Response, error) {
		return sseUpstream("data: {\"error\":{\"message\":\"synthetic\",\"code\":429}}\n\n"), nil
	}))
	w, err := failoverDispatch(d, context.Background(), true)
	if err == nil || w.Code != http.StatusBadGateway {
		t.Fatalf("terminal: status=%d err=%v", w.Code, err)
	}
	if !strings.Contains(w.Body.String(), `"error"`) || !strings.Contains(w.Body.String(), "stream_failed") {
		t.Fatalf("single candidate lost its local error body:\n%s", w.Body.String())
	}
	rows, readErr := st.ReadAttempts(context.Background(), requestIDOne())
	if readErr != nil || len(rows) != 1 || rows[0].CommitState != "yes" {
		t.Fatalf("attempt rows: %+v %v", rows, readErr)
	}
}

func TestProvisionalAbortBeforeUpstreamResponseSwitches(t *testing.T) {
	abort := make(chan gateway.AbortReason, 1)
	started := make(chan struct{})
	var calls atomic.Int32
	d, st := attemptDispatcher(t, 2, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			close(started)
			<-r.Context().Done()
			return nil, r.Context().Err()
		}
		return sseUpstream(chatRoleFrame + chatContentFrame + chatFinishFrame + chatDoneFrame), nil
	}), func(s *seams) {
		s.beforeSemanticAbort = func(*session.RequestSelection) <-chan gateway.AbortReason { return abort }
	})
	type outcome struct {
		w   *httptest.ResponseRecorder
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		w, err := failoverDispatch(d, context.Background(), true)
		done <- outcome{w, err}
	}()
	<-started
	abort <- gateway.AbortReason{ErrorCode: "first_token_timeout"}
	out := <-done
	if out.err != nil || out.w.Code != http.StatusOK {
		t.Fatalf("terminal: status=%d err=%v", out.w.Code, out.err)
	}
	if !strings.Contains(out.w.Body.String(), "hello-from-b") {
		t.Fatalf("second candidate did not answer:\n%s", out.w.Body.String())
	}
	waitCompletionIdle(t, d.queue)
	rows, readErr := st.ReadAttempts(context.Background(), requestIDOne())
	if readErr != nil || len(rows) != 2 {
		t.Fatalf("attempt rows: %+v %v", rows, readErr)
	}
	if rows[0].ErrorCode == nil || *rows[0].ErrorCode != "first_token_timeout" || rows[0].CommitState != "no" {
		t.Fatalf("aborted attempt = %+v", rows[0])
	}
	state := d.health.State(fakeHealthIdentity(t, d, "fake", "large", "C1_FAKE_SECRET"))
	if state.State == "cooling" {
		t.Fatalf("abort cooled the target: %+v", state)
	}
}

// closeEOFBody represents a transport whose blocked read returns EOF on Close.
type closeEOFBody struct {
	io.Reader
	waiting chan struct{}
	closed  chan struct{}
}

func (b *closeEOFBody) Read(p []byte) (int, error) {
	if n, err := b.Reader.Read(p); err != io.EOF {
		return n, err
	}
	close(b.waiting)
	<-b.closed
	return 0, io.EOF
}

func (b *closeEOFBody) Close() error { close(b.closed); return nil }

func TestProvisionalAbortAfterHeaderLetsNextAttemptWrite(t *testing.T) {
	abort := make(chan gateway.AbortReason, 1)
	body := &closeEOFBody{strings.NewReader(chatRoleFrame), make(chan struct{}), make(chan struct{})}
	var calls atomic.Int32
	d, st := attemptDispatcher(t, 2, roundTripFunc(func(*http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			resp := sseUpstream("")
			resp.Body = body
			return resp, nil
		}
		return sseUpstream(chatRoleFrame + chatContentFrame + chatFinishFrame + chatDoneFrame), nil
	}), func(s *seams) {
		s.beforeSemanticAbort = func(*session.RequestSelection) <-chan gateway.AbortReason { return abort }
	})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	go func() {
		select {
		case <-body.waiting: // A's header was flushed and its role was buffered.
			abort <- gateway.AbortReason{ErrorCode: "first_token_timeout"}
		case <-ctx.Done():
		}
	}()
	w, err := failoverDispatch(d, ctx, true)
	if err != nil || w.Code != http.StatusOK || calls.Load() != 2 || w.Body.String() != chatRoleFrame+chatContentFrame+chatFinishFrame+chatDoneFrame {
		t.Fatalf("abort did not hand off a clean stream: status=%d calls=%d err=%v body=%q", w.Code, calls.Load(), err, w.Body.String())
	}
	waitCompletionIdle(t, d.queue)
	rows, readErr := st.ReadAttempts(context.Background(), requestIDOne())
	if readErr != nil || len(rows) != 2 || rows[0].ErrorCode == nil || *rows[0].ErrorCode != "first_token_timeout" || rows[0].CommitState != "no" || rows[1].Status != "completed" || rows[1].CommitState != "yes" {
		t.Fatalf("attempt rows: %+v %v", rows, readErr)
	}
	state := d.health.State(fakeHealthIdentity(t, d, "fake", "large", "C1_FAKE_SECRET"))
	if state.State == "cooling" || state.Errors != 0 {
		t.Fatalf("external abort was treated as an upstream failure: %+v", state)
	}
}

func TestProvisional204StillStartsWith200AndHandsOff(t *testing.T) {
	var calls atomic.Int32
	d, st := attemptDispatcher(t, 2, roundTripFunc(func(*http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			resp := sseUpstream(chatRoleFrame)
			resp.StatusCode = http.StatusNoContent
			return resp, nil
		}
		return sseUpstream(chatRoleFrame + chatContentFrame + chatFinishFrame + chatDoneFrame), nil
	}))
	w, err := failoverDispatch(d, context.Background(), true)
	if err != nil || w.Code != http.StatusOK || calls.Load() != 2 || w.Body.String() != chatRoleFrame+chatContentFrame+chatFinishFrame+chatDoneFrame {
		t.Fatalf("A's 204 prevented a normal handoff: status=%d calls=%d err=%v body=%q", w.Code, calls.Load(), err, w.Body.String())
	}
	waitCompletionIdle(t, d.queue)
	rows, readErr := st.ReadAttempts(context.Background(), requestIDOne())
	if readErr != nil || len(rows) != 2 || rows[0].UpstreamStatus == nil || *rows[0].UpstreamStatus != http.StatusNoContent || rows[0].CommitState != "no" {
		t.Fatalf("attempt rows lost real upstream status: %+v %v", rows, readErr)
	}
}

func TestProvisionalResponsesClientKeepsOneStart(t *testing.T) {
	var calls atomic.Int32
	d, _ := attemptDispatcher(t, 2, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			pr, pw := io.Pipe()
			go func() {
				_, _ = pw.Write([]byte(chatRoleFrame))
				time.Sleep(10 * time.Millisecond)
				_ = pw.CloseWithError(errors.New("synthetic reset"))
			}()
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: pr}, nil
		}
		return sseUpstream(chatRoleFrame + chatContentFrame + chatFinishFrame + chatDoneFrame), nil
	}), func(s *seams) { s.keepaliveInterval = 5 * time.Millisecond })
	protocolProvider(t, d, map[string]protocol.ID{"fake": protocol.OpenAIChat, "b": protocol.OpenAIChat})
	w := httptest.NewRecorder()
	body := []byte(`{"model":"build","input":[{"role":"user","content":[{"type":"input_text","text":"synthetic"}]}],"stream":true}`)
	err := d.DispatchRequest(context.Background(), w, configured.RequestContext{EndpointID: "build", Resource: string(protocol.OpenAIResponses), Protocol: protocol.OpenAIResponses, Stream: true}, http.Header{"X-Session-Id": {"provisional-responses"}}, body)
	if err != nil || w.Code != http.StatusOK {
		t.Fatalf("terminal: status=%d err=%v calls=%d body=%q", w.Code, err, calls.Load(), w.Body.String())
	}
	out := w.Body.String()
	if strings.Count(out, "event: response.created") != 1 || !strings.Contains(out, "hello-from-b") {
		t.Fatalf("Responses client stream is not one clean stream:\n%s", out)
	}
	if strings.Contains(out, "event: error") || strings.Contains(out, `"type":"error"`) {
		t.Fatalf("provisional failure wrote an error event:\n%s", out)
	}
}

func TestProvisionalAnthropicClientKeepsOneStart(t *testing.T) {
	first := []protocol.Event{
		{Kind: protocol.EventStart, ID: "msg-a", Model: "m"},
	}
	second := []protocol.Event{
		{Kind: protocol.EventStart, ID: "msg-b", Model: "m"},
		{Kind: protocol.EventText, ItemIndex: 0, Text: "hello-from-b"},
		{Kind: protocol.EventFinish, Finish: protocol.FinishStop},
	}
	var calls atomic.Int32
	d, _ := attemptDispatcher(t, 2, roundTripFunc(func(*http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			// Start + text frames without the terminal make the source truncated.
			return nativeUpstream(t, protocol.AnthropicMessages, first, false), nil
		}
		return nativeUpstream(t, protocol.AnthropicMessages, second, true), nil
	}))
	protocolProvider(t, d, map[string]protocol.ID{"fake": protocol.AnthropicMessages, "b": protocol.AnthropicMessages})
	w := httptest.NewRecorder()
	body := []byte(`{"model":"build","max_tokens":128,"messages":[{"role":"user","content":"synthetic"}],"stream":true}`)
	err := d.DispatchRequest(context.Background(), w, configured.RequestContext{EndpointID: "build", Resource: string(protocol.AnthropicMessages), Protocol: protocol.AnthropicMessages, Stream: true}, http.Header{"X-Session-Id": {"provisional-anthropic"}}, body)
	if err != nil || w.Code != http.StatusOK {
		t.Fatalf("terminal: status=%d err=%v calls=%d body=%q", w.Code, err, calls.Load(), w.Body.String())
	}
	out := w.Body.String()
	if strings.Count(out, "event: message_start") != 1 || strings.Count(out, "hello-from-b") != 1 || strings.Contains(out, "hello-from-a") {
		t.Fatalf("Anthropic client stream is not one clean stream:\n%s", out)
	}
	if strings.Contains(out, "event: error") || strings.Contains(out, `"type":"error"`) {
		t.Fatalf("provisional failure wrote an error event:\n%s", out)
	}
}

func TestProvisionalContextVetoDoesNotSwitch(t *testing.T) {
	start, err := protocol.NewEncoder(protocol.OpenAIResponses)
	if err != nil {
		t.Fatal(err)
	}
	created, err := start.Encode(protocol.Event{Kind: protocol.EventStart, ID: "resp-veto", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	errorBody := append(append([]byte{}, created...), []byte("data: {\"type\":\"error\",\"code\":\"context_length_exceeded\",\"message\":\"synthetic\"}\n\n")...)
	var calls atomic.Int32
	d, _ := attemptDispatcher(t, 2, roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return nativeUpstreamBody(protocol.OpenAIResponses, errorBody), nil
	}))
	protocolProvider(t, d, map[string]protocol.ID{"fake": protocol.OpenAIResponses, "b": protocol.OpenAIResponses})
	w := httptest.NewRecorder()
	body := []byte(`{"model":"build","input":[{"role":"user","content":[{"type":"input_text","text":"synthetic"}]}],"stream":true}`)
	err = d.DispatchRequest(context.Background(), w, configured.RequestContext{EndpointID: "build", Resource: string(protocol.OpenAIResponses), Protocol: protocol.OpenAIResponses, Stream: true}, http.Header{"X-Session-Id": {"provisional-veto"}}, body)
	if err == nil || w.Code != http.StatusOK || calls.Load() != 1 {
		t.Fatalf("veto switched or wrote a status: calls=%d status=%d err=%v", calls.Load(), w.Code, err)
	}
	if strings.Contains(w.Body.String(), "event: response.created") {
		t.Fatal("vetoed provisional stream must not flush buffered frames")
	}
}

func nativeUpstreamBody(id protocol.ID, body []byte) *http.Response {
	descriptor, _ := protocol.Lookup(id)
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {descriptor.StreamContentType}}, Body: io.NopCloser(strings.NewReader(string(body)))}
}

func TestProvisionalGeminiKeepsExistingPath(t *testing.T) {
	var options []gateway.RelayOptions
	d, _ := attemptDispatcher(t, 2, roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nativeUpstream(t, protocol.Gemini, []protocol.Event{{Kind: protocol.EventStart, ID: "g", Model: "m"}, {Kind: protocol.EventText, ItemIndex: 0, Text: "x"}, {Kind: protocol.EventFinish, Finish: protocol.FinishStop}}, true), nil
	}), func(s *seams) {
		s.relay = func(ctx context.Context, w http.ResponseWriter, resp *http.Response, opts gateway.RelayOptions) (gateway.RelayResult, error) {
			options = append(options, opts)
			return gateway.RelayResult{TerminalState: gateway.TerminalCompleted, CommitState: gateway.CommitYes, DownstreamStatus: 200, UpstreamStatus: 200, StartedAt: time.Now(), FinishedAt: time.Now()}, nil
		}
	})
	protocolProvider(t, d, map[string]protocol.ID{"fake": protocol.Gemini, "b": protocol.Gemini})
	w := httptest.NewRecorder()
	body := []byte(`{"contents":[{"role":"user","parts":[{"text":"synthetic"}]}]}`)
	_ = d.DispatchRequest(context.Background(), w, configured.RequestContext{EndpointID: "build", Resource: string(protocol.Gemini), Protocol: protocol.Gemini, Stream: true}, http.Header{"X-Session-Id": {"provisional-gemini"}}, body)
	if len(options) != 1 || options[0].Provisional || options[0].AbortBeforeSemantic != nil {
		t.Fatalf("Gemini stream entered provisional: %+v", options)
	}
}

func TestProvisionalChatErrorEventSwitchesAndCools(t *testing.T) {
	var calls atomic.Int32
	d, st := attemptDispatcher(t, 2, roundTripFunc(func(*http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			return sseUpstream("data: {\"error\":{\"message\":\"synthetic\",\"code\":429}}\n\n"), nil
		}
		return sseUpstream(chatRoleFrame + chatContentFrame + chatFinishFrame + chatDoneFrame), nil
	}))
	w, err := failoverDispatch(d, context.Background(), true)
	if err != nil || w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "hello-from-b") {
		t.Fatalf("terminal: status=%d err=%v body=%q", w.Code, err, w.Body.String())
	}
	waitCompletionIdle(t, d.queue)
	rows, readErr := st.ReadAttempts(context.Background(), requestIDOne())
	if readErr != nil || len(rows) != 2 || rows[0].ErrorCode == nil || *rows[0].ErrorCode != gateway.CodeStreamFailed {
		t.Fatalf("attempt rows: %+v %v", rows, readErr)
	}
	state := d.health.State(fakeHealthIdentity(t, d, "fake", "large", "C1_FAKE_SECRET"))
	if state.State != "cooling" || state.RetryAt == nil {
		t.Fatalf("stream error did not cool T30: %+v", state)
	}
}

func TestProvisionalFinalCandidateErrorEndsStream(t *testing.T) {
	var calls atomic.Int32
	d, _ := attemptDispatcher(t, 2, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			pr, pw := io.Pipe()
			go func() {
				_, _ = pw.Write([]byte(chatRoleFrame))
				time.Sleep(10 * time.Millisecond)
				_ = pw.CloseWithError(errors.New("synthetic reset"))
			}()
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: pr}, nil
		}
		return hotResponse(http.StatusServiceUnavailable, `{"error":"synthetic"}`), nil
	}))
	w, err := failoverDispatch(d, context.Background(), true)
	if err == nil || w.Code != http.StatusOK || calls.Load() != 2 {
		t.Fatalf("terminal: status=%d calls=%d err=%v", w.Code, calls.Load(), err)
	}
	if strings.Contains(w.Body.String(), `"error"`) {
		t.Fatalf("final candidate wrote a JSON error into the committed stream:\n%s", w.Body.String())
	}
}

func TestProvisionalResponsesErrorEventSwitches(t *testing.T) {
	encoder, err := protocol.NewEncoder(protocol.OpenAIResponses)
	if err != nil {
		t.Fatal(err)
	}
	created, err := encoder.Encode(protocol.Event{Kind: protocol.EventStart, ID: "resp-error-switch", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	errorBody := append(append([]byte{}, created...), []byte("data: {\"type\":\"error\",\"code\":\"rate_limit_exceeded\",\"message\":\"synthetic\"}\n\n")...)
	good := nativeUpstream(t, protocol.OpenAIResponses, []protocol.Event{
		{Kind: protocol.EventStart, ID: "resp-b", Model: "m"},
		{Kind: protocol.EventText, ItemIndex: 0, Text: "hello-from-b"},
		{Kind: protocol.EventFinish, Finish: protocol.FinishStop},
	}, true)
	var calls atomic.Int32
	d, _ := attemptDispatcher(t, 2, roundTripFunc(func(*http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			return nativeUpstreamBody(protocol.OpenAIResponses, errorBody), nil
		}
		return good, nil
	}))
	protocolProvider(t, d, map[string]protocol.ID{"fake": protocol.OpenAIResponses, "b": protocol.OpenAIResponses})
	w := httptest.NewRecorder()
	body := []byte(`{"model":"build","input":[{"role":"user","content":[{"type":"input_text","text":"synthetic"}]}],"stream":true}`)
	err = d.DispatchRequest(context.Background(), w, configured.RequestContext{EndpointID: "build", Resource: string(protocol.OpenAIResponses), Protocol: protocol.OpenAIResponses, Stream: true}, http.Header{"X-Session-Id": {"provisional-responses-error"}}, body)
	if err != nil || w.Code != http.StatusOK || calls.Load() != 2 {
		t.Fatalf("terminal: status=%d calls=%d err=%v body=%q", w.Code, calls.Load(), err, w.Body.String())
	}
	out := w.Body.String()
	if strings.Count(out, "event: response.created") != 1 || !strings.Contains(out, "hello-from-b") || strings.Contains(out, "event: error") {
		t.Fatalf("Responses switch stream is not one clean stream:\n%s", out)
	}
}

func TestProvisionalAnthropicErrorEventSwitches(t *testing.T) {
	encoder, err := protocol.NewEncoder(protocol.AnthropicMessages)
	if err != nil {
		t.Fatal(err)
	}
	start, err := encoder.Encode(protocol.Event{Kind: protocol.EventStart, ID: "msg-error-switch", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	errorBody := append(append([]byte{}, start...), []byte("data: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"synthetic\"}}\n\n")...)
	good := nativeUpstream(t, protocol.AnthropicMessages, []protocol.Event{
		{Kind: protocol.EventStart, ID: "msg-b", Model: "m"},
		{Kind: protocol.EventText, ItemIndex: 0, Text: "hello-from-b"},
		{Kind: protocol.EventFinish, Finish: protocol.FinishStop},
	}, true)
	var calls atomic.Int32
	d, _ := attemptDispatcher(t, 2, roundTripFunc(func(*http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			return nativeUpstreamBody(protocol.AnthropicMessages, errorBody), nil
		}
		return good, nil
	}))
	protocolProvider(t, d, map[string]protocol.ID{"fake": protocol.AnthropicMessages, "b": protocol.AnthropicMessages})
	w := httptest.NewRecorder()
	body := []byte(`{"model":"build","max_tokens":128,"messages":[{"role":"user","content":"synthetic"}],"stream":true}`)
	err = d.DispatchRequest(context.Background(), w, configured.RequestContext{EndpointID: "build", Resource: string(protocol.AnthropicMessages), Protocol: protocol.AnthropicMessages, Stream: true}, http.Header{"X-Session-Id": {"provisional-anthropic-error"}}, body)
	if err != nil || w.Code != http.StatusOK || calls.Load() != 2 {
		t.Fatalf("terminal: status=%d calls=%d err=%v body=%q", w.Code, calls.Load(), err, w.Body.String())
	}
	out := w.Body.String()
	if strings.Count(out, "event: message_start") != 1 || !strings.Contains(out, "hello-from-b") || strings.Contains(out, "event: error") {
		t.Fatalf("Anthropic switch stream is not one clean stream:\n%s", out)
	}
}

func TestProvisionalSentFieldErrorEventDoesNotSwitchOrCool(t *testing.T) {
	var calls atomic.Int32
	d, st := attemptDispatcher(t, 2, roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return sseUpstream("data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\"}}]}\n\n" +
			"data: {\"error\":{\"code\":\"unsupported_parameter\",\"param\":\"stream_options\"}}\n\n"), nil
	}), func(s *seams) { s.keepaliveInterval = 5 * time.Millisecond })
	w := httptest.NewRecorder()
	raw := []byte(`{"model":"build","messages":[{"role":"user","content":"x"}],"stream":true,"stream_options":{"include_usage":true}}`)
	err := d.DispatchRequest(context.Background(), w, configured.RequestContext{Resource: "chat"}, http.Header{"X-Session-Id": {"provisional-sent-field"}}, raw)
	if err == nil || w.Code != http.StatusOK || calls.Load() != 1 {
		t.Fatalf("sent-field rejection switched: status=%d calls=%d err=%v body=%q", w.Code, calls.Load(), err, w.Body.String())
	}
	if strings.Contains(w.Body.String(), `"error"`) || strings.Contains(w.Body.String(), `"unsupported_parameter"`) {
		t.Fatalf("sent-field rejection wrote an error frame:\n%s", w.Body.String())
	}
	waitCompletionIdle(t, d.queue)
	rows, readErr := st.ReadAttempts(context.Background(), requestIDOne())
	if readErr != nil || len(rows) != 1 {
		t.Fatalf("sent-field rejection attempts: %+v %v", rows, readErr)
	}
	state := d.health.State(fakeHealthIdentity(t, d, "fake", "large", "C1_FAKE_SECRET"))
	if state.State == "cooling" {
		t.Fatalf("sent-field rejection cooled the target: %+v", state)
	}
}

// TestProvisionalAttemptPersistedBeforeNextSend proves the failed attempt's
// durable row exists before the next candidate reaches the upstream.
func TestProvisionalAttemptPersistedBeforeNextSend(t *testing.T) {
	var calls atomic.Int32
	var persistedBeforeB atomic.Bool
	var d *Dispatcher
	d, _ = attemptDispatcher(t, 2, roundTripFunc(func(*http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			pr, pw := io.Pipe()
			go func() {
				_, _ = pw.Write([]byte(chatRoleFrame))
				time.Sleep(10 * time.Millisecond)
				_ = pw.CloseWithError(errors.New("synthetic reset"))
			}()
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: pr}, nil
		}
		rows, err := d.store.ReadAttempts(context.Background(), requestIDOne())
		if err == nil && len(rows) >= 1 && rows[0].Status == "failed" && rows[0].ErrorCode != nil && *rows[0].ErrorCode == gateway.CodeUpstreamReadFailed {
			persistedBeforeB.Store(true)
		}
		return sseUpstream(chatRoleFrame + chatContentFrame + chatFinishFrame + chatDoneFrame), nil
	}), func(s *seams) { s.keepaliveInterval = 5 * time.Millisecond })
	w, err := failoverDispatch(d, context.Background(), true)
	if err != nil || w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "hello-from-b") {
		t.Fatalf("terminal: status=%d err=%v body=%q", w.Code, err, w.Body.String())
	}
	if !persistedBeforeB.Load() {
		t.Fatal("attempt A was not durable before the next candidate was sent")
	}
}

func TestProvisionalResponsesReadFailureSwitchesCoherently(t *testing.T) {
	var calls atomic.Int32
	d, _ := attemptDispatcher(t, 2, roundTripFunc(func(*http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			desc, _ := protocol.Lookup(protocol.OpenAIResponses)
			pr, pw := io.Pipe()
			go func() {
				encoder, _ := protocol.NewEncoder(protocol.OpenAIResponses)
				start, _ := encoder.Encode(protocol.Event{Kind: protocol.EventStart, ID: "resp-a", Model: "m"})
				_, _ = pw.Write(start)
				time.Sleep(10 * time.Millisecond)
				_ = pw.CloseWithError(errors.New("synthetic reset"))
			}()
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {desc.StreamContentType}}, Body: pr}, nil
		}
		return nativeUpstream(t, protocol.OpenAIResponses, []protocol.Event{
			{Kind: protocol.EventStart, ID: "resp-b", Model: "m"},
			{Kind: protocol.EventText, ItemIndex: 0, Text: "hello-from-b"},
			{Kind: protocol.EventFinish, Finish: protocol.FinishStop},
		}, true), nil
	}), func(s *seams) { s.keepaliveInterval = 5 * time.Millisecond })
	protocolProvider(t, d, map[string]protocol.ID{"fake": protocol.OpenAIResponses, "b": protocol.OpenAIResponses})
	w := httptest.NewRecorder()
	body := []byte(`{"model":"build","input":[{"role":"user","content":[{"type":"input_text","text":"synthetic"}]}],"stream":true}`)
	err := d.DispatchRequest(context.Background(), w, configured.RequestContext{EndpointID: "build", Resource: string(protocol.OpenAIResponses), Protocol: protocol.OpenAIResponses, Stream: true}, http.Header{"X-Session-Id": {"provisional-responses-read"}}, body)
	if err != nil || w.Code != http.StatusOK || calls.Load() != 2 {
		t.Fatalf("terminal: status=%d calls=%d err=%v body=%q", w.Code, calls.Load(), err, w.Body.String())
	}
	out := w.Body.String()
	if strings.Count(out, "event: response.created") != 1 || !strings.Contains(out, "hello-from-b") || strings.Contains(out, "event: error") {
		t.Fatalf("Responses switch is not one coherent stream:\n%s", out)
	}
	sequences, responseIDs, terminal := responsesStreamFacts(t, out)
	if terminal != "response.completed" {
		t.Fatalf("terminal event = %q, want response.completed", terminal)
	}
	if len(responseIDs) == 0 {
		t.Fatal("no response ID was delivered")
	}
	for _, id := range responseIDs[1:] {
		if id != responseIDs[0] {
			t.Fatalf("response IDs = %v, want one coherent ID", responseIDs)
		}
	}
	for i, seq := range sequences {
		if seq != i {
			t.Fatalf("sequence_number[%d] = %d, want %d", i, seq, i)
		}
	}
}

// responsesStreamFacts extracts the delivered data-event sequence numbers, the
// response IDs and the terminal event type from one Responses SSE body.
func responsesStreamFacts(t *testing.T, body string) ([]int, []string, string) {
	t.Helper()
	var sequences []int
	var ids []string
	terminal := ""
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var event struct {
			Type           string `json:"type"`
			SequenceNumber int    `json:"sequence_number"`
			Response       struct {
				ID string `json:"id"`
			} `json:"response"`
		}
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &event); err != nil {
			continue
		}
		sequences = append(sequences, event.SequenceNumber)
		if event.Response.ID != "" && (strings.HasPrefix(event.Type, "response.") && (event.Type == "response.created" || event.Type == "response.completed")) {
			ids = append(ids, event.Response.ID)
		}
		if event.Type == "response.completed" {
			terminal = event.Type
		}
	}
	return sequences, ids, terminal
}

func TestProvisionalAnthropicReadFailureSwitches(t *testing.T) {
	var calls atomic.Int32
	d, _ := attemptDispatcher(t, 2, roundTripFunc(func(*http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			desc, _ := protocol.Lookup(protocol.AnthropicMessages)
			pr, pw := io.Pipe()
			go func() {
				encoder, _ := protocol.NewEncoder(protocol.AnthropicMessages)
				start, _ := encoder.Encode(protocol.Event{Kind: protocol.EventStart, ID: "msg-a", Model: "m"})
				_, _ = pw.Write(start)
				time.Sleep(10 * time.Millisecond)
				_ = pw.CloseWithError(errors.New("synthetic reset"))
			}()
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {desc.StreamContentType}}, Body: pr}, nil
		}
		return nativeUpstream(t, protocol.AnthropicMessages, []protocol.Event{
			{Kind: protocol.EventStart, ID: "msg-b", Model: "m"},
			{Kind: protocol.EventText, ItemIndex: 0, Text: "hello-from-b"},
			{Kind: protocol.EventFinish, Finish: protocol.FinishStop},
		}, true), nil
	}), func(s *seams) { s.keepaliveInterval = 5 * time.Millisecond })
	protocolProvider(t, d, map[string]protocol.ID{"fake": protocol.AnthropicMessages, "b": protocol.AnthropicMessages})
	w := httptest.NewRecorder()
	body := []byte(`{"model":"build","max_tokens":128,"messages":[{"role":"user","content":"synthetic"}],"stream":true}`)
	err := d.DispatchRequest(context.Background(), w, configured.RequestContext{EndpointID: "build", Resource: string(protocol.AnthropicMessages), Protocol: protocol.AnthropicMessages, Stream: true}, http.Header{"X-Session-Id": {"provisional-anthropic-read"}}, body)
	if err != nil || w.Code != http.StatusOK || calls.Load() != 2 {
		t.Fatalf("terminal: status=%d calls=%d err=%v body=%q", w.Code, calls.Load(), err, w.Body.String())
	}
	out := w.Body.String()
	if strings.Count(out, "event: message_start") != 1 || !strings.Contains(out, "hello-from-b") || strings.Contains(out, "event: error") {
		t.Fatalf("Anthropic switch is not one coherent stream:\n%s", out)
	}
}

func TestProvisionalNativeFinalCandidateErrorEndsStream(t *testing.T) {
	for _, id := range []protocol.ID{protocol.OpenAIResponses, protocol.AnthropicMessages} {
		t.Run(string(id), func(t *testing.T) {
			var calls atomic.Int32
			d, st := attemptDispatcher(t, 2, roundTripFunc(func(*http.Request) (*http.Response, error) {
				if calls.Add(1) == 1 {
					desc, _ := protocol.Lookup(id)
					pr, pw := io.Pipe()
					go func() {
						encoder, _ := protocol.NewEncoder(id)
						start, _ := encoder.Encode(protocol.Event{Kind: protocol.EventStart, ID: "first", Model: "m"})
						_, _ = pw.Write(start)
						time.Sleep(10 * time.Millisecond)
						_ = pw.CloseWithError(errors.New("synthetic reset"))
					}()
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {desc.StreamContentType}}, Body: pr}, nil
				}
				return hotResponse(http.StatusServiceUnavailable, `{"error":"synthetic"}`), nil
			}), func(s *seams) { s.keepaliveInterval = 5 * time.Millisecond })
			protocolProvider(t, d, map[string]protocol.ID{"fake": id, "b": id})
			w := httptest.NewRecorder()
			var body []byte
			var rc configured.RequestContext
			switch id {
			case protocol.OpenAIResponses:
				body = []byte(`{"model":"build","input":[{"role":"user","content":[{"type":"input_text","text":"x"}]}],"stream":true}`)
				rc = configured.RequestContext{EndpointID: "build", Resource: string(id), Protocol: id, Stream: true}
			case protocol.AnthropicMessages:
				body = []byte(`{"model":"build","max_tokens":128,"messages":[{"role":"user","content":"x"}],"stream":true}`)
				rc = configured.RequestContext{EndpointID: "build", Resource: string(id), Protocol: id, Stream: true}
			}
			err := d.DispatchRequest(context.Background(), w, rc, http.Header{"X-Session-Id": {"provisional-native-final"}}, body)
			if err == nil || w.Code != http.StatusOK || calls.Load() != 2 {
				t.Fatalf("terminal: status=%d calls=%d err=%v body=%q", w.Code, calls.Load(), err, w.Body.String())
			}
			if strings.Contains(w.Body.String(), `"error"`) || strings.Contains(w.Body.String(), "event: error") {
				t.Fatalf("final candidate wrote an error frame into the fixed 200 stream:\n%s", w.Body.String())
			}
			waitCompletionIdle(t, d.queue)
			rows, readErr := st.ReadAttempts(context.Background(), requestIDOne())
			if readErr != nil || len(rows) != 2 || rows[1].UpstreamStatus == nil || *rows[1].UpstreamStatus != http.StatusServiceUnavailable {
				t.Fatalf("native final attempts: %+v %v", rows, readErr)
			}
		})
	}
}

// failingStreamWriter accepts the provisional header but fails every body
// write, so the keepalive cannot reach the client.
type failingStreamWriter struct {
	header http.Header
	mu     sync.Mutex
	status int
	body   strings.Builder
	failOn <-chan struct{} // nil fails immediately; otherwise wait until this signal
}

func (w *failingStreamWriter) Header() http.Header { return w.header }
func (w *failingStreamWriter) WriteHeader(status int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.status == 0 {
		w.status = status
	}
}
func (w *failingStreamWriter) Write(p []byte) (int, error) {
	if w.failOn != nil {
		select {
		case <-w.failOn:
		default:
			return len(p), nil
		}
	}
	return 0, errors.New("synthetic downstream write")
}
func (w *failingStreamWriter) FlushError() error { return nil }
func (w *failingStreamWriter) snapshot() (int, string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.status, w.body.String()
}

func TestProvisionalKeepaliveFailureReturningEOFDoesNotSwitchOrCool(t *testing.T) {
	var calls atomic.Int32
	body := &closeEOFBody{strings.NewReader(chatRoleFrame), make(chan struct{}), make(chan struct{})}
	d, st := attemptDispatcher(t, 2, roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		resp := sseUpstream("")
		resp.Body = body
		return resp, nil
	}), func(s *seams) { s.keepaliveInterval = 5 * time.Millisecond })
	w := &failingStreamWriter{header: make(http.Header), failOn: body.waiting}
	raw := []byte(`{"model":"build","messages":[{"role":"user","content":"x"}],"stream":true}`)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	err := d.DispatchRequest(ctx, w, configured.RequestContext{Resource: "chat"}, http.Header{"X-Session-Id": {"provisional-keepalive-failure"}}, raw)
	var appErr *Error
	if !errors.As(err, &appErr) || appErr.Code != gateway.CodeDownstreamWriteFailed || calls.Load() != 1 {
		t.Fatalf("keepalive failure: calls=%d err=%#v", calls.Load(), err)
	}
	status, out := w.snapshot()
	if status != http.StatusOK || strings.Contains(out, "hello-from-b") {
		t.Fatalf("downstream = %d %q, want a fixed 200 with no switched body", status, out)
	}
	state := d.health.State(fakeHealthIdentity(t, d, "fake", "large", "C1_FAKE_SECRET"))
	if state.State == "cooling" || state.Errors != 0 {
		t.Fatalf("keepalive failure cooled the target: %+v", state)
	}
	waitCompletionIdle(t, d.queue)
	rows, readErr := st.ReadAttempts(context.Background(), requestIDOne())
	if readErr != nil || len(rows) != 1 || rows[0].ErrorCode == nil || *rows[0].ErrorCode != gateway.CodeDownstreamWriteFailed || rows[0].CommitState != "no" {
		t.Fatalf("attempt rows: %+v %v", rows, readErr)
	}
}

func TestProvisionalKeepaliveFailureCancelsNextHeaderWait(t *testing.T) {
	bWaiting := make(chan struct{})
	var calls atomic.Int32
	d, st := attemptDispatcher(t, 3, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch calls.Add(1) {
		case 1:
			return sseUpstream(chatRoleFrame), nil // A really truncates; switching and cooling A is correct.
		case 2:
			close(bWaiting)
			<-r.Context().Done()
			return nil, r.Context().Err()
		default:
			return sseUpstream(chatContentFrame + chatFinishFrame + chatDoneFrame), nil
		}
	}), func(s *seams) { s.keepaliveInterval = 5 * time.Millisecond })
	w := &failingStreamWriter{header: make(http.Header), failOn: bWaiting}
	raw := []byte(`{"model":"build","messages":[{"role":"user","content":"x"}],"stream":true}`)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	err := d.DispatchRequest(ctx, w, configured.RequestContext{Resource: "chat"}, http.Header{"X-Session-Id": {"provisional-keepalive-headers"}}, raw)
	var appErr *Error
	if ctx.Err() != nil || !errors.As(err, &appErr) || appErr.Code != gateway.CodeDownstreamWriteFailed || calls.Load() != 2 {
		t.Fatalf("B's header wait did not end as a downstream failure: calls=%d err=%v ctx=%v", calls.Load(), err, ctx.Err())
	}
	waitCompletionIdle(t, d.queue)
	rows, readErr := st.ReadAttempts(context.Background(), requestIDOne())
	if readErr != nil || len(rows) != 2 || rows[0].ErrorCode == nil || *rows[0].ErrorCode != gateway.CodeStreamTruncated || rows[1].ErrorCode == nil || *rows[1].ErrorCode != gateway.CodeDownstreamWriteFailed || rows[1].CommitState != "no" {
		t.Fatalf("attempt rows: %+v %v", rows, readErr)
	}
	if state := d.health.State(fakeHealthIdentity(t, d, "b", "large", "KEY_b")); state.State == "cooling" || state.Errors != 0 {
		t.Fatalf("downstream failure cooled B: %+v", state)
	}
}

func TestProvisionalAllocationAdvancesToNextMember(t *testing.T) {
	f := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, allocationSequentialAB(), 2), 50*time.Millisecond, func(s *seams) {
		s.keepaliveInterval = 5 * time.Millisecond
	})
	f.transport.set(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "a.invalid" {
			pr, pw := io.Pipe()
			go func() {
				_, _ = pw.Write([]byte(chatRoleFrame))
				time.Sleep(10 * time.Millisecond)
				_ = pw.CloseWithError(errors.New("synthetic reset"))
			}()
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: pr}, nil
		}
		return sseUpstream(chatRoleFrame + chatContentFrame + chatFinishFrame + chatDoneFrame), nil
	})
	w := httptest.NewRecorder()
	raw := []byte(`{"model":"build","messages":[{"role":"user","content":"synthetic"}],"stream":true}`)
	err := f.d.DispatchRequest(context.Background(), w, configured.RequestContext{Resource: "chat"}, http.Header{"X-Session-Id": {"provisional-allocation"}}, raw)
	if err != nil || w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "hello-from-b") {
		t.Fatalf("allocation provisional terminal: status=%d err=%v hosts=%v body=%q", w.Code, err, f.transport.hosts, w.Body.String())
	}
	waitCompletionIdle(t, f.d.queue)
	if f.transport.count("a.invalid") != 1 || f.transport.count("b.invalid") != 1 {
		t.Fatalf("allocation sends = %v", f.transport.hosts)
	}
	detail := f.history("provisional-allocation")
	if len(detail.Attempts) != 2 || detail.Attempts[0].Provider != "a" || detail.Attempts[1].Provider != "b" {
		t.Fatalf("allocation attempts = %+v", detail.Attempts)
	}
	record, readErr := f.st.LoadAllocationRecord(context.Background(), detail.Request.RequestID)
	if readErr != nil || record == nil || len(record.Attempts) != 2 || record.Attempts[0].Scope != "allocation" || record.Attempts[1].Scope != "allocation" {
		t.Fatalf("allocation record = %+v %v", record, readErr)
	}
}

// TestProvisionalSingleMemberAllocationErrorKeepsLocal502 covers the frozen
// allocation cursor with no real next member: the attempt must not write a
// provisional 200 header, so an early upstream error still yields the ordinary
// JSON 502 instead of an empty committed stream.
func TestProvisionalSingleMemberAllocationErrorKeepsLocal502(t *testing.T) {
	for _, nestedDuplicate := range []bool{false, true} {
		name := "single"
		if nestedDuplicate {
			name = "nested_duplicate"
		}
		t.Run(name, func(t *testing.T) { testProvisionalSingleMemberAllocation(t, nestedDuplicate) })
	}
}

func testProvisionalSingleMemberAllocation(t *testing.T, nestedDuplicate bool) {
	single := []routepolicy.Group{{
		ID: "pool", Name: "Pool", Kind: routepolicy.KindAllocation, Mode: "sequential",
		Members: []routepolicy.Card{{Provider: "a"}},
	}}
	if nestedDuplicate {
		single[0].Members = append(single[0].Members, routepolicy.Card{Group: "wrapped"})
		single = append(single, routepolicy.Group{ID: "wrapped", Name: "Wrapped", Kind: routepolicy.KindFailover, Members: []routepolicy.Card{{Provider: "a"}}})
	}
	f := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, single, 2), 50*time.Millisecond)
	var calls atomic.Int32
	f.transport.set(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return sseUpstream("data: {\"error\":{\"message\":\"synthetic\",\"code\":429}}\n\n"), nil
	})
	w := httptest.NewRecorder()
	raw := []byte(`{"model":"build","messages":[{"role":"user","content":"synthetic"}],"stream":true}`)
	err := f.d.DispatchRequest(context.Background(), w, configured.RequestContext{Resource: "chat"}, http.Header{"X-Session-Id": {"provisional-single-member"}}, raw)
	if err == nil || w.Code != http.StatusBadGateway {
		t.Fatalf("single-member early error: status=%d err=%v body=%q", w.Code, err, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"error"`) {
		t.Fatalf("single-member early error lost its JSON error body:\n%s", w.Body.String())
	}
	if calls.Load() != 1 || f.transport.count("a.invalid") != 1 {
		t.Fatalf("single-member sends = %v calls=%d", f.transport.hosts, calls.Load())
	}
	waitCompletionIdle(t, f.d.queue)
	rows, readErr := f.st.ReadAttempts(context.Background(), f.history("provisional-single-member").Request.RequestID)
	if readErr != nil || len(rows) != 1 || rows[0].CommitState != "yes" {
		t.Fatalf("single-member attempt rows: %+v %v", rows, readErr)
	}
}
