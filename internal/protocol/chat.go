package protocol

import (
	"encoding/json"
	"strings"
)

// chatCodec is OpenAI Chat Completions.
type chatCodec struct{}

func (chatCodec) decodeRequest(body []byte, ctx *requestContext) (*Request, error) {
	top, err := decodeObject(body, "request")
	if err != nil {
		return nil, err
	}
	return chatCodec{}.decodeRequestTop(top, nil, ctx)
}

func (chatCodec) decodeRequestTop(top object, messages []json.RawMessage, ctx *requestContext) (*Request, error) {
	l := ctx.losses
	var err error
	f := newFields(top)
	req := &Request{}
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
	if raw, ok := f.take("stream_options"); ok && !isNull(raw) {
		options, oerr := decodeObject(raw, "stream_options")
		if oerr != nil {
			return nil, oerr
		}
		if len(restOf(options, "include_usage")) > 0 {
			return nil, unsupportedf("stream_options contains unsupported fields")
		}
		if rawUsage, ok := options.get("include_usage"); ok {
			if _, oerr := decodeBool(rawUsage, "include_usage"); oerr != nil {
				return nil, oerr
			}
		}
	}
	if raw, ok := f.take("n"); ok {
		n, nerr := decodeInt(raw, "n")
		if nerr != nil {
			return nil, nerr
		}
		if n != 1 {
			return nil, unsupportedf("only a single choice can be converted")
		}
	}
	rawMessages, ok := f.take("messages")
	if !ok {
		return nil, invalidf("messages is required")
	}
	if messages == nil {
		messages, err = decodeArray(rawMessages, "messages")
		if err != nil {
			return nil, err
		}
	}
	if len(messages) == 0 {
		return nil, invalidf("messages must not be empty")
	}
	calls := map[string]string{}
	answered := map[string]bool{}
	for _, raw := range messages {
		if err := decodeChatMessage(raw, req, l, calls, answered, ctx.strictImages); err != nil {
			return nil, err
		}
	}
	if raw, ok := f.take("tools"); ok {
		if req.Tools, err = decodeFunctionTools(raw); err != nil {
			return nil, err
		}
	}
	if raw, ok := f.take("tool_choice"); ok {
		if req.ToolChoice, err = decodeOpenAIToolChoice(raw); err != nil {
			return nil, err
		}
	}
	if raw, ok := f.takePresent("parallel_tool_calls"); ok {
		if isNull(raw) {
			return nil, unsupportedf("parallel_tool_calls cannot be null")
		}
		value, berr := decodeBool(raw, "parallel_tool_calls")
		if berr != nil {
			return nil, berr
		}
		req.ParallelToolCalls = &value
	}
	maxTokens, err := takeInt(f, "max_tokens")
	if err != nil {
		return nil, err
	}
	maxCompletion, err := takeInt(f, "max_completion_tokens")
	if err != nil {
		return nil, err
	}
	if maxTokens != nil && maxCompletion != nil {
		return nil, invalidf("max_tokens and max_completion_tokens conflict")
	}
	if maxTokens != nil {
		req.MaxTokens = maxTokens
	} else {
		req.MaxTokens = maxCompletion
	}
	if req.MaxTokens != nil && *req.MaxTokens < 0 {
		return nil, invalidf("max_tokens must not be negative")
	}
	if err := decodeChatSampling(f, req); err != nil {
		return nil, err
	}
	if raw, ok := f.take("stop"); ok {
		if req.Stop, err = decodeStop(raw); err != nil {
			return nil, err
		}
	}
	if raw, ok := f.take("response_format"); ok {
		if req.ResponseFormat, err = decodeChatResponseFormat(raw); err != nil {
			return nil, err
		}
	}
	if raw, ok := f.take("reasoning_effort"); ok && !isNull(raw) {
		effort, eerr := decodeString(raw, "reasoning_effort")
		if eerr != nil {
			return nil, eerr
		}
		if effort, eerr = normalizeEffort(effort); eerr != nil {
			return nil, eerr
		}
		req.Reasoning = &Reasoning{Effort: effort}
	}
	if req.Verbosity, err = takeString(f, "verbosity"); err != nil {
		return nil, err
	}
	if raw, ok := f.take("textVerbosity"); ok && !isNull(raw) {
		value, verr := decodeString(raw, "textVerbosity")
		if verr != nil {
			return nil, verr
		}
		if req.Verbosity != nil && *req.Verbosity != value {
			return nil, invalidf("verbosity and textVerbosity conflict")
		}
		req.Verbosity = &value
	}
	if req.PromptCacheKey, err = takeString(f, "prompt_cache_key"); err != nil {
		return nil, err
	}
	if req.SafetyIdentifier, err = takeString(f, "safety_identifier"); err != nil {
		return nil, err
	}
	if req.User, err = takeString(f, "user"); err != nil {
		return nil, err
	}
	if req.Metadata, err = takeObject(f, "metadata"); err != nil {
		return nil, err
	}
	if req.ServiceTier, err = takeString(f, "service_tier"); err != nil {
		return nil, err
	}
	if req.Store, err = takeStrictBool(f, "store"); err != nil {
		return nil, err
	}
	if raw, ok := f.takePresent("web_search_options"); ok {
		if isNull(raw) {
			return nil, invalidf("web_search_options must be an object")
		}
		return nil, unsupportedFieldf("web_search_options", "web_search_options is a semantic tool and cannot be converted")
	}
	if raw, ok := f.takePresent("prompt_cache_options"); ok {
		if isNull(raw) {
			return nil, invalidf("prompt_cache_options must be an object")
		}
		if _, err := decodeObject(raw, "prompt_cache_options"); err != nil {
			return nil, err
		}
		l.note(LossHintField)
	}
	if raw, ok := f.take("prompt_cache_retention"); ok {
		if _, err := decodeString(raw, "prompt_cache_retention"); err != nil {
			return nil, err
		}
		l.note(LossHintField)
	}
	if keys := f.rest(); len(keys) > 0 {
		return nil, unsupportedRestf(f, "request")
	}
	return req, nil
}

