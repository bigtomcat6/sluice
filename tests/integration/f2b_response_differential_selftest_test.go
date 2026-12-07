package integration

// Always-run self-tests for the F2b response differential comparator. These do
// not launch a Core or require the Rust candidate. They prove the comparator
// catches every class the opt-in harness reports, including deliberate
// test-side mismatches and each fail-closed gate. The opt-in baseline-vs-
// baseline run exercises the two-process fixture path separately.

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"sluice/internal/protocol"
)

func TestF2bResponseDifferentialComparatorSelfTest(t *testing.T) {
	c := f2bResponseCase{
		id:       "response-synthetic-comparator",
		kind:     "response",
		upstream: protocol.OpenAIChat,
		client:   protocol.OpenAIChat,
		// The upstream carries call_a, so a candidate that renames or drops it
		// must not be normalized as a newly generated identity.
		upstreamBody: []byte(`{"id":"chatcmpl-up","choices":[{"message":{"tool_calls":[{"id":"call_a"}]}}]}`),
	}
	baseline := f2bHTTPOutcome{
		status:      http.StatusOK,
		contentType: "application/json",
		body: []byte(`{
			"id":"chatcmpl-0123456789abcdef01234567",
			"object":"chat.completion",
			"created":100,
			"model":"wire-large",
			"choices":[{"index":0,"message":{"role":"assistant","content":"hello","tool_calls":[
				{"id":"call_a","type":"function","function":{"name":"look","arguments":"{\"x\": 1}"}}
			]},"finish_reason":"stop"}],
			"usage":{"prompt_tokens":3,"completion_tokens":4}
		}`),
		sends:    1,
		sendPath: "/v1/chat/completions",
	}
	candidate := baseline
	candidate.body = []byte(`{
		"usage":{"prompt_tokens":3.0,"completion_tokens":4},
		"model":"wire-large",
		"created":999,
		"choices":[{"finish_reason":"stop","message":{"tool_calls":[
			{"function":{"arguments":"{\"x\": 1}","name":"look"},"type":"function","id":"call_a"}
		],"content":"hello","role":"assistant"},"index":0}],
		"object":"chat.completion",
		"id":"chatcmpl-fedcba9876543210fedcba98"
	}`)

	if diffs := f2bCompareHTTPOutcomes(t, &c, baseline, candidate); len(diffs) != 0 {
		t.Fatalf("generated IDs, clock, member order and lossless numbers must compare equal:\n%s", strings.Join(diffs, "\n"))
	}

	textChanged := candidate
	textChanged.body = []byte(strings.Replace(string(candidate.body), `"content":"hello"`, `"content":"hellO"`, 1))
	if diffs := f2bCompareHTTPOutcomes(t, &c, baseline, textChanged); len(diffs) == 0 {
		t.Fatal("a changed response text was not detected")
	} else if !strings.Contains(strings.Join(diffs, "\n"), "body differs") {
		t.Fatalf("text mismatch was not reported as a body difference:\n%s", strings.Join(diffs, "\n"))
	}

	toolIDChanged := candidate
	toolIDChanged.body = []byte(strings.Replace(string(candidate.body), `"id":"call_a"`, `"id":"call_b"`, 1))
	if diffs := f2bCompareHTTPOutcomes(t, &c, baseline, toolIDChanged); len(diffs) == 0 {
		t.Fatal("a changed upstream tool-call ID was normalized away")
	}

	argumentsChanged := candidate
	argumentsChanged.body = []byte(strings.Replace(string(candidate.body), `"arguments":"{\"x\": 1}"`, `"arguments":"{\"x\":1}"`, 1))
	if diffs := f2bCompareHTTPOutcomes(t, &c, baseline, argumentsChanged); len(diffs) == 0 {
		t.Fatal("tool-call argument bytes changed but the difference was normalized away")
	}

	statusChanged := candidate
	statusChanged.status = http.StatusBadGateway
	if diffs := f2bCompareHTTPOutcomes(t, &c, baseline, statusChanged); len(diffs) == 0 {
		t.Fatal("a changed client status was not detected")
	}

	contentTypeChanged := candidate
	contentTypeChanged.contentType = "text/event-stream"
	if diffs := f2bCompareHTTPOutcomes(t, &c, baseline, contentTypeChanged); len(diffs) == 0 {
		t.Fatal("a changed client Content-Type was not detected")
	}

	readFailed := candidate
	readFailed.readErr = errF2bSyntheticRead
	if diffs := f2bCompareHTTPOutcomes(t, &c, baseline, readFailed); len(diffs) == 0 {
		t.Fatal("a changed client read outcome was not detected")
	}

	sendChanged := candidate
	sendChanged.sends = 2
	if diffs := f2bCompareHTTPOutcomes(t, &c, baseline, sendChanged); len(diffs) == 0 {
		t.Fatal("a changed upstream send count was not detected")
	}
}

