package session

import (
	"sort"
	"time"

	"sluice/internal/configured"
)

const maxImageRefusals = 1024

// ImageRefusal is a memory-only fact about one current local instance, not a
// health or selection state. Core restart clears it.
type ImageRefusal struct {
	Provider       string
	Model          string
	UpstreamModel  string
	FirstRefusedAt time.Time
}

// Thinking evidence follows the wire identity; image evidence must also
// distinguish two local aliases of that same wire model.
type imageTargetKey struct {
	learnedTargetKey
	model string
}

// All image generations and refusal entries share Runtime.learned.mu with
// publication, so validating a generation and writing its evidence is atomic.
type imageEvidence struct {
	generation map[imageTargetKey]uint64
	next       uint64
	refusals   map[imageTargetKey]time.Time
	order      []imageTargetKey
}

func (e *imageEvidence) seedLocked(view *configured.View) {
	active := make(map[imageTargetKey]uint64)
	if view != nil && view.Graph() != nil {
		for _, provider := range view.Graph().Providers() {
			for local, model := range provider.Models {
				for _, api := range declaredProtocolAPIs(provider) {
					wire, ok := learnedKeyForParts(provider.ID, provider.BaseURL, model.WireModel, api, provider.ThinkingStyle)
					if !ok {
						continue
					}
					key := imageTargetKey{learnedTargetKey: wire, model: local}
					gen := e.generation[key]
					if gen == 0 {
						e.next++
						gen = e.next
					}
					active[key] = gen
				}
			}
		}
	}
	e.generation = active
	kept := e.order[:0]
	for _, key := range e.order {
		if active[key] != 0 {
			kept = append(kept, key)
		} else {
			delete(e.refusals, key)
		}
	}
	clear(e.order[len(kept):])
	e.order = kept
}

func (e *imageEvidence) captureLocked(key imageTargetKey, learned *LearnedTargetEvidence) *LearnedTargetEvidence {
	gen := e.generation[key]
	if gen == 0 {
		return learned
	}
	var snapshot LearnedTargetEvidence
	if learned != nil {
		snapshot = *learned
	}
	snapshot.imageKey, snapshot.imageGen = key, gen
	return &snapshot
}

// RecordImageRefusal records the first refusal of the exact still-live
// instance observed at admission. Late completions never change a new entry.
func (r *Router) RecordImageRefusal(target configured.Upstream, route configured.Route, upstreamModel string, snapshot *LearnedTargetEvidence) bool {
	if r == nil || r.runtime == nil || target.Provider != route.ProviderID || target.Model != route.ModelID || upstreamModel != route.UpstreamModel || snapshot == nil || snapshot.imageGen == 0 {
		return false
	}
	wire, ok := learnedKeyFor(route)
	key := imageTargetKey{learnedTargetKey: wire, model: target.Model}
	if !ok || key != snapshot.imageKey {
		return false
	}
	now := r.now().UTC()
	if now.IsZero() {
		now = time.Now().UTC()
	}
	r.runtime.learned.mu.Lock()
	defer r.runtime.learned.mu.Unlock()
	e := &r.runtime.image
	if e.generation[key] != snapshot.imageGen || !e.refusals[key].IsZero() {
		return false
	}
	if e.refusals == nil {
		e.refusals = make(map[imageTargetKey]time.Time)
	}
	if len(e.order) == maxImageRefusals {
		delete(e.refusals, e.order[0])
		e.order = e.order[1:]
	}
	e.refusals[key] = now
	e.order = append(e.order, key)
	return true
}

func (r *Router) ImageRefused(route configured.Route, fences ...*EligibilityFence) bool {
	if r == nil || r.runtime == nil {
		return false
	}
	snapshot := r.eligibilitySnapshot(route, fences...)
	if snapshot == nil || snapshot.imageGen == 0 {
		return false
	}
	r.runtime.learned.mu.Lock()
	defer r.runtime.learned.mu.Unlock()
	e := &r.runtime.image
	return e.generation[snapshot.imageKey] == snapshot.imageGen && !e.refusals[snapshot.imageKey].IsZero()
}

// ImageRefusals returns a detached, stable copy of the current instances.
func (r *Router) ImageRefusals() []ImageRefusal {
	if r == nil || r.runtime == nil {
		return nil
	}
	r.runtime.learned.mu.Lock()
	out := make([]ImageRefusal, 0, len(r.runtime.image.refusals))
	for key, at := range r.runtime.image.refusals {
		out = append(out, ImageRefusal{Provider: key.provider, Model: key.model, UpstreamModel: key.wire, FirstRefusedAt: at})
	}
	r.runtime.learned.mu.Unlock()
	sort.Slice(out, func(i, j int) bool {
		if out[i].Provider != out[j].Provider {
			return out[i].Provider < out[j].Provider
		}
		return out[i].Model < out[j].Model
	})
	return out
}
