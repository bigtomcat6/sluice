package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"unicode/utf8"

	"sluice/internal/jsonstrict"
	"sluice/internal/privacy"
	"sluice/internal/upstream"
)

// requireDuplicateFreeDownstreamFrames parses every downstream JSON frame and
// runs the production strict duplicate scanner on it. json.Valid alone accepts a
// document with a repeated key, so it cannot prove the encoder wrote one key.
func requireDuplicateFreeDownstreamFrames(t *testing.T, body []byte) []Event {
	t.Helper()
	events := downstreamEvents(t, body)
	for i, ev := range events {
		data := bytes.TrimSpace(ev.Data)
		if len(data) == 0 || data[0] != '{' {
			continue
		}
		if !json.Valid(data) {
			t.Fatalf("downstream event %d is not valid JSON (%d bytes)", i, len(data))
		}
		if err := jsonstrict.CheckNoDuplicateKeys(data); err != nil {
			t.Fatalf("downstream event %d is not duplicate-free: %v", i, err)
		}
	}
	return events
}

// downstreamContent joins every downstream content delta in order.
func downstreamContent(t *testing.T, body []byte) string {
	t.Helper()
	var joined strings.Builder
	for _, delta := range deltaObjects(t, body) {
		if raw, ok := delta["content"]; ok {
			var text string
			if err := json.Unmarshal(raw, &text); err != nil {
				t.Fatalf("downstream content is not a string: %v", err)
			}
			joined.WriteString(text)
		}
	}
	return joined.String()
}

// downstreamReasoning joins every downstream reasoning_content delta in order.
func downstreamReasoning(t *testing.T, body []byte) string {
	t.Helper()
	var joined strings.Builder
	for _, delta := range deltaObjects(t, body) {
		if raw, ok := delta["reasoning_content"]; ok {
			var text string
			if err := json.Unmarshal(raw, &text); err != nil {
				t.Fatalf("downstream reasoning_content is not a string: %v", err)
			}
			joined.WriteString(text)
		}
	}
	return joined.String()
}

// downstreamToolArguments joins each tool index's argument fragments in order.
func downstreamToolArguments(t *testing.T, body []byte) (map[int]string, map[int][]string) {
	t.Helper()
	joined := make(map[int]string)
	names := make(map[int][]string)
	for _, delta := range deltaObjects(t, body) {
		raw, ok := delta["tool_calls"]
		if !ok {
			continue
		}
		var calls []struct {
			Index    int `json:"index"`
			ID       string
			Function struct {
				Name      string
				Arguments string
			}
		}
		if err := json.Unmarshal(raw, &calls); err != nil {
			t.Fatalf("downstream tool_calls is not an array of calls: %v", err)
		}
		for _, call := range calls {
			joined[call.Index] += call.Function.Arguments
			if call.Function.Name != "" {
				names[call.Index] = append(names[call.Index], call.Function.Name)
			}
		}
	}
	return joined, names
}

func TestPrivacyTerminalAfterPartialAndNoDoubleUsage(t *testing.T) {
	value := "SYNTHETIC_TERMINAL_VALUE_7c1f"
	reasoningValue := "SYNTHETIC_TERMINAL_REASONING_1d84"
	fixture := newPrivacyWordFixture(t, value, reasoningValue)
	replacement := fixture.replacement[value]
	reasoningToken := fixture.replacement[reasoningValue]
	cut := len(replacement) / 2
	if cut == 0 || cut == len(replacement) {
		t.Fatalf("replacement of %d bytes cannot be split", len(replacement))
	}

	t.Run("tail-completed-before-finish", func(t *testing.T) {
		wire := privacySSEWire(
			privacyStreamFrame(t, map[string]any{"role": "assistant", "content": ""}, nil),
			privacyStreamFrame(t, map[string]any{"content": "start " + replacement[:cut]}, nil),
			privacyStreamFrame(t, map[string]any{"content": replacement[cut:] + " end"}, nil),
			privacyStreamFrame(t, map[string]any{}, "stop"),
			privacyUsageFrame(t, map[string]any{"prompt_tokens": 5, "completion_tokens": 6, "total_tokens": 11}),
			[]byte("data: [DONE]\n\n"),
		)
		options := privacyRelayOpts("", testRequestID, true, fixture.restorer)
		callbacks := 0
		options.OnFirstSemantic = func() { callbacks++ }
		result, rec, err := relayPrivacy(t, wire, true, options)
		if err != nil || result.TerminalState != TerminalCompleted {
			t.Fatalf("stream relay failed: terminal=%s error=%q err=%v", result.TerminalState, result.ErrorCode, err)
		}
		if callbacks != 1 || !result.BusinessSuccess || result.Recovery.Candidate == 0 {
			t.Fatalf("privacy stream success evidence = %+v, callbacks=%d", result, callbacks)
		}
		want := "start " + value + " end"
		if got := downstreamContent(t, rec.Body.Bytes()); got != want {
			t.Fatalf("downstream content is %d bytes, want %d", len(got), len(want))
		}
		if bytes.Contains(rec.Body.Bytes(), []byte(replacement)) {
			t.Fatal("the replacement string survived downstream")
		}
		if got := result.PrivacyRestored[replacement]; got != 1 || len(result.PrivacyRestored) != 1 {
			t.Fatalf("restored counts = %v, want exactly 1 for the replacement", result.PrivacyRestored)
		}
		if result.RawUsage == nil || !bytes.Contains(result.RawUsage, []byte(`"total_tokens":11`)) {
			t.Fatalf("raw usage was not the upstream value (%d bytes)", len(result.RawUsage))
		}
		if bytes.Count(rec.Body.Bytes(), []byte(`"total_tokens":11`)) != 1 {
			t.Fatal("usage was forwarded more than once")
		}
		if result.FirstSemanticAt == nil {
			t.Fatal("restored content recorded no semantic instant")
		}
		if result.BytesForwarded != int64(rec.Body.Len()) {
			t.Fatalf("BytesForwarded = %d, want %d", result.BytesForwarded, rec.Body.Len())
		}
		if bytes.Count(rec.Body.Bytes(), []byte("[DONE]")) != 1 || !bytes.HasSuffix(rec.Body.Bytes(), []byte("data: [DONE]\n\n")) {
			t.Fatal("the stream must end with exactly one upstream DONE")
		}
		// finish_reason and usage precede DONE, and content precedes finish.
		contentAt := bytes.Index(rec.Body.Bytes(), []byte(value))
		finishAt := bytes.Index(rec.Body.Bytes(), []byte(`"finish_reason":"stop"`))
		usageAt := bytes.Index(rec.Body.Bytes(), []byte(`"total_tokens":11`))
		doneAt := bytes.Index(rec.Body.Bytes(), []byte("[DONE]"))
		if contentAt < 0 || finishAt < contentAt || usageAt < finishAt || doneAt < usageAt {
			t.Fatalf("event order changed: content=%d finish=%d usage=%d done=%d", contentAt, finishAt, usageAt, doneAt)
		}
	})

	t.Run("incomplete-tail-released-before-finish", func(t *testing.T) { // The body prefix never completes, so the tail is released unchanged
		// before the finish frame instead of being dropped or restored.
		partial := replacement[:4]
		wire := privacySSEWire(
			privacyStreamFrame(t, map[string]any{"content": "kept " + partial}, nil),
			privacyStreamFrame(t, map[string]any{}, "stop"),
			[]byte("data: [DONE]\n\n"),
		)
		result, rec, err := relayPrivacy(t, wire, true, privacyRelayOpts("", testRequestID, true, fixture.restorer))
		if err != nil || result.TerminalState != TerminalCompleted {
			t.Fatalf("stream relay failed: terminal=%s error=%q err=%v", result.TerminalState, result.ErrorCode, err)
		}
		want := "kept " + partial
		if got := downstreamContent(t, rec.Body.Bytes()); got != want {
			t.Fatalf("released tail is %d bytes, want %d", len(got), len(want))
		}
		if len(result.PrivacyRestored) != 0 {
			t.Fatalf("an incomplete tail reported %d restored replacement(s)", len(result.PrivacyRestored))
		}
		if result.FirstSemanticAt == nil {
			t.Fatal("released content recorded no semantic instant")
		}
		// The upstream content frame emitted nothing, so the semantic instant
		// must come from the delayed release, not from the frame that carried it.
		if got := len(deltaObjects(t, rec.Body.Bytes())); got != 3 {
			t.Fatalf("downstream deltas = %d, want the released tail, the terminal and DONE", got)
		}
		finishAt := bytes.Index(rec.Body.Bytes(), []byte(`"finish_reason":"stop"`))
		doneAt := bytes.Index(rec.Body.Bytes(), []byte("[DONE]"))
		if finishAt < 0 || doneAt < finishAt {
			t.Fatalf("finish/DONE order changed: finish=%d done=%d", finishAt, doneAt)
		}
	})

	t.Run("delayed-reasoning-eligible-at-usage", func(t *testing.T) {
		// The only reasoning bytes of this stream are held as a candidate tail
		// and never complete. They are released by a usage-only frame, so the
		// semantic instant must reflect the source channel's eligibility rather
		// than the usage event that carried the release.
		partial := reasoningToken[:len(reasoningToken)/2]
		wire := privacySSEWire(
			privacyStreamFrame(t, map[string]any{"reasoning_content": partial}, nil),
			privacyUsageFrame(t, map[string]any{"prompt_tokens": 1, "completion_tokens": 2}),
			[]byte("data: [DONE]\n\n"),
		)
		result, rec, err := relayPrivacy(t, wire, true, privacyRelayOpts("", testRequestID, true, fixture.restorer))
		if err != nil || result.TerminalState != TerminalCompleted {
			t.Fatalf("stream relay failed: terminal=%s error=%q err=%v", result.TerminalState, result.ErrorCode, err)
		}
		if result.FirstSemanticAt == nil {
			t.Fatal("a delayed eligible reasoning tail recorded no semantic instant")
		}
		if got := downstreamReasoning(t, rec.Body.Bytes()); got != partial {
			t.Fatalf("released reasoning is %d bytes, want %d", len(got), len(partial))
		}
		if len(result.PrivacyRestored) != 0 {
			t.Fatalf("an incomplete reasoning tail reported %v", result.PrivacyRestored)
		}
		usageAt := bytes.Index(rec.Body.Bytes(), []byte(`"prompt_tokens":1`))
		reasoningAt := bytes.Index(rec.Body.Bytes(), []byte(partial))
		if usageAt < 0 || reasoningAt < 0 || usageAt < reasoningAt {
			t.Fatalf("reasoning/usage order changed: reasoning=%d usage=%d", reasoningAt, usageAt)
		}
	})

	t.Run("tool-only-arguments-are-semantic", func(t *testing.T) {
		wire := privacySSEWire(
			privacyStreamFrame(t, privacyToolDelta(0, "call-only", "write", replacement, true), nil),
			privacyStreamFrame(t, map[string]any{}, "tool_calls"),
			[]byte("data: [DONE]\n\n"),
		)
		result, rec, err := relayPrivacy(t, wire, true, privacyRelayOpts("", testRequestID, true, fixture.restorer))
		if err != nil || result.TerminalState != TerminalCompleted {
			t.Fatalf("tool-only relay failed: terminal=%s error=%q err=%v", result.TerminalState, result.ErrorCode, err)
		}
		if result.FirstSemanticAt == nil {
			t.Fatal("restored tool output recorded no semantic instant")
		}
		if result.PrivacyRestored[replacement] != 1 {
			t.Fatalf("tool-only restored count = %d, want 1", result.PrivacyRestored[replacement])
		}
		joined, _ := downstreamToolArguments(t, rec.Body.Bytes())
		if joined[0] != value {
			t.Fatalf("restored tool-only arguments are %d bytes, want %d", len(joined[0]), len(value))
		}
	})
}

