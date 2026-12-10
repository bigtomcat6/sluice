package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/configured"
	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
)

const (
	plain422Body          = `{"error":"SYNTHETIC_ORDINARY_422"}`
	bodySizeRejectionBody = `{"error":{"code":"request_too_large","message":"SYNTHETIC_BODY_SIZE"}}`
	// A structured body-size rejection carries a finite non-request class as
	// well. The exact body-size signal still owns the terminal: it is separate
	// from the image guard and from the broader 400/422 status mapping.
	structuredBodySizeBody = `{"error":{"type":"server_error","code":"request_too_large","message":"SYNTHETIC_BODY_SIZE"}}`
)

// A complete plain 422 is a candidate rejection like 404: it moves to the next
// frozen candidate and a verified answer on that candidate corroborates the
// rejection for the C60 tier.
func TestPlain422SwitchesToNextCandidate(t *testing.T) {
	var mu sync.Mutex
	var hosts []string
	d, st := attemptDispatcher(t, 2, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		hosts = append(hosts, r.URL.Host)
		mu.Unlock()
		switch r.URL.Host {
		case "127.0.0.1:12345":
			return hotResponse(http.StatusUnprocessableEntity, plain422Body), nil
		case "b.invalid":
			return hotResponse(http.StatusOK, hotOK), nil
		default:
			t.Fatalf("unexpected host %s", r.URL.Host)
			return nil, nil
		}
	}))
	w, err := failoverDispatch(d, context.Background(), false)
	if err != nil || w.Code != http.StatusOK {
		t.Fatalf("plain 422 switch: status=%d err=%v body=%s", w.Code, err, w.Body.String())
	}
	mu.Lock()
	got := append([]string(nil), hosts...)
	mu.Unlock()
	if len(got) != 2 || got[0] != "127.0.0.1:12345" || got[1] != "b.invalid" {
		t.Fatalf("sends = %v", got)
	}
	waitCompletionIdle(t, d.queue)
	row, readErr := st.ReadHistoryDetail(context.Background(), fmt.Sprintf("%032x", 1))
	if readErr != nil || row.Request.AttemptCount != 2 || len(row.Attempts) != 2 ||
		row.Attempts[0].Provider != "fake" || row.Attempts[1].Provider != "b" {
		t.Fatalf("plain 422 metadata: %+v attempts=%+v err=%v", row.Request, row.Attempts, readErr)
	}
	if state, _ := finalHealthState(t, d, "fake", "large", "C1_FAKE_SECRET"); state != "cooling" {
		t.Fatalf("successful alternate did not corroborate the plain 422: %s", state)
	}
	if state, _ := finalHealthState(t, d, "b", "large", "KEY_b"); state == "cooling" {
		t.Fatalf("successful alternate was cooled: %s", state)
	}
}

