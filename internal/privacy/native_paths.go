package privacy

import "sluice/internal/protocol"

// Native request slots are explicit per protocol. These predicates never infer
// a semantic role from a business key alone: a tool argument may name
// "signature" or "model" and is still argument text, while the protocol's own
// signature/model fields stay opaque.

func isResponsesInputItem(path []pathSegment) bool {
	return len(path) == 2 && !path[0].isIndex && path[0].key == "input" && path[1].isIndex
}

func isResponsesInputItemField(path []pathSegment) bool {
	return len(path) == 3 && isResponsesInputItem(path[:2])
}

// isResponsesNestedItem matches an input item's content, output or reasoning
// summary/content array item.
func isResponsesNestedItem(path []pathSegment) bool {
	if len(path) != 4 || !isResponsesInputItem(path[:2]) || path[2].isIndex || !path[3].isIndex {
		return false
	}
	switch path[2].key {
	case "content", "output", "summary":
		return true
	default:
		return false
	}
}

func isResponsesNestedItemField(path []pathSegment) bool {
	return len(path) == 5 && isResponsesNestedItem(path[:4])
}

// isResponsesContentItem matches input[].content[] specifically. Responses
// image input is only admitted in that array; output and summary items keep
// their existing rules.
func isResponsesContentItem(path []pathSegment) bool {
	return len(path) == 4 && isResponsesInputItem(path[:2]) &&
		!path[2].isIndex && path[2].key == "content" && path[3].isIndex
}

func isResponsesContentItemField(path []pathSegment) bool {
	return len(path) == 5 && isResponsesContentItem(path[:4])
}

func isMessagesBlockPath(path []pathSegment) bool {
	if len(path) < 4 || path[0].isIndex || path[0].key != "messages" ||
		!path[1].isIndex || path[2].isIndex || path[2].key != "content" || !path[3].isIndex {
		return false
	}
	rest := path[4:]
	for len(rest) > 0 {
		if len(rest) < 2 || rest[0].isIndex || rest[0].key != "content" || !rest[1].isIndex {
			return false
		}
		rest = rest[2:]
	}
	return true
}

func isMessagesBlockField(path []pathSegment) bool {
	return len(path) >= 5 && !path[len(path)-1].isIndex && isMessagesBlockPath(path[:len(path)-1])
}

// isMessagesSourceObject matches the source object itself so its "type" is
// available to the field rule below.
func isMessagesSourceObject(path []pathSegment) bool {
	return len(path) >= 5 && !path[len(path)-1].isIndex && path[len(path)-1].key == "source" &&
		isMessagesBlockPath(path[:len(path)-1])
}

// isMessagesSourceField matches the listed fields of a structured source
// object. The source type is part of the structure, so an untyped business
// object named "source" is still scanned. The same key names inside tool
// arguments are inner argument text and never reach this path-scoped rule.
func isMessagesSourceField(path []pathSegment, meta objectMeta) bool {
	if len(path) < 6 || path[len(path)-1].isIndex || path[len(path)-2].isIndex ||
		path[len(path)-2].key != "source" {
		return false
	}
	switch meta.typ {
	case "base64", "url", "file", "text":
	default:
		return false
	}
	return isMessagesBlockPath(path[:len(path)-2])
}

func isMessagesMessageField(path []pathSegment) bool {
	return len(path) == 3 && !path[0].isIndex && path[0].key == "messages" && path[1].isIndex && !path[2].isIndex
}

func isMessagesSystemBlockField(path []pathSegment) bool {
	return len(path) == 3 && !path[0].isIndex && path[0].key == "system" && path[1].isIndex && !path[2].isIndex
}

func isGeminiPart(path []pathSegment) bool {
	return len(path) == 4 && !path[0].isIndex && path[0].key == "contents" &&
		path[1].isIndex && !path[2].isIndex && path[2].key == "parts" && path[3].isIndex
}

func isGeminiPartField(path []pathSegment) bool {
	return len(path) >= 5 && !path[len(path)-1].isIndex && isGeminiPart(path[:4])
}

