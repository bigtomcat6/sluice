package gateway

import (
	"sort"

	"sluice/internal/privacy"
	"sluice/internal/protocol"
)

// The incremental restoration budget is shared by every protocol's standard
// events. One push may hold its source fragment plus the restored output it
// produces; a single emitted block stays at or below the privacy chunk bound.
const (
	maxNativeRestoreChannels    = 128
	maxNativeRestoreActiveBytes = 2 << 20
	maxNativeRestoreBlockBytes  = 512 << 10
)

// nativeRestore adapts standard protocol events to the existing privacy
// Restorer. It owns no mapping table and no network state: every channel is
// request-local and every restored event remains a standard event for the
// client encoder.
type nativeRestore struct {
	restorer *privacy.Restorer
	used     map[privacy.ChannelKey]struct{}
	// rewritten records channels whose output a restoration changed. A later
	// same-protocol signature must not claim that rewritten content.
	rewritten map[privacy.ChannelKey]bool
	// lastContent associates the last content event with its item so a Gemini
	// thoughtSignature is checked against the part it actually follows.
	lastContent map[int]privacy.ChannelKey
	// Responses completion metadata refers to the original item even when
	// restoration deferred its last text fragment.
	responsesEvents map[privacy.ChannelKey]protocol.Event
	// answerTextSeen is true once a non-empty content fragment was emitted.
	answerTextSeen bool
	// firstTextDeferred records that a non-empty content event emitted no text
	// before any content text was delivered, so the first delivered answer text
	// is later than the upstream event that carried it.
	firstTextDeferred bool
	failed            bool
	finished          bool
	terminal          bool
	signed            map[privacy.ChannelKey]bool
	gemini            nativeGeminiRestore
}

// nativeRestoredEvent pairs one emitted standard event with the canonical
// replacement counts completed inside that exact output. The relay commits the
// counts only after the output carrying them was actually written.
type nativeRestoredEvent struct {
	Event    protocol.Event
	Restored map[string]uint64
}

// newNativeRestore returns a restoration adapter over one Prepared request's
// restorer. A nil restorer keeps events unchanged, matching a privacy-exempt
// request that has no mapping.
func newNativeRestore(restorer *privacy.Restorer) *nativeRestore {
	return &nativeRestore{
		restorer:    restorer,
		used:        make(map[privacy.ChannelKey]struct{}),
		rewritten:   make(map[privacy.ChannelKey]bool),
		lastContent: make(map[int]privacy.ChannelKey),
		signed:      make(map[privacy.ChannelKey]bool),
	}
}

// push restores one decoded upstream event and returns the client events for
// it. It is the compatibility wrapper for callers that need only events.
func (r *nativeRestore) push(ev protocol.Event) ([]protocol.Event, error) {
	outputs, err := r.pushTracked(ev)
	if err != nil {
		return nil, err
	}
	return nativeRestoreEvents(outputs), nil
}