// TestPrivacyArgumentsContinueAcrossUsage pins the usage-only boundary of an
// arguments channel. A retained tail is released unchanged at that boundary, but
// the channel's inner-JSON string state has to survive it: later fragments must
// keep producing valid inner JSON, including replacements whose originals contain
// quotes and backslashes.
func TestPrivacyArgumentsContinueAcrossUsage(t *testing.T) {
	splitValue := "SYNTHETIC_USAGE_SPLIT_ARGUMENT_4c10"
	quotedValue := "SYNTHETIC_USAGE_QUOTED_ARGUMENT \"q\" \\back\\ line\n中文"
	fixture := newPrivacyWordFixture(t, splitValue, quotedValue)
	splitToken := fixture.replacement[splitValue]
	quotedToken := fixture.replacement[quotedValue]
	cut := len(splitToken) / 2
	if cut == 0 || cut == len(splitToken) {
		t.Fatalf("replacement of %d bytes cannot be split", len(splitToken))
	}
	argumentsHead := `{"env":"` + splitToken[:cut]
	argumentsTail := splitToken[cut:] + `","quoted":"` + quotedToken + `"}`
	wire := privacySSEWire(
		privacyStreamFrame(t, privacyToolDelta(0, "call-usage", "write", argumentsHead, true), nil),
		privacyUsageFrame(t, map[string]any{"prompt_tokens": 2, "completion_tokens": 3, "total_tokens": 5}),
		privacyStreamFrame(t, privacyToolDelta(0, "", "", argumentsTail, false), nil),
		privacyStreamFrame(t, map[string]any{}, "tool_calls"),
		[]byte("data: [DONE]\n\n"),
	)
	result, rec, err := relayPrivacy(t, wire, true, privacyRelayOpts("", testRequestID, true, fixture.restorer))
	if err != nil || result.TerminalState != TerminalCompleted {
		t.Fatalf("stream relay failed: terminal=%s error=%q err=%v", result.TerminalState, result.ErrorCode, err)
	}
	joined, names := downstreamToolArguments(t, rec.Body.Bytes())
	if !json.Valid([]byte(joined[0])) {
		t.Fatalf("arguments after a usage frame are not valid inner JSON (%d bytes)", len(joined[0]))
	}
	var arguments map[string]string
	if err := json.Unmarshal([]byte(joined[0]), &arguments); err != nil {
		t.Fatalf("arguments after a usage frame did not decode: %v", err)
	}
	if arguments["quoted"] != quotedValue {
		t.Fatalf("post-usage arguments changed: quoted=%d bytes, want %d", len(arguments["quoted"]), len(quotedValue))
	}
	// The replacement already released at the usage boundary cannot be restored
	// afterwards; it is forwarded unchanged instead of being duplicated or
	// corrupting the surrounding inner JSON.
	if arguments["env"] != splitToken {
		t.Fatalf("released argument tail is %d bytes, want the %d-byte replacement", len(arguments["env"]), len(splitToken))
	}
	if result.PrivacyRestored[quotedToken] != 1 || len(result.PrivacyRestored) != 1 {
		t.Fatalf("post-usage restored counts = %v, want exactly the quoted replacement", result.PrivacyRestored)
	}
	if len(names[0]) != 1 || names[0][0] != "write" {
		t.Fatalf("tool metadata was repeated or lost: %v", names)
	}
	if bytes.Count(rec.Body.Bytes(), []byte(`"total_tokens":5`)) != 1 {
		t.Fatal("usage was not forwarded exactly once")
	}
	if bytes.Contains(rec.Body.Bytes(), []byte(quotedValue)) {
		t.Fatal("an original value with quotes leaked downstream unescaped")
	}
	if result.BytesForwarded != int64(rec.Body.Len()) {
		t.Fatalf("BytesForwarded = %d, want %d", result.BytesForwarded, rec.Body.Len())
	}
}

// privacyEnvelopeFrame builds one synthetic choice-zero frame that carries
// top-level and choice-level vendor metadata and an optional usage object.
func privacyEnvelopeFrame(t *testing.T, delta map[string]any, finish any, usage map[string]any) []byte {
	t.Helper()
	payload := map[string]any{
		"id":                 "chatcmpl-synthetic",
		"object":             "chat.completion.chunk",
		"model":              "synthetic-model",
		"system_fingerprint": "synthetic-fingerprint",
		"vendor_blob":        "SYNTH_TOP_EXTRA",
		"choices": []any{
			map[string]any{
				"index":         0,
				"delta":         delta,
				"finish_reason": finish,
				"logprobs":      map[string]any{"vendor_marker": "SYNTH_CHOICE_EXTRA"},
			},
		},
	}
	if usage != nil {
		payload["usage"] = usage
	}
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("build synthetic envelope frame: %v", err)
	}
	return []byte("data: " + string(data) + "\n\n")
}

// TestPrivacyEnvelopeMetadataExactlyOnce proves a source envelope is neither
// lost nor repeated: it travels once even when every text fragment is retained
// as a candidate tail, and a terminal frame that already delivered restored text
// does not copy the envelope a second time.
func TestPrivacyEnvelopeMetadataExactlyOnce(t *testing.T) {
	value := "SYNTHETIC_ENVELOPE_VALUE_1f27"
	fixture := newPrivacyWordFixture(t, value)
	replacement := fixture.replacement[value]
	cut := len(replacement) / 2
	if cut == 0 || cut == len(replacement) {
		t.Fatalf("replacement of %d bytes cannot be split", len(replacement))
	}
	usage := map[string]any{"prompt_tokens": 3, "completion_tokens": 4, "total_tokens": 9}
	markers := []string{"SYNTH_TOP_EXTRA", "SYNTH_CHOICE_EXTRA", `"system_fingerprint":"synthetic-fingerprint"`}
	checkOnce := func(t *testing.T, body []byte, extra ...string) {
		t.Helper()
		for _, marker := range append(append([]string(nil), markers...), extra...) {
			if got := bytes.Count(body, []byte(marker)); got != 1 {
				t.Fatalf("%q appears %d times downstream, want once", marker, got)
			}
		}
	}

	t.Run("buffered-text-keeps-envelope", func(t *testing.T) {
		// The first delta's whole text is held as a candidate tail, so no text
		// frame is emitted while that event is current. Its envelope must still
		// travel, and the completed text must appear when the tail completes.
		wire := privacySSEWire(
			privacyEnvelopeFrame(t, map[string]any{"content": replacement[:cut]}, nil, nil),
			privacyStreamFrame(t, map[string]any{"content": replacement[cut:]}, nil),
			privacyStreamFrame(t, map[string]any{}, "stop"),
			[]byte("data: [DONE]\n\n"),
		)
		result, rec, err := relayPrivacy(t, wire, true, privacyRelayOpts("", testRequestID, true, fixture.restorer))
		if err != nil || result.TerminalState != TerminalCompleted {
			t.Fatalf("buffered relay failed: terminal=%s error=%q err=%v", result.TerminalState, result.ErrorCode, err)
		}
		checkOnce(t, rec.Body.Bytes())
		if got := downstreamContent(t, rec.Body.Bytes()); got != value {
			t.Fatalf("buffered content is %d bytes, want %d", len(got), len(value))
		}
		if result.PrivacyRestored[replacement] != 1 || len(result.PrivacyRestored) != 1 {
			t.Fatalf("buffered counts = %v, want 1", result.PrivacyRestored)
		}
	})

	t.Run("terminal-with-text-keeps-envelope-once", func(t *testing.T) {
		wire := privacySSEWire(
			privacyEnvelopeFrame(t, map[string]any{"content": replacement}, "stop", usage),
			[]byte("data: [DONE]\n\n"),
		)
		result, rec, err := relayPrivacy(t, wire, true, privacyRelayOpts("", testRequestID, true, fixture.restorer))
		if err != nil || result.TerminalState != TerminalCompleted {
			t.Fatalf("terminal relay failed: terminal=%s error=%q err=%v", result.TerminalState, result.ErrorCode, err)
		}
		checkOnce(t, rec.Body.Bytes(), `"total_tokens":9`, `"chatcmpl-synthetic"`)
		if got := downstreamContent(t, rec.Body.Bytes()); got != value {
			t.Fatalf("terminal content is %d bytes, want %d", len(got), len(value))
		}
		if result.PrivacyRestored[replacement] != 1 || len(result.PrivacyRestored) != 1 {
			t.Fatalf("terminal counts = %v, want 1", result.PrivacyRestored)
		}
	})

	t.Run("max-size-envelope-once-with-text", func(t *testing.T) {
		// A vendor envelope that fills almost the whole frame bound is borrowed,
		// not copied. Under the approved budget the borrowed input event and the
		// output frame carrying its envelope are both charged, so the largest
		// envelope that fits the two-frame budget is pinned at the real allocation
		// point: it restores and travels exactly once.
		build := func(padding int) []byte {
			payload := map[string]any{
				"id":          "chatcmpl-synthetic",
				"object":      "chat.completion.chunk",
				"model":       "synthetic-model",
				"vendor_blob": strings.Repeat("e", padding),
				"choices":     []any{map[string]any{"index": 0, "delta": map[string]any{"content": "head " + replacement}, "finish_reason": nil}},
			}
			encoded, err := json.Marshal(payload)
			if err != nil {
				t.Fatalf("build synthetic huge-envelope frame: %v", err)
			}
			return []byte("data: " + string(encoded) + "\n\n")
		}
		runPadding := func(padding int) (RelayResult, *httptest.ResponseRecorder, error) {
			frame := build(padding)
			if len(frame) > MaxSSEEventBytes {
				return RelayResult{}, nil, errors.New("synthetic frame above the scanner bound")
			}
			wire := privacySSEWire(frame, privacyStreamFrame(t, map[string]any{}, "stop"), []byte("data: [DONE]\n\n"))
			return relayPrivacy(t, wire, true, privacyRelayOpts("", testRequestID, true, fixture.restorer))
		}
		lo, hi := 0, MaxSSEEventBytes
		for lo < hi {
			mid := (lo + hi + 1) / 2
			result, _, err := runPadding(mid)
			if err == nil && result.TerminalState == TerminalCompleted {
				lo = mid
			} else {
				hi = mid - 1
			}
		}
		if lo <= 0 {
			t.Fatal("no synthetic envelope fits the pending budget")
		}
		frame := build(lo)
		envelope := strings.Repeat("e", lo)
		wire := privacySSEWire(frame, privacyStreamFrame(t, map[string]any{}, "stop"), []byte("data: [DONE]\n\n"))
		result, rec, err := relayPrivacy(t, wire, true, privacyRelayOpts("", testRequestID, true, fixture.restorer))
		if err != nil || result.TerminalState != TerminalCompleted {
			t.Fatalf("largest fitting envelope relay failed: terminal=%s error=%q err=%v", result.TerminalState, result.ErrorCode, err)
		}
		if got := bytes.Count(rec.Body.Bytes(), []byte(envelope)); got != 1 {
			t.Fatalf("the %d-byte envelope appears %d times downstream, want 1", len(envelope), got)
		}
		if got := downstreamContent(t, rec.Body.Bytes()); got != "head "+value {
			t.Fatalf("huge-envelope content is %d bytes, want %d", len(got), len("head "+value))
		}
		if result.PrivacyRestored[replacement] != 1 {
			t.Fatalf("huge-envelope count = %d, want 1", result.PrivacyRestored[replacement])
		}
		for i, ev := range downstreamEvents(t, rec.Body.Bytes()) {
			if len(ev.Raw) > MaxSSEEventBytes {
				t.Fatalf("downstream event %d is %d bytes, above the bound", i, len(ev.Raw))
			}
		}
	})

	t.Run("nonterminal-usage-forwarded-once", func(t *testing.T) {
		// A vendor that reports usage on a choice-bearing, non-terminal frame
		// must still have it forwarded exactly once, after the restored text of
		// that event and before the terminal marker.
		wire := privacySSEWire(
			privacyEnvelopeFrame(t, map[string]any{"content": replacement[:cut]}, nil, nil),
			privacyUsageCarrierFrame(t, map[string]any{"content": replacement[cut:]}, usage),
			privacyStreamFrame(t, map[string]any{}, "stop"),
			[]byte("data: [DONE]\n\n"),
		)
		result, rec, err := relayPrivacy(t, wire, true, privacyRelayOpts("", testRequestID, true, fixture.restorer))
		if err != nil || result.TerminalState != TerminalCompleted {
			t.Fatalf("non-terminal usage relay failed: terminal=%s error=%q err=%v", result.TerminalState, result.ErrorCode, err)
		}
		checkOnce(t, rec.Body.Bytes(), `"total_tokens":9`)
		if got := downstreamContent(t, rec.Body.Bytes()); got != value {
			t.Fatalf("non-terminal usage content is %d bytes, want %d", len(got), len(value))
		}
		if result.PrivacyRestored[replacement] != 1 || len(result.PrivacyRestored) != 1 {
			t.Fatalf("non-terminal usage counts = %v, want 1", result.PrivacyRestored)
		}
		usageAt := bytes.Index(rec.Body.Bytes(), []byte(`"total_tokens":9`))
		finishAt := bytes.Index(rec.Body.Bytes(), []byte(`"finish_reason":"stop"`))
		doneAt := bytes.Index(rec.Body.Bytes(), []byte("[DONE]"))
		if usageAt < 0 || finishAt < usageAt || doneAt < finishAt {
			t.Fatalf("usage/terminal order changed: usage=%d finish=%d done=%d", usageAt, finishAt, doneAt)
		}
	})

	t.Run("terminal-with-tool-metadata-once", func(t *testing.T) {
		wire := privacySSEWire(
			privacyEnvelopeFrame(t, privacyToolDelta(0, "call-once", "write", replacement, true), "tool_calls", usage),
			[]byte("data: [DONE]\n\n"),
		)
		result, rec, err := relayPrivacy(t, wire, true, privacyRelayOpts("", testRequestID, true, fixture.restorer))
		if err != nil || result.TerminalState != TerminalCompleted {
			t.Fatalf("tool relay failed: terminal=%s error=%q err=%v", result.TerminalState, result.ErrorCode, err)
		}
		checkOnce(t, rec.Body.Bytes(), `"total_tokens":9`, `"call-once"`, `"name":"write"`)
		joined, _ := downstreamToolArguments(t, rec.Body.Bytes())
		if joined[0] != value {
			t.Fatalf("restored arguments are %d bytes, want %d", len(joined[0]), len(value))
		}
		if result.PrivacyRestored[replacement] != 1 {
			t.Fatalf("tool counts = %d, want 1", result.PrivacyRestored[replacement])
		}
		if result.FirstSemanticAt == nil {
			t.Fatal("delivered tool output recorded no semantic instant")
		}
	})
}

