package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/protocol"
)

const responsesPassthroughRequest = `{` +
	`"model":"build",` +
	`"instructions":"be exact",` +
	`"input":[` +
	`{"type":"message","role":"user","content":[{"type":"input_text","text":"keep me"}]},` +
	`{"type":"function_call","call_id":"call_1","name":"lookup","arguments":"{\"q\":\"x\"}"},` +
	`{"type":"function_call_output","call_id":"call_1","output":"ok"},` +
	`{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"thought"}],"encrypted_content":"SYNTHETIC_ENCRYPTED"}` +
	`],` +
	`"tools":[{"type":"function","name":"lookup","description":"d","parameters":{"type":"object","properties":{"q":{"type":"string"}}}}],` +
	`"tool_choice":"auto",` +
	`"parallel_tool_calls":true,` +
	`"reasoning":{"effort":"high","summary":"auto"},` +
	`"text":{"verbosity":"low"},` +
	`"include":["reasoning.encrypted_content"],` +
	`"store":false,` +
	`"prompt_cache_key":"cache_1",` +
	`"stream":true,` +
	`"max_output_tokens":4321}`

func responsesPassthroughRoute() configured.Route {
	return configured.Route{API: "openai-responses", ModelID: "build", UpstreamModel: "wire-model",
		Limit: configured.Limit{Output: 32000, Context: 128000}}
}

func decodeRawTop(t *testing.T, body []byte) map[string]json.RawMessage {
	t.Helper()
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil {
		t.Fatalf("decode body: %v\n%s", err, body)
	}
	return top
}

// TestSelectedResponsesSameProtocolPreservesRawBody proves that Responses to
// Responses keeps every value the Chat raw path would keep: only the model is
// rewritten and the output budget is frozen at its existing value.
func TestSelectedResponsesSameProtocolPreservesRawBody(t *testing.T) {
	req := nativeRequest(t, configured.RequestContext{Protocol: protocol.OpenAIResponses}, responsesPassthroughRequest)
	body, err := ValidateSelectedRequest(req, responsesPassthroughRoute())
	if err != nil {
		t.Fatalf("selected: %v", err)
	}
	got := decodeRawTop(t, body)
	want := decodeRawTop(t, []byte(responsesPassthroughRequest))
	want["model"] = json.RawMessage(`"wire-model"`)
	gotJSON, _ := json.Marshal(got)
	wantJSON, _ := json.Marshal(want)
	if !bytes.Equal(gotJSON, wantJSON) {
		t.Fatalf("request changed beyond model:\n got=%s\nwant=%s", gotJSON, wantJSON)
	}
	top := decodeRawTop(t, body)
	if string(top["model"]) != `"wire-model"` {
		t.Fatalf("model=%s", top["model"])
	}
	if string(top["include"]) != `["reasoning.encrypted_content"]` {
		t.Fatalf("include=%s", top["include"])
	}
	if string(top["max_output_tokens"]) != `4321` {
		t.Fatalf("max_output_tokens=%s", top["max_output_tokens"])
	}
	if !bytes.Contains(top["input"], []byte(`"encrypted_content":"SYNTHETIC_ENCRYPTED"`)) {
		t.Fatalf("encrypted reasoning changed: %s", top["input"])
	}
}

func TestSelectedResponsesSameProtocolRetainsContextEstimate(t *testing.T) {
	req := nativeRequest(t, configured.RequestContext{Protocol: protocol.OpenAIResponses}, responsesPassthroughRequest)
	route := responsesPassthroughRoute()
	route.Limit.Context = 1000
	evaluation, err := EvaluateCandidate(req, route, RequestBudget{Output: 1000})
	if err != nil || !evaluation.Fit.InputKnown || evaluation.Fit.Mismatch != MismatchContextEstimate {
		t.Fatalf("fit=%+v err=%v", evaluation.Fit, err)
	}
}

