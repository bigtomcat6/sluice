package gateway

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/requestbudget"
	"sluice/internal/upstream"
)

const validBody = `{"model":"router","messages":[{"role":"user","content":"hello"}]}`

func gatewayCode(t *testing.T, err error) string {
	t.Helper()
	var ge *Error
	if err == nil || !errors.As(err, &ge) {
		t.Fatalf("want gateway error, got %v", err)
	}
	return ge.Code
}

func TestValidateAcceptsConfirmedLocalRequest(t *testing.T) {
	req, err := ValidateRequest([]byte(validBody))
	if err != nil || req.Model != "router" || req.Stream || req.TurnKind != "new_turn" {
		t.Fatal("valid request rejected", err)
	}
}
func TestValidateModelName(t *testing.T) {
	for _, model := range []string{"deepseek-auto", "gpt-4o", "deepseek/deepseek-v4.1-flash", "ROUTER", "router "} {
		req, err := ValidateRequest([]byte(fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hi"}]}`, model)))
		if err != nil || req.Model != model {
			t.Fatal("model admission changed", err)
		}
	}
}
func TestNestedDuplicateKeysRejectedAtEveryLevel(t *testing.T) {
	for name, fragment := range map[string]string{
		"root":             `"model":"router",`,
		"message-object":   `"messages":[{"role":"user","role":"assistant","content":"hi"}],`,
		"stream-options":   `"stream_options":{"include_usage":true,"include_usage":false},`,
		"tool-call-object": `"messages":[{"role":"assistant","tool_calls":[{"id":"a","id":"b"}]}],`,
		"function-object":  `"tools":[{"type":"function","function":{"name":"x","name":"y"}}],`,
		"deep-tool-schema": `"tools":[{"type":"function","function":{"name":"x","parameters":{"type":"object","type":"array"}}}],`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ValidateRequest([]byte(`{` + fragment + `"model":"router","messages":[{"role":"user","content":"hi"}]}`))
			if gatewayCode(t, err) != CodeDuplicateField {
				t.Fatal(err)
			}
		})
	}
}
func TestDuplicateErrorsNeverEchoKeySentinel(t *testing.T) {
	const sentinel = "PRIVATE_DUPLICATE_KEY"
	_, err := ValidateRequest([]byte(`{"model":"router","vendor":{"` + sentinel + `":1,"` + sentinel + `":2}}`))
	if gatewayCode(t, err) != CodeDuplicateField || strings.Contains(err.Error(), sentinel) {
		t.Fatal("private key leaked", err)
	}
}
func TestDepthBoundaryInsideToolSchema(t *testing.T) {
	for _, depth := range []int{60, 61} {
		raw := `{"model":"router","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"add","parameters":` + strings.Repeat(`{"x":`, depth) + `0` + strings.Repeat(`}`, depth) + `}}]}`
		_, err := ValidateRequest([]byte(raw))
		if depth == 60 && err != nil || depth == 61 && (err == nil || gatewayCode(t, err) != CodeDepthExceeded) {
			t.Fatal("depth boundary changed", depth, err)
		}
	}
}
func TestBodyBoundedBeforeParsing(t *testing.T) {
	// A small injected bound proves the body is measured and refused before any
	// JSON parse; the production cap is the same path with a larger number.
	limits := requestbudget.Limits{HardCap: 1024}
	_, err := ValidateRequestWithin(bytes.Repeat([]byte("x"), 1025), limits)
	if gatewayCode(t, err) != CodeBodyTooLarge {
		t.Fatal(err)
	}
}
func TestRejectedShapesNeverPrepare(t *testing.T) {
	for name, raw := range map[string]string{
		"model":              `{"model":"gpt-4o","messages":[]}`,
		"messages missing":   `{"model":"router"}`,
		"messages empty":     `{"model":"router","messages":[]}`,
		"messages object":    `{"model":"router","messages":{"role":"user"}}`,
		"unknown role":       `{"model":"router","messages":[{"role":"developer","content":"hi"}]}`,
		"missing role":       `{"model":"router","messages":[{"content":"hi"}]}`,
		"null user content":  `{"model":"router","messages":[{"role":"user","content":null}]}`,
		"image":              `{"model":"router","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"x"}}]}]}`,
		"orphan tool":        `{"model":"router","messages":[{"role":"tool","tool_call_id":"invented","content":"hi"}]}`,
		"arguments null":     `{"model":"router","messages":[{"role":"assistant","tool_calls":[{"id":"x","type":"function","function":{"name":"read","arguments":null}}]}]}`,
		"arguments object":   `{"model":"router","messages":[{"role":"assistant","tool_calls":[{"id":"x","type":"function","function":{"name":"read","arguments":{}}}]}]}`,
		"provider":           strings.TrimSuffix(validBody, "}") + `,"provider":{}}`,
		"route override":     strings.TrimSuffix(validBody, "}") + `,"route":"other"}`,
		"stream null":        strings.TrimSuffix(validBody, "}") + `,"stream":null}`,
		"multiple choice":    strings.TrimSuffix(validBody, "}") + `,"n":2}`,
		"conflicting limits": strings.TrimSuffix(validBody, "}") + `,"max_tokens":1,"max_completion_tokens":2}`,
	} {
		t.Run(name, func(t *testing.T) {
			req, err := ValidateRequest([]byte(raw))
			body := req.Body
			if err == nil {
				body, err = ValidateSelectedRequest(req, configured.Route{UpstreamModel: "same-model", Limit: configured.Limit{Context: 8192, Output: 4096}})
			}
			if err == nil {
				t.Fatalf("rejected input admitted: %+v", req)
			}
			if body != nil {
				t.Fatal("rejected input produced preparable body")
			}
		})
	}
}

