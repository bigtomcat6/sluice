package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestToolDeltaInterleavedNullableArguments(t *testing.T) {
	wire := strings.Join([]string{
		`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call-a","type":"function","function":{"name":"first","arguments":""}},{"index":1,"id":"call-b","type":"function","function":{"name":"second","arguments":""}}]}}]}`,
		`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":null,"type":null,"function":{"name":null,"arguments":"{\"b\":"}}]}}]}`,
		`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"name":null,"arguments":"{\"a\":"}}]}}]}`,
		`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"function":{"name":null,"arguments":"2}"}},{"index":0,"function":{"name":null,"arguments":"1}"}}]},"finish_reason":"tool_calls"}]}`,
		`data: [DONE]`,
	}, "\n\n") + "\n\n"
	_, rec := relayOK(t, sseResponse([]byte(wire)), "", testRequestID, true)
	if rec.Body.String() != wire {
		t.Fatal("interleaved tool deltas were rewritten or truncated")
	}
	arguments := map[int]string{}
	for _, delta := range deltaObjects(t, rec.Body.Bytes()) {
		var calls []struct {
			Index    int
			Function struct{ Arguments string }
		}
		if err := json.Unmarshal(delta["tool_calls"], &calls); err != nil {
			t.Fatal(err)
		}
		for _, call := range calls {
			arguments[call.Index] += call.Function.Arguments
		}
	}
	if len(arguments) != 2 || arguments[0] != `{"a":1}` || arguments[1] != `{"b":2}` {
		t.Fatalf("interleaved tool arguments changed: %+v", arguments)
	}
}

