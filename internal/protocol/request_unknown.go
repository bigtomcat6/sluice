package protocol

import (
	"bytes"
	"encoding/json"
	"sort"
	"strconv"
	"strings"
)

// Request unknown members are handled at the request boundary. Chat,
// Responses and Messages own a fixed vocabulary of protocol objects; a member
// outside a known object's vocabulary is an unknown sibling. It is removed
// before the codec sees the body and reported as an RFC 6901 JSON Pointer.
//
// Opaque values are deliberately not traversed: tool arguments, JSON schemas,
// metadata values, document/image/audio payload strings and Messages
// context-management edits keep every byte. Unknown item, content and tool
// discriminators keep their existing refusal; only siblings of an already
// known object are stripped.
// requestUnknownFields collects value-free member locations. The set is
// sorted and deduplicated when read.
type requestUnknownFields struct {
	paths map[string]struct{}
}

func (u *requestUnknownFields) record(parent, key string) {
	if u == nil {
		return
	}
	if u.paths == nil {
		u.paths = make(map[string]struct{})
	}
	u.paths[pointerChild(parent, key)] = struct{}{}
}

func (u *requestUnknownFields) list() []string {
	if u == nil || len(u.paths) == 0 {
		return nil
	}
	out := make([]string, 0, len(u.paths))
	for path := range u.paths {
		out = append(out, path)
	}
	sort.Strings(out)
	return out
}

// pointerChild appends one RFC 6901 token. `~` and `/` are escaped exactly as
// the pointer grammar requires.
func pointerChild(parent, token string) string {
	var b strings.Builder
	b.Grow(len(parent) + len(token) + 1)
	b.WriteString(parent)
	b.WriteByte('/')
	for i := 0; i < len(token); i++ {
		switch token[i] {
		case '~':
			b.WriteString("~0")
		case '/':
			b.WriteString("~1")
		default:
			b.WriteByte(token[i])
		}
	}
	return b.String()
}

func pointerIndex(parent string, index int) string {
	return parent + "/" + strconv.Itoa(index)
}

// stripUnknownRequestFields validates the known-object vocabulary for one
// conversation request and removes unknown sibling members. The original
// slice is returned unchanged, without a copy, when there is nothing to strip.
func stripUnknownRequestFields(from ID, body []byte) ([]byte, []string, error) {
	paths, err := unknownRequestPaths(from, body)
	if err != nil || len(paths) == 0 {
		return body, paths, err
	}
	out, err := removeRequestPointers(body, paths)
	if err != nil {
		return nil, nil, invalidf("request contains an unknown field")
	}
	return out, paths, nil
}

// StripUnknownRequestFieldsWithin validates then strips unknown sibling
// members from one Chat, Responses or Messages request body. It returns the
// exact source paths in RFC 6901 form, sorted and deduplicated.
//
// Paths are exported only by Go request decode/convert APIs. The existing C
// FFI request ABI is unchanged and does not carry them.
func StripUnknownRequestFieldsWithin(from ID, body []byte, limit int64) ([]byte, []string, error) {
	if limit <= 0 {
		limit = maxRequestBytes
	}
	if err := checkDocument(body, limit); err != nil {
		return nil, nil, err
	}
	return stripUnknownRequestFields(from, body)
}

// StripUnknownRequestFields is StripUnknownRequestFieldsWithin with the
// request hard cap.
func StripUnknownRequestFields(from ID, body []byte) ([]byte, []string, error) {
	return StripUnknownRequestFieldsWithin(from, body, 0)
}

// StripUnknownRequestFieldsValidated is the same sanitizer for bytes whose
// exact document boundary the caller already proved at its admitted limit
// (for example a ValidatedRequest body). It does not repeat the strict scan.
func StripUnknownRequestFieldsValidated(from ID, body []byte) ([]byte, []string, error) {
	return stripUnknownRequestFields(from, body)
}

func unknownRequestPaths(from ID, body []byte) ([]string, error) {
	top, err := decodeObject(body, "request")
	if err != nil {
		return nil, err
	}
	var u requestUnknownFields
	switch from {
	case OpenAIChat:
		discoverChatUnknown(&u, top)
	case OpenAIResponses:
		discoverResponsesUnknown(&u, top)
	case AnthropicMessages:
		discoverMessagesUnknown(&u, top)
	}
	return u.list(), nil
}

func hasRequestMember(keys []string, key string) bool {
	for _, known := range keys {
		if known == key {
			return true
		}
	}
	return false
}

// stripSiblingMembers records members outside allowed and refused. A refused
// member is a known protocol value the codec still refuses; it stays in the
// body so that refusal is unchanged.
func stripSiblingMembers(u *requestUnknownFields, parent string, object object, allowed, refused []string) {
	for key := range object {
		if hasRequestMember(allowed, key) || hasRequestMember(refused, key) {
			continue
		}
		u.record(parent, key)
	}
}

