package protocol

import (
	"encoding/json"
	"strings"
)

func (responsesCodec) newStreamDecoder(l *losses) streamDecoder {
	return &responsesStreamDecoder{
		losses:     l,
		tools:      map[string]int{},
		text:       map[string]string{},
		thinking:   map[string]string{},
		args:       map[string]string{},
		textSeen:   map[string]bool{},
		thinkSeen:  map[string]bool{},
		argsSeen:   map[string]bool{},
		textChan:   map[string]string{},
		thinkChan:  map[string]string{},
		phases:     map[string]string{},
		phaseNull:  map[string]bool{},
		phaseSeen:  map[string]bool{},
		phaseSent:  map[string]bool{},
		opaqueSeen: map[string]bool{},
		retained:   map[string]int{},
	}
}

// The Responses decoder retains per-item validation state (item identity,
// accumulated text/reasoning/argument buffers, channels and phase metadata)
// until the terminal snapshot. This budget bounds that state as one aggregate
// operation, including map bookkeeping, rather than per frame or per item.
const (
	maxResponsesRetainedItems = 1024
	maxResponsesRetainedBytes = 1 << 20
	responsesRetainedItemCost = 128
)

// responsesStreamDecoder reads typed Responses events up to
// response.completed or response.incomplete. The final object must agree
// with the deltas already emitted, and unknown semantic events fail.
type responsesStreamDecoder struct {
	losses     *losses
	started    bool
	refusal    bool
	finished   bool
	tools      map[string]int
	nextTool   int
	text       map[string]string
	thinking   map[string]string
	args       map[string]string
	textSeen   map[string]bool
	thinkSeen  map[string]bool
	argsSeen   map[string]bool
	textChan   map[string]string
	thinkChan  map[string]string
	phases     map[string]string
	phaseNull  map[string]bool
	phaseSeen  map[string]bool
	phaseSent  map[string]bool
	opaqueSeen map[string]bool
	retained   map[string]int
	retainSize int64
}

// retainItem charges one item identity once, including the map bookkeeping the
// decoder keeps for it across its per-channel maps.
func (d *responsesStreamDecoder) retainItem(id string) error {
	if _, ok := d.retained[id]; ok {
		return nil
	}
	if len(d.retained) >= maxResponsesRetainedItems {
		return errorf(CodeOutputTooLarge, "responses stream retains too many items")
	}
	if err := d.retainSizeDelta(responsesRetainedItemCost + len(id)); err != nil {
		return err
	}
	d.retained[id] = len(d.retained)
	return nil
}

// retainMeta charges small retained metadata values (channel names and message
// phases) that live beside an item identity.
func (d *responsesStreamDecoder) retainMeta(n int) error {
	return d.retainSizeDelta(n)
}

func (d *responsesStreamDecoder) retainSizeDelta(n int) error {
	if int64(n) > maxResponsesRetainedBytes-d.retainSize {
		return errorf(CodeOutputTooLarge, "responses stream retains too much state")
	}
	d.retainSize += int64(n)
	return nil
}

func (d *responsesStreamDecoder) decode(f frame) ([]Event, bool, error) {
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
	if !d.started {
		if kind != "response.created" && kind != "response.in_progress" {
			return nil, false, errorf(CodeStreamProtocol, "stream did not begin with response.created")
		}
		id, model, err := responsesIdentity(ev)
		if err != nil {
			return nil, false, err
		}
		d.started = true
		return []Event{{Kind: EventStart, ID: id, Model: model}}, false, nil
	}
	switch kind {
	case "response.created", "response.in_progress":
		return nil, false, nil
	case "response.output_item.added":
		return d.itemAdded(ev)
	case "response.content_part.added", "response.content_part.done":
		return nil, false, responsesCheckPartEvent(ev, kind)
	case "response.output_text.delta", "response.refusal.delta":
		return d.textDelta(ev, kind)
	case "response.output_text.done", "response.refusal.done":
		return d.textDone(ev, kind)
	case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
		return d.thinkingDelta(ev, kind, "delta")
	case "response.reasoning_summary_text.done", "response.reasoning_text.done":
		return d.thinkingDone(ev, kind)
	case "response.reasoning_summary_part.added", "response.reasoning_summary_part.done":
		if part, ok := ev.get("part"); ok {
			entry, err := decodeObject(part, "reasoning summary part")
			if err != nil {
				return nil, false, err
			}
			if len(restOf(entry, "type", "text")) > 0 {
				return nil, false, unsupportedf("reasoning summary part contains an unsupported field")
			}
			partType, err := entry.str("type", "reasoning summary part type")
			if err != nil {
				return nil, false, err
			}
			if partType != "" && partType != "summary_text" {
				return nil, false, unsupportedf("reasoning summary part type is not supported")
			}
		}
		return nil, false, nil
	case "response.function_call_arguments.delta":
		return d.argsDelta(ev, kind)
	case "response.function_call_arguments.done":
		return d.argsDone(ev, kind)
	case "response.output_item.done":
		return d.itemDone(ev)
	case "response.completed", "response.incomplete":
		return d.terminal(ev, kind, f.data)
	case "response.failed":
		return nil, false, errorf(CodeUpstreamFailed, "upstream response failed")
	case "error":
		return nil, false, errorf(CodeUpstreamFailed, "upstream reported a stream error")
	case "response.output_text.annotation.added":
		return nil, false, unsupportedf("response citations cannot be converted")
	}
	return nil, false, unsupportedf("stream event type is not supported")
}

func responsesIdentity(ev object) (string, string, error) {
	response, err := eventResponse(ev)
	if err != nil {
		return "", "", err
	}
	id, err := response.str("id", "response id")
	if err != nil {
		return "", "", err
	}
	model, err := response.str("model", "response model")
	if err != nil {
		return "", "", err
	}
	return id, model, nil
}

func eventResponse(ev object) (object, error) {
	raw, ok := ev.get("response")
	if !ok {
		return nil, invalidf("stream event response is required")
	}
	return decodeObject(raw, "stream event response")
}

func eventItem(ev object) (object, error) {
	raw, ok := ev.get("item")
	if !ok {
		return nil, invalidf("stream event item is required")
	}
	return decodeObject(raw, "stream event item")
}

func responsesCheckPartEvent(ev object, kind string) error {
	raw, ok := ev.get("part")
	if !ok {
		return invalidf("content part event is missing its part")
	}
	part, err := decodeObject(raw, "content part")
	if err != nil {
		return err
	}
	partType, err := part.requiredStr("type", "content part type")
	if err != nil {
		return err
	}
	if err := responsesCheckTextPartFields(part, partType); err != nil {
		return err
	}
	switch partType {
	case "output_text":
		if kind == "response.content_part.added" {
			text, err := part.str("text", "content part text")
			if err != nil {
				return err
			}
			if text != "" {
				return errorf(CodeStreamProtocol, "content part started with text")
			}
		}
	case "refusal":
		if kind == "response.content_part.added" {
			text, err := part.str("refusal", "content part refusal")
			if err != nil {
				return err
			}
			if text != "" {
				return errorf(CodeStreamProtocol, "content part started with text")
			}
		}
	}
	return nil
}