func takeInt(f *fields, key string) (*int64, error) {
	raw, ok := f.take(key)
	if !ok {
		return nil, nil
	}
	v, err := decodeInt(raw, key)
	if err != nil {
		return nil, err
	}
	return &v, nil
}

func takeNumber(f *fields, key string) (json.Number, error) {
	raw, ok := f.take(key)
	if !ok {
		return "", nil
	}
	return decodeNumber(raw, key)
}

func decodeChatSampling(f *fields, req *Request) error {
	var err error
	if req.Temperature, err = takeNumber(f, "temperature"); err != nil {
		return err
	}
	if req.TopP, err = takeNumber(f, "top_p"); err != nil {
		return err
	}
	if req.PresencePenalty, err = takeNumber(f, "presence_penalty"); err != nil {
		return err
	}
	if req.FrequencyPenalty, err = takeNumber(f, "frequency_penalty"); err != nil {
		return err
	}
	if req.TopK, err = takeInt(f, "top_k"); err != nil {
		return err
	}
	if req.Seed, err = takeInt(f, "seed"); err != nil {
		return err
	}
	return nil
}

func decodeChatMessage(raw json.RawMessage, req *Request, l *losses, calls map[string]string, answered map[string]bool, strictImages bool) error {
	m, err := decodeObject(raw, "message")
	if err != nil {
		return err
	}
	role, err := m.requiredStr("role", "message role")
	if err != nil {
		return err
	}
	content, hasContent := m.get("content")
	switch role {
	case "system", "developer":
		if len(restOf(m, "role", "content")) > 0 {
			return unsupportedf("message contains an unsupported field")
		}
		if !hasContent {
			return invalidf("system message content is required")
		}
		parts, err := decodeChatContent(content, false, false)
		if err != nil {
			return err
		}
		if len(req.Messages) > 0 {
			if err := l.add(LossSystemPosition); err != nil {
				return err
			}
		}
		req.System = append(req.System, parts...)
	case "user":
		if len(restOf(m, "role", "content")) > 0 {
			return unsupportedf("message contains an unsupported field")
		}
		if !hasContent {
			return invalidf("user message content is required")
		}
		parts, err := decodeChatContent(content, true, strictImages)
		if err != nil {
			return err
		}
		req.Messages = append(req.Messages, Message{Role: RoleUser, Parts: parts})
	case "assistant":
		if len(restOf(m, "role", "content", "reasoning_content", "reasoning", "refusal", "tool_calls")) > 0 {
			return unsupportedf("message contains an unsupported field")
		}
		var parts []Part
		reasoningContent, hasReasoningContent := m.get("reasoning_content")
		reasoning, hasReasoning := m.get("reasoning")
		if hasReasoningContent && hasReasoning {
			return unsupportedf("assistant message carries two reasoning fields")
		}
		if hasReasoningContent || hasReasoning {
			rawReasoning := reasoningContent
			if hasReasoning {
				rawReasoning = reasoning
			}
			text, err := decodeString(rawReasoning, "assistant reasoning")
			if err != nil {
				return err
			}
			if text != "" {
				parts = append(parts, Part{Kind: PartThinking, Text: text})
			}
		}
		if hasContent {
			contentParts, err := decodeChatContent(content, false, false)
			if err != nil {
				return err
			}
			parts = append(parts, contentParts...)
		}
		refusal, err := m.str("refusal", "assistant refusal")
		if err != nil {
			return err
		}
		if refusal != "" {
			parts = append(parts, Part{Kind: PartText, Text: refusal})
		}
		if rawCalls, ok := m.get("tool_calls"); ok {
			callsList, err := decodeArray(rawCalls, "tool_calls")
			if err != nil {
				return err
			}
			for _, rawCall := range callsList {
				call, err := decodeChatToolCall(rawCall)
				if err != nil {
					return err
				}
				if call.ID != "" {
					if _, duplicate := calls[call.ID]; duplicate {
						return errorf(CodeInvalidToolCallID, "tool call ID is duplicated")
					}
					calls[call.ID] = call.Name
				}
				parts = append(parts, call)
			}
		}
		if len(parts) > 0 {
			req.Messages = append(req.Messages, Message{Role: RoleAssistant, Parts: parts})
		}
	case "tool":
		if len(restOf(m, "role", "content", "tool_call_id")) > 0 {
			return unsupportedf("message contains an unsupported field")
		}
		callID, err := m.requiredStr("tool_call_id", "tool_call_id")
		if err != nil {
			return err
		}
		name, known := calls[callID]
		if callID == "" || !known {
			return errorf(CodeInvalidToolCallID, "tool result matches no earlier tool call")
		}
		if answered[callID] {
			return errorf(CodeInvalidToolCallID, "tool call has more than one result")
		}
		answered[callID] = true
		var result []Part
		if hasContent {
			if result, err = decodeChatContent(content, false, false); err != nil {
				return err
			}
		}
		part := Part{Kind: PartToolResult, CallID: callID, Name: name, Content: result}
		if n := len(req.Messages); n > 0 && endsWithToolResult(req.Messages[n-1]) {
			req.Messages[n-1].Parts = append(req.Messages[n-1].Parts, part)
		} else {
			req.Messages = append(req.Messages, Message{Role: RoleUser, Parts: []Part{part}})
		}
	case "function":
		return unsupportedf("legacy function messages cannot be converted")
	default:
		return invalidf("message role is not recognized")
	}
	return nil
}

func endsWithToolResult(m Message) bool {
	return m.Role == RoleUser && len(m.Parts) > 0 && m.Parts[len(m.Parts)-1].Kind == PartToolResult
}

