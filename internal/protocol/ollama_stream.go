package protocol

import "time"

func (ollamaCodec) newStreamDecoder(l *losses) streamDecoder {
	return &ollamaStreamDecoder{losses: l}
}

// ollamaStreamDecoder reads NDJSON chunks up to the {"done": true} line.
type ollamaStreamDecoder struct {
	losses   *losses
	started  bool
	toolSeen bool
	nextTool int
}

func (d *ollamaStreamDecoder) decode(f frame) ([]Event, bool, error) {
	if f.event != "" {
		return nil, false, errorf(CodeStreamProtocol, "unexpected stream event name")
	}
	if err := checkDocument(f.data, maxFrameBytes); err != nil {
		return nil, false, errorf(CodeStreamProtocol, "stream line is not strict JSON")
	}
	line, err := decodeObject(f.data, "stream line")
	if err != nil {
		return nil, false, err
	}
	if _, failed := line.get("error"); failed {
		return nil, false, errorf(CodeUpstreamFailed, "upstream reported a stream error")
	}
	if len(restOf(line, "model", "created_at", "message", "done", "done_reason", "total_duration", "load_duration",
		"prompt_eval_count", "prompt_eval_duration", "eval_count", "eval_duration")) > 0 {
		return nil, false, unsupportedf("stream line contains an unsupported field")
	}
	var events []Event
	if !d.started {
		model, err := line.str("model", "model")
		if err != nil {
			return nil, false, err
		}
		events = append(events, Event{Kind: EventStart, Model: model})
		d.started = true
	}
	if raw, ok := line.get("message"); ok {
		message, err := decodeObject(raw, "stream message")
		if err != nil {
			return nil, false, err
		}
		if len(restOf(message, "role", "content", "thinking", "tool_calls")) > 0 {
			return nil, false, unsupportedf("stream message contains an unsupported field")
		}
		if role, err := message.str("role", "message role"); err != nil {
			return nil, false, err
		} else if role != "" && role != "assistant" {
			return nil, false, invalidf("message role is not recognized")
		}
		parts, err := ollamaOutputParts(message)
		if err != nil {
			return nil, false, err
		}
		for _, p := range parts {
			switch p.Kind {
			case PartThinking:
				events = append(events, Event{Kind: EventThinking, Text: p.Text})
			case PartText:
				events = append(events, Event{Kind: EventText, Text: p.Text})
			case PartToolCall:
				d.toolSeen = true
				index := d.nextTool
				d.nextTool++
				events = append(events, Event{Kind: EventToolStart, Index: index, ID: p.ID, Name: p.Name})
				events = append(events, Event{Kind: EventToolArgs, Index: index, Text: string(p.Args)})
			}
		}
	}
	done, err := line.optBool("done", "done")
	if err != nil {
		return nil, false, err
	}
	if done == nil || !*done {
		return events, false, nil
	}
	reason, err := line.str("done_reason", "done_reason")
	if err != nil {
		return nil, false, err
	}
	finish, err := ollamaFinish(reason, d.toolSeen)
	if err != nil {
		return nil, false, err
	}
	observation := ReadUsage(Ollama, f.data)
	if observation.Invalid {
		d.losses.note(LossInvalidUsage)
	} else if observation.Usage.Known() {
		events = append(events, Event{Kind: EventUsage, Usage: observation.Usage})
	}
	events = append(events, Event{Kind: EventFinish, Finish: finish})
	return events, true, nil
}

func (d *ollamaStreamDecoder) eof() ([]Event, error) {
	return nil, errorf(CodeStreamTruncated, "stream ended before its done line")
}

func (ollamaCodec) newStreamEncoder(l *losses) streamEncoder {
	return &ollamaStreamEncoder{losses: l, closed: map[int]bool{}}
}

// ollamaStreamEncoder writes NDJSON chunks. Ollama sends tool calls whole, so
// streamed arguments are buffered until the call ends.
type ollamaStreamEncoder struct {
	out     outbuf
	losses  *losses
	started bool
	model   string
	calls   []pendingCall
	closed  map[int]bool
	args    argBuffer
	usage   Usage
	finish  Finish
}

func (e *ollamaStreamEncoder) line(message *ordered, done bool) *ordered {
	return obj().set("model", e.model).set("created_at", now().UTC().Format(time.RFC3339Nano)).
		set("message", message).set("done", done)
}

func (e *ollamaStreamEncoder) flushCalls() error {
	if len(e.calls) == 0 {
		return nil
	}
	var calls []any
	for _, c := range e.calls {
		args, err := e.args.object(c.index)
		if err != nil {
			return err
		}
		calls = append(calls, ollamaToolCall(c.id, c.name, args))
		e.closed[c.index] = true
	}
	e.calls = nil
	return e.out.ndjson(e.line(obj().set("role", "assistant").set("content", "").set("tool_calls", calls), false))
}

func (e *ollamaStreamEncoder) encode(ev Event) error {
	if ev.Kind != EventStart && !e.started {
		return errorf(CodeStreamProtocol, "stream did not begin with a start event")
	}
	if ev.Kind == EventText || ev.Kind == EventThinking {
		if err := e.flushCalls(); err != nil {
			return err
		}
	}
	switch ev.Kind {
	case EventStart:
		if e.started {
			return errorf(CodeStreamProtocol, "stream start repeated")
		}
		e.model, e.started = ev.Model, true
	case EventText:
		return e.out.ndjson(e.line(obj().set("role", "assistant").set("content", ev.Text), false))
	case EventThinking:
		return e.out.ndjson(e.line(obj().set("role", "assistant").set("content", "").set("thinking", ev.Text), false))
	case EventSignature, EventOpaque:
		return unsupportedf("thinking signatures cannot be converted")
	case EventToolStart:
		if e.closed[ev.Index] {
			return errorf(CodeStreamProtocol, "tool call started twice")
		}
		for _, c := range e.calls {
			if c.index == ev.Index {
				return errorf(CodeStreamProtocol, "tool call started twice")
			}
		}
		e.calls = append(e.calls, pendingCall{index: ev.Index, id: ev.ID, name: ev.Name})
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

func (e *ollamaStreamEncoder) end() error {
	if !e.started {
		return errorf(CodeStreamTruncated, "stream ended before a start event")
	}
	if err := e.flushCalls(); err != nil {
		return err
	}
	if e.finish == "" {
		return errorf(CodeStreamTruncated, "stream ended without a finish reason")
	}
	doneReason, err := ollamaDoneReason(e.finish)
	if err != nil {
		return err
	}
	final := e.line(obj().set("role", "assistant").set("content", ""), true).set("done_reason", doneReason)
	ollamaCounts(final, e.usage)
	return e.out.ndjson(final)
}

func (e *ollamaStreamEncoder) fail(info ErrorInfo) {
	_ = e.out.ndjson(obj().set("error", info.Message))
}

func (e *ollamaStreamEncoder) take() []byte { return e.out.take() }
