package protocol

func (anthropicCodec) newStreamDecoder(l *losses) streamDecoder {
	return &anthropicStreamDecoder{losses: l, open: -1}
}

// anthropicStreamDecoder follows the Messages event state machine: one
// message_start, contiguous content blocks opened and closed one at a time,
// message_delta with the stop reason, then message_stop.
type anthropicStreamDecoder struct {
	losses    *losses
	started   bool
	open      int
	nextIndex int
	blockKind string
	toolIndex int
	nextTool  int
	finished  bool
	usage     Usage
}

func (d *anthropicStreamDecoder) decode(f frame) ([]Event, bool, error) {
	if err := checkDocument(f.data, maxFrameBytes); err != nil {
		return nil, false, errorf(CodeStreamProtocol, "stream event is not strict JSON")
	}
	ev, err := decodeObject(f.data, "stream event")
	if err != nil {
		return nil, false, err
	}
	kind, err := ev.requiredStr("type", "stream event type")
	if err != nil {
		return nil, false, err
	}
	if f.event != "" && f.event != kind {
		return nil, false, errorf(CodeStreamProtocol, "event name does not match its data type")
	}
	if kind == "ping" {
		return nil, false, nil
	}
	if kind == "error" {
		return nil, false, errorf(CodeUpstreamFailed, "upstream reported a stream error")
	}
	if !d.started {
		if kind != "message_start" {
			return nil, false, errorf(CodeStreamProtocol, "stream did not begin with message_start")
		}
		return d.start(ev, f.data)
	}
	switch kind {
	case "content_block_start":
		return d.blockStart(ev)
	case "content_block_delta":
		return d.blockDelta(ev)
	case "content_block_stop":
		return d.blockStop(ev)
	case "message_delta":
		return d.messageDelta(ev, f.data)
	case "message_stop":
		if err := anthropicAllow(ev, "type"); err != nil {
			return nil, false, err
		}
		if d.open != -1 || !d.finished {
			return nil, false, errorf(CodeStreamTruncated, "message_stop arrived before a stop reason")
		}
		return nil, true, nil
	}
	return nil, false, unsupportedf("stream event type is not supported")
}

func anthropicAllow(ev object, allowed ...string) error {
	if len(restOf(ev, allowed...)) > 0 {
		return unsupportedf("stream event contains an unsupported field")
	}
	return nil
}

func (d *anthropicStreamDecoder) start(ev object, raw []byte) ([]Event, bool, error) {
	if err := anthropicAllow(ev, "type", "message"); err != nil {
		return nil, false, err
	}
	rawMessage, ok := ev.get("message")
	if !ok {
		return nil, false, invalidf("message_start message is required")
	}
	message, err := decodeObject(rawMessage, "message_start message")
	if err != nil {
		return nil, false, err
	}
	if len(restOf(message, "id", "type", "role", "model", "content", "stop_reason", "stop_sequence", "usage")) > 0 {
		return nil, false, unsupportedf("message_start contains an unsupported field")
	}
	id, err := message.str("id", "message id")
	if err != nil {
		return nil, false, err
	}
	model, err := message.str("model", "message model")
	if err != nil {
		return nil, false, err
	}
	d.started = true
	events := []Event{{Kind: EventStart, ID: id, Model: model}}
	if more, err := d.usageEvent(raw); err != nil {
		return nil, false, err
	} else if more != nil {
		events = append(events, *more)
	}
	return events, false, nil
}

func (d *anthropicStreamDecoder) usageEvent(raw []byte) (*Event, error) {
	observation := ReadUsage(AnthropicMessages, raw)
	if observation.Invalid {
		d.losses.note(LossInvalidUsage)
		return nil, nil
	}
	if !observation.Usage.Known() {
		return nil, nil
	}
	d.usage = d.usage.merge(observation.Usage)
	return &Event{Kind: EventUsage, Usage: observation.Usage}, nil
}

func (d *anthropicStreamDecoder) blockIndex(ev object) (int, error) {
	index, err := ev.optInt("index", "content block index")
	if err != nil {
		return 0, err
	}
	if index == nil || *index < 0 {
		return 0, errorf(CodeStreamProtocol, "content block event has no valid index")
	}
	return int(*index), nil
}

