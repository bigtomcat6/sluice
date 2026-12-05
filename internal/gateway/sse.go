package gateway

import (
	"bufio"
	"bytes"
	"errors"
	"io"
)

// SSE parsing errors. ErrEventTooLarge is a hard per-event bound (A14); it is
// distinct from bufio.Scanner's incidental 64 KiB token limit, which does not
// apply here. ErrTruncatedEvent reports EOF reached inside an unterminated,
// nonempty frame: per SSE semantics the incomplete frame is not dispatched, but
// the condition is surfaced instead of being silently swallowed.
var (
	ErrEventTooLarge  = errors.New("gateway: sse event exceeds the fixed limit")
	ErrTruncatedEvent = errors.New("gateway: sse stream ended inside an event")
)

// Event is one parsed SSE frame delimited by a blank line.
//
// Raw is the exact upstream byte sequence of the frame, including its
// terminating blank line, so a profile that needs no rewrite can be forwarded
// verbatim. Data is the concatenation of the frame's data field values with
// "\n". Both slices are only valid until the next scanner call; the streaming
// relay consumes a frame before reading the next one, and ParseSSE clones what
// it returns.
type Event struct {
	Name string
	Data []byte
	ID   string
	Raw  []byte
}

// IsDone reports the OpenAI-compatible normal terminal marker. Matching is
// exact: "[DONE]" with no surrounding whitespace.
func (e Event) IsDone() bool { return bytes.Equal(e.Data, []byte("[DONE]")) }

func (e Event) clone() Event {
	return Event{
		Name: e.Name,
		Data: bytes.Clone(e.Data),
		ID:   e.ID,
		Raw:  bytes.Clone(e.Raw),
	}
}

// ParseSSE parses a finite reader into complete events. It exists for tests and
// fixture inspection only; production relays events one at a time through the
// unexported event scanner so it never accumulates a whole event array.
//
// An unterminated nonempty frame at EOF yields ErrTruncatedEvent together with
// the events already completed; it is never dispatched as a valid event.
func ParseSSE(r io.Reader, maxEventBytes int) ([]Event, error) {
	if r == nil {
		return nil, nil
	}
	s := newEventScanner(r, maxEventBytes, nil)
	var events []Event
	for {
		ev, err := s.next()
		if err == io.EOF {
			return events, nil
		}
		if err != nil {
			return events, err
		}
		events = append(events, ev.clone())
	}
}

// eventScanner reads one SSE frame at a time from a buffered reader. It holds
// at most one frame plus the fixed 64 KiB bufio copy buffer.
type eventScanner struct {
	r         *bufio.Reader
	max       int
	raw       []byte
	data      []byte
	name      string
	id        string
	dataOn    bool
	keepBlank bool
}

// newEventScanner wraps r so every successful underlying read is reported to
// onRead before its bytes are parsed. That lets the relay time idle and record
// the first byte on received bytes, even mid-frame, while the frame bound and
// total bound stay unchanged. onRead may be nil (finite test parsing).
func newEventScanner(r io.Reader, max int, onRead func(int)) *eventScanner {
	if max <= 0 {
		max = MaxSSEEventBytes
	}
	if onRead != nil {
		r = &reportingReader{r: r, onRead: onRead}
	}
	return &eventScanner{r: bufio.NewReaderSize(r, StreamCopyBufferBytes), max: max}
}

// reportingReader reports each nonempty underlying read exactly once.
type reportingReader struct {
	r      io.Reader
	onRead func(int)
}

func (rr *reportingReader) Read(p []byte) (int, error) {
	n, err := rr.r.Read(p)
	if n > 0 && rr.onRead != nil {
		rr.onRead(n)
	}
	return n, err
}

// next returns the next complete frame, io.EOF at a clean end of stream, or
// ErrTruncatedEvent when the stream ended inside a nonempty frame. The returned
// Event references internal buffers and is invalidated by the next call.
func (s *eventScanner) next() (Event, error) {
	s.raw = s.raw[:0]
	s.data = s.data[:0]
	s.name = ""
	s.id = ""
	s.dataOn = false
	for {
		lineStart := len(s.raw)
		atEOF, err := s.readLine()
		if err != nil {
			return Event{}, err
		}
		if atEOF && lineStart == len(s.raw) {
			if lineStart == 0 {
				return Event{}, io.EOF
			}
			return Event{}, ErrTruncatedEvent
		}
		line := s.raw[lineStart:]
		if atEOF {
			if !isBlankLine(line) {
				s.applyField(line)
			}
			return Event{}, ErrTruncatedEvent
		}
		if isBlankLine(line) {
			if lineStart == 0 && !s.keepBlank {
				// A delimiter with no preceding fields is not an event.
				s.raw = s.raw[:0]
				continue
			}
			return s.finish(), nil
		}
		s.applyField(line)
	}
}

// readLine appends one LF/CRLF-terminated line to raw, returning true when EOF
// was reached instead of a terminator. It never uses bufio.Scanner, so long
// valid lines are limited only by the per-event bound.
func (s *eventScanner) readLine() (atEOF bool, err error) {
	for {
		chunk, e := s.r.ReadSlice('\n')
		if len(s.raw)+len(chunk) > s.max {
			return false, ErrEventTooLarge
		}
		s.raw = append(s.raw, chunk...)
		switch e {
		case nil:
			return false, nil
		case bufio.ErrBufferFull:
			continue
		case io.EOF:
			return true, nil
		default:
			return false, e
		}
	}
}

func (s *eventScanner) finish() Event {
	return Event{Name: s.name, Data: s.data, ID: s.id, Raw: s.raw}
}

// applyField parses one line into the pending frame. Unknown fields, comments
// and the retry field are preserved in raw but do not change the data buffer.
func (s *eventScanner) applyField(line []byte) {
	text := trimLineEnding(line)
	if len(text) == 0 || text[0] == ':' {
		return
	}
	name := text
	var value []byte
	if i := bytes.IndexByte(text, ':'); i >= 0 {
		name = text[:i]
		value = text[i+1:]
		if len(value) > 0 && value[0] == ' ' {
			value = value[1:]
		}
	}
	switch string(name) {
	case "data":
		// Join data fields with "\n" based on whether a data field was seen,
		// not on the accumulated length, so an empty first data line still
		// contributes its newline ("data:" + "data: [DONE]" is "\n[DONE]").
		if s.dataOn {
			s.data = append(s.data, '\n')
		}
		s.dataOn = true
		s.data = append(s.data, value...)
	case "event":
		s.name = string(value)
	case "id":
		s.id = string(value)
	}
}

func trimLineEnding(line []byte) []byte {
	if n := len(line); n > 0 && line[n-1] == '\n' {
		line = line[:n-1]
		if n = len(line); n > 0 && line[n-1] == '\r' {
			line = line[:n-1]
		}
	}
	return line
}

func isBlankLine(line []byte) bool { return len(trimLineEnding(line)) == 0 }

// hasBareCR reports a CR that is not part of a CRLF line ending. This scanner
// and the protocol framer split lines on LF only, so a bare CR is data here but
// a line terminator to an SSE client. The raw Responses relay forwards validated
// frame bytes, and the two framings must agree before those bytes are sent.
func hasBareCR(raw []byte) bool {
	for i := 0; i < len(raw); i++ {
		if raw[i] == '\r' && (i+1 == len(raw) || raw[i+1] != '\n') {
			return true
		}
	}
	return false
}