// decodeChatContent reads a string or an array of audited content parts.
// Images, PDF files and native audio are accepted only when allowMedia is set,
// which is reserved for the top level of a user message. Every other media
// kind and unknown part kinds are always rejected.
func decodeChatContent(raw json.RawMessage, allowMedia, strictImages bool) ([]Part, error) {
	if firstByte(raw) == '"' {
		text, err := decodeString(raw, "content")
		if err != nil {
			return nil, err
		}
		return []Part{{Kind: PartText, Text: text}}, nil
	}
	items, err := decodeArray(raw, "content")
	if err != nil {
		return nil, err
	}
	var parts []Part
	for _, rawItem := range items {
		item, err := decodeObject(rawItem, "content part")
		if err != nil {
			return nil, err
		}
		kind, err := item.requiredStr("type", "content part type")
		if err != nil {
			return nil, err
		}
		switch kind {
		case "text":
			if len(restOf(item, "type", "text")) > 0 {
				return nil, unsupportedf("content part contains an unsupported field")
			}
			text, err := item.requiredStr("text", "text part")
			if err != nil {
				return nil, err
			}
			parts = append(parts, Part{Kind: PartText, Text: text})
		case "refusal":
			if len(restOf(item, "type", "refusal")) > 0 {
				return nil, unsupportedf("content part contains an unsupported field")
			}
			text, err := item.requiredStr("refusal", "refusal part")
			if err != nil {
				return nil, err
			}
			parts = append(parts, Part{Kind: PartText, Text: text})
		case "image_url":
			if !allowMedia {
				return nil, unsupportedf("multimodal content cannot be converted")
			}
			part, err := decodeChatImagePart(item, strictImages)
			if err != nil {
				return nil, err
			}
			parts = append(parts, part)
		case "file":
			if !allowMedia {
				return nil, unsupportedf("multimodal content cannot be converted")
			}
			part, err := decodeChatDocumentPart(item)
			if err != nil {
				return nil, err
			}
			parts = append(parts, part)
		case "input_audio":
			if !allowMedia {
				return nil, unsupportedf("multimodal content cannot be converted")
			}
			part, err := decodeChatAudioPart(item)
			if err != nil {
				return nil, err
			}
			parts = append(parts, part)
		default:
			return nil, unsupportedf("content part type is not supported")
		}
	}
	return parts, nil
}

// decodeChatImagePart reads Chat's nested image_url object. Only a URL or a
// base64 data URL is accepted, plus an explicit auto/low/high detail; the
// shared image validator owns source and byte checks.
func decodeChatImagePart(item object, strictImages bool) (Part, error) {
	if len(restOf(item, "type", "image_url")) > 0 {
		return Part{}, unsupportedf("content part contains an unsupported field")
	}
	rawImage, ok := item["image_url"]
	if !ok {
		return Part{}, invalidf("image_url part requires image_url")
	}
	if isNull(rawImage) {
		return Part{}, invalidf("image_url must be an object")
	}
	image, err := decodeObject(rawImage, "image_url")
	if err != nil {
		return Part{}, err
	}
	if len(restOf(image, "url", "detail")) > 0 {
		return Part{}, unsupportedf("image_url contains an unsupported field")
	}
	rawURL, ok := image["url"]
	if !ok || isNull(rawURL) {
		return Part{}, invalidf("image_url url is required")
	}
	url, err := decodeString(rawURL, "image_url url")
	if err != nil {
		return Part{}, err
	}
	detail, err := decodeChatImageDetail(image)
	if err != nil {
		return Part{}, err
	}
	part, err := chatImageSource(url, detail, strictImages)
	if err != nil {
		return Part{}, err
	}
	if err := ValidateImagePart(part); err != nil {
		return Part{}, err
	}
	return part, nil
}

func decodeChatImageDetail(image object) (string, error) {
	raw, ok := image["detail"]
	if !ok {
		return "", nil
	}
	if isNull(raw) {
		return "", invalidf("image detail must be a string")
	}
	detail, err := decodeString(raw, "image detail")
	if err != nil {
		return "", err
	}
	switch detail {
	case "auto", "low", "high":
		return detail, nil
	}
	return "", unsupportedf("image detail is not supported")
}

// decodeChatDocumentPart materializes the validated inline file into the IR.
func decodeChatDocumentPart(item object) (Part, error) {
	_, _, document, err := chatDocumentInput(item)
	if err != nil {
		return Part{}, err
	}
	return Part{Kind: PartDocument, Document: &document}, nil
}

// chatImageSource converts Chat's wire URL into exactly one IR source. A data
// URL is unwrapped without re-encoding its bytes; any other string stays the
// original URL for the shared validator to audit.
func chatImageSource(url, detail string, strictImages bool) (Part, error) {
	if !strings.HasPrefix(url, "data:") {
		return Part{Kind: PartImage, URL: url, Detail: detail}, nil
	}
	meta, data, ok := strings.Cut(url, ",")
	if !ok || !strings.HasPrefix(meta, "data:") || !strings.HasSuffix(meta, ";base64") {
		return Part{}, unsupportedf("image data URL must carry base64 bytes")
	}
	mediaType := strings.TrimSuffix(strings.TrimPrefix(meta, "data:"), ";base64")
	if !strings.HasPrefix(mediaType, "image/") {
		return Part{}, unsupportedf("image data URL must carry an image media type")
	}
	if strictImages {
		if err := validateInlineImageStrict(mediaType, data); err != nil {
			return Part{}, err
		}
	} else {
		var err error
		if mediaType, err = canonicalImageMediaType(mediaType, data); err != nil {
			return Part{}, err
		}
	}
	return Part{Kind: PartImage, MediaType: mediaType, Data: data, Detail: detail}, nil
}