// TestPrivacyPendingBudgetOwnedRepresentations pins the two-frame pending budget
// to every representation that is simultaneously live: the borrowed upstream
// event frame (the approved input budget), the decoded restorable text, the
// Restorer chunk being framed and the one encoded output frame.
//
// The checks observe the production allocation points through the stream's trace
// hook rather than summing a ledger by hand: every payload buffer the adapter
// allocates must be a reserved output frame whose size is reserved before the
// buffer exists, and an event whose input and expansion cannot coexist must fail
// before any frame buffer is allocated.
func TestPrivacyPendingBudgetOwnedRepresentations(t *testing.T) {
	prefix := "SYNTHBUDGETOWNED"

	// pushOwned runs one synthetic event through a fresh stream and reports the
	// accounted high-water mark, the largest emitted frame, the body, every
	// traced allocation point and the emitted frame buffers.
	pushOwned := func(t *testing.T, fixture *privacyRelayFixture, frame []byte) (peak, largest int, out []byte, allocs []privacyAllocation, emitted [][]byte) {
		t.Helper()
		stream := newPrivacyStream(fixture.restorer)
		stream.trace = func(kind string, size, reserved int, buf []byte) {
			allocs = append(allocs, privacyAllocation{kind: kind, size: size, reserved: reserved, buf: buf})
		}
		var body bytes.Buffer
		emit := func(f privacyFrame) error {
			if len(f.Raw) > MaxSSEEventBytes {
				t.Fatalf("downstream frame is %d bytes, above the %d-byte bound", len(f.Raw), MaxSSEEventBytes)
			}
			if owned := stream.owned.total(); owned > maxPrivacyPendingBytes {
				t.Fatalf("frame owned %d bytes, above the %d-byte pending cap", owned, maxPrivacyPendingBytes)
			}
			if len(f.Raw) > largest {
				largest = len(f.Raw)
			}
			if f.Raw != nil {
				emitted = append(emitted, f.Raw)
			}
			body.Write(f.Raw)
			return nil
		}
		if err := stream.push(Event{Data: frame[len("data: ") : len(frame)-2], Raw: frame}, emit); err != nil {
			t.Fatalf("push event: %v", err)
		}
		// Only the event push is compared with allocations: DONE is forwarded
		// verbatim from the borrowed input and allocates nothing.
		eventAllocs := append([]privacyAllocation(nil), allocs...)
		eventEmitted := append([][]byte(nil), emitted...)
		eventBody := append([]byte(nil), body.Bytes()...)
		if err := stream.push(Event{Data: []byte("[DONE]"), Raw: []byte("data: [DONE]\n\n")}, emit); err != nil {
			t.Fatalf("push done: %v", err)
		}
		return stream.peakOwned(), largest, eventBody, eventAllocs, eventEmitted
	}

	// everyFrameReserved checks that each allocation is one reserved output frame
	// and that no payload buffer exists without a matching reservation. A probe or
	// an encoded intermediate would show up as a frame allocation that is not an
	// emitted frame, or as a reservation made after its buffer was filled.
	everyFrameReserved := func(t *testing.T, allocs []privacyAllocation, emitted [][]byte) {
		t.Helper()
		sizes := make(map[int]int, len(emitted))
		for _, frame := range emitted {
			sizes[len(frame)]++
		}
		// Each allocated frame buffer must be the exact buffer handed to emit,
		// so an intermediate encoding that is later copied cannot pass.
		identities := make(map[*byte]int, len(emitted))
		for _, frame := range emitted {
			if len(frame) == 0 {
				t.Fatal("an emitted frame has no buffer")
			}
			identities[&frame[0]]++
		}
		if len(allocs) == 0 || allocs[0].kind != "input" {
			t.Fatalf("first traced allocation is %q, want the input event", firstKind(allocs))
		}
		frameAllocs := 0
		for _, alloc := range allocs {
			if alloc.kind == "frame" {
				frameAllocs++
			}
		}
		// Exactly one payload buffer per emitted frame: an extra allocation of a
		// frame-shaped size is a probe or an intermediate encoding.
		if frameAllocs != len(emitted) {
			t.Fatalf("traced %d payload frame allocation(s) for %d emitted frame(s), want one each", frameAllocs, len(emitted))
		}
		// A frame buffer may only exist after its reservation: walk the trace in
		// order and require an unmatched reserve of the same size immediately
		// before each frame allocation.
		var pendingReserves []int
		for i, alloc := range allocs {
			switch alloc.kind {
			case "input":
				// Every push charges its own borrowed event frame first; the
				// first trace overall must be that input. A later input belongs to
				// a later push (DONE in these helpers).
			case "reserve":
				pendingReserves = append(pendingReserves, alloc.size)
				if alloc.reserved < alloc.size || alloc.reserved > maxPrivacyPendingBytes {
					t.Fatalf("reservation %d of %d bytes traced %d reserved, want the frame included and inside the cap", i, alloc.size, alloc.reserved)
				}
			case "frame":
				matched := false
				for j := len(pendingReserves) - 1; j >= 0; j-- {
					if pendingReserves[j] == alloc.size {
						pendingReserves = append(pendingReserves[:j], pendingReserves[j+1:]...)
						matched = true
						break
					}
				}
				if !matched {
					t.Fatalf("frame allocation %d of %d bytes has no earlier reservation of that size, so the buffer was allocated before it was charged", i, alloc.size)
				}
				if sizes[alloc.size] == 0 {
					t.Fatalf("frame allocation %d of %d bytes has no emitted frame", i, alloc.size)
				}
				sizes[alloc.size]--
				if len(alloc.buf) != alloc.size {
					t.Fatalf("frame allocation %d has no buffer of its reserved size", i)
				}
				if identities[&alloc.buf[0]] == 0 {
					t.Fatalf("frame allocation %d of %d bytes is not the buffer that was emitted: an intermediate copy exists", i, alloc.size)
				}
				identities[&alloc.buf[0]]--
			case "chunk", "text":
				if alloc.reserved > maxPrivacyPendingBytes {
					t.Fatalf("%s allocation %d reserved %d bytes, above the cap", alloc.kind, i, alloc.reserved)
				}
			default:
				t.Fatalf("unexpected allocation kind %q", alloc.kind)
			}
		}
		if len(pendingReserves) != 0 {
			t.Fatalf("%d reservation(s) never produced an emitted frame", len(pendingReserves))
		}
		for size, remaining := range sizes {
			if remaining != 0 {
				t.Fatalf("%d emitted %d-byte frame(s) had no allocation", remaining, size)
			}
		}
	}

	t.Run("input-charged-before-any-frame", func(t *testing.T) {
		fixture, original := newPrivacyLongFixture(t, prefix, 8<<10)
		token := fixture.replacement[original]
		wire := privacyStreamFrame(t, map[string]any{"content": token}, nil)
		peak, largest, out, allocs, emitted := pushOwned(t, fixture, wire)
		if got := downstreamContent(t, out); got != original {
			t.Fatalf("restored content is %d bytes, want %d", len(got), len(original))
		}
		if allocs[0].kind != "input" || allocs[0].size != len(wire) {
			t.Fatalf("input allocation = %+v, want the %d-byte event first", allocs[0], len(wire))
		}
		// The borrowed input frame stays in the approved budget for the whole
		// push, so the high-water mark covers it, the chunk and the frame.
		if peak < len(wire)+len(original)+largest {
			t.Fatalf("peak owned = %d bytes, want at least the %d-byte input plus %d-byte chunk plus %d-byte frame", peak, len(wire), len(original), largest)
		}
		if peak > maxPrivacyPendingBytes {
			t.Fatalf("peak owned = %d bytes, above the %d-byte cap", peak, maxPrivacyPendingBytes)
		}
		everyFrameReserved(t, allocs, emitted)
	})

	t.Run("borrowed-envelope-referenced-not-copied", func(t *testing.T) {
		fixture, original := newPrivacyLongFixture(t, prefix, 8<<10)
		token := fixture.replacement[original]
		envelope := strings.Repeat("e", 700<<10)
		payload := map[string]any{
			"id":      "chatcmpl-synthetic",
			"object":  "chat.completion.chunk",
			"model":   "synthetic-model",
			"verbose": envelope,
			"choices": []any{
				map[string]any{"index": 0, "delta": map[string]any{"content": token + " tail"}, "finish_reason": nil},
			},
		}
		encoded, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("build synthetic pending frame: %v", err)
		}
		wire := []byte("data: " + string(encoded) + "\n\n")
		if len(wire) > MaxSSEEventBytes {
			t.Fatalf("synthetic upstream frame is %d bytes, above the %d-byte scanner bound", len(wire), MaxSSEEventBytes)
		}
		peak, _, out, allocs, emitted := pushOwned(t, fixture, wire)
		if got := downstreamContent(t, out); got != original+" tail" {
			t.Fatalf("restored content is %d bytes, want %d", len(got), len(original)+5)
		}
		if got := bytes.Count(out, []byte(envelope)); got != 1 {
			t.Fatalf("the %d-byte vendor envelope appears %d times downstream, want 1", len(envelope), got)
		}
		// The input event is charged, so the high-water mark must cover it. The
		// envelope itself is referenced as spans of that frame: no allocated
		// payload buffer may be as large as the envelope except the one emitted
		// frame that carries it, and every allocation is a reserved frame.
		if peak < len(wire) {
			t.Fatalf("peak owned = %d bytes, want at least the %d-byte input", peak, len(wire))
		}
		if peak > maxPrivacyPendingBytes {
			t.Fatalf("peak owned = %d bytes, above the %d-byte cap", peak, maxPrivacyPendingBytes)
		}
		envelopeFrames := 0
		for _, alloc := range allocs {
			if alloc.kind != "frame" {
				continue
			}
			if alloc.size >= len(envelope) {
				envelopeFrames++
			}
		}
		if envelopeFrames == 0 || envelopeFrames > 1 {
			t.Fatalf("allocated %d payload frames the size of the %d-byte envelope, want exactly the one emitted frame", envelopeFrames, len(envelope))
		}
		everyFrameReserved(t, allocs, emitted)
	})

	t.Run("nested-escape-never-builds-oversize", func(t *testing.T) {
		// A tool argument is JSON-escaped inside another JSON string. A
		// quote-and-backslash-heavy original must be priced at its composed
		// escaping so no oversize temporary is ever allocated and retreated from.
		escaped := "SYNTHNESTEDESCAPE"
		value := escaped + strings.Repeat(`"\\\n<>&`, 120_000)
		fixture := newPrivacyRelayFixture(t, func(settings *privacy.Settings) {
			settings.Rules = append(append([]privacy.Rule(nil), settings.Rules...), privacy.Rule{Kind: "PASSWORD", Regex: escaped + `[\s\S]*`})
		}, value)
		token := fixture.replacement[value]
		arguments, err := json.Marshal(map[string]string{"env": token})
		if err != nil {
			t.Fatalf("build synthetic nested arguments: %v", err)
		}
		wire := privacyStreamFrame(t, privacyToolDelta(0, "call-nested", "write", string(arguments), true), nil)
		stream := newPrivacyStream(fixture.restorer)
		var out bytes.Buffer
		emit := func(f privacyFrame) error {
			if len(f.Raw) > MaxSSEEventBytes {
				t.Fatalf("downstream frame is %d bytes, above the %d-byte bound", len(f.Raw), MaxSSEEventBytes)
			}
			out.Write(f.Raw)
			return nil
		}
		if err := stream.push(Event{Data: wire[len("data: ") : len(wire)-2], Raw: wire}, emit); err != nil {
			t.Fatalf("push nested arguments: %v", err)
		}
		if err := stream.push(Event{Data: []byte("[DONE]"), Raw: []byte("data: [DONE]\n\n")}, emit); err != nil {
			t.Fatalf("push done: %v", err)
		}
		// A known escape shape is priced before it is encoded, so every built
		// candidate frame is also emitted: no oversize temporary is created and
		// retreated from.
		for i, ev := range downstreamEvents(t, out.Bytes()) {
			if len(ev.Raw) > MaxSSEEventBytes {
				t.Fatalf("nested event %d is %d bytes, above the %d-byte bound", i, len(ev.Raw), MaxSSEEventBytes)
			}
		}
		if peak := stream.peakOwned(); peak > maxPrivacyPendingBytes {
			t.Fatalf("peak owned = %d bytes, above the %d-byte cap", peak, maxPrivacyPendingBytes)
		}
		joined, _ := downstreamToolArguments(t, out.Bytes())
		if !json.Valid([]byte(joined[0])) {
			t.Fatalf("nested arguments are not valid inner JSON (%d bytes)", len(joined[0]))
		}
		var decoded map[string]string
		if err := json.Unmarshal([]byte(joined[0]), &decoded); err != nil {
			t.Fatalf("nested arguments did not decode: %v", err)
		}
		if decoded["env"] != value {
			t.Fatalf("nested argument is %d bytes, want %d", len(decoded["env"]), len(value))
		}
	})

	t.Run("input-plus-expansion-over-cap-fails-before-frame", func(t *testing.T) {
		// A near-1 MiB vendor envelope plus a 700 KiB expansion cannot coexist
		// with the Restorer chunk and the bounded output frame under the approved
		// two-maximum-frame budget. The contract requires an explicit fixed
		// failure, and it must happen before another payload buffer exists.
		fixture, original := newPrivacyLongFixture(t, prefix, 700<<10)
		token := fixture.replacement[original]
		build := func(padding int) []byte {
			payload := map[string]any{
				"id":      "chatcmpl-synthetic",
				"object":  "chat.completion.chunk",
				"model":   "synthetic-model",
				"verbose": strings.Repeat("e", padding),
				"choices": []any{
					map[string]any{"index": 0, "delta": map[string]any{"content": token}, "finish_reason": nil},
				},
			}
			encoded, err := json.Marshal(payload)
			if err != nil {
				t.Fatalf("build synthetic over-cap frame: %v", err)
			}
			return []byte("data: " + string(encoded) + "\n\n")
		}
		// The envelope frame is now reserved while the input event and decoded
		// text are still live, so choose the largest envelope whose frame plus
		// that input fits the approved two-frame budget. A near-cap borrowed event
		// plus a near-cap expansion is an explicit failure (see the over-cap case
		// in TestPrivacyPendingBudgetOwnedRepresentations).
		lo, hi := 0, MaxSSEEventBytes
		for lo < hi {
			mid := (lo + hi + 1) / 2
			if len(build(mid)) <= MaxSSEEventBytes {
				lo = mid
			} else {
				hi = mid - 1
			}
		}
		wire := build(lo)
		if len(wire) > MaxSSEEventBytes || MaxSSEEventBytes-len(wire) > 512 {
			t.Fatalf("synthetic frame is %d bytes, want within 512 bytes of the %d-byte bound", len(wire), MaxSSEEventBytes)
		}
		var allocs []privacyAllocation
		stream := newPrivacyStream(fixture.restorer)
		stream.trace = func(kind string, size, reserved int, buf []byte) {
			allocs = append(allocs, privacyAllocation{kind: kind, size: size, reserved: reserved, buf: buf})
		}
		emitted := 0
		err := stream.push(Event{Data: wire[len("data: ") : len(wire)-2], Raw: wire}, func(privacyFrame) error {
			emitted++
			return nil
		})
		if !errors.Is(err, errPrivacyRestore) {
			t.Fatalf("over-cap event err = %v, want the fixed restoration failure", err)
		}
		if emitted != 0 {
			t.Fatalf("over-cap event emitted %d frame(s), want none", emitted)
		}
		for _, alloc := range allocs {
			if alloc.kind == "frame" {
				t.Fatalf("over-cap event allocated a %d-byte frame before failing", alloc.size)
			}
			if alloc.reserved > maxPrivacyPendingBytes {
				t.Fatalf("over-cap event reserved %d bytes, above the %d-byte cap", alloc.reserved, maxPrivacyPendingBytes)
			}
		}
		if got := stream.peakOwned(); got > maxPrivacyPendingBytes {
			t.Fatalf("over-cap event peaked at %d bytes, above the %d-byte cap", got, maxPrivacyPendingBytes)
		}
	})

	t.Run("no-intermediate-payload-allocations", func(t *testing.T) {
		// The reviewed encoder materialised the escaped text, delta, choice, body
		// and final frame as separate buffers before charging any of them. A
		// runtime ledger cannot see such a buffer if it is never charged, so the
		// allocation points of the reframing path are pinned structurally: the
		// only payload allocation may be allocFrame, and the tool-identity parser
		// may not re-encode anything.
		source, err := os.ReadFile("privacy_restore.go")
		if err != nil {
			t.Fatalf("read production source: %v", err)
		}
		text := string(source)
		region := between(t, text, "// privacyFrameWriter writes one JSON chat chunk", "// privacyObject splits one already-validated JSON object")
		// Map and key-slice bookkeeping is metadata, not payload. Across the
		// whole adapter the only byte-buffer construction allowed is allocFrame's;
		// the non-stream path encodes through json.Marshal, which this seam does
		// not use.
		if got := strings.Count(text, "make([]byte"); got != 1 {
			t.Fatalf("adapter has %d byte-buffer allocation(s), want exactly the one in allocFrame", got)
		}
		if at := strings.Index(text, "make([]byte"); !strings.Contains(text[at:at+120], "return buf") {
			t.Fatal("the adapter's only byte allocation is not the emitted frame buffer")
		}
		if strings.Contains(region, "[]byte(") {
			t.Fatal("reframing path converts a payload through a new byte slice")
		}
		for _, banned := range []string{"json.Marshal(", "json.NewEncoder(", "strings.Builder", "bytes.Buffer", "bytes.Join(", "append([]byte"} {
			if strings.Contains(region, banned) {
				t.Fatalf("reframing path allocates an intermediate payload via %s", banned)
			}
		}
		groups := between(t, text, "func privacyGroups(", "// hasUsage reports")
		if strings.Contains(groups, "json.Marshal") {
			t.Fatal("tool identity is re-encoded instead of borrowing the event spans")
		}
	})

	t.Run("oversize-event-refused-before-building", func(t *testing.T) {
		fixture, _ := newPrivacyLongFixture(t, prefix, 1<<10)
		fresh := newPrivacyStream(fixture.restorer)
		var allocs []privacyAllocation
		fresh.trace = func(kind string, size, reserved int, buf []byte) {
			allocs = append(allocs, privacyAllocation{kind: kind, size: size, reserved: reserved, buf: buf})
		}
		emitted := 0
		// Above the scanner's per-event bound a caller has bypassed the only
		// production source of events. The adapter must refuse it before it
		// decodes or encodes anything, so the oversize payload never becomes an
		// owned temporary that is only rejected afterwards.
		big := privacyStreamFrame(t, map[string]any{"content": strings.Repeat("y", 1100<<10)}, nil)
		if len(big) <= MaxSSEEventBytes {
			t.Fatalf("synthetic oversize event is %d bytes, want above %d", len(big), MaxSSEEventBytes)
		}
		err := fresh.push(Event{Data: big[len("data: ") : len(big)-2], Raw: big}, func(privacyFrame) error {
			emitted++
			return nil
		})
		if !errors.Is(err, errPrivacyRestore) || emitted != 0 {
			t.Fatalf("oversize event: err=%v emitted=%d, want a refusal before any frame", err, emitted)
		}
		if len(allocs) != 0 {
			t.Fatalf("oversize event traced %d allocation(s), want none", len(allocs))
		}
		if got := fresh.peakOwned(); got != 0 {
			t.Fatalf("oversize event charged %d owned bytes after refusing it", got)
		}
	})
}