func (d *anthropicStreamDecoder) blockStart(ev object) ([]Event, bool, error) {
	if err := anthropicAllow(ev, "type", "index", "content_block"); err != nil {
		return nil, false, err
	}
	if d.finished {
		return nil, false, errorf(CodeStreamProtocol, "content followed message_delta")
	}
	index, err := d.blockIndex(ev)
	if err != nil {
		return nil, false, err
	}
	if d.open != -1 || index != d.nextIndex {
		return nil, false, errorf(CodeStreamProtocol, "content block opened out of order")
	}
	raw, ok := ev.get("content_block")
	if !ok {
		return nil, false, invalidf("content_block_start content_block is required")
	}
	block, err := decodeObject(raw, "content block")
	if err != nil {
		return nil, false, err
	}
	kind, err := block.requiredStr("type", "content block type")
	if err != nil {
		return nil, false, err
	}
	d.open, d.blockKind = index, kind
	switch kind {
	case "text":
		if err := anthropicAllow(block, "type", "text"); err != nil {
			return nil, false, err
		}
		text, err := block.str("text", "text block")
		if err != nil {
			return nil, false, err
		}
		if text == "" {
			return nil, false, nil
		}
		return []Event{{Kind: EventText, ItemIndex: index, Text: text}}, false, nil
	case "thinking":
		if err := anthropicAllow(block, "type", "thinking", "signature"); err != nil {
			return nil, false, err
		}
		text, err := block.str("thinking", "thinking block")
		if err != nil {
			return nil, false, err
		}
		signature, err := block.str("signature", "thinking signature")
		if err != nil {
			return nil, false, err
		}
		var events []Event
		if text != "" {
			events = append(events, Event{Kind: EventThinking, ItemIndex: index, Text: text})
		}
		if signature != "" {
			events = append(events, Event{Kind: EventSignature, ItemIndex: index, Signature: signature, Origin: AnthropicMessages})
		}
		return events, false, nil
	case "redacted_thinking":
		if err := anthropicAllow(block, "type", "data"); err != nil {
			return nil, false, err
		}
		data, err := block.requiredStr("data", "redacted_thinking data")
		if err != nil {
			return nil, false, err
		}
		return []Event{{Kind: EventOpaque, ItemIndex: index, Text: data, Origin: AnthropicMessages}}, false, nil
	case "tool_use":
		if err := anthropicAllow(block, "type", "id", "name", "input"); err != nil {
			return nil, false, err
		}
		id, err := block.requiredStr("id", "tool_use id")
		if err != nil {
			return nil, false, err
		}
		name, err := block.requiredStr("name", "tool_use name")
		if err != nil {
			return nil, false, err
		}
		if rawInput, ok := block.get("input"); ok {
			input, err := decodeObject(rawInput, "tool_use input")
			if err != nil {
				return nil, false, err
			}
			if len(input) > 0 {
				return nil, false, unsupportedf("tool_use started with complete input")
			}
		}
		d.toolIndex = d.nextTool
		d.nextTool++
		return []Event{{Kind: EventToolStart, ItemIndex: index, Index: d.toolIndex, ID: id, Name: name}}, false, nil
	}
	return nil, false, unsupportedf("content block type is not supported")
}

func (d *anthropicStreamDecoder) blockDelta(ev object) ([]Event, bool, error) {
	if err := anthropicAllow(ev, "type", "index", "delta"); err != nil {
		return nil, false, err
	}
	index, err := d.blockIndex(ev)
	if err != nil {
		return nil, false, err
	}
	if index != d.open {
		return nil, false, errorf(CodeStreamProtocol, "delta for a block that is not open")
	}
	raw, ok := ev.get("delta")
	if !ok {
		return nil, false, invalidf("content_block_delta delta is required")
	}
	delta, err := decodeObject(raw, "content block delta")
	if err != nil {
		return nil, false, err
	}
	kind, err := delta.requiredStr("type", "delta type")
	if err != nil {
		return nil, false, err
	}
	switch kind {
	case "text_delta":
		if d.blockKind != "text" {
			return nil, false, errorf(CodeStreamProtocol, "delta type does not match its block")
		}
		if err := anthropicAllow(delta, "type", "text"); err != nil {
			return nil, false, err
		}
		text, err := delta.str("text", "text delta")
		if err != nil || text == "" {
			return nil, false, err
		}
		return []Event{{Kind: EventText, ItemIndex: index, Text: text}}, false, nil
	case "thinking_delta":
		if d.blockKind != "thinking" {
			return nil, false, errorf(CodeStreamProtocol, "delta type does not match its block")
		}
		if err := anthropicAllow(delta, "type", "thinking"); err != nil {
			return nil, false, err
		}
		text, err := delta.str("thinking", "thinking delta")
		if err != nil || text == "" {
			return nil, false, err
		}
		return []Event{{Kind: EventThinking, ItemIndex: index, Text: text}}, false, nil
	case "signature_delta":
		if d.blockKind != "thinking" {
			return nil, false, errorf(CodeStreamProtocol, "delta type does not match its block")
		}
		if err := anthropicAllow(delta, "type", "signature"); err != nil {
			return nil, false, err
		}
		signature, err := delta.requiredStr("signature", "signature delta")
		if err != nil {
			return nil, false, err
		}
		return []Event{{Kind: EventSignature, ItemIndex: index, Signature: signature, Origin: AnthropicMessages}}, false, nil
	case "input_json_delta":
		if d.blockKind != "tool_use" {
			return nil, false, errorf(CodeStreamProtocol, "delta type does not match its block")
		}
		if err := anthropicAllow(delta, "type", "partial_json"); err != nil {
			return nil, false, err
		}
		partial, err := delta.str("partial_json", "input_json_delta")
		if err != nil || partial == "" {
			return nil, false, err
		}
		return []Event{{Kind: EventToolArgs, ItemIndex: index, Index: d.toolIndex, Text: partial}}, false, nil
	case "citations_delta":
		return nil, false, unsupportedf("response citations cannot be converted")
	}
	return nil, false, errorf(CodeStreamProtocol, "delta type does not match its block")
}

