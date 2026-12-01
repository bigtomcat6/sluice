package gateway

import (
	"errors"
	"net/http"
	"sync"
	"time"

	"sluice/internal/protocol"
	"sluice/internal/upstream"
)

// DefaultProvisionalKeepalive is the bounded silent interval before the
// provisional response writes one SSE comment. It is a pure comment frame: no
// data event and no protocol semantic.
const DefaultProvisionalKeepalive = 15 * time.Second

// AbortReason is one external pre-semantic abort request. ErrorCode becomes the
// attempt's stable error code and is never derived from upstream text.
type AbortReason struct {
	ErrorCode string
}

// ProvisionalStream is the one downstream streaming response shared by every
// failover attempt of an admitted request. It writes the provisional 200
// header once, emits keepalive comments while no data frame was delivered, and
// serializes all writes so a timer can never interleave a comment into a frame.
// A request that starts non-provisional uses it as a transparent writer.
type ProvisionalStream struct {
	mu            sync.Mutex
	w             http.ResponseWriter
	gate          *CommitGate
	keepalive     time.Duration
	stop          chan struct{}
	stopOnce      sync.Once
	timer         *time.Timer
	stopped       bool
	wroteHeader   bool
	writeDeadline time.Duration
	// terminal records a keepalive write or flush failure. The dispatcher must
	// not switch or cool: the downstream connection is broken and any new
	// attempt would fail the same way.
	terminal   bool
	terminalCh chan struct{}
}

// NewProvisionalStream wraps w for the lifetime of one downstream response. A
// zero keepalive uses DefaultProvisionalKeepalive.
func NewProvisionalStream(w http.ResponseWriter, gate *CommitGate, keepalive time.Duration) *ProvisionalStream {
	if keepalive <= 0 {
		keepalive = DefaultProvisionalKeepalive
	}
	return &ProvisionalStream{w: w, gate: gate, keepalive: keepalive, stop: make(chan struct{}), terminalCh: make(chan struct{}), writeDeadline: WriteTimeout}
}

// HeadersSent reports that this downstream response already wrote its status.
func (s *ProvisionalStream) HeadersSent() bool {
	return s.gate != nil && s.gate.HeadersSent()
}

// ClientSawData reports the first delivered data frame. Header bytes and
// keepalive comments do not count.
func (s *ProvisionalStream) ClientSawData() bool {
	return s.gate != nil && s.gate.ClientSawData()
}

// StartProvisional claims the gate, writes the already prepared 200 header once
// and starts the bounded keepalive. The gate claim happens inside this lock so
// a stalled-watchdog abort cannot interleave between the claim and the header
// write. It returns false when headers were already sent, the gate was aborted,
// or another attempt won the header write. A keepalive write or flush failure
// stops the timer and marks the stream terminal: the dispatcher must treat the
// whole response as failed without cooling or switching to another candidate.
func (s *ProvisionalStream) StartProvisional(header http.Header) bool {
	return s.startProvisional(header, nil)
}

func (s *ProvisionalStream) startProvisional(header http.Header, attempt *AttemptCommit) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped || s.terminal || s.wroteHeader || s.gate == nil {
		return false
	}
	// Prepare the header map before claiming the gate so the claim is the last
	// step before the actual WriteHeader. The stalled watchdog's TryAbort and
	// this claim are serialized by the gate mutex, so whichever runs first wins
	// atomically.
	dst := s.w.Header()
	previous := dst.Clone()
	for name, values := range header {
		dst[name] = append([]string(nil), values...)
	}
	if !s.gate.startProvisional(attempt) {
		clear(dst)
		for name, values := range previous {
			dst[name] = values
		}
		return false
	}
	s.w.WriteHeader(http.StatusOK)
	s.wroteHeader = true
	s.scheduleLocked()
	// The header must be observable before the first body byte. A failed flush
	// means the connection is already broken: mark the response terminal so the
	// dispatcher ends the stream instead of switching to another candidate. A
	// writer without Flush support is not a broken connection; its header is
	// flushed with the first write or keepalive as before.
	_ = http.NewResponseController(s.w).SetWriteDeadline(time.Now().Add(s.writeDeadline))
	if err := http.NewResponseController(s.w).Flush(); err != nil && !errors.Is(err, http.ErrNotSupported) {
		s.markTerminalLocked()
		return false
	}
	return true
}

// ErrProvisionalDownstream is a request-wide cancellation cause, not a provider failure.
var ErrProvisionalDownstream = errors.New("provisional downstream write failed")

// Terminal reports that a keepalive write or flush failed. The dispatcher must
// not switch or cool in that case: the downstream connection is broken and any
// new attempt would fail the same way.
func (s *ProvisionalStream) Terminal() bool {
	select {
	case <-s.terminalCh:
		return true
	default:
		return false
	}
}

