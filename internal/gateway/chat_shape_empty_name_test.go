package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
)

// These scenarios mirror the user-supplied redacted two-frame sequence: a tool
// call starts with id/name, then a later incremental frame repeats
// function.name as the empty string while carrying an argument fragment. They
// do not claim to reproduce every production root cause.
const (
	emptyNameIdentityFrame = `data: {"choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call-ping","type":"function","function":{"name":"ping","arguments":""}}]}}]}` + "\n\n"
	emptyNameFragmentFrame = `data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"name":"","arguments":"{"}}]}}]}` + "\n\n"
	emptyNameTailFrame     = `data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"value\":\"OK\"}"}}]},"finish_reason":"tool_calls"}]}` + "\n\n"
)

func relayToolDeltasOK(t *testing.T, wire string) (RelayResult, *httptest.ResponseRecorder) {
	t.Helper()
	result, rec := relayOK(t, sseResponse([]byte(wire)), "", testRequestID, true)
	if rec.Body.String() != wire {
		t.Fatalf("legal tool delta frames were rewritten or truncated:\nwant %q\ngot  %q", wire, rec.Body.String())
	}
	if result.BytesForwarded != int64(len(wire)) {
		t.Fatalf("bytes forwarded = %d, want %d", result.BytesForwarded, len(wire))
	}
	return result, rec
}

func relayToolDeltaFailure(t *testing.T, wire, prefix string) RelayResult {
	t.Helper()
	rec := httptest.NewRecorder()
	result, err := Relay(context.Background(), rec, sseResponse([]byte(wire)), relayOpts("", testRequestID, true))
	if err == nil || result.ErrorCode != CodeUpstreamProtocolMismatch || result.TerminalState != TerminalFailed {
		t.Fatalf("tool identity conflict must fail as protocol mismatch: %+v %v", result, err)
	}
	if prefix == "" {
		if rec.Code != 502 || strings.Contains(rec.Body.String(), "[DONE]") || strings.Contains(rec.Body.String(), "ping") || strings.Contains(rec.Body.String(), "pong") {
			t.Fatalf("precommit failure must send only the fixed local error: code=%d body=%q", rec.Code, rec.Body.String())
		}
	} else {
		if rec.Code != 200 || rec.Body.String() != prefix || strings.Contains(rec.Body.String(), "[DONE]") || strings.Contains(rec.Body.String(), "pong") {
			t.Fatalf("postcommit failure must stop before the conflicting frame: code=%d body=%q", rec.Code, rec.Body.String())
		}
	}
	return result
}

func toolArgumentsByIndex(t *testing.T, body []byte) map[int]string {
	t.Helper()
	arguments := map[int]string{}
	for _, delta := range deltaObjects(t, body) {
		var calls []struct {
			Index    int
			Function *struct {
				Arguments string
			}
		}
		if raw := delta["tool_calls"]; raw != nil {
			if err := json.Unmarshal(raw, &calls); err != nil {
				t.Fatal(err)
			}
		}
		for _, call := range calls {
			if call.Function != nil {
				arguments[call.Index] += call.Function.Arguments
			}
		}
	}
	return arguments
}

