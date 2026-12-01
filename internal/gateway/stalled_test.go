package gateway

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
)

type abortDuringHeader struct {
	*httptest.ResponseRecorder
	gate     *CommitGate
	statuses int
}

func (w *abortDuringHeader) Header() http.Header {
	w.gate.TryAbort()
	return w.ResponseRecorder.Header()
}
func (w *abortDuringHeader) WriteHeader(status int) {
	w.statuses++
	w.ResponseRecorder.WriteHeader(status)
}

// A denied attempt must restore the original map (including existing safe
// headers), not leave SSE Content-Type, provider hints or local Retry-After.
func TestStalledPreparedHeadersRestored(t *testing.T) {
	for _, local := range []bool{false, true} {
		t.Run(map[bool]string{false: "upstream", true: "local"}[local], func(t *testing.T) {
			gate := NewCommitGate()
			w := &abortDuringHeader{ResponseRecorder: httptest.NewRecorder(), gate: gate}
			original := http.Header{"X-Local": {"retained"}, "Content-Type": {"original"}}
			for name, values := range original {
				w.ResponseRecorder.Header()[name] = append([]string(nil), values...)
			}
			c := newCommitter(w)
			c.gate = gate
			var committed bool
			if local {
				committed = c.commitLocal(429, "9")
			} else {
				committed = c.commit(&http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}, "X-Request-Id": {"upstream-hint"}, "Retry-After": {"9"}}})
			}
			if committed || w.statuses != 0 || gate.State() != CommitNo || c.state != CommitNo || c.wroteHeader || !reflect.DeepEqual(w.ResponseRecorder.Header(), original) {
				t.Fatalf("denied prepared headers/status stranded: committed=%v header=%v", committed, w.ResponseRecorder.Header())
			}
			// Sequential ownership passes back to the dispatcher's local response.
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(504)
			if w.statuses != 1 || w.Code != 504 || w.Header().Get("Retry-After") != "" || w.Header().Get("X-Request-Id") != "" {
				t.Fatal("local response inherited prepared hints")
			}
		})
	}
}

// A header-only response is committed before WriteHeader is attempted; allowing
// an abort at that writer barrier would produce two downstream statuses.
func TestStalledCommitRace(t *testing.T) {
	t.Run("headers without body", func(t *testing.T) {
		gate := NewCommitGate()
		w := httptest.NewRecorder()
		c := newCommitter(w)
		c.gate = gate
		c.commit(&http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}})
		if gate.State() != CommitYes || gate.TryAbort() || w.Body.Len() != 0 {
			t.Fatal("header-only response not protected")
		}
	})
	t.Run("unknown sticky", func(t *testing.T) {
		gate := NewCommitGate()
		gate.state = CommitUnknown
		if gate.TryAbort() || gate.TryCommit() || gate.State() != CommitUnknown {
			t.Fatal("unknown commit became abortable/known")
		}
		w := httptest.NewRecorder()
		resp := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"choices":[{"index":0,"message":{"content":"OK"},"finish_reason":"stop"}]}`))}
		res, err := Relay(context.Background(), w, resp, RelayOptions{RequestID: "unknown-test", CommitGate: gate})
		if err == nil || res.CommitState != CommitUnknown || w.Body.Len() != 0 || len(w.Header()) != 0 {
			t.Fatal("relay downgraded unknown to abortable/rewriteable no")
		}
	})
	t.Run("abort blocks all relay output", func(t *testing.T) {
		for _, status := range []int{200, 400, 503} {
			gate := NewCommitGate()
			if !gate.TryAbort() {
				t.Fatal("no abort winner")
			}
			w := httptest.NewRecorder()
			resp := &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"choices":[{"index":0,"message":{"content":"OK"},"finish_reason":"stop"}]}`))}
			res, err := Relay(context.Background(), w, resp, RelayOptions{RequestID: "stall-test", CommitGate: gate})
			if err == nil || w.Body.Len() != 0 || len(w.Header()) != 0 || res.CommitState != CommitNo {
				t.Fatal("aborted relay wrote header/status/body")
			}
		}
	})
	t.Run("single winner", func(t *testing.T) {
		for i := 0; i < 100; i++ {
			gate := NewCommitGate()
			start := make(chan struct{})
			var wg sync.WaitGroup
			wg.Add(2)
			var commit, abort bool
			go func() { defer wg.Done(); <-start; commit = gate.TryCommit() }()
			go func() { defer wg.Done(); <-start; abort = gate.TryAbort() }()
			close(start)
			wg.Wait()
			if commit == abort {
				t.Fatal("commit/abort did not have exactly one winner")
			}
		}
	})
}
