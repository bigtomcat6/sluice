package protocol

import "encoding/json"

// ValidateMediaTarget checks only media representability, not tool, sampling or
// other request semantics. Audit the whole source before projecting so invalid
// media positions and provider resources cannot disappear from the check.
func ValidateMediaTarget(from, to ID, body []byte) error {
	return ValidateMediaTargetWithin(from, to, body, 0)
}

// ValidateMediaTargetWithin applies the admitted limit to the projection and conversion.
func ValidateMediaTargetWithin(from, to ID, body []byte, limit int64) error {
	summary, err := InspectRequestMediaWithin(from, body, limit)
	if err != nil {
		return err
	}
	count := summary.Images + summary.Documents + summary.Audio + summary.Video
	if count == 0 {
		return nil
	}
	top, err := decodeObject(body, "request")
	if err != nil {
		return err
	}
	turnKey, contentKey := "messages", "content"
	switch from {
	case OpenAIResponses:
		turnKey = "input"
	case Gemini:
		turnKey, contentKey = "contents", "parts"
	}
	turns, err := decodeArray(top[turnKey], turnKey)
	if err != nil {
		return err
	}
	var media []json.RawMessage
	for _, rawTurn := range turns {
		turn, err := decodeObject(rawTurn, "turn")
		if err != nil {
			return err
		}
		if from == OpenAIResponses {
			kind, err := turn.str("type", "input item type")
			if err != nil {
				return err
			}
			if kind != "message" && kind != "" {
				continue
			}
		}
		role, err := turn.str("role", "turn role")
		if err != nil {
			return err
		}
		if role != "user" && !(from == Gemini && role == "") {
			continue
		}
		content := turn[contentKey]
		if firstByte(content) != '[' {
			continue
		}
		parts, err := decodeArray(content, contentKey)
		if err != nil {
			return err
		}
		for _, rawPart := range parts {
			part, err := decodeObject(rawPart, "content part")
			if err != nil {
				return err
			}
			var kind string
			if from != Gemini {
				kind, err = part.str("type", "content part type")
				if err != nil {
					return err
				}
			}
			keep := false
			switch from {
			case OpenAIChat:
				keep = kind == "image_url" || kind == "file" || kind == "input_audio"
			case OpenAIResponses:
				keep = kind == "input_image" || kind == "input_file"
			case AnthropicMessages:
				keep = kind == "image" || kind == "document"
			case Gemini:
				keep = part.has("inlineData")
			}
			if keep {
				// Keep the complete native media part, including every metadata field.
				media = append(media, rawPart)
			}
		}
	}
	if len(media) != count {
		return unsupportedf("media source cannot be projected")
	}
	projected := obj()
	if from == Gemini {
		projected.set("contents", []any{obj().set("role", "user").set("parts", media)})
	} else {
		projected.set("model", "media")
		if from == AnthropicMessages {
			projected.set("max_tokens", 1)
		}
		projected.set(turnKey, []any{obj().set("role", "user").set("content", media)})
	}
	raw, err := marshal(projected)
	if err != nil {
		return err
	}
	converted, err := ConvertRequestWithin(from, to, raw, RequestOptions{Model: "media", DefaultMaxTokens: 1, Strict: true}, limit)
	if err != nil {
		return err
	}
	_, err = InspectRequestMediaWithin(to, converted.Body, limit)
	return err
}