func isGeminiSystemPartField(path []pathSegment) bool {
	return len(path) == 4 && !path[0].isIndex && path[0].key == "systemInstruction" &&
		!path[1].isIndex && path[1].key == "parts" && path[2].isIndex && !path[3].isIndex
}

func isGeminiFunctionArgValue(path []pathSegment) bool {
	return len(path) == 6 && isGeminiPart(path[:4]) && !path[4].isIndex &&
		path[4].key == "functionCall" && !path[5].isIndex && path[5].key == "args"
}

func isGeminiFunctionResponseValue(path []pathSegment) bool {
	return len(path) == 6 && isGeminiPart(path[:4]) && !path[4].isIndex &&
		path[4].key == "functionResponse" && !path[5].isIndex && path[5].key == "response"
}

func isOllamaMessageField(path []pathSegment) bool {
	return len(path) == 3 && !path[0].isIndex && path[0].key == "messages" && path[1].isIndex && !path[2].isIndex
}

func isOllamaFunctionField(path []pathSegment) bool {
	return len(path) == 6 && !path[0].isIndex && path[0].key == "messages" &&
		path[1].isIndex && !path[2].isIndex && path[2].key == "tool_calls" &&
		path[3].isIndex && !path[4].isIndex && path[4].key == "function" && !path[5].isIndex
}

func isOllamaToolCallField(path []pathSegment) bool {
	return len(path) == 5 && !path[0].isIndex && path[0].key == "messages" &&
		path[1].isIndex && !path[2].isIndex && path[2].key == "tool_calls" &&
		path[3].isIndex && !path[4].isIndex
}

func isOllamaImage(path []pathSegment) bool {
	return len(path) == 4 && !path[0].isIndex && path[0].key == "messages" &&
		path[1].isIndex && !path[2].isIndex && path[2].key == "images" && path[3].isIndex
}

func nativeObjectMetaNeeded(id protocol.ID, path []pathSegment) bool {
	if len(path) == 0 {
		return false
	}
	switch id {
	case protocol.OpenAIResponses:
		return isResponsesInputItem(path) || isResponsesNestedItem(path)
	case protocol.AnthropicMessages:
		return len(path) == 2 && !path[0].isIndex && path[0].key == "messages" && path[1].isIndex ||
			isMessagesBlockPath(path) || isMessagesSourceObject(path)
	case protocol.Gemini:
		return isGeminiPart(path) || len(path) == 3 && !path[0].isIndex &&
			path[0].key == "systemInstruction" && !path[1].isIndex && path[1].key == "parts" && path[2].isIndex
	case protocol.Ollama:
		return len(path) == 2 && !path[0].isIndex && path[0].key == "messages" && path[1].isIndex
	}
	return false
}

func nativeArgumentsObject(id protocol.ID, path []pathSegment) bool {
	switch id {
	case protocol.AnthropicMessages:
		return isMessagesBlockField(path) && path[len(path)-1].key == "input"
	case protocol.Gemini:
		return isGeminiFunctionArgValue(path) || isGeminiFunctionResponseValue(path)
	case protocol.Ollama:
		return isOllamaFunctionField(path) && path[len(path)-1].key == "arguments"
	}
	return false
}

func nativeOpaqueRoot(id protocol.ID, path []pathSegment) bool {
	if len(path) == 0 || path[0].isIndex {
		return false
	}
	key := path[0].key
	switch id {
	case protocol.OpenAIResponses:
		return key == "metadata"
	case protocol.AnthropicMessages:
		return key == "metadata" || key == "stop_sequences"
	case protocol.Gemini:
		return key == "toolConfig" || key == "safetySettings" || key == "cachedContent"
	case protocol.Ollama:
		return key == "options" || key == "think"
	}
	return false
}

func nativeDefinitionRoot(id protocol.ID, path []pathSegment) bool {
	return id == protocol.Ollama && len(path) > 0 && !path[0].isIndex && path[0].key == "format"
}

