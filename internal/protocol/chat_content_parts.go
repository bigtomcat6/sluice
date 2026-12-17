package protocol

import (
	"bytes"
	"encoding/json"
	"errors"

	"sluice/internal/jsonstrict"
)

// NormalizeChatContentParts rewrites a Chat response message/delta whose
// content is an array of the scoped reasoning parts into the canonical string
// form: text parts join into content and thinking parts join into reasoningField
// (reasoning_content if empty). A configured upstream alias will be mapped by
// the Chat relay after normalization.
//
// It runs before the raw relay's shape validation, privacy restoration and
// timing, so every later stage keeps its string-only contract.
// Parts and joined texts keep their original order and bytes; there are no
// separators, trimming or deduplication. A body that carries no content array
// is returned byte-for-byte unchanged. Unknown part types, unknown part fields
// and a reasoning value that cannot be reconciled are rejected.
func NormalizeChatContentParts(data []byte, stream bool, reasoningField string) ([]byte, bool, error) {
	// A rewrite needs at least the choices and content array delimiters.
	if bytes.Count(data, []byte{'['}) < 2 {
		return data, false, nil
	}
	// Check the original structural budget before decoding choices. Leave
	// invalid documents untouched so the raw relay's validator classifies them.
	if !jsonstrict.ValidUnicode(data) || jsonstrict.CheckNoDuplicateKeys(data) != nil {
		return data, false, nil
	}
	return normalizeChatContentParts(data, stream, reasoningField, false, false)
}

// The native codecs have already validated the original document. Only their
// nonstream decoder admits legacy refusal arrays, with its original parser.
// allowImages keeps an array carrying an assistant image intact for the
// directed Chat-to-Responses/Messages decoder to parse part by part.
func normalizeChatContentParts(data []byte, stream bool, reasoningField string, legacyRefusal, allowImages bool) ([]byte, bool, error) {
	if firstByte(data) != '{' {
		return data, false, nil
	}
	var top object
	if err := json.Unmarshal(data, &top); err != nil {
		return data, false, nil
	}
	if _, failed := top.get("error"); failed {
		return data, false, nil
	}
	rawChoices, ok := top["choices"]
	if !ok || firstByte(rawChoices) != '[' {
		return data, false, nil
	}
	var choices []json.RawMessage
	if err := json.Unmarshal(rawChoices, &choices); err != nil || len(choices) != 1 {
		// Leave unsupported choice counts to the existing validators.
		return data, false, nil
	}
	containerName := "message"
	if stream {
		containerName = "delta"
	}

	choice, err := decodeObject(choices[0], "choice")
	if err != nil {
		return data, false, nil
	}
	container, err := decodeObject(choice[containerName], containerName)
	if err != nil || firstByte(container["content"]) != '[' {
		return data, false, nil
	}
	if reasoningField == "" {
		reasoningField = "reasoning_content"
	}

	if err := normalizeChatContentContainer(container, containerName, reasoningField, allowImages); err == errLegacyChatRefusalPart {
		if !legacyRefusal {
			return nil, false, unsupportedf("content part type is not supported")
		}
		return data, false, nil
	} else if err == errChatContentImagePart && allowImages {
		return data, false, nil
	} else if err != nil {
		return nil, false, err
	}
	choice[containerName], err = marshal(container)
	if err != nil {
		return nil, false, err
	}
	choices[0], err = marshal(choice)
	if err != nil {
		return nil, false, err
	}
	top["choices"], err = marshal(choices)
	if err != nil {
		return nil, false, err
	}
	out, err := marshal(top)
	if err != nil {
		return nil, false, err
	}
	return out, true, nil
}

// normalizeChatContentContainer collapses one message/delta content array into
// its string fields. Existing reasoning aliases are reconciled even when the
// array carries only text, so the relay restores reasoning in the mapped field.
func normalizeChatContentContainer(container object, what, reasoningField string, allowImages bool) error {
	text, thinking, err := decodeChatContentArray(container["content"], allowImages)
	if err != nil {
		return err
	}
	if text != "" || what == "message" {
		encodedText, err := marshal(text)
		if err != nil {
			return err
		}
		container["content"] = encodedText
	} else {
		// A stream delta with no text part carries no text update. Omitting the
		// empty string keeps the canonical chunks as quiet as the upstream's
		// thinking-only array. A complete message still requires the member.
		delete(container, "content")
	}
	// Configured Chat remapping rejects the collision by key presence, even
	// when one value is null. Normalization must not erase that collision.
	if reasoningField != "reasoning_content" && container.has(reasoningField) && container.has("reasoning_content") {
		return unsupportedf("%s carries two reasoning fields", what)
	}
	fields := []string{"reasoning_content", "reasoning"}
	if reasoningField != "reasoning_content" && reasoningField != "reasoning" {
		fields = append(fields, reasoningField)
	}
	var existingRaw json.RawMessage
	for _, name := range fields {
		raw, present := container.get(name)
		if !present {
			continue
		}
		if existingRaw != nil {
			return unsupportedf("%s carries two reasoning fields", what)
		}
		existingRaw = raw
	}
	if existingRaw != nil {
		existing, err := decodeString(existingRaw, what+" reasoning")
		if err != nil {
			return err
		}
		if thinking != "" && existing != "" && existing != thinking {
			return unsupportedf("%s thinking conflicts with its reasoning field", what)
		}
		if thinking != "" && existing == "" {
			existingRaw = nil
		}
	}
	if existingRaw == nil {
		if thinking == "" {
			return nil
		}
		existingRaw, err = marshal(thinking)
		if err != nil {
			return err
		}
	}
	for _, name := range fields {
		delete(container, name)
	}
	container[reasoningField] = existingRaw
	return nil
}

