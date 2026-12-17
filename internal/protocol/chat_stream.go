package protocol

import (
	"bytes"
	"encoding/json"
	"strings"
)

func (chatCodec) newStreamDecoder(l *losses) streamDecoder {
	return &chatStreamDecoder{losses: l, tools: map[int]chatToolSlot{}}
}

type chatToolSlot struct {
	index int
	id    string
}

// chatStreamDecoder reads chat.completion.chunk frames up to data: [DONE].
type chatStreamDecoder struct {
	losses   *losses
	started  bool
	finished bool
	done     bool
	refusal  bool
	tools    map[int]chatToolSlot
	next     int
	// allowImages admits Chat's assistant output-image extension only for the
	// Chat-to-Responses and Chat-to-Messages directed pairs.
	allowImages bool
}

func (d *chatStreamDecoder) decode(f frame) ([]Event, bool, error) {
	if d.done {
		return nil, false, errorf(CodeStreamProtocol, "upstream sent data after its terminal")
	}
	if f.event != "" {
		return nil, false, errorf(CodeStreamProtocol, "unexpected stream event name")
	}
	data := f.data
	trimmed := bytes.Trim(data, " \t\r\n")
	if len(trimmed) == 0 {
		return nil, false, nil
	}
	if string(trimmed) == "[DONE]" {
		if !d.finished {
			return nil, false, errorf(CodeStreamTruncated, "stream ended without a finish reason")
		}
		d.done = true
		return nil, true, nil
	}
	if err := checkDocument(data, maxFrameBytes); err != nil {
		return nil, false, errorf(CodeStreamProtocol, "stream chunk is not strict JSON")
	}
	if normalized, changed, nerr := normalizeChatContentParts(data, true, "", false, d.allowImages); nerr != nil {
		return nil, false, nerr
	} else if changed {
		data = normalized
		if err := checkDocument(data, maxFrameBytes); err != nil {
			return nil, false, errorf(CodeStreamProtocol, "normalized stream chunk exceeds its limit")
		}
	}
	chunk, err := decodeObject(data, "stream chunk")
	if err != nil {
		return nil, false, err
	}
	if _, failed := chunk.get("error"); failed {
		return nil, false, errorf(CodeUpstreamFailed, "upstream reported a stream error")
	}
	if len(restOf(chunk, "id", "object", "created", "model", "choices", "usage", "system_fingerprint", "service_tier", "obfuscation")) > 0 {
		return nil, false, unsupportedf("stream chunk contains an unsupported field")
	}
	var events []Event
	if !d.started {
		id, err := chunk.str("id", "chunk id")
		if err != nil {
			return nil, false, err
		}
		model, err := chunk.str("model", "chunk model")
		if err != nil {
			return nil, false, err
		}
		events = append(events, Event{Kind: EventStart, ID: id, Model: model})
		d.started = true
	}
	if raw, ok := chunk.get("choices"); ok {
		choices, err := decodeArray(raw, "choices")
		if err != nil {
			return nil, false, err
		}
		if len(choices) > 1 {
			return nil, false, unsupportedf("only a single choice can be converted")
		}
		if len(choices) == 1 {
			more, err := d.choice(choices[0])
			if err != nil {
				return nil, false, err
			}
			events = append(events, more...)
		}
	}
	if _, ok := chunk.get("usage"); ok {
		observation := ReadUsage(OpenAIChat, data)
		if observation.Invalid {
			d.losses.note(LossInvalidUsage)
		} else if observation.Usage.Known() {
			events = append(events, Event{Kind: EventUsage, Usage: observation.Usage})
		}
	}
	return events, false, nil
}

