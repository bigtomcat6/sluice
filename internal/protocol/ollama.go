package protocol

import (
	"encoding/json"
	"time"
)

// ollamaCodec is Ollama's native chat API (POST /api/chat). Streaming is the
// default when the request omits stream; a stream is NDJSON lines ending in
// one {"done": true} line.
type ollamaCodec struct{}

// ollamaEfforts is the verified think-string vocabulary. A value outside it has
// no exact Ollama spelling and is refused instead of approximated.
var ollamaEfforts = map[string]bool{
	"low": true, "medium": true, "high": true,
}

var ollamaOptionKeys = samplingKeys{
	temperature: "temperature", topP: "top_p", topK: "top_k", seed: "seed",
	presence: "presence_penalty", frequency: "frequency_penalty",
}

func (ollamaCodec) decodeRequest(body []byte, ctx *requestContext) (*Request, error) {
	top, err := decodeObject(body, "request")
	if err != nil {
		return nil, err
	}
	l := ctx.losses
	f := newFields(top)
	req := &Request{Stream: true}
	if raw, ok := f.take("model"); ok {
		if req.Model, err = decodeString(raw, "model"); err != nil {
			return nil, err
		}
	}
	if raw, ok := f.take("stream"); ok {
		if req.Stream, err = decodeBool(raw, "stream"); err != nil {
			return nil, err
		}
	}
	rawMessages, ok := f.take("messages")
	if !ok {
		return nil, invalidf("messages is required")
	}
	messages, err := decodeArray(rawMessages, "messages")
	if err != nil {
		return nil, err
	}
	if len(messages) == 0 {
		return nil, invalidf("messages must not be empty")
	}
	for _, raw := range messages {
		if err := decodeOllamaMessage(raw, req, l); err != nil {
			return nil, err
		}
	}
	if raw, ok := f.take("tools"); ok {
		if req.Tools, err = decodeOllamaTools(raw); err != nil {
			return nil, err
		}
	}
	if raw, ok := f.take("format"); ok {
		switch firstByte(raw) {
		case '"':
			format, err := decodeString(raw, "format")
			if err != nil {
				return nil, err
			}
			if format == "json" {
				req.ResponseFormat = &ResponseFormat{Type: FormatJSONObject}
			} else {
				return nil, invalidf("format is not recognized")
			}
		case '{':
			req.ResponseFormat = &ResponseFormat{Type: FormatJSONSchema, Schema: raw}
		default:
			return nil, invalidf("format must be a string or a schema object")
		}
	}
	if raw, ok := f.take("options"); ok {
		options, err := decodeObject(raw, "options")
		if err != nil {
			return nil, err
		}
		of := newFields(options)
		if err := decodeSampling(of, req, ollamaOptionKeys); err != nil {
			return nil, err
		}
		if req.MaxTokens, err = options.optInt("num_predict", "num_predict"); err != nil {
			return nil, err
		}
		of.take("num_predict")
		if req.MaxTokens != nil && *req.MaxTokens < 0 {
			return nil, invalidf("num_predict must not be negative")
		}
		if raw, ok := of.take("stop"); ok {
			if req.Stop, err = decodeStop(raw); err != nil {
				return nil, err
			}
		}
		if keys := of.rest(); len(keys) > 0 {
			return nil, unsupportedf("options contains an unsupported field")
		}
	}
	if raw, ok := f.take("think"); ok {
		if firstByte(raw) == '"' {
			level, err := decodeString(raw, "think")
			if err != nil {
				return nil, err
			}
			effort, err := normalizeEffort(level)
			if err != nil {
				return nil, err
			}
			req.Reasoning = &Reasoning{Effort: effort}
		} else {
			on, err := decodeBool(raw, "think")
			if err != nil {
				return nil, err
			}
			req.Reasoning = &Reasoning{Disabled: !on}
		}
	}
	if keys := f.rest(); len(keys) > 0 {
		return nil, unsupportedf("request contains an unsupported field")
	}
	if err := assignToolCallIDs(req.Messages); err != nil {
		return nil, err
	}
	return req, nil
}

