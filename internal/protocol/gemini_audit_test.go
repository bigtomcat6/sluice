package protocol

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestGeminiCodecToolsAndFinish(t *testing.T) {
	body := []byte(`{"contents":[
		{"role":"user","parts":[{"text":"List files."}]},
		{"role":"model","parts":[{"functionCall":{"name":"ls","args":{"path":"/"}}},{"functionCall":{"name":"pwd","args":{}}}]},
		{"role":"user","parts":[{"functionResponse":{"name":"ls","response":{"output":"a.txt"}}},{"functionResponse":{"name":"pwd","response":{"output":"/"}}}]},
		{"role":"user","parts":[{"text":"Thanks."}]}],
		"systemInstruction":{"parts":[{"text":"Be brief."}]},
		"tools":[{"functionDeclarations":[
			{"name":"ls","description":"List","parameters":{"type":"OBJECT","properties":{"path":{"type":"STRING"}}}},
			{"name":"pwd","description":"Where","parameters":{"type":"OBJECT","properties":{}}}]}],
		"toolConfig":{"functionCallingConfig":{"mode":"AUTO"}},
		"generationConfig":{"maxOutputTokens":512,"candidateCount":1,"thinkingConfig":{"thinkingBudget":4096}}}`)
	req, lossy, err := DecodeRequest(Gemini, body, RequestOptions{Model: "g", Stream: true, Strict: true})
	if err != nil || len(lossy) != 0 {
		t.Fatalf("decode: %v %v", err, lossy)
	}
	if req.Model != "g" || !req.Stream || textOf(req.System, "\n") != "Be brief." {
		t.Fatalf("wire facts lost: %+v", req)
	}
	if req.MaxTokens == nil || *req.MaxTokens != 512 || req.Reasoning == nil || req.Reasoning.BudgetTokens == nil || *req.Reasoning.BudgetTokens != 4096 {
		t.Fatalf("controls lost: %+v", req)
	}
	if req.ToolChoice == nil || req.ToolChoice.Mode != ToolChoiceAuto {
		t.Fatalf("tool choice: %+v", req.ToolChoice)
	}
	if len(req.Tools) != 2 || !bytes.Contains(req.Tools[0].Parameters, []byte(`"type":"object"`)) {
		t.Fatalf("tools lost: %+v", req.Tools)
	}
	var calls, results []Part
	for _, m := range req.Messages {
		for _, p := range m.Parts {
			switch p.Kind {
			case PartToolCall:
				calls = append(calls, p)
			case PartToolResult:
				results = append(results, p)
			}
		}
	}
	if len(calls) != 2 || calls[0].ID == "" || calls[0].ID == calls[1].ID {
		t.Fatalf("calls: %+v", calls)
	}
	byName := map[string]string{}
	for _, c := range calls {
		byName[c.Name] = c.ID
	}
	for _, r := range results {
		if r.CallID != byName[r.Name] || r.Name == "" {
			t.Fatalf("result association: %+v, calls %+v", r, calls)
		}
	}

	out, _, err := EncodeRequest(Gemini, req, RequestOptions{Strict: true})
	if err != nil {
		t.Fatal(err)
	}
	var wire map[string]json.RawMessage
	if err := json.Unmarshal(out, &wire); err != nil {
		t.Fatal(err)
	}
	if _, ok := wire["model"]; ok {
		t.Fatalf("Gemini body carries a model: %s", out)
	}
	if _, ok := wire["stream"]; ok {
		t.Fatalf("Gemini body carries a stream flag: %s", out)
	}
	if !bytes.Contains(out, []byte(`"functionResponse"`)) || !bytes.Contains(out, []byte(`"functionCall"`)) {
		t.Fatalf("tools lost on encode: %s", out)
	}

	// Numbers in tool arguments keep their exact text.
	precise := []byte(`{"contents":[{"role":"model","parts":[{"functionCall":{"name":"f","args":{"n":9007199254740993}}}]}]}`)
	precReq, _, err := DecodeRequest(Gemini, precise, RequestOptions{Model: "g", Strict: true})
	if err != nil {
		t.Fatal(err)
	}
	precOut, _, err := EncodeRequest(Gemini, precReq, RequestOptions{Strict: true})
	if err != nil || !bytes.Contains(precOut, []byte("9007199254740993")) {
		t.Fatalf("argument precision: %v %s", err, precOut)
	}

	// Ambiguous name/order association fails rather than guessing.
	for name, body := range map[string]string{
		"no_name": `{"contents":[{"role":"model","parts":[{"functionCall":{"name":"a","args":{}}}]},{"role":"user","parts":[{"functionResponse":{"response":{"output":"x"}}}]}]}`,
		"unknown": `{"contents":[{"role":"model","parts":[{"functionCall":{"name":"a","args":{}}}]},{"role":"user","parts":[{"functionResponse":{"name":"zzz","response":{"output":"x"}}}]}]}`,
		"dup_id":  `{"contents":[{"role":"model","parts":[{"functionCall":{"id":"x","name":"a","args":{}}},{"functionCall":{"id":"x","name":"b","args":{}}}]}]}`,
	} {
		t.Run("ambiguous_"+name, func(t *testing.T) {
			if _, _, err := DecodeRequest(Gemini, []byte(body), RequestOptions{Model: "g"}); err == nil {
				t.Fatal("ambiguous association accepted")
			}
		})
	}

	// Finish reasons and blocked prompts.
	for name, tc := range map[string]struct {
		body   string
		finish Finish
	}{
		"tool_calls": {`{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"f","args":{}}}]},"finishReason":"STOP","index":0}],"modelVersion":"m1"}`, FinishToolCalls},
		"stop":       {`{"candidates":[{"content":{"role":"model","parts":[{"text":"Hi"}]},"finishReason":"STOP","index":0}],"modelVersion":"m1"}`, FinishStop},
		"length":     {`{"candidates":[{"content":{"role":"model","parts":[{"text":"Hi"}]},"finishReason":"MAX_TOKENS","index":0}],"modelVersion":"m1"}`, FinishLength},
		"filter":     {`{"candidates":[{"content":{"role":"model","parts":[{"text":"Hi"}]},"finishReason":"SAFETY","index":0}],"modelVersion":"m1"}`, FinishContentFilter},
		"blocked":    {`{"promptFeedback":{"blockReason":"SAFETY"},"modelVersion":"m1"}`, FinishContentFilter},
	} {
		t.Run("finish_"+name, func(t *testing.T) {
			resp, _, err := DecodeResponse(Gemini, []byte(tc.body), ResponseOptions{})
			if err != nil || resp.Finish != tc.finish {
				t.Fatalf("finish: %v %+v", err, resp)
			}
		})
	}
	for name, body := range map[string]string{
		"missing": `{"candidates":[{"content":{"role":"model","parts":[{"text":"Hi"}]},"index":0}],"modelVersion":"m1"}`,
		"unknown": `{"candidates":[{"content":{"role":"model","parts":[{"text":"Hi"}]},"finishReason":"SPARKLE","index":0}],"modelVersion":"m1"}`,
		"failed":  `{"error":{"code":500,"message":"private","status":"INTERNAL"}}`,
		"multi":   `{"candidates":[{},{"index":1}],"modelVersion":"m1"}`,
	} {
		t.Run("response_reject_"+name, func(t *testing.T) {
			if _, _, err := DecodeResponse(Gemini, []byte(body), ResponseOptions{}); err == nil {
				t.Fatal("invalid response accepted")
			}
		})
	}

	// Gemini thinking usage keeps a known input/cache and leaves the total
	// output unknown when thoughts were not reported.
	resp, _, err := DecodeResponse(Gemini, []byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"Hi","thought":true}]},"finishReason":"STOP","index":0}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":3,"cachedContentTokenCount":2}}`), ResponseOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Usage.InputTokens == nil || *resp.Usage.InputTokens != 10 || resp.Usage.CachedTokens == nil || *resp.Usage.CachedTokens != 2 || resp.Usage.OutputTokens != nil {
		t.Fatalf("usage: %+v", resp.Usage)
	}
}

