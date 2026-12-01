package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/protocol"
	"sluice/internal/upstream"
)

// responsesRelay sends one official-style Responses body through the production
// Relay entry with Responses as both the upstream and the client protocol.
func responsesRelay(t *testing.T, body []byte, stream bool, thinking upstream.ThinkingSendRequirement) (RelayResult, []byte) {
	t.Helper()
	var resp *http.Response
	if stream {
		resp = nativeStreamResponse(t, protocol.OpenAIResponses, body, false)
	} else {
		resp = jsonResponse(body)
	}
	rec := httptest.NewRecorder()
	result, err := Relay(context.Background(), rec, resp, RelayOptions{
		RequestID:           testRequestID,
		ProviderID:          "official-responses",
		ExpectedStream:      stream,
		ClientProtocol:      protocol.OpenAIResponses,
		UpstreamProtocol:    protocol.OpenAIResponses,
		ThinkingRequirement: thinking,
	})
	if err != nil || result.TerminalState != TerminalCompleted {
		t.Fatalf("relay terminal=%s error=%v result=%+v", result.TerminalState, err, result)
	}
	return result, rec.Body.Bytes()
}

func responsesRawOutput(t *testing.T, body []byte) []json.RawMessage {
	t.Helper()
	var top struct {
		Output []json.RawMessage `json:"output"`
	}
	if err := json.Unmarshal(body, &top); err != nil {
		t.Fatalf("client response is not JSON: %v\n%s", err, body)
	}
	return top.Output
}

func responsesStreamOutput(t *testing.T, body []byte) []json.RawMessage {
	t.Helper()
	var addedIDs []string
	var done []json.RawMessage
	completed := 0
	for _, line := range strings.Split(string(body), "\n") {
		data, ok := strings.CutPrefix(line, "data: ")
		if !ok {
			continue
		}
		var event struct {
			Type     string          `json:"type"`
			Index    int             `json:"output_index"`
			Item     json.RawMessage `json:"item"`
			Response struct {
				Output []json.RawMessage `json:"output"`
			} `json:"response"`
		}
		if json.Unmarshal([]byte(data), &event) != nil {
			continue
		}
		switch event.Type {
		case "response.output_item.added", "response.output_item.done":
			var item struct{ ID string }
			if err := json.Unmarshal(event.Item, &item); err != nil || item.ID == "" {
				t.Fatalf("invalid streamed item: %s", data)
			}
			if event.Type == "response.output_item.added" {
				if event.Index != len(addedIDs) {
					t.Fatalf("unexpected added item index: %s", data)
				}
				addedIDs = append(addedIDs, item.ID)
				done = append(done, nil)
			} else {
				if event.Index != completed || event.Index >= len(done) || addedIDs[event.Index] != item.ID {
					t.Fatalf("out-of-order, duplicate or changed item identity: %s", data)
				}
				done[event.Index] = event.Item
				completed++
			}
		case "response.completed":
			if len(done) != len(event.Response.Output) {
				t.Fatalf("item completion count differs from final snapshot: %s", body)
			}
			for i, item := range event.Response.Output {
				if !bytes.Equal(done[i], item) {
					t.Fatalf("completed item %d = %s, final = %s", i, done[i], item)
				}
			}
			return done
		}
	}
	t.Fatalf("client stream has no completed response: %s", body)
	return nil
}

func responsesDecodedParts(t *testing.T, body []byte) *protocol.Response {
	t.Helper()
	resp, _, err := protocol.DecodeResponse(protocol.OpenAIResponses, body, protocol.ResponseOptions{Strict: true})
	if err != nil {
		t.Fatalf("client response does not decode strictly: %v\n%s", err, body)
	}
	return resp
}

