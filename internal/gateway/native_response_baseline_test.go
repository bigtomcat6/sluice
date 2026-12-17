package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"sluice/internal/configured"
	"sluice/internal/platform"
	"sluice/internal/protocol"
	"sluice/internal/reasoningcarry"
	"sluice/internal/upstream"
)

// A Responses message phase can arrive after its text and after a later tool
// call already exposed a durable replacement ID. The carry must persist that
// late update against the issued text position before the terminal repeats it.
// The staged stream therefore proves the replacement ID is readable with its
// text and no phase, then that the late phase is durable, and only then sends
// response.completed so a terminal-only fallback cannot mask the bug.
func TestReasoningCarryResponsesLatePhasePersists(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		state := filepath.Join(t.TempDir(), "state")
		if err := platform.EnsurePrivateDir(state); err != nil {
			t.Fatal(err)
		}
		store, err := reasoningcarry.Open(state)
		if err != nil {
			t.Fatal(err)
		}
		route := configured.Route{
			EndpointID: "chat-link", ProviderID: "official", API: "openai-responses",
			BaseURL: "https://api.openai.com/v1", ModelID: "gpt-5.2", UpstreamModel: "gpt-5.2",
			Limit: configured.Limit{Output: 4096},
		}
		owner := func(string) (string, error) { return "test-owner", nil }
		first, err := ValidateRequest([]byte(`{"model":"chat-link","stream":true,"reasoning_effort":"high","messages":[{"role":"user","content":"start"}]}`))
		if err != nil {
			t.Fatal(err)
		}
		if err := AdmitReasoningCarry(&first, store, route.EndpointID, owner); err != nil {
			t.Fatal(err)
		}
		selected, err := ValidateSelectedRequestResult(first, route)
		if err != nil {
			t.Fatal(err)
		}
		capture, _, err := first.Carry.ForSend(route, selected.Body)
		if err != nil || capture == nil {
			t.Fatalf("carry not prepared: %v", err)
		}

		const original = "call_late_original"
		pr, pw := io.Pipe()
		t.Cleanup(func() { _ = pr.Close(); _ = pw.Close() })
		recorder := newSignalRecorder()
		type outcome struct {
			result RelayResult
			err    error
		}
		done := make(chan outcome, 1)
		go func() {
			result, relayErr := Relay(context.Background(), recorder, nativeStreamResponseWithBody(t, protocol.OpenAIResponses, pr), RelayOptions{
				RequestID: testRequestID, ClientProtocol: protocol.OpenAIChat, UpstreamProtocol: protocol.OpenAIResponses,
				ExpectedStream: true, Carry: capture,
			})
			done <- outcome{result: result, err: relayErr}
		}()
		write := func(part string) {
			t.Helper()
			if _, err := io.WriteString(pw, part); err != nil {
				t.Fatal(err)
			}
		}

		write(strings.Join([]string{
			`data: {"type":"response.created","response":{"id":"resp_late","model":"gpt-5.2","status":"in_progress","output":[]}}` + "\n\n",
			`data: {"type":"response.output_item.added","output_index":0,"item":{"type":"reasoning","id":"rs_late","summary":[]}}` + "\n\n",
			`data: {"type":"response.output_item.done","output_index":0,"item":{"type":"reasoning","id":"rs_late","summary":[],"encrypted_content":"sealed_late"}}` + "\n\n",
			`data: {"type":"response.output_item.added","output_index":1,"item":{"type":"message","id":"msg_late","role":"assistant","status":"in_progress","content":[]}}` + "\n\n",
			`data: {"type":"response.output_text.delta","item_id":"msg_late","output_index":1,"content_index":0,"delta":"work"}` + "\n\n",
			`data: {"type":"response.output_item.added","output_index":2,"item":{"type":"function_call","id":"fc_late","call_id":"` + original + `","name":"look","arguments":"","status":"in_progress"}}` + "\n\n",
		}, ""))
		synctest.Wait()
		var replacement string
		for _, token := range strings.Split(recorder.Body.String(), `"`) {
			if reasoningcarry.ValidID(token) {
				replacement = token
				break
			}
		}
		if replacement == "" {
			t.Fatal("relay did not deliver a durable replacement call ID")
		}
		record, err := store.Reader().Load(replacement)
		if err != nil || !record.HasText || record.HasPhase || record.Original != original {
			t.Fatalf("replacement id was not readable with text and no phase before the update: record=%+v err=%v", record, err)
		}

		// The phase update is later than the text and the tool replacement ID.
		write(`data: {"type":"response.output_item.done","output_index":1,"item":{"type":"message","id":"msg_late","role":"assistant","status":"completed","phase":"commentary","content":[{"type":"output_text","text":"work","annotations":[]}]}}` + "\n\n")
		synctest.Wait()
		record, err = store.Reader().Load(replacement)
		if err != nil || !record.HasText || !record.HasPhase || record.Phase != "commentary" || record.Original != original {
			t.Fatalf("late phase was not stored before the terminal: record=%+v err=%v", record, err)
		}

		// The terminal repeats the phase. It must not be what made it durable.
		write(`data: {"type":"response.output_item.done","output_index":2,"item":{"type":"function_call","id":"fc_late","call_id":"` + original + `","name":"look","arguments":"{}","status":"completed"}}` + "\n\n")
		write(`data: {"type":"response.completed","response":{"id":"resp_late","model":"gpt-5.2","status":"completed","output":[{"type":"reasoning","id":"rs_late","summary":[],"encrypted_content":"sealed_late"},{"type":"message","id":"msg_late","role":"assistant","status":"completed","phase":"commentary","content":[{"type":"output_text","text":"work","annotations":[]}]},{"type":"function_call","id":"fc_late","call_id":"` + original + `","name":"look","arguments":"{}","status":"completed"}]}}` + "\n\n")
		if err := pw.Close(); err != nil {
			t.Fatal(err)
		}
		out := <-done
		if out.err != nil || !out.result.BusinessSuccess || strings.Contains(recorder.Body.String(), original) {
			t.Fatalf("late-phase stream failed: result=%+v err=%v body=%s", out.result, out.err, recorder.Body.String())
		}
		record, err = store.Reader().Load(replacement)
		if err != nil || !record.HasText || !record.HasPhase || record.Phase != "commentary" || record.Original != original {
			t.Fatalf("late phase was not persisted: record=%+v err=%v", record, err)
		}

		history := fmt.Sprintf(`{"model":"chat-link","stream":false,"reasoning_effort":"high","messages":[{"role":"user","content":"start"},{"role":"assistant","content":"work","tool_calls":[{"id":%q,"type":"function","function":{"name":"look","arguments":"{}"}}]},{"role":"tool","tool_call_id":%q,"content":"ok"}]}`, replacement, replacement)
		next, err := ValidateRequest([]byte(history))
		if err != nil {
			t.Fatal(err)
		}
		if err := AdmitReasoningCarry(&next, store, route.EndpointID, owner); err != nil {
			t.Fatal(err)
		}
		replayed, err := ValidateSelectedRequestResult(next, route)
		if err != nil {
			t.Fatal(err)
		}
		var wire struct {
			Input []struct {
				Type, Role, Phase string
				CallID            string `json:"call_id"`
			}
		}
		if err := json.Unmarshal(replayed.Body, &wire); err != nil {
			t.Fatalf("decode replayed request: %v", err)
		}
		var phase, callID string
		for _, item := range wire.Input {
			switch item.Type {
			case "message":
				if item.Role == "assistant" {
					phase = item.Phase
				}
			case "function_call":
				callID = item.CallID
			}
		}
		if phase != "commentary" || callID != original {
			t.Fatalf("replay phase=%q call=%q, want commentary/%q: %s", phase, callID, original, replayed.Body)
		}
	})
}

