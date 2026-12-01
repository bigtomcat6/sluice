package privacy

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"sluice/internal/jsonstrict"
)

func TestPrivacyTextPartSignatureIsNotOpaque(t *testing.T) {
	const blocked = "SYNTHETIC_TEXT_PART_BLOCK"
	p := privacyTestPolicy(t, func(s *Settings) {
		s.Words = []string{blocked}
		s.Actions = map[string]string{"TERM": blockAction}
	})
	body := []byte(`{"model":"m","messages":[{"role":"assistant","content":[
      {"type":"text","text":"before ` + blocked + ` after","signature":"business-signature"}
    ]}]}`)
	prep, err := NewEngine(mustEngineStore(t), nil).MaskJSON(context.Background(), p, Scope{SessionHMAC: "synthetic-text-signature"}, body, RequestPriority)
	if err == nil || privacyErrorCode(t, err) != CodeBlocked || StatusCode(err) != 400 {
		t.Fatalf("case 1: ordinary text with signature error = %v, want fixed 400", err)
	}
	if prep == nil || prep.Body() != nil {
		t.Fatal("case 2: ordinary text with signature exposed a body")
	}
	if prep != nil {
		prep.Close()
	}
}

func TestPrivacyReasoningDetailsSignedAndUnsigned(t *testing.T) {
	const (
		signedText   = "SIGNED_REASONING_TEXT"
		signedSig    = "SIGNED_REASONING_SIGNATURE"
		unsignedText = "UNSIGNED_REASONING_TEXT"
		aliasText    = "ALIAS_REASONING_TEXT"
		aliasSig     = "ALIAS_REASONING_SIGNATURE"
		summaryText  = "UNSIGNED_SUMMARY_TEXT"
	)
	words := []string{signedText, signedSig, unsignedText, aliasText, aliasSig, summaryText}
	p := privacyTestPolicy(t, func(s *Settings) { s.Words = words })
	body := []byte(`{"model":"m","messages":[{"role":"assistant","reasoning_details":[
      {"type":"reasoning.text","text":"` + signedText + `","signature":"` + signedSig + `"},
      {"type":"reasoning.text","text":"` + unsignedText + `"},
      {"type":"business.alias","text":"` + aliasText + `","signature":"` + aliasSig + `"},
      {"type":"reasoning.summary","text":"` + summaryText + `"}
    ]}]}`)
	prep, err := NewEngine(mustEngineStore(t), nil).MaskJSON(context.Background(), p, Scope{SessionHMAC: "synthetic-reasoning-details"}, body, RequestPriority)
	if err != nil {
		t.Fatalf("case 1: reasoning details: %v", err)
	}
	defer prep.Close()
	out := prep.Body()
	if !utf8.Valid(out) || jsonstrict.CheckNoDuplicateKeys(out) != nil {
		t.Fatal("case 2: reasoning details output is not strict JSON")
	}
	for i, protected := range []string{signedText, signedSig} {
		if !bytes.Contains(out, []byte(protected)) {
			t.Fatalf("case 3: signed reasoning field %d was rewritten", i)
		}
	}
	for i, scanned := range []string{unsignedText, aliasText, aliasSig, summaryText} {
		if bytes.Contains(out, []byte(scanned)) {
			t.Fatalf("case 4: unsigned/business reasoning field %d survived", i)
		}
	}
}

func TestPrivacyStructuralRootOptions(t *testing.T) {
	p := privacyTestPolicy(t, func(s *Settings) {
		s.Words = []string{"stop", "SYNTHETIC_EXT_STOP", "SYNTHETIC_UNKNOWN_EXT"}
	})
	cases := []string{
		`"stop": "stop"`,
		`"stop": ["stop", "stop"]`,
	}
	for i, stop := range cases {
		body := []byte(`{"model":"m",` + stop + `,
          "service_tier":"stop",
          "modalities":["stop"],
          "audio":{"format":"stop","voice":"stop"},
          "reasoning_effort":"stop",
          "prompt_cache_key":"stop",
          "messages":[{"role":"user","content":"hello"}],
          "extensions":{"stop":"SYNTHETIC_EXT_STOP","unknown":"SYNTHETIC_UNKNOWN_EXT"}}`)
		prep, err := NewEngine(mustEngineStore(t), nil).MaskJSON(context.Background(), p, Scope{SessionHMAC: "synthetic-root-options"}, body, RequestPriority)
		if err != nil {
			t.Fatalf("case %d: root options: %v", i, err)
		}
		out := prep.Body()
		prep.Close()
		if !bytes.Contains(out, []byte(stop)) {
			t.Fatalf("case %d: structural stop option changed", i)
		}
		for j, protected := range []string{`"service_tier":"stop"`, `"modalities":["stop"]`, `"format":"stop"`, `"voice":"stop"`, `"reasoning_effort":"stop"`, `"prompt_cache_key":"stop"`} {
			if !bytes.Contains(out, []byte(protected)) {
				t.Fatalf("case %d: structural option %d changed", i, j)
			}
		}
		for j, scanned := range []string{"SYNTHETIC_EXT_STOP", "SYNTHETIC_UNKNOWN_EXT"} {
			if bytes.Contains(out, []byte(scanned)) {
				t.Fatalf("case %d: extension string %d escaped scanning", i, j)
			}
		}
	}
}