// responsesCheckMessageAddedContent validates the content array that an
// output_item.added message carries. Official streams start it empty; any known
// part must still be structurally valid and empty, so content cannot disappear
// when the final snapshot omits it.
func responsesCheckMessageAddedContent(item object) error {
	raw, ok := item.get("content")
	if !ok {
		return nil
	}
	entries, err := decodeArray(raw, "message content")
	if err != nil {
		return err
	}
	for _, rawEntry := range entries {
		entry, err := decodeObject(rawEntry, "message content part")
		if err != nil {
			return err
		}
		kind, err := entry.requiredStr("type", "content part type")
		if err != nil {
			return err
		}
		switch kind {
		case "output_text":
			if err := responsesCheckTextPartFields(entry, kind); err != nil {
				return err
			}
			text, err := entry.str("text", "output text")
			if err != nil {
				return err
			}
			if text != "" {
				return errorf(CodeStreamProtocol, "output message started with text")
			}
		case "refusal":
			if err := responsesCheckTextPartFields(entry, kind); err != nil {
				return err
			}
			text, err := entry.str("refusal", "refusal text")
			if err != nil {
				return err
			}
			if text != "" {
				return errorf(CodeStreamProtocol, "output message started with text")
			}
		default:
			return unsupportedf("output content cannot be converted")
		}
	}
	return nil
}

// responsesCheckTextPartFields rejects unknown or invalid message content-part
// members. output_text accepts absent, null or empty logprobs; refusal carries
// neither citations nor log probabilities. The caller reads the text itself.
func responsesCheckTextPartFields(part object, kind string) error {
	switch kind {
	case "output_text":
		if len(restOf(part, "type", "text", "annotations", "logprobs")) > 0 {
			return unsupportedf("content part contains an unsupported field")
		}
		if rawAnnotations, ok := part.get("annotations"); ok && !emptyArray(rawAnnotations) {
			return unsupportedf("content citations cannot be converted")
		}
		if rawLogprobs, ok := part["logprobs"]; ok && !emptyOrNullArray(rawLogprobs) {
			return unsupportedf("content logprobs cannot be converted")
		}
	case "refusal":
		if len(restOf(part, "type", "refusal")) > 0 {
			return unsupportedf("content part contains an unsupported field")
		}
	default:
		return unsupportedf("content part type is not supported")
	}
	return nil
}

func (d *responsesStreamDecoder) textDelta(ev object, kind string) ([]Event, bool, error) {
	if err := responsesCheckLogprobs(ev); err != nil {
		return nil, false, err
	}
	itemID, err := ev.requiredStr("item_id", "item_id")
	if err != nil {
		return nil, false, err
	}
	channel := "text"
	if kind == "response.refusal.delta" {
		channel, d.refusal = "refusal", true
	}
	if err := d.checkTextChannel(itemID, channel); err != nil {
		return nil, false, err
	}
	delta, err := ev.str("delta", "text delta")
	if err != nil {
		return nil, false, err
	}
	if err := d.retainMeta(len(delta)); err != nil {
		return nil, false, err
	}
	d.textSeen[itemID] = true
	d.text[itemID] += delta
	if delta == "" {
		return nil, false, nil
	}
	return []Event{d.textEvent(itemID, delta)}, false, nil
}

// responsesCheckLogprobs accepts an absent, null or empty logprobs member and
// refuses content-bearing tokens: this gateway never forwards log probabilities.
func responsesCheckLogprobs(ev object) error {
	if raw, ok := ev["logprobs"]; ok && !emptyOrNullArray(raw) {
		return unsupportedf("logprobs cannot be converted")
	}
	return nil
}

func (d *responsesStreamDecoder) textEvent(itemID, text string) Event {
	ev := Event{Kind: EventText, ID: itemID, ItemIndex: d.retained[itemID], Origin: OpenAIResponses, Text: text}
	if d.phaseSeen[itemID] {
		ev.Phase, ev.HasPhase, ev.PhaseNull = d.phases[itemID], true, d.phaseNull[itemID]
		d.phaseSent[itemID] = true
	}
	return ev
}

func (d *responsesStreamDecoder) checkTextChannel(itemID, channel string) error {
	if prior, ok := d.textChan[itemID]; ok {
		if prior != channel {
			return errorf(CodeStreamProtocol, "text and refusal deltas conflict")
		}
		return nil
	}
	if err := d.retainItem(itemID); err != nil {
		return err
	}
	if err := d.retainMeta(len(channel)); err != nil {
		return err
	}
	d.textChan[itemID] = channel
	return nil
}

func (d *responsesStreamDecoder) checkThinkChannel(itemID, channel string) error {
	if prior, ok := d.thinkChan[itemID]; ok {
		if prior != channel {
			return errorf(CodeStreamProtocol, "reasoning summary and content conflict")
		}
		return nil
	}
	if err := d.retainItem(itemID); err != nil {
		return err
	}
	if err := d.retainMeta(len(channel)); err != nil {
		return err
	}
	d.thinkChan[itemID] = channel
	return nil
}

func (d *responsesStreamDecoder) textDone(ev object, kind string) ([]Event, bool, error) {
	if err := responsesCheckLogprobs(ev); err != nil {
		return nil, false, err
	}
	itemID, err := ev.requiredStr("item_id", "item_id")
	if err != nil {
		return nil, false, err
	}
	channel, key := "text", "text"
	if kind == "response.refusal.done" {
		channel, key, d.refusal = "refusal", "refusal", true
	}
	if err := d.checkTextChannel(itemID, channel); err != nil {
		return nil, false, err
	}
	text, err := ev.str(key, "text")
	if err != nil {
		return nil, false, err
	}
	events, err := d.wholeText(itemID, text, d.textSeen, d.text)
	if err != nil {
		return nil, false, err
	}
	for i := range events {
		events[i] = d.textEvent(itemID, events[i].Text)
	}
	return events, false, nil
}

// wholeText checks a complete value against the deltas already emitted, and
// emits it once only when the stream sent no deltas at all.
func (d *responsesStreamDecoder) wholeText(itemID, text string, seen map[string]bool, values map[string]string) ([]Event, error) {
	if seen[itemID] {
		if values[itemID] != text {
			return nil, errorf(CodeStreamProtocol, "complete value does not match its deltas")
		}
		return nil, nil
	}
	if err := d.retainItem(itemID); err != nil {
		return nil, err
	}
	if err := d.retainMeta(len(text)); err != nil {
		return nil, err
	}
	seen[itemID] = true
	values[itemID] = text
	if text == "" {
		return nil, nil
	}
	return []Event{{Kind: EventText, Text: text}}, nil
}