// privacyAllocation is one traced payload allocation point of the stream adapter.
type privacyAllocation struct {
	kind     string
	size     int
	reserved int
	buf      []byte
}

// between returns the source text between two markers.
func between(t *testing.T, source, start, end string) string {
	t.Helper()
	i := strings.Index(source, start)
	j := strings.Index(source, end)
	if i < 0 || j < 0 || j <= i {
		t.Fatalf("production markers %q..%q not found", start, end)
	}
	return source[i:j]
}

func firstKind(allocs []privacyAllocation) string {
	if len(allocs) == 0 {
		return ""
	}
	return allocs[0].kind
}

func TestPrivacyRelayChoiceZeroInterleaving(t *testing.T) {
	contentValue := "SYNTHETIC_CONTENT_INTERLEAVED_4a71"
	reasoningValue := "SYNTHETIC_REASONING_INTERLEAVED_9b02"
	argsValue := "SYNTHETIC_ARGS_INTERLEAVED_25de"
	fixture := newPrivacyWordFixture(t, contentValue, reasoningValue, argsValue)
	contentToken := fixture.replacement[contentValue]
	reasoningToken := fixture.replacement[reasoningValue]
	argsToken := fixture.replacement[argsValue]

	arguments, err := json.Marshal(map[string]string{"path": argsToken, "keep": "unchanged"})
	if err != nil {
		t.Fatalf("build synthetic arguments: %v", err)
	}
	argumentsText := string(arguments)
	wantArguments, err := json.Marshal(map[string]string{"path": argsValue, "keep": "unchanged"})
	if err != nil {
		t.Fatalf("build expected arguments: %v", err)
	}
	tokenAt := strings.Index(argumentsText, argsToken)
	if tokenAt < 0 {
		t.Fatalf("argument token is not in %d bytes of synthetic arguments", len(argumentsText))
	}
	// Split the arguments token across two tool frames, keeping the inner JSON
	// string state continuous.
	argsCut := tokenAt + len(argsToken)/2
	wire := privacySSEWire(
		privacyStreamFrame(t, privacyToolDelta(0, "call-0", "read_file", argumentsText[:argsCut], true), nil),
		privacyStreamFrame(t, map[string]any{"content": "one " + contentToken[:6]}, nil),
		privacyStreamFrame(t, privacyToolDelta(1, "call-1", "write_file", `{"raw":"`+argsToken[:8], true), nil),
		privacyStreamFrame(t, map[string]any{"reasoning_content": reasoningToken[:7]}, nil),
		[]byte(": synthetic keep-alive\n\n"),
		privacyStreamFrame(t, map[string]any{"content": contentToken[6:] + " two"}, nil),
		privacyStreamFrame(t, privacyToolDelta(0, "", "", argumentsText[argsCut:], false), nil),
		privacyStreamFrame(t, map[string]any{"reasoning_content": reasoningToken[7:] + " why"}, nil),
		privacyStreamFrame(t, privacyToolDelta(1, "", "", argsToken[8:], false), nil),
		privacyStreamFrame(t, map[string]any{}, "tool_calls"),
		privacyUsageFrame(t, map[string]any{"prompt_tokens": 8, "completion_tokens": 9, "total_tokens": 17}),
		[]byte("data: [DONE]\n\n"),
	)

	pr, pw := io.Pipe()
	t.Cleanup(func() { _ = pr.Close(); _ = pw.Close() })
	produced := make(chan error, 1)
	go func() {
		defer pw.Close()
		for i := 0; i < len(wire); i++ {
			if _, err := pw.Write(wire[i : i+1]); err != nil {
				produced <- err
				return
			}
		}
		produced <- nil
	}()
	resp := sseResponse(nil)
	resp.Body = pr
	rec := newWriterTrackingRecorder()
	result, err := Relay(context.Background(), rec, resp, privacyRelayOpts("", testRequestID, true, fixture.restorer))
	if producerErr := <-produced; producerErr != nil {
		t.Fatalf("bytewise producer failed after %d bytes: %v", len(wire), producerErr)
	}
	if err != nil || result.TerminalState != TerminalCompleted {
		t.Fatalf("stream relay failed: terminal=%s error=%q err=%v", result.TerminalState, result.ErrorCode, err)
	}

	if got := downstreamContent(t, rec.Body.Bytes()); got != "one "+contentValue+" two" {
		t.Fatalf("content restored to %d bytes, want %d", len(got), len("one "+contentValue+" two"))
	}
	if got := downstreamReasoning(t, rec.Body.Bytes()); got != reasoningValue+" why" {
		t.Fatalf("reasoning restored to %d bytes, want %d", len(got), len(reasoningValue+" why"))
	}
	joined, names := downstreamToolArguments(t, rec.Body.Bytes())
	if joined[0] != string(wantArguments) {
		t.Fatalf("tool 0 arguments are %d bytes, want %d", len(joined[0]), len(wantArguments))
	}
	if !json.Valid([]byte(joined[0])) {
		t.Fatalf("restored inner JSON is invalid (%d bytes)", len(joined[0]))
	}
	var args map[string]string
	if err := json.Unmarshal([]byte(joined[0]), &args); err != nil {
		t.Fatalf("restored inner JSON did not decode: %v", err)
	}
	if args["path"] != argsValue || args["keep"] != "unchanged" {
		t.Fatalf("restored arguments changed: path=%d bytes keep=%d bytes", len(args["path"]), len(args["keep"]))
	}
	if joined[1] != `{"raw":"`+argsValue {
		t.Fatalf("opaque arguments are %d bytes, want %d", len(joined[1]), len(`{"raw":"`+argsValue))
	}
	if json.Valid([]byte(joined[1])) {
		t.Fatal("an unfinished opaque arguments fragment was admitted as complete JSON")
	}
	if len(names[0]) != 1 || names[0][0] != "read_file" || len(names[1]) != 1 || names[1][0] != "write_file" {
		t.Fatalf("tool names were repeated or changed: %v", names)
	}
	for _, token := range []string{contentToken, reasoningToken, argsToken} {
		if bytes.Contains(rec.Body.Bytes(), []byte(token)) {
			t.Fatalf("a replacement of %d bytes survived downstream", len(token))
		}
	}
	if result.PrivacyRestored[contentToken] != 1 || result.PrivacyRestored[reasoningToken] != 1 || result.PrivacyRestored[argsToken] != 2 {
		t.Fatalf("interleaved counts = %v", result.PrivacyRestored)
	}
	if result.FirstSemanticAt == nil {
		t.Fatal("interleaved semantic output recorded no semantic instant")
	}
	if result.BytesForwarded != int64(rec.Body.Len()) {
		t.Fatalf("BytesForwarded = %d, want %d", result.BytesForwarded, rec.Body.Len())
	}
	if rec.writes < 8 {
		t.Fatalf("downstream writes = %d, want the reframed stream", rec.writes)
	}
	// The keepalive is forwarded before the rest of the split content token.
	keepAt := bytes.Index(rec.Body.Bytes(), []byte(": synthetic keep-alive"))
	finishAt := bytes.Index(rec.Body.Bytes(), []byte(`"finish_reason":"tool_calls"`))
	usageAt := bytes.Index(rec.Body.Bytes(), []byte(`"total_tokens":17`))
	doneAt := bytes.Index(rec.Body.Bytes(), []byte("[DONE]"))
	if keepAt < 0 || finishAt < keepAt || usageAt < finishAt || doneAt < usageAt {
		t.Fatalf("event order changed: keepalive=%d finish=%d usage=%d done=%d", keepAt, finishAt, usageAt, doneAt)
	}
	// A keepalive must pass a pending candidate tail instead of waiting for it:
	// the content that completes around it is restored only after the comment.
	if contentAt := bytes.Index(rec.Body.Bytes(), []byte(contentValue)); contentAt < keepAt {
		t.Fatalf("content at %d preceded the keepalive at %d: a tail blocked keepalive delivery", contentAt, keepAt)
	}

	// Two tool indices in one upstream delta keep their own ownership and
	// count even though a single event carries both calls.
	both := map[string]any{"tool_calls": []any{
		map[string]any{"index": 0, "id": "call-a", "type": "function", "function": map[string]any{"name": "first", "arguments": argsToken}},
		map[string]any{"index": 1, "id": "call-b", "type": "function", "function": map[string]any{"name": "second", "arguments": argsToken}},
	}}
	wire = privacySSEWire(
		privacyStreamFrame(t, both, nil),
		privacyStreamFrame(t, map[string]any{}, "tool_calls"),
		[]byte("data: [DONE]\n\n"),
	)
	rec = newWriterTrackingRecorder()
	result, err = Relay(context.Background(), rec, sseResponse(wire), privacyRelayOpts("", testRequestID, true, fixture.restorer))
	if err != nil || result.TerminalState != TerminalCompleted {
		t.Fatalf("two-tool relay failed: terminal=%s error=%q err=%v", result.TerminalState, result.ErrorCode, err)
	}
	joined, names = downstreamToolArguments(t, rec.Body.Bytes())
	if joined[0] != argsValue || joined[1] != argsValue {
		t.Fatalf("two-tool arguments are %d and %d bytes, want %d each", len(joined[0]), len(joined[1]), len(argsValue))
	}
	if len(names[0]) != 1 || names[0][0] != "first" || len(names[1]) != 1 || names[1][0] != "second" {
		t.Fatalf("two-tool names were repeated or swapped: %v", names)
	}
	if result.PrivacyRestored[argsToken] != 2 {
		t.Fatalf("two-tool count = %d, want 2", result.PrivacyRestored[argsToken])
	}
	if result.FirstSemanticAt == nil {
		t.Fatal("delivered tool output recorded no semantic instant")
	}
	if result.BytesForwarded != int64(rec.Body.Len()) {
		t.Fatalf("BytesForwarded = %d, want %d", result.BytesForwarded, rec.Body.Len())
	}
}