func (d *chatStreamDecoder) choice(raw json.RawMessage) ([]Event, error) {
	choice, err := decodeObject(raw, "choice")
	if err != nil {
		return nil, err
	}
	if len(restOf(choice, "index", "delta", "finish_reason", "logprobs")) > 0 {
		return nil, unsupportedf("choice contains an unsupported field")
	}
	if index, err := choice.optInt("index", "choice index"); err != nil {
		return nil, err
	} else if index != nil && *index < 0 {
		return nil, invalidf("choice index must not be negative")
	}
	var events []Event
	if rawDelta, ok := choice.get("delta"); ok {
		delta, err := decodeObject(rawDelta, "delta")
		if err != nil {
			return nil, err
		}
		if d.finished && !emptyDelta(delta) {
			return nil, errorf(CodeStreamProtocol, "content followed the finish reason")
		}
		rawImages, hasImages := delta["images"]
		if (hasImages && !d.allowImages) || len(restOf(delta, "role", "content", "reasoning_content", "reasoning", "refusal", "tool_calls", "images")) > 0 {
			return nil, unsupportedf("delta contains an unsupported field")
		}
		if role, err := delta.str("role", "delta role"); err != nil {
			return nil, err
		} else if role != "" && role != "assistant" {
			return nil, unsupportedf("delta role is not recognized")
		}
		reasoningContent, hasReasoningContent := delta.get("reasoning_content")
		reasoning, hasReasoning := delta.get("reasoning")
		if hasReasoningContent && hasReasoning {
			return nil, unsupportedf("delta carries two reasoning fields")
		}
		if hasReasoningContent || hasReasoning {
			rawReasoning := reasoningContent
			if hasReasoning {
				rawReasoning = reasoning
			}
			text, err := decodeString(rawReasoning, "delta reasoning")
			if err != nil {
				return nil, err
			}
			if text != "" {
				events = append(events, Event{Kind: EventThinking, Text: text, ItemIndex: 0})
			}
		}
		if rawContent, ok := delta.get("content"); ok && firstByte(rawContent) == '[' {
			if !d.allowImages {
				return nil, invalidf("delta content must be a string")
			}
			more, err := d.contentParts(rawContent)
			if err != nil {
				return nil, err
			}
			events = append(events, more...)
		} else {
			text, err := delta.str("content", "delta content")
			if err != nil {
				return nil, err
			}
			if text != "" {
				events = append(events, Event{Kind: EventText, Text: text, ItemIndex: 0})
			}
		}
		refusal, err := delta.str("refusal", "delta refusal")
		if err != nil {
			return nil, err
		}
		if refusal != "" {
			d.refusal = true
			events = append(events, Event{Kind: EventText, Text: refusal, ItemIndex: 0})
		}
		if hasImages {
			more, err := d.imageParts(rawImages)
			if err != nil {
				return nil, err
			}
			events = append(events, more...)
		}
		if rawCalls, ok := delta.get("tool_calls"); ok {
			more, err := d.toolCalls(rawCalls)
			if err != nil {
				return nil, err
			}
			events = append(events, more...)
		}
	}
	reason, err := choice.str("finish_reason", "finish_reason")
	if err != nil {
		return nil, err
	}
	if reason != "" {
		if d.finished {
			return nil, errorf(CodeStreamProtocol, "finish reason repeated")
		}
		finish, err := chatFinish(reason)
		if err != nil {
			return nil, err
		}
		if d.refusal && finish == FinishStop {
			finish = FinishRefusal
		}
		d.finished = true
		events = append(events, Event{Kind: EventFinish, Finish: finish})
	}
	return events, nil
}

// contentParts reads one image-aware Chat content array. Only text, thinking
// and image parts are recognized; a text part keeps the same empty-annotation
// allowance the normalizer already grants.
func (d *chatStreamDecoder) contentParts(raw json.RawMessage) ([]Event, error) {
	items, err := decodeArray(raw, "delta content")
	if err != nil {
		return nil, err
	}
	var events []Event
	for _, rawItem := range items {
		item, err := decodeObject(rawItem, "content part")
		if err != nil {
			return nil, err
		}
		kind, err := item.requiredStr("type", "content part type")
		if err != nil {
			return nil, err
		}
		switch kind {
		case "text":
			if len(restOf(item, "type", "text", "annotations")) > 0 {
				return nil, unsupportedf("content part contains an unsupported field")
			}
			if rawAnnotations, ok := item.get("annotations"); ok && !emptyOrNullArray(rawAnnotations) {
				return nil, unsupportedf("content citations cannot be converted")
			}
			text, err := item.requiredStr("text", "text part")
			if err != nil {
				return nil, err
			}
			if text != "" {
				events = append(events, Event{Kind: EventText, Text: text, ItemIndex: 0})
			}
		case "thinking":
			if len(restOf(item, "type", "thinking", "closed", "signature")) > 0 {
				return nil, unsupportedf("content part contains an unsupported field")
			}
			if raw, ok := item["closed"]; ok && !isNull(raw) {
				if _, err := decodeBool(raw, "thinking part closed"); err != nil {
					return nil, err
				}
			}
			if raw, ok := item["signature"]; ok && !isNull(raw) {
				if _, err := decodeString(raw, "thinking part signature"); err != nil {
					return nil, err
				}
			}
			rawThinking, ok := item.get("thinking")
			if !ok {
				return nil, invalidf("thinking part is required")
			}
			text, err := decodeChatThinkingPart(rawThinking)
			if err != nil {
				return nil, err
			}
			if text != "" {
				events = append(events, Event{Kind: EventThinking, Text: text, ItemIndex: 0})
			}
		case "image_url":
			event, err := decodeChatStreamImage(rawItem)
			if err != nil {
				return nil, err
			}
			events = append(events, event)
		default:
			return nil, unsupportedf("content part type is not supported")
		}
	}
	return events, nil
}