// decodeChatAudioPart reads Chat's bare-base64 user input_audio part. The
// shared validator owns the format, encoding and byte-signature checks; Chat
// has no MIME type, URL, ID or output metadata to preserve.
func decodeChatAudioPart(item object) (Part, error) {
	input, err := chatAudioInput(item)
	if err != nil {
		return Part{}, err
	}
	part := Part{Kind: PartAudio, Audio: &input}
	if err := ValidateAudioPart(part); err != nil {
		return Part{}, err
	}
	return part, nil
}

func decodeChatToolCall(raw json.RawMessage) (Part, error) {
	call, err := decodeObject(raw, "tool call")
	if err != nil {
		return Part{}, err
	}
	if len(restOf(call, "id", "type", "function")) > 0 {
		return Part{}, unsupportedf("tool call contains an unsupported field")
	}
	kind, err := call.str("type", "tool call type")
	if err != nil {
		return Part{}, err
	}
	if kind != "" && kind != "function" {
		return Part{}, unsupportedf("only function tool calls can be converted")
	}
	id, err := call.str("id", "tool call id")
	if err != nil {
		return Part{}, err
	}
	rawFunction, ok := call.get("function")
	if !ok {
		return Part{}, invalidf("tool call function is required")
	}
	fn, err := decodeObject(rawFunction, "tool call function")
	if err != nil {
		return Part{}, err
	}
	if len(restOf(fn, "name", "arguments")) > 0 {
		return Part{}, unsupportedf("tool call function contains an unsupported field")
	}
	name, err := fn.requiredStr("name", "tool call name")
	if err != nil {
		return Part{}, err
	}
	if name == "" {
		return Part{}, invalidf("tool call name must not be empty")
	}
	argText, err := fn.str("arguments", "tool call arguments")
	if err != nil {
		return Part{}, err
	}
	part := Part{Kind: PartToolCall, ID: id, Name: name, ArgsText: argText}
	if validJSONObject([]byte(argText)) {
		part.Args = json.RawMessage(argText)
	}
	return part, nil
}

func decodeFunctionTools(raw json.RawMessage) ([]Tool, error) {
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
		if len(restOf(item, "type", "function")) > 0 {
			return nil, unsupportedf("tool contains an unsupported field")
		}
		kind, err := item.requiredStr("type", "tool type")
		if err != nil {
			return nil, err
		}
		if kind != "function" {
			return nil, unsupportedf("only client function tools can be converted")
		}
		rawFunction, ok := item.get("function")
		if !ok {
			return nil, invalidf("function tool requires function")
		}
		fn, err := decodeObject(rawFunction, "tool function")
		if err != nil {
			return nil, err
		}
		if len(restOf(fn, "name", "description", "parameters", "strict")) > 0 {
			return nil, unsupportedf("tool function contains an unsupported field")
		}
		tool, err := decodeToolDefinition(fn)
		if err != nil {
			return nil, err
		}
		tools = append(tools, tool)
	}
	return tools, nil
}

func decodeToolDefinition(fn object) (Tool, error) {
	name, err := fn.requiredStr("name", "tool name")
	if err != nil {
		return Tool{}, err
	}
	if name == "" {
		return Tool{}, invalidf("tool name must not be empty")
	}
	description, err := fn.str("description", "tool description")
	if err != nil {
		return Tool{}, err
	}
	params := emptySchema
	if raw, ok := fn.get("parameters"); ok {
		if firstByte(raw) != '{' {
			return Tool{}, invalidf("tool parameters must be an object")
		}
		params = raw
	}
	strict, err := fn.optBool("strict", "tool strict")
	if err != nil {
		return Tool{}, err
	}
	return Tool{Name: name, Description: description, Parameters: params, Strict: strict}, nil
}

func decodeOpenAIToolChoice(raw json.RawMessage) (*ToolChoice, error) {
	if firstByte(raw) == '"' {
		mode, err := decodeString(raw, "tool_choice")
		if err != nil {
			return nil, err
		}
		switch mode {
		case ToolChoiceAuto, ToolChoiceNone, ToolChoiceRequired:
			return &ToolChoice{Mode: mode}, nil
		}
		return nil, invalidf("tool_choice is not recognized")
	}
	choice, err := decodeObject(raw, "tool_choice")
	if err != nil {
		return nil, err
	}
	if len(restOf(choice, "type", "function")) > 0 {
		return nil, unsupportedf("tool_choice contains an unsupported field")
	}
	kind, err := choice.requiredStr("type", "tool_choice type")
	if err != nil {
		return nil, err
	}
	if kind != "function" {
		return nil, unsupportedf("only a named function tool_choice can be converted")
	}
	rawFunction, ok := choice.get("function")
	if !ok {
		return nil, invalidf("tool_choice function is required")
	}
	fn, err := decodeObject(rawFunction, "tool_choice function")
	if err != nil {
		return nil, err
	}
	if len(restOf(fn, "name")) > 0 {
		return nil, unsupportedf("tool_choice function contains an unsupported field")
	}
	name, err := fn.requiredStr("name", "tool_choice name")
	if err != nil {
		return nil, err
	}
	return &ToolChoice{Mode: ToolChoiceTool, Name: name}, nil
}

func decodeStop(raw json.RawMessage) ([]string, error) {
	if firstByte(raw) == '"' {
		s, err := decodeString(raw, "stop")
		if err != nil {
			return nil, err
		}
		return []string{s}, nil
	}
	items, err := decodeArray(raw, "stop")
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		s, err := decodeString(item, "stop")
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, nil
}