// decodedObjectValue returns an object without turning a wrong node type into
// a new error. The codec owns the typed error for a malformed known member.
func decodedObjectValue(raw json.RawMessage) (object, bool) {
	if firstByte(raw) != '{' {
		return nil, false
	}
	var o object
	if json.Unmarshal(raw, &o) != nil {
		return nil, false
	}
	return o, true
}

func decodedArrayValue(raw json.RawMessage) ([]json.RawMessage, bool) {
	if firstByte(raw) != '[' {
		return nil, false
	}
	var items []json.RawMessage
	if json.Unmarshal(raw, &items) != nil {
		return nil, false
	}
	return items, true
}

func decodedStringValue(raw json.RawMessage) (string, bool) {
	if firstByte(raw) != '"' {
		return "", false
	}
	var value string
	if json.Unmarshal(raw, &value) != nil {
		return "", false
	}
	return value, true
}

var chatRequestMembers = []string{
	// `functions` is the legacy Chat declaration the raw source policy still
	// recognizes: the snapshot's tools preflight must see it, and the source
	// codec owns its typed refusal. Stripping it here would hide the
	// declaration before admission and change the complete-path result.
	"model", "stream", "stream_options", "n", "messages", "tools", "functions", "tool_choice",
	"parallel_tool_calls", "max_tokens", "max_completion_tokens",
	"temperature", "top_p", "presence_penalty", "frequency_penalty", "top_k",
	"seed", "stop", "response_format", "reasoning_effort", "verbosity",
	"textVerbosity", "prompt_cache_key", "prompt_cache_options",
	"prompt_cache_retention", "safety_identifier", "user", "metadata",
	"service_tier", "store",
}

var responsesRequestMembers = []string{
	"model", "stream", "previous_response_id", "conversation", "prompt",
	"item_reference", "store", "background", "include", "stream_options",
	"instructions", "input", "tools", "tool_choice", "parallel_tool_calls",
	"max_output_tokens", "temperature", "top_p", "reasoning", "text",
	"reasoning_effort", "verbosity", "textVerbosity", "prompt_cache_key",
	"prompt_cache_options", "prompt_cache_retention", "safety_identifier",
	"user", "metadata", "client_metadata", "service_tier",
}

var messagesRequestMembers = []string{
	"model", "stream", "max_tokens", "system", "messages", "tools",
	"tool_choice", "thinking", "output_config", "context_management",
	"temperature", "top_p", "top_k", "stop_sequences", "metadata",
	"safety_identifier",
}

// knownRequestSiblingMembers is the union of the Go field table and the
// protocol members the Rust request codec names. A known top-level member that
// a source does not consume stays a refusal; only a genuinely unknown sibling
// is stripped.
var knownRequestSiblingMembers = func() map[string]bool {
	known := map[string]bool{}
	for key := range knownRequestFields {
		known[key] = true
	}
	for _, key := range []string{
		"web_search_options", "prompt_cache_options", "prompt_cache_retention",
	} {
		known[key] = true
	}
	return known
}()

// chatTargetControlMembers are provider-specific Chat thinking controls owned
// by target assembly, not by the shared request IR. A raw same-wire sanitizer
// leaves them for the unchanged thinking policy; other source protocols treat
// them as ordinary unknown siblings.
var chatTargetControlMembers = set("thinking", "enable_thinking", "chat_template_kwargs")

func discoverChatUnknown(u *requestUnknownFields, top object) {
	for key := range top {
		if hasRequestMember(chatRequestMembers, key) || knownRequestSiblingMembers[key] || chatTargetControlMembers[key] {
			continue
		}
		u.record("", key)
	}
	if raw, ok := top.get("stream_options"); ok {
		if options, ok := decodedObjectValue(raw); ok {
			stripSiblingMembers(u, "/stream_options", options, []string{"include_usage"}, nil)
		}
	}
	if raw, ok := top.get("messages"); ok {
		if messages, ok := decodedArrayValue(raw); ok {
			for i, rawMessage := range messages {
				discoverChatMessage(u, pointerIndex("/messages", i), rawMessage)
			}
		}
	}
	if raw, ok := top.get("tools"); ok {
		if tools, ok := decodedArrayValue(raw); ok {
			for i, rawTool := range tools {
				discoverChatTool(u, pointerIndex("/tools", i), rawTool)
			}
		}
	}
	if raw, ok := top.get("tool_choice"); ok {
		discoverChatToolChoice(u, "/tool_choice", raw)
	}
	if raw, ok := top.get("response_format"); ok {
		discoverChatResponseFormat(u, "/response_format", raw)
	}
}

