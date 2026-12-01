package gateway

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"sluice/internal/protocol"
	"sluice/internal/usage"
)

func answerSSEFrame(data string) []byte { return []byte("data: " + data + "\n\n") }

func answerDONE() []byte { return []byte("data: [DONE]\n\n") }

// answerChatWire joins raw Chat upstream data frames in order.
func answerChatWire(frames ...[]byte) []byte { return bytes.Join(frames, nil) }

// requireAnswerWindow proves the frozen window matches the same relay facts and
// then proves a later parent coordinate rewrite cannot recompute it.
func requireAnswerWindow(t *testing.T, result RelayResult) {
	t.Helper()
	if result.FirstTextAt == nil {
		t.Fatal("FirstTextAt is nil, want the delivered first answer text")
	}
	if result.AnswerGenerationMS == nil {
		t.Fatalf("AnswerGenerationMS is nil for a certified text answer: %+v", result)
	}
	want := result.FinishedAt.Sub(*result.FirstTextAt).Milliseconds()
	if *result.AnswerGenerationMS != want {
		t.Fatalf("window = %d, want %d", *result.AnswerGenerationMS, want)
	}
	frozen := *result.AnswerGenerationMS
	result.FinishedAt = result.FinishedAt.Add(90 * 1000)
	if *result.AnswerGenerationMS != frozen {
		t.Fatalf("window was recomputed after a parent coordinate rewrite: %d", *result.AnswerGenerationMS)
	}
}

func requireNoAnswerWindow(t *testing.T, result RelayResult, why string) {
	t.Helper()
	if result.AnswerGenerationMS != nil {
		t.Fatalf("AnswerGenerationMS = %d, want nil: %s", *result.AnswerGenerationMS, why)
	}
}

