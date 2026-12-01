package privacy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"sluice/internal/jsonstrict"
	"sluice/internal/requestbudget"
)

type fakeModelFinder struct {
	mu              sync.Mutex
	calls           int
	priorities      []Priority
	expected        []ModelIdentity
	texts           [][]string
	artifact        ModelIdentity
	wait            time.Duration
	foundLabel      string
	foundValue      string
	err             error
	cancel          context.CancelFunc
	matchesOverride [][]Found
	useMatches      bool
}

func (f *fakeModelFinder) Find(ctx context.Context, texts []string, priority Priority, expected ModelIdentity) (FindResult, error) {
	f.mu.Lock()
	f.calls++
	f.priorities = append(f.priorities, priority)
	f.expected = append(f.expected, expected)
	f.texts = append(f.texts, append([]string(nil), texts...))
	cancel := f.cancel
	artifact, wait, label, value, err := f.artifact, f.wait, f.foundLabel, f.foundValue, f.err
	override, useMatches := f.matchesOverride, f.useMatches
	f.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	matches := make([][]Found, len(texts))
	if useMatches {
		matches = override
	} else if label != "" && value != "" {
		for i, text := range texts {
			if at := strings.Index(text, value); at >= 0 {
				matches[i] = []Found{{Start: at, End: at + len(value), Label: label}}
			}
		}
	}
	return FindResult{Matches: matches, ModelArtifact: artifact, Wait: wait}, err
}

func (f *fakeModelFinder) snapshot() (int, []Priority, []ModelIdentity, [][]string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	texts := make([][]string, len(f.texts))
	for i := range f.texts {
		texts[i] = append([]string(nil), f.texts[i]...)
	}
	return f.calls, append([]Priority(nil), f.priorities...), append([]ModelIdentity(nil), f.expected...), texts
}

func testModelArtifact() ModelIdentity {
	return ModelIdentity{
		ModelSHA256:         "synthetic-model-sha",
		HelperArchiveSHA256: "synthetic-helper-sha",
		Target:              "darwin-arm64",
		DetectorVersion:     "synthetic-detector-v1",
	}
}

func policyWithModelIdentity(p Policy, id ModelIdentity) Policy {
	p.model = id
	return p
}

func privacyErrorCode(t *testing.T, err error) string {
	t.Helper()
	var pe *Error
	if !errors.As(err, &pe) || pe == nil {
		t.Fatalf("error is not a fixed privacy error")
	}
	return pe.Code
}

func mustEngineStore(t *testing.T) *TokenStore {
	t.Helper()
	return mustTokenStore(t, testTokenKey, testMemoryLimits(nil))
}

// TestPrivacyJSONPreservesStructure is the byte-preservation contract: only
// selected string values change, while number precision, order, protocol
// identifiers, schema structure and signatures stay as written. Media-shaped
// content lives in TestMediaOpaqueSlots, where permission and role are explicit.
func TestPrivacyJSONPreservesStructure(t *testing.T) {
	const (
		unprotectedModelText = "SYNTHETIC_MODEL_TEXT"
		unprotectedToolText  = "SYNTHETIC_TOOL_RESULT"
		unprotectedExtName   = "SYNTHETIC_EXT_NAME"
		unprotectedExtSig    = "SYNTHETIC_EXT_SIG"
		unprotectedExtID     = "SYNTHETIC_EXT_ID"
		unprotectedExtData   = "SYNTHETIC_EXT_DATA"
		unprotectedArgID     = "SYNTHETIC_ARG_ID"
		unprotectedArgName   = "SYNTHETIC_ARG_NAME"
		unprotectedArgSig    = "SYNTHETIC_ARG_SIG"
		unprotectedDesc      = "SYNTHETIC_DESCRIPTION"
		unprotectedSchema    = "SYNTHETIC_SCHEMA_DESC"
		protectedThinking    = "SIGNED_THINKING_TEXT"
		protectedSignature   = "signature_preserve"
		protectedCacheKey    = "SYNTHETIC_CACHE_KEY"
		protectedCacheID     = "SYNTHETIC_CACHE_ID"
		protectedEnum        = "SYNTHETIC_ENUM"
		protectedToolName    = "lookup_tool"
		protectedCallID      = "call_preserve"
	)
	words := []string{
		unprotectedModelText, unprotectedToolText, unprotectedExtName, unprotectedExtSig,
		unprotectedExtID, unprotectedExtData, unprotectedArgID, unprotectedArgName,
		unprotectedArgSig, unprotectedDesc, unprotectedSchema,
		protectedThinking, protectedSignature, protectedCacheKey,
		protectedCacheID, protectedEnum, protectedToolName, protectedCallID,
	}
	p := privacyTestPolicy(t, func(s *Settings) {
		s.Secrets = true
		s.Words = words
	})
	body := []byte(`{
  "model": "wire-model",
  "seed": 9007199254740993,
  "temperature": 0.123456789123456789,
  "reasoning_effort": "high",
  "prompt_cache_key": "` + protectedCacheKey + `",
  "messages": [
    {"role": "system", "content": "system ` + unprotectedModelText + `"},
    {"role": "user", "content": "hello ` + unprotectedExtName + `"},
    {"role": "assistant", "content": [
      {"type": "thinking", "thinking": "` + protectedThinking + `", "signature": "` + protectedSignature + `"},
      {"type": "text", "text": "answer"}
    ], "tool_calls": [
      {"id": "` + protectedCallID + `", "type": "function", "function": {"name": "` + protectedToolName + `", "arguments": "{\"id\":\"` + unprotectedArgID + `\",\"name\":\"` + unprotectedArgName + `\",\"signature\":\"` + unprotectedArgSig + `\"}"}}
    ]},
    {"role": "tool", "tool_call_id": "` + protectedCallID + `", "content": "` + unprotectedToolText + `"}
  ],
  "tools": [{"type": "function", "function": {"name": "` + protectedToolName + `", "description": "describe ` + unprotectedDesc + `", "parameters": {"type": "object", "properties": {"businessName": {"type": "string", "enum": ["` + protectedEnum + `"], "description": "schema ` + unprotectedSchema + `"}}, "required": ["businessName"]}}}],
  "extensions": {"signature": "` + unprotectedExtSig + `", "name": "` + unprotectedExtName + `", "id": "` + unprotectedExtID + `", "data": "` + unprotectedExtData + `"},
  "client_metadata": {"thread_id": "` + protectedCacheID + `"}
}`)
	original := append([]byte(nil), body...)
	prep, err := NewEngine(mustEngineStore(t), nil).MaskJSON(context.Background(), p, Scope{SessionHMAC: "synthetic-json-structure"}, body, RequestPriority)
	if err != nil {
		t.Fatalf("mask JSON: %v", err)
	}
	defer prep.Close()

	out := prep.Body()
	if len(out) == 0 {
		t.Fatal("successful mask returned no body")
	}
	if !bytes.Equal(body, original) {
		t.Fatal("engine mutated its input body")
	}
	if !utf8.Valid(out) || jsonstrict.CheckNoDuplicateKeys(out) != nil {
		t.Fatal("masked body is not strict valid UTF-8 JSON")
	}
	for i, raw := range []string{
		`"model": "wire-model"`,
		`"seed": 9007199254740993`,
		`"temperature": 0.123456789123456789`,
		`"reasoning_effort": "high"`,
		`"prompt_cache_key": "` + protectedCacheKey + `"`,
		`"type": "thinking"`,
		`"signature": "` + protectedSignature + `"`,
		`"name": "` + protectedToolName + `"`,
		`"id": "` + protectedCallID + `"`,
		`"enum": ["` + protectedEnum + `"]`,
		`"thread_id": "` + protectedCacheID + `"`,
	} {
		if !bytes.Contains(out, []byte(raw)) {
			t.Fatalf("protected or untouched token %d changed (len=%d)", i, len(raw))
		}
	}
	for i, secret := range []string{
		unprotectedModelText, unprotectedToolText, unprotectedExtName, unprotectedExtSig,
		unprotectedExtID, unprotectedExtData, unprotectedArgID, unprotectedArgName,
		unprotectedArgSig, unprotectedDesc, unprotectedSchema,
	} {
		if bytes.Contains(out, []byte(secret)) {
			t.Fatalf("unprotected value %d survived (len=%d)", i, len(secret))
		}
	}
	for i, secret := range []string{
		protectedThinking, protectedSignature, protectedCacheKey,
		protectedCacheID, protectedEnum, protectedToolName, protectedCallID,
	} {
		if !bytes.Contains(out, []byte(secret)) {
			t.Fatalf("protected value %d was masked (len=%d)", i, len(secret))
		}
	}

	expected := append([]byte(nil), original...)
	capture := prep.Capture()
	for _, hit := range prep.Hits() {
		value, ok := capture.Reveal(hit.ID)
		if !ok {
			t.Fatalf("hit %s has no request-scoped capture", hit.ID)
		}
		if hit.Action != maskAction || hit.Placeholder == "" || hit.Length != len(value) || hit.Count < 1 {
			t.Fatalf("unsafe hit summary for %s: action=%s length=%d count=%d", hit.ID, hit.Action, hit.Length, hit.Count)
		}
		expected = bytes.ReplaceAll(expected, []byte(value), []byte(hit.Placeholder))
	}
	if !bytes.Equal(expected, out) {
		t.Fatal("masked body did not preserve every untouched byte")
	}
}

