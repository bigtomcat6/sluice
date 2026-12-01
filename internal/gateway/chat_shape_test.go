package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"sluice/internal/privacy"
	"sluice/internal/usage"
)

func TestConfiguredGenericInvalidUTF8(t *testing.T) {
	valid := "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"}}]}\n\n"
	invalidFrame := "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"secret\xff\"}}]}\n\n"
	for _, tc := range []struct {
		name, body, prefix string
		stream             bool
	}{
		{"nonstream", `{"choices":[{"index":0,"message":{"role":"assistant","content":"secret` + "\xff" + `"},"finish_reason":"stop"}]}`, "", false},
		{"precommit", invalidFrame + "data: [DONE]\n\n", "", true},
		{"postcommit", valid + invalidFrame + "data: [DONE]\n\n", valid, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := jsonResponse([]byte(tc.body))
			if tc.stream {
				resp = sseResponse([]byte(tc.body))
			}
			rec := httptest.NewRecorder()
			result, err := Relay(context.Background(), rec, resp, relayOpts("", testRequestID, tc.stream))
			var relayErr *RelayError
			if !errors.As(err, &relayErr) || relayErr.Code != CodeUpstreamProtocolMismatch || result.ErrorCode != CodeUpstreamProtocolMismatch || result.TerminalState != TerminalFailed {
				t.Fatalf("invalid UTF-8 must fail as protocol mismatch: %+v %v", result, err)
			}
			if !utf8.Valid(rec.Body.Bytes()) || bytes.Contains(rec.Body.Bytes(), []byte{0xff}) || strings.Contains(rec.Body.String(), "secret") || strings.Contains(rec.Body.String(), "[DONE]") || strings.Contains(err.Error(), "secret") {
				t.Fatal("invalid payload escaped or DONE was forwarded")
			}
			// A sanitized local 502 is itself committed, not an upstream commit.
			if result.CommitState != CommitYes || result.BytesForwarded != int64(rec.Body.Len()) || result.UpstreamStatus != 200 {
				t.Fatalf("commit accounting: %+v", result)
			}
			if tc.prefix == "" {
				want := `{"error":{"code":"upstream_protocol_mismatch","message":"upstream response is not a supported chat representation"},"request_id":"` + testRequestID + `"}`
				if rec.Code != 502 || result.DownstreamStatus != 502 || rec.Body.String() != want || result.FirstSemanticAt != nil {
					t.Fatalf("precommit must send only static local error, no TTFT: %+v", result)
				}
			} else if rec.Code != 200 || result.DownstreamStatus != 200 || rec.Body.String() != tc.prefix || result.FirstSemanticAt == nil {
				t.Fatalf("postcommit must retain only valid semantic prefix: %+v", result)
			}
		})
	}
}

func TestConfiguredGenericInvalidRawFrameUTF8(t *testing.T) {
	valid := "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"}}]}\n\n"
	for name, frame := range map[string]string{
		"comment":        ": secret\xff\n\n",
		"id":             "id: secret\xff\n\n",
		"event":          "event: secret\xff\n\n",
		"extension":      "extension: secret\xff\n\n",
		"done-comment":   "data: [DONE]\n: secret\xff\n\n",
		"done-id":        "id: secret\xff\ndata: [DONE]\n\n",
		"done-event":     "event: secret\xff\ndata: [DONE]\n\n",
		"done-extension": "extension: secret\xff\ndata: [DONE]\n\n",
	} {
		for _, prefix := range []string{"", valid} {
			t.Run(name+map[bool]string{true: "/precommit", false: "/postcommit"}[prefix == ""], func(t *testing.T) {
				rec := httptest.NewRecorder()
				result, err := Relay(context.Background(), rec, sseResponse([]byte(prefix+frame+"data: [DONE]\n\n")), relayOpts("", testRequestID, true))
				if err == nil || result.ErrorCode != CodeUpstreamProtocolMismatch || result.TerminalState != TerminalFailed || !utf8.Valid(rec.Body.Bytes()) || strings.Contains(rec.Body.String(), "secret") || strings.Contains(rec.Body.String(), "[DONE]") {
					t.Fatal("invalid raw frame escaped or completed")
				}
				if prefix == "" {
					want := `{"error":{"code":"upstream_protocol_mismatch","message":"upstream response is not a supported chat representation"},"request_id":"` + testRequestID + `"}`
					if rec.Code != 502 || rec.Body.String() != want {
						t.Fatal("nonstatic precommit error")
					}
				} else if rec.Code != 200 || rec.Body.String() != prefix {
					t.Fatal("committed prefix changed")
				}
			})
		}
	}
}