func TestAnswerTPSChatTiming(t *testing.T) {
	mapping := "reasoning"

	t.Run("reasoning then text with a same-source pair", func(t *testing.T) {
		wire := answerChatWire(
			answerSSEFrame(`{"choices":[{"index":0,"delta":{"reasoning":"think"}}]}`),
			answerSSEFrame(`{"choices":[{"index":0,"delta":{"content":"answer"}}]}`),
			answerSSEFrame(`{"choices":[],"usage":{"prompt_tokens":10,"completion_tokens":1000,"completion_tokens_details":{"reasoning_tokens":900}}}`),
			answerDONE(),
		)
		result, rec := relayOK(t, sseResponse(wire), mapping, testRequestID, true)
		requireAnswerWindow(t, result)
		if result.FirstSemanticAt == nil || result.FirstSemanticAt == result.FirstTextAt {
			t.Fatal("reasoning must set FirstSemanticAt, and FirstTextAt must be its own later instant")
		}
		if result.FirstTextAt.Before(*result.FirstSemanticAt) {
			t.Fatalf("first text %v precedes the reasoning semantic instant %v", result.FirstTextAt, result.FirstSemanticAt)
		}
		if got := result.Usage; got == nil || got.Usage.OutputTokens == nil || *got.Usage.OutputTokens != 1000 ||
			got.Usage.ReasoningTokens == nil || *got.Usage.ReasoningTokens != 900 {
			t.Fatalf("usage=%+v", got)
		}
		if !bytes.Contains(rec.Body.Bytes(), []byte("answer")) {
			t.Fatalf("answer text was not delivered: %s", rec.Body.String())
		}
	})

	t.Run("text then tool rejects the window", func(t *testing.T) {
		wire := answerChatWire(
			answerSSEFrame(`{"choices":[{"index":0,"delta":{"content":"answer"}}]}`),
			answerSSEFrame(`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call-1","type":"function","function":{"name":"lookup","arguments":"{}"}}]}}]}`),
			answerSSEFrame(`{"choices":[],"usage":{"prompt_tokens":1,"completion_tokens":2,"completion_tokens_details":{"reasoning_tokens":0}}}`),
			answerDONE(),
		)
		result, _ := relayOK(t, sseResponse(wire), mapping, testRequestID, true)
		if result.FirstTextAt == nil {
			t.Fatal("first delivered answer text must still be recorded")
		}
		requireNoAnswerWindow(t, result, "a tool call disqualifies the text answer stream")
		if result.FirstSemanticAt == nil {
			t.Fatal("legacy tool TTFT must remain set")
		}
	})

	t.Run("tool then text rejects the window", func(t *testing.T) {
		wire := answerChatWire(
			answerSSEFrame(`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call-1","type":"function","function":{"name":"lookup","arguments":"{}"}}]}}]}`),
			answerSSEFrame(`{"choices":[{"index":0,"delta":{"content":"answer"}}]}`),
			answerSSEFrame(`{"choices":[],"usage":{"prompt_tokens":1,"completion_tokens":2,"completion_tokens_details":{"reasoning_tokens":0}}}`),
			answerDONE(),
		)
		result, _ := relayOK(t, sseResponse(wire), mapping, testRequestID, true)
		if result.FirstTextAt == nil {
			t.Fatal("first delivered answer text must still be recorded")
		}
		requireNoAnswerWindow(t, result, "a preceding tool call disqualifies the text answer stream")
	})

	t.Run("empty tool fragment still disqualifies", func(t *testing.T) {
		wire := answerChatWire(
			answerSSEFrame(`{"choices":[{"index":0,"delta":{"content":"answer"}}]}`),
			answerSSEFrame(`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":""}}]}}]}`),
			answerSSEFrame(`{"choices":[],"usage":{"prompt_tokens":1,"completion_tokens":2,"completion_tokens_details":{"reasoning_tokens":0}}}`),
			answerDONE(),
		)
		result, _ := relayOK(t, sseResponse(wire), mapping, testRequestID, true)
		requireNoAnswerWindow(t, result, "an empty tool fragment is still a tool")
	})

	t.Run("several choices are rejected", func(t *testing.T) {
		wire := answerChatWire(
			answerSSEFrame(`{"choices":[{"index":0,"delta":{"content":"a"}},{"index":1,"delta":{"content":"b"}}]}`),
			answerDONE(),
		)
		w := httptest.NewRecorder()
		result, err := Relay(context.Background(), w, sseResponse(wire), relayOpts("", testRequestID, true))
		if err == nil || result.TerminalState != TerminalFailed {
			t.Fatalf("a multi-branch chat frame was accepted: %+v %v", result, err)
		}
		if result.FirstSemanticAt != nil || result.FirstTextAt != nil {
			t.Fatalf("a multi-branch response delivered text timing: %+v", result)
		}
		requireNoAnswerWindow(t, result, "several branches cannot be one answer")
	})

	t.Run("plain JSON content is still text", func(t *testing.T) {
		wire := answerChatWire(
			answerSSEFrame(`{"choices":[{"index":0,"delta":{"content":"{\"a\":1}"}}]}`),
			answerSSEFrame(`{"choices":[],"usage":{"prompt_tokens":1,"completion_tokens":2,"completion_tokens_details":{"reasoning_tokens":0}}}`),
			answerDONE(),
		)
		result, _ := relayOK(t, sseResponse(wire), mapping, testRequestID, true)
		requireAnswerWindow(t, result)
	})

	t.Run("reasoning only records no first text", func(t *testing.T) {
		wire := answerChatWire(
			answerSSEFrame(`{"choices":[{"index":0,"delta":{"reasoning":"only thinking"}}]}`),
			answerSSEFrame(`{"choices":[],"usage":{"completion_tokens":5,"completion_tokens_details":{"reasoning_tokens":5}}}`),
			answerDONE(),
		)
		result, _ := relayOK(t, sseResponse(wire), mapping, testRequestID, true)
		if result.FirstTextAt != nil || result.FirstSemanticAt == nil {
			t.Fatalf("reasoning-only timing: firstText=%v semantic=%v", result.FirstTextAt, result.FirstSemanticAt)
		}
		requireNoAnswerWindow(t, result, "reasoning-only is not a text answer")
	})

	t.Run("role and empty frames record nothing", func(t *testing.T) {
		wire := answerChatWire(
			answerSSEFrame(`{"choices":[{"index":0,"delta":{"role":"assistant","content":""}}]}`),
			answerSSEFrame(`{"choices":[],"usage":{"prompt_tokens":1,"completion_tokens":0,"completion_tokens_details":{"reasoning_tokens":0}}}`),
			answerDONE(),
		)
		result, _ := relayOK(t, sseResponse(wire), mapping, testRequestID, true)
		if result.FirstTextAt != nil {
			t.Fatalf("empty and role frames recorded first text: %v", result.FirstTextAt)
		}
		requireNoAnswerWindow(t, result, "no answer text was delivered")
	})

	t.Run("nonstream has no answer window", func(t *testing.T) {
		body := []byte(`{"choices":[{"index":0,"message":{"role":"assistant","content":"answer"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":2,"completion_tokens_details":{"reasoning_tokens":0}}}`)
		result, _ := relayOK(t, jsonResponse(body), mapping, testRequestID, false)
		if result.FirstTextAt != nil || result.FirstSemanticAt == nil {
			t.Fatalf("nonstream text timing: firstText=%v semantic=%v", result.FirstTextAt, result.FirstSemanticAt)
		}
		requireNoAnswerWindow(t, result, "a non-stream response has no delivery window")
	})

	t.Run("write failure records no first text", func(t *testing.T) {
		wire := answerChatWire(
			answerSSEFrame(`{"choices":[{"index":0,"delta":{"content":"answer"}}]}`),
			answerDONE(),
		)
		result, err := Relay(context.Background(), &failingWriter{}, sseResponse(wire), relayOpts("", testRequestID, true))
		if err == nil || result.FirstTextAt != nil || result.FirstSemanticAt != nil {
			t.Fatalf("failed write recorded text timing: firstText=%v semantic=%v err=%v", result.FirstTextAt, result.FirstSemanticAt, err)
		}
		requireNoAnswerWindow(t, result, "a failed write delivered nothing")
	})

	t.Run("flush failure records no first text", func(t *testing.T) {
		wire := answerChatWire(
			answerSSEFrame(`{"choices":[{"index":0,"delta":{"content":"answer"}}]}`),
			answerDONE(),
		)
		result, err := Relay(context.Background(), &flushFailingWriter{err: errors.New("flush failed")}, sseResponse(wire), relayOpts("", testRequestID, true))
		if err == nil || result.FirstTextAt != nil || result.FirstSemanticAt != nil {
			t.Fatalf("failed flush recorded text timing: firstText=%v semantic=%v err=%v", result.FirstTextAt, result.FirstSemanticAt, err)
		}
		requireNoAnswerWindow(t, result, "a failed flush delivered nothing")
	})

	t.Run("cancellation keeps first text but no window", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		body := &cancelAfterFrameBody{frames: [][]byte{answerSSEFrame(`{"choices":[{"index":0,"delta":{"content":"answer"}}]}`)}, cancel: cancel}
		resp := sseResponse(nil)
		resp.Body = body
		result, err := Relay(ctx, httptest.NewRecorder(), resp, relayOpts("", testRequestID, true))
		if err == nil || result.TerminalState != TerminalCancelled {
			t.Fatalf("terminal=%s err=%v", result.TerminalState, err)
		}
		if result.FirstTextAt == nil {
			t.Fatal("the already delivered first text must be retained")
		}
		requireNoAnswerWindow(t, result, "an incomplete response never certifies a window")
	})

	t.Run("privacy restoration without a retained tail keeps the window", func(t *testing.T) {
		value := "SYNTHETIC_ANSWER_TPS_PRIVACY_VALUE"
		fixture := newPrivacyWordFixture(t, value)
		replacement := fixture.replacement[value]
		wire := answerChatWire(
			answerSSEFrame(`{"choices":[{"index":0,"delta":{"content":"say `+replacement+`"}}]}`),
			answerSSEFrame(`{"choices":[],"usage":{"prompt_tokens":1,"completion_tokens":2,"completion_tokens_details":{"reasoning_tokens":0}}}`),
			answerDONE(),
		)
		result, err := Relay(context.Background(), httptest.NewRecorder(), sseResponse(wire), privacyRelayOpts("", testRequestID, true, fixture.restorer))
		if err != nil {
			t.Fatalf("privacy relay: %v", err)
		}
		requireAnswerWindow(t, result)
	})

	t.Run("privacy leading candidate retention keeps first text but no window", func(t *testing.T) {
		value := "SYNTHETIC_ANSWER_TPS_PRIVACY_VALUE"
		fixture := newPrivacyWordFixture(t, value)
		replacement := fixture.replacement[value]
		// The first content step is only the opening braces of the placeholder,
		// so the restorer withholds it until the next step completes the
		// candidate. The first delivered text therefore arrives later than the
		// upstream content that carried it.
		wire := answerChatWire(
			answerSSEFrame(`{"choices":[{"index":0,"delta":{"content":"{{"}}]}`),
			answerSSEFrame(`{"choices":[{"index":0,"delta":{"content":"`+replacement[2:]+` ok"}}]}`),
			answerSSEFrame(`{"choices":[],"usage":{"prompt_tokens":1,"completion_tokens":2,"completion_tokens_details":{"reasoning_tokens":0}}}`),
			answerDONE(),
		)
		result, err := Relay(context.Background(), httptest.NewRecorder(), sseResponse(wire), privacyRelayOpts("", testRequestID, true, fixture.restorer))
		if err != nil {
			t.Fatalf("privacy relay: %v", err)
		}
		if result.FirstTextAt == nil {
			t.Fatal("the eventually delivered restored text must set first text")
		}
		requireNoAnswerWindow(t, result, "the first answer text was withheld as a candidate tail")
	})

	t.Run("privacy retention after delivered text keeps the window", func(t *testing.T) {
		value := "SYNTHETIC_ANSWER_TPS_PRIVACY_VALUE"
		fixture := newPrivacyWordFixture(t, value)
		replacement := fixture.replacement[value]
		// "hello " is delivered immediately and only the opening braces are
		// withheld, so the real first answer text is not delayed.
		wire := answerChatWire(
			answerSSEFrame(`{"choices":[{"index":0,"delta":{"content":"hello {{"}}]}`),
			answerSSEFrame(`{"choices":[{"index":0,"delta":{"content":"`+replacement[2:]+` ok"}}]}`),
			answerSSEFrame(`{"choices":[],"usage":{"prompt_tokens":1,"completion_tokens":2,"completion_tokens_details":{"reasoning_tokens":0}}}`),
			answerDONE(),
		)
		result, err := Relay(context.Background(), httptest.NewRecorder(), sseResponse(wire), privacyRelayOpts("", testRequestID, true, fixture.restorer))
		if err != nil {
			t.Fatalf("privacy relay: %v", err)
		}
		requireAnswerWindow(t, result)
	})

	t.Run("privacy refusal is the first delivered answer text", func(t *testing.T) {
		const value = "SYNTHETIC_ANSWER_TPS_PRIVACY_VALUE"
		fixture := newPrivacyWordFixture(t, value)
		replacement := fixture.replacement[value]
		// A refusal is answer text and is forwarded without restoration, so it
		// starts the window before the later restored content.
		wire := answerChatWire(
			answerSSEFrame(`{"choices":[{"index":0,"delta":{"refusal":"cannot comply"}}]}`),
			answerSSEFrame(`{"choices":[{"index":0,"delta":{"content":"say `+replacement+`"}}]}`),
			answerSSEFrame(`{"choices":[],"usage":{"prompt_tokens":1,"completion_tokens":2,"completion_tokens_details":{"reasoning_tokens":0}}}`),
			answerDONE(),
		)
		stamps := &stampingWriter{recorder: httptest.NewRecorder()}
		result, err := Relay(context.Background(), stamps, sseResponse(wire), privacyRelayOpts("", testRequestID, true, fixture.restorer))
		if err != nil {
			t.Fatalf("privacy relay: %v", err)
		}
		requireAnswerWindow(t, result)
		if len(stamps.flushes) < 2 {
			t.Fatalf("flushes = %d, want the refusal and content frames", len(stamps.flushes))
		}
		if result.FirstTextAt.Before(stamps.flushes[0]) || !result.FirstTextAt.Before(stamps.flushes[1]) {
			t.Fatalf("first text %v was not recorded at the refusal frame [%v, %v)",
				result.FirstTextAt, stamps.flushes[0], stamps.flushes[1])
		}
		if !bytes.Contains(stamps.recorder.Body.Bytes(), []byte(`"refusal":"cannot comply"`)) {
			t.Fatalf("refusal was not delivered: %s", stamps.recorder.Body.String())
		}
		if !bytes.Contains(stamps.recorder.Body.Bytes(), []byte(value)) {
			t.Fatalf("restored content was not delivered: %s", stamps.recorder.Body.String())
		}
	})

	t.Run("privacy refusal write failure records no first text", func(t *testing.T) {
		value := "SYNTHETIC_ANSWER_TPS_PRIVACY_VALUE"
		fixture := newPrivacyWordFixture(t, value)
		wire := answerChatWire(
			answerSSEFrame(`{"choices":[{"index":0,"delta":{"refusal":"cannot comply"}}]}`),
			answerDONE(),
		)
		result, err := Relay(context.Background(), &flushFailAtWriter{failAt: 1}, sseResponse(wire), privacyRelayOpts("", testRequestID, true, fixture.restorer))
		if err == nil || result.FirstTextAt != nil {
			t.Fatalf("failed refusal flush recorded text timing: firstText=%v err=%v", result.FirstTextAt, err)
		}
		requireNoAnswerWindow(t, result, "a failed refusal flush delivered nothing")
	})

	t.Run("privacy refusal survives a later flush failure", func(t *testing.T) {
		const value = "SYNTHETIC_ANSWER_TPS_PRIVACY_VALUE"
		fixture := newPrivacyWordFixture(t, value)
		replacement := fixture.replacement[value]
		wire := answerChatWire(
			answerSSEFrame(`{"choices":[{"index":0,"delta":{"refusal":"cannot comply"}}]}`),
			answerSSEFrame(`{"choices":[{"index":0,"delta":{"content":"say `+replacement+`"}}]}`),
			answerDONE(),
		)
		result, err := Relay(context.Background(), &flushFailAtWriter{failAt: 2}, sseResponse(wire), privacyRelayOpts("", testRequestID, true, fixture.restorer))
		if err == nil || result.FirstTextAt == nil {
			t.Fatalf("delivered refusal was not recorded before the later flush failure: firstText=%v err=%v", result.FirstTextAt, err)
		}
		requireNoAnswerWindow(t, result, "an incomplete response never certifies a window")
	})

	t.Run("privacy buffering after a delivered refusal keeps the window", func(t *testing.T) {
		const value = "SYNTHETIC_ANSWER_TPS_PRIVACY_VALUE"
		fixture := newPrivacyWordFixture(t, value)
		replacement := fixture.replacement[value]
		// The refusal is already the delivered first answer text, so retaining
		// only the later content candidate tail does not delay the window start.
		wire := answerChatWire(
			answerSSEFrame(`{"choices":[{"index":0,"delta":{"refusal":"cannot comply"}}]}`),
			answerSSEFrame(`{"choices":[{"index":0,"delta":{"content":"{{"}}]}`),
			answerSSEFrame(`{"choices":[{"index":0,"delta":{"content":"`+replacement[2:]+` ok"}}]}`),
			answerSSEFrame(`{"choices":[],"usage":{"prompt_tokens":1,"completion_tokens":2,"completion_tokens_details":{"reasoning_tokens":0}}}`),
			answerDONE(),
		)
		result, err := Relay(context.Background(), httptest.NewRecorder(), sseResponse(wire), privacyRelayOpts("", testRequestID, true, fixture.restorer))
		if err != nil {
			t.Fatalf("privacy relay: %v", err)
		}
		requireAnswerWindow(t, result)
	})

	t.Run("privacy refusal with restored reasoning is the first text", func(t *testing.T) {
		const value = "SYNTHETIC_ANSWER_TPS_PRIVACY_VALUE"
		fixture := newPrivacyWordFixture(t, value)
		replacement := fixture.replacement[value]
		// The refusal travels in the first restored frame's extras, so the
		// following content flush failure must still leave the refusal instant.
		wire := answerChatWire(
			answerSSEFrame(`{"choices":[{"index":0,"delta":{"reasoning_content":"think","refusal":"cannot comply"}}]}`),
			answerSSEFrame(`{"choices":[{"index":0,"delta":{"content":"say `+replacement+`"}}]}`),
			answerDONE(),
		)
		result, err := Relay(context.Background(), &flushFailAtWriter{failAt: 2}, sseResponse(wire), privacyRelayOpts("", testRequestID, true, fixture.restorer))
		if err == nil || result.FirstTextAt == nil {
			t.Fatalf("refusal with restored reasoning was not recorded: firstText=%v err=%v", result.FirstTextAt, err)
		}
		requireNoAnswerWindow(t, result, "an incomplete response never certifies a window")
	})

	t.Run("privacy terminal refusal is the first text", func(t *testing.T) {
		fixture := newPrivacyWordFixture(t, "SYNTHETIC_ANSWER_TPS_PRIVACY_VALUE")
		// A terminal frame with no restorable text delivers its refusal in the
		// metadata frame, which must still establish the first-text instant.
		wire := answerChatWire(
			answerSSEFrame(`{"choices":[{"index":0,"delta":{"refusal":"cannot comply"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":2,"completion_tokens_details":{"reasoning_tokens":0}}}`),
			answerDONE(),
		)
		result, err := Relay(context.Background(), httptest.NewRecorder(), sseResponse(wire), privacyRelayOpts("", testRequestID, true, fixture.restorer))
		if err != nil {
			t.Fatalf("privacy relay: %v", err)
		}
		requireAnswerWindow(t, result)
	})
}