// A native privacy restoration that withholds the first content as a candidate
// tail must record FirstTextAt at the later delivered frame, not at the source
// event that carried the withheld text.
func TestNativePrivacyDelayedFirstTextClockPoint(t *testing.T) {
	const value = "NATIVE_PRIVACY_CLOCK_POINT_VALUE_71c4"
	fixture := newPrivacyWordFixture(t, value)
	replacement := fixture.replacement[value]
	body := nativeStreamEvents(t, protocol.OpenAIChat, []protocol.Event{
		{Kind: protocol.EventStart, ID: "chatcmpl-privacy-clock", Model: "m"},
		{Kind: protocol.EventText, ItemIndex: 0, Text: "{{"},
		{Kind: protocol.EventText, ItemIndex: 0, Text: replacement[2:] + " ok"},
		{Kind: protocol.EventUsage, Usage: protocol.Usage{
			InputTokens: nativeInt64(4), OutputTokens: nativeInt64(1000), ReasoningTokens: nativeInt64(0),
		}},
		{Kind: protocol.EventFinish, Finish: protocol.FinishStop},
	}, true)
	stamps := &stampingWriter{recorder: httptest.NewRecorder()}
	result, err := Relay(context.Background(), stamps, nativeStreamResponse(t, protocol.OpenAIChat, body, false), RelayOptions{
		RequestID: testRequestID, ExpectedStream: true, ClientProtocol: protocol.AnthropicMessages,
		UpstreamProtocol: protocol.OpenAIChat, PrivacyRestorer: fixture.restorer,
	})
	if err != nil || result.TerminalState != TerminalCompleted || result.FirstTextAt == nil {
		t.Fatalf("privacy clock relay result=%+v err=%v", result, err)
	}
	last := len(stamps.flushes) - 1
	if last < 1 || result.FirstTextAt.Before(stamps.flushes[last-1]) || !result.FirstTextAt.Before(stamps.flushes[last]) {
		t.Fatalf("first text %v was not recorded at the delivered text frame [%v]", result.FirstTextAt, stamps.flushes)
	}
	requireNoAnswerWindow(t, result, "the first answer text was withheld as a candidate tail")
}