func TestPrivacySchemaLiteralConstraintsAndDescriptions(t *testing.T) {
	const secret = "SCHEMA_SECRET"
	p := privacyTestPolicy(t, func(s *Settings) { s.Words = []string{secret} })
	body := []byte(`{"model":"m","messages":[],"tools":[
      {"type":"function","function":{"name":"schema_tool","description":"annotation ` + secret + `","parameters":{
        "type":"object",
        "properties":{
          "description":{"type":"string","description":"property annotation ` + secret + `"},
          "const":{"type":"string","description":"annotation ` + secret + `","const":{"description":"` + secret + `"}},
          "constField":{"const":{"description":"` + secret + `"},"description":"annotation ` + secret + `"},
          "enumField":{"enum":[{"description":"` + secret + `"},"` + secret + `"],"description":"annotation ` + secret + `"},
          "defaultField":{"default":{"description":"` + secret + `"},"description":"annotation ` + secret + `"}
        }
      }}}],
      "response_format":{"type":"json_schema","json_schema":{"name":"out","schema":{"type":"object","properties":{
        "literal":{"const":{"description":"` + secret + `"},"description":"annotation ` + secret + `"}
      }}}}}`)
	prep, err := NewEngine(mustEngineStore(t), nil).MaskJSON(context.Background(), p, Scope{SessionHMAC: "synthetic-schema-literals"}, body, RequestPriority)
	if err != nil {
		t.Fatalf("case 1: schema fixture: %v", err)
	}
	defer prep.Close()
	out := prep.Body()
	if !utf8.Valid(out) || jsonstrict.CheckNoDuplicateKeys(out) != nil {
		t.Fatal("case 2: schema output is not strict JSON")
	}
	var root map[string]any
	if err := json.Unmarshal(out, &root); err != nil {
		t.Fatal("case 3: schema output cannot be decoded")
	}
	tools, _ := root["tools"].([]any)
	if len(tools) != 1 {
		t.Fatal("case 4: tool array shape changed")
	}
	fn, _ := tools[0].(map[string]any)["function"].(map[string]any)
	params, _ := fn["parameters"].(map[string]any)
	props, _ := params["properties"].(map[string]any)
	if _, ok := props["description"]; !ok {
		t.Fatal("case 5: property named description was dropped")
	}
	if annotation, _ := fn["description"].(string); strings.Contains(annotation, secret) {
		t.Fatal("case 6: tool description annotation was not scanned")
	}
	if annotation, _ := props["description"].(map[string]any)["description"].(string); strings.Contains(annotation, secret) {
		t.Fatal("case 7: property annotation description was not scanned")
	}
	constProperty, _ := props["const"].(map[string]any)
	if annotation, _ := constProperty["description"].(string); strings.Contains(annotation, secret) {
		t.Fatal("case 7.1: property named const annotation was not scanned")
	}
	if literal, _ := constProperty["const"].(map[string]any)["description"].(string); literal != secret {
		t.Fatal("case 7.2: property named const literal changed")
	}
	for i, field := range []string{"constField", "enumField", "defaultField"} {
		if annotation, _ := props[field].(map[string]any)["description"].(string); strings.Contains(annotation, secret) {
			t.Fatalf("case 8.%d: annotation description was not scanned", i)
		}
	}
	if literal, _ := props["constField"].(map[string]any)["const"].(map[string]any)["description"].(string); literal != secret {
		t.Fatal("case 9: const literal object changed")
	}
	enum, _ := props["enumField"].(map[string]any)["enum"].([]any)
	if len(enum) != 2 {
		t.Fatal("case 10: enum shape changed")
	}
	if literal, _ := enum[0].(map[string]any)["description"].(string); literal != secret {
		t.Fatal("case 11: enum object literal changed")
	}
	if literal, _ := enum[1].(string); literal != secret {
		t.Fatal("case 12: enum string literal changed")
	}
	if literal, _ := props["defaultField"].(map[string]any)["default"].(map[string]any)["description"].(string); literal != secret {
		t.Fatal("case 13: default literal object changed")
	}
	responseFormat, _ := root["response_format"].(map[string]any)
	schema, _ := responseFormat["json_schema"].(map[string]any)["schema"].(map[string]any)
	outProps, _ := schema["properties"].(map[string]any)
	literalField, _ := outProps["literal"].(map[string]any)
	if literal, _ := literalField["const"].(map[string]any)["description"].(string); literal != secret {
		t.Fatal("case 14: output schema const literal changed")
	}
	if annotation, _ := literalField["description"].(string); strings.Contains(annotation, secret) {
		t.Fatal("case 15: output schema annotation was not scanned")
	}
}