// nativeUnderDefinitionLiteral adds the schema roots and entries each native
// request actually carries. Ollama's format object is itself the schema root;
// Gemini names its JSON Schema fields parametersJsonSchema and
// responseJsonSchema. Chat keeps the original role rules.
func nativeUnderDefinitionLiteral(id protocol.ID, path []pathSegment) bool {
	switch id {
	case protocol.Gemini:
		return underSchemaLiteral(path, 1, schemaOther, geminiSchemaEntry)
	case protocol.Ollama:
		if len(path) > 1 && !path[0].isIndex && path[0].key == "format" {
			return underSchemaLiteral(path, 1, schemaObject, isSchemaEntry)
		}
	}
	return underDefinitionLiteral(path)
}

func geminiSchemaEntry(key string) bool {
	return isSchemaEntry(key) || key == "parametersJsonSchema" || key == "responseJsonSchema"
}

func nativeJSONStringModeFor(id protocol.ID, path []pathSegment, key string, meta objectMeta) jsonStringMode {
	if underOpaqueRoot(path) || nativeOpaqueRoot(id, path) {
		return jsonStringOpaque
	}
	if underDefinitionRoot(path) || nativeDefinitionRoot(id, path) {
		if nativeUnderDefinitionLiteral(id, path) {
			return jsonStringOpaque
		}
		if key == "description" {
			return jsonStringScan
		}
		return jsonStringOpaque
	}
	switch id {
	case protocol.OpenAIResponses:
		return responsesStringMode(path, key, meta)
	case protocol.AnthropicMessages:
		return messagesStringMode(path, key, meta)
	case protocol.Gemini:
		return geminiStringMode(path, key)
	case protocol.Ollama:
		return ollamaStringMode(path, key)
	}
	return jsonStringScan
}

func responsesStringMode(path []pathSegment, key string, meta objectMeta) jsonStringMode {
	if len(path) == 2 && path[0].key == "include" && path[1].isIndex {
		return jsonStringOpaque
	}
	if isResponsesInputItemField(path) {
		switch key {
		case "type", "role", "id", "call_id", "name", "status", "phase", "encrypted_content":
			return jsonStringOpaque
		case "arguments":
			return jsonStringArguments
		}
	}
	if isResponsesContentItemField(path) {
		// The admitted Responses image source is one string, not a nested URL
		// object. Its detail is the protocol's page/image-detail enumeration.
		// Both are metadata in the exact input_image slot; the object form stays
		// rejected by the codec and is not made opaque here. input_file's detail
		// is the same protocol enumeration for a PDF. Same-named business keys
		// outside these typed slots remain scannable text.
		switch meta.typ {
		case "input_image":
			if key == "image_url" || key == "detail" {
				return jsonStringOpaque
			}
		case "input_file":
			if key == "detail" {
				return jsonStringOpaque
			}
		}
	}
	if isResponsesNestedItemField(path) {
		switch key {
		case "type", "annotations", "encrypted_content", "data", "url", "file_url", "media_type", "mime_type", "file_id", "file_data":
			return jsonStringOpaque
		case "text", "refusal":
			return jsonStringScan
		}
	}
	return jsonStringScan
}