func TestConfiguredGenericRawUTF8ChunkFidelity(t *testing.T) {
	wire := ": 你好\r\n\r\nid: 多字节\nevent: message\nextension: 保留\ndata: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"你好\"}}]}\n\nid: 终\n: 完成\ndata: [DONE]\n\n"
	pr, pw := io.Pipe()
	t.Cleanup(func() { pr.Close(); pw.Close() })
	done := make(chan error, 1)
	go func() {
		defer pw.Close()
		for _, b := range []byte(wire) {
			if _, err := pw.Write([]byte{b}); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	resp := sseResponse(nil)
	resp.Body = pr
	result, rec := relayOK(t, resp, "", testRequestID, true)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if rec.Body.String() != wire || result.TerminalState != TerminalCompleted {
		t.Fatal("legal raw frame bytes changed")
	}
}

func TestConfiguredGenericNullableToolCalls(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(map[bool]string{false: "message", true: "delta"}[stream], func(t *testing.T) {
			body := `{"choices":[{"index":0,"message":{"role":"assistant","content":"你好","tool_calls": null},"finish_reason":"stop"}]}`
			resp := jsonResponse([]byte(body))
			if stream {
				body = "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"你好\",\"tool_calls\": null},\"finish_reason\":null}]}\r\n\r\ndata: [DONE]\n\n"
				resp = sseResponse([]byte(body))
			}
			result, rec := relayOK(t, resp, "", testRequestID, stream)
			if rec.Body.String() != body || result.FirstSemanticAt == nil || result.BytesForwarded != int64(len(body)) {
				t.Fatalf("nullable tools must pass without rewriting null or dropping field: %+v", result)
			}
		})
	}
}

const genericToolWire = "data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"read-1\",\"type\":\"function\",\"function\":{\"name\":\"read_file\",\"arguments\":\"{\\\"path\\\":\"}}]}}]}\r\n\r\n" +
	"data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"\\\"synthetic.txt\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\n" +
	"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":2}}\n\n" + "data: [DONE]\n\n"

