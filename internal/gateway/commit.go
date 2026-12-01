package gateway

import (
	"context"
	"net/http"
	"sync"
)

// CommitState records whether the final downstream response is still moveable.
// It becomes provisional before the first 200 header attempt and yes before the
// first data frame is written; a provisional response may still fail over, a
// client that has not received a data frame cannot tell one upstream from the
// next.
type CommitState string

// CommitGate arbitrates downstream response ownership against a switched-away
// abort. No writer or network operation runs under its mutex. Abort leaves
// State=no: the dispatcher, not the relay, owns the sole local error response.
type CommitGate struct {
	mu       sync.Mutex
	state    CommitState
	aborted  bool
	terminal bool
}

func NewCommitGate() *CommitGate { return &CommitGate{state: CommitNo} }

// AttemptCommit arbitrates one attempt's external abort under the shared gate
// lock. Abandoning this token leaves the downstream available to the next send.
type AttemptCommit struct {
	gate *CommitGate
	code string // protected by gate.mu
}

func (g *CommitGate) NewAttempt() *AttemptCommit { return &AttemptCommit{gate: g} }

func (a *AttemptCommit) State() CommitState { return a.gate.State() }

func (a *AttemptCommit) AbortCode() string {
	if a == nil {
		return ""
	}
	a.gate.mu.Lock()
	defer a.gate.mu.Unlock()
	return a.code
}

// TryAbortBeforeData publishes the reason before allowing the caller to cancel
// the transport. It loses to the first data write or a stalled-watchdog abort.
func (a *AttemptCommit) TryAbortBeforeData(reason AbortReason) bool {
	g := a.gate
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.aborted || g.terminal || a.code != "" || g.state == CommitYes || g.state == CommitUnknown {
		return false
	}
	a.code = reason.ErrorCode
	if a.code == "" {
		a.code = CodeCancelled
	}
	return true
}

// TryAbort is the first-header watchdog decision for this attempt.
func (a *AttemptCommit) TryAbort() bool { return a.gate.tryAbort(a) }

// StartProvisional claims the first 200 header write. It succeeds at most once:
// later attempts reuse the same downstream response and never re-send headers.
func (g *CommitGate) StartProvisional() bool { return g.startProvisional(nil) }

func (g *CommitGate) startProvisional(a *AttemptCommit) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.aborted || g.terminal || a != nil && a.code != "" || g.state != CommitNo {
		return false
	}
	g.state = CommitProvisional
	return true
}

// TryCommit flips the downstream response to committed data before the first
// data frame write. A provisional header does not consume this transition.
func (g *CommitGate) TryCommit() bool { return g.tryCommit(nil) }

func (g *CommitGate) tryCommit(a *AttemptCommit) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.aborted || g.terminal || a != nil && a.code != "" || g.state == CommitUnknown {
		return false
	}
	g.state = CommitYes
	return true
}

func (g *CommitGate) TryAbort() bool { return g.tryAbort(nil) }

func (g *CommitGate) tryAbort(a *AttemptCommit) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.aborted || g.terminal || a != nil && a.code != "" || g.state != CommitNo {
		return false
	}
	g.aborted = true
	return true
}
func (g *CommitGate) State() CommitState {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.state
}

const (
	CommitNo          CommitState = "no"
	CommitProvisional CommitState = "provisional"
	CommitYes         CommitState = "yes"
	CommitUnknown     CommitState = "unknown"
)

// HeadersSent reports a downstream 200 header, with or without data.
func (s CommitState) HeadersSent() bool {
	return s == CommitProvisional || s == CommitYes
}

// Persisted maps the in-memory provisional state to the durable commit_state
// vocabulary (no/yes/unknown). The store rejects any other value row by row.
func (s CommitState) Persisted() string {
	if s == CommitProvisional {
		return string(CommitNo)
	}
	return string(s)
}

// TerminalState is the relay-level outcome used by T09/T10/T11. It says nothing
// about upstream status codes, which are reported separately.
type TerminalState string

const (
	TerminalCompleted TerminalState = "completed"
	TerminalFailed    TerminalState = "failed"
	TerminalCancelled TerminalState = "cancelled"
)

// committer writes the final status at most once and flips the commit state
// before that write is attempted. A second commit is a no-op, so a failure
// handler can never overwrite an already committed response.
type committer struct {
	ctx         context.Context
	gate        *CommitGate
	token       *AttemptCommit
	w           http.ResponseWriter
	state       CommitState
	wroteHeader bool
}

