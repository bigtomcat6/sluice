package protocol

import "encoding/json"

func (geminiCodec) newStreamDecoder(l *losses) streamDecoder {
	return &geminiStreamDecoder{losses: l}
}

// geminiStreamDecoder reads alt=sse GenerateContentResponse chunks. Gemini
// has no terminal frame: the stream ends at EOF after a chunk carrying a
// finish reason, and EOF before one is a truncation.
type geminiStreamDecoder struct {
	losses    *losses
	started   bool
	finished  bool
	toolSeen  bool
	nextTool  int
	nextItem  int
	nextFrame int
}

func (d *geminiStreamDecoder) decode(f frame) ([]Event, bool, error) {
	if f.event != "" {
		return nil, false, errorf(CodeStreamProtocol, "unexpected stream event name")
	}
	if err := checkDocument(f.data, maxFrameBytes); err != nil {
		return nil, false, errorf(CodeStreamProtocol, "stream chunk is not strict JSON")
	}
	chunk, err := decodeObject(f.data, "stream chunk")
	if err != nil {
		return nil, false, err
	}
	if _, failed := chunk.get("error"); failed {
		return nil, false, errorf(CodeUpstreamFailed, "upstream reported a stream error")
	}
	if len(restOf(chunk, "candidates", "promptFeedback", "usageMetadata", "modelVersion", "responseId")) > 0 {
		return nil, false, unsupportedf("stream chunk contains an unsupported field")
	}
	var events []Event
	d.nextFrame++
	if !d.started {
		id, err := chunk.str("responseId", "responseId")
		if err != nil {
			return nil, false, err
		}
		model, err := chunk.str("modelVersion", "modelVersion")
		if err != nil {
			return nil, false, err
		}
		events = append(events, Event{Kind: EventStart, ID: id, Model: model})
		d.started = true
	}
	candidate, blocked, err := geminiCandidate(chunk, d.losses)
	if err != nil {
		return nil, false, err
	}
	switch {
	case blocked:
		if d.finished {
			return nil, false, errorf(CodeStreamProtocol, "finish reason repeated")
		}
		d.finished = true
		events = append(events, Event{Kind: EventFinish, Finish: FinishContentFilter})
	case candidate != nil:
		more, err := d.candidate(candidate, len(f.data))
		if err != nil {
			return nil, false, err
		}
		events = append(events, more...)
	}
	observation := ReadUsage(Gemini, f.data)
	if observation.Invalid {
		d.losses.note(LossInvalidUsage)
	} else if observation.Usage.Known() {
		events = append(events, Event{Kind: EventUsage, Usage: observation.Usage})
	}
	// Control/empty frames carry the current input reservation too; they are
	// not new parts and must not reset restoration/signature domains.
	budget := &geminiPartBudget{held: len(f.data)}
	for _, ev := range events {
		if ev.GeminiPart != nil {
			budget = ev.GeminiPart.budget
			break
		}
	}
	context := &GeminiPart{Frame: d.nextFrame, Position: -1, budget: budget}
	for i := range events {
		if events[i].GeminiPart == nil {
			budget.held += len(events[i].ID) + len(events[i].Model)
			events[i].GeminiPart = context
		}
	}
	if budget.held > maxGeminiActivityBytes {
		return nil, false, errorf(CodeOutputTooLarge, "native frame activity exceeds the size limit")
	}
	return events, false, nil
}