// The native nonstream decoder validates the original array if this is seen.
var errLegacyChatRefusalPart = errors.New("legacy Chat refusal part")

// errChatContentImagePart tells the directed image-aware stream decoder to
// keep the original array instead of normalizing it to a string.
var errChatContentImagePart = errors.New("legacy Chat image part")

// decodeChatContentArray reads an OpenAI-Chat-shaped content array carrying
// only text and thinking parts. It is deliberately separate from
// decodeChatContent: request media rules must not widen to response reasoning.
func decodeChatContentArray(raw json.RawMessage, allowImages bool) (string, string, error) {
	items, err := decodeArray(raw, "content")
	if err != nil {
		return "", "", err
	}
	var text, thinking bytes.Buffer
	for _, rawItem := range items {
		item, err := decodeObject(rawItem, "content part")
		if err != nil {
			return "", "", err
		}
		kind, err := item.requiredStr("type", "content part type")
		if err != nil {
			return "", "", err
		}
		switch kind {
		case "text":
			if len(restOf(item, "type", "text", "annotations")) > 0 {
				return "", "", unsupportedf("content part contains an unsupported field")
			}
			// Official Chat attaches an empty or null annotations list to text
			// parts. It carries no citation content in that shape.
			if rawAnnotations, ok := item.get("annotations"); ok && !emptyOrNullArray(rawAnnotations) {
				return "", "", unsupportedf("content citations cannot be converted")
			}
			partText, err := item.requiredStr("text", "text part")
			if err != nil {
				return "", "", err
			}
			text.WriteString(partText)
		case "thinking":
			// Mistral's ThinkChunk also carries continuation metadata. It is
			// validated but not forwarded: the canonical string form has no
			// place for a signature, and the brief accepts dropping it.
			if len(restOf(item, "type", "thinking", "closed", "signature")) > 0 {
				return "", "", unsupportedf("content part contains an unsupported field")
			}
			if raw, ok := item["closed"]; ok && !isNull(raw) {
				if _, err := decodeBool(raw, "thinking part closed"); err != nil {
					return "", "", err
				}
			}
			if raw, ok := item["signature"]; ok && !isNull(raw) {
				if _, err := decodeString(raw, "thinking part signature"); err != nil {
					return "", "", err
				}
			}
			rawThinking, ok := item.get("thinking")
			if !ok {
				return "", "", invalidf("thinking part is required")
			}
			partThinking, err := decodeChatThinkingPart(rawThinking)
			if err != nil {
				return "", "", err
			}
			thinking.WriteString(partThinking)
		case "refusal":
			return "", "", errLegacyChatRefusalPart
		case "image_url":
			if allowImages {
				return "", "", errChatContentImagePart
			}
			return "", "", unsupportedf("content part type is not supported")
		default:
			return "", "", unsupportedf("content part type is not supported")
		}
	}
	return text.String(), thinking.String(), nil
}

// decodeChatThinkingPart joins the text chunks of one Mistral thinking part in
// order. Mistral nests {"type":"text","text":"..."} chunks; compatible servers
// also send the text as one plain string, which joins the same way.
func decodeChatThinkingPart(raw json.RawMessage) (string, error) {
	if firstByte(raw) == '"' {
		return decodeString(raw, "thinking part text")
	}
	chunks, err := decodeArray(raw, "thinking")
	if err != nil {
		return "", err
	}
	var text bytes.Buffer
	for _, rawChunk := range chunks {
		chunk, err := decodeObject(rawChunk, "thinking part")
		if err != nil {
			return "", err
		}
		kind, err := chunk.requiredStr("type", "thinking part type")
		if err != nil {
			return "", err
		}
		if kind != "text" {
			return "", unsupportedf("thinking part type is not supported")
		}
		if len(restOf(chunk, "type", "text")) > 0 {
			return "", unsupportedf("thinking part contains an unsupported field")
		}
		chunkText, err := chunk.requiredStr("text", "thinking part text")
		if err != nil {
			return "", err
		}
		text.WriteString(chunkText)
	}
	return text.String(), nil
}
