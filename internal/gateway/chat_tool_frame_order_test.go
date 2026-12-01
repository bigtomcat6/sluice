package gateway

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"sluice/internal/upstream"
)

// The tracker is the passive structural observer used on both relay sides. It
// reports the first late meaningful tool delta per side, after an earlier
// non-empty finish_reason on that same choice.
func TestChatToolFrameOrderTrackerDetectsLateMeaningfulToolFields(t *testing.T) {
	finish := []byte(`{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`)
	for _, tc := range []struct {
		name  string
		delta string
		field string
	}{
		{"id", `{"index":0,"id":"late-id"}`, chatToolFrameOrderFieldID},
		{"name", `{"index":0,"function":{"name":"late-name"}}`, chatToolFrameOrderFieldName},
		{"arguments", `{"index":0,"function":{"arguments":"{\"late\":"}}`, chatToolFrameOrderFieldArguments},
		{"custom-input", `{"index":0,"type":"custom","custom":{"input":"late-custom-input"}}`, chatToolFrameOrderFieldCustomInput},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var tracker chatToolFrameOrderTracker
			tracker.observe(finish, false)
			tracker.observe([]byte(`{"choices":[{"index":0,"delta":{"tool_calls":[`+tc.delta+`]}}]}`), false)
			got := tracker.status()
			want := ChatToolFrameOrderSide{
				Anomaly:      true,
				ChoiceIndex:  0,
				FinishFrame:  1,
				LateFrame:    2,
				Field:        tc.field,
				FinishReason: chatToolFrameOrderFinishToolCalls,
			}
			if got != want {
				t.Fatalf("side = %+v, want %+v", got, want)
			}
		})
	}
}

func TestChatToolFrameOrderTrackerIgnoresLegalFrames(t *testing.T) {
	tool := `{"tool_calls":[{"index":0,"id":"call-a","type":"function","function":{"name":"ping","arguments":"{\"ok\":"}}]}`
	for _, tc := range []struct {
		name   string
		frames []string
	}{
		{"same-frame-tool-and-finish", []string{`{"choices":[{"index":0,"delta":` + tool + `,"finish_reason":"tool_calls"}]}`}},
		{"same-frame-repeated-choice", []string{`{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"},{"index":0,"delta":` + tool + `}]}`}},
		{"other-choice", []string{`{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`, `{"choices":[{"index":1,"delta":` + tool + `}]}`}},
		{"empty-late-tool", []string{`{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`, `{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"","function":{"name":"","arguments":""},"custom":{"input":""}}]}}]}`}},
		{"empty-finish", []string{`{"choices":[{"index":0,"delta":{},"finish_reason":""}]}`, `{"choices":[{"index":0,"delta":` + tool + `}]}`}},
		{"null-finish", []string{`{"choices":[{"index":0,"delta":{},"finish_reason":null}]}`, `{"choices":[{"index":0,"delta":` + tool + `}]}`}},
		{"missing-choice-index", []string{`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`, `{"choices":[{"index":0,"delta":` + tool + `}]}`}},
		{"usage-after-finish", []string{`{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`, `{"choices":[],"usage":{"prompt_tokens":1,"completion_tokens":1}}`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var tracker chatToolFrameOrderTracker
			for _, frame := range tc.frames {
				tracker.observe([]byte(frame), false)
			}
			if got := tracker.status(); got.Anomaly {
				t.Fatalf("legal frame sequence misclassified: %+v", got)
			}
		})
	}
}

func TestChatToolFrameOrderTrackerKeepsFirstAnomalyAndCompletion(t *testing.T) {
	var tracker chatToolFrameOrderTracker
	tracker.observe([]byte(`{"choices":[{"index":0,"delta":{},"finish_reason":"length"}]}`), false)
	tracker.observe([]byte(`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"first-id"}]}}]}`), false)
	tracker.observe([]byte(`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"later"}}]}}]}`), false)
	tracker.observe([]byte("[DONE]"), true)
	got := tracker.status()
	want := ChatToolFrameOrderSide{
		Anomaly:      true,
		Complete:     true,
		ChoiceIndex:  0,
		FinishFrame:  1,
		LateFrame:    2,
		Field:        chatToolFrameOrderFieldID,
		FinishReason: chatToolFrameOrderFinishLength,
	}
	if got != want {
		t.Fatalf("side = %+v, want %+v", got, want)
	}
}