func (d *anthropicStreamDecoder) blockStop(ev object) ([]Event, bool, error) {
	if err := anthropicAllow(ev, "type", "index"); err != nil {
		return nil, false, err
	}
	index, err := d.blockIndex(ev)
	if err != nil {
		return nil, false, err
	}
	if index != d.open {
		return nil, false, errorf(CodeStreamProtocol, "content block closed out of order")
	}
	d.open = -1
	d.nextIndex++
	return nil, false, nil
}

func (d *anthropicStreamDecoder) messageDelta(ev object, raw []byte) ([]Event, bool, error) {
	if err := anthropicAllow(ev, "type", "delta", "usage"); err != nil {
		return nil, false, err
	}
	if d.open != -1 {
		return nil, false, errorf(CodeStreamProtocol, "message_delta arrived inside a content block")
	}
	var events []Event
	if rawDelta, ok := ev.get("delta"); ok {
		delta, err := decodeObject(rawDelta, "message_delta delta")
		if err != nil {
			return nil, false, err
		}
		if err := anthropicAllow(delta, "stop_reason", "stop_sequence"); err != nil {
			return nil, false, err
		}
		reason, err := delta.str("stop_reason", "stop_reason")
		if err != nil {
			return nil, false, err
		}
		stopSeq, err := delta.str("stop_sequence", "stop_sequence")
		if err != nil {
			return nil, false, err
		}
		if reason != "" {
			if d.finished {
				return nil, false, errorf(CodeStreamProtocol, "stop reason repeated")
			}
			finish, err := anthropicFinish(reason)
			if err != nil {
				return nil, false, err
			}
			d.finished = true
			events = append(events, Event{Kind: EventFinish, Finish: finish, StopSequence: stopSeq})
		}
	}
	if usage, err := d.usageEvent(raw); err != nil {
		return nil, false, err
	} else if usage != nil {
		events = append([]Event{*usage}, events...)
	}
	return events, false, nil
}

func (d *anthropicStreamDecoder) eof() ([]Event, error) {
	return nil, errorf(CodeStreamTruncated, "stream ended before message_stop")
}

func (anthropicCodec) newStreamEncoder(l *losses) streamEncoder {
	return &anthropicStreamEncoder{losses: l, openTool: -1}
}

const anthropicImageNotice = "An image was generated, but this interface cannot return it."

// anthropicStreamEncoder writes the Messages event sequence.
type anthropicStreamEncoder struct {
	out      outbuf
	losses   *losses
	started  bool
	index    int
	open     string
	openTool int
	signed   bool
	usage    Usage
	finish   Finish
	stopSeq  string
	// imageNotice emits the fixed image text once per response. A notice that
	// arrives while a tool block is open waits for that block to close so the
	// trailing tool arguments stay on their own block.
	imageNotice        bool
	pendingImageNotice bool
}

func (e *anthropicStreamEncoder) event(kind string, o *ordered) error {
	return e.out.sse(kind, obj().set("type", kind).merge(o))
}

func (e *anthropicStreamEncoder) startBlock(kind string, block *ordered) error {
	if err := e.closeBlock(); err != nil {
		return err
	}
	e.open = kind
	return e.event("content_block_start", obj().set("index", e.index).set("content_block", block))
}

func (e *anthropicStreamEncoder) closeBlock() error {
	if e.open == "" {
		return nil
	}
	if err := e.event("content_block_stop", obj().set("index", e.index)); err != nil {
		return err
	}
	e.open, e.openTool, e.signed = "", -1, false
	e.index++
	return nil
}

func (e *anthropicStreamEncoder) delta(delta *ordered) error {
	return e.event("content_block_delta", obj().set("index", e.index).set("delta", delta))
}