func TestConfiguredGenericToolFragmentsRoundTrip(t *testing.T) {
	// A pipe producer splits every byte, including CRLF and escaped arguments.
	pr, pw := io.Pipe()
	t.Cleanup(func() { _ = pr.Close(); _ = pw.Close() })
	done := make(chan error, 1)
	go func() {
		defer pw.Close()
		for _, b := range []byte(genericToolWire) {
			if _, err := pw.Write([]byte{b}); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	resp := sseResponse(nil)
	resp.Body = pr
	result, rec := relayOK(t, resp, "", testRequestID, true)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if rec.Body.String() != genericToolWire || result.FirstSemanticAt == nil {
		t.Fatalf("fragment fidelity or tool TTFT failed: %+v", result)
	}
	var arguments string
	for _, delta := range deltaObjects(t, rec.Body.Bytes()) {
		var calls []struct{ Function struct{ Arguments string } }
		if err := json.Unmarshal(delta["tool_calls"], &calls); err != nil {
			t.Fatal(err)
		}
		for _, call := range calls {
			arguments += call.Function.Arguments
		}
	}
	if arguments != `{"path":"synthetic.txt"}` {
		t.Fatal("arguments changed")
	}
	u, state, err := usage.NormalizeChat(result.RawUsage)
	if err != nil || state != usage.UsagePartial || u.CachedTokens != nil {
		t.Fatalf("usage: %+v %s %v", u, state, err)
	}
}

func TestConfiguredGenericDefaultReasoningPreservesExtras(t *testing.T) {
	body := `{"choices":[{"index":0,"message":{"role":"assistant","content":null,"reasoning":"opaque","reasoning_content":"also opaque","reasoning_details":[1],"":"opaque extension"},"finish_reason":"stop"}],"extra":9007199254740993}`
	result, rec := relayOK(t, jsonResponse([]byte(body)), "", testRequestID, false)
	if rec.Body.String() != body || result.FirstSemanticAt == nil {
		t.Fatal("default reasoning must count without rewriting opaque extras")
	}
	wire := "data: {\"choices\":[{\"index\":0,\"delta\":{\"reasoning\":\"opaque\",\"reasoning_content\":\"opaque too\",\"reasoning_details\":[1]}}],\"extra\":9007199254740993}\n\ndata: [DONE]\n\n"
	result, rec = relayOK(t, sseResponse([]byte(wire)), "", testRequestID, true)
	if rec.Body.String() != wire || result.FirstSemanticAt == nil {
		t.Fatal("default stream reasoning must count without rewriting opaque extras")
	}
	// The unknown reasoning alias/details alone still do not count as output.
	for _, stream := range []bool{false, true} {
		raw := strings.ReplaceAll(body, `,"reasoning_content":"also opaque"`, "")
		resp := jsonResponse([]byte(raw))
		if stream {
			raw = strings.ReplaceAll(wire, `,"reasoning_content":"opaque too"`, "")
			resp = sseResponse([]byte(raw))
		}
		result, rec := relayOK(t, resp, "", testRequestID, stream)
		if rec.Body.String() != raw || result.FirstSemanticAt != nil {
			t.Fatal("opaque reasoning alias/details must remain raw and nonsemantic")
		}
	}
}

func TestConfiguredGenericRelayBoundaries(t *testing.T) {
	valid := "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":null}]}\n\n"
	deep := `{"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"extra":` + strings.Repeat("[", 100) + "0" + strings.Repeat("]", 100) + "}"
	for _, tc := range []struct {
		name, body, code string
		stream           bool
		status           int
	}{
		{"EOF", valid, CodeStreamTruncated, true, 200},
		{"unterminated", valid + "data: [DONE]", CodeStreamTruncated, true, 200},
		{"invalid-after-commit", valid + "data: secret\n\ndata: [DONE]\n\n", CodeUpstreamProtocolMismatch, true, 200},
		{"error-after-commit", valid + "event: error\ndata: secret\n\ndata: [DONE]\n\n", CodeStreamFailed, true, 200},
		{"error-before-commit", "data: {\"error\":\"secret\"}\n\n", CodeStreamFailed, true, 200},
		{"status", "secret", CodeUpstreamUnavailable, false, 503},
		{"depth", deep, CodeUpstreamProtocolMismatch, false, 200},
		{"nested-duplicate", `{"choices":[{"index":0,"delta":{"content":"ok","content":"secret"}}]}`, CodeUpstreamProtocolMismatch, true, 200},
		{"event-limit", "data: " + strings.Repeat("x", MaxSSEEventBytes) + "\n\n", CodeSSEEventTooLarge, true, 200},
		{"body-limit", strings.Repeat("x", int(MaxNonStreamResponseBytes)+1), CodeResponseTooLarge, false, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := tc.body
			if tc.name == "nested-duplicate" {
				body = "data: " + body + "\n\n"
			}
			resp := jsonResponse([]byte(body))
			if tc.stream {
				resp = sseResponse([]byte(body))
			}
			resp.StatusCode = tc.status
			rec := httptest.NewRecorder()
			options := hotRelayOptions(tc.stream, "reasoning_content")
			options.RedactError = func(s string) string { return strings.ReplaceAll(s, "secret", "[redacted]") }
			result, err := Relay(context.Background(), rec, resp, options)
			if err == nil || result.ErrorCode != tc.code || result.TerminalState == TerminalCompleted || strings.Contains(rec.Body.String(), "secret") || strings.Contains(rec.Body.String(), "[DONE]") || strings.Contains(err.Error(), "secret") {
				t.Fatalf("boundary: %+v %v", result, err)
			}
			if strings.Contains(tc.name, "after-commit") && rec.Body.String() != valid {
				t.Fatal("valid committed prefix changed")
			}
		})
	}
}