// TestPrivacyJSONEscapedAliasAndUnicode covers decoded \u keys, escaped tool
// arguments, non-BMP text, and backslashes without split UTF-8 or alias-by-dot
// path confusion.
func TestPrivacyJSONEscapedAliasAndUnicode(t *testing.T) {
	const (
		unicodeSecret    = "SYNTHETIC_𝄞_é_SECRET"
		argSecret        = "SYNTHETIC_ARG_𝄞"
		protectedName    = "fn_alias"
		protectedCall    = "call_alias"
		dotPathSecret    = "SYNTHETIC_DOT_PATH"
		modelPerson      = "Alice Example"
		backslashEncoded = `before \\ after `
		backslashDecoded = `before \ after `
	)
	p := privacyTestPolicy(t, func(s *Settings) {
		s.Secrets = true
		s.Personal = true
		s.ModelEnabled = true
		s.Words = []string{unicodeSecret, argSecret, protectedName, protectedCall, dotPathSecret}
	})
	artifact := testModelArtifact()
	p = policyWithModelIdentity(p, artifact)
	body := []byte(`{
  "mod\u0065l": "wire-𝄞",
  "mess\u0061ges": [
    {"r\u006fle": "user", "con\u0074ent": "` + backslashEncoded + `😀𝄞 ` + unicodeSecret + ` and ` + modelPerson + `"},
    {"role": "assistant", "tool_calls": [
      {"i\u0064": "` + protectedCall + `", "type": "function", "function": {"n\u0061me": "` + protectedName + `", "arguments": "{\"sig\\u006eature\":\"` + argSecret + `\",\"na\\u006de\":\"` + argSecret + `\"}"}}
    ]}
  ],
  "extensions": {"messages.content": "` + dotPathSecret + `"}
}`)
	finder := &fakeModelFinder{artifact: artifact, wait: 2 * time.Millisecond, foundLabel: "PERSON", foundValue: modelPerson}
	prep, err := NewEngine(mustEngineStore(t), finder).MaskJSON(context.Background(), p, Scope{SessionHMAC: "synthetic-json-unicode"}, body, RequestPriority)
	if err != nil {
		t.Fatalf("mask escaped/unicode JSON: %v", err)
	}
	defer prep.Close()
	out := prep.Body()
	if !utf8.Valid(out) || jsonstrict.CheckNoDuplicateKeys(out) != nil {
		t.Fatal("output is not strict valid UTF-8 JSON")
	}
	for i, protected := range []string{protectedName, protectedCall} {
		if !bytes.Contains(out, []byte(protected)) {
			t.Fatalf("escaped protected key %d was not recognized (len=%d)", i, len(protected))
		}
	}
	for i, secret := range []string{unicodeSecret, argSecret, dotPathSecret, modelPerson} {
		if bytes.Contains(out, []byte(secret)) {
			t.Fatalf("escaped/unicode value %d survived (len=%d)", i, len(secret))
		}
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(out, &root); err != nil {
		t.Fatal("masked body cannot be decoded")
	}
	var messages []struct {
		Role      string `json:"role"`
		Content   string `json:"content"`
		ToolCalls []struct {
			ID       string `json:"id"`
			Function struct {
				Name      string `json:"name"`
				Arguments string `json:"arguments"`
			} `json:"function"`
		} `json:"tool_calls"`
	}
	if err := json.Unmarshal(root["messages"], &messages); err != nil || len(messages) != 2 {
		t.Fatal("masked messages structure is invalid")
	}
	if messages[0].Role != "user" || messages[1].ToolCalls[0].ID != protectedCall ||
		messages[1].ToolCalls[0].Function.Name != protectedName {
		t.Fatal("decoded alias protocol fields were altered")
	}
	var inner map[string]string
	if err := json.Unmarshal([]byte(messages[1].ToolCalls[0].Function.Arguments), &inner); err != nil {
		t.Fatal("masked arguments stopped being valid inner JSON")
	}
	for i, key := range []string{"signature", "name"} {
		if inner[key] == argSecret || inner[key] == "" {
			t.Fatalf("business argument key %d was not masked safely", i)
		}
	}
	if !strings.Contains(messages[0].Content, backslashDecoded) || !strings.Contains(messages[0].Content, "😀𝄞") {
		t.Fatal("backslash or non-BMP content was altered")
	}
	calls, priorities, expected, texts := finder.snapshot()
	if calls != 1 || len(priorities) != 1 || priorities[0] != RequestPriority || expected[0] != artifact {
		t.Fatal("model finder did not receive the actual request priority or frozen identity")
	}
	foundUnicode := false
	for _, batch := range texts {
		for _, text := range batch {
			if strings.Contains(text, modelPerson) && strings.Contains(text, "😀𝄞") {
				foundUnicode = true
			}
		}
	}
	if !foundUnicode {
		t.Fatal("model batch did not receive the non-BMP text with exact decoded content")
	}
}

// TestPrivacyFinalBodyLimitAndBlock covers final expansion, exact 8 MiB bounds,
// strict structural rejection, and a blocked request that must not dispatch.
func TestPrivacyFinalBodyLimitAndBlock(t *testing.T) {
	t.Run("blocked has no dispatchable body", func(t *testing.T) {
		p := privacyTestPolicy(t, func(s *Settings) {
			s.Words = []string{"SYNTHETIC_BLOCK"}
			s.Actions = map[string]string{"TERM": blockAction}
		})
		body := []byte(`{"model":"m","messages":[{"role":"user","content":"please SYNTHETIC_BLOCK this"}]}`)
		prep, err := NewEngine(mustEngineStore(t), nil).MaskJSON(context.Background(), p, Scope{SessionHMAC: "synthetic-block"}, body, RequestPriority)
		if err == nil || privacyErrorCode(t, err) != CodeBlocked || StatusCode(err) != 400 {
			t.Fatalf("block error = %v, want fixed 400", err)
		}
		if prep == nil {
			t.Fatal("blocked request returned no safe Prepared summary")
		}
		defer prep.Close()
		if prep.Body() != nil || prep.Restorer() != nil {
			t.Fatal("blocked request exposed a dispatchable body or restorer")
		}
		hits := prep.Hits()
		if len(hits) == 0 || hits[0].Action != blockAction {
			t.Fatalf("block summary missing: hits=%d", len(hits))
		}
		if _, ok := prep.Capture().Reveal(hits[0].ID); ok {
			t.Fatal("blocked capture retained the original value")
		}
	})

	t.Run("expansion past final limit is 413", func(t *testing.T) {
		// A small injected bound exercises the same expansion refusal without a
		// large fixture. The input fits; the masked output grown by the
		// placeholder does not.
		limits := requestbudget.Limits{HardCap: 256 << 10}
		ctx := requestbudget.WithLimits(context.Background(), limits)
		p := privacyTestPolicy(t, func(s *Settings) {
			s.Words = []string{"aa"}
		})
		body := []byte(`{"model":"m","messages":[{"role":"user","content":"` + strings.Repeat("aa ", 20_000) + `"}]}`)
		if int64(len(body)) >= limits.HardCap {
			t.Fatal("synthetic expansion fixture unexpectedly exceeds the input bound")
		}
		prep, err := NewEngine(mustEngineStore(t), nil).MaskJSON(ctx, p, Scope{SessionHMAC: "synthetic-expansion"}, body, RequestPriority)
		if err == nil || privacyErrorCode(t, err) != CodePayloadTooLarge || StatusCode(err) != 413 {
			t.Fatalf("expansion error = %v, want fixed 413", err)
		}
		if prep == nil || prep.Body() != nil || prep.Restorer() != nil {
			t.Fatal("oversized result exposed a dispatchable body")
		}
		prep.Close()
	})

	t.Run("shared budget refusal is 503", func(t *testing.T) {
		// The input fits both the hard cap and the live-request room, but the
		// masked output cannot. The walker admits each measured prefix before it
		// grows, so the refusal is the shared-budget 503 and no output past the
		// reservation is allocated.
		limits := requestbudget.Limits{HardCap: 1 << 20, Budget: requestbudget.NewBudget(72 << 10)}
		hold := limits.NewHold()
		limits.Hold = hold
		defer hold.Release()
		ctx := requestbudget.WithLimits(context.Background(), limits)
		p := privacyTestPolicy(t, func(s *Settings) {
			s.Words = []string{"aa"}
		})
		body := []byte(`{"model":"m","messages":[{"role":"user","content":"` + strings.Repeat("aa ", 20_000) + `"}]}`)
		if int64(len(body)) >= limits.Budget.Limit() {
			t.Fatal("synthetic shared-budget fixture does not fit the input bound")
		}
		prep, err := NewEngine(mustEngineStore(t), nil).MaskJSON(ctx, p, Scope{SessionHMAC: "synthetic-shared-budget"}, body, RequestPriority)
		if err == nil || privacyErrorCode(t, err) != CodeBudgetUnavailable || StatusCode(err) != 503 {
			t.Fatalf("shared-budget expansion error = %v, want fixed 503", err)
		}
		if prep == nil || prep.Body() != nil || prep.Restorer() != nil {
			t.Fatal("shared-budget refusal exposed a dispatchable body")
		}
		prep.Close()
		hold.Release()
		if held := limits.Budget.Held(); held != 0 {
			t.Fatalf("shared budget still holds %d bytes after failure", held)
		}
	})

	t.Run("plan expansion is reserved before allocation", func(t *testing.T) {
		// Several independent texts make the cumulative plan representation grow
		// one plan at a time. The budget sits between the input and the full
		// plan set, so the hold must rise with the plans already built and the
		// first plan that would not fit must be refused before it is allocated.
		limits := requestbudget.Limits{HardCap: 1 << 20, Budget: requestbudget.NewBudget(24 << 10)}
		hold := limits.NewHold()
		limits.Hold = hold
		defer hold.Release()
		ctx := requestbudget.WithLimits(context.Background(), limits)
		p := privacyTestPolicy(t, func(s *Settings) {
			s.Words = []string{"aa"}
		})
		messages := make([]string, 8)
		for i := range messages {
			messages[i] = `{"role":"user","content":"` + strings.Repeat("aa ", 200) + `"}`
		}
		body := []byte(`{"model":"m","messages":[` + strings.Join(messages, ",") + `]}`)
		if int64(len(body)) >= limits.Budget.Limit() {
			t.Fatal("synthetic plan-budget fixture does not fit the input")
		}
		prep, err := NewEngine(mustEngineStore(t), nil).MaskJSON(ctx, p, Scope{SessionHMAC: "synthetic-plan-budget"}, body, RequestPriority)
		if err == nil || privacyErrorCode(t, err) != CodeBudgetUnavailable || StatusCode(err) != 503 {
			t.Fatalf("plan-budget expansion error = %v, want fixed 503", err)
		}
		if prep == nil || prep.Body() != nil || prep.Restorer() != nil {
			t.Fatal("plan-budget refusal exposed a dispatchable body")
		}
		prep.Close()
		if got := hold.Representation(); got <= int64(len(body)) || got > limits.Budget.Limit() {
			t.Fatalf("plan expansion was not reserved cumulatively before allocation: held=%d input=%d limit=%d", got, len(body), limits.Budget.Limit())
		}
		hold.Release()
		if held := limits.Budget.Held(); held != 0 {
			t.Fatalf("shared budget still holds %d bytes after failure", held)
		}
	})

	t.Run("exact input boundary", func(t *testing.T) {
		limits := requestbudget.Limits{HardCap: 64 << 10}
		ctx := requestbudget.WithLimits(context.Background(), limits)
		base := []byte(`{"model":"m","messages":[]}`)
		atLimit := append([]byte(nil), base...)
		atLimit = append(atLimit, bytes.Repeat([]byte(" "), int(limits.HardCap)-len(atLimit))...)
		p := privacyTestPolicy(t, nil)
		engine := NewEngine(mustEngineStore(t), nil)
		prep, err := engine.MaskJSON(ctx, p, Scope{SessionHMAC: "synthetic-limit-ok"}, atLimit, RequestPriority)
		if err != nil {
			t.Fatalf("exact injected input boundary rejected: %v", err)
		}
		prep.Close()
		over := append(append([]byte(nil), atLimit...), ' ')
		prep, err = engine.MaskJSON(ctx, p, Scope{SessionHMAC: "synthetic-limit-over"}, over, RequestPriority)
		if err == nil || privacyErrorCode(t, err) != CodePayloadTooLarge || StatusCode(err) != 413 {
			t.Fatalf("over-limit input error = %v, want 413", err)
		}
		if prep == nil {
			t.Fatal("over-limit failure returned nil Prepared")
		}
		prep.Close()
	})

	t.Run("exact final output boundary", func(t *testing.T) {
		const secret = "BOUNDSECRET"
		limits := requestbudget.Limits{HardCap: 128 << 10}
		ctx := requestbudget.WithLimits(context.Background(), limits)
		p := privacyTestPolicy(t, func(s *Settings) {
			s.Words = []string{secret}
		})
		engine := NewEngine(mustEngineStore(t), nil)
		smallBody := []byte(`{"model":"m","messages":[{"role":"user","content":"` + secret + `"}]}`)
		small, err := engine.MaskJSON(ctx, p, Scope{SessionHMAC: "synthetic-output-boundary-size"}, smallBody, RequestPriority)
		if err != nil || len(small.Hits()) != 1 {
			t.Fatalf("final boundary placeholder fixture failed")
		}
		placeholder := small.Hits()[0].Placeholder
		small.Close()
		delta := len(placeholder) - len(secret)
		if delta <= 0 {
			t.Fatal("final boundary fixture has no expansion")
		}
		base := []byte(`{"model":"m","messages":[{"role":"user","content":"` + secret + `"}]}`)
		pad := int(limits.HardCap) - delta - len(base)
		if pad < 0 {
			t.Fatal("final boundary fixture does not fit")
		}
		input := append(append([]byte(nil), base...), bytes.Repeat([]byte(" "), pad)...)
		prep, err := engine.MaskJSON(ctx, p, Scope{SessionHMAC: "synthetic-output-boundary-ok"}, input, RequestPriority)
		if err != nil || prep == nil || int64(len(prep.Body())) != limits.HardCap {
			t.Fatalf("exact injected final output boundary was not accepted: %v %d", err, len(prep.Body()))
		}
		prep.Close()
		over := append(append([]byte(nil), input...), ' ')
		prep, err = engine.MaskJSON(ctx, p, Scope{SessionHMAC: "synthetic-output-boundary-over"}, over, RequestPriority)
		if err == nil || privacyErrorCode(t, err) != CodePayloadTooLarge || StatusCode(err) != 413 {
			t.Fatalf("final injected boundary + 1 error = %v, want 413", err)
		}
		if prep == nil || prep.Body() != nil {
			t.Fatal("final boundary + 1 exposed a body")
		}
		prep.Close()
	})

	t.Run("strict structure and utf8", func(t *testing.T) {
		p := privacyTestPolicy(t, nil)
		engine := NewEngine(mustEngineStore(t), nil)
		deep := strings.Repeat("[", jsonstrict.MaxDepth+1) + "0" + strings.Repeat("]", jsonstrict.MaxDepth+1)
		cases := [][]byte{
			[]byte(`{"model":"m","\u006dodel":"again"}`),
			[]byte(deep),
			append([]byte(`{"model":"m","messages":[{"role":"user","content":"`), 0xff, '"', '}', ']', '}'),
		}
		for i, body := range cases {
			prep, err := engine.MaskJSON(context.Background(), p, Scope{SessionHMAC: fmt.Sprintf("synthetic-strict-%d", i)}, body, RequestPriority)
			if err == nil || privacyErrorCode(t, err) != CodeInvalid || StatusCode(err) != 400 {
				t.Fatalf("strict case %d error = %v, want fixed 400", i, err)
			}
			if prep == nil || prep.Body() != nil {
				t.Fatalf("strict case %d exposed a body", i)
			}
			prep.Close()
		}
	})

	t.Run("pre-existing placeholder cannot hide an explicit block", func(t *testing.T) {
		const token = "{{API_KEY_aaaaaaaaaaaaaaaaaaaaaaaaaa}}"
		p := privacyTestPolicy(t, func(s *Settings) {
			s.Words = []string{token}
			s.Actions = map[string]string{"TERM": blockAction}
		})
		body := []byte(`{"model":"m","messages":[{"role":"user","content":"` + token + `"}]}`)
		prep, err := NewEngine(mustEngineStore(t), nil).MaskJSON(context.Background(), p, Scope{SessionHMAC: "synthetic-placeholder-block"}, body, RequestPriority)
		if err == nil || privacyErrorCode(t, err) != CodeBlocked {
			t.Fatalf("placeholder-looking custom block was treated as an escape hatch")
		}
		if prep == nil || prep.Body() != nil {
			t.Fatal("placeholder-looking block exposed a body")
		}
		prep.Close()
	})
}

// TestPrivacyFinalBodyStatsAndPriority covers frozen identity/priority and
// per-call wait accounting, including queue cancellation and model mismatch.
func TestPrivacyFinalBodyStatsAndPriority(t *testing.T) {
	artifact := testModelArtifact()
	newPolicy := func(t *testing.T) Policy {
		p := privacyTestPolicy(t, func(s *Settings) {
			s.Secrets = true
			s.Personal = true
			s.ModelEnabled = true
			s.Rules = []Rule{{Kind: "GW_KEY", Prefix: "gw_"}}
		})
		return policyWithModelIdentity(p, artifact)
	}
	body := []byte(`{"model":"m","messages":[{"role":"user","content":"Alice Example says gw_synthetic_stats_1234"}]}`)

	t.Run("request success", func(t *testing.T) {
		finder := &fakeModelFinder{artifact: artifact, wait: 7 * time.Millisecond, foundLabel: "PERSON", foundValue: "Alice Example"}
		prep, err := NewEngine(mustEngineStore(t), finder).MaskJSON(context.Background(), newPolicy(t), Scope{SessionHMAC: "synthetic-stats-request"}, body, RequestPriority)
		if err != nil {
			t.Fatalf("successful request: %v", err)
		}
		defer prep.Close()
		stats := prep.Stats()
		if stats.ModelArtifact != artifact || stats.ModelWait != 7*time.Millisecond || stats.Masking < 0 {
			t.Fatalf("unsafe request stats: artifact=%t wait=%s masking=%s", stats.ModelArtifact != (ModelIdentity{}), stats.ModelWait, stats.Masking)
		}
		if prep.Body() == nil || len(prep.Hits()) == 0 {
			t.Fatal("successful mask has no body or hits")
		}
		calls, priorities, expected, _ := finder.snapshot()
		if calls != 1 || priorities[0] != RequestPriority || expected[0] != artifact {
			t.Fatal("request finder priority/identity was not fixed")
		}
	})

	t.Run("preview priority", func(t *testing.T) {
		finder := &fakeModelFinder{artifact: artifact, wait: time.Millisecond, foundLabel: "PERSON", foundValue: "Alice Example"}
		prep, err := NewEngine(mustEngineStore(t), finder).MaskJSON(context.Background(), newPolicy(t), Scope{SessionHMAC: "synthetic-stats-preview"}, body, PreviewPriority)
		if err != nil {
			t.Fatalf("preview: %v", err)
		}
		prep.Close()
		calls, priorities, expected, _ := finder.snapshot()
		if calls != 1 || priorities[0] != PreviewPriority || expected[0] != artifact {
			t.Fatal("preview finder priority/identity was not fixed")
		}
	})

	t.Run("nil model fails closed", func(t *testing.T) {
		p := newPolicy(t)
		prep, err := NewEngine(mustEngineStore(t), nil).MaskJSON(context.Background(), p, Scope{SessionHMAC: "synthetic-stats-nil"}, body, RequestPriority)
		if err == nil || StatusCode(err) != 503 {
			t.Fatalf("nil required model error = %v, want 503", err)
		}
		if prep == nil || prep.Body() != nil || prep.Restorer() != nil {
			t.Fatal("nil required model exposed a dispatchable prepared value")
		}
		stats := prep.Stats()
		if stats.ModelArtifact != artifact || stats.ModelWait != 0 {
			t.Fatalf("nil model stats: artifact=%t wait=%s", stats.ModelArtifact != (ModelIdentity{}), stats.ModelWait)
		}
		prep.Close()
	})

	t.Run("mismatched artifact fails without rule fallback", func(t *testing.T) {
		other := artifact
		other.ModelSHA256 = "different-model"
		finder := &fakeModelFinder{artifact: other, wait: 3 * time.Millisecond}
		prep, err := NewEngine(mustEngineStore(t), finder).MaskJSON(context.Background(), newPolicy(t), Scope{SessionHMAC: "synthetic-stats-mismatch"}, body, RequestPriority)
		if err == nil || StatusCode(err) != 503 {
			t.Fatalf("mismatched artifact error = %v, want 503", err)
		}
		if prep == nil || prep.Body() != nil {
			t.Fatal("mismatched artifact exposed a body")
		}
		stats := prep.Stats()
		if stats.ModelArtifact != artifact || stats.ModelWait != 3*time.Millisecond {
			t.Fatalf("mismatch stats: artifact_matches=%t wait=%s", stats.ModelArtifact == artifact, stats.ModelWait)
		}
		prep.Close()
	})

	t.Run("queued cancellation keeps measured wait", func(t *testing.T) {
		finder := &fakeModelFinder{artifact: artifact, wait: 5 * time.Millisecond, err: context.Canceled}
		prep, err := NewEngine(mustEngineStore(t), finder).MaskJSON(context.Background(), newPolicy(t), Scope{SessionHMAC: "synthetic-stats-cancel"}, body, RequestPriority)
		if err == nil || privacyErrorCode(t, err) != CodeCanceled || StatusCode(err) != 499 {
			t.Fatalf("queued cancellation error = %v, want 499", err)
		}
		if prep == nil || prep.Body() != nil || prep.Stats().ModelWait != 5*time.Millisecond {
			t.Fatal("queued cancellation lost safe stats or exposed a body")
		}
		prep.Close()
	})

	t.Run("timeout is 504", func(t *testing.T) {
		finder := &fakeModelFinder{artifact: artifact, wait: 2 * time.Millisecond, err: context.DeadlineExceeded}
		prep, err := NewEngine(mustEngineStore(t), finder).MaskJSON(context.Background(), newPolicy(t), Scope{SessionHMAC: "synthetic-stats-timeout"}, body, RequestPriority)
		if err == nil || privacyErrorCode(t, err) != CodeTimeout || StatusCode(err) != 504 {
			t.Fatalf("timeout error = %v, want 504", err)
		}
		if prep == nil || prep.Body() != nil {
			t.Fatal("timeout exposed a body")
		}
		prep.Close()
	})

	t.Run("cancel after model never publishes", func(t *testing.T) {
		const value = "gw_synthetic_cancel_publish_1234"
		p := newPolicy(t)
		ctx, cancel := context.WithCancel(context.Background())
		finder := &fakeModelFinder{artifact: artifact, wait: time.Millisecond, cancel: cancel}
		store := mustEngineStore(t)
		body := []byte(`{"model":"m","messages":[{"role":"user","content":"` + value + `"}]}`)
		prep, err := NewEngine(store, finder).MaskJSON(ctx, p, Scope{SessionHMAC: "synthetic-stats-after-model"}, body, RequestPriority)
		if err == nil || privacyErrorCode(t, err) != CodeCanceled {
			t.Fatalf("post-model cancellation error = %v, want 499", err)
		}
		if prep == nil || prep.Body() != nil || prep.Restorer() != nil {
			t.Fatal("post-model cancellation exposed a body or restorer")
		}
		prep.Close()
		lease := mustBegin(t, store, Scope{SessionHMAC: "synthetic-stats-after-model"}, p)
		if got := lease.Known("again " + value); len(got) != 0 {
			t.Fatal("cancelled request published known history")
		}
		lease.Close()
	})

	t.Run("request publishes but preview never does", func(t *testing.T) {
		const value = "gw_synthetic_publish_scope_1234"
		p := privacyTestPolicy(t, func(s *Settings) {
			s.Secrets = true
			s.Rules = []Rule{{Kind: "GW_KEY", Prefix: "gw_"}}
		})
		store := mustEngineStore(t)
		body := []byte(`{"model":"m","messages":[{"role":"user","content":"` + value + `"}]}`)
		engine := NewEngine(store, nil)
		requestPrep, err := engine.MaskJSON(context.Background(), p, Scope{SessionHMAC: "synthetic-publish-request"}, body, RequestPriority)
		if err != nil {
			t.Fatalf("publishing request: %v", err)
		}
		requestPrep.Close()
		lease := mustBegin(t, store, Scope{SessionHMAC: "synthetic-publish-request", LinkID: "later-link"}, p)
		if got := lease.Known("again " + value); len(got) == 0 {
			t.Fatal("request priority did not publish known history")
		}
		lease.Close()

		previewPrep, err := engine.MaskJSON(context.Background(), p, Scope{SessionHMAC: "synthetic-publish-preview"}, body, PreviewPriority)
		if err != nil {
			t.Fatalf("preview: %v", err)
		}
		previewPrep.Close()
		lease = mustBegin(t, store, Scope{SessionHMAC: "synthetic-publish-preview"}, p)
		if got := lease.Known("again " + value); len(got) != 0 {
			t.Fatal("preview priority polluted known history")
		}
		lease.Close()
	})

	t.Run("cancelled before work skips finder", func(t *testing.T) {
		finder := &fakeModelFinder{artifact: artifact}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		prep, err := NewEngine(mustEngineStore(t), finder).MaskJSON(ctx, newPolicy(t), Scope{SessionHMAC: "synthetic-stats-early-cancel"}, body, RequestPriority)
		if err == nil || privacyErrorCode(t, err) != CodeCanceled {
			t.Fatalf("early cancellation error = %v", err)
		}
		if prep == nil || prep.Body() != nil {
			t.Fatal("early cancellation exposed a body")
		}
		prep.Close()
		if calls, _, _, _ := finder.snapshot(); calls != 0 {
			t.Fatal("finder ran after cancellation")
		}
	})
}

// TestPrivacyPreparedBodyAndCaptureLifecycle covers read-only copies and the
// request-scoped hit binding, plus idempotent cleanup.
func TestPrivacyPreparedBodyAndCaptureLifecycle(t *testing.T) {
	const value = "SYNTHETIC_CAPTURE_42"
	p := privacyTestPolicy(t, func(s *Settings) {
		s.Words = []string{value}
	})
	body := []byte(`{"model":"m","messages":[{"role":"user","content":"` + value + `"}]}`)
	original := append([]byte(nil), body...)
	prep, err := NewEngine(mustEngineStore(t), nil).MaskJSON(context.Background(), p, Scope{SessionHMAC: "synthetic-capture"}, body, RequestPriority)
	if err != nil {
		t.Fatalf("mask capture fixture: %v", err)
	}
	hits := prep.Hits()
	if len(hits) != 1 {
		t.Fatalf("hit count = %d, want 1", len(hits))
	}
	first := prep.Body()
	if bytes.Contains(first, []byte(value)) {
		t.Fatal("masked body still contains the original")
	}
	first[0] = 'X'
	second := prep.Body()
	if len(second) == 0 || second[0] == 'X' {
		t.Fatal("Body did not return a read-only copy")
	}
	body[0] = 'Y'
	if bytes.Equal(prep.Body(), body) || !bytes.Equal(body, append([]byte("Y"), original[1:]...)) {
		t.Fatal("caller mutation changed the prepared body")
	}
	capture := prep.Capture()
	if got, ok := capture.Reveal(hits[0].ID); !ok || got != value {
		t.Fatal("capture did not bind this request's hit ID to its original")
	}
	if _, ok := capture.Reveal(hits[0].Placeholder); ok {
		t.Fatal("capture revealed by placeholder instead of hit ID")
	}
	prep.Close()
	prep.Close()
	if prep.Body() != nil || prep.Restorer() != nil {
		t.Fatal("Closed Prepared still exposes body or restorer")
	}
	if _, ok := prep.Capture().Reveal(hits[0].ID); ok {
		t.Fatal("Closed Prepared still exposes capture values")
	}
	if stats := prep.Stats(); stats.ModelArtifact != (ModelIdentity{}) {
		t.Fatal("stats changed after Close")
	}
}

// TestPrivacyDisabledPolicyCopiesBody proves an accepted disabled policy does
// no detection and performs no history publication.
func TestPrivacyDisabledPolicyCopiesBody(t *testing.T) {
	p := privacyTestPolicy(t, func(s *Settings) {
		s.Enabled = false
		s.Words = []string{"SYNTHETIC_DISABLED_TEXT"}
	})
	body := []byte(`{"model":"m","messages":[{"role":"user","content":"SYNTHETIC_DISABLED_TEXT"}]}`)
	store := mustEngineStore(t)
	prep, err := NewEngine(store, nil).MaskJSON(context.Background(), p, Scope{SessionHMAC: "synthetic-disabled"}, body, RequestPriority)
	if err != nil {
		t.Fatalf("disabled policy: %v", err)
	}
	if !bytes.Equal(prep.Body(), body) || len(prep.Hits()) != 0 || prep.Restorer() != nil {
		t.Fatal("disabled policy performed detection or exposed a restorer")
	}
	prep.Close()
	lease := mustBegin(t, store, Scope{SessionHMAC: "synthetic-disabled"}, p)
	if got := lease.Known("SYNTHETIC_DISABLED_TEXT"); len(got) != 0 {
		t.Fatal("disabled policy published known history")
	}
	lease.Close()
}

// TestPrivacyArgumentsOpaqueTextFallback proves non-JSON and incomplete tool
// argument strings stay strings and are scanned as text; the engine does not
// add a new all-arguments-must-be-valid-JSON admission rule.
func TestPrivacyArgumentsOpaqueTextFallback(t *testing.T) {
	const secret = "SYNTHETIC_OPAQUE_ARG"
	p := privacyTestPolicy(t, func(s *Settings) {
		s.Words = []string{secret}
	})
	body := []byte(`{"model":"m","messages":[{"role":"assistant","tool_calls":[
      {"id":"call_1","type":"function","function":{"name":"one","arguments":"not { valid JSON ` + secret + ` [[["}},
      {"id":"call_2","type":"function","function":{"name":"two","arguments":"{\"open\":\"` + secret + `"}},
      {"id":"call_3","type":"function","function":{"name":"three","arguments":"` + secret + ` plain text"}}
    ]}]}`)
	prep, err := NewEngine(mustEngineStore(t), nil).MaskJSON(context.Background(), p, Scope{SessionHMAC: "synthetic-opaque-arguments"}, body, RequestPriority)
	if err != nil {
		t.Fatalf("opaque arguments: %v", err)
	}
	defer prep.Close()
	out := prep.Body()
	if !utf8.Valid(out) || jsonstrict.CheckNoDuplicateKeys(out) != nil {
		t.Fatal("opaque arguments output is not strict JSON")
	}
	if bytes.Contains(out, []byte(secret)) {
		t.Fatal("opaque argument text was not scanned")
	}
	var root struct {
		Messages []struct {
			ToolCalls []struct {
				Function struct {
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(out, &root); err != nil || len(root.Messages) != 1 || len(root.Messages[0].ToolCalls) != 3 {
		t.Fatal("opaque argument structure changed")
	}
	for i, call := range root.Messages[0].ToolCalls {
		if !strings.Contains(call.Function.Arguments, "{{") {
			t.Fatalf("opaque argument %d did not keep a textual placeholder", i)
		}
	}
}

func FuzzPrivacyJSONRoundTrip(f *testing.F) {
	seeds := []string{
		`{"model":"m","seed":9007199254740993,"messages":[{"role":"user","content":"SYNTHETIC_FUZZ_SECRET"}]}`,
		`{"model":"m","messages":[{"role":"assistant","tool_calls":[{"id":"call_1","type":"function","function":{"name":"tool","arguments":"{\"secret\":\"SYNTHETIC_FUZZ_ARG\"}"}}]}]}`,
		`{"model":"m","messages":[{"role":"user","content":[{"type":"text","text":"emoji 😀𝄞 SYNTHETIC_FUZZ"}]}]}`,
		`{"model":"m","extensions":{"messages.content":"SYNTHETIC_DOTTED"},"messages":[{"role":"user","content":"` + fuzzScanIncomplete + `"}]}`,
	}
	for _, seed := range seeds {
		f.Add([]byte(seed))
	}
	f.Add(fuzzSeedProtectionBody())
	if fixture, err := os.ReadFile("testdata/chat-privacy.json"); err == nil {
		f.Add(fixture)
	}

	disabled := Policy{revision: "fuzz-disabled", data: &policyData{settings: func() Settings {
		s := defaultSettings()
		s.Enabled = false
		return s
	}()}}
	enabled := Policy{revision: "fuzz-enabled", data: &policyData{settings: func() Settings {
		s := defaultSettings()
		s.Enabled = true
		s.Secrets = true
		s.Personal = true
		s.Words = fuzzSeedProtectionWords()
		return s
	}()}}
	store, err := NewTokenStore(testTokenKey, testMemoryLimits(nil))
	if err != nil {
		f.Fatalf("fuzz token store setup failed")
	}
	engine := NewEngine(store, nil)

	f.Fuzz(func(t *testing.T, body []byte) {
		if len(body) > jsonstrict.MaxBytes || !utf8.Valid(body) || jsonstrict.CheckNoDuplicateKeys(body) != nil {
			return
		}
		disabledPrep, disabledErr := engine.MaskJSON(context.Background(), disabled, Scope{SessionHMAC: "fuzz-disabled"}, body, PreviewPriority)
		if disabledPrep != nil {
			disabledBody := disabledPrep.Body()
			if disabledErr == nil && !bytes.Equal(disabledBody, body) {
				t.Fatalf("disabled round trip changed a %d-byte body", len(body))
			}
			disabledPrep.Close()
		}

		prep, err := engine.MaskJSON(context.Background(), enabled, Scope{SessionHMAC: "fuzz-enabled"}, body, PreviewPriority)
		if prep == nil {
			t.Fatalf("enabled engine returned nil Prepared for a %d-byte input", len(body))
		}
		defer prep.Close()
		out := prep.Body()
		if err != nil {
			if out != nil || prep.Restorer() != nil {
				t.Fatalf("failed fuzz input exposed dispatchable output at %d bytes", len(body))
			}
			if code := func() string {
				var pe *Error
				if errors.As(err, &pe) && pe != nil {
					return pe.Code
				}
				return ""
			}(); code == "" {
				t.Fatalf("fuzz failure had no fixed error code at %d bytes", len(body))
			}
			return
		}
		if out == nil || !utf8.Valid(out) || len(out) > jsonstrict.MaxBytes || jsonstrict.CheckNoDuplicateKeys(out) != nil {
			t.Fatalf("successful fuzz output failed UTF-8/strict/limit validation at %d bytes", len(body))
		}
		leftDigest, ok := protectedStructureDigest(body)
		if !ok {
			t.Fatalf("fuzz oracle could not decode input at %d bytes", len(body))
		}
		rightDigest, ok := protectedStructureDigest(out)
		if !ok {
			t.Fatalf("fuzz oracle could not decode output at %d bytes", len(body))
		}
		if leftDigest != rightDigest {
			t.Fatalf("protected protocol structure changed at %d bytes", len(body))
		}
		leftScan, ok := scannableValues(body)
		if !ok {
			t.Fatalf("fuzz scan oracle could not decode input at %d bytes", len(body))
		}
		rightScan, ok := scannableValues(out)
		if !ok {
			t.Fatalf("fuzz scan oracle could not decode output at %d bytes", len(body))
		}
		for path, value := range leftScan {
			for i, marker := range append(fuzzSeedProtectionWords(), fuzzNaturalEmail) {
				if !strings.Contains(value, marker) {
					continue
				}
				masked, exists := rightScan[path]
				if !exists {
					t.Fatalf("scannable value path missing for marker %d at %d bytes", i, len(body))
				}
				if strings.Contains(masked, marker) {
					t.Fatalf("scannable fuzz marker %d survived at %d bytes", i, len(body))
				}
			}
		}
	})
}

// protectedStructureDigest is an independent test oracle. It never calls the
// production path classifier: it decodes JSON with json.Number and names the
// protected fields here. Definition descriptions are dropped as annotations;
// const/enum/default/examples literals are kept whole.
func protectedStructureDigest(raw []byte) (string, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var value any
	if dec.Decode(&value) != nil {
		return "", false
	}
	return fmt.Sprintf("%#v", protectedOracle(value)), true
}

func protectedOracle(v any) any {
	m, ok := v.(map[string]any)
	if !ok {
		return nil
	}
	out := map[string]any{}
	for _, key := range []string{
		"model", "stop", "reasoning_effort", "prompt_cache_key", "cache_key",
		"service_tier", "modalities", "response_modalities", "verbosity", "audio",
		"provider", "client_metadata", "cache_metadata", "stream_options", "grammar",
		"user", "id", "request_id", "safety_identifier", "namespace", "status", "role", "type",
	} {
		if value, exists := m[key]; exists {
			out[key] = value
		}
	}
	for _, key := range []string{
		"tools", "functions", "tool_choice", "function_call", "response_format",
		"reasoning", "thinking", "include", "output_format", "output_config",
		"generationConfig", "generation_config",
	} {
		if value, exists := m[key]; exists {
			out[key] = normalizeDefinitionOracle(value)
		}
	}
	if value, exists := m["text"]; exists {
		if _, object := value.(map[string]any); object {
			out["text"] = normalizeDefinitionOracle(value)
		}
	}
	if messages, exists := m["messages"]; exists {
		out["messages"] = protectedMessagesOracle(messages)
	}
	return out
}

func normalizeDefinitionOracle(v any) any {
	return normalizeDefinitionValue(v, defOracleOther)
}

func normalizeDefinitionValue(v any, ctx defOracleContext) any {
	if ctx == defOracleSchemaObjectOrList {
		switch v.(type) {
		case []any:
			ctx = defOracleSchemaList
		case map[string]any:
			ctx = defOracleSchema
		default:
			return v
		}
	}
	switch x := v.(type) {
	case map[string]any:
		if ctx == defOracleSchemaMap {
			out := make(map[string]any, len(x))
			for name, schema := range x {
				out[name] = normalizeDefinitionValue(schema, defOracleSchema)
			}
			return out
		}
		out := make(map[string]any)
		for key, value := range x {
			if ctx == defOracleSchema && isOracleLiteralKeyword(key) {
				out[key] = value
				continue
			}
			if key == "description" {
				continue
			}
			next := defOracleOther
			if ctx == defOracleSchema {
				switch key {
				case "properties", "patternProperties", "$defs", "definitions", "dependentSchemas", "dependencies":
					next = defOracleSchemaMap
				case "items", "additionalItems":
					next = defOracleSchemaObjectOrList
				case "additionalProperties", "contains", "propertyNames", "not",
					"if", "then", "else", "unevaluatedProperties", "unevaluatedItems",
					"contentSchema":
					next = defOracleSchema
				case "allOf", "anyOf", "oneOf", "prefixItems":
					next = defOracleSchemaList
				}
			} else if isOracleSchemaEntry(key) {
				next = defOracleSchema
			}
			out[key] = normalizeDefinitionValue(value, next)
		}
		return out
	case []any:
		switch ctx {
		case defOracleSchemaList:
			out := make([]any, len(x))
			for i := range x {
				out[i] = normalizeDefinitionValue(x[i], defOracleSchema)
			}
			return out
		case defOracleSchema:
			return v
		default:
			out := make([]any, len(x))
			for i := range x {
				out[i] = normalizeDefinitionValue(x[i], defOracleOther)
			}
			return out
		}
	default:
		return v
	}
}

func oracleScalar(v any) bool {
	switch v.(type) {
	case map[string]any, []any:
		return false
	default:
		return true
	}
}

func oracleProtectedTree(v any) bool {
	switch v.(type) {
	case string, map[string]any:
		return true
	default:
		return false
	}
}

func protectedMessagesOracle(v any) any {
	messages, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]any, 0, len(messages))
	for _, item := range messages {
		msg, ok := item.(map[string]any)
		if !ok {
			out = append(out, item)
			continue
		}
		one := map[string]any{}
		for _, key := range []string{
			"role", "tool_call_id", "tool_use_id", "call_id", "item_id",
			"previous_response_id", "response_id", "status", "finish_reason", "stop_reason", "type",
		} {
			if value, exists := msg[key]; exists && oracleScalar(value) {
				one[key] = value
			}
		}
		if role, _ := msg["role"].(string); role == "tool" {
			if value, exists := msg["name"]; exists && oracleScalar(value) {
				one["name"] = value
			}
		}
		if value, exists := msg["content"]; exists {
			one["content"] = protectedContentOracle(value)
		}
		if value, exists := msg["tool_calls"]; exists {
			one["tool_calls"] = protectedToolCallsOracle(value)
		}
		if value, exists := msg["reasoning_details"]; exists {
			one["reasoning_details"] = protectedReasoningDetailsOracle(value)
		}
		out = append(out, one)
	}
	return out
}

func protectedContentOracle(v any) any {
	items, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]any, 0, len(items))
	for _, item := range items {
		obj, ok := item.(map[string]any)
		if !ok {
			continue
		}
		typ, _ := obj["type"].(string)
		if signedContentTypeOracle(typ, obj) {
			out = append(out, obj)
			continue
		}
		one := map[string]any{}
		for _, key := range []string{
			"type", "status", "finish_reason", "stop_reason", "format", "media_type",
			"mime_type", "url", "image_url", "file_id", "file_data", "data", "id",
			"tool_use_id", "call_id", "name", "namespace", "server_name", "server_label",
			"signature", "thoughtSignature", "thought_signature", "encrypted_content",
		} {
			if value, exists := obj[key]; exists && oracleScalar(value) {
				one[key] = value
			}
		}
		for _, key := range []string{"image_url", "source", "input_audio", "file", "audio", "document", "cache_control"} {
			if value, exists := obj[key]; exists && oracleProtectedTree(value) {
				one[key] = value
			}
		}
		out = append(out, one)
	}
	return out
}

func signedContentTypeOracle(typ string, obj map[string]any) bool {
	if typ != "thinking" && typ != "reasoning" && !strings.HasPrefix(typ, "reasoning.") && typ != "redacted_thinking" {
		return false
	}
	for _, key := range []string{"signature", "thoughtSignature", "thought_signature", "encrypted_content", "data"} {
		if value, _ := obj[key].(string); value != "" {
			return true
		}
	}
	return false
}

func protectedToolCallsOracle(v any) any {
	calls, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]any, 0, len(calls))
	for _, item := range calls {
		call, ok := item.(map[string]any)
		if !ok {
			continue
		}
		one := map[string]any{}
		for _, key := range []string{"id", "type", "index", "status", "call_id", "tool_use_id"} {
			if value, exists := call[key]; exists && oracleScalar(value) {
				one[key] = value
			}
		}
		if fn, ok := call["function"].(map[string]any); ok {
			if value, exists := fn["name"]; exists && oracleScalar(value) {
				one["name"] = value
			}
		}
		out = append(out, one)
	}
	return out
}

func protectedReasoningDetailsOracle(v any) any {
	items, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]any, 0, len(items))
	for _, item := range items {
		obj, ok := item.(map[string]any)
		if !ok {
			continue
		}
		typ, _ := obj["type"].(string)
		if !strings.HasPrefix(typ, "reasoning.") {
			continue
		}
		signed := false
		for _, key := range []string{"signature", "encrypted_content", "data"} {
			if value, _ := obj[key].(string); value != "" {
				signed = true
			}
		}
		if signed {
			out = append(out, obj)
		}
	}
	return out
}
