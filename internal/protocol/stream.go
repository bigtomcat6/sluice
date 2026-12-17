package protocol

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"
	"unicode/utf8"
)

// EventKind identifies one decoded stream occurrence.
type EventKind uint8

const (
	// EventStart opens the response with its protocol identifier and model.
	EventStart EventKind = iota + 1
	EventText
	EventThinking
	EventSignature
	EventOpaque
	EventToolStart
	EventToolArgs
	EventUsage
	EventFinish
	// EventPhase updates the assistant-message phase of an item that was already
	// opened and identified by ID. It carries no content and never opens a new
	// message item; protocols without an assistant phase ignore it.
	EventPhase
	// EventImage is one assistant output image. Exactly one source is set:
	// ImageData with ImageMediaType for inline bytes, or ImageURL for an HTTPS
	// reference. It carries no text; a target that cannot return it uses the
	// fixed notice.
	EventImage
)

// Event is one decoded stream occurrence. ItemIndex identifies a content item
// or block; Index identifies a tool call. They are not interchangeable.
type Event struct {
	Kind      EventKind
	Text      string
	Index     int
	ItemIndex int
	ID        string
	Name      string
	// Namespace is the Responses namespace paired with Name on a function call.
	// It is empty for ordinary flat function tools.
	Namespace string
	// Custom marks a tool call that names a Responses custom tool. A Responses
	// target emits `custom_tool_call` and its input events; other targets keep
	// the ordinary function spelling.
	Custom    bool
	Model     string
	Signature string
	Origin    ID
	Usage     Usage
	Finish    Finish
	// StopSequence names the matched stop sequence when the source reported
	// one.
	StopSequence string
	// GeminiPart is local provenance, not a vendor part ID or permission to
	// merge signed parts. PartEnd closes its restored chunks/tool events.
	GeminiPart *GeminiPart
	PartEnd    bool
	// Phase is the Responses assistant-message phase, with HasPhase
	// distinguishing an explicit null from an absent member. Text events of one
	// message carry the phase so an encoder can replay it.
	Phase     string
	HasPhase  bool
	PhaseNull bool
	// InputTransformations lists only the reasons an upstream reported for
	// dropping replayed reasoning, carried on the finish event.
	InputTransformations []string
	// ImageData and ImageURL are the one image source EventImage carries.
	// ImageMediaType accompanies ImageData. They are empty on every other kind.
	ImageData      string
	ImageURL       string
	ImageMediaType string
}

// Frame is one validated native stream frame and the events decoded from it.
// Native is the exact validated payload, retained for observation before the
// events are restored and encoded.
type Frame struct {
	Native   json.RawMessage
	Events   []Event
	Terminal bool
}

// frame is one raw SSE event or NDJSON line before decoding.
type frame struct {
	event string
	data  []byte
}

type streamDecoder interface {
	// decode handles one frame; done reports the protocol terminal.
	decode(f frame) (events []Event, done bool, err error)
	// eof is called when the upstream ended before a terminal frame. Only a
	// protocol whose normal end is EOF returns success here.
	eof() ([]Event, error)
}

type streamEncoder interface {
	encode(ev Event) error
	// end writes the terminal frames after the source's terminal.
	end() error
	// fail writes the target protocol's in-stream error frame.
	fail(info ErrorInfo)
	take() []byte
}

// Decoder converts one protocol's native stream frames into shared events.
type Decoder struct {
	framer *framer
	dec    streamDecoder

	done          bool
	closed        bool
	failed        bool
	upstreamError json.RawMessage
}

// NewDecoder prepares a decoder for protocol id.
func NewDecoder(id ID) (*Decoder, error) {
	c, ok := codecFor(id)
	if !ok {
		if _, known := Lookup(id); !known {
			return nil, errorf(CodeUnknownProtocol, "protocol is not registered")
		}
		return nil, errorf(CodeIncompatible, "protocol has no conversation codec")
	}
	d, _ := Lookup(id)
	return &Decoder{
		framer: &framer{ndjson: d.StreamFraming == FramingNDJSON},
		dec:    c.newStreamDecoder(newLosses(false)),
	}, nil
}