func TestPrivacyModelLabelAllowlistFailClosed(t *testing.T) {
	artifact := testModelArtifact()
	p := privacyTestPolicy(t, func(s *Settings) {
		s.Secrets = false
		s.Personal = true
		s.ModelEnabled = true
	})
	p = policyWithModelIdentity(p, artifact)
	const value = "Alice Example"
	newBody := func() []byte {
		return []byte(`{"model":"m","messages":[{"role":"user","content":"` + value + `"}]}`)
	}
	run := func(t *testing.T, matches [][]Found, useMatches bool) (*Prepared, error) {
		t.Helper()
		finder := &fakeModelFinder{
			artifact: artifact, wait: 4 * time.Millisecond,
			matchesOverride: matches, useMatches: useMatches,
			foundLabel: "private_person", foundValue: value,
		}
		return NewEngine(mustEngineStore(t), finder).MaskJSON(context.Background(), p, Scope{SessionHMAC: "synthetic-model-labels"}, newBody(), RequestPriority)
	}
	unknown, err := run(t, [][]Found{{{Start: 0, End: len(value), Label: "BOGUS"}}}, true)
	if err == nil || StatusCode(err) != 503 {
		t.Fatalf("case 1: unknown model kind error = %v, want 503", err)
	}
	if unknown == nil || unknown.Body() != nil || unknown.Stats().ModelArtifact != artifact || unknown.Stats().ModelWait != 4*time.Millisecond {
		t.Fatal("case 2: unknown model kind lost safe failure state")
	}
	unknown.Close()

	for i, label := range []string{"private_person ", "PRIVATE_PERSON", "BOGUS!"} {
		prep, err := run(t, [][]Found{{{Start: 0, End: len(value), Label: label}}}, true)
		if err == nil || StatusCode(err) != 503 {
			t.Fatalf("case 3.%d: malformed model kind error = %v, want 503", i, err)
		}
		if prep != nil {
			prep.Close()
		}
	}

	for i, label := range []string{"private_url", "private_date"} {
		prep, err := run(t, [][]Found{{{Start: 0, End: len(value), Label: label}}}, true)
		if err != nil {
			t.Fatalf("case 4.%d: ignored model label failed: %v", i, err)
		}
		if !bytes.Equal(prep.Body(), newBody()) || len(prep.Hits()) != 0 {
			t.Fatalf("case 5.%d: ignored model label changed the request", i)
		}
		prep.Close()
	}

	ranges := [][]Found{
		{{Start: -1, End: 3, Label: "private_person"}},
		{{Start: 0, End: len(value) + 1, Label: "private_person"}},
		{{Start: 2, End: 2, Label: "private_person"}},
	}
	for i, found := range ranges {
		prep, err := run(t, [][]Found{found}, true)
		if err == nil || StatusCode(err) != 503 {
			t.Fatalf("case 6.%d: malformed model range error = %v, want 503", i, err)
		}
		if prep != nil {
			prep.Close()
		}
	}
	unicodeBody := []byte(`{"model":"m","messages":[{"role":"user","content":"😀` + value + `"}]}`)
	for i, found := range [][]Found{
		{{Start: 1, End: 1 + len(value), Label: "private_person"}},
		{{Start: 0, End: 2, Label: "private_person"}},
	} {
		finder := &fakeModelFinder{artifact: artifact, wait: time.Millisecond, useMatches: true, matchesOverride: [][]Found{found}}
		prep, err := NewEngine(mustEngineStore(t), finder).MaskJSON(context.Background(), p, Scope{SessionHMAC: "synthetic-model-rune"}, unicodeBody, RequestPriority)
		if err == nil || StatusCode(err) != 503 {
			t.Fatalf("case 7.%d: non-rune model range error = %v, want 503", i, err)
		}
		if prep != nil {
			prep.Close()
		}
	}
	prep, err := run(t, nil, true)
	if err == nil || StatusCode(err) != 503 {
		t.Fatalf("case 8: model match count error = %v, want 503", err)
	}
	if prep != nil {
		prep.Close()
	}

	alias, err := run(t, [][]Found{{{Start: 0, End: len(value), Label: "PERSON"}}}, true)
	if err != nil {
		t.Fatalf("case 9: canonical kind alias failed: %v", err)
	}
	if bytes.Contains(alias.Body(), []byte(value)) || len(alias.Hits()) != 1 {
		t.Fatal("case 10: canonical kind alias did not mask")
	}
	alias.Close()
}