func TestChatToolFrameOrderTrackerFinishReasonIsAllowlisted(t *testing.T) {
	const sentinel = "SYNTHETIC_FINISH_REASON_SENTINEL"
	for _, tc := range []struct {
		reason string
		want   string
	}{
		{`"stop"`, chatToolFrameOrderFinishStop},
		{`"tool_calls"`, chatToolFrameOrderFinishToolCalls},
		{`"length"`, chatToolFrameOrderFinishLength},
		{`"content_filter"`, chatToolFrameOrderFinishContentFilter},
		{`"function_call"`, chatToolFrameOrderFinishFunctionCall},
		{`"` + sentinel + `"`, chatToolFrameOrderFinishOther},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			var tracker chatToolFrameOrderTracker
			tracker.observe([]byte(`{"choices":[{"index":0,"delta":{},"finish_reason":`+tc.reason+`}]}`), false)
			tracker.observe([]byte(`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"late"}]}}]}`), false)
			got := tracker.status()
			if got.FinishReason != tc.want {
				t.Fatalf("finish reason = %q, want %q", got.FinishReason, tc.want)
			}
			if strings.Contains(got.FinishReason, sentinel) {
				t.Fatal("upstream finish reason was retained")
			}
		})
	}
}

func TestChatToolFrameOrderTrackerChoiceStateBounded(t *testing.T) {
	var tracker chatToolFrameOrderTracker
	for i := 0; i < maxChatToolFrameOrderChoices; i++ {
		tracker.observe([]byte(fmt.Sprintf(`{"choices":[{"index":%d,"delta":{},"finish_reason":"stop"}]}`, i)), false)
	}
	tracker.observe([]byte(fmt.Sprintf(`{"choices":[{"index":%d,"delta":{},"finish_reason":"stop"}]}`, maxChatToolFrameOrderChoices)), false)
	tracker.observe([]byte(fmt.Sprintf(`{"choices":[{"index":%d,"delta":{"tool_calls":[{"index":0,"id":"late"}]}}]}`, maxChatToolFrameOrderChoices)), false)
	if got := tracker.status(); got.Anomaly {
		t.Fatalf("bounded tracker accepted a new choice: %+v", got)
	}
	if len(tracker.finishes) > maxChatToolFrameOrderChoices {
		t.Fatalf("choice state grew to %d", len(tracker.finishes))
	}
}

func TestChatToolFrameOrderTrackerRejectsOversizedDataBeforeAllocating(t *testing.T) {
	data := []byte(`{"choices":[` + strings.Repeat(`{"index":0,"delta":{}},`, 8192) + `{"index":0,"delta":{}}]}`)
	var tracker chatToolFrameOrderTracker
	allocs := testing.AllocsPerRun(3, func() {
		tracker = chatToolFrameOrderTracker{}
		tracker.observe(data, false)
	})
	if allocs != 0 {
		t.Fatalf("skipping an oversized frame allocated %.0f times", allocs)
	}
}

func lateToolFrameOrderWire() string {
	return strings.Join([]string{
		`data: {"choices":[{"index":0,"delta":{"content":"first"},"finish_reason":"tool_calls"}]}`,
		`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"late-id","type":"function","function":{"name":"late-name","arguments":"{}"}}]}}]}`,
		`data: {"choices":[],"usage":{"prompt_tokens":1,"completion_tokens":1}}`,
		`data: [DONE]`,
	}, "\n\n") + "\n\n"
}

func TestChatToolFrameOrderRelayIsPassiveAndReportsBothSides(t *testing.T) {
	wire := lateToolFrameOrderWire()
	result, rec := relayOK(t, sseResponse([]byte(wire)), "", testRequestID, true)
	if rec.Body.String() != wire || result.BytesForwarded != int64(len(wire)) || result.TerminalState != TerminalCompleted {
		t.Fatalf("diagnostic changed the relay: bytes=%d body=%q terminal=%s", result.BytesForwarded, rec.Body.String(), result.TerminalState)
	}
	diag := result.ChatToolFrameOrder
	if diag == nil {
		t.Fatal("missing frame-order diagnostic")
	}
	want := ChatToolFrameOrderSide{
		Anomaly:      true,
		Complete:     true,
		ChoiceIndex:  0,
		FinishFrame:  1,
		LateFrame:    2,
		Field:        chatToolFrameOrderFieldID,
		FinishReason: chatToolFrameOrderFinishToolCalls,
	}
	if diag.Ingress != want || diag.Egress != want {
		t.Fatalf("diagnostic = %+v, want both sides %+v", *diag, want)
	}
}

func TestChatToolFrameOrderRelayIgnoresSameFrameToolsAndUsage(t *testing.T) {
	wire := "data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call-a\",\"type\":\"function\",\"function\":{\"name\":\"ping\",\"arguments\":\"{}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\n" +
		"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":1}}\n\ndata: [DONE]\n\n"
	result, rec := relayOK(t, sseResponse([]byte(wire)), "", testRequestID, true)
	if rec.Body.String() != wire {
		t.Fatal("legal same-frame tools or usage frame changed")
	}
	if result.ChatToolFrameOrder != nil {
		t.Fatalf("legal stream produced a diagnostic: %+v", *result.ChatToolFrameOrder)
	}
}