// stampingWriter records the completion instant of every successful flush so a
// test can prove which frame established FirstTextAt.
type stampingWriter struct {
	recorder *httptest.ResponseRecorder
	flushes  []time.Time
}

func (w *stampingWriter) Header() http.Header         { return w.recorder.Header() }
func (w *stampingWriter) WriteHeader(status int)      { w.recorder.WriteHeader(status) }
func (w *stampingWriter) Write(p []byte) (int, error) { return w.recorder.Write(p) }
func (w *stampingWriter) FlushError() error {
	w.flushes = append(w.flushes, time.Now())
	return nil
}

// flushFailAtWriter accepts every write and fails the configured flush only.
type flushFailAtWriter struct {
	header  http.Header
	flushes int
	failAt  int
}

func (w *flushFailAtWriter) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}
func (w *flushFailAtWriter) WriteHeader(int) {}
func (w *flushFailAtWriter) Write(p []byte) (int, error) {
	return len(p), nil
}
func (w *flushFailAtWriter) FlushError() error {
	w.flushes++
	if w.flushes == w.failAt {
		return errors.New("flush failed")
	}
	return nil
}

// cancelAfterFrameBody serves the prepared frames and cancels the request
// context on the read after the last frame, so the text is delivered first and
// the relay then observes its own cancellation.
type cancelAfterFrameBody struct {
	frames [][]byte
	cancel func()
	read   bool
}