func newBodyString(value string) string {
	return `{"model":"m","messages":[{"role":"user","content":"` + value + `"}]}`
}

func TestPrivacyWholeRequestDecisionOrder(t *testing.T) {
	blockPolicy := func(t *testing.T) Policy {
		return privacyTestPolicy(t, func(s *Settings) {
			s.Rules = []Rule{{Kind: "GW_KEY", Prefix: "gw_"}}
			s.Actions = map[string]string{"GW_KEY": blockAction}
		})
	}

	t.Run("capacity cannot preempt a later block", func(t *testing.T) {
		limits := testMemoryLimits(nil)
		limits.ActiveBytes = 1
		store := mustTokenStore(t, testTokenKey, limits)
		p := privacyTestPolicy(t, func(s *Settings) {
			s.Words = []string{"SYNTHETIC_CAPACITY"}
			s.Rules = []Rule{{Kind: "GW_KEY", Prefix: "gw_"}}
			s.Actions = map[string]string{"GW_KEY": blockAction}
		})
		body := []byte(`{"model":"m","messages":[
          {"role":"user","content":"SYNTHETIC_CAPACITY"},
          {"role":"user","content":"gw_block_later_value"}
        ]}`)
		prep, err := NewEngine(store, nil).MaskJSON(context.Background(), p, Scope{SessionHMAC: "synthetic-whole-capacity"}, body, RequestPriority)
		if err == nil || privacyErrorCode(t, err) != CodeBlocked {
			t.Fatalf("case 1: capacity preempted block: %v", err)
		}
		if prep == nil || prep.Body() != nil || prep.Restorer() != nil {
			t.Fatal("case 2: blocked capacity request exposed dispatch state")
		}
		store.mu.Lock()
		active := store.activeBytes
		store.mu.Unlock()
		if active != 0 {
			t.Fatalf("case 3: block reserved %d active bytes", active)
		}
		prep.Close()
	})

	t.Run("earlier expansion cannot preempt a later block", func(t *testing.T) {
		p := privacyTestPolicy(t, func(s *Settings) {
			s.Words = []string{"aa"}
			s.Rules = []Rule{{Kind: "GW_KEY", Prefix: "gw_"}}
			s.Actions = map[string]string{"GW_KEY": blockAction}
		})
		body := []byte(`{"model":"m","messages":[
          {"role":"user","content":"` + strings.Repeat("aa ", 300_000) + `"},
          {"role":"user","content":"gw_block_later_value"}
        ]}`)
		prep, err := NewEngine(mustEngineStore(t), nil).MaskJSON(context.Background(), p, Scope{SessionHMAC: "synthetic-whole-expansion"}, body, RequestPriority)
		if err == nil || privacyErrorCode(t, err) != CodeBlocked {
			t.Fatalf("case 4: expansion preempted block: %v", err)
		}
		if prep == nil || prep.Body() != nil {
			t.Fatal("case 5: blocked expansion request exposed a body")
		}
		prep.Close()
	})

	t.Run("all blocked strings and repeats are counted", func(t *testing.T) {
		p := blockPolicy(t)
		const value = "gw_repeat_value_1234"
		body := []byte(`{"model":"m","messages":[
          {"role":"user","content":"` + value + ` and ` + value + `"},
          {"role":"user","content":"again ` + value + `"}
        ]}`)
		prep, err := NewEngine(mustEngineStore(t), nil).MaskJSON(context.Background(), p, Scope{SessionHMAC: "synthetic-whole-repeats"}, body, RequestPriority)
		if err == nil || privacyErrorCode(t, err) != CodeBlocked {
			t.Fatalf("case 6: repeated block error = %v", err)
		}
		hits := prep.Hits()
		if len(hits) != 1 || hits[0].Count != 3 || hits[0].Action != blockAction {
			t.Fatalf("case 7: repeated block summary count=%d hits=%d", hits[0].Count, len(hits))
		}
		if prep.Body() != nil || prep.Restorer() != nil {
			t.Fatal("case 8: repeated block exposed dispatch state")
		}
		prep.Close()
	})
}