// NewDecoderForTarget prepares a decoder for one directed conversation pair.
// The only target-dependent source extension today is Chat assistant output
// images: they are admitted for Chat-to-Responses and Chat-to-Messages. Those
// exact image routes also receive the approved 16 MiB cross-stream frame bound,
// while NewDecoder keeps every previous same-wire and other-pair 1 MiB bound.
func NewDecoderForTarget(source, target ID) (*Decoder, error) {
	d, err := NewDecoder(source)
	if err != nil {
		return nil, err
	}
	if source == OpenAIChat && (target == OpenAIResponses || target == AnthropicMessages) {
		d.framer.limit = maxCrossStreamFrameBytes
		if chat, ok := d.dec.(*chatStreamDecoder); ok {
			chat.allowImages = true
			chat.frameBytes = maxCrossStreamFrameBytes
		}
	}
	return d, nil
}

// Feed decodes the next upstream bytes. Bytes may be split anywhere, including
// inside a multi-byte character. A failing frame ends decoding, but the frames
// already decoded from this input are returned with the error so a caller can
// deliver the valid prefix before it acts on the failure.
func (d *Decoder) Feed(p []byte) ([]Frame, error) {
	if d.closed || d.failed {
		return nil, errorf(CodeStreamClosed, "stream decoding has ended")
	}
	var out []Frame
	err := d.framer.pushTo(p, func(raw frame) error {
		frames, err := d.frames([]frame{raw})
		out = append(out, frames...)
		return err
	})
	if err != nil {
		d.failed = true
		return out, err
	}
	return out, nil
}

// UpstreamErrorFrame returns only the complete native payload that caused an
// upstream-failed decode. Framing/UTF-8/JSON failures and later frames supply no
// evidence. The caller must still apply its finite error vocabulary and bound.
func (d *Decoder) UpstreamErrorFrame() json.RawMessage {
	return bytes.Clone(d.upstreamError)
}

// Close finishes decoding at upstream EOF. A stream that ended before its
// protocol's terminal is a truncation; no terminal is invented.
func (d *Decoder) Close() ([]Frame, error) {
	if d.closed || d.failed {
		return nil, errorf(CodeStreamClosed, "stream decoding has ended")
	}
	d.closed = true
	rawFrames, err := d.framer.finish()
	if err != nil {
		d.failed = true
		return nil, err
	}
	out, err := d.frames(rawFrames)
	if err != nil {
		return nil, err
	}
	if d.done {
		return out, nil
	}
	events, err := d.dec.eof()
	if err != nil {
		d.failed = true
		return nil, err
	}
	out = append(out, Frame{Events: events, Terminal: true})
	d.done = true
	return out, nil
}

func (d *Decoder) frames(rawFrames []frame) ([]Frame, error) {
	var out []Frame
	for _, raw := range rawFrames {
		if d.done {
			d.failed = true
			return nil, errorf(CodeStreamProtocol, "upstream sent data after its terminal")
		}
		events, done, err := d.dec.decode(raw)
		if err != nil {
			d.failed = true
			var failure *Error
			if errors.As(err, &failure) && failure.Code == CodeUpstreamFailed {
				d.upstreamError = bytes.Clone(raw.data)
			}
			return nil, err
		}
		out = append(out, Frame{
			Native:   json.RawMessage(bytes.Clone(raw.data)),
			Events:   events,
			Terminal: done,
		})
		if done {
			d.done = true
		}
	}
	return out, nil
}

// Encoder writes one protocol's native stream frames from shared events.
type Encoder struct {
	enc    streamEncoder
	failed bool
	// Only a typed custom input close failure can emit an error after End.
	failAfterEnd bool
	id           ID
}

// NewEncoder prepares an encoder for protocol id.
func NewEncoder(id ID) (*Encoder, error) {
	c, ok := codecFor(id)
	if !ok {
		if _, known := Lookup(id); !known {
			return nil, errorf(CodeUnknownProtocol, "protocol is not registered")
		}
		return nil, errorf(CodeIncompatible, "protocol has no conversation codec")
	}
	return &Encoder{enc: c.newStreamEncoder(newLosses(false)), id: id}, nil
}