func TestConfiguredGenericPipeContentAndCancellation(t *testing.T) {
	for _, cancelStream := range []bool{false, true} {
		t.Run(map[bool]string{false: "content", true: "cancel"}[cancelStream], func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			pr, pw := io.Pipe()
			defer pr.Close()
			body := newObserveBody(pr)
			prefix := ": keepalive\r\n\r\ndata:\r\n\r\ndata: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"unfinished\"}}]}}]}\n\n"
			content := "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"你好\"}}]}\n\n"
			producer := make(chan error, 1)
			go func() {
				defer pw.Close()
				if _, err := io.WriteString(pw, prefix); err != nil {
					producer <- err
					return
				}
				if cancelStream {
					cancel()
					<-body.closed // Keep the producer open until Relay cancels the read.
					producer <- nil
					return
				}
				for _, b := range []byte(content + "data: [DONE]\n\n") {
					if _, err := pw.Write([]byte{b}); err != nil {
						producer <- err
						return
					}
				}
				producer <- nil
			}()
			resp := sseResponse(nil)
			resp.Body = body
			rec := httptest.NewRecorder()
			result, err := Relay(ctx, rec, resp, relayOpts("", testRequestID, true))
			select {
			case producerErr := <-producer:
				if !cancelStream && producerErr != nil {
					t.Fatal(producerErr)
				}
			case <-time.After(time.Second):
				t.Fatal("producer not released")
			}
			if cancelStream {
				toolDelivered := strings.Contains(rec.Body.String(), "unfinished")
				if err == nil || result.TerminalState != TerminalCancelled || result.ErrorCode != CodeCancelled || strings.Contains(rec.Body.String(), "[DONE]") || (result.FirstSemanticAt != nil) != toolDelivered || body.count.Load() != 1 {
					t.Fatalf("cancel: %+v %v", result, err)
				}
			} else if err != nil || result.FirstSemanticAt == nil || rec.Body.String() != prefix+content+"data: [DONE]\n\n" {
				t.Fatalf("content: %+v %v", result, err)
			}
		})
	}
}

func TestConfiguredGenericRepresentationModeMismatch(t *testing.T) {
	for _, stream := range []bool{false, true} {
		resp := sseResponse([]byte("secret"))
		if stream {
			resp = jsonResponse([]byte("secret"))
		}
		rec := httptest.NewRecorder()
		result, err := Relay(context.Background(), rec, resp, relayOpts("", testRequestID, stream))
		if err == nil || result.ErrorCode != CodeUpstreamProtocolMismatch || result.FirstByteAt != nil || rec.Code != 502 || strings.Contains(rec.Body.String(), "secret") {
			t.Fatalf("mode mismatch: %+v %v", result, err)
		}
	}
}