const (
	fuzzScanContent    = "FUZZ_SCANNABLE_CONTENT"
	fuzzScanArg        = "FUZZ_SCANNABLE_ARG"
	fuzzScanDesc       = "FUZZ_SCANNABLE_DESC"
	fuzzScanSchemaDesc = "FUZZ_SCANNABLE_SCHEMA_DESC"
	fuzzScanExt        = "FUZZ_SCANNABLE_EXT"
	fuzzScanArray      = "FUZZ_SCANNABLE_ARRAY"
	fuzzScanToolResult = "FUZZ_SCANNABLE_TOOL_RESULT"
	fuzzScanIncomplete = "FUZZ_SCANNABLE_INCOMPLETE"
	fuzzScanKeyOnly    = "FUZZ_SCANNABLE_KEY_ONLY"

	fuzzProtModel     = "FUZZ_PROTECTED_MODEL"
	fuzzProtStop      = "FUZZ_PROTECTED_STOP"
	fuzzProtTier      = "FUZZ_PROTECTED_TIER"
	fuzzProtEffort    = "FUZZ_PROTECTED_EFFORT"
	fuzzProtCache     = "FUZZ_PROTECTED_CACHE"
	fuzzProtCacheID   = "FUZZ_PROTECTED_CACHE_ID"
	fuzzProtCall      = "FUZZ_PROTECTED_CALL"
	fuzzProtTool      = "FUZZ_PROTECTED_TOOL"
	fuzzProtReasoning = "FUZZ_PROTECTED_REASONING"
	fuzzProtSignature = "FUZZ_PROTECTED_SIGNATURE"
	fuzzProtThinking  = "FUZZ_PROTECTED_THINKING"
	fuzzProtConst     = "FUZZ_PROTECTED_CONST"
	fuzzProtEnum      = "FUZZ_PROTECTED_ENUM"
	fuzzProtDefault   = "FUZZ_PROTECTED_DEFAULT"
	fuzzSharedMarker  = "FUZZ_SHARED_MARKER"
	fuzzNaturalEmail  = "fuzz.person@kowalski.pl"
)

func fuzzSeedProtectionWords() []string {
	return []string{
		fuzzScanContent, fuzzScanArg, fuzzScanDesc, fuzzScanSchemaDesc, fuzzScanExt,
		fuzzScanArray, fuzzScanToolResult, fuzzScanIncomplete, fuzzScanKeyOnly,
		fuzzProtModel, fuzzProtStop, fuzzProtTier, fuzzProtEffort, fuzzProtCache,
		fuzzProtCacheID, fuzzProtCall, fuzzProtTool, fuzzProtReasoning, fuzzProtSignature,
		fuzzProtThinking, fuzzProtConst, fuzzProtEnum, fuzzProtDefault,
		fuzzSharedMarker,
	}
}