func TestChatToolFrameOrderRelayMarksOnlyIngressWhenFrameIsRejected(t *testing.T) {
	const sentinel = "SYNTHETIC_CUSTOM_INPUT_SENTINEL"
	prefix := "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"first\"},\"finish_reason\":\"tool_calls\"}]}\n\n"
	late := `data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"type":"custom","custom":{"name":"late","input":"` + sentinel + `"}}]}}]}` + "\n\n"
	wire := prefix + late + "data: [DONE]\n\n"
	rec := httptest.NewRecorder()
	result, err := Relay(context.Background(), rec, sseResponse([]byte(wire)), relayOpts("", testRequestID, true))
	if err == nil || result.ErrorCode != CodeUpstreamProtocolMismatch || result.TerminalState != TerminalFailed {
		t.Fatalf("invalid custom tool frame was accepted: result=%+v err=%v", result, err)
	}
	if rec.Body.String() != prefix || strings.Contains(rec.Body.String(), sentinel) {
		t.Fatalf("rejected frame changed committed bytes: %q", rec.Body.String())
	}
	diag := result.ChatToolFrameOrder
	wantIngress := ChatToolFrameOrderSide{
		Anomaly:      true,
		ChoiceIndex:  0,
		FinishFrame:  1,
		LateFrame:    2,
		Field:        chatToolFrameOrderFieldCustomInput,
		FinishReason: chatToolFrameOrderFinishToolCalls,
	}
	wantEgress := ChatToolFrameOrderSide{ChoiceIndex: -1, FinishFrame: -1, LateFrame: -1}
	if diag == nil || diag.Ingress != wantIngress || diag.Egress != wantEgress {
		t.Fatalf("diagnostic = %+v, want ingress-only %+v and unobserved egress %+v", diag, wantIngress, wantEgress)
	}
}

func TestChatToolFrameOrderRelayDoesNotCountFailedFlushAsEgress(t *testing.T) {
	w := &flushFailAtWriter{failAt: 2}
	result, err := Relay(context.Background(), w, sseResponse([]byte(lateToolFrameOrderWire())), relayOpts("", testRequestID, true))
	if err == nil || result.ErrorCode != CodeDownstreamWriteFailed || result.TerminalState != TerminalFailed {
		t.Fatalf("failed flush changed relay result: %+v %v", result, err)
	}
	if diag := result.ChatToolFrameOrder; diag == nil || !diag.Ingress.Anomaly || diag.Egress.Anomaly || diag.Egress.Complete {
		t.Fatalf("failed flush claimed egress: %+v", diag)
	}
}

func TestChatToolFrameOrderRelayBudgetGapIsIncomplete(t *testing.T) {
	prefix := strings.TrimSuffix(lateToolFrameOrderWire(), "data: [DONE]\n\n")
	// The transport accepts this event, but thousands of tool objects are not
	// worth decoding again for a diagnostic.
	large := `data: {"choices":[{"index":0,"delta":{"tool_calls":[` +
		strings.Repeat(`{"index":0},`, 8192) + `{"index":0}]}}]}` + "\n\n"
	wire := prefix + large + "data: [DONE]\n\n"
	result, rec := relayOK(t, sseResponse([]byte(wire)), "", testRequestID, true)
	if rec.Body.String() != wire || result.BytesForwarded != int64(len(wire)) {
		t.Fatal("diagnostic budget changed the relay bytes")
	}
	diag := result.ChatToolFrameOrder
	if diag == nil || !diag.Ingress.Anomaly || !diag.Egress.Anomaly || diag.Ingress.Complete || diag.Egress.Complete {
		t.Fatalf("budget gap lost the known anomaly or claimed complete coverage: %+v", diag)
	}
}

func TestChatToolFrameOrderRelayRejectedDoneIsIncomplete(t *testing.T) {
	prefix := strings.TrimSuffix(lateToolFrameOrderWire(), "data: [DONE]\n\n")
	for _, tc := range []struct{ name, terminal, code string }{
		{"error-event", "event: error\ndata: [DONE]\n\n", CodeStreamFailed},
		{"invalid-utf8", ": \xff\ndata: [DONE]\n\n", CodeUpstreamProtocolMismatch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			result, err := Relay(context.Background(), rec, sseResponse([]byte(prefix+tc.terminal)), relayOpts("", testRequestID, true))
			if err == nil || result.ErrorCode != tc.code || result.TerminalState != TerminalFailed || rec.Body.String() != prefix {
				t.Fatalf("rejected terminal changed relay result: code=%s state=%s err=%v", result.ErrorCode, result.TerminalState, err)
			}
			diag := result.ChatToolFrameOrder
			if diag == nil || !diag.Ingress.Anomaly || !diag.Egress.Anomaly || diag.Ingress.Complete || diag.Egress.Complete {
				t.Fatalf("rejected terminal claimed complete coverage: %+v", diag)
			}
		})
	}
}