func (d *geminiStreamDecoder) candidate(candidate object, inputBytes int) ([]Event, error) {
	content, err := geminiContent(candidate)
	if err != nil {
		return nil, err
	}
	var parts []json.RawMessage
	if raw, ok := content.get("parts"); ok {
		parts, err = decodeArray(raw, "parts")
		if err != nil {
			return nil, err
		}
	}
	if d.finished && len(parts) != 0 {
		return nil, errorf(CodeStreamProtocol, "content followed the finish reason")
	}
	var events []Event
	budget := &geminiPartBudget{held: inputBytes}
	for position, raw := range parts {
		p, provenance, err := decodeGeminiStreamPart(raw, d.losses)
		if err != nil {
			return nil, err
		}
		provenance.Frame, provenance.Position, provenance.More = d.nextFrame, position, position+1 < len(parts)
		provenance.budget = budget
		budget.held += len(p.Text) + len(p.Signature) + len(p.ID) + len(p.Name) + len(p.Args)
		if budget.held > maxGeminiActivityBytes {
			return nil, errorf(CodeOutputTooLarge, "native frame activity exceeds the size limit")
		}
		item := d.nextItem
		d.nextItem++
		switch p.Kind {
		case PartText, PartThinking:
			kind := EventText
			if p.Kind == PartThinking {
				kind = EventThinking
			}
			if !provenance.HasText && p.Signature != "" {
				kind = EventSignature
			}
			events = append(events, Event{Kind: kind, ItemIndex: item, Text: p.Text, Signature: p.Signature, Origin: Gemini, GeminiPart: provenance, PartEnd: true})
		case PartToolCall:
			id := p.ID
			d.toolSeen = true
			index := d.nextTool
			d.nextTool++
			events = append(events,
				Event{Kind: EventToolStart, ItemIndex: item, Index: index, ID: id, Name: p.Name, Signature: p.Signature, Origin: Gemini, GeminiPart: provenance},
				Event{Kind: EventToolArgs, ItemIndex: item, Index: index, Text: string(p.Args), Origin: Gemini, GeminiPart: provenance, PartEnd: true})
		default:
			return nil, invalidf("response content is not assistant output")
		}
	}
	reason, err := candidate.str("finishReason", "finishReason")
	if err != nil {
		return nil, err
	}
	if reason != "" {
		if d.finished {
			return nil, errorf(CodeStreamProtocol, "finish reason repeated")
		}
		finish, err := geminiFinish(reason, d.toolSeen)
		if err != nil {
			return nil, err
		}
		d.finished = true
		events = append(events, Event{Kind: EventFinish, Finish: finish})
	}
	return events, nil
}

func (d *geminiStreamDecoder) eof() ([]Event, error) {
	if !d.finished {
		return nil, errorf(CodeStreamTruncated, "stream ended before a finish reason")
	}
	return nil, nil
}

func (geminiCodec) newStreamEncoder(l *losses) streamEncoder {
	return &geminiStreamEncoder{losses: l, closed: map[int]bool{}}
}

type pendingCall struct {
	index        int
	id, name     string
	sig          string
	ownSignature bool
}

// geminiStreamEncoder writes GenerateContentResponse chunks. Gemini sends a
// function call whole, so streamed arguments are buffered until the call
// ends (the next non-call content or the stream end).
type geminiStreamEncoder struct {
	out             outbuf
	losses          *losses
	started         bool
	id              string
	model           string
	calls           []pendingCall
	closed          map[int]bool
	args            argBuffer
	usage           Usage
	finish          Finish
	nativePart      *GeminiPart
	nativeEvent     Event
	nativeText      []string
	nativeBytes     int
	nativeOutput    []byte
	nativeBudget    *GeminiPart
	nativeWireBytes int
}

func (e *geminiStreamEncoder) chunk(parts []any, finish string, final bool) error {
	candidate := obj().set("content", obj().set("role", "model").set("parts", parts))
	if finish != "" {
		candidate.set("finishReason", finish)
	}
	candidate.set("index", 0)
	body := obj().set("candidates", []any{candidate})
	if final && e.usage.Known() {
		body.set("usageMetadata", geminiUsage(e.usage))
	}
	if e.model != "" {
		body.set("modelVersion", e.model)
	}
	if e.id != "" {
		body.set("responseId", e.id)
	}
	return e.out.sse("", body)
}