// An explicit body-size rejection is terminal and health-neutral. It is not an
// endpoint illness, so it must not send a backup or cool the rejecting target.
// The same evidence travels through both bounded readers: the Rust projection
// for a non-stream conversation and the Go reader for a stream. The exact
// signal is separate from the image guard, and a finite structured class does
// not turn it back into a fallback.
func TestExplicitBodySizeRejectionStaysTerminalAndHealthNeutral(t *testing.T) {
	for _, reader := range []struct {
		name   string
		stream bool
	}{
		{name: "projection", stream: false},
		{name: "go_reader", stream: true},
	} {
		for _, tc := range []struct {
			name       string
			status     int
			body       string
			wantStatus int
		}{
			{name: "bare_400", status: http.StatusBadRequest, body: bodySizeRejectionBody, wantStatus: http.StatusBadRequest},
			{name: "structured_400", status: http.StatusBadRequest, body: structuredBodySizeBody, wantStatus: http.StatusBadRequest},
			{name: "structured_422", status: http.StatusUnprocessableEntity, body: structuredBodySizeBody, wantStatus: http.StatusUnprocessableEntity},
		} {
			tc := tc
			t.Run(reader.name+"/"+tc.name, func(t *testing.T) {
				var mu sync.Mutex
				fakeSends, backupSends := 0, 0
				d, st := attemptDispatcher(t, 2, roundTripFunc(func(r *http.Request) (*http.Response, error) {
					mu.Lock()
					defer mu.Unlock()
					if r.URL.Host == "127.0.0.1:12345" {
						fakeSends++
						return hotResponse(tc.status, tc.body), nil
					}
					backupSends++
					return hotResponse(http.StatusOK, hotOK), nil
				}))
				for i := 1; i <= 3; i++ {
					w, err := failoverDispatchSession(d, context.Background(), reader.stream, fmt.Sprintf("body-size-%s-%d", tc.name, i))
					if err == nil || w.Code != tc.wantStatus {
						t.Fatalf("body-size %s %d: status=%d err=%v body=%s", tc.name, i, w.Code, err, w.Body.String())
					}
					if !strings.Contains(w.Body.String(), `"code":"upstream_rejected"`) || strings.Contains(w.Body.String(), "SYNTHETIC_BODY_SIZE") {
						t.Fatalf("body-size %s %d client body = %s", tc.name, i, w.Body.String())
					}
				}
				mu.Lock()
				gotFake, gotBackup := fakeSends, backupSends
				mu.Unlock()
				if gotFake != 3 || gotBackup != 0 {
					t.Fatalf("body-size %s sends fake=%d backup=%d, want 3/0", tc.name, gotFake, gotBackup)
				}
				if state, _ := finalHealthState(t, d, "fake", "large", "C1_FAKE_SECRET"); state == "cooling" {
					t.Fatalf("body-size %s cooled the target: %s", tc.name, state)
				}
				waitCompletionIdle(t, d.queue)
				row, readErr := st.ReadHistoryDetail(context.Background(), fmt.Sprintf("%032x", 1))
				if readErr != nil || row.Request.AttemptCount != 1 || len(row.Attempts) != 1 ||
					row.Attempts[0].UpstreamStatus == nil || *row.Attempts[0].UpstreamStatus != int64(tc.status) {
					t.Fatalf("body-size %s audit: %+v attempts=%+v err=%v", tc.name, row.Request, row.Attempts, readErr)
				}
			})
		}
	}
}

// The ordinary structured content rejection is still a candidate rejection.
// Only the exact body-size marker is terminal; this guards against restoring
// the broader image/content veto.
func TestStructuredContent400StillUsesCandidates(t *testing.T) {
	var mu sync.Mutex
	var hosts []string
	d, _ := attemptDispatcher(t, 2, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		hosts = append(hosts, r.URL.Host)
		mu.Unlock()
		if r.URL.Host == "127.0.0.1:12345" {
			return hotResponse(http.StatusBadRequest, `{"error":{"code":"content_policy_violation","message":"SYNTHETIC_CONTENT"}}`), nil
		}
		return hotResponse(http.StatusOK, hotOK), nil
	}))
	w, err := failoverDispatch(d, context.Background(), false)
	if err != nil || w.Code != http.StatusOK {
		t.Fatalf("structured content 400: status=%d err=%v body=%s", w.Code, err, w.Body.String())
	}
	mu.Lock()
	got := append([]string(nil), hosts...)
	mu.Unlock()
	if len(got) != 2 || got[0] != "127.0.0.1:12345" || got[1] != "b.invalid" {
		t.Fatalf("structured content 400 sends = %v", got)
	}
}