func TestResponsesOfficialFixturesThroughRelay(t *testing.T) {
	cases := []struct {
		name            string
		fixture         string
		text            string
		phase           string
		opaque          string
		calls           int
		transformations []string
	}{
		{
			name: "text", fixture: "text-response.json",
			text:  "Under a quilt of moonlight, a drowsy unicorn wandered through quiet meadows.",
			phase: "final_answer",
		},
		{
			name: "function", fixture: "function-response.json",
			text: "I will check both cities.", phase: "commentary",
			opaque: "SYNTHETIC_ENCRYPTED_REASONING_FUNCTION",
			calls:  2, transformations: []string{"model_mismatch"},
		},
		{
			name: "reasoning", fixture: "reasoning-response.json",
			text: "I found the likely bug in the parser.", phase: "commentary",
			opaque:          "SYNTHETIC_ENCRYPTED_REASONING",
			transformations: []string{"turn_boundary"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := wireFixture(t, "openai-responses/"+tc.fixture)
			result, out := responsesRelay(t, body, false, upstream.ThinkingSendUnset)
			resp := responsesDecodedParts(t, out)

			var text string
			var phase string
			var hasPhase bool
			var opaque string
			calls := 0
			for _, part := range resp.Parts {
				switch part.Kind {
				case protocol.PartText:
					text += part.Text
					phase, hasPhase = part.Phase, part.HasPhase
				case protocol.PartThinking:
					opaque = part.Opaque
				case protocol.PartToolCall:
					calls++
				}
			}
			if text != tc.text || phase != tc.phase || !hasPhase || opaque != tc.opaque || calls != tc.calls {
				t.Fatalf("relayed parts text=%q phase=%q/%v opaque=%q calls=%d\n%s",
					text, phase, hasPhase, opaque, calls, out)
			}
			if len(result.InputTransformations) != len(tc.transformations) {
				t.Fatalf("input transformations = %v want %v", result.InputTransformations, tc.transformations)
			}
			for i := range tc.transformations {
				if result.InputTransformations[i] != tc.transformations[i] {
					t.Fatalf("input transformations = %v want %v", result.InputTransformations, tc.transformations)
				}
			}
		})
	}

	t.Run("stream", func(t *testing.T) {
		body := wireFixture(t, "openai-responses/stream-response.sse")
		result, out := responsesRelay(t, body, true, upstream.ThinkingSendUnset)
		if len(result.InputTransformations) != 1 || result.InputTransformations[0] != "organization_mismatch" {
			t.Fatalf("stream input transformations = %v", result.InputTransformations)
		}

		decoder, err := protocol.NewDecoder(protocol.OpenAIResponses)
		if err != nil {
			t.Fatal(err)
		}
		frames, err := decoder.Feed(out)
		if err != nil {
			t.Fatalf("client stream decode: %v\n%s", err, out)
		}
		tail, err := decoder.Close()
		if err != nil {
			t.Fatalf("client stream close: %v", err)
		}
		frames = append(frames, tail...)
		events := eventsOfFrames(frames)
		// The relay preserves the upstream deltas; the client observes the same
		// text split into two events, each carrying the item's phase.
		text, ok := responsesStreamText(events)
		if !ok || text != "Checking the weather." {
			t.Fatalf("stream text = %q", text)
		}
		opaque, ok := lookEventKind(events, protocol.EventOpaque)
		if !ok || opaque.Text != "SYNTHETIC_ENCRYPTED_REASONING_STREAM" || opaque.ID != "rs_stream_synthetic" {
			t.Fatalf("stream opaque event = %+v", opaque)
		}
		if finish, ok := lookEventKind(events, protocol.EventFinish); !ok || finish.Finish != protocol.FinishToolCalls {
			t.Fatalf("stream finish = %+v", finish)
		}
	})

	t.Run("builtin tool rejected", func(t *testing.T) {
		body := wireFixture(t, "openai-responses/builtin-tool-response.json")
		rec := httptest.NewRecorder()
		result, err := Relay(context.Background(), rec, jsonResponse(body), RelayOptions{
			RequestID:        testRequestID,
			ProviderID:       "official-responses",
			ClientProtocol:   protocol.OpenAIResponses,
			UpstreamProtocol: protocol.OpenAIResponses,
		})
		if err == nil || result.ErrorCode != CodeUpstreamProtocolMismatch || result.TerminalState != TerminalFailed {
			t.Fatalf("builtin tool output accepted: result=%+v err=%v", result, err)
		}
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("builtin tool status = %d", rec.Code)
		}
	})
}

// responsesStreamText concatenates the delivered text deltas and requires every
// non-empty delta to carry the same preserved phase.
func responsesStreamText(events []protocol.Event) (string, bool) {
	var text strings.Builder
	phase, hasPhase := "", false
	for _, event := range events {
		if event.Kind != protocol.EventText || event.Text == "" {
			continue
		}
		if !event.HasPhase || event.Phase != "commentary" {
			return "", false
		}
		phase, hasPhase = event.Phase, event.HasPhase
		text.WriteString(event.Text)
	}
	return text.String(), hasPhase && phase == "commentary"
}