// NewEncoderForTarget prepares an encoder for one directed conversation pair.
// Only the Chat-to-Responses image target receives the approved 16 MiB
// cross-stream output bound; every ordinary constructor and unrelated target
// keeps the legacy 1 MiB frame bound.
func NewEncoderForTarget(source, target ID) (*Encoder, error) {
	e, err := NewEncoder(target)
	if err != nil {
		return nil, err
	}
	if source == OpenAIChat && target == OpenAIResponses {
		if responses, ok := e.enc.(*responsesStreamEncoder); ok {
			responses.out.limit = maxCrossStreamFrameBytes
		}
	}
	return e, nil
}

// Encode writes one event. Events that only accumulate state (usage, finish)
// produce no bytes.
func (e *Encoder) Encode(ev Event) ([]byte, error) {
	if e.failed {
		return nil, errorf(CodeStreamClosed, "stream encoding has ended")
	}
	if !eventSignedContentRepresentable(e.id, ev) {
		e.failed = true
		return nil, unsupportedf("signed or sealed stream content cannot be converted")
	}
	if err := e.enc.encode(ev); err != nil {
		e.failed = true
		return nil, err
	}
	return e.enc.take(), nil
}

// End writes the terminal frames once the source terminal was observed.
func (e *Encoder) End() ([]byte, error) {
	if e.failed {
		return nil, errorf(CodeStreamClosed, "stream encoding has ended")
	}
	if err := e.enc.end(); err != nil {
		e.failed = true
		var customErr *customCallTerminalError
		if errors.As(err, &customErr) {
			// Discard the failed terminal prefix before an error frame can follow.
			_ = e.enc.take()
			e.failAfterEnd = true
		}
		return nil, err
	}
	return e.enc.take(), nil
}

// Fail writes the target protocol's in-stream error frame.
func (e *Encoder) Fail(info ErrorInfo) []byte {
	if e.failed && !e.failAfterEnd {
		return nil
	}
	e.failed = true
	e.failAfterEnd = false
	e.enc.fail(info)
	return e.enc.take()
}

// frameLimit resolves one optional constructor override against the legacy
// default. Zero keeps the ordinary 1 MiB bound.
func frameLimit(configured int) int {
	if configured > 0 {
		return configured
	}
	return maxFrameBytes
}

// framer splits a byte stream into SSE events or NDJSON lines, bounding each
// frame. It accepts LF and CRLF line ends and any split of the input, including
// inside a multi-byte character.
type framer struct {
	ndjson bool
	limit  int
	buf    []byte
	// scan is the prefix of buf already examined for a line terminator, so a
	// pending line is never rescanned when the next chunk arrives.
	scan int
	// workBytes counts pending-frame bytes examined or copied while scanning
	// lines. Tests use it to assert linear work across chunk boundaries
	// without timing.
	workBytes int

	name    string
	data    []byte
	hasData bool
	size    int
}