func TestPrivacyRelayMainNullCompatibility(t *testing.T) {
	// The main shape contract does not change because restoration is enabled:
	// main accepts nullable stream metadata and optional tool delta fields,
	// while complete non-stream messages retain their stricter shape contract.
	value := "SYNTHETIC_NULL_MATRIX_8d01"
	fixture := newPrivacyWordFixture(t, value)
	replacement := fixture.replacement[value]

	accepted := []struct {
		name   string
		body   string
		stream bool
	}{
		{
			name: "nonstream-tool-calls-null",
			body: `{"choices":[{"index":0,"message":{"role":"assistant","content":"` + replacement + `","tool_calls":null},"finish_reason":"stop"}]}`,
		},
		{
			name: "nonstream-content-null-with-tool-call",
			body: `{"choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{"id":"call-1","type":"function","function":{"name":"f","arguments":"` + replacement + `"}}]},"finish_reason":"tool_calls"}]}`,
		},
		{
			name:   "stream-tool-calls-null",
			body:   `data: {"choices":[{"index":0,"delta":{"content":"` + replacement + `","tool_calls":null},"finish_reason":null}]}` + "\n\n" + `data: [DONE]` + "\n\n",
			stream: true,
		},
		{
			name:   "stream-content-null",
			body:   `data: {"choices":[{"index":0,"delta":{"content":null},"finish_reason":null}]}` + "\n\n" + `data: [DONE]` + "\n\n",
			stream: true,
		},
		{
			name:   "stream-missing-optional-tool-fields",
			body:   `data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"` + replacement + `"}}]},"finish_reason":null}]}` + "\n\n" + `data: [DONE]` + "\n\n",
			stream: true,
		},
		{
			name:   "stream-role-frame",
			body:   `data: {"choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}` + "\n\n" + `data: [DONE]` + "\n\n",
			stream: true,
		},
	}
	accepted = append(accepted, []struct {
		name   string
		body   string
		stream bool
	}{
		{"stream-role-null", `data: {"choices":[{"index":0,"delta":{"role":null},"finish_reason":null}]}` + "\n\n" + `data: [DONE]` + "\n\n", true},
		{"stream-tool-id-null", `data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":null,"type":"function","function":{"name":"f"}}]}}]}` + "\n\n" + `data: [DONE]` + "\n\n", true},
		{"stream-tool-type-null", `data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"x","type":null,"function":{"name":"f"}}]}}]}` + "\n\n" + `data: [DONE]` + "\n\n", true},
		{"stream-tool-function-null", `data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"x","type":"function","function":null}]}}]}` + "\n\n" + `data: [DONE]` + "\n\n", true},
		{"stream-tool-name-null", `data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"x","type":"function","function":{"name":null}}]}}]}` + "\n\n" + `data: [DONE]` + "\n\n", true},
		{"stream-tool-arguments-null", `data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"x","type":"function","function":{"name":"f","arguments":null}}]}}]}` + "\n\n" + `data: [DONE]` + "\n\n", true},
	}...)
	for _, restorer := range []struct {
		name string
		r    *privacy.Restorer
	}{{"nil-restorer", nil}, {"privacy-restorer", fixture.restorer}} {
		t.Run(restorer.name, func(t *testing.T) {
			for _, tc := range accepted {
				t.Run(tc.name, func(t *testing.T) {
					result, rec, err := relayPrivacy(t, []byte(tc.body), tc.stream, privacyRelayOpts("", testRequestID, tc.stream, restorer.r))
					if err != nil || result.TerminalState != TerminalCompleted {
						t.Fatalf("accepted shape failed: terminal=%s error=%q bytes=%d", result.TerminalState, result.ErrorCode, rec.Body.Len())
					}
					if tc.stream {
						if !bytes.HasSuffix(rec.Body.Bytes(), []byte("data: [DONE]\n\n")) {
							t.Fatalf("accepted stream did not forward DONE (%d bytes)", rec.Body.Len())
						}
					}
					if restorer.r == nil {
						// A nil restorer forwards accepted bytes unchanged.
						if strings.Count(tc.body, replacement) != bytes.Count(rec.Body.Bytes(), []byte(replacement)) {
							t.Fatalf("nil restorer changed the forwarded replacement count (%d bytes)", rec.Body.Len())
						}
					} else if bytes.Contains(rec.Body.Bytes(), []byte(replacement)) {
						t.Fatalf("accepted shape forwarded a replacement (%d bytes)", rec.Body.Len())
					}
				})
			}

			rejected := []struct {
				name   string
				body   string
				stream bool
			}{
				{"nonstream-role-null", `{"choices":[{"index":0,"message":{"role":null,"content":"ok"},"finish_reason":"stop"}]}`, false},
				{"nonstream-tool-arguments-null", `{"choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{"id":"x","type":"function","function":{"name":"f","arguments":null}}]},"finish_reason":"tool_calls"}]}`, false},
				{"nonstream-missing-finish-reason", `{"choices":[{"index":0,"message":{"role":"assistant","content":"ok"}}]}`, false},
				{"nonstream-missing-content", `{"choices":[{"index":0,"message":{"role":"assistant","tool_calls":null},"finish_reason":"stop"}]}`, false},
				{"nonstream-missing-role", `{"choices":[{"index":0,"message":{"content":"ok"},"finish_reason":"stop"}]}`, false},
			}
			for _, tc := range rejected {
				t.Run(tc.name, func(t *testing.T) {
					result, rec, err := relayPrivacy(t, []byte(tc.body), tc.stream, privacyRelayOpts("", testRequestID, tc.stream, restorer.r))
					if err == nil || result.TerminalState != TerminalFailed || result.ErrorCode != CodeUpstreamProtocolMismatch {
						t.Fatalf("rejected shape passed: terminal=%s error=%q", result.TerminalState, result.ErrorCode)
					}
					if bytes.Contains(rec.Body.Bytes(), []byte("[DONE]")) {
						t.Fatal("a rejected stream forwarded DONE")
					}
				})
			}
		})
	}
}