func fuzzSeedProtectionBody() []byte {
	return []byte(`{
      "model":"` + fuzzProtModel + `_` + fuzzSharedMarker + `",
      "stop":["` + fuzzProtStop + `"],
      "service_tier":"` + fuzzProtTier + `",
      "reasoning_effort":"` + fuzzProtEffort + `",
      "prompt_cache_key":"` + fuzzProtCache + `",
      "client_metadata":{"thread_id":"` + fuzzProtCacheID + `"},
      "messages":[
        {"role":"user","content":"` + fuzzScanContent + ` ` + fuzzSharedMarker + ` ` + fuzzNaturalEmail + ` 😀𝄞"},
        {"role":"assistant","reasoning_details":[
          {"type":"reasoning.text","text":"` + fuzzProtReasoning + `","signature":"` + fuzzProtSignature + `"},
          {"type":"reasoning.text","text":"` + fuzzScanContent + `"}
        ],"content":[
          {"type":"thinking","thinking":"` + fuzzProtThinking + `","signature":"` + fuzzProtSignature + `"}
        ],"tool_calls":[
          {"id":"` + fuzzProtCall + `","type":"function","function":{"name":"` + fuzzProtTool + `","arguments":"{\"business\":\"` + fuzzScanArg + `\",\"incomplete\":\"` + fuzzScanIncomplete + `"}}
        ]},
        {"role":"tool","tool_call_id":"` + fuzzProtCall + `","content":"` + fuzzScanToolResult + `"}
      ],
      "tools":[{"type":"function","function":{"name":"` + fuzzProtTool + `","description":"` + fuzzScanDesc + `","parameters":{"type":"object","properties":{
        "description":{"type":"string","description":"` + fuzzScanSchemaDesc + `"},
        "properties":{"type":"object","const":{"description":"` + fuzzProtConst + `"},"description":"` + fuzzScanSchemaDesc + `"},
        "literal":{"const":{"description":"` + fuzzProtConst + `"},"enum":["` + fuzzProtEnum + `"],"default":{"description":"` + fuzzProtDefault + `"}},
        "tuple":{"type":"array","items":[
          {"type":"object","description":"` + fuzzScanSchemaDesc + `","const":{"description":"` + fuzzProtConst + `"}},
          {"type":"object","properties":{"items":{"type":"object","description":"` + fuzzScanSchemaDesc + `","const":{"description":"` + fuzzProtConst + `"}}}}
        ]},
        "objectItems":{"type":"array","items":{"type":"object","description":"` + fuzzScanSchemaDesc + `","properties":{"const":{"type":"object","description":"` + fuzzScanSchemaDesc + `","const":{"description":"` + fuzzProtConst + `"}}}}}
      }}}}],
      "extensions":{"messages.content":"` + fuzzScanExt + `","` + fuzzScanKeyOnly + `":"ordinary value","array":[{"text":"` + fuzzScanArray + `"}]}
    }`)
}

func TestPrivacyFuzzSeedProtectionCoverage(t *testing.T) {
	p := privacyTestPolicy(t, func(s *Settings) {
		s.Secrets = true
		s.Personal = true
		s.Words = fuzzSeedProtectionWords()
	})
	body := fuzzSeedProtectionBody()
	prep, err := NewEngine(mustEngineStore(t), nil).MaskJSON(context.Background(), p, Scope{SessionHMAC: "synthetic-fuzz-seed-protection"}, body, RequestPriority)
	if err != nil {
		t.Fatalf("case 1: fuzz seed protection: %v", err)
	}
	defer prep.Close()
	out := prep.Body()
	if !utf8.Valid(out) || jsonstrict.CheckNoDuplicateKeys(out) != nil {
		t.Fatal("case 2: fuzz seed output is not strict JSON")
	}
	leftDigest, ok := protectedStructureDigest(body)
	if !ok {
		t.Fatal("case 3: protected oracle could not decode input")
	}
	rightDigest, ok := protectedStructureDigest(out)
	if !ok {
		t.Fatal("case 4: protected oracle could not decode output")
	}
	if leftDigest != rightDigest {
		t.Fatal("case 5: protected structure changed")
	}
	protected := []string{
		fuzzProtModel, fuzzProtStop, fuzzProtTier, fuzzProtEffort, fuzzProtCache,
		fuzzProtCacheID, fuzzProtCall, fuzzProtTool, fuzzProtReasoning,
		fuzzProtSignature, fuzzProtThinking, fuzzProtConst,
		fuzzProtEnum, fuzzProtDefault, fuzzSharedMarker,
	}
	for i, value := range protected {
		if !strings.Contains(leftDigest, value) {
			t.Fatalf("case 6: protected fuzz scope %d is absent from the oracle seed", i)
		}
	}
	leftScan, ok := scannableValues(body)
	if !ok {
		t.Fatal("case 7: scan oracle could not decode input")
	}
	rightScan, ok := scannableValues(out)
	if !ok {
		t.Fatal("case 8: scan oracle could not decode output")
	}
	scanned := []string{
		fuzzScanContent, fuzzScanArg, fuzzScanDesc, fuzzScanSchemaDesc, fuzzScanExt,
		fuzzScanArray, fuzzScanToolResult, fuzzScanIncomplete, fuzzSharedMarker,
		fuzzNaturalEmail,
	}
	for i, value := range scanned {
		found := false
		for path, input := range leftScan {
			if !strings.Contains(input, value) {
				continue
			}
			found = true
			if output, exists := rightScan[path]; !exists || strings.Contains(output, value) {
				t.Fatalf("case 9: scannable fuzz scope %d survived at its path", i)
			}
		}
		if !found {
			t.Fatalf("case 10: scannable fuzz scope %d is absent from the oracle seed", i)
		}
	}
	var root map[string]any
	if err := json.Unmarshal(out, &root); err != nil {
		t.Fatal("case 11: fuzz seed output cannot be decoded")
	}
	extensions, _ := root["extensions"].(map[string]any)
	if _, exists := extensions[fuzzScanKeyOnly]; !exists {
		t.Fatal("case 12: a marker used only as an object key was rewritten")
	}
}

