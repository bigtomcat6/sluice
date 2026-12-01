package protocol

import (
	"strings"
	"unicode/utf8"
)

// Only one native Part is assembled. Text chunks are borrowed, not joined;
// the final native frame is sized/reserved before its single allocation.
func (e *geminiStreamEncoder) encodeNativePart(ev Event) error {
	if len(e.calls) != 0 {
		return unsupportedf("native parts cannot interleave with converted calls")
	}
	if e.nativePart == nil {
		e.nativePart, e.nativeEvent = ev.GeminiPart, ev
	} else if e.nativePart != ev.GeminiPart {
		return errorf(CodeStreamProtocol, "native part changed before completion")
	}
	switch ev.Kind {
	case EventText, EventThinking, EventToolArgs:
		e.nativeBytes += len(ev.Text)
		if e.nativeBytes > maxFrameBytes {
			return errorf(CodeFrameTooLarge, "native part exceeds the size limit")
		}
		e.nativeText = append(e.nativeText, ev.Text)
		if ev.Kind == EventToolArgs {
			e.args.total += len(ev.Text)
			if e.args.total > maxAccumulatedBytes {
				return errorf(CodeOutputTooLarge, "streamed tool arguments exceed the size limit")
			}
		}
	case EventToolStart, EventSignature:
	default:
		return errorf(CodeStreamProtocol, "event cannot belong to a native part")
	}
	if !ev.PartEnd {
		return nil
	}
	p := e.nativePart
	args := ""
	if e.nativeEvent.Kind == EventToolStart && p.HasArgs {
		if len(e.nativeText) == 1 {
			args = e.nativeText[0]
		} else {
			if err := p.Reserve(e.nativeBytes); err != nil {
				return err
			}
			defer p.Release(e.nativeBytes)
			args = strings.Join(e.nativeText, "")
		}
		// The parser's byte representation is reserved before conversion too.
		if err := p.Reserve(len(args)); err != nil {
			return err
		}
		defer p.Release(len(args))
		if !strings.HasPrefix(strings.TrimSpace(args), "{") || checkDocument([]byte(args), maxFrameBytes) != nil {
			return errorf(CodeStreamProtocol, "native tool arguments are not one JSON object")
		}
	}
	w := nativePartJSON{measure: true}
	e.writeNativePart(&w, args)
	if w.size > maxFrameBytes {
		return errorf(CodeFrameTooLarge, "native output event exceeds the size limit")
	}
	if err := p.Reserve(w.size); err != nil {
		return err
	}
	e.nativeWireBytes, e.nativeBudget = w.size, p
	w = nativePartJSON{data: make([]byte, 0, w.size)}
	e.writeNativePart(&w, args)
	e.nativeOutput = w.data
	e.nativePart, e.nativeText, e.nativeBytes = nil, nil, 0
	e.nativeEvent = Event{}
	return nil
}

func (e *geminiStreamEncoder) writeNativePart(w *nativePartJSON, args string) {
	p, ev := e.nativePart, e.nativeEvent
	w.raw("data: ")
	w.raw(`{"candidates":[{"index":0,"content":{"role":"model","parts":[{`)
	comma := false
	field := func(name string) {
		if comma {
			w.raw(",")
		}
		comma = true
		w.raw(name)
		w.raw(":")
	}
	if ev.Kind == EventToolStart {
		field(`"functionCall"`)
		w.raw("{")
		if p.HasID {
			w.raw(`"id":`)
			w.str(ev.ID)
			w.raw(",")
		}
		w.raw(`"name":`)
		w.str(ev.Name)
		if p.HasArgs {
			w.raw(`,"args":`)
			w.raw(args)
		}
		w.raw("}")
	} else {
		if p.HasText {
			field(`"text"`)
			w.fragments(e.nativeText)
		}
		if p.HasThought {
			field(`"thought"`)
			if p.Thought {
				w.raw("true")
			} else {
				w.raw("false")
			}
		}
	}
	if p.HasSignature {
		field(`"thoughtSignature"`)
		w.str(ev.Signature)
	}
	w.raw(`}]}}]`)
	if e.model != "" {
		w.raw(`,"modelVersion":`)
		w.str(e.model)
	}
	if e.id != "" {
		w.raw(`,"responseId":`)
		w.str(e.id)
	}
	w.raw("}\n\n")
}

// This small writer has a sizing pass and a writing pass over the same spans.
// Unlike marshal/outbuf.take it needs no full quoted/body/output copies.
type nativePartJSON struct {
	data    []byte
	size    int
	measure bool
}

func (w *nativePartJSON) raw(s string) {
	w.size += len(s)
	if !w.measure {
		w.data = append(w.data, s...)
	}
}

func (w *nativePartJSON) str(s string) { w.fragments([]string{s}) }

func (w *nativePartJSON) fragments(parts []string) {
	w.raw(`"`)
	const hex = "0123456789abcdef"
	for _, s := range parts {
		start := 0
		for i := 0; i < len(s); {
			c, size, escape := s[i], 1, ""
			switch c {
			case '"':
				escape = `\"`
			case '\\':
				escape = `\\`
			case '\b':
				escape = `\b`
			case '\f':
				escape = `\f`
			case '\n':
				escape = `\n`
			case '\r':
				escape = `\r`
			case '\t':
				escape = `\t`
			default:
				if c >= utf8.RuneSelf {
					r, n := utf8.DecodeRuneInString(s[i:])
					size = n
					if r == '\u2028' {
						escape = `\u2028`
					}
					if r == '\u2029' {
						escape = `\u2029`
					}
				}
			}
			if escape != "" || c < 0x20 {
				w.raw(s[start:i])
				if escape != "" {
					w.raw(escape)
				} else {
					w.raw(`\u00`)
					w.raw(hex[c>>4 : (c>>4)+1])
					w.raw(hex[c&15 : (c&15)+1])
				}
				start = i + size
			}
			i += size
		}
		w.raw(s[start:])
	}
	w.raw(`"`)
}
