package gateway

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"sluice/internal/privacy"
	"sluice/internal/protocol"
)

func nativeRestoredText(events []protocol.Event) string {
	var out strings.Builder
	for _, ev := range events {
		if ev.Kind == protocol.EventText {
			out.WriteString(ev.Text)
		}
	}
	return out.String()
}

func TestNativeRestoreInputAndTemporaryBudget(t *testing.T) {
	t.Run("opaque input remains live during shared drain", func(t *testing.T) {
		r, _, token := newNativeRuleFixture(t, "NATIVE_INPUT_BUDGET_", 1<<20, false)
		restore := newNativeRestore(r)
		body := nativeRestorePlaceholderBody(t, token)
		for _, kind := range []protocol.EventKind{protocol.EventText, protocol.EventThinking} {
			if out, err := restore.push(protocol.Event{Kind: kind, Text: body}); err != nil || len(out) != 0 {
				t.Fatalf("retain body: events=%d err=%v", len(out), err)
			}
		}
		out, err := restore.push(protocol.Event{Kind: protocol.EventOpaque, Text: strings.Repeat("s", 800<<10)})
		if err == nil {
			total := 0
			for _, ev := range out {
				total += len(ev.Text)
			}
			t.Fatalf("accepted %d bytes of retained output including current opaque input", total)
		}
		if len(out) != 0 {
			t.Fatal("failed drain returned output")
		}
		if out, err := restore.finish(); err == nil || len(out) != 0 {
			t.Fatalf("failure flushed events=%d err=%v", len(out), err)
		}
	})
	t.Run("tail concatenation coexists with input and output", func(t *testing.T) {
		r, _, token := newNativeRuleFixture(t, "NATIVE_CONCAT_BUDGET_", 64, false)
		restore := newNativeRestore(r)
		cut := len(token) / 2
		if out, err := restore.push(protocol.Event{Kind: protocol.EventText, Text: token[:cut]}); err != nil || len(out) != 0 {
			t.Fatalf("retain prefix: events=%d err=%v", len(out), err)
		}
		fragment := token[cut:] + strings.Repeat(".", 800<<10)
		out, err := restore.push(protocol.Event{Kind: protocol.EventText, Text: fragment})
		if err == nil {
			t.Fatalf("accepted input=%d + concatenation=%d + first output block=%d", len(fragment), cut+len(fragment), len(out[0].Text))
		}
		if len(out) != 0 {
			t.Fatal("failed push returned output")
		}
		if out, err := restore.finish(); err == nil || len(out) != 0 {
			t.Fatalf("failure flushed events=%d err=%v", len(out), err)
		}
	})
}

// Decode native wire frames rather than manufacturing the identity that the
// decoder is responsible for assigning.
func nativeRestoreDecoded(t *testing.T, id protocol.ID, restore *nativeRestore, payloads []string) ([]protocol.Event, error) {
	t.Helper()
	d, err := protocol.NewDecoder(id)
	if err != nil {
		t.Fatal(err)
	}
	var out []protocol.Event
	push := func(frames []protocol.Frame) error {
		for _, frame := range frames {
			for _, ev := range frame.Events {
				restored, err := restore.push(ev)
				if err != nil {
					return err
				}
				out = append(out, restored...)
			}
		}
		return nil
	}
	for _, payload := range payloads {
		wire := []byte("data: " + payload + "\n\n")
		// Exercise network fragmentation independently from native-frame identity.
		for start := 0; start < len(wire); start += 7 {
			frames, err := d.Feed(wire[start:min(start+7, len(wire))])
			if err != nil {
				t.Fatalf("decode: %v", err)
			}
			if err := push(frames); err != nil {
				return out, err
			}
		}
	}
	frames, err := d.Close()
	if err != nil {
		t.Fatalf("decoder close: %v", err)
	}
	if err := push(frames); err != nil {
		return out, err
	}
	tail, err := restore.finish()
	return append(out, tail...), err
}

func nativeMessagesThinking(blocks ...string) []string {
	out := []string{`{"type":"message_start","message":{"id":"m","role":"assistant","model":"m","content":[]}}`}
	out = append(out, blocks...)
	return append(out, `{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`, `{"type":"message_stop"}`)
}

