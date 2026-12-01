package compatibility

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"testing"
)

// TestCommittedSSEAbortKeepsDurableOutcome exercises the real Core HTTP edge
// when an upstream error frame arrives after one valid frame. The production
// relay deliberately resets the committed SSE response, so the client read
// returns its partial bytes together with a transport error. The harness must
// still stop/join the Core and read the durable row instead of failing early.
func expectText(value string) *string { return &value }

type compatibilityTimeoutError struct{}

func (compatibilityTimeoutError) Error() string   { return "synthetic i/o timeout" }
func (compatibilityTimeoutError) Timeout() bool   { return true }
func (compatibilityTimeoutError) Temporary() bool { return true }

// TestExpectedHTTP1AbortPredicate pins the only transport failure the corpus
// may accept after commit: a typed truncated body read. A close-only failure,
// timeout, cancellation, plain EOF, or a message that merely contains
// "unexpected EOF" must not satisfy it.
func TestExpectedHTTP1AbortPredicate(t *testing.T) {
	for _, tc := range []struct {
		name        string
		bodyReadErr error
		closeErr    error
		want        bool
	}{
		{"wrapped unexpected EOF", fmt.Errorf("read response body: %w", io.ErrUnexpectedEOF), nil, true},
		{"bare unexpected EOF", io.ErrUnexpectedEOF, nil, true},
		{"clean body", nil, nil, false},
		{"generic diagnostic string", errors.New("unexpected EOF"), nil, false},
		{"plain EOF", io.EOF, nil, false},
		{"close only", nil, errors.New("close failed"), false},
		{"timeout", compatibilityTimeoutError{}, nil, false},
		{"wrapped timeout", fmt.Errorf("read: %w", compatibilityTimeoutError{}), nil, false},
		{"context canceled", context.Canceled, nil, false},
		{"context deadline", context.DeadlineExceeded, nil, false},
		{"truncated body with canceled close", io.ErrUnexpectedEOF, context.Canceled, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := expectedHTTP1Abort(tc.bodyReadErr, tc.closeErr); got != tc.want {
				t.Fatalf("expectedHTTP1Abort(%v, %v) = %t, want %t", tc.bodyReadErr, tc.closeErr, got, tc.want)
			}
		})
	}
}

// TestRequestCancelledByClientPredicate pins the cancellation observation. Only
// the client's context cancellation is accepted; a deadline, net timeout, plain
// EOF or a diagnostic string that merely says "context canceled" is rejected.
// This is a predicate test with typed errors, not a product retry simulation.
func TestRequestCancelledByClientPredicate(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"bare cancel", context.Canceled, true},
		{"wrapped cancel", fmt.Errorf("read response body: %w", context.Canceled), true},
		{"nil", nil, false},
		{"context deadline", context.DeadlineExceeded, false},
		{"os deadline", os.ErrDeadlineExceeded, false},
		{"timeout", compatibilityTimeoutError{}, false},
		{"wrapped timeout", fmt.Errorf("read: %w", compatibilityTimeoutError{}), false},
		{"cancel joined with timeout", errors.Join(context.Canceled, compatibilityTimeoutError{}), false},
		{"plain EOF", io.EOF, false},
		{"unexpected EOF", io.ErrUnexpectedEOF, false},
		{"diagnostic string", errors.New("context canceled"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := requestCancelledByClient(tc.err); got != tc.want {
				t.Fatalf("requestCancelledByClient(%v) = %t, want %t", tc.err, got, tc.want)
			}
		})
	}
}