func (d *responsesStreamDecoder) thinkingEvent(itemID, text string) Event {
	return Event{Kind: EventThinking, ID: itemID, ItemIndex: d.retained[itemID], Origin: OpenAIResponses, Text: text}
}

func (d *responsesStreamDecoder) thinkingDelta(ev object, kind, _ string) ([]Event, bool, error) {
	itemID, err := ev.requiredStr("item_id", "item_id")
	if err != nil {
		return nil, false, err
	}
	channel := "summary"
	if kind == "response.reasoning_text.delta" {
		channel = "text"
	}
	if err := d.checkThinkChannel(itemID, channel); err != nil {
		return nil, false, err
	}
	delta, err := ev.str("delta", "reasoning delta")
	if err != nil {
		return nil, false, err
	}
	if err := d.retainMeta(len(delta)); err != nil {
		return nil, false, err
	}
	d.thinkSeen[itemID] = true
	d.thinking[itemID] += delta
	if delta == "" {
		return nil, false, nil
	}
	return []Event{d.thinkingEvent(itemID, delta)}, false, nil
}

func (d *responsesStreamDecoder) thinkingDone(ev object, kind string) ([]Event, bool, error) {
	itemID, err := ev.requiredStr("item_id", "item_id")
	if err != nil {
		return nil, false, err
	}
	channel := "summary"
	if kind == "response.reasoning_text.done" {
		channel = "text"
	}
	if err := d.checkThinkChannel(itemID, channel); err != nil {
		return nil, false, err
	}
	text, err := ev.str("text", "reasoning text")
	if err != nil {
		return nil, false, err
	}
	if d.thinkSeen[itemID] {
		if d.thinking[itemID] != text {
			return nil, false, errorf(CodeStreamProtocol, "complete value does not match its deltas")
		}
		return nil, false, nil
	}
	if err := d.retainMeta(len(text)); err != nil {
		return nil, false, err
	}
	d.thinkSeen[itemID] = true
	d.thinking[itemID] = text
	if text == "" {
		return nil, false, nil
	}
	return []Event{d.thinkingEvent(itemID, text)}, false, nil
}

func (d *responsesStreamDecoder) itemAdded(ev object) ([]Event, bool, error) {
	item, err := eventItem(ev)
	if err != nil {
		return nil, false, err
	}
	kind, err := item.requiredStr("type", "item type")
	if err != nil {
		return nil, false, err
	}
	switch kind {
	case "function_call":
		args, err := item.str("arguments", "function_call arguments")
		if err != nil {
			return nil, false, err
		}
		if args != "" {
			return nil, false, errorf(CodeStreamProtocol, "function call started with arguments")
		}
		start, err := d.toolStart(item)
		if err != nil {
			return nil, false, err
		}
		return []Event{start}, false, nil
	case "message":
		if err := responsesCheckMessageItemFields(item); err != nil {
			return nil, false, err
		}
		// Validate the starting content shape before any phase or item state is
		// retained: a malformed or unknown part must fail here even when the
		// final snapshot omits content entirely.
		if err := responsesCheckMessageAddedContent(item); err != nil {
			return nil, false, err
		}
		events, err := d.rememberPhase(item)
		return events, false, err
	case "reasoning":
		// Validate the item's known members now; the completed item carries the
		// sealed content that is emitted later.
		part, err := decodeResponsesReasoningItem(item)
		if err != nil {
			return nil, false, err
		}
		if part.Text != "" {
			return nil, false, errorf(CodeStreamProtocol, "reasoning item started with text")
		}
		return nil, false, d.retainItem(part.ID)
	}
	return nil, false, unsupportedf("output item type is not supported")
}

// rememberPhase records a message item's phase (including an explicit null) so
// its text events can replay it. A missing id or absent phase is not an error:
// only the phase member itself is validated.
func (d *responsesStreamDecoder) rememberPhase(item object) ([]Event, error) {
	itemID, err := item.str("id", "message id")
	if err != nil {
		return nil, err
	}
	phase, has, null, err := decodeResponsesMessagePhase(item)
	if err != nil {
		return nil, err
	}
	if itemID == "" {
		return nil, nil
	}
	if err := d.retainItem(itemID); err != nil {
		return nil, err
	}
	if !has {
		return nil, nil
	}
	prior, seen, priorNull := d.phases[itemID], d.phaseSeen[itemID], d.phaseNull[itemID]
	if err := d.retainMeta(len(phase) - len(prior)); err != nil {
		return nil, err
	}
	d.phases[itemID], d.phaseSeen[itemID], d.phaseNull[itemID] = phase, true, null
	if d.textSeen[itemID] && !(seen && prior == phase && priorNull == null && d.phaseSent[itemID]) {
		d.phaseSent[itemID] = true
		return []Event{{Kind: EventPhase, ID: itemID, Phase: phase, HasPhase: true, PhaseNull: null}}, nil
	}
	return nil, nil
}

func (d *responsesStreamDecoder) toolStart(item object) (Event, error) {
	if err := responsesCheckCallItemFields(item); err != nil {
		return Event{}, err
	}
	itemID, err := item.requiredStr("id", "function_call id")
	if err != nil {
		return Event{}, err
	}
	callID, err := item.requiredStr("call_id", "function_call call_id")
	if err != nil {
		return Event{}, err
	}
	name, err := item.requiredStr("name", "function_call name")
	if err != nil {
		return Event{}, err
	}
	namespace, err := optionalNamespace(item, "function_call namespace")
	if err != nil {
		return Event{}, err
	}
	if _, dup := d.tools[itemID]; dup {
		return Event{}, errorf(CodeStreamProtocol, "tool call started twice")
	}
	if err := d.retainItem(itemID); err != nil {
		return Event{}, err
	}
	// The client Responses encoder retains these until the final snapshot.
	if err := d.retainMeta(len(callID) + len(name) + len(namespace)); err != nil {
		return Event{}, err
	}
	index := d.nextTool
	d.nextTool++
	d.tools[itemID] = index
	return Event{Kind: EventToolStart, Index: index, ItemIndex: d.retained[itemID], ID: callID, Name: name, Namespace: namespace, Origin: OpenAIResponses}, nil
}

// optionalNamespace reads an optional function_call namespace. An absent or
// explicit null member is empty; an empty string is the same absence.
func optionalNamespace(item object, what string) (string, error) {
	raw, ok := item["namespace"]
	if !ok || isNull(raw) {
		return "", nil
	}
	return decodeString(raw, what)
}

