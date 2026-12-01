package protocol

import "encoding/json"

// NormalizeChatToolImagesWithin moves Chat image parts out of a tool message
// into one user message after that complete run of tool results. Chat's tool
// message carries text only, while several clients (Codex/Responses adapters
// and some OpenCode tools) return a tool image that a vision model should still
// see. Moving, never dropping, the exact raw part keeps the image bytes and
// metadata unchanged; the tool result gains a short text note only when
// stripping the images would leave its content empty.
//
// The synthesized message lands only after every result of the same parallel
// tool-call batch, never between two tool results: an interleaved user message
// would make the batch an unresolved tool history. The second result reports
// that a trailing user message was appended, so the caller keeps the original
// turn kind (a trailing tool result is still a continuation).
//
// It is a no-op when no tool message carries an image. The caller owns strict
// JSON admission; a malformed member here leaves the body untouched and lets
// the ordinary validator report it.
func NormalizeChatToolImagesWithin(body []byte, limit int64) ([]byte, bool, error) {
	if limit <= 0 {
		limit = maxRequestBytes
	}
	top, err := decodeObject(body, "request")
	if err != nil {
		return body, false, nil
	}
	rawMessages, ok := top.get("messages")
	if !ok || firstByte(rawMessages) != '[' {
		return body, false, nil
	}
	messages, err := decodeArray(rawMessages, "messages")
	if err != nil {
		return body, false, nil
	}
	changed := false
	out := make([]json.RawMessage, 0, len(messages)+1)
	var pending []json.RawMessage
	flush := func() {
		if len(pending) == 0 {
			return
		}
		user := obj().set("role", "user").set("content", pending)
		raw, err := marshal(user)
		if err == nil {
			out = append(out, raw)
		}
		pending = nil
	}
	for _, rawMessage := range messages {
		message, err := decodeObject(rawMessage, "message")
		if err != nil {
			return body, false, nil
		}
		role, err := message.str("role", "message role")
		if err != nil {
			return body, false, nil
		}
		if role != "tool" {
			// The preceding tool-result run is complete: one synthesized user
			// message carries every image of the whole batch.
			flush()
			out = append(out, rawMessage)
			continue
		}
		content := message["content"]
		if firstByte(content) != '[' {
			out = append(out, rawMessage)
			continue
		}
		parts, err := decodeArray(content, "tool content")
		if err != nil {
			return body, false, nil
		}
		rest := make([]json.RawMessage, 0, len(parts))
		var images []json.RawMessage
		for _, rawPart := range parts {
			part, err := decodeObject(rawPart, "content part")
			if err != nil {
				return body, false, nil
			}
			kind, err := part.str("type", "content part type")
			if err != nil {
				return body, false, nil
			}
			if kind == "image_url" {
				images = append(images, rawPart)
				continue
			}
			rest = append(rest, rawPart)
		}
		if len(images) == 0 {
			out = append(out, rawMessage)
			continue
		}
		changed = true
		pending = append(pending, images...)
		if len(rest) == 0 {
			note := obj().set("type", "text").set("text", "Images from this tool result follow.")
			rawNote, err := marshal(note)
			if err != nil {
				return body, false, nil
			}
			rest = append(rest, rawNote)
		}
		rawContent, err := marshal(rest)
		if err != nil {
			return body, false, nil
		}
		message["content"] = rawContent
		rawMessage, err = marshal(message)
		if err != nil {
			return body, false, nil
		}
		out = append(out, rawMessage)
	}
	appended := len(pending) > 0
	flush()
	if !changed {
		return body, false, nil
	}
	rawOut, err := marshal(out)
	if err != nil {
		return body, false, nil
	}
	top["messages"] = rawOut
	normalized, err := marshal(top)
	if err != nil {
		return body, false, nil
	}
	if int64(len(normalized)) > limit {
		return nil, false, errorf(CodeTooLarge, "request exceeds the size limit")
	}
	return normalized, appended, nil
}
