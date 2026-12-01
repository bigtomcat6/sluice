package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
)

// Synthetic tool-delta scenarios, not captured production frames. They mirror
// the shape a provider emits for one call: identity may arrive once, repeatedly
// identically, or in a later frame, while arguments arrive in fragments.
func TestToolDeltaSyntheticLegalIdentityShapes(t *testing.T) {
	identity := `{"index":0,"id":"call-synthetic","type":"function","function":{"name":"synthetic_tool","arguments":""}}`
	first := `data: {"choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[` + identity + `]}}]}` + "\n\n"
	fragment := func(args string) string {
		return fmt.Sprintf(`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":%q}}]}}]}`, args) + "\n\n"
	}
	for _, tc := range []struct {
		name string
		wire string
	}{
		{
			name: "identity-then-omitted-fragments",
			wire: first +
				fragment(`{"path":`) +
				fragment(`"synthetic.txt"}`) +
				`data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}` + "\n\n" + "data: [DONE]\n\n",
		},
		{
			name: "identity-then-identical-repeats",
			wire: first +
				`data: {"choices":[{"index":0,"delta":{"tool_calls":[` + identity + `]}}]}` + "\n\n" +
				fragment(`{"ok":true}`) +
				`data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}` + "\n\n" + "data: [DONE]\n\n",
		},
		{
			name: "identity-arrives-in-second-frame",
			wire: `data: {"choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"function":{"arguments":"{\"path\":"}}]}}]}` + "\n\n" +
				`data: {"choices":[{"index":0,"delta":{"tool_calls":[` + identity + `]}}]}` + "\n\n" +
				fragment(`"synthetic.txt"}`) +
				`data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}` + "\n\n" + "data: [DONE]\n\n",
		},
		{
			name: "id-then-name-in-separate-frames",
			wire: `data: {"choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call-synthetic","type":"function","function":{"arguments":"{\"path\":"}}]}}]}` + "\n\n" +
				`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"name":"synthetic_tool","arguments":"\"synthetic.txt\"}"}}]}}]}` + "\n\n" +
				`data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}` + "\n\n" + "data: [DONE]\n\n",
		},
		{
			name: "second-index-own-identity",
			wire: first +
				fragment(`{"first":`) +
				`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"call-synthetic-2","type":"function","function":{"name":"synthetic_tool_2","arguments":"{\"second\":true}"}}]}}]}` + "\n\n" +
				`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"1}"}}]},"finish_reason":"tool_calls"}]}` + "\n\n" + "data: [DONE]\n\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, rec := relayOK(t, sseResponse([]byte(tc.wire)), "", testRequestID, true)
			if rec.Body.String() != tc.wire {
				t.Fatal("legal synthetic tool deltas were rewritten or truncated")
			}
		})
	}
}

// Existing conflict boundaries remain rejected; the result now carries a safe
// reason without the conflicting value or tool arguments.
func TestToolDeltaSyntheticIdentityConflictsRemainRejected(t *testing.T) {
	prefix := `data: {"choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call-synthetic","type":"function","function":{"name":"synthetic_tool","arguments":"{\"ok\":"}}]}}]}` + "\n\n"
	for _, tc := range []struct {
		name       string
		conflict   string
		want       ChatShapeDiagnostic
		wantCode   string
		postCommit bool
	}{
		{
			name:       "id-conflict-in-first-frame",
			conflict:   `data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call-synthetic","type":"function","function":{"name":"synthetic_tool","arguments":""}},{"index":0,"id":"call-private","type":"function","function":{"name":"synthetic_tool","arguments":""}}]}}]}` + "\n\n",
			want:       ChatShapeDiagnostic{Reason: chatShapeReasonToolIdentityIDConflict, Stage: chatShapeStageStream, ChoiceIndex: 0, ToolIndex: 0, Field: "id", FieldPresent: true, FieldNull: false},
			wantCode:   CodeUpstreamProtocolMismatch,
			postCommit: false,
		},
		{
			name:       "name-conflict-in-first-frame",
			conflict:   `data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call-synthetic","type":"function","function":{"name":"synthetic_tool","arguments":""}},{"index":0,"id":"call-synthetic","type":"function","function":{"name":"private_tool","arguments":""}}]}}]}` + "\n\n",
			want:       ChatShapeDiagnostic{Reason: chatShapeReasonToolIdentityNameConflict, Stage: chatShapeStageStream, ChoiceIndex: 0, ToolIndex: 0, Field: "name", FieldPresent: true, FieldNull: false},
			wantCode:   CodeUpstreamProtocolMismatch,
			postCommit: false,
		},
		{
			name:       "id-conflict-after-prefix",
			conflict:   `data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call-private","function":{"arguments":"true}"}}]}}]}` + "\n\n",
			want:       ChatShapeDiagnostic{Reason: chatShapeReasonToolIdentityIDConflict, Stage: chatShapeStageStream, Committed: true, ChoiceIndex: 0, ToolIndex: 0, Field: "id", FieldPresent: true, FieldNull: false},
			wantCode:   CodeUpstreamProtocolMismatch,
			postCommit: true,
		},
		{
			name:       "name-conflict-after-prefix",
			conflict:   `data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"name":"private_tool","arguments":"true}"}}]}}]}` + "\n\n",
			want:       ChatShapeDiagnostic{Reason: chatShapeReasonToolIdentityNameConflict, Stage: chatShapeStageStream, Committed: true, ChoiceIndex: 0, ToolIndex: 0, Field: "name", FieldPresent: true, FieldNull: false},
			wantCode:   CodeUpstreamProtocolMismatch,
			postCommit: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var first string
			if tc.postCommit {
				first = prefix
			} else {
				first = ""
			}
			wire := first + tc.conflict + "data: [DONE]\n\n"
			rec := httptest.NewRecorder()
			result, err := Relay(context.Background(), rec, sseResponse([]byte(wire)), relayOpts("", testRequestID, true))
			if err == nil || result.ErrorCode != tc.wantCode || result.TerminalState != TerminalFailed || result.ChatShape == nil {
				t.Fatalf("conflict must fail with diagnostic: %+v %v", result, err)
			}
			if *result.ChatShape != tc.want {
				t.Fatalf("diagnostic = %+v, want %+v", *result.ChatShape, tc.want)
			}
			blob, _ := json.Marshal(result.ChatShape)
			for _, sentinel := range []string{"call-private", "private_tool", "call-synthetic", "{\\\"ok\\\":"} {
				if strings.Contains(string(blob), sentinel) {
					t.Fatalf("diagnostic retained input %q: %s", sentinel, blob)
				}
			}
			if !tc.postCommit {
				if rec.Code != 502 || strings.Contains(rec.Body.String(), "call-private") || strings.Contains(rec.Body.String(), "private_tool") || strings.Contains(rec.Body.String(), "[DONE]") {
					t.Fatalf("precommit conflict leaked or completed: %d %q", rec.Code, rec.Body.String())
				}
			} else if rec.Code != 200 || rec.Body.String() != prefix || strings.Contains(rec.Body.String(), "call-private") || strings.Contains(rec.Body.String(), "private_tool") || strings.Contains(rec.Body.String(), "[DONE]") {
				t.Fatalf("postcommit conflict forwarded or completed: %d %q", rec.Code, rec.Body.String())
			}
		})
	}
}
