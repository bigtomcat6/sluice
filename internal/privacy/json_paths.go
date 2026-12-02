package privacy

import (
	"strings"

	"sluice/internal/protocol"
)

// pathSegment is one decoded JSON object key or array index. Segments are
// compared structurally; keys containing dots are ordinary keys and can never
// alias a protocol path.
type pathSegment struct {
	key     string
	index   int
	isIndex bool
}

func appendKey(path []pathSegment, key string) []pathSegment {
	return append(path, pathSegment{key: key})
}

func appendIndex(path []pathSegment, index int) []pathSegment {
	return append(path, pathSegment{index: index, isIndex: true})
}

func rootKey(path []pathSegment, key string) bool {
	return len(path) == 1 && !path[0].isIndex && path[0].key == key
}

// isGeneratedVibeMetadataField matches exactly the four top-level metadata
// members Sluice itself writes for a Mistral Vibe request. The caller checks
// preparation provenance first; no client or configured metadata is covered.
func isGeneratedVibeMetadataField(path []pathSegment) bool {
	if len(path) != 2 || path[0].isIndex || path[0].key != "metadata" || path[1].isIndex {
		return false
	}
	switch path[1].key {
	case "version", "call_type", "call_source", "host_kind":
		return true
	}
	return false
}

func isMessagesMessage(path []pathSegment) bool {
	return len(path) == 2 && !path[0].isIndex && path[0].key == "messages" && path[1].isIndex
}

func isMessageField(path []pathSegment) bool {
	return len(path) == 3 && isMessagesMessage(path[:2])
}

func isMessagesContentItem(path []pathSegment) bool {
	return len(path) == 4 && !path[0].isIndex && path[0].key == "messages" &&
		path[1].isIndex && !path[2].isIndex && path[2].key == "content" && path[3].isIndex
}

func isContentItemField(path []pathSegment) bool {
	return len(path) == 5 && isMessagesContentItem(path[:4])
}

func isChatThinkingText(path []pathSegment) bool {
	return len(path) == 6 && isMessagesContentItem(path[:4]) && !path[4].isIndex && path[4].key == "thinking" && path[5].isIndex
}

func isMessageReasoningDetail(path []pathSegment) bool {
	return len(path) == 4 && !path[0].isIndex && path[0].key == "messages" &&
		path[1].isIndex && !path[2].isIndex && path[2].key == "reasoning_details" && path[3].isIndex
}

func isToolCall(path []pathSegment) bool {
	return len(path) == 4 && !path[0].isIndex && path[0].key == "messages" &&
		path[1].isIndex && !path[2].isIndex && path[2].key == "tool_calls" && path[3].isIndex
}

// isChatFileField matches one field of the Chat user file object. The document
// bytes are opaque; the filename is ordinary metadata text and stays scannable.
func isChatFileField(path []pathSegment) bool {
	return len(path) == 6 && isMessagesContentItem(path[:4]) &&
		!path[4].isIndex && path[4].key == "file" && !path[5].isIndex
}

func isToolCallField(path []pathSegment) bool {
	return len(path) == 5 && isToolCall(path[:4])
}

func isToolCallFunctionField(path []pathSegment) bool {
	return len(path) == 6 && isToolCall(path[:4]) && !path[4].isIndex &&
		path[4].key == "function" && !path[5].isIndex
}

func underProtocolMessages(path []pathSegment) bool {
	return len(path) > 0 && !path[0].isIndex && path[0].key == "messages"
}

var definitionRoots = map[string]bool{
	"tools":             true,
	"tool_choice":       true,
	"functions":         true,
	"function_call":     true,
	"response_format":   true,
	"reasoning":         true,
	"thinking":          true,
	"include":           true,
	"output_format":     true,
	"output_config":     true,
	"generationConfig":  true,
	"generation_config": true,
	"stream_options":    true,
}