func newCommitter(w http.ResponseWriter) *committer {
	return &committer{w: w, state: CommitNo}
}

// commit copies the safe header allowlist and attempts the final status write.
// The state is set to yes first: the client may already observe the response
// even if the write itself later fails. A response that another attempt already
// made provisional only transitions it to committed data without a second
// header write.
func (c *committer) commit(resp *http.Response) bool {
	if c.wroteHeader {
		return c.flip()
	}
	if c.gate != nil && c.gate.HeadersSent() {
		return c.flip()
	}
	header, ok := c.header()
	if !ok {
		return false
	}
	previous := header.Clone()
	copyResponseHeaders(header, resp)
	return c.attempt(resp.StatusCode, header, previous)
}

// flip commits the first data frame of an already sent provisional response.
func (c *committer) flip() bool {
	if c.gate != nil && !c.gate.tryCommit(c.token) {
		return false
	}
	c.state = CommitYes
	c.wroteHeader = true
	return true
}

// markProvisional records the 200 header this attempt has just written through
// the shared provisional stream. The first data frame later flips the gate.
func (c *committer) markProvisional() {
	c.state = CommitProvisional
	c.wroteHeader = true
}

// commitLocal writes a sanitized local error instead of any upstream status or
// headers. Only a validated Retry-After value may accompany it, and the body is
// written by the caller. The state flips before the status write, exactly like
// an ordinary commit. Once any header was sent downstream the status is fixed;
// a local error must never attempt a second header.
func (c *committer) commitLocal(status int, retryAfter string) bool {
	if c.wroteHeader || c.gate != nil && c.gate.HeadersSent() {
		return false
	}
	header, ok := c.header()
	if !ok {
		return false
	}
	previous := header.Clone()
	header.Set("Content-Type", "application/json")
	if retryAfter != "" {
		header.Set("Retry-After", retryAfter)
	}
	return c.attempt(status, header, previous)
}

// Header belongs to the handler: even acquisition may mutate the native writer.
// An uncancellable custom Header must return before cancellation can finish.
func (c *committer) header() (http.Header, bool) {
	if c.gate != nil && c.ctx != nil && c.ctx.Err() != nil {
		return nil, false
	}
	return c.w.Header(), true
}

func (c *committer) attempt(status int, header, previous http.Header) bool {
	if c.gate != nil && (c.ctx != nil && c.ctx.Err() != nil || !c.gate.tryCommit(c.token)) {
		clear(header)
		for name, values := range previous {
			header[name] = values
		}
		return false
	}
	c.state = CommitYes
	c.wroteHeader = true
	c.w.WriteHeader(status)
	return true
}

// copyResponseHeaders exposes only the small safe allowlist. It never copies
// the upstream header map, so Authorization, Cookie, Set-Cookie, hop-by-hop and
// arbitrary provider headers cannot leak downstream.
func copyResponseHeaders(dst http.Header, resp *http.Response) {
	for _, name := range ResponseHeaderAllowlist {
		for _, value := range resp.Header.Values(name) {
			dst.Add(name, value)
		}
	}
}

// Uncommitted also excludes an abort which won before the first write. A
// dispatcher must not infer permission to send again from State()==no alone.
func (g *CommitGate) Uncommitted() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return !g.aborted && !g.terminal && g.state == CommitNo
}

// HeadersSent reports that a downstream response header was already written;
// the status is fixed even though a provisional response may still move.
func (g *CommitGate) HeadersSent() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.state == CommitProvisional || g.state == CommitYes
}

// ClientSawData reports the first data frame, the only state that forbids a
// switch. Header bytes and keepalive comments do not count.
func (g *CommitGate) ClientSawData() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.state == CommitYes
}

// MarkTerminal records a downstream write/flush failure that ends this response.
// It is never an abort: the status is already fixed, no client-visible error can
// follow, and no candidate may be sent again on the same broken connection.
func (g *CommitGate) MarkTerminal() {
	g.mu.Lock()
	g.terminal = true
	g.mu.Unlock()
}

// Terminal reports a downstream connection failure that forbids any switch.
func (g *CommitGate) Terminal() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.terminal
}

// CanSwitch reports that the downstream response may still be handed to another
// candidate: no abort, no data frame, no terminal connection failure, and a
// header write at most provisional.
func (g *CommitGate) CanSwitch() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return !g.aborted && !g.terminal && g.state != CommitYes && g.state != CommitUnknown
}