func TestConfiguredGenericInvalidRepresentation(t *testing.T) {
	cases := []struct {
		body   string
		stream bool
	}{
		{`{}`, false}, {`[]`, false},
		{`{"choices":[{"index":0,"message":{"role":"user","content":"secret"},"finish_reason":"stop"}]}`, false},
		{`{"choices":[{"index":0,"message":{"role":"assistant","content":4},"finish_reason":"stop"}]}`, false},
		{`{"choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{"id":"x","type":"function","function":{"name":"f"}}]},"finish_reason":"stop"}]}`, false},
		{`{"choices":[{"index":0,"message":{"role":"assistant","content":"ok","tool_calls":{}} ,"finish_reason":"stop"}]}`, false},
		{`{"choices":[{"index":0,"message":{"role":"assistant","content":"ok","tool_calls":[null]},"finish_reason":"stop"}]}`, false},
		{`{"choices":[{"index":0,"message":{"role":"assistant","content":"ok","tool_calls":[{"id":"x","type":"function","function":{"name":"f","arguments":4}}]},"finish_reason":"stop"}]}`, false},
		{`{"choices":[],"choices":[]}`, false},
		{`{"choices":[{"index":0,"message":{"role":"assistant","content":"secret"},"finish_reason":null}]}`, false},
		{`{"choices":[{"index":0,"message":{"role":"assistant","content":"secret"}}]}`, false},
		{`{"choices":[{"index":0,"message":{"role":"assistant","content":null},"finish_reason":"stop"}]} {}`, false},
		{`{"choices":[{"index":0,"message":{"role":"assistant","content":null},"finish_reason":"stop"},{"index":1}]}`, false},
		{"data: {\"choices\":[]}\n\ndata: [DONE]\n\n", true},
		{"data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"user\"}}]}\n\n", true},
		{"data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":4}]}\n\n", true},
		{"data: {\"choices\":[{\"index\":0,\"delta\":null}]}\n\n", true},
		{"data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"function\":{\"arguments\":\"partial\"}}]}}]}\n\n", true},
		{"data: not-chat-secret\n\ndata: [DONE]\n\n", true},
		{"data: {\"choices\":[{\"index\":1,\"delta\":{}}]}\n\ndata: [DONE]\n\n", true},
		{"data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":4}}]}}]}\n\ndata: [DONE]\n\n", true},
		{"data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\",\"tool_calls\":{}}}]}\n\ndata: [DONE]\n\n", true},
		{"data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\",\"tool_calls\":[null]}}]}\n\ndata: [DONE]\n\n", true},
	}
	for i, tc := range cases {
		t.Run(string(rune('a'+i)), func(t *testing.T) {
			resp := jsonResponse([]byte(tc.body))
			if tc.stream {
				resp = sseResponse([]byte(tc.body))
			}
			rec := httptest.NewRecorder()
			result, err := Relay(context.Background(), rec, resp, relayOpts("", testRequestID, tc.stream))
			if err == nil || result.ErrorCode != CodeUpstreamProtocolMismatch || strings.Contains(rec.Body.String(), "secret") || strings.Contains(rec.Body.String(), "[DONE]") {
				t.Fatalf("invalid representation: %+v %v", result, err)
			}
		})
	}
}

func TestConfiguredGenericSuccessAndUsageStates(t *testing.T) {
	for _, tc := range []struct {
		raw   string
		state usage.UsageState
	}{
		{`null`, usage.UsageMissing}, {`{"total_tokens":5}`, usage.UsageMissing},
		{`{"prompt_tokens":3,"completion_tokens":2}`, usage.UsagePartial},
		{`{"prompt_tokens":3,"completion_tokens":2,"prompt_tokens_details":{"cached_tokens":0}}`, usage.UsageComplete},
		{`{"prompt_tokens":-1}`, usage.UsageInvalid}, {`[]`, usage.UsageInvalid},
	} {
		body := `{"choices":[{"index":0,"message":{"role":"assistant","content":"你好","tool_calls":[{"id":"call-1","type":"function","function":{"name":"f","arguments":"not parsed JSON"}}]},"finish_reason":"tool_calls"}],"usage":` + tc.raw + `,"model":"opaque-actual-model"}`
		result, rec := relayOK(t, jsonResponse([]byte(body)), "", testRequestID, false)
		_, state, err := usage.NormalizeChat(result.RawUsage)
		if rec.Body.String() != body || result.FirstSemanticAt == nil || state != tc.state || (err != nil) != (state == usage.UsageInvalid) {
			t.Fatalf("success/usage: %s %v", state, err)
		}
	}
}