// TerminalCh is closed by the first keepalive write/flush failure so a relay
// blocked on the upstream body can wake, stop reading and end the response.
func (s *ProvisionalStream) TerminalCh() <-chan struct{} { return s.terminalCh }

// Stop ends the shared keepalive. It is idempotent and never writes.
func (s *ProvisionalStream) Stop() {
	s.stopOnce.Do(func() { close(s.stop) })
	s.mu.Lock()
	s.stopped = true
	if s.timer != nil {
		s.timer.Stop()
		s.timer = nil
	}
	s.mu.Unlock()
}

func (s *ProvisionalStream) scheduleLocked() {
	if s.stopped || s.timer != nil {
		return
	}
	s.timer = time.AfterFunc(s.keepalive, s.tick)
}

func (s *ProvisionalStream) tick() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped || s.terminal || s.gate == nil || s.gate.State() != CommitProvisional {
		s.timer = nil
		return
	}
	_ = http.NewResponseController(s.w).SetWriteDeadline(time.Now().Add(s.writeDeadline))
	if _, err := s.w.Write([]byte(": keepalive\n\n")); err != nil {
		s.markTerminalLocked()
		return
	}
	if err := http.NewResponseController(s.w).Flush(); err != nil {
		if !errors.Is(err, http.ErrNotSupported) {
			s.markTerminalLocked()
		} else {
			s.timer = nil
		}
		return
	}
	s.timer = time.AfterFunc(s.keepalive, s.tick)
}

// markTerminalLocked records a downstream write/flush failure that makes the
// whole response terminal. The caller must hold s.mu. It stops the keepalive
// timer so no further writes are attempted on the broken connection.
func (s *ProvisionalStream) markTerminalLocked() {
	if s.terminal {
		return
	}
	s.terminal = true
	if s.timer != nil {
		s.timer.Stop()
		s.timer = nil
	}
	if s.gate != nil {
		s.gate.MarkTerminal()
	}
	close(s.terminalCh)
}

// Header forwards the response header map. It is only observed before the
// provisional header is written; after that the status is fixed.
func (s *ProvisionalStream) Header() http.Header { return s.w.Header() }

// WriteHeader forwards the one non-provisional status write.
func (s *ProvisionalStream) WriteHeader(status int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.wroteHeader {
		return
	}
	s.w.WriteHeader(status)
	s.wroteHeader = true
}

// Write serializes one complete bounded frame with the keepalive timer.
func (s *ProvisionalStream) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.terminal {
		return 0, ErrProvisionalDownstream
	}
	if !s.wroteHeader {
		s.w.WriteHeader(http.StatusOK)
		s.wroteHeader = true
	}
	return s.w.Write(p)
}

// FlushError forwards a flush to the underlying writer.
func (s *ProvisionalStream) FlushError() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return http.NewResponseController(s.w).Flush()
}

// SetWriteDeadline forwards the relay's per-write deadline.
func (s *ProvisionalStream) SetWriteDeadline(t time.Time) error {
	return http.NewResponseController(s.w).SetWriteDeadline(t)
}

// Unwrap lets http.ResponseController reach any capability this wrapper does not
// implement itself.
func (s *ProvisionalStream) Unwrap() http.ResponseWriter { return s.w }

// provisionalClient reports the three client protocols whose SSE stream can be
// buffered before its first semantic frame. Gemini and Ollama framing stays on
// its existing path.
func provisionalClient(id protocol.ID) bool {
	switch id {
	case "", protocol.OpenAIChat, protocol.OpenAIResponses, protocol.AnthropicMessages:
		return true
	}
	return false
}

// SwitchableFailure is the single dispatcher predicate for an attempt failure
// that may still move to the next candidate. It combines the shared downstream
// commit state, the provisional early-SSE evidence, the classifier veto and an
// external pre-semantic abort. It never widens the complete HTTP fallback
// matrix: full non-2xx responses are decided before the relay.
func SwitchableFailure(result RelayResult, gate *CommitGate, ctxErr error) bool {
	if ctxErr != nil || gate == nil || !gate.CanSwitch() {
		return false
	}
	if result.TerminalState == TerminalCancelled || result.ErrorCode == CodeCancelled {
		return false
	}
	if result.provisionalAbort {
		return true
	}
	if !gate.HeadersSent() {
		return false
	}
	return result.provisionalFailure && !provisionalVeto(result.Failure)
}

// provisionalVeto keeps the finite classifier's request/context/content veto in
// force during a provisional stream. Every other classification is temporary
// upstream evidence that may move and cool T30.
func provisionalVeto(failure upstream.Failure) bool {
	switch failure.Class {
	case upstream.FailureRequest, upstream.FailureContext, upstream.FailureContent:
		return true
	}
	return false
}