func messagesStringMode(path []pathSegment, key string, meta objectMeta) jsonStringMode {
	if isMessagesSystemBlockField(path) {
		if key == "type" {
			return jsonStringOpaque
		}
		return jsonStringScan
	}
	if isMessagesMessageField(path) {
		switch key {
		case "role", "tool_call_id", "tool_use_id", "call_id", "item_id", "previous_response_id",
			"response_id", "status", "finish_reason", "stop_reason":
			return jsonStringOpaque
		case "name":
			if meta.role == "tool" {
				return jsonStringOpaque
			}
			return jsonStringScan
		}
	}
	if isMessagesSourceField(path, meta) {
		if meta.typ == "text" && key == "data" {
			// An explicit text/plain document carries raw text, not encoded
			// bytes. Its content stays ordinary scannable text instead of
			// hiding behind the document shell.
			return jsonStringScan
		}
		switch key {
		case "type", "media_type", "data", "url", "file_id":
			return jsonStringOpaque
		}
	}
	if isMessagesBlockField(path) {
		switch key {
		case "type", "id", "name", "tool_use_id", "call_id", "is_error", "status", "signature",
			"data", "url", "media_type", "mime_type", "cache_control", "source", "file_id",
			"file_data", "namespace", "server_name", "server_label":
			return jsonStringOpaque
		case "title":
			// Only a document's title is free text. Other block titles keep
			// their existing opaque treatment.
			if meta.typ == "document" {
				return jsonStringScan
			}
			return jsonStringOpaque
		case "input":
			return jsonStringArguments
		case "text", "thinking":
			return jsonStringScan
		}
	}
	return jsonStringScan
}

func geminiStringMode(path []pathSegment, key string) jsonStringMode {
	if len(path) == 3 && !path[0].isIndex && path[0].key == "contents" && path[1].isIndex && !path[2].isIndex && key == "role" {
		return jsonStringOpaque
	}
	if isGeminiSystemPartField(path) {
		switch key {
		case "text":
			return jsonStringScan
		case "thought", "thoughtSignature":
			return jsonStringOpaque
		}
	}
	if isGeminiPartField(path) {
		switch key {
		case "text":
			return jsonStringScan
		case "thought", "thoughtSignature", "name", "id", "mimeType", "displayName", "data":
			return jsonStringOpaque
		case "args":
			return jsonStringArguments
		}
		if len(path) >= 6 && !path[4].isIndex {
			switch path[4].key {
			case "inlineData", "fileData":
				return jsonStringOpaque
			case "videoMetadata":
				// videoMetadata belongs to the native video part, not to
				// arbitrary business data. Its duration strings are protocol
				// metadata and must be sent byte for byte; the same key inside
				// function arguments stays ordinary scanned text.
				switch key {
				case "startOffset", "endOffset":
					return jsonStringOpaque
				}
			case "functionResponse":
				switch key {
				case "name", "id":
					return jsonStringOpaque
				}
			}
		}
	}
	return jsonStringScan
}

func ollamaStringMode(path []pathSegment, key string) jsonStringMode {
	if isOllamaImage(path) {
		return jsonStringOpaque
	}
	if isOllamaMessageField(path) {
		switch key {
		case "role", "tool_name", "tool_call_id", "name":
			return jsonStringOpaque
		case "content", "thinking":
			return jsonStringScan
		}
	}
	if isOllamaToolCallField(path) {
		switch key {
		case "id", "type":
			return jsonStringOpaque
		}
	}
	if isOllamaFunctionField(path) {
		switch key {
		case "name":
			return jsonStringOpaque
		case "arguments":
			return jsonStringArguments
		}
	}
	return jsonStringScan
}

func nativeJSONOpaqueObject(id protocol.ID, path []pathSegment, meta objectMeta) bool {
	if underOpaqueRoot(path) || nativeOpaqueRoot(id, path) {
		return true
	}
	switch id {
	case protocol.AnthropicMessages:
		if isMessagesBlockPath(path) {
			if meta.typ == "redacted_thinking" && meta.data != "" {
				return true
			}
			if (meta.signature != "" || meta.thoughtSignature != "" || meta.encrypted != "") &&
				(meta.typ == "thinking" || meta.typ == "reasoning" || meta.typ == "redacted_thinking") {
				return true
			}
		}
	case protocol.Gemini:
		if (isGeminiPart(path) || len(path) == 3 && !path[0].isIndex &&
			path[0].key == "systemInstruction" && !path[1].isIndex && path[1].key == "parts" && path[2].isIndex) &&
			(meta.signature != "" || meta.thoughtSignature != "") {
			// A signed part cannot be rewritten without invalidating the
			// provider's signature. Its content is explicitly opaque.
			return true
		}
	}
	return false
}