// imageParts reads Chat's delta.images extension. A field that carries no
// admitted image keeps the strict decoder's previous rejection.
func (d *chatStreamDecoder) imageParts(raw json.RawMessage) ([]Event, error) {
	items, err := decodeArray(raw, "images")
	if err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return nil, unsupportedf("delta contains an unsupported field")
	}
	var events []Event
	for _, rawItem := range items {
		event, err := decodeChatStreamImage(rawItem)
		if err != nil {
			return nil, err
		}
		events = append(events, event)
	}
	return events, nil
}

// decodeChatStreamImage reads one image_url output element. Only inline data
// URLs and HTTPS references become events; unsupported sources remain errors.
func decodeChatStreamImage(raw json.RawMessage) (Event, error) {
	item, err := decodeObject(raw, "image")
	if err != nil {
		return Event{}, err
	}
	if len(restOf(item, "type", "image_url", "index")) > 0 {
		return Event{}, unsupportedf("image contains an unsupported field")
	}
	if index, err := item.optInt("index", "image index"); err != nil {
		return Event{}, err
	} else if index != nil && *index < 0 {
		return Event{}, invalidf("image index must not be negative")
	}
	kind, err := item.str("type", "image type")
	if err != nil {
		return Event{}, err
	}
	if kind != "" && kind != "image_url" {
		return Event{}, unsupportedf("image part type is not supported")
	}
	rawImage, ok := item.get("image_url")
	if !ok {
		return Event{}, invalidf("image_url is required")
	}
	var url, detail string
	if firstByte(rawImage) == '"' {
		if url, err = decodeString(rawImage, "image_url"); err != nil {
			return Event{}, err
		}
	} else {
		image, err := decodeObject(rawImage, "image_url")
		if err != nil {
			return Event{}, err
		}
		if len(restOf(image, "url", "detail")) > 0 {
			return Event{}, unsupportedf("image_url contains an unsupported field")
		}
		rawURL, ok := image.get("url")
		if !ok {
			return Event{}, invalidf("image_url url is required")
		}
		if url, err = decodeString(rawURL, "image_url url"); err != nil {
			return Event{}, err
		}
		if detail, err = decodeChatImageDetail(image); err != nil {
			return Event{}, err
		}
	}
	if !strings.HasPrefix(url, "data:") && !strings.HasPrefix(url, "https://") {
		return Event{}, unsupportedf("image source is not supported")
	}
	part, err := chatImageSource(url, detail)
	if err != nil {
		return Event{}, err
	}
	if err := ValidateImagePart(part); err != nil {
		return Event{}, err
	}
	return Event{
		Kind:           EventImage,
		ItemIndex:      0,
		ImageData:      part.Data,
		ImageURL:       part.URL,
		ImageMediaType: part.MediaType,
	}, nil
}

func emptyDelta(delta object) bool {
	for key, raw := range delta {
		if key == "role" {
			continue
		}
		if !isNull(raw) {
			return false
		}
	}
	return true
}