// Required thinking evidence is checked before the first downstream data frame.
// Both cases use the native Chat-to-Messages path, which is the conversion that
// buffers the prefix: text arriving first stays buffered until reasoning is
// observed, and an explicit zero-reasoning terminal is refused without
// delivering that text.
func TestNativeThinkingRequirementDefersFirstClientData(t *testing.T) {
	t.Run("withholds until reasoning arrives", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			pr, pw := io.Pipe()
			t.Cleanup(func() { _ = pr.Close(); _ = pw.Close() })
			resp := nativeStreamResponseWithBody(t, protocol.OpenAIChat, pr)
			recorder := newSignalRecorder()
			done := make(chan RelayResult, 1)
			go func() {
				result, _ := Relay(context.Background(), recorder, resp, RelayOptions{
					RequestID: testRequestID, ExpectedStream: true, ClientProtocol: protocol.AnthropicMessages,
					UpstreamProtocol: protocol.OpenAIChat, ThinkingRequirement: upstream.ThinkingSendRequired,
				})
				done <- result
			}()
			if _, err := pw.Write(answerSSEFrame(`{"id":"chat","model":"m","choices":[{"index":0,"delta":{"content":"premature"}}]}`)); err != nil {
				t.Fatal(err)
			}
			// Wait until the relay has consumed and processed the text and is
			// blocked on its next read; the prefix still must not reach the
			// client without reasoning evidence.
			synctest.Wait()
			select {
			case <-recorder.wrote:
				t.Fatal("client data was written before reasoning evidence")
			default:
			}
			if _, err := pw.Write(answerSSEFrame(`{"id":"chat","model":"m","choices":[{"index":0,"delta":{"reasoning_content":"proof"}}]}`)); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			select {
			case <-recorder.wrote:
			default:
				t.Fatal("verified prefix was not released after reasoning")
			}
			// The Chat decoder requires a finish reason before [DONE], and the
			// Messages encoder needs it for the terminal stop reason.
			if _, err := pw.Write(nativeStreamEvents(t, protocol.OpenAIChat, []protocol.Event{
				{Kind: protocol.EventFinish, Finish: protocol.FinishStop},
			}, true)); err != nil {
				t.Fatal(err)
			}
			if err := pw.Close(); err != nil {
				t.Fatal(err)
			}
			result := <-done
			text, terminal := decodeNativeClientStream(t, protocol.AnthropicMessages, recorder.Body.Bytes())
			if result.TerminalState != TerminalCompleted || !result.BusinessSuccess ||
				text != "premature" || !terminal || !strings.Contains(recorder.Body.String(), "proof") {
				t.Fatalf("verified stream failed: result=%+v text=%q terminal=%v body=%s", result, text, terminal, recorder.Body.String())
			}
		})
	})

	t.Run("zero reasoning refuses before any client data", func(t *testing.T) {
		body := nativeStreamEvents(t, protocol.OpenAIChat, []protocol.Event{
			{Kind: protocol.EventStart, ID: "chatcmpl-zero", Model: "m"},
			{Kind: protocol.EventText, ItemIndex: 0, Text: "must not escape"},
			{Kind: protocol.EventUsage, Usage: protocol.Usage{
				InputTokens: nativeInt64(1), OutputTokens: nativeInt64(5), ReasoningTokens: nativeInt64(0),
			}},
			{Kind: protocol.EventFinish, Finish: protocol.FinishStop},
		}, true)
		recorder := httptest.NewRecorder()
		result, err := Relay(context.Background(), recorder, nativeStreamResponse(t, protocol.OpenAIChat, body, false), RelayOptions{
			RequestID: testRequestID, ExpectedStream: true, ClientProtocol: protocol.AnthropicMessages,
			UpstreamProtocol: protocol.OpenAIChat, ThinkingRequirement: upstream.ThinkingSendRequired,
		})
		if err == nil || result.TerminalState != TerminalFailed || result.ErrorCode != CodeThinkingNotObserved ||
			result.BusinessSuccess || result.FirstSemanticAt != nil {
			t.Fatalf("zero reasoning result=%+v err=%v", result, err)
		}
		errorBody := recorder.Body.String()
		if recorder.Code != http.StatusBadGateway || recorder.Flushed ||
			strings.Contains(errorBody, "must not escape") || strings.Contains(errorBody, "message_start") ||
			strings.Contains(errorBody, "message_stop") || !strings.Contains(errorBody, `"type":"error"`) {
			t.Fatalf("zero reasoning escaped: status=%d body=%s", recorder.Code, errorBody)
		}
	})
}