func (d *responsesStreamDecoder) argsDelta(ev object, _ string) ([]Event, bool, error) {
	itemID, err := ev.requiredStr("item_id", "item_id")
	if err != nil {
		return nil, false, err
	}
	index, ok := d.tools[itemID]
	if !ok {
		return nil, false, errorf(CodeStreamProtocol, "arguments for an unknown tool call")
	}
	delta, err := ev.str("delta", "arguments delta")
	if err != nil {
		return nil, false, err
	}
	if err := d.retainMeta(len(delta)); err != nil {
		return nil, false, err
	}
	d.argsSeen[itemID] = true
	d.args[itemID] += delta
	if delta == "" {
		return nil, false, nil
	}
	return []Event{{Kind: EventToolArgs, Index: index, Text: delta}}, false, nil
}

func (d *responsesStreamDecoder) argsDone(ev object, _ string) ([]Event, bool, error) {
	itemID, err := ev.requiredStr("item_id", "item_id")
	if err != nil {
		return nil, false, err
	}
	index, ok := d.tools[itemID]
	if !ok {
		return nil, false, errorf(CodeStreamProtocol, "arguments for an unknown tool call")
	}
	args, err := ev.str("arguments", "arguments")
	if err != nil {
		return nil, false, err
	}
	if d.argsSeen[itemID] {
		if d.args[itemID] != args {
			return nil, false, errorf(CodeStreamProtocol, "complete value does not match its deltas")
		}
		return nil, false, nil
	}
	if err := d.retainMeta(len(args)); err != nil {
		return nil, false, err
	}
	d.argsSeen[itemID] = true
	d.args[itemID] = args
	if args == "" {
		return nil, false, nil
	}
	return []Event{{Kind: EventToolArgs, Index: index, Text: args}}, false, nil
}

func (d *responsesStreamDecoder) itemDone(ev object) ([]Event, bool, error) {
	item, err := eventItem(ev)
	if err != nil {
		return nil, false, err
	}
	kind, err := item.requiredStr("type", "item type")
	if err != nil {
		return nil, false, err
	}
	switch kind {
	case "message":
		var events []Event
		if err := responsesCheckMessageItemFields(item); err != nil {
			return nil, false, err
		}
		phaseEvents, err := d.rememberPhase(item)
		if err != nil {
			return nil, false, err
		}
		events = append(events, phaseEvents...)
		raw, ok := item.get("content")
		if !ok {
			return events, false, nil
		}
		entries, err := decodeArray(raw, "message content")
		if err != nil {
			return nil, false, err
		}
		for _, rawEntry := range entries {
			entry, err := decodeObject(rawEntry, "message content part")
			if err != nil {
				return nil, false, err
			}
			entryKind, err := entry.requiredStr("type", "content part type")
			if err != nil {
				return nil, false, err
			}
			switch entryKind {
			case "output_text", "refusal":
				if err := responsesCheckTextPartFields(entry, entryKind); err != nil {
					return nil, false, err
				}
				itemID, err := item.requiredStr("id", "message id")
				if err != nil {
					return nil, false, err
				}
				channel, key := "text", "text"
				if entryKind == "refusal" {
					channel, key = "refusal", "refusal"
				}
				if err := d.checkTextChannel(itemID, channel); err != nil {
					return nil, false, err
				}
				text, err := entry.str(key, "output text")
				if err != nil {
					return nil, false, err
				}
				more, err := d.wholeText(itemID, text, d.textSeen, d.text)
				if err != nil {
					return nil, false, err
				}
				for _, event := range more {
					events = append(events, d.textEvent(itemID, event.Text))
				}
			default:
				return nil, false, unsupportedf("output content cannot be converted")
			}
		}
		return events, false, nil
	case "function_call":
		if err := responsesCheckCallItemFields(item); err != nil {
			return nil, false, err
		}
		itemID, err := item.requiredStr("id", "function_call id")
		if err != nil {
			return nil, false, err
		}
		var events []Event
		if _, started := d.tools[itemID]; !started {
			start, err := d.toolStart(item)
			if err != nil {
				return nil, false, err
			}
			events = append(events, start)
		}
		args, err := item.str("arguments", "function_call arguments")
		if err != nil {
			return nil, false, err
		}
		if d.argsSeen[itemID] {
			if d.args[itemID] != args {
				return nil, false, errorf(CodeStreamProtocol, "complete value does not match its deltas")
			}
			return events, false, nil
		}
		if err := d.retainMeta(len(args)); err != nil {
			return nil, false, err
		}
		d.argsSeen[itemID] = true
		d.args[itemID] = args
		if args != "" {
			events = append(events, Event{Kind: EventToolArgs, Index: d.tools[itemID], Text: args})
		}
		return events, false, nil
	case "reasoning":
		part, err := decodeResponsesReasoningItem(item)
		if err != nil {
			return nil, false, err
		}
		if err := d.retainItem(part.ID); err != nil {
			return nil, false, err
		}
		var events []Event
		if part.Text != "" {
			more, err := d.wholeText(part.ID, part.Text, d.thinkSeen, d.thinking)
			if err != nil {
				return nil, false, err
			}
			for _, event := range more {
				events = append(events, d.thinkingEvent(part.ID, event.Text))
			}
		}
		if part.Opaque != "" && !d.opaqueSeen[part.ID] {
			if err := d.retainMeta(len(part.Opaque)); err != nil {
				return nil, false, err
			}
			d.opaqueSeen[part.ID] = true
			events = append(events, Event{Kind: EventOpaque, Text: part.Opaque, ID: part.ID, ItemIndex: d.retained[part.ID], Origin: OpenAIResponses})
		}
		return events, false, nil
	}
	return nil, false, unsupportedf("output item type is not supported")
}

func (d *responsesStreamDecoder) terminal(ev object, kind string, raw json.RawMessage) ([]Event, bool, error) {
	response, err := eventResponse(ev)
	if err != nil {
		return nil, false, err
	}
	status, err := response.requiredStr("status", "response status")
	if err != nil {
		return nil, false, err
	}
	if kind == "response.completed" && status != "completed" {
		return nil, false, errorf(CodeStreamProtocol, "completed event does not carry a completed response")
	}
	if kind == "response.incomplete" && status != "incomplete" {
		return nil, false, errorf(CodeStreamProtocol, "incomplete event does not carry an incomplete response")
	}
	var events []Event
	if raw, ok := response.get("output"); ok {
		items, err := decodeArray(raw, "output")
		if err != nil {
			return nil, false, err
		}
		for _, rawItem := range items {
			updates, err := d.checkFinalItem(rawItem)
			if err != nil {
				return nil, false, err
			}
			events = append(events, updates...)
		}
	}
	finish, err := responsesFinish(status, response, len(d.tools) > 0, d.refusal)
	if err != nil {
		return nil, false, err
	}
	transformations, err := responsesInputTransformations(response)
	if err != nil {
		return nil, false, err
	}
	observation := ReadUsage(OpenAIResponses, raw)
	if observation.Invalid {
		d.losses.note(LossInvalidUsage)
	} else if observation.Usage.Known() {
		events = append(events, Event{Kind: EventUsage, Usage: observation.Usage})
	}
	d.finished = true
	events = append(events, Event{Kind: EventFinish, Finish: finish, InputTransformations: transformations})
	return events, true, nil
}