func TestChatShapeEmptyToolNameIsNoUpdate(t *testing.T) {
	boundary := emptyNameIdentityFrame + emptyNameFragmentFrame + emptyNameTailFrame + "data: [DONE]\n\n"
	lateIdentity := `data: {"choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"function":{"name":"","arguments":"{\"path\":"}}]}}]}` + "\n\n" +
		`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call-late","type":"function","function":{"name":"latent","arguments":"\"x\"}"}}]}}]}` + "\n\n" +
		`data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}` + "\n\n" + "data: [DONE]\n\n"
	nullAndOmitted := emptyNameIdentityFrame +
		`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"name":null,"arguments":"{\"a\":"}}]}}]}` + "\n\n" +
		`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"1}"}}]},"finish_reason":"tool_calls"}]}` + "\n\n" + "data: [DONE]\n\n"
	interleaved := `data: {"choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call-a","type":"function","function":{"name":"alpha","arguments":""}}]}}]}` + "\n\n" +
		`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"call-b","type":"function","function":{"name":"beta","arguments":""}}]}}]}` + "\n\n" +
		`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"name":"","arguments":"{\"a\":"}},{"index":1,"function":{"name":"","arguments":"{\"b\":"}}]}}]}` + "\n\n" +
		`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":null,"type":null,"function":{"name":null,"arguments":"2}"}},{"index":0,"function":{"name":"alpha","arguments":"1}"}}]},"finish_reason":"tool_calls"}]}` + "\n\n" + "data: [DONE]\n\n"
	for _, tc := range []struct {
		name      string
		wire      string
		arguments map[int]string
	}{
		{"user-two-frames-empty-name", boundary, map[int]string{0: `{"value":"OK"}`}},
		{"empty-name-before-commit-late-identity", lateIdentity, map[int]string{0: `{"path":"x"}`}},
		{"null-and-omitted-name", nullAndOmitted, map[int]string{0: `{"a":1}`}},
		{"interleaved-indexes-independent", interleaved, map[int]string{0: `{"a":1}`, 1: `{"b":2}`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, rec := relayToolDeltasOK(t, tc.wire)
			if result.FirstSemanticAt == nil {
				t.Fatal("semantic tool arguments lost the first-token marker")
			}
			if got := toolArgumentsByIndex(t, rec.Body.Bytes()); len(got) != len(tc.arguments) {
				t.Fatalf("arguments = %+v, want %+v", got, tc.arguments)
			} else {
				for index, want := range tc.arguments {
					if got[index] != want {
						t.Fatalf("arguments[%d] = %q, want %q", index, got[index], want)
					}
				}
			}
		})
	}
}

func TestChatShapeEmptyToolNameStillRejectsNonEmptyNameConflict(t *testing.T) {
	precommit := emptyNameIdentityFrame + emptyNameFragmentFrame +
		`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"name":"pong","arguments":"\"value\":"}}]}}]}` + "\n\n" +
		"data: [DONE]\n\n"
	sameFrame := `data: {"choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call-ping","type":"function","function":{"name":"ping","arguments":""}},{"index":0,"id":"call-ping","type":"function","function":{"name":"pong","arguments":""}}]}}]}` + "\n\n" + "data: [DONE]\n\n"
	nonString := emptyNameIdentityFrame + emptyNameFragmentFrame +
		`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"name":42,"arguments":"\"value\":"}}]}}]}` + "\n\n" +
		"data: [DONE]\n\n"
	t.Run("conflict-after-empty-name", func(t *testing.T) {
		prefix := emptyNameIdentityFrame + emptyNameFragmentFrame
		relayToolDeltaFailure(t, precommit, prefix)
	})
	t.Run("conflict-same-first-frame", func(t *testing.T) {
		relayToolDeltaFailure(t, sameFrame, "")
	})
	t.Run("non-string-name-still-rejected", func(t *testing.T) {
		prefix := emptyNameIdentityFrame + emptyNameFragmentFrame
		relayToolDeltaFailure(t, nonString, prefix)
	})
}

func TestChatShapeEmptyToolIDKeepsExistingBehavior(t *testing.T) {
	first := emptyNameIdentityFrame
	nextFrame := func(call string) string {
		return fmt.Sprintf(`data: {"choices":[{"index":0,"delta":{"tool_calls":[%s]}}]}`+"\n\n", call)
	}
	finish := `data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}` + "\n\n" + "data: [DONE]\n\n"

	t.Run("empty-id-after-id-conflicts", func(t *testing.T) {
		wire := first + nextFrame(`{"index":0,"id":"","function":{"name":"","arguments":"{"}}`) + finish
		relayToolDeltaFailure(t, wire, first)
	})
	t.Run("nonempty-id-after-empty-id-conflicts", func(t *testing.T) {
		start := nextFrame(`{"index":0,"id":"","type":"function","function":{"name":"ping","arguments":""}}`)
		wire := start + nextFrame(`{"index":0,"id":"call-later","function":{"name":"","arguments":"{"}}`) + finish
		relayToolDeltaFailure(t, wire, start)
	})
	t.Run("repeated-empty-id-accepted", func(t *testing.T) {
		start := nextFrame(`{"index":0,"id":"","type":"function","function":{"name":"ping","arguments":""}}`)
		wire := start + nextFrame(`{"index":0,"id":"","function":{"name":"","arguments":"{\"ok\":true}"}}`) + finish
		relayToolDeltasOK(t, wire)
	})
}