func TestF2bResponseDifferentialComparatorJSONTypes(t *testing.T) {
	c := f2bResponseCase{id: "response-synthetic-json", kind: "response", client: protocol.OpenAIChat, stream: false}
	base := f2bHTTPOutcome{status: http.StatusOK, contentType: "application/json", body: []byte(`{"a":1,"b":true,"c":null,"d":[1,2],"e":{"x":"y"}}`), sends: 1, sendPath: "/v1/chat/completions"}
	for _, tc := range []struct {
		name  string
		body  string
		equal bool
	}{
		{"same", `{"e":{"x":"y"},"d":[1,2],"c":null,"b":true,"a":1}`, true},
		{"lossless number", `{"a":1.0,"b":true,"c":null,"d":[1,2],"e":{"x":"y"}}`, true},
		{"different number", `{"a":1.0000000000000001,"b":true,"c":null,"d":[1,2],"e":{"x":"y"}}`, false},
		{"type", `{"a":"1","b":true,"c":null,"d":[1,2],"e":{"x":"y"}}`, false},
		{"array order", `{"a":1,"b":true,"c":null,"d":[2,1],"e":{"x":"y"}}`, false},
		{"missing member", `{"a":1,"b":true,"d":[1,2],"e":{"x":"y"}}`, false},
		{"extra member", `{"a":1,"b":true,"c":null,"d":[1,2],"e":{"x":"y"},"f":0}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			other := base
			other.body = []byte(tc.body)
			diffs := f2bCompareHTTPOutcomes(t, &c, base, other)
			if tc.equal && len(diffs) != 0 {
				t.Fatalf("exact-equal JSON reported a difference:\n%s", strings.Join(diffs, "\n"))
			}
			if !tc.equal && len(diffs) == 0 {
				t.Fatal("JSON difference was not detected")
			}
		})
	}
}

func TestF2bResponseDifferentialComparatorGeneratedScope(t *testing.T) {
	c := f2bResponseCase{id: "response-synthetic-scope", kind: "response", client: protocol.OpenAIChat}
	base := f2bHTTPOutcome{
		status:      http.StatusOK,
		contentType: "application/json",
		body: []byte(`{"id":"chatcmpl-0123456789abcdef01234567","object":"chat.completion","created":1,"model":"wire-large",
			"choices":[{"index":0,"message":{"role":"assistant","content":"hi","annotations":[
				{"type":"url_citation","id":"cite_a","created":7}
			]},"finish_reason":"stop"}]}`),
		sends:    1,
		sendPath: "/v1/chat/completions",
	}
	candidate := base
	candidate.body = []byte(`{"id":"chatcmpl-fedcba9876543210fedcba98","object":"chat.completion","created":999,"model":"wire-large",
		"choices":[{"index":0,"message":{"role":"assistant","content":"hi","annotations":[
			{"type":"url_citation","id":"cite_a","created":7}
		]},"finish_reason":"stop"}]}`)
	if diffs := f2bCompareHTTPOutcomes(t, &c, base, candidate); len(diffs) != 0 {
		t.Fatalf("envelope generated IDs and clock must compare equal:\n%s", strings.Join(diffs, "\n"))
	}

	nestedID := candidate
	nestedID.body = []byte(strings.Replace(string(candidate.body), `"id":"cite_a"`, `"id":"cite_b"`, 1))
	if diffs := f2bCompareHTTPOutcomes(t, &c, base, nestedID); len(diffs) == 0 {
		t.Fatal("an ID nested in payload JSON was normalized away")
	}
	nestedClock := candidate
	nestedClock.body = []byte(strings.Replace(string(candidate.body), `"created":7`, `"created":8`, 1))
	if diffs := f2bCompareHTTPOutcomes(t, &c, base, nestedClock); len(diffs) == 0 {
		t.Fatal("a clock-shaped field nested in payload JSON was normalized away")
	}
}

func TestF2bChatGeneratedNormalizationRejectsLookalikes(t *testing.T) {
	c := f2bResponseCase{kind: "response", client: protocol.OpenAIChat,
		upstreamBody: []byte(`{"id":"chatcmpl-0123456789abcdef01234567"}`)}
	for _, tc := range []struct{ name, left, right string }{
		{"non Chat ID", `{"id":"relay-a"}`, `{"id":"relay-b"}`},
		{"invalid Chat suffix", `{"id":"chatcmpl-0123456789abcdef01234567"}`, `{"id":"chatcmpl-0123456789abcdef0123456g"}`},
		{"supplied Chat ID", `{"id":"chatcmpl-0123456789abcdef01234567"}`, `{"id":"chatcmpl-fedcba9876543210fedcba98"}`},
		{"normalization placeholder", `{"id":"chatcmpl-fedcba9876543210fedcba98"}`, `{"id":"<generated:1>"}`},
		{"fractional clocks", `{"created":1.25}`, `{"created":1.5}`},
		{"string clocks", `{"created":"1"}`, `{"created":"2"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if diff := f2bCompareJSONBody(t, &c, []byte(tc.left), []byte(tc.right), f2bUpstreamIDs(&c)); diff == "" {
				t.Fatal("changed supplied or invalid envelope value was normalized away")
			}
		})
	}
}

