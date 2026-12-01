package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/gateway"
	"sluice/internal/privacy"
	"sluice/internal/protocol"
	"sluice/internal/responsemodel"
	"sluice/internal/session"
	"sluice/internal/store"
	"sluice/internal/upstream"
	"sluice/internal/usage"
)

func protocolProvider(t *testing.T, d *Dispatcher, protocols map[string]protocol.ID) {
	t.Helper()
	doc, err := credentials.ReadRouter(filepath.Join(os.Getenv("HOME"), "router.json"))
	if err != nil {
		t.Fatal(err)
	}
	for i := range doc.Providers {
		if id, ok := protocols[doc.Providers[i].ID]; ok {
			doc.Providers[i].Protocol = id
			if id == protocol.Gemini {
				// Gemini's model is a single URL path segment, not a wire name
				// that may carry a vendor slash.
				for j := range doc.Providers[i].Models {
					wire := doc.Providers[i].Models[j].Upstream
					if wire == "" {
						wire = doc.Providers[i].Models[j].Model
					}
					doc.Providers[i].Models[j].Upstream = strings.ReplaceAll(wire, "/", "-")
				}
			}
		}
	}
	if _, err := d.router.PutConfig(context.Background(), session.ConfigUpdate{BaseRevision: d.runtime.Load().Revision(), Models: doc.Models, Providers: doc.Providers, Links: doc.Links}); err != nil {
		t.Fatal(err)
	}
	d.syncHealthConfig()
}

func protocolGeminiDispatch(d *Dispatcher, stream bool) (*httptest.ResponseRecorder, error) {
	body := json.RawMessage(`{"contents":[{"role":"user","parts":[{"text":"synthetic-prompt"}]}]}`)
	w := httptest.NewRecorder()
	err := d.DispatchRequest(context.Background(), w, configured.RequestContext{EndpointID: "build", Resource: string(protocol.Gemini), Protocol: protocol.Gemini, Stream: stream}, http.Header{"X-Session-Id": {"synthetic-gemini"}}, body)
	return w, err
}

func requestIDOne() string { return fmt.Sprintf("%032x", 1) }