func TestNativeRestoreResponsesReasoningTailIdentity(t *testing.T) {
	const original = "NATIVE_RESPONSES_REASONING_214a"
	fixture := newPrivacyWordFixture(t, original)
	token := fixture.replacement[original]
	// An incomplete placeholder prefix remains literal when the sealed item
	// closes the summary, but it still belongs to that exact reasoning item.
	tail := token[:len(token)/2]
	output, err := nativeRestoreDecoded(t, protocol.OpenAIResponses, newNativeRestore(fixture.restorer), []string{
		`{"type":"response.created","response":{"id":"r","model":"m"}}`,
		fmt.Sprintf(`{"type":"response.reasoning_summary_text.delta","item_id":"rs_1","delta":%q}`, tail),
		fmt.Sprintf(`{"type":"response.output_item.done","item":{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":%q}],"encrypted_content":"SYNTHETIC_CIPHER"}}`, tail),
		`{"type":"response.completed","response":{"id":"r","model":"m","status":"completed"}}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	for i, ev := range output {
		if ev.Kind == protocol.EventThinking {
			if ev.ID != "rs_1" || ev.Text != tail || i+1 >= len(output) || output[i+1].Kind != protocol.EventOpaque || output[i+1].ID != ev.ID {
				t.Fatalf("lost reasoning identity at the sealed item boundary: %+v", output)
			}
			return
		}
	}
	t.Fatal("missing reasoning summary")
}

func TestNativeRestoreMessagesDecoderIdentity(t *testing.T) {
	const original = "NATIVE_MESSAGES_IDENTITY_73a1"
	for _, rewrittenSigned := range []bool{false, true} {
		t.Run(fmt.Sprintf("rewritten_signed_%t", rewrittenSigned), func(t *testing.T) {
			fixture := newPrivacyWordFixture(t, original)
			token := fixture.replacement[original]
			cut := len(token) / 2
			blocks := []string{
				fmt.Sprintf(`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":%q}}`, token[:cut]),
				fmt.Sprintf(`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":%q}}`, token[cut:]),
			}
			if rewrittenSigned {
				blocks = append(blocks, `{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"SIGNED"}}`)
			}
			blocks = append(blocks,
				`{"type":"content_block_stop","index":0}`,
				`{"type":"content_block_start","index":1,"content_block":{"type":"thinking","thinking":"UNCHANGED","signature":"SIGNED_START"}}`,
				`{"type":"content_block_delta","index":1,"delta":{"type":"signature_delta","signature":"SIGNED"}}`,
				`{"type":"content_block_stop","index":1}`)
			restore := newNativeRestore(fixture.restorer)
			out, err := nativeRestoreDecoded(t, protocol.AnthropicMessages, restore, nativeMessagesThinking(blocks...))
			if rewrittenSigned {
				if err == nil {
					t.Fatal("signature covering restored deltas passed")
				}
				if tail, err := restore.finish(); err == nil || len(tail) != 0 {
					t.Fatal("signature failure flushed a successful tail")
				}
				return
			}
			if err != nil {
				t.Fatalf("unchanged signed block rejected after unrelated restoration: %v", err)
			}
			if nativeRestoredThinking(out) != original+"UNCHANGED" {
				t.Fatal("thinking deltas changed ownership or bytes")
			}
			found := false
			for _, ev := range out {
				if ev.Kind == protocol.EventSignature {
					found = ev.ItemIndex == 1 && ev.Signature == "SIGNED"
				}
			}
			if !found {
				t.Fatal("signature did not retain block 1 identity")
			}
		})
	}
}