func discoverChatMessage(u *requestUnknownFields, parent string, raw json.RawMessage) {
	message, ok := decodedObjectValue(raw)
	if !ok {
		return
	}
	role, _ := decodedStringValue(message["role"])
	switch role {
	case "system", "developer", "user":
		stripSiblingMembers(u, parent, message, []string{"role", "content"}, []string{"name"})
		discoverChatContent(u, parent+"/content", message["content"], role == "user")
	case "assistant":
		stripSiblingMembers(u, parent, message,
			[]string{"role", "content", "reasoning_content", "reasoning", "refusal", "tool_calls"},
			[]string{"name", "function_call", "audio", "annotations", "reasoning_details"})
		discoverChatContent(u, parent+"/content", message["content"], false)
		if calls, ok := decodedArrayValue(message["tool_calls"]); ok {
			for i, rawCall := range calls {
				discoverChatToolCall(u, pointerIndex(parent+"/tool_calls", i), rawCall)
			}
		}
	case "tool":
		stripSiblingMembers(u, parent, message, []string{"role", "content", "tool_call_id"}, []string{"name"})
		discoverChatContent(u, parent+"/content", message["content"], false)
	}
}

func discoverChatContent(u *requestUnknownFields, parent string, raw json.RawMessage, allowMedia bool) {
	items, ok := decodedArrayValue(raw)
	if !ok {
		return
	}
	for i, rawItem := range items {
		item, ok := decodedObjectValue(rawItem)
		if !ok {
			continue
		}
		kind, _ := decodedStringValue(item["type"])
		base := pointerIndex(parent, i)
		switch kind {
		case "text":
			stripSiblingMembers(u, base, item, []string{"type", "text"}, []string{"annotations", "logprobs"})
		case "refusal":
			stripSiblingMembers(u, base, item, []string{"type", "refusal"}, nil)
		case "image_url":
			stripSiblingMembers(u, base, item, []string{"type", "image_url"}, nil)
			if image, ok := decodedObjectValue(item["image_url"]); ok {
				// A Messages-style `cache_control` on the Chat image source is
				// an explicit refused wire value, not an anonymous unknown
				// sibling: keep it so the media inspector refuses the source
				// before history or dispatch. Other nested guards (for example
				// a provider-private field) are still stripped and reported.
				stripSiblingMembers(u, base+"/image_url", image, []string{"url", "detail"}, []string{"cache_control"})
			}
		case "file":
			stripSiblingMembers(u, base, item, []string{"type", "file"}, nil)
			if file, ok := decodedObjectValue(item["file"]); ok {
				stripSiblingMembers(u, base+"/file", file, []string{"file_data", "filename"}, nil)
			}
		case "input_audio":
			stripSiblingMembers(u, base, item, []string{"type", "input_audio"}, nil)
			if audio, ok := decodedObjectValue(item["input_audio"]); ok {
				stripSiblingMembers(u, base+"/input_audio", audio, []string{"data", "format"}, nil)
			}
		}
	}
}

func discoverChatToolCall(u *requestUnknownFields, parent string, raw json.RawMessage) {
	call, ok := decodedObjectValue(raw)
	if !ok {
		return
	}
	stripSiblingMembers(u, parent, call, []string{"id", "type", "function"}, nil)
	if function, ok := decodedObjectValue(call["function"]); ok {
		stripSiblingMembers(u, parent+"/function", function, []string{"name", "arguments"}, nil)
	}
}

func discoverChatTool(u *requestUnknownFields, parent string, raw json.RawMessage) {
	tool, ok := decodedObjectValue(raw)
	if !ok {
		return
	}
	kind, _ := decodedStringValue(tool["type"])
	if kind != "function" {
		// A non-function tool is a known semantic refusal on conversion and a
		// provider-owned object on a same-wire target. Its members are opaque.
		return
	}
	stripSiblingMembers(u, parent, tool, []string{"type", "function"}, nil)
	if function, ok := decodedObjectValue(tool["function"]); ok {
		stripSiblingMembers(u, parent+"/function", function,
			[]string{"name", "description", "parameters", "strict"}, nil)
	}
}

func discoverChatToolChoice(u *requestUnknownFields, parent string, raw json.RawMessage) {
	choice, ok := decodedObjectValue(raw)
	if !ok {
		return
	}
	kind, _ := decodedStringValue(choice["type"])
	if kind != "function" {
		return
	}
	stripSiblingMembers(u, parent, choice, []string{"type", "function"}, nil)
	if function, ok := decodedObjectValue(choice["function"]); ok {
		stripSiblingMembers(u, parent+"/function", function, []string{"name"}, nil)
	}
}