// writerTrackingRecorder counts downstream writes so a test can prove the
// stream was reframed rather than forwarded as one blob.
type writerTrackingRecorder struct {
	*httptest.ResponseRecorder
	writes int
}

func newWriterTrackingRecorder() *writerTrackingRecorder {
	return &writerTrackingRecorder{ResponseRecorder: httptest.NewRecorder()}
}

func (r *writerTrackingRecorder) Write(p []byte) (int, error) {
	r.writes++
	return r.ResponseRecorder.Write(p)
}

func TestPrivacyRelayExpansionAndFailure(t *testing.T) {
	prefix := "SYNTHBOUNDEDFRAMES"
	longFixture, longOriginal := newPrivacyLongFixture(t, prefix, 1<<20)
	longToken := longFixture.replacement[longOriginal]

	t.Run("bounded-frames", func(t *testing.T) {
		wire := privacySSEWire(
			privacyStreamFrame(t, map[string]any{"content": "head " + longToken + " tail"}, nil),
			privacyStreamFrame(t, map[string]any{}, "stop"),
			[]byte("data: [DONE]\n\n"),
		)
		result, rec, err := relayPrivacy(t, wire, true, privacyRelayOpts("", testRequestID, true, longFixture.restorer))
		if err != nil || result.TerminalState != TerminalCompleted {
			t.Fatalf("stream relay failed: terminal=%s error=%q err=%v", result.TerminalState, result.ErrorCode, err)
		}
		events := downstreamEvents(t, rec.Body.Bytes())
		if len(events) < 2 {
			t.Fatalf("a %d-byte expansion produced %d downstream event(s), want bounded framing", len(longOriginal), len(events))
		}
		for i, ev := range events {
			if len(ev.Raw) > MaxSSEEventBytes {
				t.Fatalf("downstream event %d is %d bytes, above the %d-byte bound", i, len(ev.Raw), MaxSSEEventBytes)
			}
			if !utf8.Valid(ev.Raw) {
				t.Fatalf("downstream event %d is not valid UTF-8", i)
			}
		}
		want := "head " + longOriginal + " tail"
		if got := downstreamContent(t, rec.Body.Bytes()); got != want {
			t.Fatalf("restored content is %d bytes, want %d", len(got), len(want))
		}
		if result.PrivacyRestored[longToken] != 1 || len(result.PrivacyRestored) != 1 {
			t.Fatalf("expanded counts = %v, want 1", result.PrivacyRestored)
		}
		if result.BytesForwarded != int64(rec.Body.Len()) {
			t.Fatalf("BytesForwarded = %d, want %d", result.BytesForwarded, rec.Body.Len())
		}
		if bytes.Contains(rec.Body.Bytes(), []byte(longToken)) {
			t.Fatal("the replacement survived downstream")
		}
	})

	t.Run("arguments-escaped-frames", func(t *testing.T) {
		escaped := "SYNTHETIC_ESCAPE_TARGET"
		value := escaped + ` "quoted" \\backslash\\ line` + "\n" + "中文" + strings.Repeat("异", 400_000)
		argFixture := newPrivacyRelayFixture(t, func(settings *privacy.Settings) {
			settings.Rules = append(append([]privacy.Rule(nil), settings.Rules...), privacy.Rule{Kind: "PASSWORD", Regex: escaped + `[\s\S]*`})
		}, value)
		token := argFixture.replacement[value]
		arguments, err := json.Marshal(map[string]string{"env": token, "keep": "unchanged"})
		if err != nil {
			t.Fatalf("build synthetic arguments: %v", err)
		}
		wire := privacySSEWire(
			privacyStreamFrame(t, privacyToolDelta(0, "call-escaped", "write", string(arguments), true), nil),
			privacyStreamFrame(t, map[string]any{}, "tool_calls"),
			[]byte("data: [DONE]\n\n"),
		)
		result, rec, err := relayPrivacy(t, wire, true, privacyRelayOpts("", testRequestID, true, argFixture.restorer))
		if err != nil || result.TerminalState != TerminalCompleted {
			t.Fatalf("stream relay failed: terminal=%s error=%q err=%v", result.TerminalState, result.ErrorCode, err)
		}
		for i, ev := range downstreamEvents(t, rec.Body.Bytes()) {
			if len(ev.Raw) > MaxSSEEventBytes {
				t.Fatalf("downstream event %d is %d bytes, above the %d-byte bound", i, len(ev.Raw), MaxSSEEventBytes)
			}
			if !utf8.Valid(ev.Raw) {
				t.Fatalf("downstream event %d is not valid UTF-8", i)
			}
		}
		joined, _ := downstreamToolArguments(t, rec.Body.Bytes())
		if !json.Valid([]byte(joined[0])) {
			t.Fatalf("restored arguments are not valid inner JSON (%d bytes)", len(joined[0]))
		}
		var decoded map[string]string
		if err := json.Unmarshal([]byte(joined[0]), &decoded); err != nil {
			t.Fatalf("restored arguments did not decode: %v", err)
		}
		if decoded["env"] != value || decoded["keep"] != "unchanged" {
			t.Fatalf("escaped arguments changed: env=%d bytes keep=%d bytes", len(decoded["env"]), len(decoded["keep"]))
		}
		if result.PrivacyRestored[token] != 1 {
			t.Fatalf("escaped argument count = %d, want 1", result.PrivacyRestored[token])
		}
		if bytes.Contains(rec.Body.Bytes(), []byte(token)) {
			t.Fatal("the argument replacement survived downstream")
		}
	})

	t.Run("utf8-rune-boundary", func(t *testing.T) {
		// A 3-byte rune repeated across the frame boundary must never be split:
		// each output event stays protocol-encodable UTF-8 and the concatenation
		// is exactly the original.
		marker := "SYNTHUTF8RUNE"
		value := marker + strings.Repeat("中文𠮷", 120_000)
		fixture := newPrivacyRelayFixture(t, func(settings *privacy.Settings) {
			settings.Rules = append(append([]privacy.Rule(nil), settings.Rules...), privacy.Rule{Kind: "PASSWORD", Regex: marker + `[\s\S]*`})
		}, value)
		token := fixture.replacement[value]
		wire := privacySSEWire(
			privacyStreamFrame(t, map[string]any{"content": token}, nil),
			privacyStreamFrame(t, map[string]any{}, "stop"),
			[]byte("data: [DONE]\n\n"),
		)
		result, rec, err := relayPrivacy(t, wire, true, privacyRelayOpts("", testRequestID, true, fixture.restorer))
		if err != nil || result.TerminalState != TerminalCompleted {
			t.Fatalf("UTF-8 boundary relay failed: terminal=%s error=%q err=%v", result.TerminalState, result.ErrorCode, err)
		}
		events := downstreamEvents(t, rec.Body.Bytes())
		if len(events) < 2 {
			t.Fatalf("multi-byte expansion produced %d event(s), want bounded framing", len(events))
		}
		for i, ev := range events {
			if len(ev.Raw) > MaxSSEEventBytes {
				t.Fatalf("event %d is %d bytes, above the %d-byte bound", i, len(ev.Raw), MaxSSEEventBytes)
			}
			if !utf8.Valid(ev.Raw) {
				t.Fatalf("event %d is not valid UTF-8", i)
			}
		}
		if got := downstreamContent(t, rec.Body.Bytes()); got != value {
			t.Fatalf("multi-byte content is %d bytes, want %d", len(got), len(value))
		}
		if result.PrivacyRestored[token] != 1 {
			t.Fatalf("multi-byte count = %d, want 1", result.PrivacyRestored[token])
		}
	})

	t.Run("escape-heavy-framing", func(t *testing.T) {
		// Quotes, backslashes, controls and HTML-sensitive runes expand inside
		// a JSON string, so the adapter must bound the actually encoded and
		// framed event, not just the restored source bytes.
		escaped := "SYNTHETIC_ESCAPE_HEAVY"
		value := escaped + strings.Repeat(`"\\\n<>\t&`, 120_000) + "中文"
		fixture := newPrivacyRelayFixture(t, func(settings *privacy.Settings) {
			settings.Rules = append(append([]privacy.Rule(nil), settings.Rules...), privacy.Rule{Kind: "PASSWORD", Regex: escaped + `[\s\S]*`})
		}, value)
		token := fixture.replacement[value]
		wire := privacySSEWire(
			privacyStreamFrame(t, map[string]any{"content": token}, nil),
			privacyStreamFrame(t, map[string]any{}, "stop"),
			[]byte("data: [DONE]\n\n"),
		)
		result, rec, err := relayPrivacy(t, wire, true, privacyRelayOpts("", testRequestID, true, fixture.restorer))
		if err != nil || result.TerminalState != TerminalCompleted {
			t.Fatalf("escape-heavy relay failed: terminal=%s error=%q err=%v", result.TerminalState, result.ErrorCode, err)
		}
		events := downstreamEvents(t, rec.Body.Bytes())
		if len(events) < 2 {
			t.Fatalf("escape-heavy expansion produced %d event(s), want bounded framing", len(events))
		}
		for i, ev := range events {
			if len(ev.Raw) > MaxSSEEventBytes {
				t.Fatalf("event %d is %d bytes, above the %d-byte bound", i, len(ev.Raw), MaxSSEEventBytes)
			}
			if !utf8.Valid(ev.Raw) {
				t.Fatalf("event %d is not valid UTF-8", i)
			}
		}
		if got := downstreamContent(t, rec.Body.Bytes()); got != value {
			t.Fatalf("escape-heavy content is %d bytes, want %d", len(got), len(value))
		}
		if result.PrivacyRestored[token] != 1 || len(result.PrivacyRestored) != 1 {
			t.Fatalf("escape-heavy counts = %v, want 1", result.PrivacyRestored)
		}
	})

	t.Run("retained-frame-budget", func(t *testing.T) {
		// A vendor envelope plus a large expansion must still hold at most the
		// approved two-frame payload: the borrowed input event plus one output
		// frame and the chunk it carries. The envelope is sized so this event is
		// legal; the near-cap over-budget case is covered separately.
		fixture, longOriginal := newPrivacyLongFixture(t, prefix, 700<<10)
		token := fixture.replacement[longOriginal]
		envelope := strings.Repeat("e", 200<<10)
		frame := privacyStreamFrame(t, map[string]any{"content": token + " trailing"}, nil)
		var envelopeFrame map[string]any
		if err := json.Unmarshal(frame[len("data: "):len(frame)-2], &envelopeFrame); err != nil {
			t.Fatalf("decode synthetic frame: %v", err)
		}
		envelopeFrame["vendor_blob"] = envelope
		raw, err := json.Marshal(envelopeFrame)
		if err != nil {
			t.Fatalf("build synthetic envelope: %v", err)
		}
		frame = []byte("data: " + string(raw) + "\n\n")
		if len(frame) > MaxSSEEventBytes {
			t.Fatalf("synthetic upstream frame is %d bytes, above the %d-byte scanner bound", len(frame), MaxSSEEventBytes)
		}

		stream := newPrivacyStream(fixture.restorer)
		var allocs []privacyAllocation
		stream.trace = func(kind string, size, reserved int, buf []byte) {
			allocs = append(allocs, privacyAllocation{kind: kind, size: size, reserved: reserved, buf: buf})
		}
		var frames int
		var out bytes.Buffer
		emit := func(f privacyFrame) error {
			frames++
			if len(f.Raw) > MaxSSEEventBytes {
				t.Fatalf("frame %d is %d bytes, above the %d-byte bound", frames, len(f.Raw), MaxSSEEventBytes)
			}
			// Whatever is live while the frame is written must fit the approved
			// budget, input event included.
			if owned := stream.owned.total(); owned > maxPrivacyPendingBytes {
				t.Fatalf("frame %d owned %d bytes, above the %d-byte budget", frames, owned, maxPrivacyPendingBytes)
			}
			out.Write(f.Raw)
			return nil
		}
		if err := stream.push(Event{Data: frame[len("data: ") : len(frame)-2], Raw: frame}, emit); err != nil {
			t.Fatalf("push large frame: %v", err)
		}
		peak := stream.peakOwned()
		// Later verbatim frames (keepalive, DONE) allocate nothing, so the
		// allocation comparison covers the reframing push only.
		eventAllocs := append([]privacyAllocation(nil), allocs...)
		eventOut := append([]byte(nil), out.Bytes()...)
		if err := stream.push(Event{Data: []byte{}, Raw: []byte(": keepalive\n\n")}, emit); err != nil {
			t.Fatalf("push keepalive: %v", err)
		}
		if err := stream.push(Event{Data: []byte("[DONE]"), Raw: []byte("data: [DONE]\n\n")}, emit); err != nil {
			t.Fatalf("push done: %v", err)
		}
		if frames < 3 {
			t.Fatalf("frames = %d, want the expansion reframed", frames)
		}
		// The borrowed input frame, the decoded 700 KiB text, the Restorer chunk
		// and the output frame all stay inside the two-frame budget, so the
		// high-water mark must cover the input plus the expansion's decoded size.
		if peak > maxPrivacyPendingBytes || peak <= len(frame)+len(longOriginal) {
			t.Fatalf("peak owned = %d bytes, want above input %d plus decoded %d and at most %d", peak, len(frame), len(longOriginal), maxPrivacyPendingBytes)
		}
		// Every payload buffer created while framing this event is a reserved
		// output frame; no probe or nested encoded intermediate is allocated.
		emitted := downstreamEvents(t, eventOut)
		sizes := make(map[int]int, len(emitted))
		for _, ev := range emitted {
			sizes[len(ev.Raw)]++
		}
		sawInput := false
		var reserves []int
		for i, alloc := range eventAllocs {
			switch alloc.kind {
			case "input":
				if !sawInput && alloc.size != len(frame) {
					t.Fatalf("first input charge is %d bytes, want the %d-byte event", alloc.size, len(frame))
				}
				sawInput = true
			case "reserve":
				reserves = append(reserves, alloc.size)
			case "frame":
				matched := false
				for j := len(reserves) - 1; j >= 0; j-- {
					if reserves[j] == alloc.size {
						reserves = append(reserves[:j], reserves[j+1:]...)
						matched = true
						break
					}
				}
				if !matched {
					t.Fatalf("frame allocation %d of %d bytes has no earlier reservation of that size", i, alloc.size)
				}
				if sizes[alloc.size] == 0 {
					t.Fatalf("frame allocation %d of %d bytes has no emitted frame", i, alloc.size)
				}
				sizes[alloc.size]--
			case "chunk", "text":
			default:
				t.Fatalf("unexpected allocation kind %q", alloc.kind)
			}
			if alloc.reserved > maxPrivacyPendingBytes {
				t.Fatalf("%s allocation %d reserved %d bytes, above the cap", alloc.kind, i, alloc.reserved)
			}
		}
		if len(reserves) != 0 {
			t.Fatalf("%d frame reservation(s) produced no emitted frame", len(reserves))
		}
		if !sawInput {
			t.Fatal("the borrowed input event was never charged")
		}
		for size, remaining := range sizes {
			if remaining != 0 {
				t.Fatalf("%d emitted %d-byte frame(s) had no allocation", remaining, size)
			}
		}
		// A large vendor envelope belongs to the upstream event, not to every
		// bounded continuation frame.
		if got := bytes.Count(out.Bytes(), []byte(envelope)); got != 1 {
			t.Fatalf("the %d-byte vendor envelope appears %d times downstream, want 1", len(envelope), got)
		}
		if got := downstreamContent(t, out.Bytes()); got != longOriginal+" trailing" {
			t.Fatalf("restored content is %d bytes, want %d", len(got), len(longOriginal)+len(" trailing"))
		}
	})

	t.Run("write-failure-second-frame", func(t *testing.T) {
		fixture, original := newPrivacyLongFixture(t, prefix, 700<<10)
		token := fixture.replacement[original]
		wire := privacySSEWire(
			privacyStreamFrame(t, map[string]any{"content": token}, nil),
			privacyStreamFrame(t, map[string]any{}, "stop"),
			[]byte("data: [DONE]\n\n"),
		)
		w := &frameFailWriter{failOnWrite: 2, partial: 10}
		resp := sseResponse(wire)
		result, err := Relay(context.Background(), w, resp, privacyRelayOpts("", testRequestID, true, fixture.restorer))
		if err == nil || result.ErrorCode != CodeDownstreamWriteFailed {
			t.Fatalf("err = %v, code = %q, want %s", err, result.ErrorCode, CodeDownstreamWriteFailed)
		}
		if result.TerminalState != TerminalFailed || result.CommitState != CommitYes {
			t.Fatalf("terminal=%s commit=%s", result.TerminalState, result.CommitState)
		}
		if w.writeCalls != 2 || w.accepted <= w.partial {
			t.Fatalf("writes = %d, accepted = %d, want a full first frame and a partial second frame", w.writeCalls, w.accepted)
		}
		if result.BytesForwarded != int64(w.accepted) {
			t.Fatalf("BytesForwarded = %d, want the %d bytes the writer accepted", result.BytesForwarded, w.accepted)
		}
		if len(result.PrivacyRestored) != 0 {
			t.Fatalf("an unwritten expansion reported %d restored replacement(s)", len(result.PrivacyRestored))
		}
		if bytes.Contains(w.body.Bytes(), []byte("[DONE]")) {
			t.Fatal("a write failure synthesized DONE")
		}
	})

	t.Run("flush-failure-second-frame", func(t *testing.T) {
		fixture, original := newPrivacyLongFixture(t, prefix, 700<<10)
		token := fixture.replacement[original]
		wire := privacySSEWire(
			privacyStreamFrame(t, map[string]any{"content": token}, nil),
			privacyStreamFrame(t, map[string]any{}, "stop"),
			[]byte("data: [DONE]\n\n"),
		)
		w := &flushCountingWriter{failAfter: 1}
		resp := sseResponse(wire)
		result, err := Relay(context.Background(), w, resp, privacyRelayOpts("", testRequestID, true, fixture.restorer))
		if err == nil || result.ErrorCode != CodeDownstreamWriteFailed {
			t.Fatalf("err = %v, code = %q, want %s", err, result.ErrorCode, CodeDownstreamWriteFailed)
		}
		if result.TerminalState != TerminalFailed || result.CommitState != CommitYes {
			t.Fatalf("terminal=%s commit=%s", result.TerminalState, result.CommitState)
		}
		if result.BytesForwarded != int64(w.accepted) || w.accepted == 0 {
			t.Fatalf("BytesForwarded = %d, want the %d bytes written", result.BytesForwarded, w.accepted)
		}
		if len(result.PrivacyRestored) != 0 {
			t.Fatalf("a flush failure reported %d restored replacement(s)", len(result.PrivacyRestored))
		}
		if bytes.Contains(w.body.Bytes(), []byte("[DONE]")) {
			t.Fatal("a flush failure synthesized DONE")
		}
	})
}