func decodeOllamaMessage(raw json.RawMessage, req *Request, l *losses) error {
	m, err := decodeObject(raw, "message")
	if err != nil {
		return err
	}
	role, err := m.requiredStr("role", "message role")
	if err != nil {
		return err
	}
	switch role {
	case "system":
		if len(restOf(m, "role", "content")) > 0 {
			return unsupportedf("system message contains an unsupported field")
		}
		content, ok := m.get("content")
		if !ok {
			return invalidf("system message content is required")
		}
		text, err := decodeString(content, "message content")
		if err != nil {
			return err
		}
		if len(req.Messages) > 0 {
			if err := l.add(LossSystemPosition); err != nil {
				return err
			}
		}
		req.System = append(req.System, Part{Kind: PartText, Text: text})
	case "user":
		if len(restOf(m, "role", "content", "images")) > 0 {
			return unsupportedf("user message contains an unsupported field")
		}
		if rawImages, ok := m.get("images"); ok {
			images, err := decodeArray(rawImages, "images")
			if err != nil {
				return err
			}
			if len(images) > 0 {
				return unsupportedf("multimodal content cannot be converted")
			}
		}
		content, ok := m.get("content")
		if !ok {
			return invalidf("user message content is required")
		}
		text, err := decodeString(content, "message content")
		if err != nil {
			return err
		}
		var parts []Part
		if text != "" {
			parts = append(parts, Part{Kind: PartText, Text: text})
		}
		if len(parts) > 0 {
			req.Messages = append(req.Messages, Message{Role: RoleUser, Parts: parts})
		}
	case "assistant":
		if len(restOf(m, "role", "content", "thinking", "tool_calls")) > 0 {
			return unsupportedf("assistant message contains an unsupported field")
		}
		var parts []Part
		thinking, err := m.str("thinking", "message thinking")
		if err != nil {
			return err
		}
		if thinking != "" {
			parts = append(parts, Part{Kind: PartThinking, Text: thinking})
		}
		content, err := m.str("content", "message content")
		if err != nil {
			return err
		}
		if content != "" {
			parts = append(parts, Part{Kind: PartText, Text: content})
		}
		calls, err := decodeOllamaToolCalls(m)
		if err != nil {
			return err
		}
		parts = append(parts, calls...)
		if len(parts) > 0 {
			req.Messages = appendAssistantParts(req.Messages, parts...)
		}
	case "tool":
		if len(restOf(m, "role", "content", "tool_name", "tool_call_id")) > 0 {
			return unsupportedf("tool message contains an unsupported field")
		}
		content, err := m.str("content", "message content")
		if err != nil {
			return err
		}
		name, err := m.str("tool_name", "tool_name")
		if err != nil {
			return err
		}
		callID, err := m.str("tool_call_id", "tool_call_id")
		if err != nil {
			return err
		}
		if callID == "" && name == "" {
			return invalidf("tool message names no tool call")
		}
		part := Part{Kind: PartToolResult, CallID: callID, Name: name, Content: []Part{{Kind: PartText, Text: content}}}
		if n := len(req.Messages); n > 0 && endsWithToolResult(req.Messages[n-1]) {
			req.Messages[n-1].Parts = append(req.Messages[n-1].Parts, part)
		} else {
			req.Messages = append(req.Messages, Message{Role: RoleUser, Parts: []Part{part}})
		}
	default:
		return invalidf("message role is not recognized")
	}
	return nil
}