func TestF2bSuccessfulConversionNeedsOutput(t *testing.T) {
	for _, tc := range []struct {
		name   string
		stream bool
		status int
		body   string
	}{
		{"error status", false, http.StatusBadGateway, `{"error":{}}`},
		{"empty body", false, http.StatusOK, ""},
		{"invalid JSON", false, http.StatusOK, "not JSON"},
		{"terminal only", true, http.StatusOK, "data: [DONE]\n\n"},
		{"missing terminal", true, http.StatusOK, "data: {\"choices\":[]}\n\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := f2bResponseCase{kind: "response", client: protocol.OpenAIChat, stream: tc.stream}
			out := f2bHTTPOutcome{status: tc.status, body: []byte(tc.body), sends: 1, terminal: f2bClientTerminal(c.client, []byte(tc.body))}
			if diffs := f2bCompareHTTPOutcomes(t, &c, out, out); len(diffs) == 0 {
				t.Fatal("identical unsuccessful output counted as conversion")
			}
		})
	}
}

func TestF2bResponseDifferentialGeneratedIdentityShapes(t *testing.T) {
	normalizer := newF2bVolatileNormalizer()
	for _, value := range []string{"msg_cross", "resp_abc", "fc_0", "rs_0", "0123456789abcdef01234567"} {
		got := normalizer.generatedEnvelopeID(exactJSONValue{kind: exactJSONString, text: value}, nil)
		if got.kind != exactJSONString || got.text == value {
			t.Fatalf("non-empty envelope identity %q was not normalized: %+v", value, got)
		}
	}
	if got := normalizer.generatedEnvelopeID(exactJSONValue{kind: exactJSONString, text: ""}, nil); got.text != "" {
		t.Fatalf("empty envelope identity was normalized: %+v", got)
	}
	if got := normalizer.generatedEnvelopeID(exactJSONValue{kind: exactJSONNumber, number: exactNumber{digits: "1"}}, nil); got.kind != exactJSONNumber {
		t.Fatalf("non-string envelope identity was normalized: %+v", got)
	}

	for _, value := range []string{"call_0", "call_0123456789abcdef01234567", "call_cross_0", "call_0123456789abcdef01234567_2"} {
		if !f2bGeneratedToolIDShape(value) {
			t.Fatalf("generated tool identity %q was not recognized", value)
		}
	}
	for _, value := range []string{"call_a", "call_x_", "call_1x", "resp_up"} {
		if f2bGeneratedToolIDShape(value) {
			t.Fatalf("payload-shaped identity %q was treated as a generated tool identity", value)
		}
	}
}

func TestF2bResponseDifferentialComparatorStreams(t *testing.T) {
	c := f2bResponseCase{id: "response-synthetic-stream", kind: "response", client: protocol.OpenAIChat, stream: true}
	base := f2bHTTPOutcome{
		status:      http.StatusOK,
		contentType: "text/event-stream",
		body: []byte("data: {\"id\":\"chatcmpl-0123456789abcdef01234567\",\"created\":1,\"choices\":[{\"index\":0,\"delta\":{\"content\":\"he\"},\"finish_reason\":null}]}\n\n" +
			"data: {\"id\":\"chatcmpl-0123456789abcdef01234567\",\"created\":1,\"choices\":[{\"index\":0,\"delta\":{\"content\":\"llo\"},\"finish_reason\":null}]}\n\n" +
			"data: [DONE]\n\n"),
		sends: 1, sendPath: "/v1/chat/completions", terminal: true, frames: 3,
	}
	candidate := base
	candidate.body = []byte("data: {\"choices\":[{\"delta\":{\"content\":\"he\"},\"finish_reason\":null,\"index\":0}],\"created\":77,\"id\":\"chatcmpl-fedcba9876543210fedcba98\"}\n\n" +
		"data: {\"choices\":[{\"delta\":{\"content\":\"llo\"},\"finish_reason\":null,\"index\":0}],\"created\":77,\"id\":\"chatcmpl-fedcba9876543210fedcba98\"}\n\n" +
		"data: [DONE]\n\n")
	if diffs := f2bCompareHTTPOutcomes(t, &c, base, candidate); len(diffs) != 0 {
		t.Fatalf("generated stream IDs and JSON member order must compare equal:\n%s", strings.Join(diffs, "\n"))
	}

	missingTerminal := candidate
	missingTerminal.body = []byte(strings.Replace(string(candidate.body), "data: [DONE]\n\n", "", 1))
	missingTerminal.terminal = false
	missingTerminal.frames = 2
	if diffs := f2bCompareHTTPOutcomes(t, &c, base, missingTerminal); len(diffs) == 0 {
		t.Fatal("a missing success terminal was not detected")
	}

	changedText := candidate
	changedText.body = []byte(strings.Replace(string(candidate.body), `"llo"`, `"LLO"`, 1))
	if diffs := f2bCompareHTTPOutcomes(t, &c, base, changedText); len(diffs) == 0 {
		t.Fatal("a changed stream text was not detected")
	}

	reordered := candidate
	reordered.body = []byte("data: {\"id\":\"chatcmpl-fedcba9876543210fedcba98\",\"created\":77,\"choices\":[{\"index\":0,\"delta\":{\"content\":\"llo\"},\"finish_reason\":null}]}\n\n" +
		"data: {\"id\":\"chatcmpl-fedcba9876543210fedcba98\",\"created\":77,\"choices\":[{\"index\":0,\"delta\":{\"content\":\"he\"},\"finish_reason\":null}]}\n\n" +
		"data: [DONE]\n\n")
	if diffs := f2bCompareHTTPOutcomes(t, &c, base, reordered); len(diffs) == 0 {
		t.Fatal("a reordered stream was not detected")
	}

	extraFrame := candidate
	extraFrame.body = []byte(string(candidate.body) + "data: {\"id\":\"chatcmpl-fedcba9876543210fedcba98\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"!\"},\"finish_reason\":null}]}\n\n")
	extraFrame.frames = 4
	if diffs := f2bCompareHTTPOutcomes(t, &c, base, extraFrame); len(diffs) == 0 {
		t.Fatal("an extra stream frame was not detected")
	}
}