func discoverChatResponseFormat(u *requestUnknownFields, parent string, raw json.RawMessage) {
	format, ok := decodedObjectValue(raw)
	if !ok {
		return
	}
	kind, _ := decodedStringValue(format["type"])
	switch kind {
	case FormatText, FormatJSONObject:
		stripSiblingMembers(u, parent, format, []string{"type"}, nil)
	case FormatJSONSchema:
		stripSiblingMembers(u, parent, format, []string{"type", "json_schema"}, nil)
		if spec, ok := decodedObjectValue(format["json_schema"]); ok {
			stripSiblingMembers(u, parent+"/json_schema", spec,
				[]string{"name", "description", "schema", "strict"}, nil)
		}
	}
}

func discoverResponsesUnknown(u *requestUnknownFields, top object) {
	for key := range top {
		if hasRequestMember(responsesRequestMembers, key) || knownRequestSiblingMembers[key] {
			continue
		}
		u.record("", key)
	}
	if raw, ok := top.get("input"); ok {
		if items, ok := decodedArrayValue(raw); ok {
			for i, rawItem := range items {
				discoverResponsesItem(u, pointerIndex("/input", i), rawItem)
			}
		}
	}
	if raw, ok := top.get("tools"); ok {
		if tools, ok := decodedArrayValue(raw); ok {
			for i, rawTool := range tools {
				discoverResponsesTool(u, pointerIndex("/tools", i), rawTool)
			}
		}
	}
	if raw, ok := top.get("tool_choice"); ok {
		discoverResponsesToolChoice(u, "/tool_choice", raw)
	}
	if raw, ok := top.get("reasoning"); ok {
		if reasoning, ok := decodedObjectValue(raw); ok {
			stripSiblingMembers(u, "/reasoning", reasoning,
				[]string{"effort", "summary", "context"}, []string{"generate_summary"})
		}
	}
	if raw, ok := top.get("text"); ok {
		discoverResponsesText(u, "/text", raw)
	}
}

func discoverResponsesItem(u *requestUnknownFields, parent string, raw json.RawMessage) {
	item, ok := decodedObjectValue(raw)
	if !ok {
		return
	}
	kind, _ := decodedStringValue(item["type"])
	if kind == "" {
		if _, hasRole := item.get("role"); hasRole {
			kind = "message"
		}
	}
	switch kind {
	case "message":
		discoverResponsesMessage(u, parent, item)
	case "additional_tools":
		stripSiblingMembers(u, parent, item, []string{"type", "role", "tools", "id"}, nil)
		discoverResponsesToolsArray(u, parent+"/tools", item["tools"])
	case "function_call":
		stripSiblingMembers(u, parent, item,
			[]string{"type", "id", "call_id", "name", "namespace", "arguments", "status"},
			[]string{"async", "caller"})
	case "custom_tool_call":
		stripSiblingMembers(u, parent, item,
			[]string{"type", "id", "call_id", "name", "namespace", "input", "status"}, nil)
	case "function_call_output", "custom_tool_call_output":
		stripSiblingMembers(u, parent, item,
			[]string{"type", "id", "call_id", "output", "status"}, nil)
		discoverResponsesContent(u, parent+"/output", item["output"], false)
	case "reasoning":
		stripSiblingMembers(u, parent, item,
			[]string{"type", "id", "summary", "content", "encrypted_content", "status"}, nil)
		discoverResponsesReasoningText(u, parent+"/summary", item["summary"])
		discoverResponsesReasoningText(u, parent+"/content", item["content"])
	case "compaction":
		stripSiblingMembers(u, parent, item, []string{"type", "id", "encrypted_content"}, nil)
	}
}

func discoverResponsesMessage(u *requestUnknownFields, parent string, item object) {
	role, _ := decodedStringValue(item["role"])
	if role == "assistant" {
		stripSiblingMembers(u, parent, item,
			[]string{"type", "role", "content", "id", "status", "phase"}, nil)
	} else {
		stripSiblingMembers(u, parent, item, []string{"type", "role", "content", "id"}, nil)
	}
	discoverResponsesContent(u, parent+"/content", item["content"], role == "user")
}

func discoverResponsesContent(u *requestUnknownFields, parent string, raw json.RawMessage, allowMedia bool) {
	items, ok := decodedArrayValue(raw)
	if !ok {
		return
	}
	for i, rawItem := range items {
		item, ok := decodedObjectValue(rawItem)
		if !ok {
			continue
		}
		kind, _ := decodedStringValue(item["type"])
		base := pointerIndex(parent, i)
		switch kind {
		case "input_text", "output_text":
			stripSiblingMembers(u, base, item,
				[]string{"type", "text", "annotations"}, []string{"logprobs"})
		case "text":
			stripSiblingMembers(u, base, item, []string{"type", "text"}, nil)
		case "refusal":
			stripSiblingMembers(u, base, item, []string{"type", "refusal"}, nil)
		case "input_image":
			if allowMedia {
				stripSiblingMembers(u, base, item, []string{"type", "image_url", "detail"}, []string{"file_id"})
			}
		case "input_file":
			if allowMedia {
				stripSiblingMembers(u, base, item,
					[]string{"type", "file_data", "file_url", "filename", "detail"}, []string{"file_id"})
			}
		}
	}
}