func TestNativeRestoreGeminiDecoderIdentity(t *testing.T) {
	const original = "NATIVE_GEMINI_IDENTITY_5b12"
	t.Run("distinct parts in one frame", func(t *testing.T) {
		fixture := newPrivacyWordFixture(t, original)
		payload := fmt.Sprintf(`{"candidates":[{"content":{"role":"model","parts":[{"text":%q},{"text":"UNCHANGED","thoughtSignature":"SIGNED"}]},"index":0,"finishReason":"STOP"}]}`, fixture.replacement[original])
		out, err := nativeRestoreDecoded(t, protocol.Gemini, newNativeRestore(fixture.restorer), []string{payload})
		if err != nil {
			t.Fatalf("unchanged signed part rejected after unrelated restoration: %v", err)
		}
		if nativeRestoredText(out) != original+"UNCHANGED" {
			t.Fatal("Gemini parts changed bytes")
		}
	})
	t.Run("cross frame restoration still rejects covering signature", func(t *testing.T) {
		fixture := newPrivacyWordFixture(t, original)
		token := fixture.replacement[original]
		cut := len(token) / 2
		restore := newNativeRestore(fixture.restorer)
		out, err := nativeRestoreDecoded(t, protocol.Gemini, restore, []string{
			fmt.Sprintf(`{"candidates":[{"content":{"parts":[{"text":%q}]},"index":0}]}`, token[:cut]),
			fmt.Sprintf(`{"candidates":[{"content":{"parts":[{"text":%q}]},"index":0}]}`, token[cut:]),
			`{"candidates":[{"content":{"parts":[{"text":"","thoughtSignature":"SIGNED"}]},"index":0,"finishReason":"STOP"}]}`,
		})
		if err == nil || nativeRestoredText(out) != original {
			t.Fatalf("cross-frame restored content lost its covering signature: events=%d err=%v", len(out), err)
		}
		if tail, err := restore.finish(); err == nil || len(tail) != 0 {
			t.Fatal("signature failure flushed a successful tail")
		}
	})
	t.Run("tool arguments are independent of signed text", func(t *testing.T) {
		fixture := newPrivacyWordFixture(t, original)
		token := fixture.replacement[original]
		out, err := nativeRestoreDecoded(t, protocol.Gemini, newNativeRestore(fixture.restorer), []string{
			fmt.Sprintf(`{"candidates":[{"content":{"parts":[{"functionCall":{"id":"a","name":"f","args":{"x":%q}}}]},"index":0}]}`, token),
			fmt.Sprintf(`{"candidates":[{"content":{"parts":[{"functionCall":{"id":"b","name":"f","args":{"x":%q}}}]},"index":0}]}`, token),
			`{"candidates":[{"content":{"parts":[{"text":"UNCHANGED","thoughtSignature":"SIGNED"}]},"index":0,"finishReason":"STOP"}]}`,
		})
		if err != nil || nativeRestoredText(out) != "UNCHANGED" || nativeRestoredArguments(out, 0) != `{"x":"`+original+`"}` || nativeRestoredArguments(out, 1) != `{"x":"`+original+`"}` {
			t.Fatalf("tool/text identity mixed: events=%d err=%v", len(out), err)
		}
	})
}

func TestNativeRestoreChatDecoderOpaqueArguments(t *testing.T) {
	const original = "NATIVE_CHAT_ARGUMENT_29a4"
	for _, args := range []string{"", "not-json " + original, `{"unfinished":"` + original} {
		t.Run(fmt.Sprintf("bytes_%d", len(args)), func(t *testing.T) {
			fixture := newPrivacyWordFixture(t, original)
			encoded, err := json.Marshal(strings.ReplaceAll(args, original, fixture.replacement[original]))
			if err != nil {
				t.Fatal(err)
			}
			payload := fmt.Sprintf(`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"c","type":"function","function":{"name":"f","arguments":%s}}]},"finish_reason":null}]}`, encoded)
			out, err := nativeRestoreDecoded(t, protocol.OpenAIChat, newNativeRestore(fixture.restorer), []string{payload, `{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`, `[DONE]`})
			if err != nil || nativeRestoredArguments(out, 0) != args {
				t.Fatalf("opaque arguments changed: events=%d err=%v", len(out), err)
			}
		})
	}
}

func nativeRestoredThinking(events []protocol.Event) string {
	var out strings.Builder
	for _, ev := range events {
		if ev.Kind == protocol.EventThinking {
			out.WriteString(ev.Text)
		}
	}
	return out.String()
}

func nativeRestoredArguments(events []protocol.Event, index int) string {
	var out strings.Builder
	for _, ev := range events {
		if ev.Kind == protocol.EventToolArgs && ev.Index == index {
			out.WriteString(ev.Text)
		}
	}
	return out.String()
}

// newNativeRuleFixture masks one synthetic prefix rule value. Rules have no
// 256-byte word cap, so the test can exercise large tails and expansions while
// still using the real service-free privacy engine.
func newNativeRuleFixture(t *testing.T, prefix string, size int, preserve bool) (*privacy.Restorer, string, string) {
	t.Helper()
	if size <= len(prefix) {
		t.Fatalf("synthetic rule value size %d is too small for prefix %q", size, prefix)
	}
	original := prefix + strings.Repeat("a", size-len(prefix))
	fixture := newPrivacyRelayFixture(t, func(settings *privacy.Settings) {
		settings.PreserveFormat = preserve
		settings.Rules = append(settings.Rules, privacy.Rule{Kind: "PASSWORD", Prefix: prefix})
	}, original)
	replacement, ok := fixture.replacement[original]
	if !ok || replacement == "" || replacement == original {
		t.Fatalf("synthetic rule value was not masked: replacement=%t", ok)
	}
	return fixture.restorer, original, replacement
}