func TestSelectedResponsesSameProtocolRejectsStatefulOverlay(t *testing.T) {
	req := nativeRequest(t, configured.RequestContext{Protocol: protocol.OpenAIResponses}, `{"model":"build","input":"hi"}`)
	route := responsesPassthroughRoute()
	route.EndpointBody = map[string]json.RawMessage{"previous_response_id": json.RawMessage(`"synthetic-reference"`)}
	_, err := ValidateSelectedRequest(req, route)
	wantSelectedCode(t, err, CodeUnsupportedFeature)
	if ge := err.(*Error); ge.SafeField() != "previous_response_id" || IsCandidateIncompatible(ge) {
		t.Fatalf("state reference lost its safe field or became a candidate-only refusal: %v", ge)
	}
}

func TestSelectedResponsesSameProtocolStore(t *testing.T) {
	for _, tc := range []struct{ extra, want string }{
		{"", "false"}, {`,"store":false`, "false"}, {`,"store":true`, "true"},
	} {
		req := nativeRequest(t, configured.RequestContext{Protocol: protocol.OpenAIResponses}, `{"model":"build","input":"hi"`+tc.extra+`}`)
		body, err := ValidateSelectedRequest(req, responsesPassthroughRoute())
		if err != nil {
			t.Fatalf("select %q: %v", tc.extra, err)
		}
		if got := string(decodeRawTop(t, body)["store"]); got != tc.want {
			t.Fatalf("store for %q = %s, want %s", tc.extra, got, tc.want)
		}
	}
}

func TestSelectedResponsesSameProtocolRejectsHostedTools(t *testing.T) {
	for _, extra := range []string{
		`"tools":[{"type":"file_search","vector_store_ids":["vs_synthetic"]}]`,
		`"tool_choice":{"type":"file_search"}`,
	} {
		req := nativeRequest(t, configured.RequestContext{Protocol: protocol.OpenAIResponses}, `{"model":"build","input":"hi",`+extra+`}`)
		_, err := ValidateSelectedRequest(req, responsesPassthroughRoute())
		wantSelectedCode(t, err, CodeUnsupportedFeature)
	}
}

func TestSelectedResponsesSameProtocolClampsOutputBudget(t *testing.T) {
	req := nativeRequest(t, configured.RequestContext{Protocol: protocol.OpenAIResponses},
		`{"model":"build","input":"hello","max_output_tokens":9000}`)
	evaluation, err := EvaluateCandidate(req, responsesPassthroughRoute(), RequestBudget{Output: 1000})
	if err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	top := decodeRawTop(t, evaluation.Body)
	if string(top["max_output_tokens"]) != `1000` {
		t.Fatalf("max_output_tokens=%s want 1000", top["max_output_tokens"])
	}
}

func TestSelectedResponsesSameProtocolRejectsStateful(t *testing.T) {
	for name, body := range map[string]string{
		"previous_response_id": `{"model":"build","input":"hi","previous_response_id":"r1"}`,
		"conversation":         `{"model":"build","input":"hi","conversation":"c1"}`,
		"prompt":               `{"model":"build","input":"hi","prompt":{"id":"p1"}}`,
		"store_nonbool":        `{"model":"build","input":"hi","store":"true"}`,
		"store_null":           `{"model":"build","input":"hi","store":null}`,
		"background_true":      `{"model":"build","input":"hi","background":true}`,
		"background_nonbool":   `{"model":"build","input":"hi","background":"false"}`,
		"item_reference":       `{"model":"build","input":[{"type":"item_reference","id":"x"}]}`,
		"item_reference_top":   `{"model":"build","input":"hi","item_reference":null}`,
	} {
		t.Run(name, func(t *testing.T) {
			req, err := ValidateNativeRequest(configured.RequestContext{Protocol: protocol.OpenAIResponses}, []byte(body))
			if err == nil {
				if _, selectedErr := ValidateSelectedRequest(req, responsesPassthroughRoute()); selectedErr == nil {
					t.Fatalf("stateful request admitted: %s", body)
				} else {
					wantSelectedCode(t, selectedErr, CodeUnsupportedFeature)
				}
				return
			}
			wantSelectedCode(t, err, CodeUnsupportedFeature)
		})
	}
}

func TestSelectedResponsesSameProtocolRejectsUnknownInclude(t *testing.T) {
	wantNativeCode(t, configured.RequestContext{Protocol: protocol.OpenAIResponses},
		`{"model":"build","input":"hi","include":["reasoning.summary_text"]}`, CodeUnsupportedFeature)
}