func eventsOfFrames(frames []protocol.Frame) []protocol.Event {
	var out []protocol.Event
	for _, frame := range frames {
		out = append(out, frame.Events...)
	}
	return out
}

func lookEventKind(events []protocol.Event, kind protocol.EventKind) (protocol.Event, bool) {
	for _, event := range events {
		if event.Kind == kind {
			return event, true
		}
	}
	return protocol.Event{}, false
}

// responsesSecondTurnBody appends the delivered output items and one tool
// result, exactly as a stateless Responses client would replay them.
func responsesSecondTurnBody(t *testing.T, output []json.RawMessage, stream bool) []byte {
	t.Helper()
	input := make([]any, 0, len(output)+1)
	for _, item := range output {
		input = append(input, item)
	}
	for _, item := range output {
		var call struct {
			Type   string `json:"type"`
			CallID string `json:"call_id"`
		}
		if json.Unmarshal(item, &call) != nil || call.Type != "function_call" {
			continue
		}
		input = append(input, map[string]any{
			"type": "function_call_output", "call_id": call.CallID, "output": "synthetic result",
		})
	}
	body, err := json.Marshal(map[string]any{
		"model":     "build",
		"stream":    stream,
		"input":     input,
		"reasoning": map[string]string{"effort": "high"},
	})
	if err != nil {
		t.Fatal(err)
	}
	return body
}

type responsesSecondTurnWant struct {
	reasoningID string
	opacity     string
	summaryText string
	messageID   string
	phase       any
	calls       []responsesSecondTurnCall
}

type responsesSecondTurnCall struct {
	callID, name, arguments string
}