func decodeChatResponseFormat(raw json.RawMessage) (*ResponseFormat, error) {
	format, err := decodeObject(raw, "response_format")
	if err != nil {
		return nil, err
	}
	kind, err := format.requiredStr("type", "response_format type")
	if err != nil {
		return nil, err
	}
	switch kind {
	case FormatText, FormatJSONObject:
		if len(restOf(format, "type")) > 0 {
			return nil, unsupportedf("response_format contains an unsupported field")
		}
		return &ResponseFormat{Type: kind}, nil
	case FormatJSONSchema:
		if len(restOf(format, "type", "json_schema")) > 0 {
			return nil, unsupportedf("response_format contains an unsupported field")
		}
		rawSchema, ok := format.get("json_schema")
		if !ok {
			return nil, invalidf("json_schema response format requires json_schema")
		}
		spec, err := decodeObject(rawSchema, "json_schema")
		if err != nil {
			return nil, err
		}
		if len(restOf(spec, "name", "description", "schema", "strict")) > 0 {
			return nil, unsupportedf("json_schema contains an unsupported field")
		}
		out := &ResponseFormat{Type: FormatJSONSchema}
		if out.Name, err = spec.str("name", "response format name"); err != nil {
			return nil, err
		}
		if out.Description, err = spec.str("description", "response format description"); err != nil {
			return nil, err
		}
		if rawSchema, ok := spec.get("schema"); ok {
			if firstByte(rawSchema) != '{' {
				return nil, invalidf("response format schema must be an object")
			}
			out.Schema = rawSchema
		}
		if out.Strict, err = spec.optBool("strict", "response format strict"); err != nil {
			return nil, err
		}
		return out, nil
	}
	return nil, invalidf("response_format type is not recognized")
}

func (chatCodec) encodeRequest(req *Request, ctx *requestContext) ([]byte, error) {
	dropForeignRequestThinking(req, OpenAIChat, ctx.losses)
	if err := ensureRequestSignatures(OpenAIChat, req); err != nil {
		return nil, err
	}
	l := ctx.losses
	var messages []any
	if len(req.System) > 0 {
		var system []Part
		for _, p := range req.System {
			if p.Kind != PartText {
				return nil, unsupportedf("system content cannot be represented")
			}
			system = append(system, p)
		}
		messages = append(messages, obj().set("role", "system").set("content", textOf(system, "\n\n")))
	}
	for _, m := range req.Messages {
		switch m.Role {
		case RoleUser:
			var content []Part
			hasMedia := false
			for _, p := range m.Parts {
				if p.Kind != PartToolResult {
					switch p.Kind {
					case PartText:
					case PartImage:
						if err := validateChatImagePart(p); err != nil {
							return nil, err
						}
						hasMedia = true
					case PartDocument:
						if err := validateChatDocumentPart(p); err != nil {
							return nil, err
						}
						hasMedia = true
					case PartAudio:
						if err := validateChatAudioPart(p); err != nil {
							return nil, err
						}
						hasMedia = true
					default:
						return nil, unsupportedf("user content cannot be represented")
					}
					content = append(content, p)
					continue
				}
				msg, err := chatToolMessage(p, l)
				if err != nil {
					return nil, err
				}
				messages = append(messages, msg)
			}
			if len(content) > 0 {
				var wire any = textOf(content, "")
				if hasMedia {
					wire = chatUserContent(content)
				}
				messages = append(messages, obj().set("role", "user").set("content", wire))
			}
		case RoleAssistant:
			msg, err := chatAssistantMessage(m.Parts, ctx.opts.ChatReasoningField, l)
			if err != nil {
				return nil, err
			}
			messages = append(messages, msg)
		case RoleSystem:
			// A mid-history system entry keeps its Chat position. Only text
			// content has an exact system-message spelling.
			var text []Part
			for _, p := range m.Parts {
				if p.Kind != PartText {
					return nil, unsupportedf("system content cannot be represented")
				}
				text = append(text, p)
			}
			messages = append(messages, obj().set("role", "system").set("content", textOf(text, "\n\n")))
		default:
			return nil, invalidf("message role is not recognized")
		}
	}
	out := obj().set("model", req.Model).set("messages", messages)
	if len(req.Tools) > 0 {
		out.set("tools", openAITools(req.Tools, true))
	}
	if req.ToolChoice != nil {
		out.set("tool_choice", openAIToolChoice(*req.ToolChoice, true))
	}
	if req.ParallelToolCalls != nil {
		out.set("parallel_tool_calls", *req.ParallelToolCalls)
	}
	if req.MaxTokens != nil {
		out.set("max_tokens", *req.MaxTokens)
	}
	setNumber(out, "temperature", req.Temperature)
	setNumber(out, "top_p", req.TopP)
	if req.TopK != nil {
		if err := l.add(LossSampling); err != nil {
			return nil, err
		}
	}
	if len(req.Stop) > 0 {
		out.set("stop", req.Stop)
	}
	if req.Seed != nil {
		out.set("seed", *req.Seed)
	}
	setNumber(out, "presence_penalty", req.PresencePenalty)
	setNumber(out, "frequency_penalty", req.FrequencyPenalty)
	if req.ResponseFormat != nil {
		out.set("response_format", chatResponseFormat(*req.ResponseFormat))
	}
	if r := req.Reasoning; r != nil {
		switch {
		case r.Disabled || r.Effort == "none":
			out.set("reasoning_effort", "none")
		case r.BudgetTokens != nil:
			return nil, unsupportedf("reasoning budget has no exact Chat spelling")
		case r.Effort != "":
			out.set("reasoning_effort", r.Effort)
		default:
			out.set("thinking", obj().set("type", "enabled"))
		}
	}
	if req.ReasoningSummary != nil {
		// Chat has no reasoning summary member; the hint is dropped.
		l.note(LossHintField)
	}
	if req.IncludeEncrypted {
		// Chat has no include member; the requested reasoning output stays a
		// hint for OpenAI Responses and is dropped here.
		l.note(LossHintField)
	}
	if req.ClientMetadata != nil {
		// Codex's Responses client_metadata has no Chat member.
		l.note(LossHintField)
	}
	if req.Verbosity != nil {
		out.set("verbosity", *req.Verbosity)
	}
	if req.PromptCacheKey != nil {
		out.set("prompt_cache_key", *req.PromptCacheKey)
	}
	if req.SafetyIdentifier != nil {
		out.set("safety_identifier", *req.SafetyIdentifier)
	}
	if req.User != nil {
		out.set("user", *req.User)
	}
	if req.Metadata != nil {
		out.set("metadata", req.Metadata)
	}
	if req.ServiceTier != nil {
		out.set("service_tier", *req.ServiceTier)
	}
	if req.Store != nil {
		out.set("store", *req.Store)
	}
	out.set("stream", req.Stream)
	if req.Stream {
		out.set("stream_options", obj().set("include_usage", true))
	}
	return marshal(out)
}