func (f *framer) push(p []byte) ([]frame, error) {
	var out []frame
	err := f.pushTo(p, func(fr frame) error {
		out = append(out, fr)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// pushTo decodes each completed frame before framing the next, so a later
// framing error cannot replace the earlier failure that stopped the stream.
func (f *framer) pushTo(p []byte, emit func(frame) error) error {
	f.buf = append(f.buf, p...)
	start := 0
	for {
		// Bytes before f.scan were already searched for a terminator; only the
		// newly appended region can contain one.
		i := bytes.IndexByte(f.buf[f.scan:], '\n')
		if i < 0 {
			f.workBytes += len(f.buf) - f.scan
			break
		}
		f.workBytes += i + 1
		end := f.scan + i
		line := bytes.TrimSuffix(f.buf[start:end], []byte("\r"))
		start = end + 1
		f.scan = start
		fr, ok, err := f.line(line)
		if err != nil {
			f.scan = 0
			return err
		}
		if ok {
			if err := emit(fr); err != nil {
				f.scan = 0
				return err
			}
		}
	}
	if start > 0 {
		f.workBytes += len(f.buf) - start
		f.buf = append(f.buf[:0], f.buf[start:]...)
	}
	f.scan = len(f.buf)
	if f.size+len(f.buf) > frameLimit(f.limit) {
		return errorf(CodeFrameTooLarge, "stream frame exceeds the size limit")
	}
	return nil
}

func (f *framer) line(line []byte) (frame, bool, error) {
	// Ignored SSE fields and comments are still part of the failing wire frame.
	if !utf8.Valid(line) {
		return frame{}, false, errorf(CodeStreamProtocol, "stream frame is not valid UTF-8")
	}
	if f.ndjson {
		if len(line) > frameLimit(f.limit) {
			return frame{}, false, errorf(CodeFrameTooLarge, "stream frame exceeds the size limit")
		}
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			return frame{}, false, nil
		}
		return frame{data: bytes.Clone(trimmed)}, true, nil
	}
	if len(line) == 0 {
		fr, ok := frame{event: f.name, data: f.data}, f.hasData
		f.name, f.data, f.hasData, f.size = "", nil, false, 0
		return fr, ok, nil
	}
	f.size += len(line) + 1
	if f.size > frameLimit(f.limit) {
		return frame{}, false, errorf(CodeFrameTooLarge, "stream frame exceeds the size limit")
	}
	if line[0] == ':' {
		return frame{}, false, nil
	}
	name, value, _ := bytes.Cut(line, []byte(":"))
	value = bytes.TrimPrefix(value, []byte(" "))
	switch string(name) {
	case "data":
		if f.hasData {
			f.data = append(f.data, '\n')
		}
		f.data = append(f.data, value...)
		f.hasData = true
	case "event":
		f.name = string(value)
	}
	return frame{}, false, nil
}

// finish flushes at EOF. A final NDJSON line without its newline is a line; an
// SSE event without its blank-line terminator is a truncation.
func (f *framer) finish() ([]frame, error) {
	rest := bytes.TrimSpace(f.buf)
	f.buf = nil
	f.scan = 0
	if f.ndjson {
		if len(rest) == 0 {
			return nil, nil
		}
		return []frame{{data: bytes.Clone(rest)}}, nil
	}
	if len(rest) > 0 || f.hasData {
		return nil, errorf(CodeStreamTruncated, "stream ended inside an event")
	}
	return nil, nil
}

// outbuf accumulates one encoder's output between takes. A zero limit keeps
// the ordinary 1 MiB bound; only the exact Chat-to-Responses image target sets
// the approved 16 MiB override.
type outbuf struct {
	b     bytes.Buffer
	limit int
}

func (o *outbuf) sse(name string, payload any) error {
	data, err := marshal(payload)
	if err != nil {
		return err
	}
	if len(name)+len(data)+len("event: \ndata: \n\n") > frameLimit(o.limit) {
		return errorf(CodeFrameTooLarge, "output event exceeds the size limit")
	}
	if name != "" {
		o.b.WriteString("event: ")
		o.b.WriteString(name)
		o.b.WriteByte('\n')
	}
	o.b.WriteString("data: ")
	o.b.Write(data)
	o.b.WriteString("\n\n")
	return nil
}

func (o *outbuf) ndjson(payload any) error {
	data, err := marshal(payload)
	if err != nil {
		return err
	}
	if len(data)+1 > frameLimit(o.limit) {
		return errorf(CodeFrameTooLarge, "output event exceeds the size limit")
	}
	o.b.Write(data)
	o.b.WriteByte('\n')
	return nil
}

func (o *outbuf) take() []byte {
	if o.b.Len() == 0 {
		return nil
	}
	out := bytes.Clone(o.b.Bytes())
	o.b.Reset()
	return out
}

// argBuffer accumulates streamed tool-call arguments for a target that only
// accepts whole argument objects, within one shared accumulation bound.
type argBuffer struct {
	args  map[int][]byte
	total int
}

func (a *argBuffer) add(index int, text string) error {
	if a.args == nil {
		a.args = map[int][]byte{}
	}
	a.total += len(text)
	if a.total > maxAccumulatedBytes {
		return errorf(CodeOutputTooLarge, "streamed tool arguments exceed the size limit")
	}
	a.args[index] = append(a.args[index], text...)
	return nil
}

// object returns the completed arguments of one call as a JSON object.
func (a *argBuffer) object(index int) ([]byte, error) {
	args, err := toolArgs(string(a.args[index]))
	if err != nil {
		return nil, errorf(CodeStreamProtocol, "streamed tool arguments are not one JSON object")
	}
	delete(a.args, index)
	return args, nil
}

// Seams for identifiers and clocks so tests can pin generated values.
var (
	newID = func(prefix string) string {
		var b [12]byte
		_, _ = rand.Read(b[:])
		return prefix + hex.EncodeToString(b[:])
	}
	now = time.Now
)