func TestProtocolAttemptOwnership(t *testing.T) {
	const id = "00000000000000000000000000000001"
	var st *store.Store
	var prepareKeys, prepareBodies []string
	var metas []privacy.RequestMeta
	var events []string
	var handles []*privacy.Restorer
	var bodies []string
	calls := 0
	d, storeRef := attemptDispatcher(t, 2, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read transport body: %v", err)
		}
		bodies = append(bodies, string(raw))
		if calls == 1 {
			return hotResponse(503, `{}`), nil
		}
		return hotResponse(200, `{}`), nil
	}), func(s *seams) {
		s.relay = func(context.Context, http.ResponseWriter, *http.Response, gateway.RelayOptions) (gateway.RelayResult, error) {
			return gateway.RelayResult{TerminalState: gateway.TerminalCompleted, CommitState: gateway.CommitYes, DownstreamStatus: 200, UpstreamStatus: 200, StartedAt: time.Now().Add(-time.Millisecond), FinishedAt: time.Now()}, nil
		}
	})
	st = storeRef
	protocolProvider(t, d, map[string]protocol.ID{"fake": protocol.OpenAIChat, "b": protocol.Gemini})
	_, journal := privacyFixture(t, d, true, "")
	d.privacyObserve = func(event string) { events = append(events, event) }
	d.privacyMetaObserve = func(meta privacy.RequestMeta) { metas = append(metas, meta) }
	prepare := upstream.PrepareNativeRequest
	d.prepare = func(route configured.Route, body json.RawMessage, stream bool, key, hash string) (upstream.PreparedRequest, error) {
		prepareKeys = append(prepareKeys, key)
		prepareBodies = append(prepareBodies, string(body))
		if len(prepareKeys) == 2 {
			rows, err := st.ReadAttempts(context.Background(), id)
			if err != nil {
				t.Errorf("read first attempt barrier: %v", err)
			} else if len(rows) < 1 || rows[0].Number != 1 || rows[0].Status != "failed" || rows[0].UpstreamStatus == nil || *rows[0].UpstreamStatus != 503 {
				t.Errorf("first attempt was not durably settled before the mapping release: %+v", rows)
			}
		}
		out, err := prepare(route, body, stream, key, hash)
		if err != nil {
			t.Errorf("prepare candidate %d api=%s: %+v", len(prepareKeys), route.API, err)
		}
		return out, err
	}
	d.relay = func(ctx context.Context, w http.ResponseWriter, resp *http.Response, options gateway.RelayOptions) (gateway.RelayResult, error) {
		handles = append(handles, options.PrivacyRestorer)
		return gateway.RelayResult{TerminalState: gateway.TerminalCompleted, CommitState: gateway.CommitYes, DownstreamStatus: 200, UpstreamStatus: 200, StartedAt: time.Now().Add(-time.Millisecond), FinishedAt: time.Now()}, nil
	}

	w, err := failoverDispatch(d, context.Background(), false)
	if err != nil || w.Code != http.StatusOK || calls != 2 {
		t.Fatalf("ownership dispatch: sends=%d status=%d err=%v", calls, w.Code, err)
	}
	if len(prepareKeys) != 2 || prepareKeys[0] != "C1_FAKE_SECRET" || prepareKeys[1] != "KEY_b" {
		t.Fatalf("per-attempt credentials: %v", prepareKeys)
	}
	if len(prepareBodies) != 2 || !strings.Contains(prepareBodies[0], `"messages"`) || !strings.Contains(prepareBodies[1], `"contents"`) || prepareBodies[0] == prepareBodies[1] {
		t.Fatalf("per-attempt candidate bodies were reused or not converted: %q / %q", prepareBodies[0], prepareBodies[1])
	}
	if len(bodies) != 2 || strings.Contains(bodies[0], "synthetic-prompt") || strings.Contains(bodies[1], "synthetic-prompt") {
		t.Fatalf("prepared privacy bodies were not masked per native target: %q / %q", bodies[0], bodies[1])
	}
	if !strings.Contains(bodies[0], `"messages"`) || !strings.Contains(bodies[1], `"contents"`) {
		t.Fatalf("transport bodies did not keep their native targets: %q / %q", bodies[0], bodies[1])
	}
	if len(metas) != 2 || metas[0].ProviderID != "fake" || metas[1].ProviderID != "b" || !strings.Contains(metas[1].BaseURL, "b.invalid") {
		t.Fatalf("privacy target metadata: %+v", metas)
	}
	joined := strings.Join(events, ",")
	if strings.Count(joined, "prepared") != 2 || strings.Count(joined, "close") != 2 || strings.Count(joined, "finish") != 1 {
		t.Fatalf("per-candidate privacy lifetime: %v", events)
	}
	if len(handles) != 1 || handles[0] == nil {
		t.Fatalf("final candidate restorer missing: %+v", handles)
	}
	if _, restoreErr := handles[0].RestoreText("probe", privacy.PlainText); restoreErr == nil {
		t.Fatal("final restorer survived the logical request")
	}
	record, err := journal.Get(context.Background(), id)
	if err != nil || record.Provider != "b" || !record.DispatchAttempted || record.UpstreamStatus == nil || *record.UpstreamStatus != 200 {
		t.Fatalf("one logical journal record did not describe the final target: %+v %v", record, err)
	}
	waitCompletionIdle(t, d.queue)
	detail, err := st.ReadHistoryDetail(context.Background(), requestIDOne())
	if err != nil || len(detail.Attempts) != 2 || detail.Attempts[0].Status != "failed" || detail.Attempts[0].UpstreamStatus == nil || *detail.Attempts[0].UpstreamStatus != 503 || detail.Attempts[1].Status != "completed" || detail.Attempts[1].Provider != "b" || detail.Request.EffectiveProvider == nil || *detail.Request.EffectiveProvider != "b" {
		t.Fatalf("attempt/dispatch facts: %+v %v", detail, err)
	}
}