// frameFailWriter accepts complete frames until the configured write call, then
// reports a partial acceptance together with a write error. It proves that a
// partially written expansion frame counts only the bytes the writer accepted.
type frameFailWriter struct {
	header      http.Header
	body        bytes.Buffer
	accepted    int
	writeCalls  int
	failOnWrite int
	partial     int
}

func (w *frameFailWriter) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}
func (w *frameFailWriter) WriteHeader(int) {}
func (w *frameFailWriter) Write(p []byte) (int, error) {
	w.writeCalls++
	n := len(p)
	if w.writeCalls == w.failOnWrite {
		n = w.partial
	}
	w.accepted += n
	w.body.Write(p[:n])
	if n < len(p) {
		return n, errors.New("downstream connection lost")
	}
	return n, nil
}
func (w *frameFailWriter) Flush() {}

// flushCountingWriter accepts every write and fails the configured flush.
type flushCountingWriter struct {
	header    http.Header
	body      bytes.Buffer
	accepted  int
	writes    int
	flushes   int
	failAfter int
}

func (w *flushCountingWriter) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}
func (w *flushCountingWriter) WriteHeader(int) {}
func (w *flushCountingWriter) Write(p []byte) (int, error) {
	w.writes++
	w.accepted += len(p)
	return w.body.Write(p)
}
func (w *flushCountingWriter) FlushError() error {
	w.flushes++
	if w.flushes > w.failAfter {
		return errors.New("downstream flush failed")
	}
	return nil
}