func setNumber(o *ordered, key string, n json.Number) {
	if n != "" {
		o.set(key, n)
	}
}

// validateChatImagePart keeps Chat's image field vocabulary and the shared
// source/byte rules together before an image leaves this codec.
func validateChatImagePart(p Part) error {
	switch p.Detail {
	case "", "auto", "low", "high":
	default:
		return unsupportedf("image detail cannot be represented")
	}
	return ValidateImagePart(p)
}

// validateChatAudioPart keeps Chat's input_audio vocabulary. Chat carries only
// the native format label and bare bytes, so a Gemini-native MIME source or any
// other audio metadata is refused rather than dropped.
func validateChatAudioPart(p Part) error {
	if err := ValidateAudioPart(p); err != nil {
		return err
	}
	if p.Audio.Format == "" || p.Audio.MediaType != "" {
		return unsupportedf("audio cannot be represented in Chat")
	}
	return nil
}

// validateChatDocumentPart keeps Chat's file vocabulary to inline PDF and
// plain-text sources. Chat cannot carry a document URL or detail; a Messages
// title names the file, its context becomes a preceding text part, and
// citations are a server behavior hint that this target drops.
func validateChatDocumentPart(p Part) error {
	if err := ValidateDocumentPart(p); err != nil {
		return err
	}
	d := p.Document
	if d.URL != "" {
		return unsupportedf("Chat file does not support a URL")
	}
	if d.MediaType != documentPDF && d.MediaType != documentText {
		return unsupportedf("Chat file only supports PDF or text/plain")
	}
	if d.Detail != "" {
		return unsupportedf("document detail cannot be represented")
	}
	if d.MediaType == documentText && d.CitationsEnabled != nil {
		// Citations remain outside Chat's text-document path; only an inline
		// PDF may drop the hint on a Chat target.
		return unsupportedf("document metadata cannot be represented")
	}
	return nil
}

// chatUserContent writes a user content array in IR order. It is used only
// when the turn carries media; a text-only turn keeps Chat's string form.
func chatUserContent(parts []Part) []any {
	out := make([]any, 0, len(parts))
	for _, p := range parts {
		switch p.Kind {
		case PartText:
			out = append(out, obj().set("type", "text").set("text", p.Text))
		case PartImage:
			image := obj().set("url", chatImageWireURL(p))
			if p.Detail != "" {
				image.set("detail", p.Detail)
			}
			out = append(out, obj().set("type", "image_url").set("image_url", image))
		case PartDocument:
			d := p.Document
			if d.Context != "" {
				out = append(out, obj().set("type", "text").set("text", d.Context))
			}
			if d.MediaType == documentText {
				out = append(out, obj().set("type", "text").set("text", chatTextDocumentText(d)))
				continue
			}
			out = append(out, chatDocumentContent(p))
		case PartAudio:
			out = append(out, chatAudioContent(p))
		}
	}
	return out
}

// chatAudioContent writes one Chat input_audio part with the source bytes and
// format unchanged. There is no MIME type in this wire shape.
func chatAudioContent(p Part) *ordered {
	a := p.Audio
	return obj().set("type", "input_audio").
		set("input_audio", obj().set("data", a.Data).set("format", a.Format))
}

// chatDocumentContent writes one Chat file part. PDF bytes become the explicit
// application/pdf data URL Chat expects, and the file always carries a name: an
// explicit source filename, a Messages title with .pdf, or document.pdf.
func chatDocumentContent(p Part) *ordered {
	d := p.Document
	file := obj().set("file_data", "data:"+documentPDF+";base64,"+d.Data).
		set("filename", chatPDFFilename(d))
	return obj().set("type", "file").set("file", file)
}

// chatPDFFilename is Chat's required PDF filename rule.
func chatPDFFilename(d *DocumentInput) string {
	if d.Filename != "" {
		return d.Filename
	}
	if d.Title == "" {
		return "document.pdf"
	}
	if strings.HasSuffix(strings.ToLower(d.Title), ".pdf") {
		return d.Title
	}
	return d.Title + ".pdf"
}

// chatTextDocumentText is the Chat text spelling of a plain-text document: its
// filename or title, a newline, then the body.
func chatTextDocumentText(d *DocumentInput) string {
	name := d.Filename
	if name == "" {
		name = d.Title
	}
	if name == "" {
		return d.Data
	}
	return name + "\n" + d.Data
}

// chatImageWireURL wraps inline bytes as a data URL without changing them.
func chatImageWireURL(p Part) string {
	if p.URL != "" {
		return p.URL
	}
	return "data:" + p.MediaType + ";base64," + p.Data
}

func chatArgumentText(p Part) string {
	if p.ArgsText != "" || p.Args == nil {
		return p.ArgsText
	}
	return string(p.Args)
}