func discoverResponsesReasoningText(u *requestUnknownFields, parent string, raw json.RawMessage) {
	entries, ok := decodedArrayValue(raw)
	if !ok {
		return
	}
	for i, rawEntry := range entries {
		entry, ok := decodedObjectValue(rawEntry)
		if !ok {
			continue
		}
		stripSiblingMembers(u, pointerIndex(parent, i), entry, []string{"type", "text"}, nil)
	}
}

func discoverResponsesToolsArray(u *requestUnknownFields, parent string, raw json.RawMessage) {
	tools, ok := decodedArrayValue(raw)
	if !ok {
		return
	}
	for i, rawTool := range tools {
		discoverResponsesTool(u, pointerIndex(parent, i), rawTool)
	}
}

func discoverResponsesTool(u *requestUnknownFields, parent string, raw json.RawMessage) {
	tool, ok := decodedObjectValue(raw)
	if !ok {
		return
	}
	kind, _ := decodedStringValue(tool["type"])
	switch kind {
	case "function":
		stripSiblingMembers(u, parent, tool,
			[]string{"type", "name", "description", "parameters", "strict"}, nil)
	case "custom":
		discoverResponsesCustomTool(u, parent, tool)
	case "namespace":
		stripSiblingMembers(u, parent, tool,
			[]string{"type", "name", "description", "tools"}, nil)
		if nested, ok := decodedArrayValue(tool["tools"]); ok {
			for i, rawNested := range nested {
				entry, ok := decodedObjectValue(rawNested)
				if !ok {
					continue
				}
				entryParent := pointerIndex(parent+"/tools", i)
				switch entryKind, _ := decodedStringValue(entry["type"]); entryKind {
				case "function":
					stripSiblingMembers(u, entryParent, entry,
						[]string{"type", "name", "description", "parameters", "strict"}, nil)
				case "custom":
					discoverResponsesCustomTool(u, entryParent, entry)
				}
			}
		}
	}
}

func discoverResponsesCustomTool(u *requestUnknownFields, parent string, tool object) {
	stripSiblingMembers(u, parent, tool,
		[]string{"type", "name", "description", "format"}, nil)
	format, ok := decodedObjectValue(tool["format"])
	if !ok {
		return
	}
	switch kind, _ := decodedStringValue(format["type"]); kind {
	case "text":
		stripSiblingMembers(u, parent+"/format", format, []string{"type"}, nil)
	case "grammar":
		stripSiblingMembers(u, parent+"/format", format,
			[]string{"type", "syntax", "definition"}, nil)
	}
}

func discoverResponsesToolChoice(u *requestUnknownFields, parent string, raw json.RawMessage) {
	choice, ok := decodedObjectValue(raw)
	if !ok {
		return
	}
	if kind, _ := decodedStringValue(choice["type"]); kind == "function" {
		stripSiblingMembers(u, parent, choice, []string{"type", "name", "namespace"}, nil)
	}
}

func discoverResponsesText(u *requestUnknownFields, parent string, raw json.RawMessage) {
	text, ok := decodedObjectValue(raw)
	if !ok {
		return
	}
	stripSiblingMembers(u, parent, text, []string{"format", "verbosity"}, nil)
	format, ok := decodedObjectValue(text["format"])
	if !ok {
		return
	}
	kind, _ := decodedStringValue(format["type"])
	switch kind {
	case FormatText, FormatJSONObject:
		stripSiblingMembers(u, parent+"/format", format, []string{"type"}, nil)
	case FormatJSONSchema:
		stripSiblingMembers(u, parent+"/format", format,
			[]string{"type", "name", "description", "schema", "strict"}, nil)
	}
}

func discoverMessagesUnknown(u *requestUnknownFields, top object) {
	for key := range top {
		if hasRequestMember(messagesRequestMembers, key) || knownRequestSiblingMembers[key] {
			continue
		}
		u.record("", key)
	}
	if raw, ok := top.get("system"); ok {
		discoverMessagesSystem(u, "/system", raw)
	}
	if raw, ok := top.get("messages"); ok {
		if messages, ok := decodedArrayValue(raw); ok {
			for i, rawMessage := range messages {
				discoverMessagesMessage(u, pointerIndex("/messages", i), rawMessage)
			}
		}
	}
	if raw, ok := top.get("tools"); ok {
		if tools, ok := decodedArrayValue(raw); ok {
			for i, rawTool := range tools {
				discoverMessagesTool(u, pointerIndex("/tools", i), rawTool)
			}
		}
	}
	if raw, ok := top.get("tool_choice"); ok {
		discoverMessagesToolChoice(u, "/tool_choice", raw)
	}
	if raw, ok := top.get("thinking"); ok {
		discoverMessagesThinking(u, "/thinking", raw)
	}
	if raw, ok := top.get("output_config"); ok {
		discoverMessagesOutputConfig(u, "/output_config", raw)
	}
	if raw, ok := top.get("context_management"); ok {
		if context, ok := decodedObjectValue(raw); ok {
			stripSiblingMembers(u, "/context_management", context, []string{"edits"}, nil)
		}
	}
	if raw, ok := top.get("metadata"); ok {
		// Messages metadata is protocol-owned and names only `user_id`, which
		// keeps its validation and safety-identifier mapping. Other siblings
		// are dropped and reported as `/metadata/<name>` without a value.
		// Chat and Responses metadata stay opaque and untraversed.
		if metadata, ok := decodedObjectValue(raw); ok {
			stripSiblingMembers(u, "/metadata", metadata, []string{"user_id"}, nil)
		}
	}
}