var opaqueRoots = map[string]bool{
	"model":               true,
	"provider":            true,
	"client_metadata":     true,
	"cache_metadata":      true,
	"stop":                true,
	"audio":               true,
	"modalities":          true,
	"response_modalities": true,
	"verbosity":           true,
	"grammar":             true,
}

var opaqueRootFields = map[string]bool{
	"model":             true,
	"role":              true,
	"type":              true,
	"reasoning_effort":  true,
	"prompt_cache_key":  true,
	"cache_key":         true,
	"user":              true,
	"id":                true,
	"request_id":        true,
	"safety_identifier": true,
	"namespace":         true,
	"status":            true,
	"object":            true,
	"service_tier":      true,
}

// Schema definition roles. A map of property/definition names is not the same
// thing as a schema keyword: a business property may itself be named
// "properties", "const" or "description". The walk below tracks the role of
// each path segment instead of looking only at the previous key spelling.
type schemaRole uint8

const (
	schemaOther schemaRole = iota
	schemaObject
	schemaObjectOrList
	schemaMap
	schemaList
)

// underDefinitionLiteral reports a JSON Schema literal value subtree. It walks
// the structural roles from the definition root: schema objects, maps of named
// schemas, lists of schemas, and opaque other values. A literal keyword is only
// recognized in a schema-object role, never because its preceding key happened
// to be named properties/const/description.
func underDefinitionLiteral(path []pathSegment) bool {
	return underSchemaLiteral(path, 1, schemaOther, isSchemaEntry)
}

// underSchemaLiteral is the shared role walk. start skips the protocol root;
// role is the role at that point, and isEntry adds a protocol's own schema
// entry names without changing Chat's rules.
func underSchemaLiteral(path []pathSegment, start int, role schemaRole, isEntry func(string) bool) bool {
	for i := start; i < len(path); i++ {
		segment := path[i]
		switch role {
		case schemaObjectOrList:
			if segment.isIndex {
				role = schemaObject
				continue
			}
			role = schemaObject
			fallthrough
		case schemaObject:
			if segment.isIndex {
				role = schemaOther
				continue
			}
			switch segment.key {
			case "const", "enum", "default", "examples", "example":
				return true
			case "properties", "patternProperties", "$defs", "definitions", "dependentSchemas", "dependencies":
				role = schemaMap
			case "items", "additionalItems":
				role = schemaObjectOrList
			case "additionalProperties", "contains", "propertyNames", "not",
				"if", "then", "else", "unevaluatedProperties", "unevaluatedItems",
				"contentSchema":
				role = schemaObject
			case "allOf", "anyOf", "oneOf", "prefixItems":
				role = schemaList
			default:
				role = schemaOther
			}
		case schemaMap:
			if segment.isIndex {
				role = schemaOther
				continue
			}
			role = schemaObject
		case schemaList:
			if segment.isIndex {
				role = schemaObject
			} else {
				role = schemaOther
			}
		default:
			if segment.isIndex {
				continue
			}
			if isEntry(segment.key) {
				role = schemaObject
			} else {
				role = schemaOther
			}
		}
	}
	return false
}

func isSchemaEntry(key string) bool {
	switch key {
	case "parameters", "schema", "responseSchema", "response_schema", "input_schema", "output_schema":
		return true
	}
	return false
}

func underDefinitionRoot(path []pathSegment) bool {
	if len(path) == 0 || path[0].isIndex {
		return false
	}
	key := path[0].key
	if key == "text" {
		return len(path) > 1
	}
	return definitionRoots[key]
}

func underOpaqueRoot(path []pathSegment) bool {
	if len(path) == 0 || path[0].isIndex {
		return false
	}
	return opaqueRoots[path[0].key]
}

type jsonStringMode uint8

const (
	jsonStringScan jsonStringMode = iota
	jsonStringOpaque
	jsonStringArguments
)

// jsonStringModeFor decides whether one decoded string is text to scan, a
// structural/opaque value, or tool-argument content. Chat keeps its original
// rules; the other four protocols use their semantic slots.
func jsonStringModeFor(id protocol.ID, path []pathSegment, key string, meta objectMeta) jsonStringMode {
	if id == protocol.OpenAIChat {
		return chatJSONStringModeFor(path, key, meta)
	}
	return nativeJSONStringModeFor(id, path, key, meta)
}

