package protocol

import (
	"encoding/json"
	"strings"
)

// NormalizeSelectedChatMediaWithin rewrites audited inline user media on the
// assembled Chat body. If no part changes, the original bytes are returned.
func NormalizeSelectedChatMediaWithin(body []byte, top map[string]json.RawMessage, media MediaSummary, limit int64) ([]byte, error) {
	if media.Images == 0 && media.Documents == 0 {
		return body, nil
	}
	messages, err := decodeArray(top["messages"], "messages")
	if err != nil {
		return nil, err
	}
	changed := false
	for i, raw := range messages {
		message, err := decodeObject(raw, "message")
		if err != nil {
			return nil, err
		}
		role, err := message.str("role", "message role")
		if err != nil {
			return nil, err
		}
		if role != "user" || firstByte(message["content"]) != '[' {
			continue
		}
		parts, err := decodeArray(message["content"], "message content")
		if err != nil {
			return nil, err
		}
		partsChanged := false
		for j, rawPart := range parts {
			part, err := decodeObject(rawPart, "content part")
			if err != nil {
				return nil, err
			}
			replacement, err := normalizeChatUserMedia(part)
			if err != nil {
				return nil, err
			}
			if replacement != nil {
				parts[j], partsChanged = replacement, true
			}
		}
		if partsChanged {
			message["content"], err = marshal(parts)
			if err != nil {
				return nil, err
			}
			messages[i], err = marshal(message)
			if err != nil {
				return nil, err
			}
			changed = true
		}
	}
	if !changed {
		return body, nil
	}
	top["messages"], err = marshal(messages)
	if err != nil {
		return nil, err
	}
	out, err := marshal(top)
	if err != nil {
		return nil, err
	}
	if err := CheckDocumentWithin(out, limit); err != nil {
		return nil, err
	}
	return out, nil
}

func normalizeChatUserMedia(part object) (json.RawMessage, error) {
	kind, err := part.str("type", "content part type")
	if err != nil {
		return nil, err
	}
	var source object
	switch kind {
	case "file":
		file, ref, doc, err := chatDocumentInput(part)
		if err != nil {
			return nil, err
		}
		if doc.MediaType == documentText {
			delete(part, "file")
			part["type"] = json.RawMessage(`"text"`)
			part["text"], err = json.Marshal(chatTextDocumentText(&doc))
			if err != nil {
				return nil, err
			}
			return marshal(part)
		}
		inline := strings.HasPrefix(ref, "data:")
		if inline && doc.Filename != "" {
			return nil, nil
		}
		if !inline {
			file["file_data"], err = json.Marshal("data:" + documentPDF + ";base64," + doc.Data)
			if err != nil {
				return nil, err
			}
		}
		if doc.Filename == "" {
			file["filename"], err = json.Marshal(chatPDFFilename(&doc))
			if err != nil {
				return nil, err
			}
		}
		source = file
	case "image_url":
		image, ref, p, err := chatImageInput(part)
		if err != nil {
			return nil, err
		}
		if p.URL != "" || strings.HasPrefix(ref, "data:"+p.MediaType+";base64,") {
			return nil, nil
		}
		image["url"], err = json.Marshal(chatImageWireURL(p))
		if err != nil {
			return nil, err
		}
		source = image
	default:
		return nil, nil
	}
	part[kind], err = marshal(source)
	if err != nil {
		return nil, err
	}
	return marshal(part)
}