func TestF2bResponseDifferentialComparatorCrossFrameIDs(t *testing.T) {
	base := []byte("data: {\"id\":\"chatcmpl-0123456789abcdef01234567\",\"created\":1,\"choices\":[]}\n\n" +
		"data: {\"id\":\"chatcmpl-0123456789abcdef01234567\",\"created\":1,\"choices\":[]}\n\n" +
		"data: [DONE]\n\n")
	other := []byte("data: {\"id\":\"chatcmpl-fedcba9876543210fedcba98\",\"created\":2,\"choices\":[]}\n\n" +
		"data: {\"id\":\"chatcmpl-fedcba9876543210fedcba98\",\"created\":2,\"choices\":[]}\n\n" +
		"data: [DONE]\n\n")
	if diffs := f2bCompareClientStreams(t, protocol.OpenAIChat, base, other, nil); len(diffs) != 0 {
		t.Fatalf("consistent generated IDs across frames must compare equal:\n%s", strings.Join(diffs, "\n"))
	}

	inconsistent := []byte("data: {\"id\":\"chatcmpl-fedcba9876543210fedcba98\",\"created\":2,\"choices\":[]}\n\n" +
		"data: {\"id\":\"chatcmpl-aaaaaaaaaaaaaaaaaaaaaaaa\",\"created\":2,\"choices\":[]}\n\n" +
		"data: [DONE]\n\n")
	if diffs := f2bCompareClientStreams(t, protocol.OpenAIChat, base, inconsistent, nil); len(diffs) == 0 {
		t.Fatal("an inconsistent cross-frame generated identity was normalized away")
	}

	responsesBase := []byte("event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"item_id\":\"msg_a\",\"delta\":\"x\"}\n\n" +
		"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_a\",\"created_at\":1,\"output\":[{\"type\":\"message\",\"id\":\"msg_a\"}]}}\n\n")
	responsesOther := []byte("event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"item_id\":\"msg_b\",\"delta\":\"x\"}\n\n" +
		"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_b\",\"created_at\":2,\"output\":[{\"type\":\"message\",\"id\":\"msg_b\"}]}}\n\n")
	if diffs := f2bCompareClientStreams(t, protocol.OpenAIResponses, responsesBase, responsesOther, nil); len(diffs) != 0 {
		t.Fatalf("consistent Responses item references must compare equal:\n%s", strings.Join(diffs, "\n"))
	}
	responsesBroken := []byte("event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"item_id\":\"msg_b\",\"delta\":\"x\"}\n\n" +
		"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_b\",\"created_at\":2,\"output\":[{\"type\":\"message\",\"id\":\"msg_c\"}]}}\n\n")
	if diffs := f2bCompareClientStreams(t, protocol.OpenAIResponses, responsesBase, responsesBroken, nil); len(diffs) == 0 {
		t.Fatal("a broken cross-frame item reference was normalized away")
	}
}