func TestChatToolFrameOrderRelaySeesReasoningMappedEgress(t *testing.T) {
	firstData := `{"choices":[{"index":0,"delta":{"thinking":"plan"},"finish_reason":"tool_calls"}]}`
	lateData := `{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"late-id","type":"function","function":{"name":"late-name","arguments":"{}"}}]}}]}`
	firstRaw := "data: " + firstData + "\n\n"
	wire := firstRaw + "data: " + lateData + "\n\ndata: [DONE]\n\n"
	result, rec := relayOK(t, sseResponse([]byte(wire)), "thinking", testRequestID, true)
	mapping := upstream.ReasoningMapping{UpstreamField: "thinking", LocalField: upstream.LocalReasoningField}
	transformed, changed, err := transformEvent([]byte(firstData), mapping)
	if err != nil || !changed {
		t.Fatalf("reasoning transform failed: %v changed=%t", err, changed)
	}
	want := string(replaceDataLines([]byte(firstRaw), transformed)) + "data: " + lateData + "\n\ndata: [DONE]\n\n"
	if rec.Body.String() != want {
		t.Fatal("reasoning path bytes changed")
	}
	diag := result.ChatToolFrameOrder
	if diag == nil || !diag.Ingress.Anomaly || !diag.Egress.Anomaly ||
		diag.Ingress.FinishFrame != 1 || diag.Ingress.LateFrame != 2 ||
		diag.Egress.FinishFrame != 1 || diag.Egress.LateFrame != 2 ||
		diag.Ingress.Field != chatToolFrameOrderFieldID || diag.Egress.Field != chatToolFrameOrderFieldID ||
		!diag.Ingress.Complete || !diag.Egress.Complete {
		t.Fatalf("reasoning egress diagnostic = %+v", diag)
	}
}

func TestChatToolFrameOrderRelaySeesPrivacyReframedEgress(t *testing.T) {
	const original = "SYNTHETIC_FRAME_ORDER_SECRET"
	fixture := newPrivacyWordFixture(t, original)
	masked := fixture.replacement[original]
	wire := string(privacyStreamFrame(t, map[string]any{"content": "first"}, "tool_calls")) +
		string(privacyStreamFrame(t, map[string]any{"tool_calls": []any{map[string]any{"index": 0, "function": map[string]any{"arguments": `{"secret":"` + masked + `"}`}}}}, nil)) +
		string(privacyUsageFrame(t, map[string]any{"prompt_tokens": 1, "completion_tokens": 1})) +
		"data: [DONE]\n\n"
	rec := httptest.NewRecorder()
	result, err := Relay(context.Background(), rec, sseResponse([]byte(wire)), privacyRelayOpts("", testRequestID, true, fixture.restorer))
	if err != nil || result.TerminalState != TerminalCompleted {
		t.Fatalf("privacy relay failed: %+v %v", result, err)
	}
	diag := result.ChatToolFrameOrder
	if diag == nil || !diag.Ingress.Anomaly || !diag.Egress.Anomaly {
		t.Fatalf("privacy diagnostic = %+v", diag)
	}
	wantIngress := ChatToolFrameOrderSide{
		Anomaly:      true,
		Complete:     true,
		ChoiceIndex:  0,
		FinishFrame:  1,
		LateFrame:    2,
		Field:        chatToolFrameOrderFieldArguments,
		FinishReason: chatToolFrameOrderFinishToolCalls,
	}
	if diag.Ingress != wantIngress {
		t.Fatalf("ingress = %+v, want %+v", diag.Ingress, wantIngress)
	}
	if diag.Egress.FinishFrame <= diag.Ingress.FinishFrame || diag.Egress.LateFrame <= diag.Egress.FinishFrame || diag.Egress.Field != chatToolFrameOrderFieldArguments || !diag.Egress.Complete {
		t.Fatalf("privacy-remapped egress = %+v", diag.Egress)
	}
	body := rec.Body.String()
	if !strings.Contains(body, original) || strings.Contains(body, masked) {
		t.Fatal("privacy restoration did not reach the emitted arguments")
	}
}