func chatToolMessage(p Part, l *losses) (*ordered, error) {
	if p.CallID == "" {
		return nil, unsupportedf("tool result has no call ID")
	}
	for _, part := range p.Content {
		if part.Kind != PartText {
			return nil, unsupportedf("tool result content cannot be represented")
		}
	}
	if p.IsError {
		// Chat has no failed-result flag; the result text stays and the fixed
		// loss records the dropped flag instead of refusing the history.
		l.note(LossToolError)
	}
	return obj().set("role", "tool").set("tool_call_id", p.CallID).set("content", textOf(p.Content, "\n")), nil
}

func chatAssistantMessage(parts []Part, reasoningField string, l *losses) (*ordered, error) {
	msg := obj().set("role", "assistant")
	var text, thinking []Part
	var calls []any
	for _, p := range parts {
		switch p.Kind {
		case PartText:
			text = append(text, p)
		case PartThinking:
			// Non-native signatures and sealed payloads were dropped before the
			// signature guard. Chat keeps the text only when the route names a
			// reasoning field for it.
			if p.Text != "" {
				thinking = append(thinking, Part{Kind: PartText, Text: p.Text})
			}
		case PartToolCall:
			calls = append(calls, openAIToolCall(p))
		default:
			return nil, unsupportedf("assistant content cannot be represented")
		}
	}
	if len(thinking) > 0 {
		if reasoningField == "" {
			// Historical thinking text has no Chat member on an ordinary route.
			// It is a recorded loss, never a strict conversion failure.
			l.note(LossThinking)
		} else {
			msg.set(reasoningField, textOf(thinking, "\n\n"))
		}
	}
	if len(text) > 0 || len(calls) == 0 {
		msg.set("content", textOf(text, ""))
	} else {
		msg.set("content", nil)
	}
	if len(calls) > 0 {
		msg.set("tool_calls", calls)
	}
	return msg, nil
}

func openAIToolCall(p Part) *ordered {
	return obj().set("id", toolCallID(p.ID)).set("type", "function").
		set("function", obj().set("name", p.Name).set("arguments", chatArgumentText(p)))
}

func openAITools(tools []Tool, nested bool) []any {
	out := make([]any, 0, len(tools))
	for _, t := range tools {
		fn := obj()
		if !nested {
			fn.set("type", "function")
		}
		fn.set("name", t.Name)
		if t.Description != "" {
			fn.set("description", t.Description)
		}
		params := t.Parameters
		if params == nil {
			params = emptySchema
		}
		fn.set("parameters", params)
		if t.Strict != nil {
			fn.set("strict", *t.Strict)
		}
		if nested {
			out = append(out, obj().set("type", "function").set("function", fn))
		} else {
			out = append(out, fn)
		}
	}
	return out
}

func openAIToolChoice(c ToolChoice, nested bool) any {
	if c.Mode != ToolChoiceTool {
		return c.Mode
	}
	if nested {
		return obj().set("type", "function").set("function", obj().set("name", c.Name))
	}
	return obj().set("type", "function").set("name", c.Name)
}

func chatResponseFormat(f ResponseFormat) *ordered {
	out := obj().set("type", f.Type)
	if f.Type == FormatJSONSchema {
		spec := obj().set("name", schemaName(f))
		if f.Description != "" {
			spec.set("description", f.Description)
		}
		if f.Schema != nil {
			spec.set("schema", f.Schema)
		}
		if f.Strict != nil {
			spec.set("strict", *f.Strict)
		}
		out.set("json_schema", spec)
	}
	return out
}

func schemaName(f ResponseFormat) string {
	if f.Name != "" {
		return f.Name
	}
	return "response"
}