func (d *responsesStreamDecoder) checkFinalItem(raw json.RawMessage) ([]Event, error) {
	item, err := decodeObject(raw, "output item")
	if err != nil {
		return nil, err
	}
	kind, err := item.requiredStr("type", "output item type")
	if err != nil {
		return nil, err
	}
	switch kind {
	case "message":
		if err := responsesCheckMessageItemFields(item); err != nil {
			return nil, err
		}
		updates, err := d.rememberPhase(item)
		if err != nil {
			return nil, err
		}
		rawContent, ok := item.get("content")
		if !ok {
			return updates, nil
		}
		entries, err := decodeArray(rawContent, "message content")
		if err != nil {
			return nil, err
		}
		for _, rawEntry := range entries {
			entry, err := decodeObject(rawEntry, "message content part")
			if err != nil {
				return nil, err
			}
			entryKind, err := entry.requiredStr("type", "content part type")
			if err != nil {
				return nil, err
			}
			if err := responsesCheckTextPartFields(entry, entryKind); err != nil {
				return nil, err
			}
			itemID, err := item.requiredStr("id", "message id")
			if err != nil {
				return nil, err
			}
			key := "text"
			if entryKind == "refusal" {
				key = "refusal"
			}
			text, err := entry.str(key, "output text")
			if err != nil {
				return nil, err
			}
			if !d.textSeen[itemID] {
				if text != "" {
					return nil, errorf(CodeStreamProtocol, "final response content does not match its deltas")
				}
				continue
			}
			if d.text[itemID] != text {
				return nil, errorf(CodeStreamProtocol, "final response content does not match its deltas")
			}
		}
		return updates, nil
	case "function_call":
		if err := responsesCheckCallItemFields(item); err != nil {
			return nil, err
		}
		itemID, err := item.requiredStr("id", "function_call id")
		if err != nil {
			return nil, err
		}
		args, err := item.str("arguments", "function_call arguments")
		if err != nil {
			return nil, err
		}
		if !d.argsSeen[itemID] {
			if args != "" {
				return nil, errorf(CodeStreamProtocol, "final response arguments do not match their deltas")
			}
			return nil, nil
		}
		if d.args[itemID] != args {
			return nil, errorf(CodeStreamProtocol, "final response arguments do not match their deltas")
		}
	case "reasoning":
		part, err := decodeResponsesReasoningItem(item)
		if err != nil {
			return nil, err
		}
		if !d.thinkSeen[part.ID] {
			if part.Text != "" {
				return nil, errorf(CodeStreamProtocol, "final response reasoning does not match its deltas")
			}
			return nil, nil
		}
		if part.Text != d.thinking[part.ID] {
			return nil, errorf(CodeStreamProtocol, "final response reasoning does not match its deltas")
		}
	}
	return nil, nil
}

func (d *responsesStreamDecoder) eof() ([]Event, error) {
	return nil, errorf(CodeStreamTruncated, "stream ended before response.completed")
}

func (responsesCodec) newStreamEncoder(l *losses) streamEncoder {
	return &responsesStreamEncoder{losses: l, tools: map[int]*responsesTool{}, sourceSlots: map[string]int{}}
}

type responsesTool struct {
	itemID, callID, name string
	namespace            string
	outputIndex          int
	args                 strings.Builder
	open                 bool
	custom               bool
}

// responsesStreamEncoder writes typed Responses events and rebuilds the whole
// output for the final response object.
type responsesStreamEncoder struct {
	out     outbuf
	losses  *losses
	seq     int
	id      string
	model   string
	created int64

	output      []any
	sourceSlots map[string]int // original message and reasoning IDs, including closed items
	nextDone    int            // first slot whose item.done has not been sent
	sourceOrder int            // highest first-seen Responses item ordinal allocated so far
	open        string         // "", "message" or "reasoning"
	sourceID    string         // upstream item id when present
	itemID      string
	index       int
	text        strings.Builder
	opaque      string // sealed reasoning content merged into the open reasoning block
	phase       string
	hasPhase    bool
	phaseNull   bool
	tools       map[int]*responsesTool
	toolOrd     []int
	held        int
	// doneEarly marks image/notice items whose done record was emitted
	// adjacent to their own added frame. Their slot is skipped when the
	// normal output-slot order reaches it.
	doneEarly map[int]bool
	// imageNotice emits the fixed HTTPS notice once per response.
	imageNotice bool

	usage  Usage
	finish Finish
}

func (e *responsesStreamEncoder) emit(kind string, fields func(o *ordered)) error {
	o := obj().set("type", kind).set("sequence_number", e.seq)
	e.seq++
	if fields != nil {
		fields(o)
	}
	return e.out.sse(kind, o)
}

func (e *responsesStreamEncoder) hold(n int) error {
	if n > maxAccumulatedBytes-e.held {
		return errorf(CodeOutputTooLarge, "converted stream output exceeds the size limit")
	}
	e.held += n
	return nil
}

func (e *responsesStreamEncoder) checkSourceOrder(ev Event) error {
	if ev.Origin == OpenAIResponses {
		if ev.ItemIndex < e.sourceOrder {
			return errorf(CodeStreamProtocol, "stream item arrived too late to preserve output order")
		}
		e.sourceOrder = ev.ItemIndex
	}
	return nil
}

func (e *responsesStreamEncoder) snapshot(status string) *ordered {
	return obj().set("id", e.id).set("object", "response").set("created_at", e.created).
		set("status", status).set("model", e.model).set("output", []any{})
}

func (e *responsesStreamEncoder) setPhase(item *ordered) {
	if e.hasPhase {
		setMessagePhase(item, e.phase, e.phaseNull)
	}
}