// TestPrivacyRestoreFailureAfterCommit pins the committed-stream failure
// contract: a restoration failure after valid bytes were written records the
// failed, already-committed state only. It writes no second JSON body, sends no
// DONE, and reports a fixed error that carries no response content.
func TestPrivacyRestoreFailureAfterCommit(t *testing.T) {
	value := "SYNTHETIC_COMMITTED_FAILURE_3a19"
	fixture := newPrivacyWordFixture(t, value)
	replacement := fixture.replacement[value]
	// The Restorer admits at most 128 logical channels per request. A stream
	// that introduces 129 tool-argument channels is a real post-commit
	// restoration failure rather than an injected one.
	frames := [][]byte{privacyStreamFrame(t, map[string]any{"content": "kept-prefix"}, nil)}
	for index := 0; index < 129; index++ {
		frames = append(frames, privacyStreamFrame(t, privacyToolDelta(index, fmt.Sprintf("call-%d", index), "tool", replacement, true), nil))
	}
	frames = append(frames, []byte("data: [DONE]\n\n"))
	wire := privacySSEWire(frames...)

	w := httptest.NewRecorder()
	options := privacyRelayOpts("", testRequestID, true, fixture.restorer)
	callbacks := 0
	options.OnFirstSemantic = func() { callbacks++ }
	result, err := Relay(context.Background(), w, sseResponse(wire), options)
	if err == nil || result.TerminalState != TerminalFailed || result.ErrorCode != CodeTransformFailed {
		t.Fatalf("terminal=%s error=%q err=%v", result.TerminalState, result.ErrorCode, err)
	}
	if callbacks != 1 || result.BusinessSuccess || result.Recovery != (upstream.RecoveryEvidence{}) {
		t.Fatalf("failed privacy stream evidence = %+v, callbacks=%d", result, callbacks)
	}
	if result.CommitState != CommitYes || w.Code != http.StatusOK {
		t.Fatalf("commit=%s status=%d, want an already-committed 200", result.CommitState, w.Code)
	}
	body := w.Body.Bytes()
	if bytes.Contains(body, []byte("[DONE]")) {
		t.Fatal("a post-commit restoration failure synthesized DONE")
	}
	if bytes.Contains(body, []byte(`"error"`)) || bytes.Contains(body, []byte(`"code"`)) {
		t.Fatalf("a post-commit restoration failure wrote an error body (%d bytes)", len(body))
	}
	if !bytes.Contains(body, []byte("kept-prefix")) {
		t.Fatalf("the committed prefix was lost (%d bytes)", len(body))
	}
	if bytes.Contains(body, []byte(replacement)) {
		t.Fatal("an unrestorable replacement leaked downstream")
	}
	if result.BytesForwarded != int64(len(body)) {
		t.Fatalf("BytesForwarded = %d, want %d", result.BytesForwarded, len(body))
	}
	// Only frames that were fully written and flushed are counted: the channel
	// budget rejects the 128th argument channel, so its frame never exists.
	if got := result.PrivacyRestored[replacement]; got != 127 {
		t.Fatalf("restored counts = %d for the shared replacement, want 127 written frames", got)
	}
	if len(result.PrivacyRestored) != 1 {
		t.Fatalf("restored replacement keys = %d, want 1", len(result.PrivacyRestored))
	}
}