func TestToolDeltaNullableContinuation(t *testing.T) {
	for _, tc := range []struct {
		name, delta string
	}{
		{"name", `{"tool_calls":[{"index":0,"function":{"name":null,"arguments":""}}]}`},
		{"id", `{"tool_calls":[{"index":0,"id":null,"function":{"arguments":""}}]}`},
		{"type", `{"tool_calls":[{"index":0,"type":null,"function":{"arguments":""}}]}`},
		{"arguments", `{"tool_calls":[{"index":0,"function":{"arguments":null}}]}`},
		{"function", `{"tool_calls":[{"index":0,"function":null}]}`},
		{"role", `{"role":null}`},
		{"all", `{"role":null,"tool_calls":[{"index":0,"id":null,"type":null,"function":{"name":null,"arguments":null}}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wire := "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"tool_calls\":[{\"index\":0,\"id\":\"call-test\",\"type\":\"function\",\"function\":{\"name\":\"ping\",\"arguments\":\"\"}}]}}]}\n\n" +
				fmt.Sprintf("data: {\"choices\":[{\"index\":0,\"delta\":%s}]}\r\n\r\n", tc.delta) +
				"data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"{\\\"value\\\":\\\"OK\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\n" +
				"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":2}}\n\ndata: [DONE]\n\n"
			result, rec := relayOK(t, sseResponse([]byte(wire)), "", testRequestID, true)
			if rec.Body.String() != wire || result.BytesForwarded != int64(len(wire)) || result.FirstSemanticAt == nil {
				t.Fatal("tool frames changed, were truncated, or lost first-token timing")
			}
			var arguments string
			for _, delta := range deltaObjects(t, rec.Body.Bytes()) {
				var calls []struct{ Function *struct{ Arguments string } }
				if raw := delta["tool_calls"]; raw != nil {
					if err := json.Unmarshal(raw, &calls); err != nil {
						t.Fatal(err)
					}
				}
				for _, call := range calls {
					if call.Function != nil {
						arguments += call.Function.Arguments
					}
				}
			}
			if arguments != `{"value":"OK"}` || string(result.RawUsage) != `{"prompt_tokens":3,"completion_tokens":2}` {
				t.Fatalf("lost tool arguments or final usage: arguments=%q usage=%s", arguments, result.RawUsage)
			}
		})
	}
}

func TestToolDeltaInvalidValuesRemainRejected(t *testing.T) {
	for name, delta := range map[string]string{
		"role-number":     `{"role":42}`,
		"index-null":      `{"tool_calls":[{"index":null,"function":{"name":null}}]}`,
		"id-number":       `{"tool_calls":[{"index":0,"id":42}]}`,
		"type-wrong":      `{"tool_calls":[{"index":0,"type":"other"}]}`,
		"function-number": `{"tool_calls":[{"index":0,"function":42}]}`,
		"name-number":     `{"tool_calls":[{"index":0,"function":{"name":42}}]}`,
		"arguments-array": `{"tool_calls":[{"index":0,"function":{"arguments":[]}}]}`,
		"duplicate-null":  `{"tool_calls":[{"index":0,"function":{"name":null,"name":"ping"}}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			raw := []byte(fmt.Sprintf(`{"choices":[{"index":0,"delta":%s}]}`, delta))
			if err := validateChatResponse(raw, true); err == nil {
				t.Fatal("invalid tool delta accepted")
			}
		})
	}
}

func TestToolIdentityConflictWithinFirstFrameRejected(t *testing.T) {
	for name, calls := range map[string]string{
		"id":   `[{"index":0,"id":"call-a","type":"function","function":{"name":"first","arguments":""}},{"index":0,"id":"call-b","type":"function","function":{"name":"first","arguments":""}}]`,
		"name": `[{"index":0,"id":"call-a","type":"function","function":{"name":"first","arguments":""}},{"index":0,"id":"call-a","type":"function","function":{"name":"second","arguments":""}}]`,
	} {
		t.Run(name, func(t *testing.T) {
			wire := "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"tool_calls\":" + calls + "}}]}\n\ndata: [DONE]\n\n"
			rec := httptest.NewRecorder()
			result, err := Relay(context.Background(), rec, sseResponse([]byte(wire)), relayOpts("", testRequestID, true))
			if err == nil || result.ErrorCode != CodeUpstreamProtocolMismatch || result.TerminalState != TerminalFailed || rec.Code != 502 || strings.Contains(rec.Body.String(), "call-b") || strings.Contains(rec.Body.String(), "second") || strings.Contains(rec.Body.String(), "[DONE]") {
				t.Fatalf("conflicting first-frame identity must fail before commit: %+v %v", result, err)
			}
		})
	}
}

func TestToolIdentityConflictAfterPrefixRejected(t *testing.T) {
	prefix := "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"tool_calls\":[{\"index\":0,\"id\":\"call-a\",\"type\":\"function\",\"function\":{\"name\":\"first\",\"arguments\":\"{\\\"a\\\":\"}}]}}]}\n\n"
	conflictID := "data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call-b\",\"function\":{\"arguments\":\"1}\"}}]}}]}\n\n"
	conflictName := "data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"name\":\"second\",\"arguments\":\"1}\"}}]}}]}\n\n"
	for name, frame := range map[string]string{"id": conflictID, "name": conflictName} {
		t.Run(name, func(t *testing.T) {
			wire := prefix + frame + "data: [DONE]\n\n"
			rec := httptest.NewRecorder()
			result, err := Relay(context.Background(), rec, sseResponse([]byte(wire)), relayOpts("", testRequestID, true))
			if err == nil || result.ErrorCode != CodeUpstreamProtocolMismatch || result.TerminalState != TerminalFailed || rec.Code != 200 || rec.Body.String() != prefix || strings.Contains(rec.Body.String(), "call-b") || strings.Contains(rec.Body.String(), "second") || strings.Contains(rec.Body.String(), "[DONE]") {
				t.Fatalf("conflicting committed identity must stop before the frame: %+v %v body=%q", result, err, rec.Body.String())
			}
		})
	}
}

func TestToolIdentityRepeatedSameAccepted(t *testing.T) {
	wire := "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"tool_calls\":[{\"index\":0,\"id\":\"call-a\",\"type\":\"function\",\"function\":{\"name\":\"ping\",\"arguments\":\"{\\\"ok\\\":\"}}]}}]}\n\n" +
		"data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call-a\",\"type\":\"function\",\"function\":{\"name\":\"ping\",\"arguments\":\"true}\"}}]}}]}\n\n" +
		"data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":null,\"function\":{\"name\":null,\"arguments\":\"\"}}]}}]}\n\n" +
		"data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n"
	result, rec := relayOK(t, sseResponse([]byte(wire)), "", testRequestID, true)
	if rec.Body.String() != wire || result.BytesForwarded != int64(len(wire)) {
		t.Fatal("repeated same identity or null continuation was rewritten")
	}
}

func TestToolIdentityStateBounded(t *testing.T) {
	oversized := newChatToolIdentityState()
	if oversized.observe(0, chatToolIdentity{id: strings.Repeat("x", MaxSSEEventBytes), hasID: true}) {
		t.Fatal("single identity larger than the relay budget accepted")
	}
	if len(oversized.tools) != 0 || oversized.bytes != 0 {
		t.Fatal("rejected identity mutated the bounded state")
	}

	state := newChatToolIdentityState()
	for i := 0; i < MaxSSEEventBytes/chatToolIdentityEntryBytes; i++ {
		if !state.observe(int64(i), chatToolIdentity{id: "", hasID: true}) {
			t.Fatalf("identity %d rejected below the fixed budget", i)
		}
	}
	if state.observe(int64(MaxSSEEventBytes/chatToolIdentityEntryBytes), chatToolIdentity{id: "", hasID: true}) {
		t.Fatal("identity state grew beyond the relay budget")
	}
}

func TestToolDeltaNonstreamNullFieldsRemainRejected(t *testing.T) {
	for name, call := range map[string]string{
		"id":        `{"id":null,"type":"function","function":{"name":"ping","arguments":"{}"}}`,
		"type":      `{"id":"call-test","type":null,"function":{"name":"ping","arguments":"{}"}}`,
		"function":  `{"id":"call-test","type":"function","function":null}`,
		"name":      `{"id":"call-test","type":"function","function":{"name":null,"arguments":"{}"}}`,
		"arguments": `{"id":"call-test","type":"function","function":{"name":"ping","arguments":null}}`,
	} {
		t.Run(name, func(t *testing.T) {
			raw := []byte(fmt.Sprintf(`{"choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[%s]},"finish_reason":"tool_calls"}]}`, call))
			if err := validateChatResponse(raw, false); err == nil {
				t.Fatal("incomplete nonstream tool call accepted")
			}
		})
	}
}