func TestF2bResponseDifferentialComparatorRawResponses(t *testing.T) {
	c := f2bResponseCase{id: "response-synthetic-raw", kind: "response", upstream: protocol.OpenAIResponses, client: protocol.OpenAIResponses, stream: true}
	if c.rustResponseRequired() {
		t.Fatal("same-protocol Responses passthrough must be the labeled Go exception")
	}
	base := f2bHTTPOutcome{
		status:      http.StatusOK,
		contentType: "text/event-stream",
		body:        []byte("event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_a\",\"created_at\":1,\"output\":[]}}\n\n"),
		sends:       1,
		sendPath:    "/v1/responses",
		terminal:    true,
		frames:      1,
	}
	other := base
	other.body = []byte("event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_b\",\"created_at\":2,\"output\":[]}}\n\n")
	if diffs := f2bCompareHTTPOutcomes(t, &c, base, other); len(diffs) == 0 {
		t.Fatal("raw Responses passthrough bytes must stay exact, including generated-looking fields")
	}
}

func TestF2bResponseDifferentialComparatorEmbeddedError(t *testing.T) {
	c := f2bResponseCase{id: "error-synthetic-embedded", kind: "error", client: protocol.OpenAIChat, stream: false}
	base := f2bHTTPOutcome{
		status:      http.StatusBadGateway,
		contentType: "application/json",
		body:        []byte(`{"error":{"code":"upstream_failed","message":"synthetic upstream failure"},"request_id":"00000000000000000000000000000001"}`),
		sends:       1,
		sendPath:    "/v1/chat/completions",
	}
	otherID := base
	otherID.body = []byte(`{"request_id":"00000000000000000000000000000002","error":{"message":"synthetic upstream failure","code":"upstream_failed"}}`)
	if diffs := f2bCompareHTTPOutcomes(t, &c, base, otherID); len(diffs) != 0 {
		t.Fatalf("generated request IDs and member order must compare equal:\n%s", strings.Join(diffs, "\n"))
	}

	changedCode := otherID
	changedCode.body = []byte(`{"request_id":"00000000000000000000000000000002","error":{"message":"synthetic upstream failure","code":"invalid_request"}}`)
	if diffs := f2bCompareHTTPOutcomes(t, &c, base, changedCode); len(diffs) == 0 {
		t.Fatal("a changed public error code was not detected")
	}

	nestedBase := base
	nestedBase.body = []byte(`{"request_id":"00000000000000000000000000000001","error":{"message":"synthetic upstream failure","code":"upstream_failed","details":{"request_id":"00000000000000000000000000000003"}}}`)
	nestedRequestID := nestedBase
	nestedRequestID.body = []byte(`{"request_id":"00000000000000000000000000000002","error":{"message":"synthetic upstream failure","code":"upstream_failed","details":{"request_id":"00000000000000000000000000000004"}}}`)
	if diffs := f2bCompareHTTPOutcomes(t, &c, nestedBase, nestedRequestID); len(diffs) == 0 {
		t.Fatal("a request-shaped ID outside the documented error envelope paths was normalized away")
	}
}

func TestF2bResponseDifferentialRequestAndReadFailures(t *testing.T) {
	c := f2bResponseCase{id: "response-synthetic-request", kind: "response", client: protocol.OpenAIChat}
	base := f2bHTTPOutcome{
		status:      http.StatusOK,
		contentType: "application/json",
		body:        []byte(`{"ok":true}`),
		sends:       1,
		sendPath:    "/v1/chat/completions",
	}

	failed := base
	failed.status = 0
	failed.contentType = ""
	failed.body = nil
	failed.sends = 0
	failed.requestErr = errors.New("synthetic connect failure")
	diffs := f2bCompareHTTPOutcomes(t, &c, failed, failed)
	got := strings.Join(diffs, "\n")
	if !strings.Contains(got, "request failed on both sides") || !strings.Contains(got, "want exactly one fake upstream call") {
		t.Fatalf("equal connection failures and zero sends were accepted as parity:\n%s", got)
	}

	noSend := base
	noSend.sends = 0
	if diffs := f2bCompareHTTPOutcomes(t, &c, noSend, noSend); len(diffs) == 0 || !strings.Contains(strings.Join(diffs, "\n"), "want exactly one fake upstream call") {
		t.Fatalf("equal zero-send outcomes were accepted as parity:\n%s", strings.Join(diffs, "\n"))
	}

	readFailed := base
	readFailed.readErr = errF2bSyntheticRead
	if diffs := f2bCompareHTTPOutcomes(t, &c, readFailed, readFailed); len(diffs) == 0 {
		t.Fatal("a read failure was accepted without fixture allow_read_error permission")
	}
	c.allowReadError = true
	if diffs := f2bCompareHTTPOutcomes(t, &c, readFailed, readFailed); len(diffs) != 0 {
		t.Fatalf("fixture-authorized equal read failure reported a difference:\n%s", strings.Join(diffs, "\n"))
	}
	oneReadFailed := readFailed
	oneReadFailed.readErr = nil
	if diffs := f2bCompareHTTPOutcomes(t, &c, readFailed, oneReadFailed); len(diffs) == 0 {
		t.Fatal("a one-sided read failure under allow_read_error was accepted")
	}
}