// Alias-only assistant history stays a pre-routing refusal: admission runs
// before a target is known, so it cannot accept a shape the selected provider
// might not understand. Mistral's own legacy aliases therefore need content.
func TestAliasOnlyAssistantHistoryRefusedBeforeRouting(t *testing.T) {
	for name, message := range map[string]string{
		"reasoning":         `{"role":"assistant","content":null,"reasoning":"t"}`,
		"reasoning details": `{"role":"assistant","content":null,"reasoning_details":[{"type":"reasoning.text","text":"t"}]}`,
		"hidden aliases":    `{"role":"assistant","Content":null,"Reasoning":"t","Reasoning_Details":[{"text":"t"}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ValidateRequest([]byte(`{"model":"router","messages":[` + message + `]}`))
			if gatewayCode(t, err) != CodeInvalidMessages {
				t.Fatalf("alias-only assistant history admitted: %v", err)
			}
		})
	}
}

func TestUnknownExtensionsAndRawNumbersPreserved(t *testing.T) {
	// `metadata` is a known opaque map, so C4b's unknown-member strip keeps
	// these exact numeric literals for preparation.
	raw := strings.TrimSuffix(validBody, "}") + `,"metadata":{"n":9007199254740993,"x":1.2300e+45},"temperature":0.10}`
	req, err := ValidateRequest([]byte(raw))
	if err != nil || string(req.Body) != raw {
		t.Fatal("raw body changed", err)
	}
	route := configured.Route{API: "openai-compatible", BaseURL: "https://a.example.invalid/v1", UpstreamModel: "same-model", Limit: configured.Limit{Context: 8192, Output: 4096}}
	body, err := ValidateSelectedRequest(req, route)
	if err != nil {
		t.Fatal(err)
	}
	p, err := upstream.PrepareRequest(route, body, "SYNTHETIC_KEY", "")
	if err != nil || !bytes.Contains(p.Body, []byte(`9007199254740993`)) || !bytes.Contains(p.Body, []byte(`1.2300e+45`)) {
		t.Fatal("raw numbers changed at preparation", err)
	}
}

// TestValidateRejectsUnpairedUnicodeEscape pins the strict document check the
// Chat validator used to inherit from the protocol media inspector. The
// snapshot now replaces that parse, so the escape must still be refused before
// any media decision while a paired escape stays valid.
func TestValidateRejectsUnpairedUnicodeEscape(t *testing.T) {
	bad := `{"model":"router","messages":[{"role":"user","content":"\ud800"}]}`
	if _, err := ValidateRequest([]byte(bad)); gatewayCode(t, err) != CodeUnsupportedContent {
		t.Fatalf("unpaired escape: %v", err)
	}
	paired := `{"model":"router","messages":[{"role":"user","content":"\ud83d\ude80"}]}`
	if _, err := ValidateRequest([]byte(paired)); err != nil {
		t.Fatalf("paired escape rejected: %v", err)
	}
}