func decodeOllamaToolCalls(m object) ([]Part, error) {
	raw, ok := m.get("tool_calls")
	if !ok {
		return nil, nil
	}
	items, err := decodeArray(raw, "tool_calls")
	if err != nil {
		return nil, err
	}
	var parts []Part
	for _, rawCall := range items {
		call, err := decodeObject(rawCall, "tool call")
		if err != nil {
			return nil, err
		}
		kind, err := call.str("type", "tool call type")
		if err != nil {
			return nil, err
		}
		if kind != "" && kind != "function" {
			return nil, unsupportedf("only function tool calls can be converted")
		}
		if len(restOf(call, "id", "type", "function")) > 0 {
			return nil, unsupportedf("tool call contains an unsupported field")
		}
		id, err := call.str("id", "tool call id")
		if err != nil {
			return nil, err
		}
		rawFn, ok := call.get("function")
		if !ok {
			return nil, invalidf("tool call function is required")
		}
		fn, err := decodeObject(rawFn, "tool call function")
		if err != nil {
			return nil, err
		}
		if len(restOf(fn, "name", "arguments")) > 0 {
			return nil, unsupportedf("tool call function contains an unsupported field")
		}
		name, err := fn.requiredStr("name", "tool call name")
		if err != nil {
			return nil, err
		}
		part := Part{Kind: PartToolCall, ID: id, Name: name}
		if rawArgs, ok := fn.get("arguments"); ok {
			switch firstByte(rawArgs) {
			case '{':
				part.Args = rawArgs
			case '"':
				text, err := decodeString(rawArgs, "tool call arguments")
				if err != nil {
					return nil, err
				}
				part.ArgsText = text
				args, err := toolArgs(text)
				if err != nil {
					return nil, err
				}
				part.Args = args
			default:
				return nil, invalidf("tool call arguments must be an object")
			}
		} else {
			part.Args = json.RawMessage(`{}`)
		}
		parts = append(parts, part)
	}
	return parts, nil
}

func decodeOllamaTools(raw json.RawMessage) ([]Tool, error) {
	items, err := decodeArray(raw, "tools")
	if err != nil {
		return nil, err
	}
	var tools []Tool
	for _, rawTool := range items {
		item, err := decodeObject(rawTool, "tool")
		if err != nil {
			return nil, err
		}
		kind, err := item.requiredStr("type", "tool type")
		if err != nil {
			return nil, err
		}
		if kind != "function" {
			return nil, unsupportedf("only client function tools can be converted")
		}
		if len(restOf(item, "type", "function")) > 0 {
			return nil, unsupportedf("tool contains an unsupported field")
		}
		rawFn, ok := item.get("function")
		if !ok {
			return nil, invalidf("function tool requires function")
		}
		fn, err := decodeObject(rawFn, "tool function")
		if err != nil {
			return nil, err
		}
		tool, err := decodeToolDefinitionSchema(fn, "parameters", "tool function")
		if err != nil {
			return nil, err
		}
		tools = append(tools, tool)
	}
	return tools, nil
}

func (ollamaCodec) encodeRequest(req *Request, ctx *requestContext) ([]byte, error) {
	dropForeignRequestThinking(req, Ollama, ctx.losses)
	if err := ensureRequestSignatures(Ollama, req); err != nil {
		return nil, err
	}
	l := ctx.losses
	ctx.losses.dropHints(req)
	var messages []any
	if len(req.System) > 0 {
		for _, p := range req.System {
			if p.Kind != PartText {
				return nil, unsupportedf("system content cannot be represented")
			}
		}
		messages = append(messages, obj().set("role", "system").set("content", textOf(req.System, "\n\n")))
	}
	for _, m := range req.Messages {
		var err error
		switch m.Role {
		case RoleUser:
			messages, err = ollamaUserMessages(messages, m.Parts, l)
		case RoleSystem:
			for _, p := range m.Parts {
				if p.Kind != PartText {
					return nil, unsupportedf("system content cannot be represented")
				}
			}
			messages = append(messages, obj().set("role", "system").set("content", textOf(m.Parts, "\n\n")))
		default:
			messages, err = ollamaAssistantMessage(messages, m.Parts, false, l)
		}
		if err != nil {
			return nil, err
		}
	}
	out := obj().set("model", req.Model).set("messages", messages)
	if len(req.Tools) > 0 {
		for _, t := range req.Tools {
			if t.Custom {
				return nil, unsupportedf("Responses custom tools cannot be represented in Ollama")
			}
			if t.Strict != nil && *t.Strict {
				if err := l.add(LossToolStrict); err != nil {
					return nil, err
				}
			}
		}
		out.set("tools", openAITools(req.Tools, true))
	}
	if c := req.ToolChoice; c != nil && c.Mode != ToolChoiceAuto {
		if err := l.add(LossToolChoice); err != nil {
			return nil, err
		}
	}
	if req.ParallelToolCalls != nil && !*req.ParallelToolCalls {
		if err := l.add(LossParallelToolCalls); err != nil {
			return nil, err
		}
	}
	if f := req.ResponseFormat; f != nil {
		switch {
		case f.Type == FormatJSONSchema && f.Schema != nil:
			out.set("format", f.Schema)
		case f.Type != FormatText:
			out.set("format", "json")
		}
	}
	options := obj()
	setNumber(options, "temperature", req.Temperature)
	setNumber(options, "top_p", req.TopP)
	if req.TopK != nil {
		options.set("top_k", *req.TopK)
	}
	if req.MaxTokens != nil {
		options.set("num_predict", *req.MaxTokens)
	}
	if len(req.Stop) > 0 {
		options.set("stop", req.Stop)
	}
	if req.Seed != nil {
		options.set("seed", *req.Seed)
	}
	setNumber(options, "presence_penalty", req.PresencePenalty)
	setNumber(options, "frequency_penalty", req.FrequencyPenalty)
	if len(options.keys) > 0 {
		out.set("options", options)
	}
	if r := req.Reasoning; r != nil {
		switch {
		case r.Disabled || r.Effort == "none":
			out.set("think", false)
		case r.BudgetTokens != nil:
			return nil, unsupportedf("reasoning budget has no exact Ollama spelling")
		case r.Effort != "":
			if !ollamaEfforts[r.Effort] {
				return nil, unsupportedf("reasoning effort has no exact Ollama spelling")
			}
			out.set("think", r.Effort)
		default:
			out.set("think", true)
		}
	}
	out.set("stream", req.Stream)
	return marshal(out)
}

