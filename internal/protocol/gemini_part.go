package protocol

import "encoding/json"

func decodeGeminiStreamPart(raw json.RawMessage, l *losses) (Part, *GeminiPart, error) {
	o, err := decodeObject(raw, "part")
	if err != nil {
		return Part{}, nil, err
	}
	meta := &GeminiPart{HasText: o.has("text"), HasThought: o.has("thought"), HasSignature: o.has("thoughtSignature")}
	for _, key := range []string{"text", "thought", "thoughtSignature"} {
		if value, ok := o[key]; ok && isNull(value) {
			return Part{}, nil, unsupportedf("native part null fields cannot be preserved")
		}
	}
	if len(o) == 0 {
		return Part{Kind: PartText}, meta, nil
	}
	p, _, err := decodeGeminiPartObject(o, l, meta, geminiOutputBoundary)
	if err != nil {
		return Part{}, nil, err
	}
	if p.Kind == PartText && !meta.HasText && len(restOf(o, "thought", "thoughtSignature")) != 0 {
		return Part{}, nil, unsupportedf("signature-only part contains an unsupported field")
	}
	if meta.HasThought {
		meta.Thought, err = decodeBool(o["thought"], "thought")
		if err != nil {
			return Part{}, nil, err
		}
	}
	return p, meta, nil
}

// GeminiPart identifies an occurrence, including empty elements, and remembers
// only the field presence needed to reconstruct it. Frame/Position are local
// boundaries, not evidence of logical text identity between native frames.
// Position -1 carries only a control frame's input budget, not a Part.
type GeminiPart struct {
	Frame, Position int
	More            bool
	HasText         bool
	HasThought      bool
	Thought         bool
	HasID           bool
	HasArgs         bool
	HasSignature    bool
	budget          *geminiPartBudget
	held            int
}

const maxGeminiActivityBytes = 2 << 20

// Parts from one frame share its borrowed input and decoded strings. The
// synchronous restore/encode/write consumer never retains a whole stream.
type geminiPartBudget struct{ held int }

func (p *GeminiPart) Reserve(n int) error {
	if p == nil || p.budget == nil || n < 0 || n > maxGeminiActivityBytes-p.budget.held {
		return errorf(CodeOutputTooLarge, "native part activity exceeds the size limit")
	}
	p.budget.held += n
	p.held += n
	return nil
}

func (p *GeminiPart) Release(n int) {
	if p != nil && p.budget != nil {
		p.budget.held -= n
		p.held -= n
	}
}

// ReleaseRestored ends the previous synchronous restore/encode/write operation.
// Do not call while that output is still being consumed.
func (p *GeminiPart) ReleaseRestored() {
	if p != nil {
		p.Release(p.held)
	}
}

// UnsignedFragment frames a released candidate tail without borrowing any
// native signature or changing the source Part's field presence.
func (p *GeminiPart) UnsignedFragment(thinking bool) *GeminiPart {
	return &GeminiPart{Frame: p.Frame, Position: 0, HasText: true, HasThought: thinking, Thought: thinking, budget: p.budget}
}