// Native response limits keep their fixed gateway categories. A frame above
// the default protocol stream frame bound fails before commit, decoder-retained
// output above its bound fails after the already delivered prefix, and an
// upstream non-stream body above the fixed response bound never reaches the
// client.
func TestNativeResponseOverlimitCategories(t *testing.T) {
	t.Run("frame above the default stream frame bound", func(t *testing.T) {
		// Responses-to-Chat is not one of the image-capable Chat source pairs,
		// so it keeps the legacy 1 MiB frame bound.
		body := []byte("data: " + strings.Repeat("x", MaxSSEEventBytes) + "\n\n")
		recorder := httptest.NewRecorder()
		result, err := Relay(context.Background(), recorder, nativeStreamResponse(t, protocol.OpenAIResponses, body, false), RelayOptions{
			RequestID: testRequestID, ExpectedStream: true, ClientProtocol: protocol.OpenAIChat,
			UpstreamProtocol: protocol.OpenAIResponses,
		})
		if err == nil || result.TerminalState != TerminalFailed || result.ErrorCode != CodeSSEEventTooLarge ||
			result.Diagnostic != DiagnosticStream || result.UpstreamStatus != http.StatusOK || result.BusinessSuccess {
			t.Fatalf("frame limit result=%+v err=%v", result, err)
		}
		if recorder.Code != http.StatusBadGateway || recorder.Flushed ||
			strings.Contains(recorder.Body.String(), "[DONE]") || !strings.Contains(recorder.Body.String(), CodeSSEEventTooLarge) {
			t.Fatalf("frame limit escaped: status=%d body=%s", recorder.Code, recorder.Body.String())
		}
	})

	t.Run("retained output above its bound", func(t *testing.T) {
		firstContent := "DELIVERED_CONTENT_" + strings.Repeat("a", 600<<10)
		secondContent := "OVERLIMIT_CONTENT_" + strings.Repeat("b", 500<<10)
		delta := func(text string) string {
			return `data: {"type":"response.output_text.delta","item_id":"msg_over","output_index":0,"content_index":0,"delta":"` + text + `"}` + "\n\n"
		}
		stream := "data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_over\",\"model\":\"m\",\"status\":\"in_progress\",\"output\":[]}}\n\n" +
			delta(firstContent) + delta(secondContent)
		recorder := httptest.NewRecorder()
		result, err := Relay(context.Background(), recorder, nativeStreamResponse(t, protocol.OpenAIResponses, []byte(stream), false), RelayOptions{
			RequestID: testRequestID, ExpectedStream: true, ClientProtocol: protocol.OpenAIChat,
			UpstreamProtocol: protocol.OpenAIResponses,
		})
		if err == nil || result.TerminalState != TerminalFailed || result.ErrorCode != CodeResponseTooLarge ||
			result.Diagnostic != DiagnosticStream || result.UpstreamStatus != http.StatusOK ||
			result.CommitState != CommitYes || result.BusinessSuccess {
			t.Fatalf("output limit result=%+v err=%v", result, err)
		}
		if recorder.Code != http.StatusOK || strings.Contains(recorder.Body.String(), "[DONE]") {
			t.Fatalf("output limit fabricated a terminal: status=%d", recorder.Code)
		}
		// Decode the delivered client bytes so the retained prefix is compared as
		// the exact text the client saw, and the distinct over-limit chunk is
		// proven absent rather than merely inferred from a matching byte.
		decoder, err := protocol.NewDecoder(protocol.OpenAIChat)
		if err != nil {
			t.Fatal(err)
		}
		frames, feedErr := decoder.Feed(recorder.Body.Bytes())
		var delivered strings.Builder
		for _, frame := range frames {
			for _, event := range frame.Events {
				if event.Kind == protocol.EventText {
					delivered.WriteString(event.Text)
				}
			}
		}
		if feedErr == nil || delivered.String() != firstContent {
			t.Fatalf("delivered text=%d bytes above the bound, want %d; decode err=%v", delivered.Len(), len(firstContent), feedErr)
		}
		if bytes.Contains(recorder.Body.Bytes(), []byte(secondContent)) ||
			strings.Contains(recorder.Body.String(), strings.Repeat("b", 32)) {
			t.Fatal("over-limit content reached the client")
		}
	})

	t.Run("non-stream upstream body above its bound", func(t *testing.T) {
		prefix := []byte(`{"id":"chatcmpl-limit","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"`)
		body := io.MultiReader(
			strings.NewReader(string(prefix)),
			io.LimitReader(zeroReader{}, MaxNonStreamResponseBytes+1-int64(len(prefix))),
			strings.NewReader(`"}]}`),
		)
		resp := jsonResponse(nil)
		resp.Body = io.NopCloser(body)
		recorder := httptest.NewRecorder()
		result, err := Relay(context.Background(), recorder, resp, RelayOptions{
			RequestID: testRequestID, ClientProtocol: protocol.AnthropicMessages,
			UpstreamProtocol: protocol.OpenAIChat,
		})
		if err == nil || result.TerminalState != TerminalFailed || result.ErrorCode != CodeResponseTooLarge ||
			result.BusinessSuccess || result.CommitState != CommitNo || recorder.Body.Len() != 0 {
			t.Fatalf("non-stream limit result=%+v err=%v body=%d", result, err, recorder.Body.Len())
		}
	})
}