func TestPrivacyStreamScannerBufferReuse(t *testing.T) {
	value := "SYNTHETIC_BUFFER_REUSE_0f4c"
	fixture := newPrivacyWordFixture(t, value)
	replacement := fixture.replacement[value]
	cut := len(replacement) / 2
	if cut == 0 {
		t.Fatal("replacement cannot be split")
	}

	stream := newPrivacyStream(fixture.restorer)
	var out bytes.Buffer
	var writes [][]byte
	emit := func(f privacyFrame) error {
		writes = append(writes, append([]byte(nil), f.Raw...))
		out.Write(f.Raw)
		return nil
	}

	// The first frame's slices are only valid until the next scanner call, so
	// mutate the backing arrays after push. A retained tail must be an owned
	// copy, not a window into the scanner buffer.
	firstData := privacyTempData(`{"choices":[{"index":0,"delta":{"content":"head ` + replacement[:cut] + `"}}]}`)
	firstRaw := privacyTempRaw(firstData)
	if err := stream.push(Event{Data: firstData, Raw: firstRaw}, emit); err != nil {
		t.Fatalf("push first fragment: %v", err)
	}
	for i := range firstData {
		firstData[i] = 'x'
	}
	for i := range firstRaw {
		firstRaw[i] = 'x'
	}

	secondData := []byte(`{"choices":[{"index":0,"delta":{"content":"` + replacement[cut:] + ` end"}}]}`)
	if err := stream.push(Event{Data: secondData, Raw: privacyTempRaw(secondData)}, emit); err != nil {
		t.Fatalf("push second fragment: %v", err)
	}
	if err := stream.push(Event{Data: []byte("[DONE]"), Raw: []byte("data: [DONE]\n\n")}, emit); err != nil {
		t.Fatalf("push done: %v", err)
	}
	if got := downstreamContent(t, out.Bytes()); got != "head "+value+" end" {
		t.Fatalf("retained tail was polluted by buffer reuse: %d bytes, want %d", len(got), len("head "+value+" end"))
	}
	if len(writes) < 2 {
		t.Fatalf("writes = %d, want the expansion reframed", len(writes))
	}
}

func privacyTempData(jsonObject string) []byte {
	buf := make([]byte, len(jsonObject))
	copy(buf, jsonObject)
	return buf
}

func privacyTempRaw(data []byte) []byte {
	raw := []byte("data: ")
	raw = append(raw, data...)
	raw = append(raw, '\n', '\n')
	return raw
}

// TestPrivacyTerminalNullableDeltaHasNoDuplicateKeys pins the sequential encoder
// to one key per field. A terminal frame that merely repeats a restorable field
// as null/empty (or tool_calls:null) still carries the released candidate tail of
// that same field, so the encoder must not write the upstream null and the
// synthesized text/call as two keys of one JSON object. json.Valid accepts such a
// duplicate, so every downstream frame is checked with the production strict
// scanner. Logical text/tool attribution, usage, finish and DONE semantics and
// the nil-restorer byte-identity path must all stay unchanged.
func TestPrivacyTerminalNullableDeltaHasNoDuplicateKeys(t *testing.T) {
	contentValue := "SYNTHETIC_DUP_CONTENT_51af"
	reasoningValue := "SYNTHETIC_DUP_REASONING_7c02"
	argsValue := "SYNTHETIC_DUP_ARGUMENTS_93be"
	fixture := newPrivacyWordFixture(t, contentValue, reasoningValue, argsValue)
	contentToken := fixture.replacement[contentValue]
	reasoningToken := fixture.replacement[reasoningValue]
	argsToken := fixture.replacement[argsValue]
	half := func(token string) string {
		if len(token) < 2 {
			t.Fatalf("replacement of %d bytes cannot be split", len(token))
		}
		return token[:len(token)/2]
	}

	usage := privacyUsageFrame(t, map[string]any{"prompt_tokens": 3, "completion_tokens": 4, "total_tokens": 21})
	cases := []struct {
		name             string
		wire             []byte
		content          string
		reasoning        string
		arguments        string
		toolName         string
		finish           string
		wantSemantic     bool
		otherReplacement string
	}{
		{
			name:             "content-null-terminal",
			wire:             privacySSEWire(privacyStreamFrame(t, map[string]any{"content": half(contentToken)}, nil), privacyStreamFrame(t, map[string]any{"content": nil}, "stop"), usage, []byte("data: [DONE]\n\n")),
			content:          half(contentToken),
			finish:           "stop",
			wantSemantic:     true,
			otherReplacement: contentToken,
		},
		{
			name:             "content-empty-terminal",
			wire:             privacySSEWire(privacyStreamFrame(t, map[string]any{"content": half(contentToken)}, nil), privacyStreamFrame(t, map[string]any{"content": ""}, "stop"), []byte("data: [DONE]\n\n")),
			content:          half(contentToken),
			finish:           "stop",
			wantSemantic:     true,
			otherReplacement: contentToken,
		},
		{
			name:             "reasoning-null-terminal",
			wire:             privacySSEWire(privacyStreamFrame(t, map[string]any{"reasoning_content": half(reasoningToken)}, nil), privacyStreamFrame(t, map[string]any{"reasoning_content": nil}, "stop"), []byte("data: [DONE]\n\n")),
			reasoning:        half(reasoningToken),
			finish:           "stop",
			wantSemantic:     true,
			otherReplacement: reasoningToken,
		},
		{
			name:             "reasoning-empty-terminal",
			wire:             privacySSEWire(privacyStreamFrame(t, map[string]any{"reasoning_content": half(reasoningToken)}, nil), privacyStreamFrame(t, map[string]any{"reasoning_content": ""}, "stop"), []byte("data: [DONE]\n\n")),
			reasoning:        half(reasoningToken),
			finish:           "stop",
			wantSemantic:     true,
			otherReplacement: reasoningToken,
		},
		{
			name:             "content-null-and-tool-calls-null-terminal",
			wire:             privacySSEWire(privacyStreamFrame(t, map[string]any{"content": half(contentToken)}, nil), privacyStreamFrame(t, privacyToolDelta(0, "call-dup", "write", half(argsToken), true), nil), privacyStreamFrame(t, map[string]any{"content": nil, "tool_calls": nil}, "stop"), []byte("data: [DONE]\n\n")),
			content:          half(contentToken),
			arguments:        half(argsToken),
			toolName:         "write",
			finish:           "stop",
			wantSemantic:     true,
			otherReplacement: contentToken,
		},
		{
			name:             "tool-calls-null-terminal",
			wantSemantic:     true,
			wire:             privacySSEWire(privacyStreamFrame(t, privacyToolDelta(0, "call-dup", "write", half(argsToken), true), nil), privacyStreamFrame(t, map[string]any{"tool_calls": nil}, "tool_calls"), []byte("data: [DONE]\n\n")),
			arguments:        half(argsToken),
			toolName:         "write",
			finish:           "tool_calls",
			otherReplacement: argsToken,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Run("nil-restorer-is-byte-identical", func(t *testing.T) {
				result, rec, err := relayPrivacy(t, tc.wire, true, privacyRelayOpts("", testRequestID, true, nil))
				if err != nil || result.TerminalState != TerminalCompleted {
					t.Fatalf("nil restorer relay failed: terminal=%s error=%q err=%v", result.TerminalState, result.ErrorCode, err)
				}
				if !bytes.Equal(rec.Body.Bytes(), tc.wire) {
					t.Fatalf("nil restorer changed %d upstream bytes into %d downstream bytes", len(tc.wire), rec.Body.Len())
				}
			})

			result, rec, err := relayPrivacy(t, tc.wire, true, privacyRelayOpts("", testRequestID, true, fixture.restorer))
			if err != nil || result.TerminalState != TerminalCompleted {
				t.Fatalf("stream relay failed: terminal=%s error=%q err=%v", result.TerminalState, result.ErrorCode, err)
			}
			body := rec.Body.Bytes()
			events := requireDuplicateFreeDownstreamFrames(t, body)

			if got := downstreamContent(t, body); got != tc.content {
				t.Fatalf("content is %d bytes, want %d", len(got), len(tc.content))
			}
			if got := downstreamReasoning(t, body); got != tc.reasoning {
				t.Fatalf("reasoning is %d bytes, want %d", len(got), len(tc.reasoning))
			}
			joined, names := downstreamToolArguments(t, body)
			if joined[0] != tc.arguments {
				t.Fatalf("tool 0 arguments are %d bytes, want %d", len(joined[0]), len(tc.arguments))
			}
			if tc.toolName == "" {
				if len(joined) != 0 || len(names) != 0 {
					t.Fatalf("a content/reasoning stream emitted tool attribution: %v %v", joined, names)
				}
			} else if len(names[0]) != 1 || names[0][0] != tc.toolName {
				t.Fatalf("tool names were repeated or changed: %v", names)
			}
			// The released prefix is incomplete, so it stays text and no
			// replacement is completed or echoed downstream.
			if len(tc.otherReplacement) > 0 && bytes.Contains(body, []byte(tc.otherReplacement)) {
				t.Fatalf("a %d-byte replacement survived downstream", len(tc.otherReplacement))
			}
			if len(result.PrivacyRestored) != 0 {
				t.Fatalf("restored counts = %v, want none for an incomplete released tail", result.PrivacyRestored)
			}
			if (result.FirstSemanticAt != nil) != tc.wantSemantic {
				t.Fatalf("semantic instant present = %t, want %t", result.FirstSemanticAt != nil, tc.wantSemantic)
			}
			if result.BytesForwarded != int64(len(body)) {
				t.Fatalf("BytesForwarded = %d, want %d", result.BytesForwarded, len(body))
			}

			finish := []byte(`"finish_reason":"` + tc.finish + `"`)
			if got := bytes.Count(body, finish); got != 1 {
				t.Fatalf("finish_reason appears %d times downstream, want once", got)
			}
			if bytes.Contains(tc.wire, []byte(`"total_tokens":21`)) {
				if got := bytes.Count(body, []byte(`"total_tokens":21`)); got != 1 {
					t.Fatalf("usage appears %d times downstream, want once", got)
				}
			}
			if got := bytes.Count(body, []byte("[DONE]")); got != 1 {
				t.Fatalf("DONE appears %d times downstream, want once", got)
			}
			if !bytes.HasSuffix(body, []byte("data: [DONE]\n\n")) {
				t.Fatal("the reframed stream does not end with the upstream DONE")
			}
			if last := events[len(events)-1]; !last.IsDone() {
				t.Fatal("the final downstream event is not DONE")
			}
			for i, ev := range events {
				if len(ev.Raw) > MaxSSEEventBytes {
					t.Fatalf("downstream event %d is %d bytes, above the bound", i, len(ev.Raw))
				}
			}
		})
	}
}

func TestPrivacyStreamContextCancellationStopsProduction(t *testing.T) {
	// The adapter is synchronous: a cancelled relay context surfaces through
	// the writer/commit gate, not through an adapter goroutine. This test pins
	// that no frame is emitted after the context is done.
	value := "SYNTHETIC_CANCELLED_7e33"
	fixture := newPrivacyWordFixture(t, value)
	replacement := fixture.replacement[value]
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	wire := privacySSEWire(
		privacyStreamFrame(t, map[string]any{"content": replacement}, nil),
		[]byte("data: [DONE]\n\n"),
	)
	w := newWriterTrackingRecorder()
	options := privacyRelayOpts("", testRequestID, true, fixture.restorer)
	callbacks := 0
	options.OnFirstSemantic = func() { callbacks++ }
	result, err := Relay(ctx, w, sseResponse(wire), options)
	if err == nil || result.TerminalState != TerminalCancelled {
		t.Fatalf("terminal=%s error=%q err=%v", result.TerminalState, result.ErrorCode, err)
	}
	if result.CommitState != CommitNo || w.writes != 0 {
		t.Fatalf("commit=%s writes=%d, want no downstream write", result.CommitState, w.writes)
	}
	if callbacks != 0 || result.BusinessSuccess || result.Recovery != (upstream.RecoveryEvidence{}) {
		t.Fatalf("cancelled privacy stream evidence = %+v, callbacks=%d", result, callbacks)
	}
}