func TestProtocolAttemptFacts(t *testing.T) {
	t.Run("observed usage and dispatch facts", func(t *testing.T) {
		const id = "00000000000000000000000000000001"
		var st *store.Store
		calls := 0
		d, storeRef := attemptDispatcher(t, 2, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			rows, err := st.ReadAttempts(context.Background(), id)
			if err != nil {
				t.Errorf("attempt row read: %v", err)
			} else {
				switch calls {
				case 1:
					if len(rows) != 1 || rows[0].Status != "inflight" {
						t.Errorf("StartAttempt was not durable before the first transport call: %+v", rows)
					}
				case 2:
					if len(rows) != 2 || rows[0].Status != "failed" || rows[1].Status != "inflight" {
						t.Errorf("second attempt facts: %+v", rows)
					}
				}
			}
			if calls == 1 {
				return hotResponse(503, `{}`), nil
			}
			return hotResponse(200, `{}`), nil
		}), func(s *seams) {
			s.relay = func(context.Context, http.ResponseWriter, *http.Response, gateway.RelayOptions) (gateway.RelayResult, error) {
				return gateway.RelayResult{
					TerminalState: gateway.TerminalCompleted, CommitState: gateway.CommitYes,
					DownstreamStatus: 200, UpstreamStatus: 200,
					StartedAt: time.Now().Add(-time.Millisecond), FinishedAt: time.Now(),
					ResponseModel: &responsemodel.Observation{ReturnedModel: "native-returned"},
					Usage: &usage.Observation{Usage: usage.Usage{
						PromptTokens: ptrInt64(101), CachedTokens: ptrInt64(7), OutputTokens: ptrInt64(13),
					}, State: usage.UsageComplete},
					RawUsage: json.RawMessage(`{"prompt_tokens":1,"completion_tokens":2}`),
				}, nil
			}
		})
		st = storeRef
		w, err := failoverDispatch(d, context.Background(), false)
		if err != nil || w.Code != http.StatusOK || calls != 2 {
			t.Fatalf("facts dispatch: sends=%d status=%d err=%v", calls, w.Code, err)
		}
		waitCompletionIdle(t, d.queue)
		detail, err := st.ReadHistoryDetail(context.Background(), requestIDOne())
		if err != nil || len(detail.Attempts) != 2 {
			t.Fatalf("attempt detail: %+v %v", detail, err)
		}
		first, second := detail.Attempts[0], detail.Attempts[1]
		if first.Status != "failed" || first.UpstreamStatus == nil || *first.UpstreamStatus != 503 || first.DispatchStarted == nil || !*first.DispatchStarted || first.ResponseModel != nil {
			t.Fatalf("first attempt facts: %+v", first)
		}
		if second.Status != "completed" || second.Provider != "b" || second.UpstreamStatus == nil || *second.UpstreamStatus != 200 || second.DispatchStarted == nil || !*second.DispatchStarted {
			t.Fatalf("second attempt facts: %+v", second)
		}
		if second.PromptTokens == nil || *second.PromptTokens != 101 || second.CachedTokens == nil || *second.CachedTokens != 7 || second.OutputTokens == nil || *second.OutputTokens != 13 || second.UsageState == nil || *second.UsageState != "complete" {
			t.Fatalf("native usage was reparsed from raw Chat: %+v", second)
		}
		if second.ResponseModel == nil || second.ResponseModel.ReturnedModel != "native-returned" {
			t.Fatalf("attempt response model: %+v", second.ResponseModel)
		}
		if detail.Request.PromptTokens == nil || *detail.Request.PromptTokens != 101 || detail.Request.CachedTokens == nil || *detail.Request.CachedTokens != 7 || detail.Request.OutputTokens == nil || *detail.Request.OutputTokens != 13 || detail.Request.Status != "completed" {
			t.Fatalf("completion did not consume the observed native usage: %+v", detail.Request)
		}
	})

	t.Run("observed unknown is not replaced by raw", func(t *testing.T) {
		d, st := attemptDispatcher(t, 1, roundTripFunc(func(*http.Request) (*http.Response, error) {
			return hotResponse(200, `{}`), nil
		}), func(s *seams) {
			s.relay = func(context.Context, http.ResponseWriter, *http.Response, gateway.RelayOptions) (gateway.RelayResult, error) {
				return gateway.RelayResult{
					TerminalState: gateway.TerminalCompleted, CommitState: gateway.CommitYes,
					DownstreamStatus: 200, UpstreamStatus: 200,
					StartedAt: time.Now().Add(-time.Millisecond), FinishedAt: time.Now(),
					Usage:    &usage.Observation{State: usage.UsageMissing},
					RawUsage: json.RawMessage(`{"prompt_tokens":1,"completion_tokens":2}`),
				}, nil
			}
		})
		w, err := failoverDispatch(d, context.Background(), false)
		if err != nil || w.Code != http.StatusOK {
			t.Fatalf("unknown usage dispatch: status=%d err=%v", w.Code, err)
		}
		waitCompletionIdle(t, d.queue)
		detail, err := st.ReadHistoryDetail(context.Background(), requestIDOne())
		if err != nil || len(detail.Attempts) != 1 {
			t.Fatalf("unknown usage detail: %+v %v", detail, err)
		}
		request, attempt := detail.Request, detail.Attempts[0]
		if request.PromptTokens != nil || request.CachedTokens != nil || request.OutputTokens != nil || request.UsageState == nil || *request.UsageState != "missing" {
			t.Fatalf("observed unknown was replaced by raw Chat usage: %+v", request)
		}
		if attempt.PromptTokens != nil || attempt.CachedTokens != nil || attempt.OutputTokens != nil || attempt.UsageState == nil || *attempt.UsageState != "missing" {
			t.Fatalf("attempt observed unknown was replaced by raw Chat usage: %+v", attempt)
		}
	})

	t.Run("later local failure preserves earlier facts", func(t *testing.T) {
		const id = "00000000000000000000000000000001"
		calls, prepareCalls := 0, 0
		d, st := attemptDispatcher(t, 2, roundTripFunc(func(*http.Request) (*http.Response, error) {
			calls++
			return hotResponse(503, `{"error":{"message":"rate"},"usage":{"prompt_tokens":9,"completion_tokens":1,"prompt_tokens_details":{"cached_tokens":2}}}`), nil
		}))
		prepare := upstream.PrepareNativeRequest
		d.prepare = func(route configured.Route, body json.RawMessage, stream bool, key, hash string) (upstream.PreparedRequest, error) {
			prepareCalls++
			if prepareCalls == 2 {
				return upstream.PreparedRequest{}, &upstream.Error{Code: upstream.CodeInvalidTarget, Detail: "synthetic later preparation failure"}
			}
			return prepare(route, body, stream, key, hash)
		}
		_, err := failoverDispatch(d, context.Background(), false)
		var appErr *Error
		if !errors.As(err, &appErr) || appErr.Code != "internal_error" {
			t.Fatalf("later local failure shape: %v", err)
		}
		if calls != 1 || prepareCalls != 2 {
			t.Fatalf("later local failure sent or skipped a candidate: sends=%d prepares=%d", calls, prepareCalls)
		}
		rows, readErr := st.ReadAttempts(context.Background(), id)
		if readErr != nil || len(rows) != 2 {
			t.Fatalf("attempt rows: %+v %v", rows, readErr)
		}
		if rows[0].Status != "failed" || rows[0].UpstreamStatus == nil || *rows[0].UpstreamStatus != 503 || rows[0].PromptTokens == nil || *rows[0].PromptTokens != 9 || rows[0].CachedTokens == nil || *rows[0].CachedTokens != 2 || rows[0].OutputTokens == nil || *rows[0].OutputTokens != 1 || rows[0].UsageState == nil || *rows[0].UsageState != "complete" {
			t.Fatalf("earlier attempt facts were lost: %+v", rows[0])
		}
		if rows[1].Status != "failed" || rows[1].UpstreamStatus != nil || rows[1].DispatchStarted == nil || *rows[1].DispatchStarted {
			t.Fatalf("later local attempt claimed a send: %+v", rows[1])
		}
	})
}