// Every frozen candidate is tried at most once. Exhaustion reports the last
// real rejection under the ordinary 400/422 client mapping, never the first.
func TestAllPlainRejectionsUseTheWholeAttemptBudget(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{name: "400", status: http.StatusBadRequest, body: ordinary400Body},
		{name: "422", status: http.StatusUnprocessableEntity, body: plain422Body},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var hosts []string
			d, st := attemptDispatcher(t, 3, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				mu.Lock()
				hosts = append(hosts, r.URL.Host)
				mu.Unlock()
				return hotResponse(tc.status, tc.body), nil
			}))
			w, err := failoverDispatch(d, context.Background(), false)
			if err == nil || w.Code != http.StatusBadRequest {
				t.Fatalf("all plain %s: status=%d err=%v body=%s", tc.name, w.Code, err, w.Body.String())
			}
			mu.Lock()
			got := append([]string(nil), hosts...)
			mu.Unlock()
			want := []string{"127.0.0.1:12345", "b.invalid", "c.invalid"}
			if len(got) != len(want) {
				t.Fatalf("plain %s sends = %v, want %v", tc.name, got, want)
			}
			for i := range want {
				if got[i] != want[i] {
					t.Fatalf("plain %s sends = %v, want %v", tc.name, got, want)
				}
			}
			if !strings.Contains(w.Body.String(), "[c] 上游拒绝了该请求") ||
				strings.Contains(w.Body.String(), "[fake]") || strings.Contains(w.Body.String(), "[b]") {
				t.Fatalf("plain %s terminal is not the last rejection: %s", tc.name, w.Body.String())
			}
			if got := w.Header().Get("Retry-After"); got != "" {
				t.Fatalf("plain %s inherited Retry-After %q", tc.name, got)
			}
			waitCompletionIdle(t, d.queue)
			row, readErr := st.ReadHistoryDetail(context.Background(), fmt.Sprintf("%032x", 1))
			if readErr != nil || row.Request.AttemptCount != 3 || len(row.Attempts) != 3 {
				t.Fatalf("plain %s metadata: %+v attempts=%+v err=%v", tc.name, row.Request, row.Attempts, readErr)
			}
			last := row.Attempts[2]
			if last.Provider != "c" || last.UpstreamStatus == nil || *last.UpstreamStatus != int64(tc.status) {
				t.Fatalf("plain %s last attempt = %+v", tc.name, last)
			}
			// The real upstream status stays audited while the ordinary
			// 400/422 client mapping is a 400.
			if row.Request.UpstreamStatus == nil || *row.Request.UpstreamStatus != int64(tc.status) {
				t.Fatalf("plain %s audited upstream status = %v", tc.name, row.Request.UpstreamStatus)
			}
		})
	}
}

// Any fallback-eligible structured 422 advances under the same attempt policy.
// A failover-enabled sequence that ends on one reports the ordinary 400 client
// mapping while the finite class keeps its code and message; the real upstream
// status stays in the attempt audit. A single send keeps the protocol's 422
// mapping.
func TestStructured422RejectionsUseTheFailoverTerminalMapping(t *testing.T) {
	for _, tc := range []struct {
		name        string
		body        string
		wantCode    string
		wantMessage string
	}{
		{
			name:        "request",
			body:        `{"error":{"type":"invalid_request_error","message":"SYNTHETIC_STRUCTURED_REQUEST"}}`,
			wantCode:    "upstream_rejected",
			wantMessage: "上游拒绝了该请求，请检查请求内容",
		},
		{
			name:        "content",
			body:        `{"error":{"code":"content_policy_violation","message":"SYNTHETIC_STRUCTURED_CONTENT"}}`,
			wantCode:    "upstream_rejected",
			wantMessage: "上游拒绝了该请求内容，请调整后重试",
		},
		{
			name:        "context",
			body:        `{"error":{"type":"invalid_request_error","code":"context_length_exceeded","message":"SYNTHETIC_STRUCTURED_CONTEXT"}}`,
			wantCode:    "context_length_exceeded",
			wantMessage: "上游上下文长度超过限制，请缩短输入后重试",
		},
		{
			name:        "temporary",
			body:        `{"error":{"type":"server_error","message":"SYNTHETIC_STRUCTURED_TEMPORARY"}}`,
			wantCode:    "upstream_rejected",
			wantMessage: "上游暂时不可用，请稍后重试",
		},
		{
			name:        "rate_limit",
			body:        `{"error":{"type":"rate_limit_error","message":"SYNTHETIC_STRUCTURED_RATE"}}`,
			wantCode:    "upstream_rejected",
			wantMessage: "上游触发速率限制，请稍后重试",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			sends := 0
			d, st := attemptDispatcher(t, 2, roundTripFunc(func(*http.Request) (*http.Response, error) {
				mu.Lock()
				sends++
				mu.Unlock()
				return hotResponse(http.StatusUnprocessableEntity, tc.body), nil
			}))
			protocolProvider(t, d, map[string]protocol.ID{
				"fake": protocol.OpenAIResponses,
				"b":    protocol.OpenAIResponses,
				"c":    protocol.OpenAIResponses,
			})
			w, err := failoverDispatch(d, context.Background(), false)
			if err == nil || w.Code != http.StatusBadRequest {
				t.Fatalf("structured %s 422: status=%d err=%v body=%s", tc.name, w.Code, err, w.Body.String())
			}
			// The status mapping changes, but the finite class still owns the
			// final code and message.
			if !strings.Contains(w.Body.String(), `"code":"`+tc.wantCode+`"`) ||
				!strings.Contains(w.Body.String(), "[b] "+tc.wantMessage) {
				t.Fatalf("structured %s 422 client body = %s", tc.name, w.Body.String())
			}
			mu.Lock()
			got := sends
			mu.Unlock()
			if got != 2 {
				t.Fatalf("structured %s 422 sends = %d, want the whole attempt budget", tc.name, got)
			}
			waitCompletionIdle(t, d.queue)
			row, readErr := st.ReadHistoryDetail(context.Background(), fmt.Sprintf("%032x", 1))
			if readErr != nil || row.Request.UpstreamStatus == nil || *row.Request.UpstreamStatus != http.StatusUnprocessableEntity {
				t.Fatalf("structured %s audited upstream status: %+v err=%v", tc.name, row.Request.UpstreamStatus, readErr)
			}
			if len(row.Attempts) != 2 {
				t.Fatalf("structured %s attempt rows = %+v", tc.name, row.Attempts)
			}
			for i, attempt := range row.Attempts {
				if attempt.UpstreamStatus == nil || *attempt.UpstreamStatus != http.StatusUnprocessableEntity {
					t.Fatalf("structured %s attempt %d = %+v", tc.name, i, attempt)
				}
			}
		})
	}
}