func (chatCodec) decodeResponse(body []byte, l *losses) (*Response, error) {
	normalized, changed, err := normalizeChatContentParts(body, false, "", true)
	if err != nil {
		return nil, err
	}
	if changed {
		body = normalized
		if err := checkDocument(body, maxResponseBytes); err != nil {
			return nil, err
		}
	}
	top, err := decodeObject(body, "response")
	if err != nil {
		return nil, err
	}
	if _, failed := top.get("error"); failed {
		return nil, errorf(CodeUpstreamFailed, "upstream reported an error")
	}
	if len(restOf(top, "id", "object", "created", "model", "choices", "usage", "system_fingerprint", "service_tier")) > 0 {
		return nil, unsupportedf("response contains an unsupported field")
	}
	resp := &Response{}
	if resp.ID, err = top.str("id", "response id"); err != nil {
		return nil, err
	}
	if resp.Model, err = top.str("model", "response model"); err != nil {
		return nil, err
	}
	rawChoices, ok := top.get("choices")
	if !ok {
		return nil, invalidf("choices is required")
	}
	choices, err := decodeArray(rawChoices, "choices")
	if err != nil {
		return nil, err
	}
	if len(choices) != 1 {
		return nil, unsupportedf("only a single choice can be converted")
	}
	choice, err := decodeObject(choices[0], "choice")
	if err != nil {
		return nil, err
	}
	if len(restOf(choice, "index", "message", "finish_reason", "logprobs")) > 0 {
		return nil, unsupportedf("choice contains an unsupported field")
	}
	if _, err := choice.optInt("index", "choice index"); err != nil {
		return nil, err
	}
	rawMessage, ok := choice.get("message")
	if !ok {
		return nil, invalidf("choice message is required")
	}
	message, err := decodeObject(rawMessage, "choice message")
	if err != nil {
		return nil, err
	}
	if len(restOf(message, "role", "content", "reasoning_content", "reasoning", "refusal", "tool_calls", "annotations")) > 0 {
		return nil, unsupportedf("message contains an unsupported field")
	}
	// The official Chat message carries an annotation list next to its content.
	// An empty or null list has no citation to convert; a nonempty list still
	// has no exact Responses spelling, so it remains unsupported.
	if raw, ok := message.get("annotations"); ok && !emptyOrNullArray(raw) {
		return nil, unsupportedf("message annotations are not supported")
	}
	role, err := message.str("role", "message role")
	if err != nil {
		return nil, err
	}
	if role != "" && role != "assistant" {
		return nil, unsupportedf("message role is not recognized")
	}
	reasoningContent, hasReasoningContent := message.get("reasoning_content")
	reasoning, hasReasoning := message.get("reasoning")
	if hasReasoningContent && hasReasoning {
		return nil, unsupportedf("message carries two reasoning fields")
	}
	if hasReasoningContent || hasReasoning {
		rawReasoning := reasoningContent
		if hasReasoning {
			rawReasoning = reasoning
		}
		text, err := decodeString(rawReasoning, "message reasoning")
		if err != nil {
			return nil, err
		}
		if text != "" {
			resp.Parts = append(resp.Parts, Part{Kind: PartThinking, Text: text})
		}
	}
	if raw, ok := message.get("content"); ok {
		parts, err := decodeChatContent(raw, false, false)
		if err != nil {
			return nil, err
		}
		for _, p := range parts {
			if p.Text != "" {
				resp.Parts = append(resp.Parts, p)
			}
		}
	}
	refusal, err := message.str("refusal", "message refusal")
	if err != nil {
		return nil, err
	}
	if refusal != "" {
		resp.Parts = append(resp.Parts, Part{Kind: PartText, Text: refusal})
	}
	if rawCalls, ok := message.get("tool_calls"); ok {
		calls, err := decodeArray(rawCalls, "tool_calls")
		if err != nil {
			return nil, err
		}
		seen := map[string]bool{}
		for _, rawCall := range calls {
			call, err := decodeChatToolCall(rawCall)
			if err != nil {
				return nil, err
			}
			if call.ID != "" {
				if seen[call.ID] {
					return nil, errorf(CodeInvalidToolCallID, "tool call ID is duplicated")
				}
				seen[call.ID] = true
			} else {
				call.ID = newID("call_")
			}
			resp.Parts = append(resp.Parts, call)
		}
	}
	reason, err := choice.str("finish_reason", "finish_reason")
	if err != nil {
		return nil, err
	}
	if resp.Finish, err = chatFinish(reason); err != nil {
		return nil, err
	}
	if refusal != "" && resp.Finish == FinishStop {
		resp.Finish = FinishRefusal
	}
	observation := ReadUsage(OpenAIChat, body)
	if observation.Invalid {
		// Invalid usage is an observation, not a reason to fail a valid body.
		l.note(LossInvalidUsage)
	}
	resp.Usage = observation.Usage
	return resp, nil
}

func chatFinish(reason string) (Finish, error) {
	switch reason {
	case "stop":
		return FinishStop, nil
	case "length":
		return FinishLength, nil
	case "tool_calls", "function_call":
		return FinishToolCalls, nil
	case "content_filter":
		return FinishContentFilter, nil
	case "":
		return "", errorf(CodeUpstreamFailed, "response has no finish reason")
	}
	return "", errorf(CodeUnmappedFinish, "finish reason is not recognized")
}

func chatFinishReason(f Finish) string {
	switch f {
	case FinishLength:
		return "length"
	case FinishToolCalls:
		return "tool_calls"
	case FinishContentFilter, FinishRefusal:
		return "content_filter"
	}
	return "stop"
}

func (chatCodec) encodeResponse(resp *Response, l *losses) ([]byte, error) {
	if err := ensureResponseSignatures(OpenAIChat, resp); err != nil {
		return nil, err
	}
	if resp.Finish == "" {
		return nil, errorf(CodeUpstreamFailed, "response has no finish reason")
	}
	message := obj().set("role", "assistant")
	var text, thinking []Part
	var calls []any
	for _, p := range resp.Parts {
		switch p.Kind {
		case PartText:
			text = append(text, p)
		case PartThinking:
			if p.Signature != "" || p.Opaque != "" {
				return nil, unsupportedf("thinking signatures cannot be converted")
			}
			if p.Text != "" {
				thinking = append(thinking, Part{Kind: PartText, Text: p.Text})
			}
		case PartToolCall:
			calls = append(calls, openAIToolCall(p))
		default:
			return nil, unsupportedf("response content cannot be represented")
		}
	}
	if len(text) > 0 || len(calls) == 0 {
		message.set("content", textOf(text, ""))
	} else {
		message.set("content", nil)
	}
	if len(thinking) > 0 {
		message.set("reasoning_content", textOf(thinking, "\n\n"))
	}
	if len(calls) > 0 {
		message.set("tool_calls", calls)
	}
	out := obj().set("id", newID("chatcmpl-")).set("object", "chat.completion").set("created", now().Unix()).
		set("model", resp.Model).
		set("choices", []any{obj().set("index", 0).set("message", message).
			set("finish_reason", chatFinishReason(resp.Finish)).set("logprobs", nil)})
	if resp.Usage.Known() {
		out.set("usage", chatUsage(resp.Usage))
	}
	return marshal(out)
}

func chatUsage(u Usage) *ordered {
	out := obj()
	if u.InputTokens != nil {
		out.set("prompt_tokens", *u.InputTokens)
	}
	if u.OutputTokens != nil {
		out.set("completion_tokens", *u.OutputTokens)
	}
	if u.InputTokens != nil && u.OutputTokens != nil {
		if total, ok := addMax(*u.InputTokens, *u.OutputTokens); ok {
			out.set("total_tokens", total)
		}
	}
	if u.CachedTokens != nil {
		out.set("prompt_tokens_details", obj().set("cached_tokens", *u.CachedTokens))
	}
	if u.ReasoningTokens != nil {
		out.set("completion_tokens_details", obj().set("reasoning_tokens", *u.ReasoningTokens))
	}
	return out
}

func (chatCodec) encodeError(_ int, info ErrorInfo) []byte { return openAIError(info) }