func discoverMessagesSystem(u *requestUnknownFields, parent string, raw json.RawMessage) {
	blocks, ok := decodedArrayValue(raw)
	if !ok {
		return
	}
	for i, rawBlock := range blocks {
		block, ok := decodedObjectValue(rawBlock)
		if !ok {
			continue
		}
		kind, _ := decodedStringValue(block["type"])
		if kind != "text" {
			continue
		}
		stripSiblingMembers(u, pointerIndex(parent, i), block,
			[]string{"type", "text", "cache_control"}, nil)
	}
}

func discoverMessagesMessage(u *requestUnknownFields, parent string, raw json.RawMessage) {
	message, ok := decodedObjectValue(raw)
	if !ok {
		return
	}
	stripSiblingMembers(u, parent, message, []string{"role", "content"}, nil)
	discoverMessagesContent(u, parent+"/content", message["content"])
}

func discoverMessagesContent(u *requestUnknownFields, parent string, raw json.RawMessage) {
	blocks, ok := decodedArrayValue(raw)
	if !ok {
		return
	}
	for i, rawBlock := range blocks {
		block, ok := decodedObjectValue(rawBlock)
		if !ok {
			continue
		}
		kind, _ := decodedStringValue(block["type"])
		base := pointerIndex(parent, i)
		switch kind {
		case "text":
			stripSiblingMembers(u, base, block, []string{"type", "text", "cache_control"}, nil)
		case "tool_use":
			stripSiblingMembers(u, base, block,
				[]string{"type", "id", "name", "input", "cache_control"}, nil)
		case "tool_result":
			stripSiblingMembers(u, base, block,
				[]string{"type", "tool_use_id", "content", "is_error", "cache_control"}, nil)
			discoverMessagesToolContent(u, base+"/content", block["content"])
		case "thinking":
			stripSiblingMembers(u, base, block,
				[]string{"type", "thinking", "signature", "cache_control"}, nil)
		case "redacted_thinking":
			stripSiblingMembers(u, base, block,
				[]string{"type", "data", "cache_control"}, nil)
		case "image":
			stripSiblingMembers(u, base, block, []string{"type", "source", "cache_control"}, nil)
			discoverMessagesMediaSource(u, base+"/source", block["source"])
		case "document":
			stripSiblingMembers(u, base, block,
				[]string{"type", "source", "title", "context", "citations", "cache_control"}, nil)
			discoverMessagesMediaSource(u, base+"/source", block["source"])
			if citations, ok := decodedObjectValue(block["citations"]); ok {
				stripSiblingMembers(u, base+"/citations", citations, []string{"enabled"}, nil)
			}
		}
	}
}

func discoverMessagesToolContent(u *requestUnknownFields, parent string, raw json.RawMessage) {
	blocks, ok := decodedArrayValue(raw)
	if !ok {
		return
	}
	for i, rawBlock := range blocks {
		block, ok := decodedObjectValue(rawBlock)
		if !ok {
			continue
		}
		if kind, _ := decodedStringValue(block["type"]); kind == "text" {
			stripSiblingMembers(u, pointerIndex(parent, i), block,
				[]string{"type", "text", "cache_control"}, nil)
		}
	}
}

func discoverMessagesMediaSource(u *requestUnknownFields, parent string, raw json.RawMessage) {
	source, ok := decodedObjectValue(raw)
	if !ok {
		return
	}
	kind, _ := decodedStringValue(source["type"])
	switch kind {
	case "base64", "text":
		stripSiblingMembers(u, parent, source, []string{"type", "media_type", "data"}, nil)
	case "url":
		stripSiblingMembers(u, parent, source, []string{"type", "url"}, nil)
	}
}