func TestProtocolAttemptStreamFreeze(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			type prepared struct {
				api         string
				stream      bool
				url, accept string
				expected    bool
			}
			var preparedCalls []prepared
			var bodies []string
			var relayOptions []gateway.RelayOptions
			calls := 0
			d, _ := attemptDispatcher(t, 2, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				raw, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("read body: %v", err)
				}
				bodies = append(bodies, string(raw))
				if calls == 1 {
					return hotResponse(503, `{}`), nil
				}
				return hotResponse(200, `{}`), nil
			}), func(s *seams) {
				s.relay = func(_ context.Context, _ http.ResponseWriter, _ *http.Response, options gateway.RelayOptions) (gateway.RelayResult, error) {
					relayOptions = append(relayOptions, options)
					return gateway.RelayResult{TerminalState: gateway.TerminalCompleted, CommitState: gateway.CommitYes, DownstreamStatus: 200, UpstreamStatus: 200, StartedAt: time.Now().Add(-time.Millisecond), FinishedAt: time.Now()}, nil
				}
			})
			protocolProvider(t, d, map[string]protocol.ID{"fake": protocol.Gemini, "b": protocol.OpenAIChat})
			privacyFixture(t, d, true, "")
			prepare := upstream.PrepareNativeRequest
			d.prepare = func(route configured.Route, body json.RawMessage, frozen bool, key, hash string) (upstream.PreparedRequest, error) {
				out, err := prepare(route, body, frozen, key, hash)
				preparedCalls = append(preparedCalls, prepared{api: route.API, stream: frozen, url: out.URL, accept: out.Header.Get("Accept"), expected: out.ExpectedStream})
				if err != nil {
					t.Errorf("prepare candidate %d api=%s stream=%v: %+v", len(preparedCalls), route.API, frozen, err)
				}
				return out, err
			}
			w, err := protocolGeminiDispatch(d, stream)
			if err != nil || w.Code != http.StatusOK || calls != 2 {
				t.Fatalf("frozen stream dispatch: sends=%d status=%d err=%+v", calls, w.Code, err)
			}
			if len(preparedCalls) != 2 {
				t.Fatalf("prepare calls: %+v", preparedCalls)
			}
			first, second := preparedCalls[0], preparedCalls[1]
			if first.api != "gemini" || first.stream != stream || first.expected != stream {
				t.Fatalf("first candidate did not consume the frozen mode: %+v", first)
			}
			if stream {
				if !strings.Contains(first.url, ":streamGenerateContent?alt=sse") || first.accept != "text/event-stream" {
					t.Fatalf("gemini stream target: %+v", first)
				}
			} else if !strings.Contains(first.url, ":generateContent") || strings.Contains(first.url, "streamGenerateContent") || first.accept != "application/json" {
				t.Fatalf("gemini ordinary target: %+v", first)
			}
			if second.api != "openai-compatible" || second.stream != stream || second.expected != stream || !strings.HasSuffix(second.url, "/chat/completions") {
				t.Fatalf("protocol-changing candidate did not keep the frozen mode: %+v", second)
			}
			if len(relayOptions) != 1 || relayOptions[0].ClientProtocol != protocol.Gemini || relayOptions[0].UpstreamProtocol != protocol.OpenAIChat || relayOptions[0].ExpectedStream != stream {
				t.Fatalf("relay options did not keep frozen protocols/mode: %+v", relayOptions)
			}
			if len(bodies) != 2 || strings.Contains(bodies[0], "synthetic-prompt") || strings.Contains(bodies[1], "synthetic-prompt") || !strings.Contains(bodies[0], `"contents"`) || !strings.Contains(bodies[1], `"messages"`) {
				t.Fatalf("privacy changed target or mode: %q / %q", bodies[0], bodies[1])
			}
		})
	}

	t.Run("inconsistent expected stream fails before transport", func(t *testing.T) {
		calls, prepareCalls := 0, 0
		d, _ := attemptDispatcher(t, 2, roundTripFunc(func(*http.Request) (*http.Response, error) {
			calls++
			return hotResponse(200, hotOK), nil
		}))
		prepare := upstream.PrepareNativeRequest
		d.prepare = func(route configured.Route, body json.RawMessage, stream bool, key, hash string) (upstream.PreparedRequest, error) {
			prepareCalls++
			out, err := prepare(route, body, stream, key, hash)
			out.ExpectedStream = !stream
			return out, err
		}
		w, err := failoverDispatch(d, context.Background(), false)
		var appErr *Error
		if !errors.As(err, &appErr) || appErr.Code != "internal_error" || appErr.Status != http.StatusInternalServerError {
			t.Fatalf("inconsistent mode shape: status=%d err=%v", w.Code, err)
		}
		if calls != 0 || prepareCalls != 1 {
			t.Fatalf("inconsistent mode leaked a send or another candidate: sends=%d prepares=%d", calls, prepareCalls)
		}
	})
}
