package gateway

import (
	"sluice/internal/privacy"
	"sluice/internal/protocol"
)

type nativeGeminiRestore struct {
	last, current *protocol.GeminiPart
	key           privacy.ChannelKey
	active        map[string]privacy.ChannelKey
	possible      map[privacy.ChannelKey]bool
}

func (r *nativeRestore) pushGeminiPart(ev protocol.Event) ([]nativeRestoredEvent, error) {
	if r.terminal {
		return nil, errPrivacyRestore
	}
	g, p := &r.gemini, ev.GeminiPart
	if g.active == nil {
		g.active = make(map[string]privacy.ChannelKey)
		g.possible = make(map[privacy.ChannelKey]bool)
	}
	tool := ev.Kind == protocol.EventToolStart || ev.Kind == protocol.EventToolArgs
	field := privacy.FieldContent
	if ev.Kind == protocol.EventThinking {
		field = privacy.FieldReasoning
	}
	var prefix []nativeRestoredEvent
	if g.current != p {
		key := privacy.ChannelKey{Choice: ev.ItemIndex, Field: field}
		if tool {
			key = nativeRestoreChannel(protocol.Event{Kind: protocol.EventToolArgs, Index: ev.Index})
		} else {
			// Same-frame elements are explicit independent boundaries. Empty or
			// signature-only elements cannot erase a prior possible association.
			independent := p.Position > 0 && ev.Text != ""
			if independent {
				g.active = make(map[string]privacy.ChannelKey)
			} else if p.Position == 0 {
				if active, ok := g.active[field]; ok {
					key = active
				}
			}
			// Switching fields must release the previous tail without joining it
			// to this part. Keep its taint/signature marker as a possible domain.
			for _, pending := range r.restorer.Pending() {
				if pending == key {
					continue
				}
				out, err := r.drainGeminiKey(pending, p)
				if err != nil {
					return nil, err
				}
				prefix = append(prefix, out...)
			}
			if !independent {
				for possible := range g.possible {
					if r.signed[possible] {
						r.signed[key] = true
					}
				}
			}
			if _, exists := r.used[key]; !exists {
				if len(r.used) >= maxNativeRestoreChannels {
					return nil, errPrivacyRestore
				}
				r.used[key] = struct{}{}
			}
			g.active[field], g.possible[key] = key, true
		}
		g.current, g.key = p, key
	}
	key := g.key
	if ev.Signature != "" {
		if !tool && (p.Position == 0 || ev.Text == "") {
			for possible := range g.possible {
				if r.rewritten[possible] {
					return nil, errPrivacyRestore
				}
				r.signed[possible] = true
			}
		}
		if r.rewritten[key] {
			return nil, errPrivacyRestore
		}
		r.signed[key] = true
	}
	if ev.Kind == protocol.EventSignature {
		for _, pending := range r.restorer.Pending() {
			if !g.possible[pending] {
				continue
			}
			out, err := r.drainGeminiKey(pending, p)
			if err != nil {
				return nil, err
			}
			prefix = append(prefix, out...)
		}
		return append(prefix, nativeRestoredEvent{Event: ev}), nil
	}
	if ev.Kind == protocol.EventToolStart {
		return append(prefix, nativeRestoredEvent{Event: ev}), nil
	}
	if _, exists := r.used[key]; !exists {
		if len(r.used) >= maxNativeRestoreChannels {
			return nil, errPrivacyRestore
		}
		r.used[key] = struct{}{}
	}
	out := make([]nativeRestoredEvent, 0, 1)
	ev.PartEnd = false
	emit := func(result privacy.TextResult) error { return r.appendRestored(ev, key, result, &out) }
	if err := r.restorer.PushWithBudget(key, ev.Text, p, emit); err != nil {
		return nil, err
	}
	// A signature seals this exact native Part. A later same-frame element is
	// also an explicit boundary, so neither may lend its tail to the next part.
	if p.More || ev.Signature != "" || tool {
		if err := r.restorer.DrainWithBudget(key, p, emit); err != nil {
			return nil, err
		}
	}
	if key.Field == privacy.FieldContent && ev.Text != "" && !r.answerTextSeen {
		// No content text was emitted for this part: restoration withheld it
		// as a candidate tail.
		r.firstTextDeferred = true
	}
	if len(out) == 0 {
		ev.Text = ""
		out = append(out, nativeRestoredEvent{Event: ev})
	}
	out[len(out)-1].Event.PartEnd = true
	return append(prefix, out...), nil
}

func (r *nativeRestore) drainGeminiKey(key privacy.ChannelKey, budget *protocol.GeminiPart) ([]nativeRestoredEvent, error) {
	ev := nativeRestoreEventForKey(key)
	ev.Origin, ev.GeminiPart = protocol.Gemini, budget.UnsignedFragment(ev.Kind == protocol.EventThinking)
	var out []nativeRestoredEvent
	err := r.restorer.DrainWithBudget(key, budget, func(result privacy.TextResult) error { return r.appendRestored(ev, key, result, &out) })
	if len(out) > 0 {
		out[len(out)-1].Event.PartEnd = true
	}
	return out, err
}