// emitImageNotice writes one complete text block for the image notice. It is
// deferred while a tool block is open so a later input_json_delta still reaches
// that tool block.
func (e *anthropicStreamEncoder) emitImageNotice() error {
	if err := e.startBlock("text", obj().set("type", "text").set("text", "")); err != nil {
		return err
	}
	if err := e.delta(obj().set("type", "text_delta").set("text", anthropicImageNotice)); err != nil {
		return err
	}
	return e.closeBlock()
}

func (e *anthropicStreamEncoder) encode(ev Event) error {
	switch ev.Kind {
	case EventStart:
		if e.started {
			return errorf(CodeStreamProtocol, "message_start repeated")
		}
		e.started = true
		id := newID("msg_")
		return e.event("message_start", obj().set("message", obj().set("id", id).set("type", "message").
			set("role", "assistant").set("model", ev.Model).set("content", []any{}).
			set("stop_reason", nil).set("stop_sequence", nil).set("usage", anthropicUsage(ev.Usage))))
	}
	if !e.started {
		return errorf(CodeStreamProtocol, "stream did not begin with a start event")
	}
	switch ev.Kind {
	case EventText:
		if e.open != "text" {
			if err := e.startBlock("text", obj().set("type", "text").set("text", "")); err != nil {
				return err
			}
		}
		return e.delta(obj().set("type", "text_delta").set("text", ev.Text))
	case EventThinking:
		if e.open != "thinking" || e.signed {
			if err := e.startBlock("thinking", obj().set("type", "thinking").set("thinking", "").set("signature", "")); err != nil {
				return err
			}
		}
		return e.delta(obj().set("type", "thinking_delta").set("thinking", ev.Text))
	case EventSignature:
		if ev.Origin != AnthropicMessages {
			return unsupportedf("thinking signatures cannot be converted")
		}
		if e.open != "thinking" {
			if err := e.startBlock("thinking", obj().set("type", "thinking").set("thinking", "").set("signature", "")); err != nil {
				return err
			}
		}
		e.signed = true
		return e.delta(obj().set("type", "signature_delta").set("signature", ev.Signature))
	case EventOpaque:
		if ev.Origin != AnthropicMessages {
			return unsupportedf("sealed reasoning cannot be converted")
		}
		if err := e.startBlock("redacted_thinking", obj().set("type", "redacted_thinking").set("data", ev.Text)); err != nil {
			return err
		}
		return e.closeBlock()
	case EventImage:
		if e.imageNotice {
			return nil
		}
		e.imageNotice = true
		if e.open == "tool_use" {
			e.pendingImageNotice = true
			return nil
		}
		return e.emitImageNotice()
	case EventToolStart:
		if err := e.startBlock("tool_use", obj().set("type", "tool_use").set("id", anthropicToolID(toolCallID(ev.ID))).
			set("name", ev.Name).set("input", obj())); err != nil {
			return err
		}
		e.openTool = ev.Index
	case EventToolArgs:
		if e.open != "tool_use" || e.openTool != ev.Index {
			return errorf(CodeStreamProtocol, "tool arguments interleave between calls")
		}
		return e.delta(obj().set("type", "input_json_delta").set("partial_json", ev.Text))
	case EventUsage:
		e.usage = e.usage.merge(ev.Usage)
	case EventFinish:
		e.finish, e.stopSeq = ev.Finish, ev.StopSequence
	case EventPhase:
		return nil
	default:
		return errorf(CodeStreamProtocol, "stream event is not recognized")
	}
	return nil
}

func (e *anthropicStreamEncoder) end() error {
	if !e.started {
		return errorf(CodeStreamTruncated, "stream ended before message_start")
	}
	if err := e.closeBlock(); err != nil {
		return err
	}
	if e.pendingImageNotice {
		e.pendingImageNotice = false
		if err := e.emitImageNotice(); err != nil {
			return err
		}
	}
	if e.finish == "" {
		return errorf(CodeStreamTruncated, "stream ended without a stop reason")
	}
	var stopSeq any
	if e.stopSeq != "" {
		stopSeq = e.stopSeq
	}
	if err := e.event("message_delta", obj().
		set("delta", obj().set("stop_reason", anthropicStopReason(e.finish, e.stopSeq)).set("stop_sequence", stopSeq)).
		set("usage", anthropicUsage(e.usage))); err != nil {
		return err
	}
	return e.event("message_stop", obj())
}

func (e *anthropicStreamEncoder) fail(info ErrorInfo) {
	_ = e.event("error", obj().set("error", obj().set("type", "api_error").set("message", info.Message)))
}

func (e *anthropicStreamEncoder) take() []byte { return e.out.take() }