func TestResponsesConversionCandidateIncompatibilityKeepsSafeField(t *testing.T) {
	req := nativeRequest(t, configured.RequestContext{Protocol: protocol.OpenAIResponses},
		`{"model":"build","input":[{"role":"assistant","content":[{"type":"output_text","text":"prior","logprobs":[]}]},{"role":"user","content":"next"}]}`)
	route := responsesPassthroughRoute()
	if _, err := ValidateSelectedRequest(req, route); err != nil {
		t.Fatalf("native replay refused: %v", err)
	}
	route.API = "openai-compatible"
	_, _, err := CandidateSourceCapabilities(req, route)
	var refusal *Error
	if !IsCandidateIncompatible(err) || !errors.As(err, &refusal) || refusal.SafeField() != "input" || !strings.Contains(refusal.SafeReason(), "input") {
		t.Fatalf("conversion refusal lost its typed skip or safe field: %#v", err)
	}
}

// TestResponsesPassthroughNonStreamKeepsUpstreamBytes proves that without a
// response transformation the client receives the upstream body unchanged while
// usage and the answer are still observed.
func TestResponsesPassthroughNonStreamKeepsUpstreamBytes(t *testing.T) {
	upstreamBody := []byte(`{"id":"resp_1","object":"response","created_at":1,"status":"completed","model":"wire-model",` +
		`"output":[{"type":"reasoning","id":"rs_1","summary":[],"encrypted_content":"SYNTHETIC_ENCRYPTED"},` +
		`{"type":"message","id":"msg_1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"matrix Ω"}]}],` +
		`"usage":{"input_tokens":11,"output_tokens":7,"total_tokens":18,"input_tokens_details":{"cached_tokens":3},` +
		`"output_tokens_details":{"reasoning_tokens":2}},"service_tier":"default","metadata":{"k":"v"}}`)
	recorder := httptest.NewRecorder()
	result, err := Relay(context.Background(), recorder, jsonResponse(upstreamBody), RelayOptions{
		RequestID:        testRequestID,
		ProviderID:       "official-responses",
		ExpectedStream:   false,
		ClientProtocol:   protocol.OpenAIResponses,
		UpstreamProtocol: protocol.OpenAIResponses,
	})
	if err != nil || result.TerminalState != TerminalCompleted {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	if !bytes.Equal(recorder.Body.Bytes(), upstreamBody) {
		t.Fatalf("raw response changed:\n got=%s\nwant=%s", recorder.Body.Bytes(), upstreamBody)
	}
	if result.Usage == nil || result.Usage.Usage.PromptTokens == nil || *result.Usage.Usage.PromptTokens != 11 ||
		result.Usage.Usage.OutputTokens == nil || *result.Usage.Usage.OutputTokens != 7 ||
		result.Usage.Usage.ReasoningTokens == nil || *result.Usage.Usage.ReasoningTokens != 2 ||
		result.Usage.Usage.CachedTokens == nil || *result.Usage.Usage.CachedTokens != 3 {
		t.Fatalf("usage=%+v", result.Usage)
	}
	if !result.BusinessSuccess || result.FirstSemanticAt == nil || result.FirstTextAt != nil {
		t.Fatalf("business=%v firstSemantic=%v", result.BusinessSuccess, result.FirstSemanticAt)
	}
}

// TestResponsesPassthroughStreamKeepsUpstreamBytes proves that a stream without
// a response transformation is forwarded byte-for-byte, including the event:
// names and encrypted reasoning payloads.
func TestResponsesPassthroughStreamKeepsUpstreamBytes(t *testing.T) {
	upstreamBody := bytes.Replace(readResponsesStreamFixture(t), []byte(`"input_transformations":[{"id":"rs_prior_stream","action":"removed","reason":"organization_mismatch","type":"reasoning"}],`), nil, 1)
	upstreamBody = bytes.Replace(upstreamBody, []byte(`"usage":{"input_tokens":11,"output_tokens":7,"total_tokens":18}`), []byte(`"usage":{"input_tokens":11,"output_tokens":7,"total_tokens":18,"input_tokens_details":{"cached_tokens":3},"output_tokens_details":{"reasoning_tokens":2}}`), 1)
	upstreamBody = bytes.ReplaceAll(upstreamBody, []byte("\n"), []byte("\r\n"))
	upstreamBody = append([]byte("\r\n: upstream comment\r\n\r\n"), upstreamBody...)
	upstreamBody = append(upstreamBody, []byte(": trailing comment\r\n\r\n")...)
	recorder := httptest.NewRecorder()
	result, err := Relay(context.Background(), recorder, nativeStreamResponse(t, protocol.OpenAIResponses, upstreamBody, false), RelayOptions{
		RequestID:        testRequestID,
		ProviderID:       "official-responses",
		ExpectedStream:   true,
		ClientProtocol:   protocol.OpenAIResponses,
		UpstreamProtocol: protocol.OpenAIResponses,
	})
	if err != nil || result.TerminalState != TerminalCompleted {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	if !bytes.Equal(recorder.Body.Bytes(), upstreamBody) {
		t.Fatalf("raw stream changed:\n got=%s\nwant=%s", recorder.Body.Bytes(), upstreamBody)
	}
	if result.Usage == nil || result.Usage.Usage.PromptTokens == nil || *result.Usage.Usage.PromptTokens != 11 ||
		result.Usage.Usage.OutputTokens == nil || *result.Usage.Usage.OutputTokens != 7 ||
		result.Usage.Usage.CachedTokens == nil || *result.Usage.Usage.CachedTokens != 3 ||
		result.Usage.Usage.ReasoningTokens == nil || *result.Usage.Usage.ReasoningTokens != 2 {
		t.Fatalf("usage=%+v", result.Usage)
	}
	if !result.BusinessSuccess || result.FirstSemanticAt == nil {
		t.Fatalf("business=%v firstSemantic=%v", result.BusinessSuccess, result.FirstSemanticAt)
	}
}

func TestResponsesPassthroughStreamKeepsTransformationDetailsPrivate(t *testing.T) {
	upstreamBody := readResponsesStreamFixture(t)
	// The stream profile also tolerates provider bookkeeping on start frames.
	upstreamBody = bytes.Replace(upstreamBody, []byte(`"access_programs"`), []byte(`"input_\u0074ransformations":[{"detail":"SYNTHETIC_PRIVATE_DETAIL"}],"access_programs"`), 1)
	result, out := responsesRelay(t, upstreamBody, true, 0)
	if len(result.InputTransformations) != 1 || result.InputTransformations[0] != "organization_mismatch" ||
		bytes.Contains(out, []byte("SYNTHETIC_PRIVATE_DETAIL")) || bytes.Contains(out, []byte("rs_prior_stream")) ||
		!bytes.Contains(out, []byte("SYNTHETIC_ENCRYPTED_REASONING_STREAM")) {
		t.Fatalf("private diagnostic not isolated: reasons=%v wire=%s", result.InputTransformations, out)
	}
}

func readResponsesStreamFixture(t *testing.T) []byte {
	t.Helper()
	body, err := os.ReadFile("../../tests/fixtures/wire/openai-responses/stream-response.sse")
	if err != nil {
		t.Fatalf("read Responses stream fixture: %v", err)
	}
	return body
}

// TestResponsesPassthroughStreamRejectsUnsupportedBareCRFraming proves the raw
// relay never forwards a frame whose bare-CR lines the scanner kept together but
// an SSE client would split. Without the gate the injected data event bypasses
// the decoder and its diagnostic sanitizer.
func TestResponsesPassthroughStreamRejectsUnsupportedBareCRFraming(t *testing.T) {
	body := []byte("event: response.created\n" +
		`data: {"type":"response.created","sequence_number":0,"response":{"id":"resp_bare_cr","object":"response","created_at":1,"status":"in_progress","model":"wire-model","output":[]}}` + "\n" +
		": keep\r\rdata: " + `{"type":"response.output_text.delta","sequence_number":1,"item_id":"msg_bare_cr","output_index":0,"content_index":0,"delta":"SYNTHETIC_BARE_CR_PRIVATE"}` + "\n\n")
	w := httptest.NewRecorder()
	result, err := Relay(context.Background(), w, nativeStreamResponse(t, protocol.OpenAIResponses, body, false), RelayOptions{
		RequestID: testRequestID, ProviderID: "test-responses", ExpectedStream: true,
		ClientProtocol: protocol.OpenAIResponses, UpstreamProtocol: protocol.OpenAIResponses,
	})
	if err == nil || result.ErrorCode != CodeUpstreamProtocolMismatch {
		t.Fatalf("bare-CR framing was accepted: result=%+v err=%v", result, err)
	}
	if bytes.Contains(w.Body.Bytes(), []byte("SYNTHETIC_BARE_CR_PRIVATE")) {
		t.Fatalf("unvalidated bare-CR frame reached the client: %s", w.Body.Bytes())
	}
}

func TestResponsesPassthroughStreamRejectsLeadingBOM(t *testing.T) {
	body := append([]byte("\ufeff: synthetic prelude\n\n"), readResponsesStreamFixture(t)...)
	w := httptest.NewRecorder()
	result, err := Relay(context.Background(), w, nativeStreamResponse(t, protocol.OpenAIResponses, body, true), RelayOptions{
		RequestID: testRequestID, ProviderID: "test-responses", ExpectedStream: true,
		ClientProtocol: protocol.OpenAIResponses, UpstreamProtocol: protocol.OpenAIResponses,
	})
	if err == nil || result.ErrorCode != CodeUpstreamProtocolMismatch || bytes.Contains(w.Body.Bytes(), []byte("synthetic prelude")) {
		t.Fatalf("unsupported initial BOM reached the client: result=%+v err=%v", result, err)
	}
}

func TestResponsesPassthroughStreamWithholdsTerminalOnTrailingData(t *testing.T) {
	body := append(readResponsesStreamFixture(t), []byte("event: error\ndata: {\"type\":\"error\",\"message\":\"SYNTHETIC_PRIVATE_ERROR\"}\n\n")...)
	w := httptest.NewRecorder()
	result, err := Relay(context.Background(), w, nativeStreamResponse(t, protocol.OpenAIResponses, body, true), RelayOptions{
		RequestID: testRequestID, ProviderID: "test-responses", ExpectedStream: true,
		ClientProtocol: protocol.OpenAIResponses, UpstreamProtocol: protocol.OpenAIResponses,
	})
	if err == nil || result.ErrorCode != CodeUpstreamProtocolMismatch || result.CommitState != CommitYes ||
		bytes.Contains(w.Body.Bytes(), []byte("event: response.completed")) || bytes.Contains(w.Body.Bytes(), []byte("SYNTHETIC_PRIVATE_ERROR")) {
		t.Fatalf("terminal/error escaped: result=%+v err=%v body=%s", result, err, w.Body.Bytes())
	}
}

// TestResponsesPassthroughStreamRestoresPrivacy proves the raw path is not used
// when a response transformation is required: the privacy restorer still runs
// and its replacement reaches the client.
func TestResponsesPassthroughStreamRestoresPrivacy(t *testing.T) {
	const value = "RESPONSES_PASSTHROUGH_PRIVACY_2c0f"
	fixture := newPrivacyWordFixture(t, value)
	replacement := fixture.replacement[value]
	upstreamBody := bytes.ReplaceAll(readResponsesStreamFixture(t), []byte("Checking the weather."), []byte(replacement))
	cut := len(replacement) / 2
	upstreamBody = bytes.ReplaceAll(upstreamBody, []byte(`"delta":"Checking "`), []byte(`"delta":"`+replacement[:cut]+`"`))
	upstreamBody = bytes.ReplaceAll(upstreamBody, []byte(`"delta":"the weather."`), []byte(`"delta":"`+replacement[cut:]+`"`))
	recorder := httptest.NewRecorder()
	result, err := Relay(context.Background(), recorder, nativeStreamResponse(t, protocol.OpenAIResponses, upstreamBody, false), RelayOptions{
		RequestID:        testRequestID,
		ProviderID:       "official-responses",
		ExpectedStream:   true,
		ClientProtocol:   protocol.OpenAIResponses,
		UpstreamProtocol: protocol.OpenAIResponses,
		PrivacyRestorer:  fixture.restorer,
	})
	if err != nil || result.TerminalState != TerminalCompleted {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	if !bytes.Contains(recorder.Body.Bytes(), []byte(value)) || bytes.Contains(recorder.Body.Bytes(), []byte(replacement)) {
		t.Fatalf("privacy restoration did not run: %s", recorder.Body.Bytes())
	}
}

// TestResponsesPassthroughToolDetectionIgnoresInformationalMembers proves the
// instance tool capability check still runs with a client include member that
// the conversion codec has not yet been taught.
// TestResponsesPassthroughNonStreamKeepsUpstreamBytesWithEmptyRestorer proves a
// privacy restorer that holds no mapping does not force the raw Responses body
// through decode/encode: identifiers and byte shape stay exactly upstream.
func TestResponsesPassthroughNonStreamKeepsUpstreamBytesWithEmptyRestorer(t *testing.T) {
	fixture := newPrivacyWordFixture(t)
	if fixture.restorer.CanRestore() {
		t.Fatal("fixture with no masked value reported restoration potential")
	}
	upstreamBody := []byte(`{"id":"resp_raw_empty","object":"response","created_at":1,"status":"completed","model":"wire-model",` +
		`"output":[{"type":"reasoning","id":"rs_raw_empty","summary":[],"encrypted_content":"SYNTHETIC_ENCRYPTED"},` +
		`{"type":"message","id":"msg_raw_empty","role":"assistant","status":"completed","content":[{"type":"output_text","text":"matrix Ω"}]}],` +
		`"usage":{"input_tokens":11,"output_tokens":7,"total_tokens":18}}`)
	recorder := httptest.NewRecorder()
	result, err := Relay(context.Background(), recorder, jsonResponse(upstreamBody), RelayOptions{
		RequestID:        testRequestID,
		ProviderID:       "official-responses",
		ExpectedStream:   false,
		ClientProtocol:   protocol.OpenAIResponses,
		UpstreamProtocol: protocol.OpenAIResponses,
		PrivacyRestorer:  fixture.restorer,
	})
	if err != nil || result.TerminalState != TerminalCompleted {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	if !bytes.Equal(recorder.Body.Bytes(), upstreamBody) {
		t.Fatalf("empty restorer rebuilt an unchanged body:\n got=%s\nwant=%s", recorder.Body.Bytes(), upstreamBody)
	}
}

// TestResponsesPassthroughStreamKeepsUpstreamBytesWithEmptyRestorer proves the
// same for SSE framing: event names and encrypted payloads are not re-encoded
// merely because a restorer handle exists.
func TestResponsesPassthroughStreamKeepsUpstreamBytesWithEmptyRestorer(t *testing.T) {
	fixture := newPrivacyWordFixture(t)
	upstreamBody := bytes.Replace(readResponsesStreamFixture(t), []byte(`"input_transformations":[{"id":"rs_prior_stream","action":"removed","reason":"organization_mismatch","type":"reasoning"}],`), nil, 1)
	upstreamBody = bytes.Replace(upstreamBody, []byte(`"usage":{"input_tokens":11,"output_tokens":7,"total_tokens":18}`), []byte(`"usage":{"input_tokens":11,"output_tokens":7,"total_tokens":18,"input_tokens_details":{"cached_tokens":3},"output_tokens_details":{"reasoning_tokens":2}}`), 1)
	upstreamBody = bytes.ReplaceAll(upstreamBody, []byte("\n"), []byte("\r\n"))
	upstreamBody = append([]byte("\r\n: upstream comment\r\n\r\n"), upstreamBody...)
	upstreamBody = append(upstreamBody, []byte(": trailing comment\r\n\r\n")...)
	recorder := httptest.NewRecorder()
	result, err := Relay(context.Background(), recorder, nativeStreamResponse(t, protocol.OpenAIResponses, upstreamBody, false), RelayOptions{
		RequestID:        testRequestID,
		ProviderID:       "official-responses",
		ExpectedStream:   true,
		ClientProtocol:   protocol.OpenAIResponses,
		UpstreamProtocol: protocol.OpenAIResponses,
		PrivacyRestorer:  fixture.restorer,
	})
	if err != nil || result.TerminalState != TerminalCompleted {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	if !bytes.Equal(recorder.Body.Bytes(), upstreamBody) {
		t.Fatalf("empty restorer rebuilt an unchanged stream:\n got=%s\nwant=%s", recorder.Body.Bytes(), upstreamBody)
	}
}

func TestResponsesPassthroughToolDetectionIgnoresInformationalMembers(t *testing.T) {
	req := nativeRequest(t, configured.RequestContext{Protocol: protocol.OpenAIResponses}, responsesPassthroughRequest)
	needs, err := requestBodyNeedsToolsWithin(req.Body, protocol.OpenAIResponses, protocol.RequestOptions{}, req.bodyLimits().HardCapLimit())
	if err != nil {
		t.Fatalf("tool detection: %v", err)
	}
	if !needs {
		t.Fatal("tools were not detected")
	}
}

func TestResponsesPassthroughBudgetFreezeIgnoresInformationalMembers(t *testing.T) {
	req := nativeRequest(t, configured.RequestContext{Protocol: protocol.OpenAIResponses}, responsesPassthroughRequest)
	budget, err := FreezeRequestBudget(req, 32000)
	if err != nil {
		t.Fatalf("freeze budget: %v", err)
	}
	if budget.Output != 4321 {
		t.Fatalf("budget=%d want 4321", budget.Output)
	}
}

// TestResponsesAuditBodyKeepsRawValuesAndBoundsCopy proves the capability
// projection neither HTML-escapes client values nor builds a copy before the
// admitted size bound applies.
func TestResponsesAuditBodyKeepsRawValuesAndBoundsCopy(t *testing.T) {
	body := []byte(`{"model":"m","input":[{"type":"message","role":"assistant","content":[` +
		`{"type":"output_text","text":"a < b & c > d","logprobs":[]}]}],` +
		`"include":["reasoning.encrypted_content"]}`)
	out, err := responsesAuditBody(body, int64(len(body))+64)
	if err != nil {
		t.Fatalf("audit body: %v", err)
	}
	if !bytes.Contains(out, []byte(`"text":"a < b & c > d"`)) {
		t.Fatalf("raw value was rewritten: %s", out)
	}
	if bytes.Contains(out, []byte(`\u003c`)) || bytes.Contains(out, []byte(`\u0026`)) || bytes.Contains(out, []byte(`\u003e`)) {
		t.Fatalf("audit body HTML-escaped raw values: %s", out)
	}
	if bytes.Contains(out, []byte(`"include"`)) || bytes.Contains(out, []byte(`"logprobs"`)) {
		t.Fatalf("audit body kept an omitted member: %s", out)
	}
	if int64(len(out)) > int64(len(body))+64 {
		t.Fatalf("audit copy grew beyond its bound: body=%d out=%d", len(body), len(out))
	}

	if _, err := responsesAuditBody(body, int64(len(body))-1); err != nil {
		var ge *Error
		if !errors.As(err, &ge) || ge.Code != CodeBodyTooLarge {
			t.Fatalf("oversize audit body err=%v", err)
		}
	} else {
		t.Fatal("oversize audit body was built")
	}
}

func TestResponsesAuditBodyBoundsEscapedKeys(t *testing.T) {
	for _, body := range []string{
		`{"input":"hi","` + strings.Repeat("\u2028", 64) + `":0}`,
		`{"input":[{"role":"assistant","content":[{"type":"output_text","text":"hi","logprobs":[],"` + strings.Repeat("\u2029", 64) + `":0}]}]}`,
	} {
		out, err := responsesAuditBody([]byte(body), int64(len(body)))
		if err != nil {
			wantSelectedCode(t, err, CodeBodyTooLarge)
		} else if len(out) > len(body) {
			t.Fatalf("projection expanded %d-byte input to %d bytes", len(body), len(out))
		}
	}
}