// A single send keeps the protocol's native 422 mapping. The shared Go
// conformance fixtures and the Rust error surface both expect this shape.
func TestSingleSend422KeepsProtocolMapping(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
	}{
		{name: "request", body: `{"error":{"type":"invalid_request_error","message":"SYNTHETIC_SINGLE_SEND"}}`},
		{name: "temporary", body: `{"error":{"type":"server_error","message":"SYNTHETIC_SINGLE_SEND"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sends int
			d, _ := attemptDispatcher(t, 1, roundTripFunc(func(*http.Request) (*http.Response, error) {
				sends++
				return hotResponse(http.StatusUnprocessableEntity, tc.body), nil
			}))
			protocolProvider(t, d, map[string]protocol.ID{"fake": protocol.OpenAIResponses, "b": protocol.OpenAIResponses})
			w, err := failoverDispatch(d, context.Background(), false)
			if err == nil || w.Code != http.StatusUnprocessableEntity || sends != 1 {
				t.Fatalf("single-send %s 422: status=%d sends=%d err=%v body=%s", tc.name, w.Code, sends, err, w.Body.String())
			}
		})
	}
}

// A plain Gemini Decisions 422 is also eligible for the failover terminal
// mapping: a multi-attempt route reports 400 while the decision adapter code,
// message and the audited upstream status remain unchanged.
func TestFailoverTerminalDecision422Reports400(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
	}{
		{
			name: "request_vocabulary",
			body: `{"error":{"code":"INVALID_ARGUMENT","message":"SYNTHETIC_DECISION_PRIVATE"}}`,
		},
		{
			name: "temporary_vocabulary",
			body: `{"error":{"status":"INTERNAL","message":"SYNTHETIC_DECISION_PRIVATE"}}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var hosts []string
			providers := []configured.ProviderSpec{
				systemOneDispatchProvider("a", "gemini-decisions", "m1"),
				systemOneDispatchProvider("b", "gemini-decisions", "m1"),
			}
			d, st, db := newSystemOneDispatchHarness(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
				mu.Lock()
				hosts = append(hosts, req.URL.Host)
				mu.Unlock()
				return &http.Response{StatusCode: http.StatusUnprocessableEntity, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(tc.body)), Request: req}, nil
			}), providers, []configured.EndpointSpec{
				systemOneDispatchEndpoint("build", []string{"a", "b"}, []routepolicy.Card{{Provider: "a"}, {Provider: "b"}}, 2),
			}, routepolicy.Policy{})
			w, err := decisionClientDispatch(d, protocol.GeminiDecisions, decisionGeminiBody())
			if err == nil || w.Code != http.StatusBadRequest {
				t.Fatalf("decision %s 422 terminal: status=%d err=%v body=%s", tc.name, w.Code, err, w.Body.String())
			}
			if code := decisionClientErrorCode(w.Body.Bytes()); code != "upstream_failed" {
				t.Fatalf("decision %s 422 code=%q body=%s", tc.name, code, w.Body.String())
			}
			if !strings.Contains(w.Body.String(), "the upstream decision request failed") {
				t.Fatalf("decision %s 422 message = %s", tc.name, w.Body.String())
			}
			mu.Lock()
			got := append([]string(nil), hosts...)
			mu.Unlock()
			if len(got) != 2 || got[0] != "a.example.invalid" || got[1] != "b.example.invalid" {
				t.Fatalf("decision %s 422 sends = %v", tc.name, got)
			}
			waitCompletionIdle(t, d.queue)
			row, readErr := st.ReadHistoryDetail(context.Background(), decisionRequestID(t, db))
			if readErr != nil || row.Request.AttemptCount != 2 || len(row.Attempts) != 2 ||
				row.Request.UpstreamStatus == nil || *row.Request.UpstreamStatus != http.StatusUnprocessableEntity {
				t.Fatalf("decision %s 422 audit: %+v attempts=%+v err=%v", tc.name, row.Request, row.Attempts, readErr)
			}
			for i, attempt := range row.Attempts {
				if attempt.UpstreamStatus == nil || *attempt.UpstreamStatus != http.StatusUnprocessableEntity {
					t.Fatalf("decision %s 422 attempt %d = %+v", tc.name, i, attempt)
				}
			}
		})
	}
}

