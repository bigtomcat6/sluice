package privacy

import (
	"bytes"
	"encoding/json"
	"io"
	"strconv"
	"strings"
)

// The oracle below is deliberately independent of jsonStringModeFor. It walks
// decoded JSON values, never keys, and classifies each string by its own path.
// It exists only to make fuzz assertions about scannable decoded value
// occurrences; production still makes the byte-preserving decision.

type oracleSegment struct {
	key     string
	index   int
	isIndex bool
	special string
}

func oracleKey(path []oracleSegment, key string) []oracleSegment {
	return append(path, oracleSegment{key: key})
}

func oracleIndex(path []oracleSegment, index int) []oracleSegment {
	return append(path, oracleSegment{index: index, isIndex: true})
}

func oracleSpecial(path []oracleSegment, special string) []oracleSegment {
	return append(path, oracleSegment{special: special})
}

func oraclePathKey(path []oracleSegment) string {
	var b strings.Builder
	for _, segment := range path {
		switch {
		case segment.special != "":
			b.WriteString("S")
			b.WriteString(segment.special)
		case segment.isIndex:
			b.WriteString("I")
			b.WriteString(strconv.Itoa(segment.index))
		default:
			b.WriteString("K")
			b.WriteString(strconv.Itoa(len(segment.key)))
			b.WriteByte(':')
			b.WriteString(segment.key)
		}
		b.WriteByte(';')
	}
	return b.String()
}

func decodeOracleJSON(raw []byte) (any, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var value any
	if dec.Decode(&value) != nil {
		return nil, false
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, false
	}
	return value, true
}

func scannableValues(raw []byte) (map[string]string, bool) {
	value, ok := decodeOracleJSON(raw)
	if !ok {
		return nil, false
	}
	out := make(map[string]string)
	walkOracleRoot(value, nil, out)
	return out, true
}

func walkOracleRoot(v any, path []oracleSegment, out map[string]string) {
	m, ok := v.(map[string]any)
	if !ok {
		walkOracleDefault(v, path, out)
		return
	}
	for key, value := range m {
		switch key {
		case "model", "role", "type", "reasoning_effort", "prompt_cache_key", "cache_key",
			"user", "id", "request_id", "safety_identifier", "namespace", "status", "object",
			"service_tier", "provider", "client_metadata", "cache_metadata", "stop", "audio",
			"modalities", "response_modalities", "verbosity", "grammar":
			continue
		case "tools", "tool_choice", "functions", "function_call", "response_format",
			"reasoning", "thinking", "include", "output_format", "output_config",
			"generationConfig", "generation_config", "stream_options":
			walkOracleDefinition(value, oracleKey(path, key), defOracleOther, out)
		case "text":
			if _, object := value.(map[string]any); object {
				walkOracleDefinition(value, oracleKey(path, key), defOracleOther, out)
			} else {
				walkOracleDefault(value, oracleKey(path, key), out)
			}
		case "messages":
			walkOracleMessages(value, oracleKey(path, key), out)
		default:
			walkOracleDefault(value, oracleKey(path, key), out)
		}
	}
}

type defOracleContext uint8

const (
	defOracleOther defOracleContext = iota
	defOracleSchema
	defOracleSchemaObjectOrList
	defOracleSchemaMap
	defOracleSchemaList
)

func walkOracleDefinition(v any, path []oracleSegment, ctx defOracleContext, out map[string]string) {
	if ctx == defOracleSchemaObjectOrList {
		switch v.(type) {
		case []any:
			ctx = defOracleSchemaList
		case map[string]any:
			ctx = defOracleSchema
		default:
			return
		}
	}
	switch x := v.(type) {
	case string:
		return
	case []any:
		switch ctx {
		case defOracleSchemaList:
			for i, item := range x {
				walkOracleDefinition(item, oracleIndex(path, i), defOracleSchema, out)
			}
		case defOracleOther:
			for i, item := range x {
				walkOracleDefinition(item, oracleIndex(path, i), defOracleOther, out)
			}
		}
	case map[string]any:
		if ctx == defOracleSchemaMap {
			for name, item := range x {
				walkOracleDefinition(item, oracleKey(path, name), defOracleSchema, out)
			}
			return
		}
		for key, item := range x {
			if ctx == defOracleSchema && isOracleLiteralKeyword(key) {
				continue
			}
			if key == "description" {
				if text, ok := item.(string); ok {
					out[oraclePathKey(oracleKey(path, key))] = text
				}
				continue
			}
			next := defOracleOther
			if ctx == defOracleSchema {
				switch key {
				case "properties", "patternProperties", "$defs", "definitions", "dependentSchemas", "dependencies":
					next = defOracleSchemaMap
				case "items", "additionalItems":
					next = defOracleSchemaObjectOrList
				case "additionalProperties", "contains", "propertyNames", "not",
					"if", "then", "else", "unevaluatedProperties", "unevaluatedItems",
					"contentSchema":
					next = defOracleSchema
				case "allOf", "anyOf", "oneOf", "prefixItems":
					next = defOracleSchemaList
				}
			} else if isOracleSchemaEntry(key) {
				next = defOracleSchema
			}
			walkOracleDefinition(item, oracleKey(path, key), next, out)
		}
	}
}

func isOracleLiteralKeyword(key string) bool {
	switch key {
	case "const", "enum", "default", "examples", "example":
		return true
	}
	return false
}

func isOracleSchemaEntry(key string) bool {
	switch key {
	case "parameters", "schema", "responseSchema", "response_schema", "input_schema", "output_schema":
		return true
	}
	return false
}