func TestPrivacySchemaBusinessNamesAtMultipleMapLevels(t *testing.T) {
	const secret = "SCHEMA_ROLE_SECRET"
	p := privacyTestPolicy(t, func(s *Settings) { s.Words = []string{secret} })
	body := []byte(`{"model":"m","messages":[],"tools":[
      {"type":"function","function":{"name":"role_tool","parameters":{
        "type":"object",
        "properties":{
          "properties":{
            "type":"object",
            "description":"annotation ` + secret + `",
            "const":{"description":"` + secret + `"},
            "enum":[{"description":"` + secret + `"}],
            "default":{"description":"` + secret + `"},
            "examples":[{"description":"` + secret + `"}]
          },
          "const":{
            "type":"object",
            "description":"annotation ` + secret + `",
            "const":{"description":"` + secret + `"}
          },
          "description":{
            "type":"object",
            "description":"annotation ` + secret + `",
            "const":{"description":"` + secret + `"}
          }
        }
      }}}]}`)
	prep, err := NewEngine(mustEngineStore(t), nil).MaskJSON(context.Background(), p, Scope{SessionHMAC: "synthetic-schema-roles"}, body, RequestPriority)
	if err != nil {
		t.Fatalf("case 1: schema role fixture: %v", err)
	}
	defer prep.Close()
	out := prep.Body()
	var root map[string]any
	if err := json.Unmarshal(out, &root); err != nil {
		t.Fatal("case 2: schema role output cannot be decoded")
	}
	tools, _ := root["tools"].([]any)
	fn, _ := tools[0].(map[string]any)["function"].(map[string]any)
	params, _ := fn["parameters"].(map[string]any)
	props, _ := params["properties"].(map[string]any)
	for i, name := range []string{"properties", "const", "description"} {
		property, _ := props[name].(map[string]any)
		if annotation, _ := property["description"].(string); strings.Contains(annotation, secret) {
			t.Fatalf("case 4.%d: business property annotation was not scanned", i)
		}
		if literal, _ := property["const"].(map[string]any)["description"].(string); literal != secret {
			t.Fatalf("case 5.%d: business property const literal changed", i)
		}
		if name == "properties" {
			for j, key := range []string{"enum", "default", "examples"} {
				switch key {
				case "enum":
					enum, _ := property["enum"].([]any)
					if literal, _ := enum[0].(map[string]any)["description"].(string); literal != secret {
						t.Fatalf("case 6.%d.%d: enum literal changed", i, j)
					}
				case "default":
					if literal, _ := property["default"].(map[string]any)["description"].(string); literal != secret {
						t.Fatalf("case 6.%d.%d: default literal changed", i, j)
					}
				case "examples":
					examples, _ := property["examples"].([]any)
					if literal, _ := examples[0].(map[string]any)["description"].(string); literal != secret {
						t.Fatalf("case 6.%d.%d: examples literal changed", i, j)
					}
				}
			}
		}
	}
}