const geminiValidStream = "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"Hé\"}]},\"index\":0}],\"modelVersion\":\"m1\"}\n\n" +
	"data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"llo\"}]},\"index\":0}],\"modelVersion\":\"m1\"}\n\n" +
	"data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"functionCall\":{\"id\":\"call_a\",\"name\":\"get\",\"args\":{\"x\":1}}}]},\"index\":0}],\"modelVersion\":\"m1\"}\n\n" +
	"data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[]},\"finishReason\":\"STOP\",\"index\":0}],\"usageMetadata\":{\"promptTokenCount\":3,\"candidatesTokenCount\":4,\"thoughtsTokenCount\":0},\"modelVersion\":\"m1\"}\n\n"

func TestGeminiCodecStreamAndEOF(t *testing.T) {
	for _, step := range []int{0, 1, 13} {
		d, err := NewDecoder(Gemini)
		if err != nil {
			t.Fatal(err)
		}
		frames := feedDecoder(t, d, []byte(geminiValidStream), step)
		tail, err := d.Close()
		if err != nil {
			t.Fatalf("clean EOF: %v", err)
		}
		frames = append(frames, tail...)
		events := eventsOf(frames)
		if joinedText(events) != "Héllo" || joinedToolArgs(events) != `{"x":1}` {
			t.Fatalf("content: %q %q", joinedText(events), joinedToolArgs(events))
		}
		if finish, ok := lookEvent(events, EventFinish); !ok || finish.Finish != FinishToolCalls {
			t.Fatalf("finish: %+v", finish)
		}
		usage := mergedUsage(events)
		if usage.InputTokens == nil || *usage.InputTokens != 3 || usage.OutputTokens == nil || *usage.OutputTokens != 4 {
			t.Fatalf("usage: %+v", usage)
		}
		if terminalCount(frames) != 1 {
			t.Fatalf("terminal count %d", terminalCount(frames))
		}
	}

	// A usage-only tail after the finish is legal.
	valid := geminiValidStream + "data: {\"usageMetadata\":{\"promptTokenCount\":3,\"candidatesTokenCount\":4,\"thoughtsTokenCount\":0},\"modelVersion\":\"m1\"}\n\n"
	d, _ := NewDecoder(Gemini)
	frames := feedDecoder(t, d, []byte(valid), 0)
	tail, err := d.Close()
	if err != nil {
		t.Fatalf("usage tail: %v", err)
	}
	if terminalCount(append(frames, tail...)) != 1 {
		t.Fatal("usage tail broke the terminal")
	}

	bad := map[string]string{
		"no_finish":     strings.ReplaceAll(geminiValidStream, `"finishReason":"STOP",`, ""),
		"after_finish":  geminiValidStream + "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"more\"}]},\"index\":0}]}\n\n",
		"repeat_finish": geminiValidStream + "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[]},\"finishReason\":\"STOP\",\"index\":0}]}\n\n",
		"error":         "data: {\"error\":{\"code\":500,\"message\":\"private\",\"status\":\"INTERNAL\"}}\n\n",
		"unknown_part":  "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"executableCode\":{}}]},\"index\":0}]}\n\n",
		"bad_usage":     replaceOnce(geminiValidStream, `"candidatesTokenCount":4`, `"candidatesTokenCount":-4`),
	}
	for name, wire := range bad {
		t.Run(name, func(t *testing.T) {
			d, err := NewDecoder(Gemini)
			if err != nil {
				t.Fatal(err)
			}
			_, err = d.Feed([]byte(wire))
			if err == nil {
				_, err = d.Close()
			}
			if name == "bad_usage" {
				if err != nil {
					t.Fatalf("invalid usage failed the stream: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("invalid Gemini stream succeeded")
			}
			if strings.Contains(err.Error(), "private") {
				t.Fatalf("diagnostic leaked: %v", err)
			}
		})
	}

	e, err := NewEncoder(Gemini)
	if err != nil {
		t.Fatal(err)
	}
	var out []byte
	for _, ev := range []Event{
		{Kind: EventStart, Model: "m1"},
		{Kind: EventText, Text: "Hé"},
		{Kind: EventText, Text: "llo"},
		{Kind: EventToolStart, Index: 4, ID: "call_a", Name: "get"},
		{Kind: EventToolArgs, Index: 4, Text: `{"x":1}`},
		{Kind: EventUsage, Usage: Usage{InputTokens: int64p(3), OutputTokens: int64p(4)}},
		{Kind: EventFinish, Finish: FinishToolCalls},
	} {
		wire, err := e.Encode(ev)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, wire...)
	}
	wire, err := e.End()
	if err != nil {
		t.Fatal(err)
	}
	out = append(out, wire...)
	d, _ = NewDecoder(Gemini)
	frames = feedDecoder(t, d, out, 4)
	tail, err = d.Close()
	if err != nil {
		t.Fatalf("encoded Gemini stream: %v\n%s", err, out)
	}
	events := eventsOf(append(frames, tail...))
	if joinedText(events) != "Héllo" || joinedToolArgs(events) != `{"x":1}` {
		t.Fatalf("round trip: %q %q", joinedText(events), joinedToolArgs(events))
	}
	if finish, ok := lookEvent(events, EventFinish); !ok || finish.Finish != FinishToolCalls {
		t.Fatalf("round trip finish: %+v", finish)
	}
}

func TestGeminiCodecRejectsForeignSemantics(t *testing.T) {
	rejected := map[string]string{
		"model_in_body":    `{"model":"m1","contents":[{"role":"user","parts":[{"text":"x"}]}]}`,
		"stream_in_body":   `{"stream":true,"contents":[{"role":"user","parts":[{"text":"x"}]}]}`,
		"code_assist":      `{"model":"m1","request":{"contents":[{"role":"user","parts":[{"text":"x"}]}]}}`,
		"safety":           `{"contents":[{"role":"user","parts":[{"text":"x"}]}],"safetySettings":[{"category":"HARM","threshold":"BLOCK"}]}`,
		"cached_content":   `{"cachedContent":"c","contents":[{"role":"user","parts":[{"text":"x"}]}]}`,
		"generation_extra": `{"contents":[{"role":"user","parts":[{"text":"x"}]}],"generationConfig":{"responseLogprobs":true}}`,
		"candidate_count":  `{"contents":[{"role":"user","parts":[{"text":"x"}]}],"generationConfig":{"candidateCount":2}}`,
		"image_modality":   `{"contents":[{"role":"user","parts":[{"text":"x"}]}],"generationConfig":{"responseModalities":["IMAGE"]}}`,
		"unknown_part":     `{"contents":[{"role":"user","parts":[{"executableCode":{}}]}]}`,
		"file_data":        `{"contents":[{"role":"user","parts":[{"fileData":{"mimeType":"image/png","fileUri":"https://example.com/a.png"}}]}]}`,
		"image_model":      `{"contents":[{"role":"model","parts":[{"inlineData":{"mimeType":"image/png","data":"` + geminiImagePNG64 + `"}}]}]}`,
		"image_system":     `{"contents":[{"role":"user","parts":[{"text":"x"}]}],"systemInstruction":{"parts":[{"inlineData":{"mimeType":"image/png","data":"` + geminiImagePNG64 + `"}}]}}`,
		"image_signature":  `{"contents":[{"role":"user","parts":[{"inlineData":{"mimeType":"image/png","data":"` + geminiImagePNG64 + `"},"thoughtSignature":"SIG"}]}]}`,
		"bad_args":         `{"contents":[{"role":"model","parts":[{"functionCall":{"name":"f","args":[]}}]}]}`,
		"builtin_tool":     `{"contents":[{"role":"user","parts":[{"text":"x"}]}],"tools":[{"googleSearch":{}}]}`,
		"unknown_top":      `{"contents":[{"role":"user","parts":[{"text":"x"}]}],"labels":{"a":"b"}}`,
	}
	for name, body := range rejected {
		t.Run(name, func(t *testing.T) {
			if _, _, err := DecodeRequest(Gemini, []byte(body), RequestOptions{Model: "g"}); err == nil {
				t.Fatal("unaudited Gemini request accepted")
			}
		})
	}

	// A foreign thinking signature is dropped before the Gemini guard: Gemini
	// cannot replay another protocol's signed thinking, and the request still
	// carries the conversation. The text has no Gemini history shape either.
	signed := Request{
		Model: "g",
		Messages: []Message{{
			Role:  RoleAssistant,
			Parts: []Part{{Kind: PartThinking, Text: "TH", Signature: "SIG", Origin: AnthropicMessages}},
		}},
	}
	outSigned, lossSigned, err := EncodeRequest(Gemini, &signed, RequestOptions{Strict: true})
	if err != nil {
		t.Fatalf("foreign thinking signature was refused: %v", err)
	}
	if bytes.Contains(outSigned, []byte("SIG")) || bytes.Contains(outSigned, []byte("TH")) {
		t.Fatalf("foreign thinking crossed into Gemini: %s", outSigned)
	}
	eqStrings(t, "gemini foreign thinking loss", lossSigned, []string{LossThinking, LossThinkingSignature})
	brokenArgs := Request{
		Model:    "g",
		Messages: []Message{{Role: RoleUser, Parts: []Part{{Kind: PartText, Text: "x"}}}, {Role: RoleAssistant, Parts: []Part{{Kind: PartToolCall, ID: "c", Name: "f", ArgsText: "{"}}}},
	}
	if _, _, err := EncodeRequest(Gemini, &brokenArgs, RequestOptions{}); err == nil {
		t.Fatal("unrepresentable tool arguments were repaired")
	}

	// No skip-signature sentinel is invented for foreign tool history.
	chat := []byte(`{"model":"m1","messages":[{"role":"user","content":"x"},{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":"{}"}}]}]}`)
	out, err := ConvertRequest(OpenAIChat, Gemini, chat, RequestOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(out.Body, []byte("skip_thought_signature_validator")) {
		t.Fatalf("invented Gemini signature sentinel: %s", out.Body)
	}

	// Interleaving arguments after a call has already been flushed fails.
	e, err := NewEncoder(Gemini)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Encode(Event{Kind: EventStart, Model: "m1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Encode(Event{Kind: EventToolStart, Index: 0, ID: "a", Name: "one"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Encode(Event{Kind: EventText, Text: "x"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Encode(Event{Kind: EventToolArgs, Index: 0, Text: `{}`}); err == nil {
		t.Fatal("arguments for a closed Gemini call were accepted")
	}

	// Signed Gemini output cannot cross into a Messages client.
	gem := []byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"TH","thought":true,"thoughtSignature":"GSIG"},{"text":"Hi"}]},"finishReason":"STOP","index":0}],"modelVersion":"m1"}`)
	if _, err := ConvertResponse(Gemini, AnthropicMessages, gem, ResponseOptions{}); err == nil {
		t.Fatal("Gemini signature crossed into Messages")
	}

	if wire := EncodeError(Gemini, 429, ErrorInfo{Type: "rate_limit", Message: "safe"}); !bytes.Contains(wire, []byte(`"status":"RESOURCE_EXHAUSTED"`)) || !bytes.Contains(wire, []byte(`"code":429`)) {
		t.Fatalf("error envelope: %s", wire)
	}
}

// A user inline image is inside the audited request closure; response and
// stream media remain outside it.
func TestGeminiCodecInlineImageAudit(t *testing.T) {
	inline := geminiImageInline("image/png", geminiImagePNG64)
	body := geminiImageUserRequest(`{"text":"look"},{"inlineData":` + inline + `}`)
	req, lossy, err := DecodeRequest(Gemini, body, RequestOptions{Model: "g", Strict: true})
	if err != nil || len(lossy) != 0 {
		t.Fatalf("decode: %v %v", err, lossy)
	}
	if len(req.Messages) != 1 || len(req.Messages[0].Parts) != 2 {
		t.Fatalf("request changed: %#v", req.Messages)
	}
	p := req.Messages[0].Parts[1]
	if p.Kind != PartImage || p.MediaType != "image/png" || p.Data != geminiImagePNG64 || p.URL != "" || p.Detail != "" {
		t.Fatalf("inline image changed: %#v", p)
	}
	out, _, err := EncodeRequest(Gemini, req, RequestOptions{Strict: true})
	if err != nil || !bytes.Contains(out, []byte(geminiImagePNG64)) {
		t.Fatalf("encode: %v %s", err, out)
	}

	response := geminiImageOutput(`{"inlineData":` + inline + `}`)
	if _, _, err := DecodeResponse(Gemini, response, ResponseOptions{}); err == nil {
		t.Fatal("response image was admitted")
	}
	d, _ := NewDecoder(Gemini)
	wire := append([]byte("data: "), response...)
	wire = append(wire, '\n', '\n')
	_, err = d.Feed(wire)
	if err == nil {
		_, err = d.Close()
	}
	if err == nil {
		t.Fatal("stream image was admitted")
	}
}