func discoverMessagesTool(u *requestUnknownFields, parent string, raw json.RawMessage) {
	tool, ok := decodedObjectValue(raw)
	if !ok {
		return
	}
	kind, _ := decodedStringValue(tool["type"])
	if kind != "" && kind != "custom" {
		// A server tool is a known refusal on conversion and provider-owned on
		// a same-wire target.
		return
	}
	stripSiblingMembers(u, parent, tool,
		[]string{"type", "name", "description", "input_schema", "strict", "defer_loading", "cache_control"}, nil)
}

func discoverMessagesToolChoice(u *requestUnknownFields, parent string, raw json.RawMessage) {
	choice, ok := decodedObjectValue(raw)
	if !ok {
		return
	}
	switch kind, _ := decodedStringValue(choice["type"]); kind {
	case "auto", "any", "none", "tool":
		stripSiblingMembers(u, parent, choice,
			[]string{"type", "name", "disable_parallel_tool_use"}, nil)
	}
}

func discoverMessagesThinking(u *requestUnknownFields, parent string, raw json.RawMessage) {
	thinking, ok := decodedObjectValue(raw)
	if !ok {
		return
	}
	switch kind, _ := decodedStringValue(thinking["type"]); kind {
	case "enabled":
		stripSiblingMembers(u, parent, thinking,
			[]string{"type", "budget_tokens", "display"}, nil)
	case "disabled", "adaptive":
		stripSiblingMembers(u, parent, thinking, []string{"type", "display"}, nil)
	}
}

func discoverMessagesOutputConfig(u *requestUnknownFields, parent string, raw json.RawMessage) {
	output, ok := decodedObjectValue(raw)
	if !ok {
		return
	}
	stripSiblingMembers(u, parent, output, []string{"effort", "format"}, nil)
	format, ok := decodedObjectValue(output["format"])
	if !ok {
		return
	}
	if kind, _ := decodedStringValue(format["type"]); kind == FormatJSONSchema {
		stripSiblingMembers(u, parent+"/format", format, []string{"type", "schema"}, nil)
	}
}

// removeRequestPointers removes exactly the object members named by RFC 6901
// paths. Every other byte, including member order and numeric lexemes, is
// copied unchanged. The body must already satisfy the strict document scan.
func removeRequestPointers(body []byte, paths []string) ([]byte, error) {
	root := &requestPointerNode{}
	for _, path := range paths {
		segments, ok := splitJSONPointer(path)
		if !ok {
			return nil, invalidf("request contains an invalid unknown field path")
		}
		node := root
		for _, segment := range segments {
			if node.children == nil {
				node.children = make(map[string]*requestPointerNode)
			}
			child := node.children[segment]
			if child == nil {
				child = &requestPointerNode{}
				node.children[segment] = child
			}
			node = child
		}
		node.remove = true
	}
	out, changed, err := rewriteRequestValue(body, root)
	if err != nil {
		return nil, err
	}
	if !changed {
		return body, nil
	}
	return out, nil
}

// splitJSONPointer decodes the RFC 6901 escape grammar. `~1` is replaced
// before `~0` so `~01` decodes to the key `~1`.
func splitJSONPointer(path string) ([]string, bool) {
	if path == "" {
		return nil, true
	}
	if path[0] != '/' {
		return nil, false
	}
	raw := strings.Split(path[1:], "/")
	out := make([]string, len(raw))
	for i, segment := range raw {
		segment = strings.ReplaceAll(segment, "~1", "/")
		segment = strings.ReplaceAll(segment, "~0", "~")
		out[i] = segment
	}
	return out, true
}

type requestPointerNode struct {
	remove   bool
	children map[string]*requestPointerNode
}

type requestRawMember struct {
	keyRaw []byte
	key    string
	value  []byte
}

func rewriteRequestValue(raw []byte, node *requestPointerNode) ([]byte, bool, error) {
	if node == nil || len(node.children) == 0 {
		return raw, false, nil
	}
	start := skipJSONSpace(raw, 0)
	if start >= len(raw) {
		return nil, false, invalidf("request is not valid JSON")
	}
	switch raw[start] {
	case '{':
		return rewriteRequestObject(raw, start, node)
	case '[':
		return rewriteRequestArray(raw, start, node)
	}
	return raw, false, nil
}

func rewriteRequestObject(raw []byte, start int, node *requestPointerNode) ([]byte, bool, error) {
	members, _, err := scanJSONObject(raw, start)
	if err != nil {
		return nil, false, err
	}
	changed := false
	var out bytes.Buffer
	out.WriteByte('{')
	first := true
	for _, member := range members {
		child := node.children[member.key]
		if child != nil && child.remove {
			changed = true
			continue
		}
		value := member.value
		if child != nil {
			rewritten, childChanged, err := rewriteRequestValue(value, child)
			if err != nil {
				return nil, false, err
			}
			if childChanged {
				value = rewritten
				changed = true
			}
		}
		if !first {
			out.WriteByte(',')
		}
		first = false
		out.Write(member.keyRaw)
		out.WriteByte(':')
		out.Write(value)
	}
	out.WriteByte('}')
	if !changed {
		return raw, false, nil
	}
	return out.Bytes(), true, nil
}