func ollamaUserMessages(messages []any, parts []Part, l *losses) ([]any, error) {
	var text []Part
	for _, p := range parts {
		switch p.Kind {
		case PartText:
			text = append(text, p)
		case PartToolResult:
			for _, c := range p.Content {
				if c.Kind != PartText {
					return nil, unsupportedf("tool result content cannot be represented")
				}
			}
			if p.IsError {
				if err := l.add(LossToolError); err != nil {
					return nil, err
				}
			}
			msg := obj().set("role", "tool").set("content", textOf(p.Content, "\n"))
			if p.Name != "" {
				msg.set("tool_name", p.Name)
			}
			if p.CallID != "" {
				msg.set("tool_call_id", p.CallID)
			}
			messages = append(messages, msg)
		default:
			return nil, unsupportedf("user content cannot be represented")
		}
	}
	if len(text) > 0 {
		messages = append(messages, obj().set("role", "user").set("content", textOf(text, "\n\n")))
	}
	return messages, nil
}

func ollamaAssistantMessage(messages []any, parts []Part, response bool, l *losses) ([]any, error) {
	var text, thinking []Part
	var calls []any
	for _, p := range parts {
		switch p.Kind {
		case PartText:
			text = append(text, p)
		case PartThinking:
			// A foreign signature or sealed payload was removed before the
			// guard; Ollama keeps the thinking text.
			if p.Text != "" {
				thinking = append(thinking, Part{Kind: PartText, Text: p.Text})
			}
		case PartToolCall:
			if p.Custom {
				return nil, unsupportedf("Responses custom tool calls cannot be represented in Ollama")
			}
			args, err := objectArgs(p)
			if err != nil {
				return nil, err
			}
			calls = append(calls, ollamaToolCall(p.ID, p.Name, args))
		default:
			return nil, unsupportedf("message content cannot be represented")
		}
	}
	msg := obj().set("role", "assistant").set("content", textOf(text, ""))
	if len(thinking) > 0 {
		msg.set("thinking", textOf(thinking, "\n\n"))
	}
	if len(calls) > 0 {
		msg.set("tool_calls", calls)
	}
	if response && len(calls) == 0 && len(text) == 0 && len(thinking) == 0 {
		return messages, nil
	}
	return append(messages, msg), nil
}

func ollamaToolCall(id, name string, args json.RawMessage) *ordered {
	return obj().set("id", toolCallID(id)).
		set("function", obj().set("name", name).set("arguments", args))
}

