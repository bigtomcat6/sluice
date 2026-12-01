package gateway

import (
	"context"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"sluice/internal/protocol"
	"sluice/internal/upstream"
	"sluice/internal/usage"
)

const thinkingAnswerFrame = "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"answer\"}}]}\n\n"

func TestThinkingVerificationUsageReportsIndependentOfBilling(t *testing.T) {
	for _, client := range []protocol.ID{protocol.OpenAIChat, protocol.OpenAIResponses} {
		for _, count := range []string{`0`, `2`, `"0"`} {
			t.Run(string(client)+"/"+count, func(t *testing.T) {
				report := func(n string) string {
					return `data: {"choices":[],"usage":{"prompt_tokens":5,"completion_tokens":6,"completion_tokens_details":{"reasoning_tokens":` + n + "}}}\n\n"
				}
				wire := thinkingAnswerFrame + "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" + report(`"bad"`) + report(count) + "data: [DONE]\n\n"
				opts := relayOpts("", testRequestID, true)
				opts.ClientProtocol, opts.UpstreamProtocol = client, protocol.OpenAIChat
				opts.ThinkingRequirement = upstream.ThinkingSendRequired
				w := httptest.NewRecorder()
				result, err := Relay(t.Context(), w, sseResponse([]byte(wire)), opts)
				if count == `0` {
					if result.ErrorCode != CodeThinkingNotObserved || w.Code != 502 || w.Flushed || strings.Contains(w.Body.String(), `"content"`) {
						t.Fatalf("valid zero after malformed report: status=%d evidence=%v err=%v", w.Code, result.Thinking, err)
					}
				} else if err != nil || w.Code != 200 || (result.Thinking == ThinkingObserved) != (count == `2`) {
					t.Fatalf("unexpected status=%d evidence=%v err=%v", w.Code, result.Thinking, err)
				}
				if result.Usage == nil || result.Usage.State != usage.UsageInvalid {
					t.Fatalf("billing must keep sticky invalid usage: %+v", result.Usage)
				}
			})
		}
	}
}

func TestThinkingVerificationTinyRemarksChargeFrameOverhead(t *testing.T) {
	// The wire payload is below the body cap. The tiny remarks make their
	// per-frame bookkeeping, not the input reader, exhaust the shared cap.
	large := ": " + strings.Repeat("x", MaxSSEEventBytes-4) + "\n\n"
	readers := make([]io.Reader, 0, 29)
	for range 27 {
		readers = append(readers, strings.NewReader(large))
	}
	readers = append(readers, strings.NewReader(strings.Repeat(": \n\n", 1<<20)), strings.NewReader("data: [DONE]\n\n"))
	resp := sseResponse(nil)
	body := newObserveBody(io.NopCloser(io.MultiReader(readers...)))
	resp.Body = body
	opts := relayOpts("", testRequestID, true)
	opts.ThinkingRequirement = upstream.ThinkingSendRequired
	w := httptest.NewRecorder()
	result, err := Relay(t.Context(), w, resp, opts)
	if result.ErrorCode != CodeThinkingBufferLimit || w.Code != 502 || w.Flushed || body.count.Load() != 1 || w.Body.Len() > 1024 {
		t.Fatalf("pending remarks escaped the cap: status=%d err=%v flushed=%t closes=%d written=%d", w.Code, err, w.Flushed, body.count.Load(), w.Body.Len())
	}
}

func TestThinkingVerificationStreamCausality(t *testing.T) {
	pr, pw := io.Pipe()
	t.Cleanup(func() { _ = pw.Close() })
	resp := sseResponse(nil)
	resp.Body = pr
	rec := newSignalRecorder()
	opts := relayOpts("", testRequestID, true)
	opts.ThinkingRequirement = upstream.ThinkingSendRequired
	done := make(chan error, 1)
	go func() { _, err := Relay(t.Context(), rec, resp, opts); done <- err }()
	for _, frame := range []string{": precommit comment\n\n", thinkingAnswerFrame} {
		if _, err := io.WriteString(pw, frame); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case <-rec.wrote:
		t.Fatal("answer or comment committed before reasoning")
	case err := <-done:
		t.Fatalf("relay ended before reasoning: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	if _, err := io.WriteString(pw, "data: {\"choices\":[{\"index\":0,\"delta\":{\"reasoning_content\":\"proof\"}}]}\n\n"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-rec.wrote:
	case <-time.After(time.Second):
		t.Fatal("verified prefix was not released before terminal")
	}
	if _, err := io.WriteString(pw, "data: [DONE]\n\n"); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil || !rec.Flushed || !strings.Contains(rec.Body.String(), thinkingAnswerFrame) {
		t.Fatalf("did not deliver verified stream: err=%v flushed=%t body=%s", err, rec.Flushed, rec.Body)
	}
}

func TestThinkingVerificationStreamInterruption(t *testing.T) {
	for _, byCancel := range []bool{true, false} {
		name, want := "timeout", CodeUpstreamTimeout
		if byCancel {
			name, want = "cancel", CodeCancelled
		}
		t.Run(name, func(t *testing.T) {
			pr, pw := io.Pipe()
			t.Cleanup(func() { _ = pw.Close() })
			resp := sseResponse(nil)
			body := newObserveBody(pr)
			resp.Body = body
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			rec := httptest.NewRecorder()
			opts := relayOpts("", testRequestID, true)
			opts.ThinkingRequirement = upstream.ThinkingSendRequired
			timers := relayTimeouts{idle: 100 * time.Millisecond}
			done := make(chan RelayResult, 1)
			go func() { result, _ := relayWith(ctx, rec, resp, opts, timers); done <- result }()
			if _, err := io.WriteString(pw, thinkingAnswerFrame); err != nil {
				t.Fatal(err)
			}
			if byCancel {
				cancel()
			}
			select {
			case result := <-done:
				if result.ErrorCode != want || result.CommitState != CommitNo || rec.Flushed || rec.Body.Len() != 0 || body.count.Load() != 1 {
					t.Fatalf("interruption lost: code=%s commit=%s flushed=%t closes=%d", result.ErrorCode, result.CommitState, rec.Flushed, body.count.Load())
				}
			case <-time.After(time.Second):
				t.Fatal("interrupted relay did not return")
			}
		})
	}
}

func TestThinkingVerificationNativeSealedEvidence(t *testing.T) {
	opts := relayOpts("", testRequestID, false)
	opts.ClientProtocol, opts.UpstreamProtocol = protocol.AnthropicMessages, protocol.AnthropicMessages
	opts.ThinkingRequirement = upstream.ThinkingSendRequired
	for _, tc := range []struct {
		name, part string
		want       ThinkingObservation
	}{
		{"sealed", `{"type":"redacted_thinking","data":"synthetic-sealed"}`, ThinkingObserved},
		{"signature-only", `{"type":"thinking","thinking":"","signature":"synthetic-signature"}`, ThinkingUnconfirmed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"id":"msg_fake","type":"message","role":"assistant","model":"fake","content":[` + tc.part + `,{"type":"text","text":"answer"}],"stop_reason":"end_turn","stop_sequence":null,"usage":{"input_tokens":2,"output_tokens":3}}`
			result, err := Relay(t.Context(), httptest.NewRecorder(), jsonResponse([]byte(body)), opts)
			if err != nil || result.Thinking != tc.want {
				t.Fatalf("evidence=%v want=%v err=%v", result.Thinking, tc.want, err)
			}
		})
	}
}