func (e *responsesStreamEncoder) encode(ev Event) error {
	switch ev.Kind {
	case EventStart:
		e.id, e.model, e.created = newID("resp_"), ev.Model, now().Unix()
		if err := e.emit("response.created", func(o *ordered) { o.set("response", e.snapshot("in_progress")) }); err != nil {
			return err
		}
		return e.emit("response.in_progress", func(o *ordered) { o.set("response", e.snapshot("in_progress")) })
	case EventText:
		if err := e.openItem("message", ev); err != nil {
			return err
		}
		if err := e.hold(len(ev.Text)); err != nil {
			return err
		}
		e.text.WriteString(ev.Text)
		return e.emit("response.output_text.delta", func(o *ordered) {
			o.set("item_id", e.itemID).set("output_index", e.index).set("content_index", 0).set("delta", ev.Text)
		})
	case EventThinking:
		if ev.Origin != "" && ev.Origin != OpenAIResponses {
			return unsupportedf("foreign thinking cannot be represented in Responses")
		}
		if err := e.openItem("reasoning", ev); err != nil {
			return err
		}
		if err := e.hold(len(ev.Text)); err != nil {
			return err
		}
		e.text.WriteString(ev.Text)
		return e.emit("response.reasoning_summary_text.delta", func(o *ordered) {
			o.set("item_id", e.itemID).set("output_index", e.index).set("summary_index", 0).set("delta", ev.Text)
		})
	case EventSignature:
		return unsupportedf("thinking signatures cannot be represented in Responses")
	case EventOpaque:
		if ev.Origin != OpenAIResponses {
			return unsupportedf("sealed reasoning cannot be converted")
		}
		if err := e.hold(len(ev.Text)); err != nil {
			return err
		}
		if e.open == "reasoning" && (ev.ID == "" || ev.ID == e.sourceID) {
			e.opaque = ev.Text
			return e.closeItem()
		}
		if index, ok := e.sourceSlots[ev.ID]; ok {
			item, done := e.output[index].(*ordered)
			if !done || item.value("type") != "reasoning" || item.value("encrypted_content") != nil || index < e.nextDone {
				return errorf(CodeStreamProtocol, "sealed reasoning conflicts with a stream item")
			}
			item.set("encrypted_content", ev.Text)
			return e.emitDone(false)
		}
		if e.open == "reasoning" && e.sourceID == "" {
			return errorf(CodeStreamProtocol, "sealed reasoning cannot be matched to an unnamed item")
		}
		if err := e.closeItem(); err != nil {
			return err
		}
		if err := e.checkSourceOrder(ev); err != nil {
			return err
		}
		if err := e.hold(responsesRetainedItemCost + len(ev.ID)); err != nil {
			return err
		}
		item, err := responsesReasoningOutput(Part{Kind: PartThinking, ID: ev.ID, Opaque: ev.Text, Origin: ev.Origin}, e.losses)
		if err != nil {
			return err
		}
		return e.addDone(item, ev.ID)
	case EventImage:
		// An image separates text items, but tool arguments can still follow it.
		// Only a carried inline payload becomes an image item; a reference or an
		// unsupported source (both have no data) becomes the one fixed notice.
		if err := e.closeItem(); err != nil {
			return err
		}
		if ev.ImageData != "" {
			return e.addImage(ev)
		}
		return e.addImageNotice()
	case EventToolStart:
		if err := e.closeItem(); err != nil {
			return err
		}
		if _, dup := e.tools[ev.Index]; dup {
			return errorf(CodeStreamProtocol, "tool call started twice")
		}
		if err := e.checkSourceOrder(ev); err != nil {
			return err
		}
		if err := e.hold(responsesRetainedItemCost + len(ev.ID) + len(ev.Name) + len(ev.Namespace)); err != nil {
			return err
		}
		t := &responsesTool{itemID: newID("fc_"), callID: toolCallID(ev.ID), name: ev.Name, namespace: ev.Namespace, outputIndex: len(e.output), open: true}
		if ev.Custom {
			t.itemID = newID("ctc_")
			t.custom = true
		}
		e.tools[ev.Index] = t
		e.toolOrd = append(e.toolOrd, ev.Index)
		e.output = append(e.output, nil)
		return e.emit("response.output_item.added", func(o *ordered) {
			item := responsesCallItem(t.itemID, t.callID, t.name, t.namespace, "", "in_progress")
			if t.custom {
				item = responsesCustomItem(t.itemID, t.callID, t.name, t.namespace, "", "in_progress")
			}
			o.set("output_index", t.outputIndex).set("item", item)
		})
	case EventToolArgs:
		t, ok := e.tools[ev.Index]
		if !ok || !t.open {
			return errorf(CodeStreamProtocol, "arguments for an unknown tool call")
		}
		if err := e.hold(len(ev.Text)); err != nil {
			return err
		}
		t.args.WriteString(ev.Text)
		if t.custom {
			// A custom tool's Chat arguments are the fixed `{"input": ...}`
			// wrapper. The wrapper is decoded only when the call completes, so
			// one custom input delta and done frame are emitted then.
			return nil
		}
		return e.emit("response.function_call_arguments.delta", func(o *ordered) {
			o.set("item_id", t.itemID).set("output_index", t.outputIndex).set("delta", ev.Text)
		})
	case EventUsage:
		e.usage = e.usage.merge(ev.Usage)
	case EventFinish:
		e.finish = ev.Finish
	case EventPhase:
		return e.updatePhase(ev)
	default:
		return errorf(CodeStreamProtocol, "stream event is not recognized")
	}
	return nil
}

// updatePhase applies later assistant-message metadata to the item opened under
// the same upstream id. It never creates, reopens or duplicates an item whose
// text was already emitted.
func (e *responsesStreamEncoder) updatePhase(ev Event) error {
	if !ev.HasPhase || ev.ID == "" {
		return errorf(CodeStreamProtocol, "phase update is incomplete")
	}
	if e.open == "message" && e.sourceID == ev.ID {
		return e.updateOpenPhase(ev)
	}
	if index, ok := e.sourceSlots[ev.ID]; ok {
		item, done := e.output[index].(*ordered)
		if !done || item.value("type") != "message" || index < e.nextDone {
			return errorf(CodeStreamProtocol, "phase update conflicts with a stream item")
		}
		if err := e.hold(len("phase") + len(ev.Phase)); err != nil {
			return err
		}
		setMessagePhase(item, ev.Phase, ev.PhaseNull)
	}
	return nil
}

func (e *responsesStreamEncoder) updateOpenPhase(ev Event) error {
	if !ev.HasPhase || (e.hasPhase && e.phase == ev.Phase && e.phaseNull == ev.PhaseNull) {
		return nil
	}
	if err := e.hold(len("phase") + len(ev.Phase)); err != nil {
		return err
	}
	e.phase, e.hasPhase, e.phaseNull = ev.Phase, true, ev.PhaseNull
	return nil
}