func TestPrivacyRequestLocalKnownRecognition(t *testing.T) {
	const (
		contextValue = "ABCDEFGHIJKLMNOP"
		rulePattern  = `private=([A-Za-z0-9]{16})`
	)
	p := privacyTestPolicy(t, func(s *Settings) {
		s.Secrets = true
		s.Rules = []Rule{{Kind: "CTX_KEY", Regex: rulePattern}}
	})
	body := []byte(`{"model":"m","messages":[
      {"role":"user","content":"private=` + contextValue + `"},
      {"role":"user","content":"later ` + contextValue + ` without context"}
    ]}`)
	prep, err := NewEngine(mustEngineStore(t), nil).MaskJSON(context.Background(), p, Scope{SessionHMAC: "synthetic-request-local-mask"}, body, PreviewPriority)
	if err != nil {
		t.Fatalf("case 1: request-local known fixture: %v", err)
	}
	defer prep.Close()
	if bytes.Contains(prep.Body(), []byte(contextValue)) {
		t.Fatal("case 2: bare later occurrence escaped request-local recognition")
	}
	prep.Close()

	reversed := []byte(`{"model":"m","messages":[
      {"role":"user","content":"earlier ` + contextValue + ` without context"},
      {"role":"user","content":"private=` + contextValue + `"}
    ]}`)
	prep, err = NewEngine(mustEngineStore(t), nil).MaskJSON(context.Background(), p, Scope{SessionHMAC: "synthetic-request-local-reversed"}, reversed, PreviewPriority)
	if err != nil {
		t.Fatalf("case 3: reversed request-local fixture: %v", err)
	}
	defer prep.Close()
	if bytes.Contains(prep.Body(), []byte(contextValue)) {
		t.Fatal("case 4: earlier bare occurrence escaped two-pass request-local recognition")
	}
}

func TestPrivacyRequestLocalBlockCounts(t *testing.T) {
	const (
		contextValue = "ABCDEFGHIJKLMNOP"
		rulePattern  = `private=([A-Za-z0-9]{16})`
	)
	limits := testMemoryLimits(nil)
	limits.ActiveBytes = 1
	store := mustTokenStore(t, testTokenKey, limits)
	p := privacyTestPolicy(t, func(s *Settings) {
		s.Secrets = true
		s.Rules = []Rule{{Kind: "CTX_BLOCK", Regex: rulePattern}}
		s.Actions = map[string]string{"CTX_BLOCK": blockAction}
	})
	body := []byte(`{"model":"m","messages":[
      {"role":"user","content":"private=` + contextValue + ` and private=` + contextValue + `"},
      {"role":"user","content":"bare ` + contextValue + ` and ` + contextValue + `"}
    ]}`)
	prep, err := NewEngine(store, nil).MaskJSON(context.Background(), p, Scope{SessionHMAC: "synthetic-request-local-block"}, body, RequestPriority)
	if err == nil || privacyErrorCode(t, err) != CodeBlocked {
		t.Fatalf("case 1: request-local block error = %v", err)
	}
	if prep == nil || prep.Body() != nil || prep.Restorer() != nil {
		t.Fatal("case 2: request-local block exposed dispatch state")
	}
	hits := prep.Hits()
	total := 0
	sources := map[string]int{}
	for _, hit := range hits {
		total += hit.Count
		sources[hit.By] += hit.Count
	}
	if total != 4 {
		t.Fatalf("case 3: request-local block occurrences total=%d", total)
	}
	if sources[ByYours] != 2 || sources[ByKnown] != 2 {
		t.Fatalf("case 4: request-local block source counts are not priority-preserving")
	}
	store.mu.Lock()
	active := store.activeBytes
	store.mu.Unlock()
	if active != 0 {
		t.Fatalf("case 5: request-local block reserved %d active bytes", active)
	}
	prep.Close()
}

func TestPrivacyRequestLocalBlockPreservesPlaceholderGuard(t *testing.T) {
	const (
		contextValue = "abcdefgh"
		rulePattern  = `private=([a-z]{8})`
	)
	p := privacyTestPolicy(t, func(s *Settings) {
		s.Secrets = true
		s.Rules = []Rule{{Kind: "CTX_BLOCK", Regex: rulePattern}}
		s.Actions = map[string]string{"CTX_BLOCK": blockAction}
	})
	body := []byte(`{"model":"m","messages":[
      {"role":"user","content":"private=` + contextValue + `"},
      {"role":"user","content":"{{API_KEY_` + contextValue + `}}"}
    ]}`)
	prep, err := NewEngine(mustEngineStore(t), nil).MaskJSON(context.Background(), p, Scope{SessionHMAC: "synthetic-request-local-guard"}, body, RequestPriority)
	if err == nil || privacyErrorCode(t, err) != CodeBlocked {
		t.Fatalf("case 1: request-local block inside placeholder-shaped input error = %v", err)
	}
	if prep == nil || prep.Body() != nil {
		t.Fatal("case 2: request-local block inside placeholder-shaped input exposed a body")
	}
	if prep != nil {
		total := 0
		for _, hit := range prep.Hits() {
			total += hit.Count
		}
		if total != 2 {
			t.Fatalf("case 3: request-local block placeholder occurrences total=%d", total)
		}
		prep.Close()
	}
}