func (d *chatStreamDecoder) toolCalls(raw json.RawMessage) ([]Event, error) {
	calls, err := decodeArray(raw, "tool_calls")
	if err != nil {
		return nil, err
	}
	var events []Event
	for position, rawCall := range calls {
		call, err := decodeObject(rawCall, "tool call delta")
		if err != nil {
			return nil, err
		}
		if len(restOf(call, "index", "id", "type", "function")) > 0 {
			return nil, unsupportedf("tool call delta contains an unsupported field")
		}
		kind, err := call.str("type", "tool call type")
		if err != nil {
			return nil, err
		}
		if kind != "" && kind != "function" {
			return nil, unsupportedf("only function tool calls can be converted")
		}
		chatIndex := position
		if idx, err := call.optInt("index", "tool call index"); err != nil {
			return nil, err
		} else if idx != nil {
			if *idx < 0 {
				return nil, invalidf("tool call index must not be negative")
			}
			chatIndex = int(*idx)
		}
		id, err := call.str("id", "tool call id")
		if err != nil {
			return nil, err
		}
		var name, args string
		if rawFunction, ok := call.get("function"); ok {
			fn, err := decodeObject(rawFunction, "tool call function")
			if err != nil {
				return nil, err
			}
			if len(restOf(fn, "name", "arguments")) > 0 {
				return nil, unsupportedf("tool call function contains an unsupported field")
			}
			if name, err = fn.str("name", "tool call name"); err != nil {
				return nil, err
			}
			if args, err = fn.str("arguments", "tool call arguments"); err != nil {
				return nil, err
			}
		}
		slot, known := d.tools[chatIndex]
		// Some servers reuse one index for several complete calls; a new ID
		// at a known index is a new call.
		if !known || (id != "" && id != slot.id) {
			if name == "" {
				return nil, errorf(CodeStreamProtocol, "tool call started without a name")
			}
			if id == "" {
				id = newID("call_")
			}
			slot = chatToolSlot{index: d.next, id: id}
			d.next++
			d.tools[chatIndex] = slot
			events = append(events, Event{Kind: EventToolStart, Index: slot.index, ID: id, Name: name})
		}
		if args != "" {
			events = append(events, Event{Kind: EventToolArgs, Index: slot.index, Text: args})
		}
	}
	return events, nil
}

func (d *chatStreamDecoder) eof() ([]Event, error) {
	return nil, errorf(CodeStreamTruncated, "stream ended before [DONE]")
}

func (chatCodec) newStreamEncoder(l *losses) streamEncoder {
	return &chatStreamEncoder{losses: l}
}

// chatStreamEncoder writes chat.completion.chunk frames and data: [DONE].
type chatStreamEncoder struct {
	out     outbuf
	losses  *losses
	id      string
	model   string
	created int64
	usage   Usage
	finish  Finish
}

func (e *chatStreamEncoder) chunk(delta *ordered, finish any) error {
	return e.out.sse("", obj().set("id", e.id).set("object", "chat.completion.chunk").
		set("created", e.created).set("model", e.model).
		set("choices", []any{obj().set("index", 0).set("delta", delta).set("finish_reason", finish)}))
}

func (e *chatStreamEncoder) encode(ev Event) error {
	switch ev.Kind {
	case EventStart:
		e.id, e.model, e.created = newID("chatcmpl-"), ev.Model, now().Unix()
		return e.chunk(obj().set("role", "assistant").set("content", ""), nil)
	case EventText:
		return e.chunk(obj().set("content", ev.Text), nil)
	case EventThinking:
		return e.chunk(obj().set("reasoning_content", ev.Text), nil)
	case EventSignature, EventOpaque:
		return unsupportedf("signed or sealed content cannot be represented in Chat")
	case EventToolStart:
		return e.chunk(obj().set("tool_calls", []any{obj().set("index", ev.Index).set("id", toolCallID(ev.ID)).
			set("type", "function").set("function", obj().set("name", ev.Name).set("arguments", ""))}), nil)
	case EventToolArgs:
		return e.chunk(obj().set("tool_calls", []any{obj().set("index", ev.Index).
			set("function", obj().set("arguments", ev.Text))}), nil)
	case EventUsage:
		e.usage = e.usage.merge(ev.Usage)
	case EventFinish:
		e.finish = ev.Finish
	case EventPhase:
		return nil
	default:
		return errorf(CodeStreamProtocol, "stream event is not recognized")
	}
	return nil
}

func (e *chatStreamEncoder) end() error {
	if e.finish == "" {
		return errorf(CodeStreamTruncated, "stream ended without a finish reason")
	}
	if err := e.chunk(obj(), chatFinishReason(e.finish)); err != nil {
		return err
	}
	if e.usage.Known() {
		if err := e.out.sse("", obj().set("id", e.id).set("object", "chat.completion.chunk").
			set("created", e.created).set("model", e.model).set("choices", []any{}).
			set("usage", chatUsage(e.usage))); err != nil {
			return err
		}
	}
	e.out.b.WriteString("data: [DONE]\n\n")
	return nil
}

func (e *chatStreamEncoder) fail(info ErrorInfo) {
	e.out.b.WriteString("data: ")
	e.out.b.Write(openAIError(info))
	e.out.b.WriteString("\n\n")
}

func (e *chatStreamEncoder) take() []byte { return e.out.take() }