// TestNativeRestoreIsolationAndBounds exercises the standard-event restore
// boundary: restoration across frames and argument deltas, independent
// text/reasoning/item/tool channels, and the approved incremental bounds.
func TestNativeRestoreIsolationAndBounds(t *testing.T) {
	const (
		valueA = "NATIVE_RESTORE_ALPHA_6c2d"
		valueB = "NATIVE_RESTORE_BETA_9f4e"
	)

	t.Run("cross-frame text and argument deltas", func(t *testing.T) {
		fixture := newPrivacyWordFixture(t, valueA)
		replacement := fixture.replacement[valueA]
		cut := len(replacement) / 2
		if cut == 0 || cut == len(replacement) {
			t.Fatalf("replacement of %d bytes cannot be split", len(replacement))
		}
		restore := newNativeRestore(fixture.restorer)

		var text strings.Builder
		out, err := restore.push(protocol.Event{Kind: protocol.EventText, ItemIndex: 3, Text: "before " + replacement[:cut]})
		if err != nil {
			t.Fatalf("first text fragment failed: %v", err)
		}
		text.WriteString(nativeRestoredText(out))
		out, err = restore.push(protocol.Event{Kind: protocol.EventText, ItemIndex: 3, Text: replacement[cut:] + " after"})
		if err != nil {
			t.Fatalf("second text fragment failed: %v", err)
		}
		text.WriteString(nativeRestoredText(out))
		if got, want := text.String(), "before "+valueA+" after"; got != want {
			t.Fatalf("cross-frame text = %q, want %q", got, want)
		}

		var arguments strings.Builder
		out, err = restore.push(protocol.Event{Kind: protocol.EventToolArgs, Index: 4, Text: `{"x":"` + replacement[:cut]})
		if err != nil {
			t.Fatalf("first argument fragment failed: %v", err)
		}
		arguments.WriteString(nativeRestoredArguments(out, 4))
		out, err = restore.push(protocol.Event{Kind: protocol.EventToolArgs, Index: 4, Text: replacement[cut:] + `","y":2}`})
		if err != nil {
			t.Fatalf("second argument fragment failed: %v", err)
		}
		arguments.WriteString(nativeRestoredArguments(out, 4))
		if got, want := arguments.String(), `{"x":"`+valueA+`","y":2}`; got != want {
			t.Fatalf("cross-frame arguments = %q, want %q", got, want)
		}

		out, err = restore.push(protocol.Event{Kind: protocol.EventToolArgs, Index: 5, Text: "not-json " + replacement + " tail"})
		if err != nil {
			t.Fatalf("non-JSON Chat-style arguments failed: %v", err)
		}
		if got, want := nativeRestoredArguments(out, 5), "not-json "+valueA+" tail"; got != want {
			t.Fatalf("non-JSON arguments changed = %q, want %q", got, want)
		}
	})

	t.Run("nested JSON escaping", func(t *testing.T) {
		const quoted = `NATIVE_QUOTE_"BACKSLASH_\VALUE`
		fixture := newPrivacyWordFixture(t, quoted)
		replacement := fixture.replacement[quoted]
		restore := newNativeRestore(fixture.restorer)
		out, err := restore.push(protocol.Event{
			Kind:  protocol.EventToolArgs,
			Index: 0,
			Text:  `{"x":"` + replacement + `"}`,
		})
		if err != nil {
			t.Fatalf("nested argument restore failed: %v", err)
		}
		if got, want := nativeRestoredArguments(out, 0), `{"x":"NATIVE_QUOTE_\"BACKSLASH_\\VALUE"}`; got != want {
			t.Fatalf("nested JSON escaping = %q, want %q", got, want)
		}
	})

	t.Run("item tool and field channels are independent", func(t *testing.T) {
		fixture := newPrivacyWordFixture(t, valueA, valueB)
		a, b := fixture.replacement[valueA], fixture.replacement[valueB]
		if len(a) < 4 || len(b) < 4 {
			t.Fatal("synthetic replacements are too short to split")
		}
		cutA, cutB := len(a)/2, len(b)/2
		restore := newNativeRestore(fixture.restorer)

		// Two content items must keep separate tails.
		if _, err := restore.push(protocol.Event{Kind: protocol.EventText, ItemIndex: 0, Text: a[:cutA]}); err != nil {
			t.Fatalf("item A prefix: %v", err)
		}
		if _, err := restore.push(protocol.Event{Kind: protocol.EventText, ItemIndex: 1, Text: b[:cutB]}); err != nil {
			t.Fatalf("item B prefix: %v", err)
		}
		out, err := restore.push(protocol.Event{Kind: protocol.EventText, ItemIndex: 0, Text: a[cutA:]})
		if err != nil {
			t.Fatalf("item A suffix: %v", err)
		}
		if got := nativeRestoredText(out); got != valueA {
			t.Fatalf("item A restored %q, want its own value", got)
		}
		out, err = restore.push(protocol.Event{Kind: protocol.EventText, ItemIndex: 1, Text: b[cutB:]})
		if err != nil {
			t.Fatalf("item B suffix: %v", err)
		}
		if got := nativeRestoredText(out); got != valueB {
			t.Fatalf("item B restored %q, want its own value", got)
		}

		// Two tool calls must keep separate argument tails.
		if _, err := restore.push(protocol.Event{Kind: protocol.EventToolArgs, Index: 0, Text: a[:cutA]}); err != nil {
			t.Fatalf("tool A prefix: %v", err)
		}
		if _, err := restore.push(protocol.Event{Kind: protocol.EventToolArgs, Index: 1, Text: b[:cutB]}); err != nil {
			t.Fatalf("tool B prefix: %v", err)
		}
		out, err = restore.push(protocol.Event{Kind: protocol.EventToolArgs, Index: 0, Text: a[cutA:]})
		if err != nil {
			t.Fatalf("tool A suffix: %v", err)
		}
		if got := nativeRestoredArguments(out, 0); got != valueA {
			t.Fatalf("tool A restored %q, want its own value", got)
		}
		if got := nativeRestoredArguments(out, 1); got != "" {
			t.Fatalf("tool B emitted from tool A's suffix: %q", got)
		}
		out, err = restore.push(protocol.Event{Kind: protocol.EventToolArgs, Index: 1, Text: b[cutB:]})
		if err != nil {
			t.Fatalf("tool B suffix: %v", err)
		}
		if got := nativeRestoredArguments(out, 1); got != valueB {
			t.Fatalf("tool B restored %q, want its own value", got)
		}

		// Text and reasoning in one item are independent fields.
		if _, err := restore.push(protocol.Event{Kind: protocol.EventText, ItemIndex: 7, Text: a[:cutA]}); err != nil {
			t.Fatalf("text prefix: %v", err)
		}
		if _, err := restore.push(protocol.Event{Kind: protocol.EventThinking, ItemIndex: 7, Text: b[:cutB]}); err != nil {
			t.Fatalf("reasoning prefix: %v", err)
		}
		out, err = restore.push(protocol.Event{Kind: protocol.EventText, ItemIndex: 7, Text: a[cutA:]})
		if err != nil {
			t.Fatalf("text suffix: %v", err)
		}
		if got := nativeRestoredText(out); got != valueA {
			t.Fatalf("text field restored %q, want its own value", got)
		}
		if got := nativeRestoredThinking(out); got != "" {
			t.Fatalf("reasoning field emitted from text suffix: %q", got)
		}
		out, err = restore.push(protocol.Event{Kind: protocol.EventThinking, ItemIndex: 7, Text: b[cutB:]})
		if err != nil {
			t.Fatalf("reasoning suffix: %v", err)
		}
		if got := nativeRestoredThinking(out); got != valueB {
			t.Fatalf("reasoning field restored %q, want its own value", got)
		}
	})

	t.Run("signature follows released content", func(t *testing.T) {
		fixture := newPrivacyWordFixture(t, valueA)
		replacement := fixture.replacement[valueA]
		restore := newNativeRestore(fixture.restorer)
		prefix := replacement[:len(replacement)/2]
		if _, err := restore.push(protocol.Event{Kind: protocol.EventThinking, ItemIndex: 0, Text: prefix}); err != nil {
			t.Fatalf("thinking prefix failed: %v", err)
		}
		out, err := restore.push(protocol.Event{Kind: protocol.EventSignature, Signature: "SIGNED", Origin: protocol.AnthropicMessages})
		if err != nil {
			t.Fatalf("signature push failed: %v", err)
		}
		if len(out) != 2 || out[0].Kind != protocol.EventThinking || out[0].Text != prefix || out[1].Kind != protocol.EventSignature {
			t.Fatalf("signature order = %+v, want released thinking tail before the signature", out)
		}
	})

	t.Run("channel count", func(t *testing.T) {
		fixture := newPrivacyWordFixture(t, valueA)
		restore := newNativeRestore(fixture.restorer)
		for i := 0; i < 128; i++ {
			if _, err := restore.push(protocol.Event{Kind: protocol.EventText, ItemIndex: i, Text: "x"}); err != nil {
				t.Fatalf("channel %d was rejected: %v", i, err)
			}
		}
		if _, err := restore.push(protocol.Event{Kind: protocol.EventText, ItemIndex: 128, Text: "x"}); err == nil {
			t.Fatal("129th native restoration channel was accepted")
		}
	})

	t.Run("pending tail bytes", func(t *testing.T) {
		restorer, original, shape := newNativeRuleFixture(t, "NATIVE_SHAPE_", 4096, true)
		if len(shape) != len(original) {
			t.Fatalf("synthetic shape length = %d, want %d", len(shape), len(original))
		}
		restore := newNativeRestore(restorer)
		for i := 0; i < 64; i++ {
			if _, err := restore.push(protocol.Event{Kind: protocol.EventText, ItemIndex: i, Text: shape[:len(shape)-1]}); err != nil {
				t.Fatalf("tail %d was rejected before the budget: %v", i, err)
			}
		}
		if _, err := restore.push(protocol.Event{Kind: protocol.EventText, ItemIndex: 64, Text: shape[:len(shape)-1]}); err == nil {
			t.Fatal("native restoration accepted a tail beyond 256 KiB")
		}
	})

	t.Run("output block and expansion bounds", func(t *testing.T) {
		restorer, large, replacement := newNativeRuleFixture(t, "NATIVE_LONG_", 520<<10, true)
		restore := newNativeRestore(restorer)
		out, err := restore.push(protocol.Event{Kind: protocol.EventText, ItemIndex: 0, Text: replacement})
		if err != nil {
			t.Fatalf("large restore failed: %v", err)
		}
		var joined strings.Builder
		for i, ev := range out {
			if ev.Kind != protocol.EventText {
				continue
			}
			if len(ev.Text) > 512<<10 {
				t.Fatalf("restored block %d is %d bytes, above 512 KiB", i, len(ev.Text))
			}
			if !utf8.ValidString(ev.Text) {
				t.Fatalf("restored block %d is not valid UTF-8", i)
			}
			joined.WriteString(ev.Text)
		}
		if joined.String() != large {
			t.Fatalf("large restored text = %d bytes, want %d", joined.Len(), len(large))
		}

		// A small placeholder whose original expands past the active reframing
		// budget must fail rather than cache unbounded output.
		expandedRestorer, _, expandedReplacement := newNativeRuleFixture(t, "NATIVE_EXPAND_", (2<<20)+4096, false)
		expandedRestore := newNativeRestore(expandedRestorer)
		if _, err := expandedRestore.push(protocol.Event{Kind: protocol.EventText, ItemIndex: 0, Text: expandedReplacement}); err == nil {
			t.Fatal("restoration expansion above 2 MiB was accepted")
		}
	})

	t.Run("failure does not flush a successful tail", func(t *testing.T) {
		fixture := newPrivacyWordFixture(t, valueA)
		replacement := fixture.replacement[valueA]
		restore := newNativeRestore(fixture.restorer)
		if _, err := restore.push(protocol.Event{Kind: protocol.EventText, ItemIndex: 0, Text: replacement[:len(replacement)/2]}); err != nil {
			t.Fatalf("tail setup failed: %v", err)
		}
		for i := 1; i < 128; i++ {
			if _, err := restore.push(protocol.Event{Kind: protocol.EventText, ItemIndex: i, Text: "x"}); err != nil {
				t.Fatalf("channel %d was rejected: %v", i, err)
			}
		}
		if _, err := restore.push(protocol.Event{Kind: protocol.EventText, ItemIndex: 128, Text: "x"}); err == nil {
			t.Fatal("channel overflow did not fail")
		}
		if out, err := restore.finish(); err == nil || len(out) != 0 {
			t.Fatalf("failed restore flushed %d events, err=%v", len(out), err)
		}
	})

	t.Run("finish releases only the legal remaining tail", func(t *testing.T) {
		fixture := newPrivacyWordFixture(t, valueA)
		replacement := fixture.replacement[valueA]
		restore := newNativeRestore(fixture.restorer)
		prefix := replacement[:len(replacement)/2]
		if _, err := restore.push(protocol.Event{Kind: protocol.EventText, ItemIndex: 0, Text: prefix}); err != nil {
			t.Fatalf("tail setup failed: %v", err)
		}
		out, err := restore.finish()
		if err != nil {
			t.Fatalf("finish failed: %v", err)
		}
		if got := nativeRestoredText(out); got != prefix {
			t.Fatalf("finish released %q, want the unchanged tail", got)
		}
		if out, err := restore.finish(); err != nil || len(out) != 0 {
			t.Fatalf("double finish emitted %d events, err=%v", len(out), err)
		}

		terminalFixture := newPrivacyWordFixture(t, valueA)
		terminalRestore := newNativeRestore(terminalFixture.restorer)
		terminalPrefix := terminalFixture.replacement[valueA][:len(terminalFixture.replacement[valueA])/2]
		if _, err := terminalRestore.push(protocol.Event{Kind: protocol.EventText, ItemIndex: 0, Text: terminalPrefix}); err != nil {
			t.Fatalf("terminal tail setup failed: %v", err)
		}
		out, err = terminalRestore.push(protocol.Event{Kind: protocol.EventFinish, Finish: protocol.FinishStop})
		if err != nil {
			t.Fatalf("terminal restore failed: %v", err)
		}
		if got := nativeRestoredText(out); got != terminalPrefix {
			t.Fatalf("terminal released %q, want the unchanged tail", got)
		}
		if len(out) == 0 || out[len(out)-1].Kind != protocol.EventFinish {
			t.Fatal("terminal event was not preserved after the released tail")
		}
	})
}

