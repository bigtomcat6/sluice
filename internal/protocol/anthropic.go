package protocol

import (
	"encoding/json"
	"strings"
)

// anthropicCodec is Anthropic Messages.
type anthropicCodec struct{}

// minThinkingBudget is the smallest budget Anthropic accepts for thinking.
const minThinkingBudget = 1024

// anthropicEfforts is the verified output_config.effort vocabulary. A value
// outside it has no exact Messages spelling and is refused instead of
// approximated.
var anthropicEfforts = map[string]bool{
	"low": true, "medium": true, "high": true, "xhigh": true, "max": true,
}

func (anthropicCodec) decodeRequest(body []byte, ctx *requestContext) (*Request, error) {
	top, err := decodeObject(body, "request")
	if err != nil {
		return nil, err
	}
	l := ctx.losses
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
	rawMax, ok := f.take("max_tokens")
	if !ok {
		return nil, invalidf("max_tokens is required")
	}
	maxTokens, err := decodeInt(rawMax, "max_tokens")
	if err != nil || maxTokens <= 0 {
		return nil, invalidf("max_tokens must be a positive integer")
	}
	req.MaxTokens = &maxTokens
	if raw, ok := f.take("system"); ok {
		if req.System, err = decodeAnthropicSystem(raw, l); err != nil {
			return nil, err
		}
	}
	// Claude-style metadata and safety identifiers are informational hints.
	// They have no shared conversation meaning, so they are dropped with the
	// fixed hint loss. An explicit null is absent, matching the source profile.
	if raw, ok := f.take("metadata"); ok {
		if _, err := decodeObject(raw, "metadata"); err != nil {
			return nil, err
		}
		l.note(LossHintField)
	}
	if raw, ok := f.take("safety_identifier"); ok {
		if _, err := decodeString(raw, "safety_identifier"); err != nil {
			return nil, err
		}
		l.note(LossHintField)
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
		m, err := decodeAnthropicMessage(raw, l, ctx.strictImages)
		if err != nil {
			return nil, err
		}
		if len(m.Parts) > 0 {
			req.Messages = append(req.Messages, m)
		}
	}
	if raw, ok := f.take("tools"); ok {
		if req.Tools, err = decodeAnthropicTools(raw, l); err != nil {
			return nil, err
		}
	}
	if raw, ok := f.take("tool_choice"); ok {
		if err := decodeAnthropicToolChoice(raw, req); err != nil {
			return nil, err
		}
	}
	if raw, ok := f.take("thinking"); ok {
		if req.Reasoning, err = decodeAnthropicThinking(raw); err != nil {
			return nil, err
		}
	}
	if raw, ok := f.take("output_config"); ok {
		if err := decodeAnthropicOutputConfig(req, raw); err != nil {
			return nil, err
		}
	}
	if raw, ok := f.take("context_management"); ok {
		context, err := decodeAnthropicContextManagement(raw)
		if err != nil {
			return nil, err
		}
		req.ContextManagement = context
	}
	if err := decodeSampling(f, req, samplingKeys{temperature: "temperature", topP: "top_p", topK: "top_k"}); err != nil {
		return nil, err
	}
	if raw, ok := f.take("stop_sequences"); ok {
		if req.Stop, err = decodeStop(raw); err != nil {
			return nil, err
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

func decodeAnthropicSystem(raw json.RawMessage, l *losses) ([]Part, error) {
	if firstByte(raw) == '"' {
		text, err := decodeString(raw, "system")
		if err != nil {
			return nil, err
		}
		return []Part{{Kind: PartText, Text: text}}, nil
	}
	blocks, err := decodeArray(raw, "system")
	if err != nil {
		return nil, err
	}
	var parts []Part
	for _, rawBlock := range blocks {
		block, err := decodeObject(rawBlock, "system block")
		if err != nil {
			return nil, err
		}
		if err := acceptAnthropicCacheControl(block, l); err != nil {
			return nil, err
		}
		if len(restOf(block, "type", "text")) > 0 {
			return nil, unsupportedf("system block contains an unsupported field")
		}
		kind, err := block.requiredStr("type", "system block type")
		if err != nil || kind != "text" {
			return nil, invalidf("system blocks must be text")
		}
		text, err := block.requiredStr("text", "system text")
		if err != nil {
			return nil, err
		}
		parts = append(parts, Part{Kind: PartText, Text: text})
	}
	return parts, nil
}

// acceptAnthropicCacheControl validates one prompt-cache marker and drops it.
// The marker is provider guidance rather than conversation content, so a
// target without the marker keeps the request and records the fixed loss.
func acceptAnthropicCacheControl(block object, l *losses) error {
	raw, ok := block["cache_control"]
	if !ok {
		return nil
	}
	if isNull(raw) {
		return invalidf("cache_control must be an object")
	}
	if _, err := decodeObject(raw, "cache_control"); err != nil {
		return err
	}
	delete(block, "cache_control")
	l.note(LossCacheControl)
	return nil
}

func decodeAnthropicMessage(raw json.RawMessage, l *losses, strictImages bool) (Message, error) {
	m, err := decodeObject(raw, "message")
	if err != nil {
		return Message{}, err
	}
	if len(restOf(m, "role", "content")) > 0 {
		return Message{}, unsupportedf("message contains an unsupported field")
	}
	role, err := m.requiredStr("role", "message role")
	if err != nil {
		return Message{}, err
	}
	if role != "user" && role != "assistant" && role != "system" {
		return Message{}, invalidf("message role is not recognized")
	}
	rawContent, ok := m.get("content")
	if !ok {
		return Message{}, invalidf("message content is required")
	}
	if role == "system" {
		parts, err := decodeAnthropicContent(rawContent, l, false, false, false)
		if err != nil {
			return Message{}, err
		}
		for _, p := range parts {
			if p.Kind != PartText {
				return Message{}, invalidf("system content must be text")
			}
		}
		return Message{Role: RoleSystem, Parts: parts}, nil
	}
	parts, err := decodeAnthropicContent(rawContent, l, true, role == "user", strictImages)
	if err != nil {
		return Message{}, err
	}
	return Message{Role: Role(role), Parts: parts}, nil
}

// decodeAnthropicContent reads request content when allowResults is set and
// response content otherwise. Images and documents are only ever user request
// content, so allowMedia is true only for a user turn's top-level blocks.
func decodeAnthropicContent(raw json.RawMessage, l *losses, allowResults, allowMedia, strictImages bool) ([]Part, error) {
	if firstByte(raw) == '"' {
		text, err := decodeString(raw, "content")
		if err != nil {
			return nil, err
		}
		return []Part{{Kind: PartText, Text: text}}, nil
	}
	blocks, err := decodeArray(raw, "content")
	if err != nil {
		return nil, err
	}
	var parts []Part
	for _, rawBlock := range blocks {
		part, keep, err := decodeAnthropicBlock(rawBlock, l, allowResults, allowMedia, strictImages)
		if err != nil {
			return nil, err
		}
		if keep {
			parts = append(parts, part)
		}
	}
	return parts, nil
}

func decodeAnthropicBlock(raw json.RawMessage, l *losses, allowResults, allowMedia, strictImages bool) (Part, bool, error) {
	block, err := decodeObject(raw, "content block")
	if err != nil {
		return Part{}, false, err
	}
	if err := acceptAnthropicCacheControl(block, l); err != nil {
		return Part{}, false, err
	}
	kind, err := block.requiredStr("type", "content block type")
	if err != nil {
		return Part{}, false, err
	}
	switch kind {
	case "text":
		if len(restOf(block, "type", "text")) > 0 {
			return Part{}, false, unsupportedf("text block contains an unsupported field")
		}
		text, err := block.requiredStr("text", "text block")
		return Part{Kind: PartText, Text: text}, err == nil, err
	case "tool_use":
		if len(restOf(block, "type", "id", "name", "input")) > 0 {
			return Part{}, false, unsupportedf("tool_use contains an unsupported field")
		}
		id, err := block.requiredStr("id", "tool_use id")
		if err != nil {
			return Part{}, false, err
		}
		name, err := block.requiredStr("name", "tool_use name")
		if err != nil {
			return Part{}, false, err
		}
		input, ok := block.get("input")
		if !ok || firstByte(input) != '{' {
			return Part{}, false, invalidf("tool_use input must be an object")
		}
		return Part{Kind: PartToolCall, ID: id, Name: name, Args: input}, true, nil
	case "tool_result":
		if !allowResults {
			return Part{}, false, unsupportedf("response content is not assistant output")
		}
		if len(restOf(block, "type", "tool_use_id", "content", "is_error")) > 0 {
			return Part{}, false, unsupportedf("tool_result contains an unsupported field")
		}
		id, err := block.requiredStr("tool_use_id", "tool_result tool_use_id")
		if err != nil {
			return Part{}, false, err
		}
		part := Part{Kind: PartToolResult, CallID: id}
		if rawContent, ok := block.get("content"); ok {
			if part.Content, err = decodeAnthropicToolContent(rawContent, l); err != nil {
				return Part{}, false, err
			}
		}
		isError, err := block.optBool("is_error", "tool_result is_error")
		if err != nil {
			return Part{}, false, err
		}
		part.IsError = isError != nil && *isError
		return part, true, nil
	case "thinking":
		if len(restOf(block, "type", "thinking", "signature")) > 0 {
			return Part{}, false, unsupportedf("thinking block contains an unsupported field")
		}
		text, err := block.str("thinking", "thinking text")
		if err != nil {
			return Part{}, false, err
		}
		signature, err := block.str("signature", "thinking signature")
		if err != nil {
			return Part{}, false, err
		}
		return Part{Kind: PartThinking, Text: text, Signature: signature, Origin: AnthropicMessages}, true, nil
	case "redacted_thinking":
		if len(restOf(block, "type", "data")) > 0 {
			return Part{}, false, unsupportedf("redacted_thinking contains an unsupported field")
		}
		data, err := block.requiredStr("data", "redacted_thinking data")
		if err != nil {
			return Part{}, false, err
		}
		return Part{Kind: PartThinking, Opaque: data, Origin: AnthropicMessages}, true, nil
	case "image":
		if !allowMedia {
			return Part{}, false, unsupportedf("multimodal content cannot be converted")
		}
		if len(restOf(block, "type", "source")) > 0 {
			return Part{}, false, unsupportedf("image block contains an unsupported field")
		}
		rawSource, ok := block.get("source")
		if !ok {
			return Part{}, false, invalidf("image source is required")
		}
		part, err := decodeAnthropicImageSource(rawSource, strictImages)
		if err != nil {
			return Part{}, false, err
		}
		return part, true, nil
	case "document":
		if !allowMedia {
			return Part{}, false, unsupportedf("multimodal content cannot be converted")
		}
		part, err := decodeAnthropicDocumentBlock(block)
		if err != nil {
			return Part{}, false, err
		}
		return part, true, nil
	case "search_result":
		return Part{}, false, unsupportedf("multimodal content cannot be converted")
	}
	return Part{}, false, unsupportedf("content block type is not supported")
}

// decodeAnthropicImageSource reads one image source. Anthropic carries exactly
// one of base64 bytes or an absolute URL; the file (ID) variant has no
// representable source in this release. The shared validator owns byte,
// media-type and URL rules so no codec keeps a second copy of them.
func decodeAnthropicImageSource(raw json.RawMessage, strictImages bool) (Part, error) {
	source, err := decodeObject(raw, "image source")
	if err != nil {
		return Part{}, err
	}
	kind, err := source.requiredStr("type", "image source type")
	if err != nil {
		return Part{}, err
	}
	part := Part{Kind: PartImage}
	switch kind {
	case "base64":
		if len(restOf(source, "type", "media_type", "data")) > 0 {
			return Part{}, unsupportedf("image source contains an unsupported field")
		}
		if part.MediaType, err = source.requiredStr("media_type", "image media type"); err != nil {
			return Part{}, err
		}
		if part.Data, err = source.requiredStr("data", "image data"); err != nil {
			return Part{}, err
		}
		if strictImages {
			err = validateInlineImageStrict(part.MediaType, part.Data)
		} else {
			part.MediaType, err = canonicalImageMediaType(part.MediaType, part.Data)
		}
		if err != nil {
			return Part{}, err
		}
	case "url":
		if len(restOf(source, "type", "url")) > 0 {
			return Part{}, unsupportedf("image source contains an unsupported field")
		}
		if part.URL, err = source.requiredStr("url", "image url"); err != nil {
			return Part{}, err
		}
	case "file":
		return Part{}, unsupportedf("image file sources cannot be converted")
	default:
		return Part{}, unsupportedf("image source type is not supported")
	}
	if err := ValidateImagePart(part); err != nil {
		return Part{}, err
	}
	return part, nil
}

// decodeAnthropicDocumentBlock reads one user document block. This release
// admits base64 and URL PDFs plus the explicit plain-text source; file and
// container-upload sources, enabled citations and any metadata the source did
// not name are errors. The shared validator owns source, metadata and citation
// closure checks, so the codec never keeps a second copy of those rules.
func decodeAnthropicDocumentBlock(block object) (Part, error) {
	if len(restOf(block, "type", "source", "title", "context", "citations")) > 0 {
		return Part{}, unsupportedf("document block contains an unsupported field")
	}
	title, err := documentWireString(block, "title", "document title", false)
	if err != nil {
		return Part{}, err
	}
	contextText, err := documentWireString(block, "context", "document context", false)
	if err != nil {
		return Part{}, err
	}
	citations, err := documentCitations(block)
	if err != nil {
		return Part{}, err
	}
	rawSource, ok := block.get("source")
	if !ok {
		return Part{}, invalidf("document block source is required")
	}
	source, err := decodeObject(rawSource, "document source")
	if err != nil {
		return Part{}, err
	}
	kind, err := source.requiredStr("type", "document source type")
	if err != nil {
		return Part{}, err
	}
	document := DocumentInput{Title: title, Context: contextText, CitationsEnabled: citations}
	switch kind {
	case "base64":
		if len(restOf(source, "type", "media_type", "data")) > 0 {
			return Part{}, unsupportedf("document source contains an unsupported field")
		}
		mediaType, err := documentWireString(source, "media_type", "document media type", true)
		if err != nil {
			return Part{}, err
		}
		if mediaType != documentPDF {
			return Part{}, unsupportedf("document base64 source only supports PDF")
		}
		data, err := documentWireString(source, "data", "document data", true)
		if err != nil {
			return Part{}, err
		}
		document.MediaType, document.Data = mediaType, data
	case "text":
		if len(restOf(source, "type", "media_type", "data")) > 0 {
			return Part{}, unsupportedf("document source contains an unsupported field")
		}
		mediaType, err := documentWireString(source, "media_type", "document media type", true)
		if err != nil {
			return Part{}, err
		}
		if mediaType != documentText {
			return Part{}, unsupportedf("document text source only supports text/plain")
		}
		data, err := documentWireString(source, "data", "document text", true)
		if err != nil {
			return Part{}, err
		}
		document.MediaType, document.Data = mediaType, data
	case "url":
		if len(restOf(source, "type", "url")) > 0 {
			return Part{}, unsupportedf("document source contains an unsupported field")
		}
		ref, err := documentWireString(source, "url", "document URL", true)
		if err != nil {
			return Part{}, err
		}
		document.URL = ref
	default:
		return Part{}, unsupportedf("document source type is not supported")
	}
	part := Part{Kind: PartDocument, Document: &document}
	if err := ValidateDocumentPart(part); err != nil {
		return Part{}, err
	}
	return part, nil
}

func decodeAnthropicToolContent(raw json.RawMessage, l *losses) ([]Part, error) {
	if firstByte(raw) == '"' {
		text, err := decodeString(raw, "tool result content")
		if err != nil {
			return nil, err
		}
		return []Part{{Kind: PartText, Text: text}}, nil
	}
	blocks, err := decodeArray(raw, "tool result content")
	if err != nil {
		return nil, err
	}
	var parts []Part
	for _, rawBlock := range blocks {
		block, err := decodeObject(rawBlock, "tool result block")
		if err != nil {
			return nil, err
		}
		if err := acceptAnthropicCacheControl(block, l); err != nil {
			return nil, err
		}
		if len(restOf(block, "type", "text")) > 0 {
			return nil, unsupportedf("tool result block contains an unsupported field")
		}
		kind, err := block.requiredStr("type", "tool result block type")
		if err != nil {
			return nil, err
		}
		if kind != "text" {
			return nil, unsupportedf("tool result content cannot be represented")
		}
		text, err := block.requiredStr("text", "tool result text")
		if err != nil {
			return nil, err
		}
		parts = append(parts, Part{Kind: PartText, Text: text})
	}
	return parts, nil
}

func decodeAnthropicTools(raw json.RawMessage, l *losses) ([]Tool, error) {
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
		if err := acceptAnthropicCacheControl(item, l); err != nil {
			return nil, err
		}
		kind, err := item.str("type", "tool type")
		if err != nil {
			return nil, err
		}
		if kind != "" && kind != "custom" {
			return nil, unsupportedf("only client function tools can be converted")
		}
		tool, err := decodeToolDefinitionSchema(item, "input_schema", "tool function", "type", "defer_loading")
		if err != nil {
			return nil, err
		}
		if raw, ok := item.get("defer_loading"); ok && !isNull(raw) {
			deferred, err := decodeBool(raw, "tool defer_loading")
			if err != nil {
				return nil, err
			}
			if deferred {
				// Deferred loading is a scheduling hint; the tool itself is sent
				// eagerly, so only the hint is lost.
				l.note(LossHintField)
			}
		}
		tools = append(tools, tool)
	}
	return tools, nil
}

func decodeAnthropicToolChoice(raw json.RawMessage, req *Request) error {
	choice, err := decodeObject(raw, "tool_choice")
	if err != nil {
		return err
	}
	if len(restOf(choice, "type", "name", "disable_parallel_tool_use")) > 0 {
		return unsupportedf("tool_choice contains an unsupported field")
	}
	kind, err := choice.requiredStr("type", "tool_choice type")
	if err != nil {
		return err
	}
	out := &ToolChoice{}
	switch kind {
	case "auto":
		out.Mode = ToolChoiceAuto
	case "any":
		out.Mode = ToolChoiceRequired
	case "none":
		out.Mode = ToolChoiceNone
	case "tool":
		name, err := choice.requiredStr("name", "tool_choice name")
		if err != nil {
			return err
		}
		out.Mode, out.Name = ToolChoiceTool, name
	default:
		return invalidf("tool_choice type is not recognized")
	}
	if kind != "tool" {
		if _, hasName := choice.get("name"); hasName {
			return unsupportedf("tool_choice name is not supported")
		}
	}
	disable, err := choice.optBool("disable_parallel_tool_use", "disable_parallel_tool_use")
	if err != nil {
		return err
	}
	if disable != nil {
		parallel := !*disable
		req.ParallelToolCalls = &parallel
	}
	req.ToolChoice = out
	return nil
}

func decodeAnthropicThinking(raw json.RawMessage) (*Reasoning, error) {
	thinking, err := decodeObject(raw, "thinking")
	if err != nil {
		return nil, err
	}
	kind, err := thinking.requiredStr("type", "thinking type")
	if err != nil {
		return nil, err
	}
	switch kind {
	case "enabled":
		if len(restOf(thinking, "type", "budget_tokens", "display")) > 0 {
			return nil, unsupportedf("thinking contains an unsupported field")
		}
		if err := validateAnthropicThinkingDisplay(thinking); err != nil {
			return nil, err
		}
		budget, err := thinking.optInt("budget_tokens", "thinking budget_tokens")
		if err != nil {
			return nil, err
		}
		if budget == nil || *budget < 1 {
			return nil, invalidf("thinking budget_tokens must be positive")
		}
		return &Reasoning{BudgetTokens: budget}, nil
	case "disabled":
		if len(restOf(thinking, "type", "display")) > 0 {
			return nil, unsupportedf("thinking contains an unsupported field")
		}
		if err := validateAnthropicThinkingDisplay(thinking); err != nil {
			return nil, err
		}
		return &Reasoning{Disabled: true}, nil
	case "adaptive":
		if len(restOf(thinking, "type", "display")) > 0 {
			return nil, unsupportedf("thinking contains an unsupported field")
		}
		if err := validateAnthropicThinkingDisplay(thinking); err != nil {
			return nil, err
		}
		return &Reasoning{}, nil
	}
	return nil, invalidf("thinking type is not recognized")
}

// validateAnthropicThinkingDisplay accepts the presentation hint without
// forcing a target to approximate it. A same-protocol target keeps its own raw
// request; a conversion only validates the source spelling.
func validateAnthropicThinkingDisplay(thinking object) error {
	raw, ok := thinking.get("display")
	if !ok || isNull(raw) {
		return nil
	}
	display, err := decodeString(raw, "thinking display")
	if err != nil {
		return err
	}
	switch display {
	case "summarized", "omitted":
		return nil
	}
	return invalidf("thinking display is not recognized")
}

// decodeAnthropicContextManagement validates the server-side history-control
// envelope and keeps its exact edit objects. A Messages target can replay them;
// a foreign target records its own loss accounting in the conversion layer.
func decodeAnthropicContextManagement(raw json.RawMessage) (json.RawMessage, error) {
	context, err := decodeObject(raw, "context_management")
	if err != nil {
		return nil, err
	}
	if len(restOf(context, "edits")) > 0 {
		return nil, unsupportedf("context_management contains an unsupported field")
	}
	rawEdits, ok := context.get("edits")
	if !ok || isNull(rawEdits) {
		return nil, invalidf("context_management edits is required")
	}
	edits, err := decodeArray(rawEdits, "context_management edits")
	if err != nil {
		return nil, err
	}
	if len(edits) == 0 {
		return nil, invalidf("context_management edits must not be empty")
	}
	for _, rawEdit := range edits {
		edit, err := decodeObject(rawEdit, "context management edit")
		if err != nil {
			return nil, err
		}
		kind, err := edit.requiredStr("type", "context management edit type")
		if err != nil {
			return nil, err
		}
		if kind == "" {
			return nil, invalidf("context management edit type is required")
		}
	}
	return append(json.RawMessage(nil), raw...), nil
}

// decodeAnthropicOutputConfig reads the verified effort member and the
// structured-output format. Other members stay unsupported instead of being
// dropped, and an effort on top of a budget or an explicit off is
// contradictory rather than a repairable control.
func decodeAnthropicOutputConfig(req *Request, raw json.RawMessage) error {
	output, err := decodeObject(raw, "output_config")
	if err != nil {
		return err
	}
	if len(restOf(output, "effort", "format")) > 0 {
		return unsupportedf("output_config contains an unsupported field")
	}
	if rawFormat, ok := output.get("format"); ok {
		format, err := decodeObject(rawFormat, "output_config format")
		if err != nil {
			return err
		}
		kind, err := format.requiredStr("type", "output_config format type")
		if err != nil {
			return err
		}
		if kind != FormatJSONSchema {
			return unsupportedf("output_config format type cannot be converted")
		}
		if len(restOf(format, "type", "schema")) > 0 {
			return unsupportedf("output_config format contains an unsupported field")
		}
		rawSchema, ok := format.get("schema")
		if !ok || firstByte(rawSchema) != '{' {
			return invalidf("output_config format schema must be an object")
		}
		req.ResponseFormat = &ResponseFormat{Type: FormatJSONSchema, Schema: rawSchema}
	}
	rawEffort, exists := output.get("effort")
	if !exists {
		return nil
	}
	effort, err := decodeString(rawEffort, "output_config effort")
	if err != nil {
		return err
	}
	effort = strings.ToLower(effort)
	if !anthropicEfforts[effort] {
		return invalidf("output_config effort is not recognized")
	}
	if req.Reasoning != nil {
		if req.Reasoning.Disabled || req.Reasoning.BudgetTokens != nil {
			return unsupportedf("thinking and output_config.effort conflict")
		}
	}
	req.Reasoning = &Reasoning{Effort: effort}
	return nil
}

func (anthropicCodec) encodeRequest(req *Request, ctx *requestContext) ([]byte, error) {
	dropForeignRequestThinking(req, AnthropicMessages, ctx.losses)
	if err := ensureRequestSignatures(AnthropicMessages, req); err != nil {
		return nil, err
	}
	l := ctx.losses
	ctx.losses.dropHints(req)
	var maxTokens int64
	switch {
	case req.MaxTokens != nil:
		maxTokens = *req.MaxTokens
	case ctx.opts.DefaultMaxTokens > 0:
		maxTokens = ctx.opts.DefaultMaxTokens
	default:
		return nil, errorf(CodeMissingMaxTokens, "Anthropic Messages requires an output token limit")
	}
	if maxTokens <= 0 {
		return nil, errorf(CodeMissingMaxTokens, "Anthropic Messages requires a positive output token limit")
	}
	out := obj().set("model", req.Model).set("max_tokens", maxTokens)
	if len(req.System) > 0 {
		for _, p := range req.System {
			if p.Kind != PartText {
				return nil, unsupportedf("system content cannot be represented")
			}
		}
		out.set("system", textOf(req.System, "\n\n"))
	}
	var messages []any
	for _, m := range mergeTurns(req.Messages) {
		blocks, err := anthropicBlocks(m, l)
		if err != nil {
			return nil, err
		}
		if len(blocks) > 0 {
			messages = append(messages, obj().set("role", string(m.Role)).set("content", blocks))
		}
	}
	out.set("messages", messages)
	if len(req.Tools) > 0 {
		var tools []any
		for _, t := range req.Tools {
			if t.Custom {
				return nil, unsupportedf("Responses custom tools cannot be represented in Messages")
			}
			tool := obj().set("name", t.Name)
			if t.Description != "" {
				tool.set("description", t.Description)
			}
			params := t.Parameters
			if params == nil {
				params = emptySchema
			}
			tool.set("input_schema", params)
			if t.Strict != nil && *t.Strict {
				if err := l.add(LossToolStrict); err != nil {
					return nil, err
				}
			}
			tools = append(tools, tool)
		}
		out.set("tools", tools)
	}
	if choice := anthropicToolChoice(req); choice != nil {
		out.set("tool_choice", choice)
	}
	thinkingOn := false
	outputConfig := obj()
	hasOutputConfig := false
	if req.Reasoning != nil {
		switch {
		case req.Reasoning.Disabled || req.Reasoning.Effort == "none":
			out.set("thinking", obj().set("type", "disabled"))
		case req.Reasoning.BudgetTokens != nil:
			if *req.Reasoning.BudgetTokens < minThinkingBudget {
				return nil, unsupportedf("thinking budget is below the target minimum")
			}
			out.set("thinking", obj().set("type", "enabled").set("budget_tokens", *req.Reasoning.BudgetTokens))
			thinkingOn = true
		case req.Reasoning.Effort != "":
			if !anthropicEfforts[req.Reasoning.Effort] {
				return nil, unsupportedf("reasoning effort has no exact Messages spelling")
			}
			// Effort alone does not enable thinking on this target; the
			// adaptive switch is part of the verified spelling.
			out.set("thinking", obj().set("type", "adaptive"))
			outputConfig.set("effort", req.Reasoning.Effort)
			hasOutputConfig = true
			thinkingOn = true
		default:
			out.set("thinking", obj().set("type", "adaptive"))
			thinkingOn = true
		}
	}
	switch {
	case req.ResponseFormat == nil || req.ResponseFormat.Type == FormatText:
	case req.ResponseFormat.Type == FormatJSONSchema:
		if len(req.ResponseFormat.Schema) == 0 || firstByte(req.ResponseFormat.Schema) != '{' {
			return nil, invalidf("json_schema response format requires an object schema")
		}
		outputConfig.set("format", obj().set("type", FormatJSONSchema).set("schema", req.ResponseFormat.Schema))
		hasOutputConfig = true
	default:
		if err := l.add(LossResponseFormat); err != nil {
			return nil, err
		}
	}
	if hasOutputConfig {
		out.set("output_config", outputConfig)
	}
	if thinkingOn && (req.Temperature != "" || req.TopP != "" || req.TopK != nil) {
		if err := l.add(LossSampling); err != nil {
			return nil, err
		}
	} else {
		setNumber(out, "temperature", req.Temperature)
		setNumber(out, "top_p", req.TopP)
		if req.TopK != nil {
			out.set("top_k", *req.TopK)
		}
	}
	if len(req.Stop) > 0 {
		out.set("stop_sequences", req.Stop)
	}
	if req.Seed != nil || req.PresencePenalty != "" || req.FrequencyPenalty != "" {
		if err := l.add(LossSampling); err != nil {
			return nil, err
		}
	}
	if len(req.ContextManagement) > 0 {
		out.set("context_management", req.ContextManagement)
	}
	out.set("stream", req.Stream)
	return marshal(out)
}

func anthropicToolChoice(req *Request) *ordered {
	var choice *ordered
	if req.ToolChoice != nil {
		switch req.ToolChoice.Mode {
		case ToolChoiceAuto:
			choice = obj().set("type", "auto")
		case ToolChoiceNone:
			choice = obj().set("type", "none")
		case ToolChoiceRequired:
			choice = obj().set("type", "any")
		case ToolChoiceTool:
			choice = obj().set("type", "tool").set("name", req.ToolChoice.Name)
		}
	}
	if req.ParallelToolCalls != nil && !*req.ParallelToolCalls && len(req.Tools) > 0 {
		if choice == nil {
			choice = obj().set("type", "auto")
		}
		choice.set("disable_parallel_tool_use", true)
	}
	return choice
}

// anthropicBlocks writes one turn. Tool results lead a user turn, as
// Anthropic requires them before any other content of the turn.
func anthropicBlocks(m Message, l *losses) ([]any, error) {
	var results, blocks []any
	for _, p := range m.Parts {
		switch p.Kind {
		case PartText:
			if p.Text != "" {
				blocks = append(blocks, obj().set("type", "text").set("text", p.Text))
			}
		case PartToolResult:
			if p.CallID == "" {
				return nil, unsupportedf("tool result has no call ID")
			}
			for _, c := range p.Content {
				if c.Kind != PartText {
					return nil, unsupportedf("tool result content cannot be represented")
				}
			}
			result := obj().set("type", "tool_result").set("tool_use_id", anthropicToolID(p.CallID))
			result.set("content", textOf(p.Content, "\n"))
			if p.IsError {
				result.set("is_error", true)
			}
			results = append(results, result)
		case PartImage:
			if m.Role != RoleUser {
				return nil, unsupportedf("image content cannot be represented")
			}
			block, err := anthropicImageBlock(p)
			if err != nil {
				return nil, err
			}
			blocks = append(blocks, block)
		case PartDocument:
			if m.Role != RoleUser {
				return nil, unsupportedf("document content cannot be represented")
			}
			block, err := anthropicDocumentBlock(p)
			if err != nil {
				return nil, err
			}
			blocks = append(blocks, block)
		case PartToolCall:
			if p.Custom {
				return nil, unsupportedf("Responses custom tool calls cannot be represented in Messages")
			}
			args, err := objectArgs(p)
			if err != nil {
				return nil, err
			}
			blocks = append(blocks, obj().set("type", "tool_use").set("id", anthropicToolID(toolCallID(p.ID))).
				set("name", p.Name).set("input", args))
		case PartThinking:
			switch {
			case p.Origin == AnthropicMessages && p.Opaque != "":
				blocks = append(blocks, obj().set("type", "redacted_thinking").set("data", p.Opaque))
			case p.Origin == AnthropicMessages:
				blocks = append(blocks, obj().set("type", "thinking").set("thinking", p.Text).set("signature", p.Signature))
			default:
				// The foreign signature was removed before the guard. Anthropic
				// has no history shape for another protocol's thinking text.
				if p.Text != "" {
					l.note(LossThinking)
				}
			}
		default:
			return nil, unsupportedf("message content cannot be represented")
		}
	}
	return append(results, blocks...), nil
}

// anthropicImageBlock writes one user image in IR order. Anthropic has no
// detail field, so an explicit detail is refused instead of being dropped.
func anthropicImageBlock(p Part) (*ordered, error) {
	if p.Detail != "" {
		return nil, unsupportedf("image detail cannot be represented")
	}
	if err := ValidateImagePart(p); err != nil {
		return nil, err
	}
	source := obj()
	if p.URL != "" {
		source.set("type", "url").set("url", p.URL)
	} else {
		source.set("type", "base64").set("media_type", p.MediaType).set("data", p.Data)
	}
	return obj().set("type", "image").set("source", source), nil
}

// anthropicDocumentBlock writes one user document in IR order. Anthropic can
// carry title, context and an explicit citations false, but has no filename or
// PDF detail field; an inline Chat/Responses filename becomes the title, while
// a URL keeps the old filename guard. Enabled citations remain refused here so
// same-wire Messages and excluded targets keep their prior behavior.
func anthropicDocumentBlock(p Part) (*ordered, error) {
	if err := ValidateDocumentPart(p); err != nil {
		return nil, err
	}
	d := p.Document
	if d.Detail != "" {
		return nil, unsupportedf("document detail cannot be represented")
	}
	if d.URL != "" && d.Filename != "" {
		return nil, unsupportedf("document filename cannot be represented")
	}
	if d.CitationsEnabled != nil && *d.CitationsEnabled {
		return nil, unsupportedf("document citations cannot be enabled")
	}
	source := obj()
	switch {
	case d.URL != "":
		source.set("type", "url").set("url", d.URL)
	case d.MediaType == documentText:
		source.set("type", "text").set("media_type", documentText).set("data", d.Data)
	case d.MediaType == documentPDF:
		source.set("type", "base64").set("media_type", documentPDF).set("data", d.Data)
	default:
		return nil, unsupportedf("document media type cannot be represented")
	}
	block := obj().set("type", "document").set("source", source)
	title := d.Title
	if title == "" && d.URL == "" {
		title = d.Filename
	}
	if title != "" {
		block.set("title", title)
	}
	if d.Context != "" {
		block.set("context", d.Context)
	}
	if d.CitationsEnabled != nil {
		block.set("citations", obj().set("enabled", false))
	}
	return block, nil
}

func anthropicToolID(id string) string {
	ok := id != ""
	for i := 0; i < len(id) && ok; i++ {
		ok = isToolIDByte(id[i])
	}
	if ok {
		return id
	}
	var b strings.Builder
	for i := 0; i < len(id); i++ {
		if isToolIDByte(id[i]) {
			b.WriteByte(id[i])
		} else {
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "toolu_empty"
	}
	return b.String()
}

func isToolIDByte(c byte) bool {
	return c == '_' || c == '-' || (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func (anthropicCodec) decodeResponse(body []byte, l *losses) (*Response, error) {
	top, err := decodeObject(body, "response")
	if err != nil {
		return nil, err
	}
	if kind, _ := top.str("type", "response type"); kind == "error" {
		return nil, errorf(CodeUpstreamFailed, "upstream returned an error")
	}
	if len(restOf(top, "id", "type", "role", "model", "content", "stop_reason", "stop_sequence", "usage")) > 0 {
		return nil, unsupportedf("response contains an unsupported field")
	}
	resp := &Response{}
	if resp.ID, err = top.str("id", "response id"); err != nil {
		return nil, err
	}
	if resp.Model, err = top.str("model", "response model"); err != nil {
		return nil, err
	}
	if kind, err := top.str("type", "response type"); err != nil {
		return nil, err
	} else if kind != "" && kind != "message" {
		return nil, unsupportedf("response type is not supported")
	}
	rawContent, ok := top.get("content")
	if !ok {
		return nil, invalidf("content is required")
	}
	if resp.Parts, err = decodeAnthropicContent(rawContent, l, false, false, false); err != nil {
		return nil, err
	}
	reason, err := top.str("stop_reason", "stop_reason")
	if err != nil {
		return nil, err
	}
	if resp.StopSequence, err = top.str("stop_sequence", "stop_sequence"); err != nil {
		return nil, err
	}
	if resp.Finish, err = anthropicFinish(reason); err != nil {
		return nil, err
	}
	observation := ReadUsage(AnthropicMessages, body)
	if observation.Invalid {
		l.note(LossInvalidUsage)
	}
	resp.Usage = observation.Usage
	return resp, nil
}

func anthropicFinish(reason string) (Finish, error) {
	switch reason {
	case "end_turn", "stop_sequence":
		return FinishStop, nil
	case "max_tokens", "model_context_window_exceeded":
		return FinishLength, nil
	case "tool_use":
		return FinishToolCalls, nil
	case "refusal":
		return FinishRefusal, nil
	case "":
		return "", errorf(CodeUpstreamFailed, "response has no stop reason")
	}
	return "", errorf(CodeUnmappedFinish, "stop reason is not recognized")
}

func anthropicStopReason(f Finish, stopSeq string) string {
	switch f {
	case FinishLength:
		return "max_tokens"
	case FinishToolCalls:
		return "tool_use"
	case FinishContentFilter, FinishRefusal:
		return "refusal"
	}
	if stopSeq != "" {
		return "stop_sequence"
	}
	return "end_turn"
}

func (anthropicCodec) encodeResponse(resp *Response, l *losses) ([]byte, error) {
	if err := ensureResponseSignatures(AnthropicMessages, resp); err != nil {
		return nil, err
	}
	if resp.Finish == "" {
		return nil, errorf(CodeUpstreamFailed, "response has no finish reason")
	}
	var content []any
	for _, p := range resp.Parts {
		switch p.Kind {
		case PartText:
			if p.Text != "" {
				content = append(content, obj().set("type", "text").set("text", p.Text))
			}
		case PartToolCall:
			args, err := objectArgs(p)
			if err != nil {
				return nil, err
			}
			content = append(content, obj().set("type", "tool_use").set("id", anthropicToolID(toolCallID(p.ID))).
				set("name", p.Name).set("input", args))
		case PartThinking:
			block, err := anthropicThinkingOutput(p, l)
			if err != nil {
				return nil, err
			}
			if block != nil {
				content = append(content, block)
			}
		default:
			return nil, unsupportedf("response content cannot be represented")
		}
	}
	if content == nil {
		content = []any{}
	}
	var stopSeq any
	if resp.StopSequence != "" {
		stopSeq = resp.StopSequence
	}
	out := obj().set("id", newID("msg_")).set("type", "message").set("role", "assistant").set("model", resp.Model).
		set("content", content).set("stop_reason", anthropicStopReason(resp.Finish, resp.StopSequence)).
		set("stop_sequence", stopSeq).set("usage", anthropicUsage(resp.Usage))
	return marshal(out)
}

func anthropicThinkingOutput(p Part, l *losses) (*ordered, error) {
	if p.Origin == AnthropicMessages && p.Opaque != "" {
		return obj().set("type", "redacted_thinking").set("data", p.Opaque), nil
	}
	if p.Origin != AnthropicMessages {
		if p.Signature != "" || p.Opaque != "" {
			return nil, unsupportedf("thinking signatures cannot be converted")
		}
		if p.Text != "" {
			if err := l.add(LossThinking); err != nil {
				return nil, err
			}
		}
		return nil, nil
	}
	return obj().set("type", "thinking").set("thinking", p.Text).set("signature", p.Signature), nil
}

// anthropicUsage splits a whole-prompt count back into Anthropic's
// uncached, cache-write and cache-read counters, writing only known ones.
func anthropicUsage(u Usage) *ordered {
	out := obj()
	if u.InputTokens != nil {
		uncached := *u.InputTokens
		if u.CachedTokens != nil {
			uncached -= *u.CachedTokens
		}
		if u.CacheWriteTokens != nil {
			uncached -= *u.CacheWriteTokens
		}
		out.set("input_tokens", max(uncached, 0))
	}
	if u.CacheWriteTokens != nil {
		out.set("cache_creation_input_tokens", *u.CacheWriteTokens)
	}
	if u.CachedTokens != nil {
		out.set("cache_read_input_tokens", *u.CachedTokens)
	}
	if u.OutputTokens != nil {
		out.set("output_tokens", *u.OutputTokens)
	}
	return out
}

func anthropicErrorType(status int) string {
	switch {
	case status == 401:
		return "authentication_error"
	case status == 403:
		return "permission_error"
	case status == 404:
		return "not_found_error"
	case status == 413:
		return "request_too_large"
	case status == 429:
		return "rate_limit_error"
	case status == 529:
		return "overloaded_error"
	case status >= 500:
		return "api_error"
	}
	return "invalid_request_error"
}

func (anthropicCodec) encodeError(status int, info ErrorInfo) []byte {
	body, _ := marshal(obj().set("type", "error").set("error",
		obj().set("type", anthropicErrorType(status)).set("message", info.Message)))
	return body
}