// A native upstream that becomes silent keeps its already committed prefix and
// reports the idle timeout without a client success terminal; before commit the
// same bound leaves no downstream bytes for the dispatcher to switch from. The
// fake clock makes the idle bound deterministic: the test waits until the relay
// has consumed upstream bytes and stopped reading, then advances time.
func TestNativeStreamIdleTimeoutCategories(t *testing.T) {
	relayTimeout := func(t *testing.T, write func(*io.PipeWriter)) (RelayResult, *httptest.ResponseRecorder) {
		t.Helper()
		var (
			result   RelayResult
			recorder *httptest.ResponseRecorder
		)
		synctest.Test(t, func(t *testing.T) {
			pr, pw := io.Pipe()
			t.Cleanup(func() { _ = pr.Close(); _ = pw.Close() })
			resp := nativeStreamResponseWithBody(t, protocol.OpenAIChat, pr)
			recorder = httptest.NewRecorder()
			done := make(chan RelayResult, 1)
			const idleTimeout = 100 * time.Millisecond
			start := time.Now()
			go func() {
				r, _ := relayWith(context.Background(), recorder, resp, RelayOptions{
					RequestID: testRequestID, ExpectedStream: true, ClientProtocol: protocol.AnthropicMessages,
					UpstreamProtocol: protocol.OpenAIChat,
				}, relayTimeouts{idle: idleTimeout, total: time.Hour, write: time.Second})
				done <- r
			}()
			write(pw)
			// Wait for the relay to block on the silent body before advancing time.
			synctest.Wait()
			result = <-done
			if elapsed := time.Since(start); elapsed != idleTimeout {
				t.Fatalf("relay returned after %v, want idle timeout %v", elapsed, idleTimeout)
			}
		})
		return result, recorder
	}

	t.Run("after committed prefix", func(t *testing.T) {
		result, recorder := relayTimeout(t, func(pw *io.PipeWriter) {
			if _, err := pw.Write(answerSSEFrame(`{"id":"chat","model":"m","choices":[{"index":0,"delta":{"content":"timed"}}]}`)); err != nil {
				t.Error(err)
			}
		})
		body := recorder.Body.String()
		if result.TerminalState != TerminalFailed || result.ErrorCode != CodeUpstreamTimeout ||
			result.Diagnostic != DiagnosticTimeout || result.CommitState != CommitYes ||
			result.UpstreamStatus != http.StatusOK || result.DownstreamStatus != http.StatusOK ||
			!strings.Contains(body, "timed") || strings.Contains(body, "message_stop") {
			t.Fatalf("post-commit timeout result=%+v body=%s", result, body)
		}
	})

	t.Run("before commit", func(t *testing.T) {
		result, recorder := relayTimeout(t, func(pw *io.PipeWriter) {
			if _, err := pw.Write([]byte(": keep-alive\n\n")); err != nil {
				t.Error(err)
			}
		})
		if result.TerminalState != TerminalFailed || result.ErrorCode != CodeUpstreamTimeout ||
			result.Diagnostic != DiagnosticTimeout || result.BusinessSuccess ||
			result.CommitState != CommitNo || recorder.Flushed || recorder.Body.Len() != 0 {
			t.Fatalf("pre-commit timeout result=%+v body=%s", result, recorder.Body.String())
		}
	})
}