// TestExpectedCommittedAbortRequiresFixtureAndDurableFailure proves that the
// exception is not blanket suppression: only a failed_after_commit fixture
// passes, and a success/transformed/rejected-before-commit fixture, an
// uncommitted failure, a missing row, a durable completed row, or a
// non-truncating transport failure all still reject the abort.
func TestExpectedCommittedAbortRequiresFixtureAndDurableFailure(t *testing.T) {
	failedCommitted := ChatExpect{TerminalState: expectText("failed"), CommitState: expectText("yes")}
	failedCommittedCase := ChatCase{Category: categoryFailedAfterCommit, Expect: failedCommitted}
	for _, tc := range []struct {
		name string
		c    ChatCase
		got  Outcome
		want bool
	}{
		{
			name: "expected committed failure with durable proof",
			c:    failedCommittedCase,
			got:  Outcome{DurableObserved: true, TerminalState: "failed", CommitState: "yes", BodyReadErr: io.ErrUnexpectedEOF},
			want: true,
		},
		{
			name: "expected committed cancellation with durable proof",
			c:    ChatCase{Category: categoryFailedAfterCommit, Expect: ChatExpect{TerminalState: expectText("cancelled"), CommitState: expectText("yes")}},
			got:  Outcome{DurableObserved: true, TerminalState: "cancelled", CommitState: "yes", BodyReadErr: io.ErrUnexpectedEOF},
			want: true,
		},
		{
			name: "success fixture rejects abort",
			c:    ChatCase{Category: categorySupportedPreserved, Expect: ChatExpect{TerminalState: expectText("completed"), CommitState: expectText("yes")}},
			got:  Outcome{DurableObserved: true, TerminalState: "completed", CommitState: "yes", BodyReadErr: io.ErrUnexpectedEOF},
			want: false,
		},
		{
			name: "transformed fixture rejects abort",
			c:    ChatCase{Category: categorySupportedTransformed, Expect: ChatExpect{TerminalState: expectText("completed"), CommitState: expectText("yes")}},
			got:  Outcome{DurableObserved: true, TerminalState: "completed", CommitState: "yes", BodyReadErr: io.ErrUnexpectedEOF},
			want: false,
		},
		{
			name: "uncommitted failure rejects abort",
			c:    ChatCase{Category: categoryFailedAfterCommit, Expect: ChatExpect{TerminalState: expectText("failed"), CommitState: expectText("no")}},
			got:  Outcome{DurableObserved: true, TerminalState: "failed", CommitState: "no", BodyReadErr: io.ErrUnexpectedEOF},
			want: false,
		},
		{
			name: "rejected before commit with persisted failed row rejects abort",
			c:    ChatCase{Category: categoryRejectedBeforeCommit, Expect: failedCommitted},
			got:  Outcome{LocalStatus: 502, HTTPErrorCode: "upstream_error", DurableObserved: true, TerminalState: "failed", CommitState: "yes", BodyReadErr: io.ErrUnexpectedEOF},
			want: false,
		},
		{
			name: "success category with persisted failed row rejects abort",
			c:    ChatCase{Category: categorySupportedPreserved, Expect: failedCommitted},
			got:  Outcome{DurableObserved: true, TerminalState: "failed", CommitState: "yes", BodyReadErr: io.ErrUnexpectedEOF},
			want: false,
		},
		{
			name: "transformed category with persisted failed row rejects abort",
			c:    ChatCase{Category: categorySupportedTransformed, Expect: failedCommitted},
			got:  Outcome{DurableObserved: true, TerminalState: "failed", CommitState: "yes", BodyReadErr: io.ErrUnexpectedEOF},
			want: false,
		},
		{
			name: "missing durable row rejects abort",
			c:    failedCommittedCase,
			got:  Outcome{BodyReadErr: io.ErrUnexpectedEOF},
			want: false,
		},
		{
			name: "durable completed row rejects abort",
			c:    failedCommittedCase,
			got:  Outcome{DurableObserved: true, TerminalState: "completed", CommitState: "yes", BodyReadErr: io.ErrUnexpectedEOF},
			want: false,
		},
		{
			name: "timeout rejects abort",
			c:    failedCommittedCase,
			got:  Outcome{DurableObserved: true, TerminalState: "failed", CommitState: "yes", BodyReadErr: compatibilityTimeoutError{}},
			want: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := expectedCommittedAbort(tc.c, tc.got); got != tc.want {
				t.Fatalf("expectedCommittedAbort() = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestCommittedSSEAbortKeepsDurableOutcome(t *testing.T) {
	const firstFrame = "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\"},\"finish_reason\":null}]}\n\n"
	c := ChatCase{
		ID:              "sse-error-after-commit",
		Category:        categoryFailedAfterCommit,
		Request:         json.RawMessage(`{"model":"chat","messages":[{"role":"user","content":"synthetic abort fixture"}],"stream":true}`),
		UpstreamStatus:  200,
		UpstreamHeaders: map[string]string{"Content-Type": "text/event-stream"},
		Chunks: []string{
			firstFrame,
			"data: {\"error\":{\"message\":\"private-upstream\"}}\n\n",
			"data: [DONE]\n\n",
		},
		Expect: ChatExpect{
			LocalStatus:           200,
			UpstreamCalls:         1,
			TerminalState:         expectText("failed"),
			CommitState:           expectText("yes"),
			OrderedSemanticEvents: []string{"role:assistant"},
			PreservedFields:       map[string]string{"downstream_event_0.raw": firstFrame},
			UsageState:            expectText("missing"),
			ErrorCode:             "stream_failed",
		},
	}
	got := runChatCase(t, c)
	if got.LocalStatus != 200 || got.UpstreamCalls != 1 {
		t.Fatalf("status/calls = %d/%d, want 200/1", got.LocalStatus, got.UpstreamCalls)
	}
	if !expectedHTTP1Abort(got.BodyReadErr, got.CloseErr) {
		t.Fatalf("body read/close error = %v/%v, want typed HTTP/1.1 unexpected EOF", got.BodyReadErr, got.CloseErr)
	}
	if !errors.Is(got.BodyReadErr, io.ErrUnexpectedEOF) {
		t.Fatalf("body read error = %v, want unexpected EOF", got.BodyReadErr)
	}
	if got.CloseErr != nil {
		t.Fatalf("response close error = %v, want nil after an observed truncated read", got.CloseErr)
	}
	if got.DownstreamBody != firstFrame {
		t.Fatalf("partial downstream body = %q, want exactly the first frame %q", got.DownstreamBody, firstFrame)
	}
	if strings.Contains(got.DownstreamBody, "private-upstream") {
		t.Fatal("upstream error payload leaked into the partial downstream body")
	}
	if got.SSETail != "" {
		t.Fatalf("complete partial frame left an unexpected diagnostic tail %q", got.SSETail)
	}
	if got.HTTPErrorCode != "" {
		t.Fatalf("committed abort reported a local HTTP error code %q", got.HTTPErrorCode)
	}
	if !got.DurableObserved {
		t.Fatal("committed abort lost its durable request row")
	}
	if got.TerminalState != "failed" || got.CommitState != "yes" || got.UsageState != "missing" || got.ErrorCode != "stream_failed" {
		t.Fatalf("durable outcome = %q/%q/%q/%q, want failed/yes/missing/stream_failed", got.TerminalState, got.CommitState, got.UsageState, got.ErrorCode)
	}
	if !slices.Equal(got.OrderedSemanticEvents, []string{"role:assistant"}) {
		t.Fatalf("ordered semantic events = %#v, want only the frame before the abort", got.OrderedSemanticEvents)
	}
	if raw := got.Fields["downstream_event_0.raw"]; raw != firstFrame {
		t.Fatalf("raw first frame = %q, want %q", raw, firstFrame)
	}
}