// pushTracked restores one decoded upstream event and returns each client event
// with the counts completed inside that exact output. Text, reasoning and one
// tool's arguments each have an independent channel; metadata and terminal
// events pass through in order.
func (r *nativeRestore) pushTracked(ev protocol.Event) ([]nativeRestoredEvent, error) {
	if r == nil {
		return []nativeRestoredEvent{{Event: ev}}, nil
	}
	if r.finished || r.failed {
		return nil, errPrivacyRestore
	}
	if r.restorer == nil {
		if ev.Kind == protocol.EventFinish {
			r.terminal = true
		}
		return []nativeRestoredEvent{{Event: ev}}, nil
	}
	if r.gemini.last != nil {
		r.gemini.last.ReleaseRestored()
	}
	if ev.GeminiPart != nil {
		r.gemini.last = ev.GeminiPart
		if ev.GeminiPart.Position >= 0 {
			out, err := r.pushGeminiPart(ev)
			if err != nil {
				r.failed = true
				return nil, errPrivacyRestore
			}
			return out, nil
		}
	}
	budget := privacy.NewRestoreBudget(maxNativeRestoreActiveBytes)
	if err := budget.Reserve(len(ev.Text) + len(ev.Signature) + len(ev.ID) + len(ev.Name) + len(ev.Model) + len(ev.StopSequence)); err != nil {
		r.failed = true
		return nil, errPrivacyRestore
	}
	switch ev.Kind {
	case protocol.EventText, protocol.EventThinking, protocol.EventToolArgs:
		if r.terminal {
			r.failed = true
			return nil, errPrivacyRestore
		}
		if ev.Text == "" {
			return []nativeRestoredEvent{{Event: ev}}, nil
		}
		key := nativeRestoreChannel(ev)
		if _, exists := r.used[key]; !exists {
			if len(r.used) >= maxNativeRestoreChannels {
				r.failed = true
				return nil, errPrivacyRestore
			}
			r.used[key] = struct{}{}
		}
		if ev.Kind == protocol.EventText || ev.Kind == protocol.EventThinking {
			r.lastContent[ev.ItemIndex] = key
			if ev.Origin == protocol.OpenAIResponses && ev.ID != "" {
				if r.responsesEvents == nil {
					r.responsesEvents = make(map[privacy.ChannelKey]protocol.Event)
				}
				identity := ev
				identity.Text = ""
				r.responsesEvents[key] = identity
			}
		}
		return r.pushText(ev, key, budget)
	case protocol.EventSignature:
		// A signature follows the content it belongs to. Release any retained
		// tail first, then reject the signature if that drain or an earlier push
		// restored content the signature would claim unchanged.
		out, err := r.drain(budget)
		if err != nil {
			return nil, err
		}
		if r.signatureCoversRestored(ev) {
			r.failed = true
			return nil, errPrivacyRestore
		}
		return append(out, nativeRestoredEvent{Event: ev}), nil
	case protocol.EventOpaque, protocol.EventPhase:
		// Deliver any retained text before its opaque item or phase update.
		out, err := r.drain(budget)
		if err != nil {
			return nil, err
		}
		return append(out, nativeRestoredEvent{Event: ev}), nil
	case protocol.EventFinish:
		var activity privacy.RestoreActivityBudget = budget
		if r.gemini.last != nil {
			activity = r.gemini.last
		}
		out, err := r.flush(activity)
		if err != nil {
			return nil, err
		}
		r.terminal = true
		return append(out, nativeRestoredEvent{Event: ev}), nil
	default:
		return []nativeRestoredEvent{{Event: ev}}, nil
	}
}

// finish releases a legal stream's remaining candidate tails. It is the
// compatibility wrapper for callers that need only events.
func (r *nativeRestore) finish() ([]protocol.Event, error) {
	outputs, err := r.finishTracked()
	if err != nil {
		return nil, err
	}
	return nativeRestoreEvents(outputs), nil
}

// finishTracked releases a legal stream's remaining candidate tails. It never
// flushes after a failed push, so an error cannot be hidden behind a fabricated
// tail or terminal event.
func (r *nativeRestore) finishTracked() ([]nativeRestoredEvent, error) {
	if r == nil {
		return nil, nil
	}
	if r.failed {
		return nil, errPrivacyRestore
	}
	if r.finished || r.restorer == nil {
		r.finished = true
		return nil, nil
	}
	r.finished = true
	if r.gemini.last != nil {
		r.gemini.last.ReleaseRestored()
		return r.flush(r.gemini.last)
	}
	return r.flush(privacy.NewRestoreBudget(maxNativeRestoreActiveBytes))
}

// nativeRestoreEvents strips the count wrapper for compatibility callers.
func nativeRestoreEvents(outputs []nativeRestoredEvent) []protocol.Event {
	if len(outputs) == 0 {
		return nil
	}
	events := make([]protocol.Event, len(outputs))
	for i := range outputs {
		events[i] = outputs[i].Event
	}
	return events
}

func nativeRestoreChannel(ev protocol.Event) privacy.ChannelKey {
	switch ev.Kind {
	case protocol.EventText:
		return privacy.ChannelKey{Choice: ev.ItemIndex, Field: privacy.FieldContent}
	case protocol.EventThinking:
		return privacy.ChannelKey{Choice: ev.ItemIndex, Field: privacy.FieldReasoning}
	case protocol.EventToolArgs:
		return privacy.ChannelKey{Choice: 0, ToolIndex: ev.Index, Field: privacy.FieldArguments}
	default:
		return privacy.ChannelKey{}
	}
}

func (r *nativeRestore) pushText(ev protocol.Event, key privacy.ChannelKey, budget *privacy.RestoreBudget) ([]nativeRestoredEvent, error) {
	out := make([]nativeRestoredEvent, 0, 1)
	err := r.restorer.PushWithBudget(key, ev.Text, budget, func(result privacy.TextResult) error {
		return r.appendRestored(ev, key, result, &out)
	})
	if err != nil {
		r.failed = true
		return nil, errPrivacyRestore
	}
	if len(out) == 0 {
		// A fragment wholly retained as a candidate tail carries no
		// client-visible text yet; the event's identity was already delivered
		// by its own metadata event.
		if key.Field == privacy.FieldContent && ev.Text != "" && !r.answerTextSeen {
			r.firstTextDeferred = true
		}
		return nil, nil
	}
	return out, nil
}