// A single-send decision route keeps the adapter's native 422 status.
func TestSingleSendDecision422KeepsProtocolMapping(t *testing.T) {
	providers := []configured.ProviderSpec{systemOneDispatchProvider("a", "gemini-decisions", "m1")}
	d, _, _ := newSystemOneDispatchHarness(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		body := `{"error":{"code":"INVALID_ARGUMENT","message":"SYNTHETIC_DECISION_PRIVATE"}}`
		return &http.Response{StatusCode: http.StatusUnprocessableEntity, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	}), providers, []configured.EndpointSpec{
		systemOneDispatchEndpoint("build", []string{"a"}, []routepolicy.Card{{Provider: "a"}}, 1),
	}, routepolicy.Policy{})
	w, err := decisionClientDispatch(d, protocol.GeminiDecisions, decisionGeminiBody())
	if err == nil || w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("single-send decision 422: status=%d err=%v body=%s", w.Code, err, w.Body.String())
	}
}

// Once a downstream payload frame has been written, a later upstream stream
// failure is terminal: the request never moves to another candidate.
func TestPlainRejectionPolicyNeverMovesAfterDownstreamPayload(t *testing.T) {
	var calls atomic.Int32
	d, st := attemptDispatcher(t, 3, roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		pr, pw := io.Pipe()
		go func() {
			_, _ = pw.Write([]byte(chatContentFrame))
			time.Sleep(10 * time.Millisecond)
			_ = pw.CloseWithError(errors.New("synthetic post-payload reset"))
		}()
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: pr}, nil
	}), func(s *seams) { s.keepaliveInterval = 5 * time.Millisecond })
	w, err := failoverDispatch(d, context.Background(), true)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "hello-from-b") {
		t.Fatalf("committed stream terminal: status=%d err=%v body=%q", w.Code, err, w.Body.String())
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("post-payload failure moved to another candidate: sends=%d", got)
	}
	waitCompletionIdle(t, d.queue)
	rows, readErr := st.ReadAttempts(context.Background(), requestIDOne())
	if readErr != nil || len(rows) != 1 || rows[0].CommitState != "yes" {
		t.Fatalf("post-payload attempts: %+v %v", rows, readErr)
	}
}