func (e *responsesStreamEncoder) openItem(kind string, ev Event) error {
	sourceID := ev.ID
	if e.open == kind {
		switch kind {
		case "message":
			samePhase := e.phase == ev.Phase && e.hasPhase == ev.HasPhase && e.phaseNull == ev.PhaseNull
			if e.sourceID == sourceID && (sourceID != "" || samePhase) {
				return e.updateOpenPhase(ev)
			}
		case "reasoning":
			// Summary deltas and the sealed item share one upstream reasoning
			// item. A different non-empty id starts a new block.
			if sourceID == "" || sourceID == e.sourceID {
				return nil
			}
		}
	}
	if _, seen := e.sourceSlots[sourceID]; seen {
		return errorf(CodeStreamProtocol, "stream item cannot be reopened")
	}
	if err := e.checkSourceOrder(ev); err != nil {
		return err
	}
	if err := e.closeItem(); err != nil {
		return err
	}
	if err := e.closeToolsBeforeItem(); err != nil {
		return err
	}
	if err := e.hold(responsesRetainedItemCost + len(sourceID)); err != nil {
		return err
	}
	e.open, e.index, e.text = kind, len(e.output), strings.Builder{}
	e.phase, e.hasPhase, e.phaseNull = "", false, false
	e.sourceID, e.opaque = sourceID, ""
	if sourceID != "" {
		e.sourceSlots[sourceID] = e.index
	}
	e.output = append(e.output, nil)
	if kind == "message" {
		if err := e.updateOpenPhase(ev); err != nil {
			return err
		}
		e.itemID = sourceID
		if e.itemID == "" {
			e.itemID = newID("msg_")
		}
		if err := e.emit("response.output_item.added", func(o *ordered) {
			item := obj().set("type", "message").set("id", e.itemID).
				set("status", "in_progress").set("role", "assistant")
			e.setPhase(item)
			o.set("output_index", e.index).set("item", item.set("content", []any{}))
		}); err != nil {
			return err
		}
		return e.emit("response.content_part.added", func(o *ordered) {
			o.set("item_id", e.itemID).set("output_index", e.index).set("content_index", 0).
				set("part", obj().set("type", "output_text").set("text", "").set("annotations", []any{}))
		})
	}
	e.itemID = sourceID
	if e.itemID == "" {
		e.itemID = newID("rs_")
	}
	if err := e.emit("response.output_item.added", func(o *ordered) {
		o.set("output_index", e.index).set("item", obj().set("type", "reasoning").set("id", e.itemID).set("summary", []any{}))
	}); err != nil {
		return err
	}
	return e.emit("response.reasoning_summary_part.added", func(o *ordered) {
		o.set("item_id", e.itemID).set("output_index", e.index).set("summary_index", 0).
			set("part", obj().set("type", "summary_text").set("text", ""))
	})
}

func (e *responsesStreamEncoder) closeItem() error {
	text := e.text.String()
	switch e.open {
	case "message":
		part := obj().set("type", "output_text").set("text", text).set("annotations", []any{})
		if err := e.emit("response.output_text.done", func(o *ordered) {
			o.set("item_id", e.itemID).set("output_index", e.index).set("content_index", 0).set("text", text)
		}); err != nil {
			return err
		}
		if err := e.emit("response.content_part.done", func(o *ordered) {
			o.set("item_id", e.itemID).set("output_index", e.index).set("content_index", 0).set("part", part)
		}); err != nil {
			return err
		}
		item := obj().set("type", "message").set("id", e.itemID).set("status", "completed").
			set("role", "assistant")
		e.setPhase(item)
		item.set("content", []any{part})
		e.output[e.index] = item
	case "reasoning":
		part := obj().set("type", "summary_text").set("text", text)
		if err := e.emit("response.reasoning_summary_text.done", func(o *ordered) {
			o.set("item_id", e.itemID).set("output_index", e.index).set("summary_index", 0).set("text", text)
		}); err != nil {
			return err
		}
		if err := e.emit("response.reasoning_summary_part.done", func(o *ordered) {
			o.set("item_id", e.itemID).set("output_index", e.index).set("summary_index", 0).set("part", part)
		}); err != nil {
			return err
		}
		item := obj().set("type", "reasoning").set("id", e.itemID).set("summary", []any{part})
		if e.opaque != "" {
			item.set("encrypted_content", e.opaque)
		}
		e.output[e.index] = item
	}
	e.open = ""
	return e.emitDone(false)
}

func (e *responsesStreamEncoder) closeTools() error {
	return e.closeToolsInternal(false)
}

// closeToolsBeforeItem preserves an open custom tool across an interleaved
// text or reasoning item. Its Chat wrapper is only complete at the source
// terminal, while an ordinary function call keeps the historical close-at-next-
// item behavior.
func (e *responsesStreamEncoder) closeToolsBeforeItem() error {
	return e.closeToolsInternal(true)
}

// customCallTerminalError marks a failed custom input close, not a generic
// failure while assembling terminal frames.
type customCallTerminalError struct{ error }

func (e *customCallTerminalError) Unwrap() error { return e.error }

func (e *responsesStreamEncoder) closeToolsInternal(keepCustom bool) error {
	for _, index := range e.toolOrd {
		t := e.tools[index]
		if !t.open || (keepCustom && t.custom) {
			continue
		}
		t.open = false
		args := t.args.String()
		if t.custom {
			input, err := responsesCustomInput(args)
			if err != nil {
				return &customCallTerminalError{err}
			}
			if err := e.emit("response.custom_tool_call_input.delta", func(o *ordered) {
				o.set("item_id", t.itemID).set("output_index", t.outputIndex).set("delta", input)
			}); err != nil {
				return &customCallTerminalError{err}
			}
			if err := e.emit("response.custom_tool_call_input.done", func(o *ordered) {
				o.set("item_id", t.itemID).set("output_index", t.outputIndex).set("input", input)
			}); err != nil {
				return &customCallTerminalError{err}
			}
			item := responsesCustomItem(t.itemID, t.callID, t.name, t.namespace, input, "completed")
			e.output[t.outputIndex] = item
			continue
		}
		if err := e.emit("response.function_call_arguments.done", func(o *ordered) {
			o.set("item_id", t.itemID).set("output_index", t.outputIndex).set("arguments", args)
		}); err != nil {
			return err
		}
		item := responsesCallItem(t.itemID, t.callID, t.name, t.namespace, args, "completed")
		e.output[t.outputIndex] = item
	}
	return e.emitDone(false)
}

// responsesImageItem spells one assistant output image item. The added frame
// omits result; the done frame carries the bare base64 payload.
func responsesImageOutputItem(itemID, result, status string) *ordered {
	item := obj().set("type", "image_generation_call").set("id", itemID).set("status", status)
	if result != "" {
		item.set("result", result)
	}
	return item
}