// nativeBudgetRestore fills every channel with the same brace-less complete
// placeholder body. Push retains it as a candidate tail; a later Drain or
// Finish may expand it to the 1 MiB original on every channel.
func nativeBudgetRestore(t *testing.T) *nativeRestore {
	t.Helper()
	const valueSize = 1 << 20
	restorer, original, replacement := newNativeRuleFixture(t, "NATIVE_BUDGET_", valueSize, false)
	if len(original) != valueSize {
		t.Fatalf("synthetic original = %d bytes, want %d", len(original), valueSize)
	}
	if !strings.HasPrefix(replacement, "{{") || !strings.HasSuffix(replacement, "}}") {
		t.Fatalf("synthetic replacement is not a placeholder: %q", replacement)
	}
	body := replacement[2 : len(replacement)-2]
	restore := newNativeRestore(restorer)
	for i := 0; i < maxNativeRestoreChannels; i++ {
		out, err := restore.push(protocol.Event{Kind: protocol.EventThinking, ItemIndex: i, Text: body})
		if err != nil {
			t.Fatalf("channel %d retained the body: %v", i, err)
		}
		if len(out) != 0 {
			t.Fatalf("channel %d emitted %d events before the boundary", i, len(out))
		}
	}
	return restore
}

// TestNativeRestoreSharedActivityBudget checks that one drain or flush call
// shares the approved 2 MiB activity budget across all channels, including the
// output it still retains, instead of restarting the count for every channel.
func TestNativeRestoreSharedActivityBudget(t *testing.T) {
	t.Run("finish", func(t *testing.T) {
		restore := nativeBudgetRestore(t)
		out, err := restore.finish()
		if err == nil {
			total := 0
			for _, ev := range out {
				total += len(ev.Text)
			}
			t.Fatalf("finish accepted %d bytes across %d events, want the shared 2 MiB budget to reject", total, len(out))
		}
		if len(out) != 0 {
			t.Fatalf("failed finish returned %d events", len(out))
		}
		if out, err := restore.finish(); err == nil || len(out) != 0 {
			t.Fatalf("failed restore finished again with %d events, err=%v", len(out), err)
		}
	})

	t.Run("drain before opaque boundary", func(t *testing.T) {
		restore := nativeBudgetRestore(t)
		out, err := restore.push(protocol.Event{Kind: protocol.EventOpaque, Text: "sealed", Origin: protocol.OpenAIResponses})
		if err == nil {
			total := 0
			for _, ev := range out {
				total += len(ev.Text)
			}
			t.Fatalf("drain accepted %d bytes across %d events, want the shared 2 MiB budget to reject", total, len(out))
		}
		if len(out) != 0 {
			t.Fatalf("failed drain returned %d events", len(out))
		}
	})
}