func TestF2bResponseDifferentialEvidenceContract(t *testing.T) {
	c := f2bResponseCase{
		id:       "response-synthetic-evidence",
		kind:     "response",
		upstream: protocol.OpenAIChat,
		client:   protocol.AnthropicMessages,
		stream:   false,
	}
	nonce := "run:case:whole"
	valid := f2bEvidenceRecord{
		Version:   f2bEvidenceVersion,
		Nonce:     nonce,
		Operation: f2bOperationResponseDecode,
		Upstream:  string(c.upstream),
		Client:    string(c.client),
		Stream:    c.stream,
	}
	raw, err := json.Marshal(valid)
	if err != nil {
		t.Fatal(err)
	}
	records, err := f2bParseEvidence(raw)
	if err != nil {
		t.Fatalf("parse valid evidence: %v", err)
	}
	embedded := c
	embedded.kind, embedded.upstreamStatus = "error", http.StatusOK
	if err := f2bValidateEvidence(records, &embedded, nonce, false); err != nil {
		t.Fatalf("decode-only evidence for an embedded error rejected: %v", err)
	}
	encode := valid
	encode.Operation = f2bOperationResponseEncode
	encodeRaw, err := json.Marshal(encode)
	if err != nil {
		t.Fatal(err)
	}
	pair := append(append(append(append([]byte{}, raw...), '\n'), encodeRaw...), '\n')
	parsedPair, err := f2bParseEvidence(pair)
	if err != nil {
		t.Fatalf("parse decode/encode evidence: %v", err)
	}
	if err := f2bValidateEvidence(parsedPair, &c, nonce, false); err != nil {
		t.Fatalf("decode/encode evidence rejected: %v", err)
	}
	for _, record := range parsedPair {
		if err := f2bValidateEvidence([]f2bEvidenceRecord{record}, &c, nonce, false); err == nil {
			t.Errorf("a successful response accepted %s alone", record.Operation)
		}
	}
	streamCase := c
	streamCase.stream = true
	streamEvidence := func(operations ...string) []f2bEvidenceRecord {
		var records []f2bEvidenceRecord
		for _, operation := range operations {
			record := valid
			record.Stream, record.Operation = true, operation
			records = append(records, record)
		}
		return records
	}
	for _, operations := range [][]string{
		{"stream-events-made-up"}, {"stream-events-decode"}, {"stream-events-encode"},
		{"stream-events-decode", "stream-events-made-up"}, {"stream-events"},
	} {
		if err := f2bValidateEvidence(streamEvidence(operations...), &streamCase, nonce, false); err == nil {
			t.Errorf("a successful stream accepted %v", operations)
		}
	}
	if err := f2bValidateEvidence(streamEvidence("stream-events-decode", "stream-events-encode"), &streamCase, nonce, true); err != nil {
		t.Fatalf("stream decode/encode evidence rejected: %v", err)
	}
	streamError := embedded
	streamError.stream = true
	if err := f2bValidateEvidence(streamEvidence("stream-events-decode"), &streamError, nonce, false); err != nil {
		t.Fatalf("decode-only evidence for a stream error without output rejected: %v", err)
	}
	if err := f2bValidateEvidence(streamEvidence("stream-events-decode"), &streamError, nonce, true); err == nil {
		t.Fatal("committed stream prefix counted without encode evidence")
	}

	for _, tc := range []struct {
		name   string
		mutate func(*f2bEvidenceRecord)
	}{
		{"version", func(r *f2bEvidenceRecord) { r.Version++ }},
		{"nonce", func(r *f2bEvidenceRecord) { r.Nonce = "other" }},
		{"operation", func(r *f2bEvidenceRecord) { r.Operation = f2bOperationStreamDecode }},
		{"upstream", func(r *f2bEvidenceRecord) { r.Upstream = string(protocol.Gemini) }},
		{"client", func(r *f2bEvidenceRecord) { r.Client = string(protocol.OpenAIChat) }},
		{"stream", func(r *f2bEvidenceRecord) { r.Stream = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			record := valid
			tc.mutate(&record)
			blob, err := json.Marshal(record)
			if err != nil {
				t.Fatal(err)
			}
			parsed, err := f2bParseEvidence(blob)
			if err != nil {
				t.Fatalf("parse mutated evidence: %v", err)
			}
			if err := f2bValidateEvidence(parsed, &embedded, nonce, false); err == nil {
				t.Fatal("invalid evidence was accepted")
			}
		})
	}
	duplicate := append(append(append([]byte{}, raw...), '\n'), raw...)
	parsed, err := f2bParseEvidence(duplicate)
	if err != nil {
		t.Fatalf("parse duplicate evidence: %v", err)
	}
	if err := f2bValidateEvidence(parsed, &embedded, nonce, false); err == nil {
		t.Fatal("duplicate evidence records were accepted")
	}
	if _, err := f2bParseEvidence([]byte(`{"version":1,"nonce":"n","operation":"response-events","upstream":"openai-chat","client":"anthropic-messages","stream":false,"extra":true}`)); err == nil {
		t.Fatal("unknown evidence fields were accepted")
	}

	rawResponses := f2bResponseCase{kind: "response", upstream: protocol.OpenAIResponses, client: protocol.OpenAIResponses, stream: true}
	if rawResponses.rustResponseRequired() {
		t.Fatal("raw Responses passthrough evidence classification is wrong")
	}
	if !streamCase.evidenceOperationAllowed("stream-events-decode") || streamCase.evidenceOperationAllowed(f2bOperationResponseDecode) {
		t.Fatal("stream evidence operation classification is wrong")
	}
	responsesError := f2bResponseCase{kind: "error", upstream: protocol.OpenAIResponses, client: protocol.OpenAIResponses, upstreamStatus: http.StatusUnauthorized}
	if responsesError.rustResponseRequired() || !responsesError.httpErrorClassificationOnly() {
		t.Fatal("a non-2xx HTTP error must stay outside the Rust response operation")
	}
	acceptedError := embedded
	acceptedError.upstreamStatus = http.StatusAccepted
	if !acceptedError.rustResponseRequired() || acceptedError.httpErrorClassificationOnly() {
		t.Fatal("an embedded error in another 2xx reply must still exercise the response codec")
	}
	responses200 := f2bResponseCase{kind: "error", upstream: protocol.OpenAIResponses, client: protocol.OpenAIResponses, upstreamStatus: http.StatusOK}
	if !responses200.rawResponsesPassthrough() || responses200.rustResponseRequired() {
		t.Fatal("a same-protocol Responses 200 stream error must use the raw passthrough exception")
	}
	if !embedded.rustResponseRequired() {
		t.Fatal("a 200 embedded error must require response-operation evidence")
	}
}