func (b *cancelAfterFrameBody) Read(p []byte) (int, error) {
	if len(b.frames) > 0 {
		frame := b.frames[0]
		b.frames = b.frames[1:]
		return copy(p, frame), nil
	}
	b.cancel()
	return 0, io.EOF
}

func (b *cancelAfterFrameBody) Close() error { return nil }

func TestAnswerTPSUsageSameObservation(t *testing.T) {
	mapping := "reasoning"

	t.Run("early reasoning and later output never form a pair", func(t *testing.T) {
		wire := answerChatWire(
			answerSSEFrame(`{"choices":[{"index":0,"delta":{"content":"answer"}}]}`),
			answerSSEFrame(`{"choices":[],"usage":{"completion_tokens_details":{"reasoning_tokens":90}}}`),
			answerSSEFrame(`{"choices":[],"usage":{"completion_tokens":1000}}`),
			answerDONE(),
		)
		result, _ := relayOK(t, sseResponse(wire), mapping, testRequestID, true)
		if result.Usage == nil || result.Usage.Usage.OutputTokens == nil || *result.Usage.Usage.OutputTokens != 1000 {
			t.Fatalf("merged output was lost: %+v", result.Usage)
		}
		if result.Usage.Usage.ReasoningTokens == nil || *result.Usage.Usage.ReasoningTokens != 90 {
			t.Fatalf("merged reasoning was lost: %+v", result.Usage)
		}
		requireNoAnswerWindow(t, result, "the merged 910 pair came from different observations")
	})

	t.Run("an output-only report revokes and a complete pair recertifies", func(t *testing.T) {
		wire := answerChatWire(
			answerSSEFrame(`{"choices":[{"index":0,"delta":{"content":"answer"}}]}`),
			answerSSEFrame(`{"choices":[],"usage":{"completion_tokens":1000,"completion_tokens_details":{"reasoning_tokens":900}}}`),
			answerSSEFrame(`{"choices":[],"usage":{"completion_tokens":1001}}`),
			answerSSEFrame(`{"choices":[],"usage":{"completion_tokens":1001,"completion_tokens_details":{"reasoning_tokens":900}}}`),
			answerDONE(),
		)
		result, _ := relayOK(t, sseResponse(wire), mapping, testRequestID, true)
		requireAnswerWindow(t, result)
	})

	t.Run("a later report without an output count keeps certification", func(t *testing.T) {
		wire := answerChatWire(
			answerSSEFrame(`{"choices":[{"index":0,"delta":{"content":"answer"}}]}`),
			answerSSEFrame(`{"choices":[],"usage":{"prompt_tokens":5,"completion_tokens":1000,"completion_tokens_details":{"reasoning_tokens":0}}}`),
			answerSSEFrame(`{"choices":[{"index":0,"delta":{"content":"!"}}]}`),
			answerDONE(),
		)
		result, _ := relayOK(t, sseResponse(wire), mapping, testRequestID, true)
		requireAnswerWindow(t, result)
	})

	t.Run("final reasoning-only merge makes the window unknown", func(t *testing.T) {
		// The certified pair is 1000/0; a later reasoning-only report changes the
		// persisted merged reasoning to 5, so the window must be nil instead of
		// mixing the reports.
		wire := answerChatWire(
			answerSSEFrame(`{"choices":[{"index":0,"delta":{"content":"answer"}}]}`),
			answerSSEFrame(`{"choices":[],"usage":{"completion_tokens":1000,"completion_tokens_details":{"reasoning_tokens":0}}}`),
			answerSSEFrame(`{"choices":[],"usage":{"completion_tokens_details":{"reasoning_tokens":5}}}`),
			answerDONE(),
		)
		result, _ := relayOK(t, sseResponse(wire), mapping, testRequestID, true)
		if result.Usage == nil || result.Usage.Usage.ReasoningTokens == nil || *result.Usage.Usage.ReasoningTokens != 5 {
			t.Fatalf("merged reasoning is not the last known count: %+v", result.Usage)
		}
		requireNoAnswerWindow(t, result, "final counts differ from the certified same-report pair")
	})

	t.Run("reasoning above output is never certified", func(t *testing.T) {
		wire := answerChatWire(
			answerSSEFrame(`{"choices":[{"index":0,"delta":{"content":"answer"}}]}`),
			answerSSEFrame(`{"choices":[],"usage":{"completion_tokens":3,"completion_tokens_details":{"reasoning_tokens":9}}}`),
			answerDONE(),
		)
		result, _ := relayOK(t, sseResponse(wire), mapping, testRequestID, true)
		if result.Usage == nil || result.Usage.State != usage.UsagePartial {
			t.Fatalf("legacy usage state changed: %+v", result.Usage)
		}
		requireNoAnswerWindow(t, result, "reasoning above output is not a valid pair")
	})

	t.Run("a missing reasoning count is unknown not zero", func(t *testing.T) {
		wire := answerChatWire(
			answerSSEFrame(`{"choices":[{"index":0,"delta":{"content":"answer"}}]}`),
			answerSSEFrame(`{"choices":[],"usage":{"completion_tokens":1000}}`),
			answerDONE(),
		)
		result, _ := relayOK(t, sseResponse(wire), mapping, testRequestID, true)
		if result.Usage == nil || result.Usage.Usage.ReasoningTokens != nil {
			t.Fatalf("missing reasoning became a pseudo-count: %+v", result.Usage)
		}
		requireNoAnswerWindow(t, result, "a missing reasoning count cannot certify")
	})

	t.Run("attempts do not reuse certification", func(t *testing.T) {
		firstWire := answerChatWire(
			answerSSEFrame(`{"choices":[{"index":0,"delta":{"content":"answer"}}]}`),
			answerSSEFrame(`{"choices":[],"usage":{"completion_tokens":10,"completion_tokens_details":{"reasoning_tokens":1}}}`),
			answerDONE(),
		)
		first, _ := relayOK(t, sseResponse(firstWire), mapping, testRequestID, true)
		requireAnswerWindow(t, first)

		secondWire := answerChatWire(
			answerSSEFrame(`{"choices":[{"index":0,"delta":{"content":"answer"}}]}`),
			answerDONE(),
		)
		second, _ := relayOK(t, sseResponse(secondWire), mapping, testRequestID, true)
		requireNoAnswerWindow(t, second, "a later attempt must not inherit a previous certification")
	})
}