func rewriteRequestArray(raw []byte, start int, node *requestPointerNode) ([]byte, bool, error) {
	items, _, err := scanJSONArray(raw, start)
	if err != nil {
		return nil, false, err
	}
	changed := false
	var out bytes.Buffer
	out.WriteByte('[')
	for i, item := range items {
		value := item
		if child := node.children[strconv.Itoa(i)]; child != nil {
			rewritten, childChanged, err := rewriteRequestValue(item, child)
			if err != nil {
				return nil, false, err
			}
			if childChanged {
				value = rewritten
				changed = true
			}
		}
		if i > 0 {
			out.WriteByte(',')
		}
		out.Write(value)
	}
	out.WriteByte(']')
	if !changed {
		return raw, false, nil
	}
	return out.Bytes(), true, nil
}

// scanJSONObject returns each member's exact key/value slices and the offset
// after the closing brace. The input is already known to be one valid object.
func scanJSONObject(raw []byte, start int) ([]requestRawMember, int, error) {
	i := skipJSONSpace(raw, start)
	if i >= len(raw) || raw[i] != '{' {
		return nil, 0, invalidf("request is not valid JSON")
	}
	i++
	var members []requestRawMember
	for {
		i = skipJSONSpace(raw, i)
		if i >= len(raw) {
			return nil, 0, invalidf("request is not valid JSON")
		}
		if raw[i] == '}' {
			return members, i + 1, nil
		}
		keyStart := i
		keyEnd, key, err := scanJSONString(raw, i)
		if err != nil {
			return nil, 0, err
		}
		i = skipJSONSpace(raw, keyEnd)
		if i >= len(raw) || raw[i] != ':' {
			return nil, 0, invalidf("request is not valid JSON")
		}
		i = skipJSONSpace(raw, i+1)
		valueStart := i
		valueEnd, err := scanJSONValue(raw, i)
		if err != nil {
			return nil, 0, err
		}
		members = append(members, requestRawMember{
			keyRaw: raw[keyStart:keyEnd],
			key:    key,
			value:  raw[valueStart:valueEnd],
		})
		i = skipJSONSpace(raw, valueEnd)
		if i < len(raw) && raw[i] == ',' {
			i++
			continue
		}
	}
}

// scanJSONArray returns each element's exact slice and the offset after the
// closing bracket.
func scanJSONArray(raw []byte, start int) ([][]byte, int, error) {
	i := skipJSONSpace(raw, start)
	if i >= len(raw) || raw[i] != '[' {
		return nil, 0, invalidf("request is not valid JSON")
	}
	i++
	var items [][]byte
	for {
		i = skipJSONSpace(raw, i)
		if i >= len(raw) {
			return nil, 0, invalidf("request is not valid JSON")
		}
		if raw[i] == ']' {
			return items, i + 1, nil
		}
		valueStart := i
		valueEnd, err := scanJSONValue(raw, i)
		if err != nil {
			return nil, 0, err
		}
		items = append(items, raw[valueStart:valueEnd])
		i = skipJSONSpace(raw, valueEnd)
		if i < len(raw) && raw[i] == ',' {
			i++
			continue
		}
	}
}

func scanJSONValue(raw []byte, start int) (int, error) {
	i := skipJSONSpace(raw, start)
	if i >= len(raw) {
		return 0, invalidf("request is not valid JSON")
	}
	switch raw[i] {
	case '"':
		end, _, err := scanJSONString(raw, i)
		return end, err
	case '{':
		_, end, err := scanJSONObject(raw, i)
		return end, err
	case '[':
		_, end, err := scanJSONArray(raw, i)
		return end, err
	default:
		for i < len(raw) {
			switch raw[i] {
			case ' ', '\t', '\n', '\r', ',', ']', '}':
				return i, nil
			}
			i++
		}
		return i, nil
	}
}

func scanJSONString(raw []byte, start int) (int, string, error) {
	if start >= len(raw) || raw[start] != '"' {
		return 0, "", invalidf("request is not valid JSON")
	}
	for i := start + 1; i < len(raw); i++ {
		switch raw[i] {
		case '\\':
			i++
		case '"':
			end := i + 1
			var value string
			if json.Unmarshal(raw[start:end], &value) != nil {
				return 0, "", invalidf("request is not valid JSON")
			}
			return end, value, nil
		}
	}
	return 0, "", invalidf("request is not valid JSON")
}

func skipJSONSpace(raw []byte, i int) int {
	for i < len(raw) {
		switch raw[i] {
		case ' ', '\t', '\n', '\r':
			i++
		default:
			return i
		}
	}
	return i
}