func (ollamaCodec) decodeResponse(body []byte, l *losses) (*Response, error) {
	top, err := decodeObject(body, "response")
	if err != nil {
		return nil, err
	}
	if _, failed := top.get("error"); failed {
		return nil, errorf(CodeUpstreamFailed, "upstream returned an error")
	}
	if len(restOf(top, "model", "created_at", "message", "done", "done_reason", "total_duration", "load_duration",
		"prompt_eval_count", "prompt_eval_duration", "eval_count", "eval_duration")) > 0 {
		return nil, unsupportedf("response contains an unsupported field")
	}
	done, err := top.optBool("done", "done")
	if err != nil {
		return nil, err
	}
	if done == nil || !*done {
		return nil, errorf(CodeUpstreamFailed, "response is not complete")
	}
	resp := &Response{}
	if resp.Model, err = top.str("model", "response model"); err != nil {
		return nil, err
	}
	if raw, ok := top.get("message"); ok {
		message, err := decodeObject(raw, "response message")
		if err != nil {
			return nil, err
		}
		if len(restOf(message, "role", "content", "thinking", "tool_calls")) > 0 {
			return nil, unsupportedf("response message contains an unsupported field")
		}
		if resp.Parts, err = ollamaOutputParts(message); err != nil {
			return nil, err
		}
	}
	reason, err := top.str("done_reason", "done_reason")
	if err != nil {
		return nil, err
	}
	if resp.Finish, err = ollamaFinish(reason, hasKind(resp.Parts, PartToolCall)); err != nil {
		return nil, err
	}
	observation := ReadUsage(Ollama, body)
	if observation.Invalid {
		l.note(LossInvalidUsage)
	}
	resp.Usage = observation.Usage
	return resp, nil
}

func ollamaOutputParts(message object) ([]Part, error) {
	var parts []Part
	thinking, err := message.str("thinking", "message thinking")
	if err != nil {
		return nil, err
	}
	if thinking != "" {
		parts = append(parts, Part{Kind: PartThinking, Text: thinking})
	}
	content, err := message.str("content", "message content")
	if err != nil {
		return nil, err
	}
	if content != "" {
		parts = append(parts, Part{Kind: PartText, Text: content})
	}
	calls, err := decodeOllamaToolCalls(message)
	if err != nil {
		return nil, err
	}
	for i := range calls {
		if calls[i].ID == "" {
			calls[i].ID = newID("call_")
		}
	}
	return append(parts, calls...), nil
}

// ollamaFinish maps done_reason. An absent reason on a done response is how
// Ollama releases a normal end.
func ollamaFinish(reason string, toolCalls bool) (Finish, error) {
	switch reason {
	case "stop", "":
		if toolCalls {
			return FinishToolCalls, nil
		}
		return FinishStop, nil
	case "length":
		return FinishLength, nil
	}
	return "", errorf(CodeUnmappedFinish, "done reason is not recognized")
}

// ollamaDoneReason writes the finish. Ollama has no names for filtered or
// refused answers, and the caller refuses those instead of writing a reason
// the wire cannot define.
func ollamaDoneReason(f Finish) (string, error) {
	switch f {
	case FinishLength:
		return "length", nil
	case FinishStop, FinishToolCalls:
		return "stop", nil
	}
	return "", unsupportedf("finish reason cannot be represented")
}

func (ollamaCodec) encodeResponse(resp *Response, l *losses) ([]byte, error) {
	if err := ensureResponseSignatures(Ollama, resp); err != nil {
		return nil, err
	}
	if resp.Finish == "" {
		return nil, errorf(CodeUpstreamFailed, "response has no finish reason")
	}
	doneReason, err := ollamaDoneReason(resp.Finish)
	if err != nil {
		return nil, err
	}
	messages, err := ollamaAssistantMessage(nil, resp.Parts, true, l)
	if err != nil {
		return nil, err
	}
	message := any(nil)
	if len(messages) == 1 {
		message = messages[0]
	}
	if message == nil {
		message = obj().set("role", "assistant").set("content", "")
	}
	out := obj().set("model", resp.Model).set("created_at", now().UTC().Format(time.RFC3339Nano)).
		set("message", message).set("done", true).set("done_reason", doneReason)
	ollamaCounts(out, resp.Usage)
	return marshal(out)
}

func ollamaCounts(out *ordered, u Usage) {
	if u.InputTokens != nil {
		out.set("prompt_eval_count", *u.InputTokens)
	}
	if u.OutputTokens != nil {
		out.set("eval_count", *u.OutputTokens)
	}
}

func (ollamaCodec) encodeError(_ int, info ErrorInfo) []byte {
	body, _ := marshal(obj().set("error", info.Message))
	return body
}