// Payload reservations happen inside Restorer, before allocation. Appending an
// event only borrows the already charged output string; it does not copy it.
// A TextResult with empty text but completed replacements still emits its event:
// its counts have no other delivery vehicle, and they stay unconfirmed until the
// relay writes that exact output.
func (r *nativeRestore) appendRestored(ev protocol.Event, key privacy.ChannelKey, result privacy.TextResult, out *[]nativeRestoredEvent) error {
	if len(result.Text) > maxNativeRestoreBlockBytes {
		return errPrivacyRestore
	}
	if len(result.Restored) > 0 {
		if r.signed[key] {
			return errPrivacyRestore
		}
		r.rewritten[key] = true
	}
	if result.Text == "" && len(result.Restored) == 0 {
		return nil
	}
	if key.Field == privacy.FieldContent && result.Text != "" {
		r.answerTextSeen = true
	}
	restored := ev
	restored.Text = result.Text
	*out = append(*out, nativeRestoredEvent{Event: restored, Restored: result.Restored})
	return nil
}

func (r *nativeRestore) drain(budget *privacy.RestoreBudget) ([]nativeRestoredEvent, error) {
	out := make([]nativeRestoredEvent, 0)
	for _, key := range r.channelKeys() {
		ev := r.eventForKey(key)
		err := r.restorer.DrainWithBudget(key, budget, func(result privacy.TextResult) error {
			return r.appendRestored(ev, key, result, &out)
		})
		if err != nil {
			r.failed = true
			return nil, errPrivacyRestore
		}
	}
	return out, nil
}

// signatureCoversRestored reports whether restoration rewrote the slot a
// same-protocol signature claims. Anthropic thinking signatures cover the
// item's thinking content; Gemini thoughtSignatures cover the part whose content event
// preceded them. Channels for other items or fields do not count.
func (r *nativeRestore) signatureCoversRestored(ev protocol.Event) bool {
	switch ev.Origin {
	case protocol.AnthropicMessages:
		return r.rewritten[privacy.ChannelKey{Choice: ev.ItemIndex, Field: privacy.FieldReasoning}]
	case protocol.Gemini:
		key, ok := r.lastContent[ev.ItemIndex]
		return ok && r.rewritten[key]
	default:
		return false
	}
}

func (r *nativeRestore) channelKeys() []privacy.ChannelKey {
	keys := make([]privacy.ChannelKey, 0, len(r.used))
	for key := range r.used {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].Choice != keys[j].Choice {
			return keys[i].Choice < keys[j].Choice
		}
		if keys[i].ToolIndex != keys[j].ToolIndex {
			return keys[i].ToolIndex < keys[j].ToolIndex
		}
		return keys[i].Field < keys[j].Field
	})
	return keys
}

func (r *nativeRestore) flush(budget privacy.RestoreActivityBudget) ([]nativeRestoredEvent, error) {
	if len(r.used) == 0 {
		return nil, nil
	}
	out := make([]nativeRestoredEvent, 0)
	for _, key := range r.channelKeys() {
		ev := r.eventForKey(key)
		if r.gemini.last != nil {
			ev.GeminiPart = r.gemini.last.UnsignedFragment(ev.Kind == protocol.EventThinking)
			ev.Origin = protocol.Gemini
		}
		start := len(out)
		err := r.restorer.FinishWithBudget(key, budget, func(result privacy.TextResult) error {
			return r.appendRestored(ev, key, result, &out)
		})
		if err != nil {
			r.failed = true
			return nil, errPrivacyRestore
		}
		if len(out) > start && ev.GeminiPart != nil {
			out[len(out)-1].Event.PartEnd = true
		}
		delete(r.used, key)
		delete(r.responsesEvents, key)
	}
	return out, nil
}

func (r *nativeRestore) eventForKey(key privacy.ChannelKey) protocol.Event {
	if ev, ok := r.responsesEvents[key]; ok {
		return ev
	}
	return nativeRestoreEventForKey(key)
}

func nativeRestoreEventForKey(key privacy.ChannelKey) protocol.Event {
	ev := protocol.Event{ItemIndex: key.Choice, Index: key.ToolIndex}
	switch key.Field {
	case privacy.FieldContent:
		ev.Kind = protocol.EventText
	case privacy.FieldReasoning:
		ev.Kind = protocol.EventThinking
	case privacy.FieldArguments:
		ev.Kind = protocol.EventToolArgs
	}
	return ev
}
