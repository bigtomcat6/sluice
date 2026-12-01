package app

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type toolMetricsTail struct {
	io.Reader
	delay time.Duration
}

func (r *toolMetricsTail) Read(p []byte) (int, error) {
	if r.delay > 0 {
		time.Sleep(r.delay)
		r.delay = 0
	}
	return r.Reader.Read(p)
}

// Exercise the real relay, completion queue and aggregate query together. Tool
// output must produce timing as well as usage without any assistant text.
func TestToolOnlyStreamPersistsTimingAndSpeedSample(t *testing.T) {
	const first = "data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call-1\",\"type\":\"function\",\"function\":{\"name\":\"ping\",\"arguments\":\"\"}}]}}]}\n\n"
	const rest = "data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"name\":null,\"arguments\":\"{}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\ndata: {\"choices\":[],\"usage\":{\"prompt_tokens\":100,\"prompt_cache_hit_tokens\":75,\"completion_tokens\":40}}\n\ndata: [DONE]\n\n"
	d, st, q, _ := hotHarness(t, seams{roundTrip: hotRoundTripFunc(func(*http.Request) (*http.Response, error) {
		// Relay consumes and timestamps the complete first event before asking
		// for the tail. Start the measurable interval at that next Read, so a
		// scheduling delay before first-frame delivery cannot shorten it.
		body := io.MultiReader(strings.NewReader(first), &toolMetricsTail{Reader: strings.NewReader(rest), delay: 300 * time.Millisecond})
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(body)}, nil
	})})
	w := httptest.NewRecorder()
	if err := hotDispatch(d, w, json.RawMessage(`{"model":"deepseek","messages":[{"role":"user","content":"synthetic-prompt"}],"stream":true}`)); err != nil {
		t.Fatal(err)
	}
	hotShutdown(t, q, false)
	r := hotRecord(t, st, 1)
	if r.TTFTMS == nil || r.DurationMS == nil || r.OutputTokens == nil || *r.OutputTokens != 40 || r.Status != "completed" {
		t.Fatalf("completed tool output lost timing or usage: %+v", r)
	}
	if w.Body.String() != first+rest {
		t.Fatal("metrics changed response bytes")
	}
	snapshot, err := st.ReadRoutingSnapshot(context.Background(), time.Now().UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.RouteStats) != 1 {
		t.Fatal("missing route sample")
	}
	s := snapshot.RouteStats[0]
	if s.SpeedRequests != 1 || s.SpeedOutputTokens != 40 || s.GenerationMS < 200 || s.PromptTokens != 100 || s.CachedTokens != 75 {
		t.Fatalf("tool request excluded from speed/cache aggregates: %+v", s)
	}
}