// responsesValidateSecondTurn validates the bytes a strict fake upstream
// receives on turn two: ordering, reasoning identity and encrypted content,
// assistant phase, the summary array shape, every tool call and result, and
// store:false. It returns an error rather than calling t.Fatal because it runs
// in the fake upstream handler goroutine.
func responsesValidateSecondTurn(body []byte, want responsesSecondTurnWant) error {
	var req struct {
		Model string           `json:"model"`
		Store *bool            `json:"store"`
		Input []map[string]any `json:"input"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return fmt.Errorf("second turn is not JSON: %w", err)
	}
	if req.Model != "gpt-5.5" {
		return fmt.Errorf("second turn model = %q", req.Model)
	}
	if req.Store == nil || *req.Store {
		return fmt.Errorf("second turn does not set store:false: %s", body)
	}

	var reasoning, message map[string]any
	var calls, outputs []map[string]any
	reasoningAt, messageAt, firstCallAt, firstOutputAt := -1, -1, -1, -1
	for i, item := range req.Input {
		kind, _ := item["type"].(string)
		switch kind {
		case "reasoning":
			reasoning, reasoningAt = item, i
		case "message":
			if item["role"] == "assistant" {
				message, messageAt = item, i
			}
		case "function_call":
			if firstCallAt < 0 {
				firstCallAt = i
			}
			calls = append(calls, item)
		case "function_call_output":
			if firstOutputAt < 0 {
				firstOutputAt = i
			}
			outputs = append(outputs, item)
		}
	}
	if reasoningAt < 0 || messageAt < 0 || len(calls) == 0 || len(outputs) == 0 {
		return fmt.Errorf("second turn is incomplete: %s", body)
	}
	if reasoningAt > messageAt || messageAt > firstCallAt || firstCallAt > firstOutputAt {
		return fmt.Errorf("second turn order changed: reasoning=%d message=%d call=%d output=%d\n%s",
			reasoningAt, messageAt, firstCallAt, firstOutputAt, body)
	}
	if len(req.Input) != 2+len(want.calls)+len(want.calls) {
		return fmt.Errorf("second turn item count = %d: %s", len(req.Input), body)
	}

	if reasoning["id"] != want.reasoningID || reasoning["encrypted_content"] != want.opacity {
		return fmt.Errorf("reasoning replay = %#v", reasoning)
	}
	summary, ok := reasoning["summary"].([]any)
	if !ok {
		return fmt.Errorf("reasoning summary is not an array: %#v", reasoning["summary"])
	}
	if want.summaryText == "" {
		if len(summary) != 0 {
			return fmt.Errorf("empty reasoning summary = %#v", summary)
		}
	} else {
		if len(summary) != 1 {
			return fmt.Errorf("reasoning summary = %#v", summary)
		}
		if entry, _ := summary[0].(map[string]any); entry["type"] != "summary_text" || entry["text"] != want.summaryText {
			return fmt.Errorf("reasoning summary entry = %#v", summary[0])
		}
	}
	if phase, ok := message["phase"]; !ok || phase != want.phase {
		return fmt.Errorf("assistant phase = %#v (present=%t), want %#v", phase, ok, want.phase)
	}
	if want.messageID != "" && message["id"] != want.messageID {
		return fmt.Errorf("assistant id = %#v, want %q", message["id"], want.messageID)
	}

	if len(calls) != len(want.calls) || len(outputs) != len(want.calls) {
		return fmt.Errorf("second turn calls=%d outputs=%d want %d", len(calls), len(outputs), len(want.calls))
	}
	for i, call := range want.calls {
		got := calls[i]
		if got["call_id"] != call.callID || got["name"] != call.name || got["arguments"] != call.arguments {
			return fmt.Errorf("call %d replay = %#v", i, got)
		}
		output := outputs[i]
		if output["call_id"] != call.callID || output["output"] != "synthetic result" {
			return fmt.Errorf("output %d replay = %#v", i, output)
		}
	}
	return nil
}

// responsesFakeUpstream is a strict HTTP upstream for turn two. It validates the
// production-prepared request bytes before answering with one official-style
// client-visible response.
func responsesFakeUpstream(t *testing.T, response []byte, stream bool, validate func([]byte) error) *httptest.Server {
	t.Helper()
	descriptor, ok := protocol.Lookup(protocol.OpenAIResponses)
	if !ok {
		t.Fatal("missing Responses descriptor")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/responses" {
			http.Error(w, "unexpected target", http.StatusNotFound)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if err := validate(body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if stream {
			w.Header().Set("Content-Type", descriptor.StreamContentType)
		} else {
			w.Header().Set("Content-Type", "application/json")
		}
		_, _ = w.Write(response)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestResponsesOfficialTwoTurnReplay(t *testing.T) {
	for _, tc := range []struct {
		name        string
		stream      bool
		fixture     string
		reasoningID string
		opacity     string
		summary     string
		calls       []responsesSecondTurnCall
		latePhase   string
	}{
		{
			name: "nonstream", fixture: "function-response.json",
			reasoningID: "rs_function_synthetic",
			opacity:     "SYNTHETIC_ENCRYPTED_REASONING_FUNCTION",
			summary:     "The user asked for the weather, so call get_weather.",
			calls: []responsesSecondTurnCall{
				{"call_12345xyz", "get_weather", `{"location":"Paris, France"}`},
				{"call_67890abc", "get_weather", `{"location":"Bogotá, Colombia"}`},
			},
		},
		{
			name: "stream_final_null", stream: true, fixture: "stream-response.sse", latePhase: "final",
			reasoningID: "rs_stream_synthetic",
			opacity:     "SYNTHETIC_ENCRYPTED_REASONING_STREAM",
			summary:     "The user wants the weather.",
			calls: []responsesSecondTurnCall{
				{"call_stream_synthetic", "get_weather", `{"location":"Paris, France"}`},
			},
		},
		{
			name: "stream_done_string", stream: true, fixture: "stream-response.sse", latePhase: "done",
			reasoningID: "rs_stream_synthetic",
			opacity:     "SYNTHETIC_ENCRYPTED_REASONING_STREAM",
			summary:     "The user wants the weather.",
			calls: []responsesSecondTurnCall{
				{"call_stream_synthetic", "get_weather", `{"location":"Paris, France"}`},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first := wireFixture(t, "openai-responses/"+tc.fixture)
			var phase any = "commentary"
			if tc.latePhase == "done" {
				first = bytes.Replace(first, []byte(`,"phase":"commentary"`), nil, 1)
			}
			if tc.latePhase == "final" {
				// Move reasoning item.done after the first assistant delta. Both
				// items must keep their slots, including the later phase override.
				frames := bytes.Split(first, []byte("\n\n"))
				if len(frames) < 12 || !bytes.Contains(frames[7], []byte(`"encrypted_content"`)) ||
					!bytes.Contains(frames[10], []byte(`"delta":"Checking "`)) {
					t.Fatal("unexpected streaming fixture layout")
				}
				reasoningDone := frames[7]
				copy(frames[7:10], frames[8:11])
				frames[10] = reasoningDone
				for i, old := range []int{8, 9, 10, 7} {
					frames[7+i] = bytes.Replace(frames[7+i], fmt.Appendf(nil, `"sequence_number":%d,`, old), fmt.Appendf(nil, `"sequence_number":%d,`, 7+i), 1)
				}
				frames[len(frames)-2] = bytes.Replace(frames[len(frames)-2], []byte(`"phase":"commentary"`), []byte(`"phase":null`), 1)
				first = bytes.Join(frames, []byte("\n\n"))
				phase = nil
			}
			proof, out := responsesRelay(t, first, tc.stream, upstream.ThinkingSendRequired)
			if !proof.ThinkingChecked || proof.Thinking != ThinkingObserved {
				t.Fatal("official response did not supply thinking evidence")
			}
			var output []json.RawMessage
			if tc.stream {
				output = responsesStreamOutput(t, out)
				if len(output) != 3 || !bytes.Contains(output[1], []byte(`"text":"Checking the weather."`)) {
					t.Fatalf("stream lost assistant text or changed item order: %s", out)
				}
			} else {
				output = responsesRawOutput(t, out)
			}
			request := responsesSecondTurnBody(t, output, tc.stream)
			converted, err := protocol.ConvertRequest(protocol.OpenAIResponses, protocol.OpenAIResponses, request, protocol.RequestOptions{Strict: true})
			if err != nil {
				t.Fatalf("second turn request: %v\n%s", err, request)
			}
			if len(converted.Lossy) != 0 {
				t.Fatalf("second turn lost %v", converted.Lossy)
			}

			want := responsesSecondTurnWant{
				reasoningID: tc.reasoningID, opacity: tc.opacity,
				summaryText: tc.summary, calls: tc.calls, phase: phase,
			}
			if tc.stream {
				want.messageID = "msg_stream_synthetic"
			}
			secondFixture := "text-response.json"
			if tc.stream {
				secondFixture = "stream-response.sse"
			}
			srv := responsesFakeUpstream(t, wireFixture(t, "openai-responses/"+secondFixture), tc.stream, func(body []byte) error {
				return responsesValidateSecondTurn(body, want)
			})
			route := configured.Route{
				ModelID: "gpt-5.5", API: "openai-responses", BaseURL: srv.URL,
				UpstreamModel: "gpt-5.5", Limit: configured.Limit{Output: 4096},
			}
			validated, err := ValidateNativeRequest(configured.RequestContext{Protocol: protocol.OpenAIResponses}, request)
			if err != nil {
				t.Fatalf("validate second turn: %v", err)
			}
			selected, err := ValidateSelectedRequestResult(validated, route)
			if err != nil || selected.Thinking != upstream.ThinkingSendRequired {
				t.Fatalf("select second turn: thinking=%v err=%v", selected.Thinking, err)
			}
			prepared, err := upstream.PrepareNativeRequest(route, selected.Body, tc.stream, "SYNTHETIC_CREDENTIAL", "synthetic-session-hmac")
			if err != nil {
				t.Fatalf("prepare second turn: %v", err)
			}
			httpRequest, err := http.NewRequest(http.MethodPost, prepared.URL, bytes.NewReader(prepared.Body))
			if err != nil {
				t.Fatal(err)
			}
			httpRequest.Header = prepared.Header
			rawResponse, err := srv.Client().Do(httpRequest)
			if err != nil {
				t.Fatalf("second turn send: %v", err)
			}
			defer rawResponse.Body.Close()
			if rawResponse.StatusCode != http.StatusOK {
				failure, _ := io.ReadAll(rawResponse.Body)
				t.Fatalf("fake upstream rejected the second turn: %s", failure)
			}

			result, err := Relay(context.Background(), httptest.NewRecorder(), rawResponse, RelayOptions{
				RequestID:           testRequestID,
				ProviderID:          "official-responses",
				ExpectedStream:      tc.stream,
				ClientProtocol:      protocol.OpenAIResponses,
				UpstreamProtocol:    protocol.OpenAIResponses,
				ThinkingRequirement: selected.Thinking,
				ThinkingConfirmed:   true,
			})
			if err != nil || result.TerminalState != TerminalCompleted {
				t.Fatalf("second turn relay terminal=%s error=%v result=%+v", result.TerminalState, err, result)
			}
		})
	}
}
