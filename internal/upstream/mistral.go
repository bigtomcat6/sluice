package upstream

import (
	"bytes"
	"encoding/json"
	"strings"

	"sluice/internal/catalog/thinking"
	"sluice/internal/configured"
	"sluice/internal/protocol"
)

const mistralChatBase = thinking.MistralChatBaseURL

// IsMistralChat identifies the exact canonical Chat endpoint, not a model,
// provider name, or same-host proxy path.
func IsMistralChat(route configured.Route) bool {
	id, _ := configured.ProtocolForAPI(route.API)
	if id != protocol.OpenAIChat {
		return false
	}
	base, err := configured.CanonicalBaseURL(route.BaseURL)
	return err == nil && base == mistralChatBase
}

// Mistral rejects store and the legacy message reasoning fields. Move their
// usable text before privacy runs so extracted detail text is also masked.
// reserve, when non-nil, charges the bounded expansion once, immediately before
// the expanded content is allocated; a body that inserts no thinking text never
// pays for the conversion envelope.
func normalizeMistralChat(body json.RawMessage, limit int64, reserve func() error) (json.RawMessage, error) {
	top, err := parseObject(body)
	if err != nil {
		return nil, err
	}
	_, hasStore := top["store"]
	delete(top, "store")
	fields := [...]string{"reasoning_content", "reasoning", "reasoning_details"}
	var messages []json.RawMessage
	if raw, ok := top["messages"]; ok && json.Unmarshal(raw, &messages) != nil {
		return nil, errf(CodeInvalidBody, "messages must be an array")
	}
	changed := false
	expanded := false
	for i, raw := range messages {
		m, err := parseObject(raw)
		if err != nil {
			return nil, err
		}
		if m[fields[0]] == nil && m[fields[1]] == nil && m[fields[2]] == nil {
			continue
		}
		if roleOf(m) == "assistant" {
			texts := mistralReasoningTexts(m[fields[0]], m[fields[1]], m[fields[2]])
			if len(texts) > 0 {
				if !expanded && reserve != nil {
					if err := reserve(); err != nil {
						return nil, err
					}
				}
				expanded = true
				content, err := mistralThinkingContent(texts, m["content"])
				if err != nil {
					return nil, err
				}
				m["content"] = content
			}
		}
		for _, field := range fields {
			delete(m, field)
		}
		messages[i], changed = marshalRawObject(m), true
	}
	if changed {
		var out bytes.Buffer
		out.WriteByte('[')
		for i, message := range messages {
			if i > 0 {
				out.WriteByte(',')
			}
			out.Write(message)
		}
		out.WriteByte(']')
		top["messages"] = out.Bytes()
	}
	if !changed && !hasStore {
		return body, nil
	}
	return finishChatBody(top, limit)
}

// mistralReasoningTexts returns the reasoning texts in order, one per item, so
// a privacy rule anchored to a single detail's text can still match it. An
// explicit reasoning_content (or its alias) wins over the detail array exactly
// as before; whitespace-only values are not thinking text.
func mistralReasoningTexts(primary, alias, rawDetails json.RawMessage) []string {
	for _, raw := range [...]json.RawMessage{primary, alias} {
		if text := rawString(raw); strings.TrimSpace(text) != "" {
			return []string{text}
		}
	}
	var details []struct{ Text, Summary string }
	if json.Unmarshal(rawDetails, &details) != nil {
		return nil
	}
	texts := make([]string, 0, len(details))
	for _, d := range details {
		text := d.Text
		if text == "" {
			text = d.Summary
		}
		if strings.TrimSpace(text) != "" {
			texts = append(texts, text)
		}
	}
	return texts
}

// mistralThinkingContent emits one thinking item with one text child per
// reasoning text, followed by the original visible content.
func mistralThinkingContent(texts []string, content json.RawMessage) (json.RawMessage, error) {
	var out bytes.Buffer
	out.WriteString(`[{"type":"thinking","thinking":[`)
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	for i, text := range texts {
		if i > 0 {
			out.WriteByte(',')
		}
		out.WriteString(`{"type":"text","text":`)
		if err := enc.Encode(text); err != nil {
			return nil, errf(CodeInvalidBody, "assistant thinking could not be encoded")
		}
		out.Truncate(out.Len() - 1) // Encoder adds a newline.
		out.WriteByte('}')
	}
	out.WriteString(`]}`)
	if len(content) != 0 && !isNull(content) {
		switch content[0] {
		case '[':
			if parts := content[1 : len(content)-1]; len(bytes.TrimSpace(parts)) > 0 {
				out.WriteByte(',')
				out.Write(parts)
			}
		case '"':
			if len(content) > 2 {
				out.WriteString(`,{"type":"text","text":`)
				out.Write(content)
				out.WriteByte('}')
			}
		default:
			return nil, errf(CodeInvalidBody, "assistant content must be text or an array")
		}
	}
	out.WriteByte(']')
	return out.Bytes(), nil
}