func chatJSONStringModeFor(path []pathSegment, key string, meta objectMeta) jsonStringMode {
	if underOpaqueRoot(path) {
		return jsonStringOpaque
	}
	if len(path) == 1 && !path[0].isIndex && opaqueRootFields[path[0].key] {
		return jsonStringOpaque
	}
	if underDefinitionRoot(path) {
		if underDefinitionLiteral(path) {
			return jsonStringOpaque
		}
		if key == "description" {
			return jsonStringScan
		}
		return jsonStringOpaque
	}
	if underProtocolMessages(path) {
		if isMessageField(path) {
			switch key {
			case "role", "tool_call_id", "tool_use_id", "call_id", "item_id",
				"previous_response_id", "response_id", "status", "finish_reason", "stop_reason":
				return jsonStringOpaque
			case "name":
				if meta.role == "tool" {
					return jsonStringOpaque
				}
				return jsonStringScan
			}
		}
		if isContentItemField(path) {
			switch key {
			case "type", "status", "finish_reason", "stop_reason", "format",
				"media_type", "mime_type", "url", "image_url", "file_id", "file_data", "data",
				"id", "tool_use_id", "call_id", "name", "namespace", "server_name", "server_label",
				"signature", "thoughtSignature", "thought_signature", "encrypted_content":
				return jsonStringOpaque
			}
		}
		if key == "type" && meta.typ == "thinking" && len(path) == 7 && isChatThinkingText(path[:6]) {
			return jsonStringOpaque // Mistral's nested text-block discriminator.
		}
		if isChatFileField(path) && key == "file_data" {
			// Chat's inline PDF bytes are opaque. The filename remains ordinary
			// metadata text and is still scanned.
			return jsonStringOpaque
		}
		if isToolCallField(path) {
			switch key {
			case "id", "type", "index", "status", "call_id", "tool_use_id":
				return jsonStringOpaque
			}
		}
		if isToolCallFunctionField(path) {
			switch key {
			case "name":
				return jsonStringOpaque
			case "arguments":
				return jsonStringArguments
			}
		}
	}
	return jsonStringScan
}

// jsonOpaqueObject reports whole subtrees that are structure, encoded media or
// a vendor-signed thinking/reasoning object. It is path-scoped: the same key in
// a business extension or tool arguments is still scanned.
func jsonOpaqueObject(id protocol.ID, path []pathSegment, meta objectMeta) bool {
	if id == protocol.OpenAIChat {
		return chatJSONOpaqueObject(path, meta)
	}
	return nativeJSONOpaqueObject(id, path, meta)
}

func chatJSONOpaqueObject(path []pathSegment, meta objectMeta) bool {
	if underOpaqueRoot(path) {
		return true
	}
	if !underProtocolMessages(path) {
		return false
	}
	if isMessagesContentItem(path) {
		if meta.typ == "redacted_thinking" && meta.data != "" {
			return true
		}
		if (meta.signature != "" || meta.thoughtSignature != "" || meta.encrypted != "") &&
			(meta.typ == "thinking" || meta.typ == "reasoning" || strings.HasPrefix(meta.typ, "reasoning.") ||
				meta.typ == "redacted_thinking") {
			return true
		}
	}
	if isMessageReasoningDetail(path) && strings.HasPrefix(meta.typ, "reasoning.") &&
		(meta.signature != "" || meta.encrypted != "" || meta.data != "") {
		return true
	}
	if len(path) == 5 && isMessagesContentItem(path[:4]) {
		switch path[4].key {
		case "image_url", "source", "input_audio", "audio", "document", "cache_control":
			return true
		}
	}
	if len(path) >= 5 && isMessagesContentItem(path[:4]) && !path[4].isIndex && path[4].key == "cache_control" {
		return true
	}
	return false
}