func TestAnswerTPSNativeTiming(t *testing.T) {
	textAndUsage := func(reasoning *int64) []protocol.Event {
		usageEvent := protocol.Event{Kind: protocol.EventUsage, Usage: protocol.Usage{
			InputTokens: nativeInt64(4), OutputTokens: nativeInt64(1000),
		}}
		if reasoning != nil {
			usageEvent.Usage.ReasoningTokens = reasoning
		}
		return []protocol.Event{
			{Kind: protocol.EventStart, ID: "native-answer", Model: "vendor/answer"},
			{Kind: protocol.EventText, ItemIndex: 0, Text: "hello answer"},
			usageEvent,
			{Kind: protocol.EventFinish, Finish: protocol.FinishStop},
		}
	}

	t.Run("five protocols deliver first text", func(t *testing.T) {
		for _, id := range []protocol.ID{
			protocol.OpenAIChat, protocol.OpenAIResponses, protocol.AnthropicMessages, protocol.Gemini, protocol.Ollama,
		} {
			id := id
			t.Run(string(id), func(t *testing.T) {
				var reasoning *int64
				// Only these three protocols report a separate reasoning count.
				switch id {
				case protocol.OpenAIChat, protocol.OpenAIResponses, protocol.Gemini:
					reasoning = nativeInt64(0)
				}
				body := nativeStreamEvents(t, id, textAndUsage(reasoning), true)
				result, err := Relay(context.Background(), httptest.NewRecorder(), nativeStreamResponse(t, id, body, true), RelayOptions{
					RequestID:        testRequestID,
					ProviderID:       "a",
					ExpectedStream:   true,
					ClientProtocol:   protocol.OpenAIChat,
					UpstreamProtocol: id,
				})
				if err != nil || result.TerminalState != TerminalCompleted {
					t.Fatalf("relay failed: %+v %v", result, err)
				}
				if result.FirstTextAt == nil {
					t.Fatal("the delivered native text must set first text")
				}
				if result.Usage == nil || result.Usage.State == usage.UsageInvalid {
					t.Fatalf("usage observation=%+v", result.Usage)
				}
				if reasoning != nil {
					requireAnswerWindow(t, result)
				} else {
					// No independent reasoning count exists for this protocol: the
					// first text stays, but the answer window is unknown.
					requireNoAnswerWindow(t, result, "no same-source reasoning count")
					if result.Usage.Usage.ReasoningTokens != nil {
						t.Fatalf("protocol without a reasoning count invented one: %+v", result.Usage)
					}
				}
			})
		}
	})

	t.Run("pre-conversion tool output cannot be hidden", func(t *testing.T) {
		for _, id := range []protocol.ID{
			protocol.OpenAIChat, protocol.OpenAIResponses, protocol.AnthropicMessages, protocol.Gemini, protocol.Ollama,
		} {
			id := id
			t.Run(string(id), func(t *testing.T) {
				body := nativeStreamEvents(t, id, []protocol.Event{
					{Kind: protocol.EventStart, ID: "native-tool", Model: "vendor/answer"},
					{Kind: protocol.EventText, ItemIndex: 0, Text: "hello answer"},
					{Kind: protocol.EventToolStart, Index: 0, ID: "call-1", Name: "lookup"},
					{Kind: protocol.EventToolArgs, Index: 0, Text: `{"q":1}`},
					{Kind: protocol.EventUsage, Usage: protocol.Usage{InputTokens: nativeInt64(4), OutputTokens: nativeInt64(10)}},
					{Kind: protocol.EventFinish, Finish: protocol.FinishToolCalls},
				}, true)
				result, err := Relay(context.Background(), httptest.NewRecorder(), nativeStreamResponse(t, id, body, false), RelayOptions{
					RequestID:        testRequestID,
					ProviderID:       "a",
					ExpectedStream:   true,
					ClientProtocol:   protocol.OpenAIChat,
					UpstreamProtocol: id,
				})
				if err != nil || result.TerminalState != TerminalCompleted {
					t.Fatalf("relay failed: %+v %v", result, err)
				}
				if result.FirstTextAt == nil {
					t.Fatal("the delivered text must still set first text")
				}
				requireNoAnswerWindow(t, result, "tool output disqualifies the text answer stream")
				if result.FirstSemanticAt == nil {
					t.Fatal("legacy tool TTFT must remain")
				}
			})
		}
	})

	t.Run("dropped empty tool fragment is still detected", func(t *testing.T) {
		// Chat accepts the empty argument fragment of a known call but the decoder
		// emits no tool event for it, so a unit-level guard proves the raw frame
		// still disqualifies the window. The same guard covers an empty
		// Responses/Anthropic argument fragment.
		chatFrame := []byte(`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":""}}]}}]}`)
		if !nativeDroppedToolFrame(protocol.OpenAIChat, chatFrame) {
			t.Fatal("an empty Chat tool fragment was not detected")
		}
		responsesFrame := []byte(`{"type":"response.function_call_arguments.delta","item_id":"fc","output_index":1,"delta":""}`)
		if !nativeDroppedToolFrame(protocol.OpenAIResponses, responsesFrame) {
			t.Fatal("an empty Responses argument fragment was not detected")
		}
		anthropicFrame := []byte(`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":""}}`)
		if !nativeDroppedToolFrame(protocol.AnthropicMessages, anthropicFrame) {
			t.Fatal("an empty Anthropic argument fragment was not detected")
		}
		timing := newAnswerTiming()
		timing.rejectShape()
		if timing.shapeOK {
			t.Fatal("a dropped empty tool fragment did not reject the window")
		}
	})

	t.Run("native reasoning only has no first text", func(t *testing.T) {
		body := nativeStreamEvents(t, protocol.OpenAIChat, []protocol.Event{
			{Kind: protocol.EventStart, ID: "chatcmpl-think", Model: "vendor/think"},
			{Kind: protocol.EventThinking, Text: "only thinking"},
			{Kind: protocol.EventUsage, Usage: protocol.Usage{InputTokens: nativeInt64(4), OutputTokens: nativeInt64(5), ReasoningTokens: nativeInt64(5)}},
			{Kind: protocol.EventFinish, Finish: protocol.FinishStop},
		}, true)
		result, err := Relay(context.Background(), httptest.NewRecorder(), nativeStreamResponse(t, protocol.OpenAIChat, body, true), RelayOptions{
			RequestID:        testRequestID,
			ProviderID:       "a",
			ExpectedStream:   true,
			ClientProtocol:   protocol.OpenAIChat,
			UpstreamProtocol: protocol.OpenAIChat,
		})
		if err != nil || result.TerminalState != TerminalCompleted {
			t.Fatalf("relay: %+v %v", result, err)
		}
		if result.FirstTextAt != nil || result.FirstSemanticAt == nil {
			t.Fatalf("reasoning-only timing: firstText=%v semantic=%v", result.FirstTextAt, result.FirstSemanticAt)
		}
		requireNoAnswerWindow(t, result, "reasoning-only is not a text answer")
	})

	t.Run("Responses text in two items is multi-branch", func(t *testing.T) {
		// Two distinct message items of one Responses answer cannot be one text
		// answer window, even when the client conversion emits one flow.
		const prefix = `"type":"%s","sequence_number":%d`
		frames := [][]byte{
			answerSSEFrame(`{` + fmt.Sprintf(prefix, "response.created", 1) + `,"response":{"id":"resp_answer","model":"vendor/answer"}}`),
			answerSSEFrame(`{` + fmt.Sprintf(prefix, "response.output_item.added", 2) + `,"output_index":0,"item":{"type":"message","id":"msg_1","role":"assistant","content":[]}}`),
			answerSSEFrame(`{` + fmt.Sprintf(prefix, "response.output_text.delta", 3) + `,"item_id":"msg_1","output_index":0,"content_index":0,"delta":"first"}`),
			answerSSEFrame(`{` + fmt.Sprintf(prefix, "response.output_item.done", 4) + `,"output_index":0,"item":{"type":"message","id":"msg_1","role":"assistant","content":[{"type":"output_text","text":"first","annotations":[]}]}}`),
			answerSSEFrame(`{` + fmt.Sprintf(prefix, "response.output_item.added", 5) + `,"output_index":1,"item":{"type":"message","id":"msg_2","role":"assistant","content":[]}}`),
			answerSSEFrame(`{` + fmt.Sprintf(prefix, "response.output_text.delta", 6) + `,"item_id":"msg_2","output_index":1,"content_index":0,"delta":"second"}`),
			answerSSEFrame(`{` + fmt.Sprintf(prefix, "response.output_item.done", 7) + `,"output_index":1,"item":{"type":"message","id":"msg_2","role":"assistant","content":[{"type":"output_text","text":"second","annotations":[]}]}}`),
			answerSSEFrame(`{` + fmt.Sprintf(prefix, "response.completed", 8) + `,"response":{"id":"resp_answer","model":"vendor/answer","status":"completed","output":[{"type":"message","id":"msg_1","role":"assistant","content":[{"type":"output_text","text":"first","annotations":[]}]},{"type":"message","id":"msg_2","role":"assistant","content":[{"type":"output_text","text":"second","annotations":[]}]}],"usage":{"input_tokens":4,"output_tokens":2,"output_tokens_details":{"reasoning_tokens":0}}}}`),
		}
		body := bytes.Join(frames, nil)
		result, err := Relay(context.Background(), httptest.NewRecorder(), nativeStreamResponse(t, protocol.OpenAIResponses, body, false), RelayOptions{
			RequestID:        testRequestID,
			ProviderID:       "a",
			ExpectedStream:   true,
			ClientProtocol:   protocol.OpenAIChat,
			UpstreamProtocol: protocol.OpenAIResponses,
		})
		if err != nil || result.TerminalState != TerminalCompleted {
			t.Fatalf("relay: %+v %v", result, err)
		}
		if result.FirstTextAt == nil {
			t.Fatal("the delivered text must still set first text")
		}
		requireNoAnswerWindow(t, result, "two output items are two answer branches")
	})

	t.Run("native cancellation keeps first text but no window", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		frame := nativeStreamEvents(t, protocol.Gemini, []protocol.Event{
			{Kind: protocol.EventStart, ID: "gemini-answer", Model: "vendor/answer"},
			{Kind: protocol.EventText, ItemIndex: 0, Text: "hello answer"},
		}, false)
		body := &cancelAfterFrameBody{frames: [][]byte{frame}, cancel: cancel}
		resp := nativeStreamResponseWithBody(t, protocol.Gemini, body)
		result, err := Relay(ctx, httptest.NewRecorder(), resp, RelayOptions{
			RequestID:        testRequestID,
			ProviderID:       "a",
			ExpectedStream:   true,
			ClientProtocol:   protocol.OpenAIChat,
			UpstreamProtocol: protocol.Gemini,
		})
		if err == nil || result.TerminalState != TerminalCancelled || result.FirstTextAt == nil {
			t.Fatalf("terminal=%s firstText=%v err=%v", result.TerminalState, result.FirstTextAt, err)
		}
		requireNoAnswerWindow(t, result, "an incomplete response never certifies a window")
	})

	t.Run("Gemini and Ollama tool buffering stays unknown", func(t *testing.T) {
		body := nativeStreamEvents(t, protocol.OpenAIChat, []protocol.Event{
			{Kind: protocol.EventStart, ID: "chatcmpl-tool", Model: "vendor/chat"},
			{Kind: protocol.EventToolStart, Index: 0, ID: "call_native", Name: "weather"},
			{Kind: protocol.EventToolArgs, Index: 0, Text: `{"city":"Paris"}`},
			{Kind: protocol.EventFinish, Finish: protocol.FinishToolCalls},
		}, true)
		for _, client := range []protocol.ID{protocol.Gemini, protocol.Ollama} {
			client := client
			t.Run(string(client), func(t *testing.T) {
				result, err := Relay(context.Background(), httptest.NewRecorder(), nativeStreamResponse(t, protocol.OpenAIChat, body, true), RelayOptions{
					RequestID:        testRequestID,
					ProviderID:       "a",
					ExpectedStream:   true,
					ClientProtocol:   client,
					UpstreamProtocol: protocol.OpenAIChat,
				})
				if err != nil || result.TerminalState != TerminalCompleted {
					t.Fatalf("relay: %+v %v", result, err)
				}
				if result.FirstTextAt != nil {
					t.Fatal("tool output was recorded as answer text")
				}
				requireNoAnswerWindow(t, result, "buffered tool output is not an answer text stream")
				if result.FirstSemanticAt == nil {
					t.Fatal("legacy buffered tool TTFT must remain")
				}
			})
		}
	})

	t.Run("native nonstream has no answer timing", func(t *testing.T) {
		for _, id := range []protocol.ID{
			protocol.OpenAIChat, protocol.OpenAIResponses, protocol.AnthropicMessages, protocol.Gemini, protocol.Ollama,
		} {
			id := id
			t.Run(string(id), func(t *testing.T) {
				body := nativeResponseBody(t, id, nativeTextResponse("vendor/"+string(id)))
				result, err := Relay(context.Background(), httptest.NewRecorder(), jsonResponse(body), RelayOptions{
					RequestID:        testRequestID,
					ProviderID:       "a",
					ExpectedStream:   false,
					ClientProtocol:   protocol.OpenAIChat,
					UpstreamProtocol: id,
				})
				if err != nil || result.TerminalState != TerminalCompleted {
					t.Fatalf("relay: %+v %v", result, err)
				}
				if result.FirstTextAt != nil {
					t.Fatal("a non-stream response has no delivered first text")
				}
				requireNoAnswerWindow(t, result, "a non-stream response has no window")
			})
		}
	})

	t.Run("native flush failure records no first text", func(t *testing.T) {
		body := nativeStreamEvents(t, protocol.Gemini, textAndUsage(nativeInt64(0)), true)
		result, err := Relay(context.Background(), &nativeFlushFailWriter{failAt: 1}, nativeStreamResponse(t, protocol.Gemini, body, false), RelayOptions{
			RequestID:        testRequestID,
			ProviderID:       "a",
			ExpectedStream:   true,
			ClientProtocol:   protocol.OpenAIChat,
			UpstreamProtocol: protocol.Gemini,
		})
		if err == nil || result.FirstTextAt != nil || result.FirstSemanticAt != nil {
			t.Fatalf("failed flush recorded native text timing: %+v %v", result, err)
		}
		requireNoAnswerWindow(t, result, "a failed flush delivered nothing")
	})

	t.Run("native privacy restoration without a retained tail keeps the window", func(t *testing.T) {
		const value = "NATIVE_ANSWER_TPS_PRIVACY_VALUE"
		fixture := newPrivacyWordFixture(t, value)
		replacement := fixture.replacement[value]
		body := nativeStreamEvents(t, protocol.OpenAIChat, []protocol.Event{
			{Kind: protocol.EventStart, ID: "chatcmpl-privacy", Model: "vendor/privacy"},
			{Kind: protocol.EventText, ItemIndex: 0, Text: "before " + replacement + " after"},
			{Kind: protocol.EventUsage, Usage: protocol.Usage{
				InputTokens: nativeInt64(4), OutputTokens: nativeInt64(1000), ReasoningTokens: nativeInt64(0),
			}},
			{Kind: protocol.EventFinish, Finish: protocol.FinishStop},
		}, true)
		recorder := httptest.NewRecorder()
		result, err := Relay(context.Background(), recorder, nativeStreamResponse(t, protocol.OpenAIChat, body, true), RelayOptions{
			RequestID:        testRequestID,
			ProviderID:       "a",
			ExpectedStream:   true,
			ClientProtocol:   protocol.AnthropicMessages,
			UpstreamProtocol: protocol.OpenAIChat,
			PrivacyRestorer:  fixture.restorer,
		})
		if err != nil || result.TerminalState != TerminalCompleted {
			t.Fatalf("relay: %+v %v", result, err)
		}
		if text, _ := decodeNativeClientStream(t, protocol.AnthropicMessages, recorder.Body.Bytes()); text != "before "+value+" after" {
			t.Fatalf("delivered text=%q", text)
		}
		requireAnswerWindow(t, result)
	})

	t.Run("native privacy leading candidate retention keeps first text but no window", func(t *testing.T) {
		const value = "NATIVE_ANSWER_TPS_PRIVACY_VALUE"
		fixture := newPrivacyWordFixture(t, value)
		replacement := fixture.replacement[value]
		body := nativeStreamEvents(t, protocol.OpenAIChat, []protocol.Event{
			{Kind: protocol.EventStart, ID: "chatcmpl-privacy", Model: "vendor/privacy"},
			{Kind: protocol.EventText, ItemIndex: 0, Text: "{{"},
			{Kind: protocol.EventText, ItemIndex: 0, Text: replacement[2:] + " ok"},
			{Kind: protocol.EventUsage, Usage: protocol.Usage{
				InputTokens: nativeInt64(4), OutputTokens: nativeInt64(1000), ReasoningTokens: nativeInt64(0),
			}},
			{Kind: protocol.EventFinish, Finish: protocol.FinishStop},
		}, true)
		result, err := Relay(context.Background(), httptest.NewRecorder(), nativeStreamResponse(t, protocol.OpenAIChat, body, true), RelayOptions{
			RequestID:        testRequestID,
			ProviderID:       "a",
			ExpectedStream:   true,
			ClientProtocol:   protocol.AnthropicMessages,
			UpstreamProtocol: protocol.OpenAIChat,
			PrivacyRestorer:  fixture.restorer,
		})
		if err != nil || result.TerminalState != TerminalCompleted {
			t.Fatalf("relay: %+v %v", result, err)
		}
		if result.FirstTextAt == nil {
			t.Fatal("the eventually delivered restored text must set first text")
		}
		requireNoAnswerWindow(t, result, "the first answer text was withheld as a candidate tail")
	})
}