func walkOracleMessages(v any, path []oracleSegment, out map[string]string) {
	items, ok := v.([]any)
	if !ok {
		walkOracleDefault(v, path, out)
		return
	}
	for i, item := range items {
		msg, ok := item.(map[string]any)
		if !ok {
			walkOracleDefault(item, oracleIndex(path, i), out)
			continue
		}
		msgPath := oracleIndex(path, i)
		for key, value := range msg {
			switch key {
			case "role", "tool_call_id", "tool_use_id", "call_id", "item_id",
				"previous_response_id", "response_id", "status", "finish_reason", "stop_reason", "type":
				continue
			case "name":
				role, _ := msg["role"].(string)
				if role == "tool" {
					continue
				}
				walkOracleDefault(value, oracleKey(msgPath, key), out)
			case "content":
				walkOracleContent(value, oracleKey(msgPath, key), out)
			case "tool_calls":
				walkOracleToolCalls(value, oracleKey(msgPath, key), out)
			case "reasoning_details":
				walkOracleReasoningDetails(value, oracleKey(msgPath, key), out)
			default:
				walkOracleDefault(value, oracleKey(msgPath, key), out)
			}
		}
	}
}

func walkOracleContent(v any, path []oracleSegment, out map[string]string) {
	switch x := v.(type) {
	case string:
		out[oraclePathKey(path)] = x
	case []any:
		for i, item := range x {
			obj, ok := item.(map[string]any)
			if !ok {
				walkOracleDefault(item, oracleIndex(path, i), out)
				continue
			}
			if oracleSignedContent(obj) {
				continue
			}
			itemPath := oracleIndex(path, i)
			for key, value := range obj {
				if isOracleContentProtectedField(key) || isOracleMediaField(key) {
					continue
				}
				walkOracleDefault(value, oracleKey(itemPath, key), out)
			}
		}
	default:
		walkOracleDefault(v, path, out)
	}
}

func isOracleContentProtectedField(key string) bool {
	switch key {
	case "type", "status", "finish_reason", "stop_reason", "format", "media_type",
		"mime_type", "url", "image_url", "file_id", "file_data", "data", "id",
		"tool_use_id", "call_id", "name", "namespace", "server_name", "server_label",
		"signature", "thoughtSignature", "thought_signature", "encrypted_content":
		return true
	}
	return false
}

func isOracleMediaField(key string) bool {
	switch key {
	case "image_url", "source", "input_audio", "file", "audio", "document", "cache_control":
		return true
	}
	return false
}

func oracleSignedContent(obj map[string]any) bool {
	typ, _ := obj["type"].(string)
	if typ != "thinking" && typ != "reasoning" && typ != "redacted_thinking" &&
		!strings.HasPrefix(typ, "reasoning.") {
		return false
	}
	for _, key := range []string{"signature", "thoughtSignature", "thought_signature", "encrypted_content", "data"} {
		if value, _ := obj[key].(string); value != "" {
			return true
		}
	}
	return false
}

func walkOracleToolCalls(v any, path []oracleSegment, out map[string]string) {
	items, ok := v.([]any)
	if !ok {
		walkOracleDefault(v, path, out)
		return
	}
	for i, item := range items {
		call, ok := item.(map[string]any)
		if !ok {
			walkOracleDefault(item, oracleIndex(path, i), out)
			continue
		}
		callPath := oracleIndex(path, i)
		for key, value := range call {
			switch key {
			case "id", "type", "index", "status", "call_id", "tool_use_id":
				continue
			case "function":
				fn, ok := value.(map[string]any)
				if !ok {
					walkOracleDefault(value, oracleKey(callPath, key), out)
					continue
				}
				fnPath := oracleKey(callPath, key)
				for fnKey, fnValue := range fn {
					switch fnKey {
					case "name":
						continue
					case "arguments":
						walkOracleArguments(fnValue, oracleKey(fnPath, fnKey), out)
					default:
						walkOracleDefault(fnValue, oracleKey(fnPath, fnKey), out)
					}
				}
			default:
				walkOracleDefault(value, oracleKey(callPath, key), out)
			}
		}
	}
}

func walkOracleArguments(v any, path []oracleSegment, out map[string]string) {
	text, ok := v.(string)
	if !ok {
		walkOracleDefault(v, path, out)
		return
	}
	inner, ok := decodeOracleJSON([]byte(text))
	if !ok {
		out[oraclePathKey(path)] = text
		return
	}
	walkOracleDefault(inner, oracleSpecial(path, "arguments-inner"), out)
}

func walkOracleReasoningDetails(v any, path []oracleSegment, out map[string]string) {
	items, ok := v.([]any)
	if !ok {
		walkOracleDefault(v, path, out)
		return
	}
	for i, item := range items {
		obj, ok := item.(map[string]any)
		if !ok {
			walkOracleDefault(item, oracleIndex(path, i), out)
			continue
		}
		typ, _ := obj["type"].(string)
		signed := strings.HasPrefix(typ, "reasoning.")
		if signed {
			signed = false
			for _, key := range []string{"signature", "encrypted_content", "data"} {
				if value, _ := obj[key].(string); value != "" {
					signed = true
					break
				}
			}
		}
		if signed {
			continue
		}
		walkOracleDefault(item, oracleIndex(path, i), out)
	}
}

func walkOracleDefault(v any, path []oracleSegment, out map[string]string) {
	switch x := v.(type) {
	case string:
		out[oraclePathKey(path)] = x
	case []any:
		for i, item := range x {
			walkOracleDefault(item, oracleIndex(path, i), out)
		}
	case map[string]any:
		for key, item := range x {
			walkOracleDefault(item, oracleKey(path, key), out)
		}
	}
}