func TestF2bResponseDifferentialFilteredSubtests(t *testing.T) {
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	candidate := filepath.Join(t.TempDir(), "unselected-core")
	if err := os.WriteFile(candidate, []byte("no selected subtest should start this file"), 0700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), bin, "-test.timeout=10s", "-test.v", "-test.run=^TestF2bResponseDifferential$/^no-such-scenario$")
	cmd.Env = []string{f2bGoCoreEnv + "=" + bin, f2bRustCoreEnv + "=" + candidate}
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "--- SKIP: TestF2bResponseDifferential") || !strings.Contains(string(out), "0/") {
		t.Fatalf("zero executed subtests must be skipped, not counted as parity: %v\n%s", err, out)
	}
}

func TestF2bResponseDifferentialEvidenceFile(t *testing.T) {
	c := f2bResponseCase{
		id:       "response-synthetic-evidence-file",
		kind:     "error",
		upstream: protocol.OpenAIChat,
		client:   protocol.AnthropicMessages,
	}
	nonce := "run:case:whole"
	record := f2bEvidenceRecord{
		Version:   f2bEvidenceVersion,
		Nonce:     nonce,
		Operation: f2bOperationResponseDecode,
		Upstream:  string(c.upstream),
		Client:    string(c.client),
		Stream:    c.stream,
	}
	raw, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "evidence.jsonl")
	if err := os.WriteFile(path, append(raw, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	process := &f2bCoreProcess{label: "candidate", evidenceFile: path}
	process.requireEvidence(t, &c, nonce, false)

	empty := filepath.Join(dir, "empty.jsonl")
	if err := os.WriteFile(empty, nil, 0600); err != nil {
		t.Fatal(err)
	}
	process = &f2bCoreProcess{label: "candidate", evidenceFile: empty}
	process.rejectEvidence(t)
}

func TestF2bResponseDifferentialCaseFilterSmoke(t *testing.T) {
	cases := []f2bResponseCase{{id: "a"}, {id: "b"}, {id: "c"}}
	t.Setenv(f2bCaseFilterEnv, "a, c")
	selected, smoke := f2bFilterCases(t, cases)
	if !smoke || len(selected) != 2 || selected[0].id != "a" || selected[1].id != "c" {
		t.Fatalf("exact-ID subset selection=%v smoke=%t", selected, smoke)
	}
	t.Setenv(f2bCaseFilterEnv, "")
	all, smoke := f2bFilterCases(t, cases)
	if smoke || len(all) != len(cases) {
		t.Fatalf("untargeted selection smoke=%t cases=%d want %d", smoke, len(all), len(cases))
	}
}

func TestF2bResponseDifferentialSameArtifactSHA(t *testing.T) {
	root := t.TempDir()
	original := filepath.Join(root, "core")
	if err := os.WriteFile(original, []byte("synthetic-core-bytes"), 0700); err != nil {
		t.Fatal(err)
	}
	copied := filepath.Join(root, "core-copy")
	raw, err := os.ReadFile(original)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(copied, raw, 0700); err != nil {
		t.Fatal(err)
	}
	if f2bFileSHA(t, original) != f2bFileSHA(t, copied) {
		t.Fatal("a copied artifact must be detected as the same SHA-256 and remain self-parity only")
	}
	if err := os.WriteFile(copied, append(raw, 0), 0700); err != nil {
		t.Fatal(err)
	}
	if f2bFileSHA(t, original) == f2bFileSHA(t, copied) {
		t.Fatal("a changed artifact must not be treated as self-parity")
	}
}

func TestF2bResponseDifferentialChildEnvironment(t *testing.T) {
	t.Setenv("HOME", "/synthetic-real-home")
	t.Setenv("SLUICE_F2B_LEAK_PROBE", "must-not-reach-child")
	root := t.TempDir()
	evidence := filepath.Join(root, "evidence.jsonl")
	env := f2bChildEnv(t, root, evidence)
	values := map[string]string{}
	for _, entry := range env {
		name, value, ok := strings.Cut(entry, "=")
		if !ok {
			t.Fatalf("malformed environment entry %q", entry)
		}
		values[name] = value
	}
	if values["HOME"] != root || values["USERPROFILE"] != root {
		t.Fatalf("child HOME=%q USERPROFILE=%q want private root %q", values["HOME"], values["USERPROFILE"], root)
	}
	if values["TMPDIR"] != filepath.Join(root, "tmp") || values["TMP"] != values["TMPDIR"] || values["TEMP"] != values["TMPDIR"] {
		t.Fatalf("child temporary roots are not private: TMPDIR=%q TMP=%q TEMP=%q", values["TMPDIR"], values["TMP"], values["TEMP"])
	}
	if values[f2bEvidenceEnv] != evidence {
		t.Fatalf("evidence env=%q want %q", values[f2bEvidenceEnv], evidence)
	}
	if _, ok := values["SLUICE_F2B_LEAK_PROBE"]; ok {
		t.Fatal("the child inherited an arbitrary caller variable")
	}
	allowed := map[string]bool{
		"PATH": true, "SYSTEMROOT": true, "WINDIR": true, "COMSPEC": true, "PATHEXT": true,
		"HOME": true, "USERPROFILE": true, "APPDATA": true, "LOCALAPPDATA": true,
		"XDG_DATA_HOME": true, "XDG_CONFIG_HOME": true, "XDG_STATE_HOME": true,
		"TMPDIR": true, "TMP": true, "TEMP": true, "LANG": true, "LC_ALL": true,
		"ROUTER_TEST_INSTANCE": true, "STRICT_LOOP_CONTAINER": true,
		"PROTOCOL_FAKE_KEY": true, f2bEvidenceEnv: true,
	}
	for name := range values {
		if !allowed[name] {
			t.Fatalf("child environment contains non-allowlisted %q", name)
		}
	}
}

func TestF2bResponseDifferentialRedirectPolicy(t *testing.T) {
	offLoopback := &http.Request{URL: &url.URL{Scheme: "https", Host: "example.com", Path: "/steal"}}
	err := f2bRejectRedirect(offLoopback, nil)
	if err == nil || !strings.Contains(err.Error(), "non-loopback") {
		t.Fatalf("off-loopback redirect was not rejected: %v", err)
	}
	for _, host := range []string{"127.0.0.1:8080", "[::1]:8080", "localhost:8080"} {
		req := &http.Request{URL: &url.URL{Scheme: "http", Host: host}}
		if err := f2bRejectRedirect(req, nil); !errors.Is(err, http.ErrUseLastResponse) {
			t.Fatalf("loopback redirect %s was followed: %v", host, err)
		}
	}
}

func TestF2bResponseDifferentialComparatorForcedMismatch(t *testing.T) {
	c := f2bResponseCase{id: "response-synthetic-forced", kind: "response", client: protocol.OpenAIChat, stream: false}
	body := []byte(`{"id":"chatcmpl-0123456789abcdef01234567","object":"chat.completion","created":1,"model":"wire-large","choices":[],"usage":{}}`)
	base := f2bHTTPOutcome{status: http.StatusOK, contentType: "application/json", body: body, sends: 1, sendPath: "/v1/chat/completions"}

	previous := f2bForceMismatch
	t.Cleanup(func() { f2bForceMismatch = previous })
	f2bForceMismatch = func(outcome *f2bHTTPOutcome) {
		outcome.body = append(outcome.body, []byte(" forced-test-side-mismatch")...)
	}
	diffs := f2bCompareHTTPOutcomes(t, &c, base, base)
	if len(diffs) == 0 {
		t.Fatal("the forced test-side mismatch was not detected")
	}
	if !strings.Contains(strings.Join(diffs, "\n"), "body differs") {
		t.Fatalf("forced mismatch did not reach the body comparator:\n%s", strings.Join(diffs, "\n"))
	}
}

var errF2bSyntheticRead = &f2bSyntheticError{"synthetic read failure"}

type f2bSyntheticError struct{ text string }

func (e *f2bSyntheticError) Error() string { return e.text }