func nativeRestorePlaceholderBody(t *testing.T, replacement string) string {
	t.Helper()
	if !strings.HasPrefix(replacement, "{{") || !strings.HasSuffix(replacement, "}}") {
		t.Fatalf("replacement is not a placeholder: %q", replacement)
	}
	body := replacement[2 : len(replacement)-2]
	if body == "" {
		t.Fatal("placeholder body is empty")
	}
	return body
}

// TestNativeRestoreSignatureCoverage checks that a same-protocol signature is
// not emitted after restoration rewrote the content that signature covers.
func TestNativeRestoreSignatureCoverage(t *testing.T) {
	const valueA = "NATIVE_SIGNATURE_ALPHA_4d2f"

	t.Run("restored thinking rejects its signature", func(t *testing.T) {
		fixture := newPrivacyWordFixture(t, valueA)
		restore := newNativeRestore(fixture.restorer)
		out, err := restore.push(protocol.Event{Kind: protocol.EventThinking, ItemIndex: 3, Text: fixture.replacement[valueA]})
		if err != nil || nativeRestoredThinking(out) != valueA {
			t.Fatalf("thinking setup: out=%d err=%v", len(out), err)
		}
		if _, err := restore.push(protocol.Event{
			Kind: protocol.EventSignature, ItemIndex: 3, Signature: "SIGNED", Origin: protocol.AnthropicMessages,
		}); err == nil {
			t.Fatal("signature after restored thinking was accepted")
		}
		if out, err := restore.finish(); err == nil || len(out) != 0 {
			t.Fatalf("failed restore flushed %d events, err=%v", len(out), err)
		}
	})

	t.Run("drained thinking body rejects its signature", func(t *testing.T) {
		fixture := newPrivacyWordFixture(t, valueA)
		body := nativeRestorePlaceholderBody(t, fixture.replacement[valueA])
		restore := newNativeRestore(fixture.restorer)
		if out, err := restore.push(protocol.Event{Kind: protocol.EventThinking, ItemIndex: 2, Text: body}); err != nil || len(out) != 0 {
			t.Fatalf("thinking body retention: out=%d err=%v", len(out), err)
		}
		if _, err := restore.push(protocol.Event{
			Kind: protocol.EventSignature, ItemIndex: 2, Signature: "SIGNED", Origin: protocol.AnthropicMessages,
		}); err == nil {
			t.Fatal("signature after a drained restored thinking body was accepted")
		}
	})

	t.Run("unchanged signed thinking passes", func(t *testing.T) {
		fixture := newPrivacyWordFixture(t, valueA)
		restore := newNativeRestore(fixture.restorer)
		if _, err := restore.push(protocol.Event{Kind: protocol.EventThinking, ItemIndex: 4, Text: "UNCHANGED_THINKING"}); err != nil {
			t.Fatalf("thinking setup: %v", err)
		}
		out, err := restore.push(protocol.Event{
			Kind: protocol.EventSignature, ItemIndex: 4, Signature: "SIGNED", Origin: protocol.AnthropicMessages,
		})
		if err != nil {
			t.Fatalf("unchanged signed thinking was rejected: %v", err)
		}
		if len(out) != 1 || out[0].Kind != protocol.EventSignature {
			t.Fatalf("signature output = %+v, want the unchanged signature", out)
		}
	})

	t.Run("unrelated text restoration keeps thinking signature", func(t *testing.T) {
		fixture := newPrivacyWordFixture(t, valueA)
		restore := newNativeRestore(fixture.restorer)
		if _, err := restore.push(protocol.Event{Kind: protocol.EventThinking, ItemIndex: 5, Text: "UNCHANGED_THINKING"}); err != nil {
			t.Fatalf("thinking setup: %v", err)
		}
		out, err := restore.push(protocol.Event{Kind: protocol.EventText, ItemIndex: 5, Text: fixture.replacement[valueA]})
		if err != nil || nativeRestoredText(out) != valueA {
			t.Fatalf("text setup: out=%d err=%v", len(out), err)
		}
		out, err = restore.push(protocol.Event{
			Kind: protocol.EventSignature, ItemIndex: 5, Signature: "SIGNED", Origin: protocol.AnthropicMessages,
		})
		if err != nil {
			t.Fatalf("unrelated text restoration rejected the thinking signature: %v", err)
		}
		if len(out) == 0 || out[len(out)-1].Kind != protocol.EventSignature {
			t.Fatal("thinking signature was not preserved")
		}
	})

	t.Run("other item restoration keeps signature", func(t *testing.T) {
		fixture := newPrivacyWordFixture(t, valueA)
		restore := newNativeRestore(fixture.restorer)
		out, err := restore.push(protocol.Event{Kind: protocol.EventThinking, ItemIndex: 6, Text: fixture.replacement[valueA]})
		if err != nil || nativeRestoredThinking(out) != valueA {
			t.Fatalf("thinking setup: out=%d err=%v", len(out), err)
		}
		out, err = restore.push(protocol.Event{
			Kind: protocol.EventSignature, ItemIndex: 7, Signature: "SIGNED", Origin: protocol.AnthropicMessages,
		})
		if err != nil {
			t.Fatalf("unrelated item restoration rejected the signature: %v", err)
		}
		if len(out) != 1 || out[0].Kind != protocol.EventSignature {
			t.Fatalf("signature output = %+v, want the unchanged signature", out)
		}
	})

	t.Run("restored gemini text rejects its signature", func(t *testing.T) {
		fixture := newPrivacyWordFixture(t, valueA)
		restore := newNativeRestore(fixture.restorer)
		out, err := restore.push(protocol.Event{Kind: protocol.EventText, ItemIndex: 8, Text: fixture.replacement[valueA]})
		if err != nil || nativeRestoredText(out) != valueA {
			t.Fatalf("text setup: out=%d err=%v", len(out), err)
		}
		if _, err := restore.push(protocol.Event{
			Kind: protocol.EventSignature, ItemIndex: 8, Signature: "SIGNED", Origin: protocol.Gemini,
		}); err == nil {
			t.Fatal("signature after restored Gemini text was accepted")
		}
	})
}