// addImage emits added and done adjacently, leaving open tools untouched.
func (e *responsesStreamEncoder) addImage(ev Event) error {
	if err := e.hold(responsesRetainedItemCost + len(ev.ImageData) + len(ev.ImageMediaType)); err != nil {
		return err
	}
	index := len(e.output)
	e.output = append(e.output, nil)
	itemID := newID("ig_")
	if err := e.emit("response.output_item.added", func(o *ordered) {
		o.set("output_index", index).set("item", responsesImageOutputItem(itemID, "", "in_progress"))
	}); err != nil {
		return err
	}
	item := responsesImageOutputItem(itemID, ev.ImageData, "completed")
	e.output[index] = item
	if err := e.emit("response.output_item.done", func(o *ordered) {
		o.set("output_index", index).set("item", item)
	}); err != nil {
		return err
	}
	e.markEarlyDone(index)
	return nil
}

// addImageNotice emits one fixed text notice for an image source the target
// cannot return: an HTTPS/http reference or an unsupported inline format. It
// carries a real output_text.delta so streaming clients observe the text, and
// it never contains the source URL or payload.
func (e *responsesStreamEncoder) addImageNotice() error {
	if e.imageNotice {
		return nil
	}
	e.imageNotice = true
	const notice = "An image was generated, but this interface cannot return it."
	if err := e.hold(responsesRetainedItemCost + len(notice)); err != nil {
		return err
	}
	index := len(e.output)
	e.output = append(e.output, nil)
	itemID := newID("msg_")
	part := obj().set("type", "output_text").set("text", notice).set("annotations", []any{})
	item := obj().set("type", "message").set("id", itemID).set("status", "completed").
		set("role", "assistant").set("content", []any{part})
	e.output[index] = item
	if err := e.emit("response.output_item.added", func(o *ordered) {
		o.set("output_index", index).set("item", obj().set("type", "message").set("id", itemID).
			set("status", "in_progress").set("role", "assistant").set("content", []any{}))
	}); err != nil {
		return err
	}
	if err := e.emit("response.content_part.added", func(o *ordered) {
		o.set("item_id", itemID).set("output_index", index).set("content_index", 0).
			set("part", obj().set("type", "output_text").set("text", "").set("annotations", []any{}))
	}); err != nil {
		return err
	}
	if err := e.emit("response.output_text.delta", func(o *ordered) {
		o.set("item_id", itemID).set("output_index", index).set("content_index", 0).set("delta", notice)
	}); err != nil {
		return err
	}
	if err := e.emit("response.output_text.done", func(o *ordered) {
		o.set("item_id", itemID).set("output_index", index).set("content_index", 0).set("text", notice)
	}); err != nil {
		return err
	}
	if err := e.emit("response.content_part.done", func(o *ordered) {
		o.set("item_id", itemID).set("output_index", index).set("content_index", 0).set("part", part)
	}); err != nil {
		return err
	}
	if err := e.emit("response.output_item.done", func(o *ordered) {
		o.set("output_index", index).set("item", item)
	}); err != nil {
		return err
	}
	e.markEarlyDone(index)
	return nil
}

func (e *responsesStreamEncoder) markEarlyDone(index int) {
	if index == e.nextDone {
		e.nextDone++
		return
	}
	if e.doneEarly == nil {
		e.doneEarly = make(map[int]bool)
	}
	e.doneEarly[index] = true
}

func (e *responsesStreamEncoder) addDone(item *ordered, sourceID string) error {
	if item == nil {
		return nil
	}
	index := len(e.output)
	if sourceID != "" {
		e.sourceSlots[sourceID] = index
	}
	e.output = append(e.output, item)
	if err := e.emit("response.output_item.added", func(o *ordered) {
		start := obj().set("type", "reasoning").set("id", item.value("id")).set("summary", []any{})
		o.set("output_index", index).set("item", start)
	}); err != nil {
		return err
	}
	return e.emitDone(false)
}

// responsesCustomItem spells one Responses custom tool call. The free-form
// input is a plain string, not the Chat `{"input": ...}` wrapper.
func responsesCustomItem(itemID, callID, name, namespace, input, status string) *ordered {
	item := obj().set("type", "custom_tool_call").set("id", itemID).set("call_id", callID).
		set("name", name)
	if namespace != "" {
		item.set("namespace", namespace)
	}
	return item.set("input", input).set("status", status)
}

// responsesCustomInput decodes the fixed Chat function arguments that expose a
// Responses custom tool. Invalid JSON and a missing or non-string input follow
// the ordinary streamed tool-argument failure.
func responsesCustomInput(args string) (string, error) {
	object, err := toolArgs(args)
	if err != nil {
		return "", errorf(CodeStreamProtocol, "streamed tool arguments are not one JSON object")
	}
	var wrapper map[string]json.RawMessage
	if err := json.Unmarshal(object, &wrapper); err != nil {
		return "", errorf(CodeStreamProtocol, "streamed tool arguments are not one JSON object")
	}
	input, err := decodeString(wrapper["input"], "custom tool input")
	if err != nil {
		return "", errorf(CodeStreamProtocol, "custom tool input must be a string")
	}
	return input, nil
}

// Release done items in slot order. Native messages can receive phase changes
// through the final snapshot, and a reasoning summary can close before its
// sealed content arrives. Clients may replay item.done rather than the snapshot.
func (e *responsesStreamEncoder) emitDone(final bool) error {
	for e.nextDone < len(e.output) {
		if e.doneEarly[e.nextDone] {
			delete(e.doneEarly, e.nextDone)
			e.nextDone++
			continue
		}
		item, ok := e.output[e.nextDone].(*ordered)
		if !ok {
			break
		}
		id, _ := item.value("id").(string)
		if index, native := e.sourceSlots[id]; !final && native && index == e.nextDone && item.value("encrypted_content") == nil {
			break
		}
		if err := e.emit("response.output_item.done", func(o *ordered) { o.set("output_index", e.nextDone).set("item", item) }); err != nil {
			return err
		}
		e.nextDone++
	}
	return nil
}

func (e *responsesStreamEncoder) end() error {
	if err := e.closeItem(); err != nil {
		return err
	}
	if err := e.closeTools(); err != nil {
		return err
	}
	if e.finish == "" {
		return errorf(CodeStreamTruncated, "stream ended without a finish reason")
	}
	if err := e.emitDone(true); err != nil {
		return err
	}
	final := responsesEnvelope(e.id, e.model, e.created, e.finish, e.output, e.usage)
	kind := "response.completed"
	if status, _ := responsesStatus(e.finish); status == "incomplete" {
		kind = "response.incomplete"
	}
	return e.emit(kind, func(o *ordered) { o.set("response", final) })
}

func (e *responsesStreamEncoder) fail(info ErrorInfo) {
	_ = e.emit("error", func(o *ordered) {
		o.set("code", info.Type).set("message", info.Message).set("param", nil)
	})
}

func (e *responsesStreamEncoder) take() []byte { return e.out.take() }