func (e *geminiStreamEncoder) flushCalls() error {
	if len(e.calls) == 0 {
		return nil
	}
	var parts []any
	for _, c := range e.calls {
		args, err := e.args.object(c.index)
		if err != nil {
			return err
		}
		part := obj().set("functionCall", obj().set("id", toolCallID(c.id)).
			set("name", c.name).set("args", json.RawMessage(args)))
		if c.ownSignature {
			part.set("thoughtSignature", c.sig)
		}
		parts = append(parts, part)
		e.closed[c.index] = true
	}
	e.calls = nil
	return e.chunk(parts, "", false)
}

func (e *geminiStreamEncoder) encode(ev Event) error {
	if ev.Kind != EventStart && !e.started {
		return errorf(CodeStreamProtocol, "stream did not begin with a start event")
	}
	if ev.GeminiPart != nil && ev.GeminiPart.Position >= 0 {
		return e.encodeNativePart(ev)
	}
	if e.nativePart != nil {
		return errorf(CodeStreamProtocol, "native part ended before its content completed")
	}
	if ev.Kind != EventToolArgs && ev.Kind != EventToolStart && ev.Kind != EventUsage && ev.Kind != EventFinish {
		if err := e.flushCalls(); err != nil {
			return err
		}
	}
	switch ev.Kind {
	case EventStart:
		if e.started {
			return errorf(CodeStreamProtocol, "stream start repeated")
		}
		e.id, e.model, e.started = newID(""), ev.Model, true
	case EventText:
		return e.chunk([]any{obj().set("text", ev.Text)}, "", false)
	case EventThinking:
		return e.chunk([]any{obj().set("text", ev.Text).set("thought", true)}, "", false)
	case EventSignature:
		if ev.Origin != Gemini {
			return unsupportedf("thinking signatures cannot be converted")
		}
		return e.chunk([]any{obj().set("text", "").set("thoughtSignature", ev.Signature)}, "", false)
	case EventOpaque:
		return unsupportedf("sealed reasoning cannot be converted")
	case EventToolStart:
		own := ev.Origin == Gemini && ev.Signature != ""
		if ev.Signature != "" && !own {
			return unsupportedf("thinking signatures cannot be converted")
		}
		if e.closed[ev.Index] {
			return errorf(CodeStreamProtocol, "tool call started twice")
		}
		for _, c := range e.calls {
			if c.index == ev.Index {
				return errorf(CodeStreamProtocol, "tool call started twice")
			}
		}
		e.calls = append(e.calls, pendingCall{index: ev.Index, id: ev.ID, name: ev.Name, sig: ev.Signature, ownSignature: own})
	case EventToolArgs:
		if e.closed[ev.Index] {
			return errorf(CodeStreamProtocol, "arguments for a completed tool call")
		}
		return e.args.add(ev.Index, ev.Text)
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

func (e *geminiStreamEncoder) end() error {
	if e.nativePart != nil {
		return errorf(CodeStreamTruncated, "stream ended inside a native part")
	}
	if !e.started {
		return errorf(CodeStreamTruncated, "stream ended before a start event")
	}
	if err := e.flushCalls(); err != nil {
		return err
	}
	if e.finish == "" {
		return errorf(CodeStreamTruncated, "stream ended without a finish reason")
	}
	return e.chunk([]any{}, geminiFinishReason(e.finish), true)
}

func (e *geminiStreamEncoder) fail(info ErrorInfo) {
	e.nativePart, e.nativeText = nil, nil
	e.nativeEvent = Event{}
	body := geminiError(500, info)
	e.out.b.WriteString("data: ")
	e.out.b.Write(body)
	e.out.b.WriteString("\n\n")
}

func (e *geminiStreamEncoder) take() []byte {
	if e.nativeOutput != nil {
		out := e.nativeOutput
		e.nativeBudget.Release(e.nativeWireBytes)
		e.nativeOutput, e.nativeBudget, e.nativeWireBytes = nil, nil, 0
		return out
	}
	return e.out.take()
}
