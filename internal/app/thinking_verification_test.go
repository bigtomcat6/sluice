package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/capacity"
	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/gateway"
	"sluice/internal/protocol"
	"sluice/internal/session"
	"sluice/internal/strictselection"
)

func TestThinkingVerificationLateConfirmationReleasesHeldZero(t *testing.T) {
	for _, warm := range []int{0, 2} {
		t.Run(fmt.Sprintf("prior-zeros=%d", warm), func(t *testing.T) {
			checkThinkingLateConfirmation(t, warm)
		})
	}
}

func checkThinkingLateConfirmation(t *testing.T, warm int) {
	t.Helper()
	const answer = `{"choices":[{"index":0,"message":{"role":"assistant","content":"synthetic-answer"PROOF},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":6,"completion_tokens_details":{"reasoning_tokens":0}}}`
	started, release := make(chan struct{}), make(chan struct{}, 1)
	done := make(chan *httptest.ResponseRecorder, 1)
	var sends atomic.Int32
	d := knownChatHarness(t, knownChatTarget{baseURL: "https://unlisted.example/v1", wireModel: "fake"}, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		proof := ""
		switch sends.Add(1) {
		case int32(warm + 1):
			close(started)
			select {
			case <-release:
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
		case int32(warm + 2):
			proof = `,"reasoning_content":"synthetic-proof"`
		}
		return hotResponse(200, strings.Replace(answer, "PROOF", proof, 1)), nil
	}))
	defer close(release)
	body := knownChatBody(false, `"reasoning_effort":"high"`)
	for i := range warm {
		id := fmt.Sprintf("warm-zero-%d", i)
		if w, _ := knownChatDispatch(d, id, body); w.Code != 200 || !strings.Contains(w.Body.String(), "synthetic-answer") {
			t.Errorf("%s: want normal answer, got %d %s", id, w.Code, w.Body)
		}
	}
	go func() { w, _ := knownChatDispatch(d, "held-zero", body); done <- w }()
	select {
	case <-started:
	case w := <-done:
		t.Fatalf("held request was refused before sending: %d %s", w.Code, w.Body)
	case <-time.After(5 * time.Second):
		t.Fatal("held send did not start")
	}
	if w, _ := knownChatDispatch(d, "proof", body); w.Code != 200 || !strings.Contains(w.Body.String(), "synthetic-proof") {
		t.Fatalf("proof request failed: %d %s", w.Code, w.Body)
	}
	release <- struct{}{}
	select {
	case w := <-done:
		if w.Code != 200 || !strings.Contains(w.Body.String(), "synthetic-answer") {
			t.Fatalf("late proof did not release the held zero: %d %s", w.Code, w.Body)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("held response did not finish")
	}
	if w, _ := knownChatDispatch(d, "after-proof", body); w.Code != 200 || sends.Load() != int32(warm+3) {
		t.Fatalf("held finish overwrote proof: %d %s (sends=%d)", w.Code, w.Body, sends.Load())
	}
}

func TestThinkingVerificationAbnormalZeroDoesNotCount(t *testing.T) {
	const answer = `{"choices":[{"index":0,"message":{"role":"assistant","content":"synthetic-answer"},"finish_reason":"FINISH"}],"usage":{"prompt_tokens":5,"completion_tokens":6,"completion_tokens_details":{"reasoning_tokens":0}}}`
	sends := 0
	d := knownChatHarness(t, knownChatTarget{baseURL: "https://unlisted.example/v1", wireModel: "fake"}, roundTripFunc(func(*http.Request) (*http.Response, error) {
		sends++
		finish := "stop"
		if sends == 2 {
			finish = "length"
		}
		return hotResponse(200, strings.Replace(answer, "FINISH", finish, 1)), nil
	}))
	body := knownChatBody(false, `"reasoning_effort":"high"`)
	for i, want := range []int{200, 502, 200, 502, 400} {
		w, _ := knownChatDispatch(d, fmt.Sprintf("turn-%d", i), body)
		if w.Code != want || want == 502 && !strings.Contains(w.Body.String(), gateway.CodeThinkingNotObserved) {
			t.Fatalf("turn %d: want %d, got %d %s", i+1, want, w.Code, w.Body)
		}
	}
}

func TestThinkingVerificationConflictingChatFinishDoesNotCount(t *testing.T) {
	const normal = "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"synthetic\"},\"finish_reason\":\"stop\"}]}\n\n"
	const length = "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"length\"}]}\n\n"
	const tail = "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":6,\"completion_tokens_details\":{\"reasoning_tokens\":0}}}\n\ndata: [DONE]\n\n"
	sends := 0
	d := knownChatHarness(t, knownChatTarget{baseURL: "https://unlisted.example/v1", wireModel: "fake"}, roundTripFunc(func(*http.Request) (*http.Response, error) {
		sends++
		wire := normal + tail
		if sends == 2 {
			wire = length + wire
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(wire))}, nil
	}))
	for i, want := range []int{200, 502, 200, 502, 400} {
		w, _ := knownChatDispatch(d, fmt.Sprintf("finish-%d", i), knownChatBody(true, `"reasoning_effort":"high"`))
		if w.Code != want || want == 502 && !strings.Contains(w.Body.String(), gateway.CodeThinkingNotObserved) {
			t.Fatalf("turn %d: want %d, got %d %s", i+1, want, w.Code, w.Body)
		}
	}
}

func TestThinkingVerificationPublicationFencesHeldResponse(t *testing.T) {
	for _, retire := range []bool{true, false} {
		t.Run(fmt.Sprintf("retire=%t", retire), func(t *testing.T) {
			started, done := make(chan struct{}), make(chan *httptest.ResponseRecorder, 1)
			release := make(chan struct{}, 1)
			defer func() {
				select {
				case release <- struct{}{}:
				default:
				}
			}()
			sends := 0
			d := knownChatHarness(t, knownChatTarget{baseURL: "https://unlisted.example/v1", wireModel: "fake"}, roundTripFunc(func(*http.Request) (*http.Response, error) {
				sends++
				if sends == 3 {
					close(started)
					<-release
				}
				return hotResponse(200, `{"choices":[{"index":0,"message":{"role":"assistant","content":"synthetic"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":6,"completion_tokens_details":{"reasoning_tokens":0}}}`), nil
			}))
			publish := func(change func(*credentials.RouterDocument)) {
				t.Helper()
				view, doc, err := d.router.PublishedConfiguration(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				change(&doc)
				if _, err := d.router.PutConfig(t.Context(), session.ConfigUpdate{BaseRevision: view.Revision(), Models: doc.Models, Providers: doc.Providers, Links: doc.Links}); err != nil {
					t.Fatal(err)
				}
			}
			overlay := func(temperature string) func(*credentials.RouterDocument) {
				return func(doc *credentials.RouterDocument) {
					doc.Links[0].Body = map[string]json.RawMessage{"temperature": json.RawMessage(temperature)}
				}
			}
			publish(overlay(`0.3`))
			body := knownChatBody(false, `"reasoning_effort":"high"`)
			for _, id := range []string{"warm-one", "warm-two"} {
				if w, _ := knownChatDispatch(d, id, body); w.Code != 200 {
					t.Fatalf("priming zero failed: %d %s", w.Code, w.Body)
				}
			}
			go func() { w, _ := knownChatDispatch(d, "held", body); done <- w }()
			select {
			case <-started:
			case w := <-done:
				t.Fatalf("held send was never reached: status=%d", w.Code)
			case <-time.After(5 * time.Second):
				t.Fatal("held send was never reached")
			}
			if retire {
				publish(overlay(`0.4`))
				publish(overlay(`0.3`))
			} else {
				publish(func(doc *credentials.RouterDocument) { doc.Providers[0].Name = "Unrelated display name" })
			}
			release <- struct{}{}
			want := 502
			if retire {
				want = 200
			}
			if w := <-done; w.Code != want {
				t.Fatalf("held paid failure changed: %d %s", w.Code, w.Body)
			}
			w, _ := knownChatDispatch(d, "later", body)
			if retire && (w.Code != 200 || sends != 4) || !retire && (w.Code != 400 || !strings.Contains(w.Body.String(), `"thinking_unsupported"`) || sends != 3) {
				t.Fatalf("later request saw the wrong policy generation: status=%d sends=%d body=%s", w.Code, sends, w.Body)
			}
		})
	}
}

func TestThinkingVerificationPaidFailureSettlesRate(t *testing.T) {
	for _, strict := range []bool{false, true} {
		t.Run(fmt.Sprintf("strict=%t", strict), func(t *testing.T) {
			sends := 0
			d, _, _, _, runtime := hotHarnessRT(t, seams{roundTrip: roundTripFunc(func(*http.Request) (*http.Response, error) {
				sends++
				return hotResponse(200, `{"choices":[{"index":0,"message":{"role":"assistant","content":"private-answer"},"finish_reason":"stop"}],"usage":{"prompt_tokens":800,"completion_tokens":100,"completion_tokens_details":{"reasoning_tokens":0}}}`), nil
			})})
			key := capacity.ScopeKey{Provider: "a"}
			engine := runtime.Capacity()
			body := json.RawMessage(`{"model":"deepseek","reasoning_effort":"high","messages":[{"role":"user","content":"synthetic"}]}`)
			for range 2 {
				warm := httptest.NewRecorder()
				_ = hotDispatch(d, warm, body)
				if warm.Code != 200 {
					t.Fatalf("priming zero failed: %d %s", warm.Code, warm.Body)
				}
			}
			engine.Publish(capacity.Config{key: {Concurrency: 1, Rates: []capacity.Rate{{Unit: capacity.UnitTokens, Per: capacity.PerMinute, Limit: 850}}}}, runtime.Load().Graph().UpstreamConfig())
			w := httptest.NewRecorder()
			if strict {
				a := strictselection.NewAuthority()
				pair, err := a.Register("opencode-1", "/workspace")
				if err != nil {
					t.Fatal(err)
				}
				if _, err := a.SetSelection(pair.Scope.ID, 0, "deepseek", "a", "deepseek", runtime.Load()); err != nil {
					t.Fatal(err)
				}
				claim := strictClaim(t, a, pair, "prompt-paid-zero", d)
				_ = d.DispatchStrict(t.Context(), w, strictRC(), sessionHeader("strict-session"), body, a, claim.Handle)
				if _, err := a.ResolveHandle(claim.Handle); err == nil {
					t.Fatal("failed binding remained active")
				}
			} else {
				_ = hotDispatch(d, w, body)
			}
			if w.Code != 502 || !strings.Contains(w.Body.String(), `"thinking_not_observed"`) || sends != 3 {
				t.Fatalf("paid failure was delivered or retried: status=%d sends=%d body=%q", w.Code, sends, w.Body.String())
			}
			snap := engine.Snapshot(1)
			if len(snap.Scopes) != 1 || len(snap.Scopes[0].Rates) != 1 || snap.Scopes[0].Rates[0].Used != 900 || snap.Scopes[0].Rates[0].UsedUnknown || snap.HoldsTotal != 0 {
				t.Fatalf("actual paid usage or no-hold settlement lost: %+v", snap)
			}
		})
	}
}

func TestThinkingVerificationStrictStreamHTTP(t *testing.T) {
	const answer = "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"private-answer\"}}]}\n\n"
	const finish = "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n"
	const zero = `data: {"choices":[],"usage":{"prompt_tokens":5,"completion_tokens":6,"completion_tokens_details":{"reasoning_tokens":0}}}` + "\n\n"
	for _, started := range []bool{false, true} {
		t.Run(fmt.Sprintf("started=%t", started), func(t *testing.T) {
			d, _, _, _, runtime := hotHarnessRT(t, seams{roundTrip: roundTripFunc(func(*http.Request) (*http.Response, error) {
				wire := answer + finish + zero + "data: [DONE]\n\n"
				if started {
					wire = answer
				}
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(wire))}, nil
			})})
			a := strictselection.NewAuthority()
			if !started {
				body := json.RawMessage(`{"model":"deepseek","stream":true,"reasoning_effort":"high","messages":[{"role":"user","content":"synthetic"}]}`)
				for range 2 {
					warm := httptest.NewRecorder()
					_ = hotDispatch(d, warm, body)
					if warm.Code != 200 || !strings.Contains(warm.Body.String(), "[DONE]") {
						t.Fatalf("priming stream failed: %d %s", warm.Code, warm.Body)
					}
				}
			}
			pair, err := a.Register("opencode-1", "/workspace")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := a.SetSelection(pair.Scope.ID, 0, "deepseek", "a", "deepseek", runtime.Load()); err != nil {
				t.Fatal(err)
			}
			claim := strictClaim(t, a, pair, "prompt-strict-thinking", d)
			h := &dataHandler{runtime: runtime, hostPort: "127.0.0.1:8787", token: testDataTokenSentinel, dispatcher: d, limiter: gateway.NewLimiter(1), strict: a}
			s := httptest.NewServer(h)
			defer s.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			effort := "high"
			if started {
				effort = "none"
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.URL+"/v1/chat/completions", strings.NewReader(`{"model":"deepseek","stream":true,"reasoning_effort":"`+effort+`","messages":[{"role":"user","content":"synthetic"}]}`))
			if err != nil {
				t.Fatal(err)
			}
			req.Host = h.hostPort
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+testDataTokenSentinel)
			req.Header.Set("X-Opencode-Session", "strict-session")
			req.Header.Set("X-ModelRouter-Strict-Handle", claim.Handle)
			resp, err := s.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			body, readErr := io.ReadAll(resp.Body)
			if started {
				if resp.StatusCode != 200 || readErr == nil || !strings.Contains(string(body), "private-answer") {
					t.Fatalf("started stream was not reset: status=%d read=%v body=%q", resp.StatusCode, readErr, body)
				}
			} else if resp.StatusCode != 502 || readErr != nil || !strings.Contains(string(body), `"thinking_not_observed"`) || strings.Contains(string(body), "private-answer") {
				t.Fatalf("typed error was lost: status=%d read=%v body=%q", resp.StatusCode, readErr, body)
			}
		})
	}
}

func TestThinkingVerificationFutureRequests(t *testing.T) {
	for _, effort := range []string{"high", "max"} {
		for _, confirmFirst := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/confirmed=%t", effort, confirmFirst), func(t *testing.T) {
				sends := 0
				d := knownChatHarness(t, knownChatTarget{baseURL: "https://unlisted.example/v1", wireModel: "synthetic-no-template"}, roundTripFunc(func(r *http.Request) (*http.Response, error) {
					sends++
					reasoning := ""
					if sends == 1 && confirmFirst {
						reasoning = `,"reasoning_content":"synthetic-proof"`
					}
					return hotResponse(200, `{"choices":[{"index":0,"message":{"role":"assistant","content":"answer"`+reasoning+`},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":6,"completion_tokens_details":{"reasoning_tokens":0}}}`), nil
				}))
				required := knownChatBody(false, `"reasoning_effort":"`+effort+`"`)
				first, _ := knownChatDispatch(d, "first", required)
				second, _ := knownChatDispatch(d, "second", required)
				if confirmFirst {
					if first.Code != 200 || second.Code != 200 || sends != 2 {
						t.Fatalf("confirmed target: status=%d,%d sends=%d", first.Code, second.Code, sends)
					}
					return
				}
				third, _ := knownChatDispatch(d, "third", required)
				later, _ := knownChatDispatch(d, "later", required)
				if first.Code != 200 || second.Code != 200 || third.Code != 502 || later.Code != 400 || sends != 3 || !strings.Contains(later.Body.String(), `"thinking_unsupported"`) {
					t.Fatalf("want 200,200,502,400; got %d,%d,%d,%d, sends=%d, later=%s", first.Code, second.Code, third.Code, later.Code, sends, later.Body)
				}
				var envelope struct {
					RequestID string `json:"request_id"`
				}
				if err := json.Unmarshal(third.Body.Bytes(), &envelope); err != nil || envelope.RequestID == "" {
					t.Fatalf("missing safe attempt identity (%v): %s", err, third.Body)
				}
				attempts, err := d.store.ReadAttempts(t.Context(), envelope.RequestID)
				if err != nil || len(attempts) != 1 || attempts[0].ReasoningTokens == nil || *attempts[0].ReasoningTokens != 0 || attempts[0].OutputTokens == nil || *attempts[0].OutputTokens != 6 {
					t.Fatalf("paid usage not retained: attempts=%+v err=%v", attempts, err)
				}
				off, _ := knownChatDispatch(d, "off", knownChatBody(false, `"reasoning_effort":"none"`))
				if off.Code != 200 || sends != 4 {
					t.Fatalf("quarantine applied to an off request: status=%d sends=%d", off.Code, sends)
				}
			})
		}
	}
}

func TestThinkingVerificationOnlyLaterRequestUsesAlternate(t *testing.T) {
	var hosts []string
	d, st := failoverDispatcher(t, true, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		hosts = append(hosts, r.URL.Host)
		reasoning := ""
		if r.URL.Host == "b.invalid" {
			reasoning = `,"reasoning_content":"synthetic-proof"`
		}
		return hotResponse(200, `{"choices":[{"index":0,"message":{"role":"assistant","content":"answer"`+reasoning+`},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":6,"completion_tokens_details":{"reasoning_tokens":0}}}`), nil
	}))
	required := knownChatBody(false, `"reasoning_effort":"high"`)
	for _, id := range []string{"warm-one", "warm-two"} {
		if w, _ := knownChatDispatch(d, id, required); w.Code != 200 {
			t.Fatalf("priming zero failed: %d %s", w.Code, w.Body)
		}
	}
	one, _ := knownChatDispatch(d, "first-paid", required)
	if one.Code != 502 || len(hosts) != 3 || slices.Contains(hosts, "b.invalid") {
		t.Fatalf("failed paid response was replayed: status=%d hosts=%v", one.Code, hosts)
	}
	two, _ := knownChatDispatch(d, "later-compatible", required)
	if two.Code != 200 || len(hosts) != 4 || hosts[3] != "b.invalid" {
		t.Fatalf("later request did not bypass the blocked target: status=%d hosts=%v", two.Code, hosts)
	}
	attempts, err := st.ReadAttempts(t.Context(), "00000000000000000000000000000004")
	if err != nil || len(attempts) != 1 || attempts[0].Provider != "b" || attempts[0].Number != 1 {
		t.Fatalf("blocked target consumed a later attempt: attempts=%+v err=%v", attempts, err)
	}
}

func TestThinkingVerificationSharesRefusalAcrossLinks(t *testing.T) {
	var hosts []string
	d, _ := failoverDispatcher(t, true, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		hosts = append(hosts, r.URL.Host)
		reasoning := ""
		if r.URL.Host == "b.invalid" {
			reasoning = `,"reasoning_content":"synthetic-proof"`
		}
		return hotResponse(200, `{"choices":[{"index":0,"message":{"role":"assistant","content":"answer"`+reasoning+`},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":6,"completion_tokens_details":{"reasoning_tokens":0}}}`), nil
	}))
	view, doc, err := d.router.PublishedConfiguration(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	first, peer := doc.Links[0], doc.Links[0]
	first.Route, first.Attempts = first.Route[:1], 1
	peer.ID = "peer"
	publish := func(revision string, links ...credentials.RouterLink) {
		t.Helper()
		if _, err := d.router.PutConfig(t.Context(), session.ConfigUpdate{BaseRevision: revision, Models: doc.Models, Providers: doc.Providers, Links: links}); err != nil {
			t.Fatal(err)
		}
	}
	dispatch := func(link string) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		body := json.RawMessage(`{"model":"` + link + `","reasoning_effort":"high","messages":[{"role":"user","content":"synthetic"}]}`)
		_ = d.DispatchRequest(t.Context(), w, configured.RequestContext{EndpointID: link, Resource: "chat"}, http.Header{"X-Session-Id": {link}}, body)
		return w
	}
	publish(view.Revision(), first, peer)
	for range 2 {
		if w := dispatch(first.ID); w.Code != 200 {
			t.Fatalf("priming zero failed: %d %s", w.Code, w.Body)
		}
	}
	w := dispatch(first.ID)
	if w.Code != 502 || !strings.Contains(w.Body.String(), `"thinking_not_observed"`) || len(hosts) != 3 || slices.Contains(hosts, "b.invalid") {
		t.Fatalf("initial paid failure: status=%d hosts=%v body=%s", w.Code, hosts, w.Body)
	}
	failedHost := hosts[0]
	t.Run("existing_candidate", func(t *testing.T) {
		w := dispatch(peer.ID)
		if w.Code != 200 || !slices.Equal(hosts, []string{failedHost, failedHost, failedHost, "b.invalid"}) {
			t.Fatalf("equivalent candidate was not skipped: status=%d hosts=%v body=%s", w.Code, hosts, w.Body)
		}
	})
	t.Run("new_link_same_publication", func(t *testing.T) {
		view, _, err := d.router.PublishedConfiguration(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		first.ID = "later"
		publish(view.Revision(), first) // Replace both previous link IDs without retiring the effective policy.
		before := len(hosts)
		w := dispatch(first.ID)
		if w.Code != 400 || !strings.Contains(w.Body.String(), `"thinking_unsupported"`) || len(hosts) != before {
			t.Fatalf("replacement link lost the refusal: status=%d sends=%d body=%s", w.Code, len(hosts)-before, w.Body)
		}
	})
}

func TestThinkingVerificationSelectedChat(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, tc := range []struct {
			name, control, counter, reason string
			want                           int
		}{
			{"effort-only-zero", `"reasoning_effort":"high"`, `0`, "", 502},
			{"max-effort-zero", `"reasoning_effort":"max"`, `0`, "", 502},
			{"signature-only-zero", `"reasoning_effort":"high"`, `0`, `,"signature":"synthetic-signature"`, 502},
			{"off-zero", `"reasoning_effort":"none"`, `0`, "", 200},
			{"unset-zero", "", `0`, "", 200},
			{"required-null", `"reasoning_effort":"high"`, `null`, "", 200},
			{"required-invalid", `"reasoning_effort":"high"`, `"0"`, "", 200},
			{"required-positive-usage", `"reasoning_effort":"high"`, `3`, "", 200},
			{"required-positive-content", `"reasoning_effort":"high"`, `0`, `,"reasoning_content":"synthetic-reason"`, 200},
		} {
			t.Run(fmt.Sprintf("stream=%t/%s", stream, tc.name), func(t *testing.T) {
				sends := 0
				d := knownChatHarness(t, knownChatTarget{baseURL: "https://unlisted.example/v1", wireModel: "synthetic-no-template"}, roundTripFunc(func(r *http.Request) (*http.Response, error) {
					sends++
					body, err := io.ReadAll(r.Body)
					if err != nil || tc.control != "" && !strings.Contains(string(body), tc.control) || strings.Contains(string(body), "chat_template_kwargs") {
						t.Errorf("unexpected selected request; read error = %v", err)
					}
					u := `{"prompt_tokens":5,"completion_tokens":6,"completion_tokens_details":{"reasoning_tokens":` + tc.counter + `}}`
					if !stream {
						return hotResponse(200, `{"choices":[{"index":0,"message":{"role":"assistant","content":"synthetic-answer"`+tc.reason+`},"finish_reason":"stop"}],"usage":`+u+`}`), nil
					}
					return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(": synthetic-comment\n\n" +
						`data: {"choices":[{"index":0,"delta":{"content":"synthetic-answer"` + tc.reason + "}}]}\n\n" +
						"data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
						`data: {"choices":[],"usage":` + u + "}\n\ndata: [DONE]\n\n"))}, nil
				}))
				body := knownChatBody(stream, tc.control)
				wantSends := 1
				if tc.want == 502 {
					wantSends = 3
					for _, id := range []string{"warm-one", "warm-two"} {
						if w, _ := knownChatDispatch(d, id, body); w.Code != 200 {
							t.Fatalf("priming zero failed: %d %s", w.Code, w.Body)
						}
					}
				}
				w, err := knownChatDispatch(d, "thinking-verification", body)
				if w.Code != tc.want || sends != wantSends {
					t.Fatalf("status=%d want=%d, sends=%d, err=%v, body=%s", w.Code, tc.want, sends, err, w.Body)
				}
				if tc.want == 502 && (!strings.Contains(w.Body.String(), `"thinking_not_observed"`) || strings.Contains(w.Body.String(), "synthetic-") || w.Flushed) {
					t.Fatalf("unsafe or untyped rejection: flushed=%t body=%s", w.Flushed, w.Body)
				}
				if tc.want == 200 && (!strings.Contains(w.Body.String(), "synthetic-answer") || stream && !strings.Contains(w.Body.String(), "[DONE]")) {
					t.Fatalf("incomplete success: %s", w.Body)
				}
			})
		}
	}
}

func TestThinkingVerificationSelectedResponses(t *testing.T) {
	for _, native := range []bool{true, false} {
		for _, stream := range []bool{false, true} {
			for _, tc := range []struct {
				name, effort, counter, observation string
				status                             int
			}{
				{"zero", `"high"`, `0`, "explicit_zero", 502},
				{"positive", `"high"`, `3`, "observed", 200},
				{"no-reasoning-counter", `"high"`, ``, "unconfirmed", 200},
				{"off", `"none"`, `0`, "", 200},
				{"unset", ``, `0`, "", 200},
			} {
				t.Run(fmt.Sprintf("native=%t/stream=%t/%s", native, stream, tc.name), func(t *testing.T) {
					sends := 0
					w := httptest.NewRecorder()
					rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
						sends++
						wire, err := io.ReadAll(r.Body)
						control := `"reasoning":{"effort":` + tc.effort + `}`
						if !native {
							control = `"reasoning_effort":` + tc.effort
						}
						if err != nil || tc.effort != "" && !strings.Contains(string(wire), control) || tc.effort == "" && strings.Contains(string(wire), `"reasoning`) {
							t.Errorf("selected request did not carry the exact control: body=%s err=%v", wire, err)
						}
						return selectedResponsesFixture(native, stream, tc.counter), nil
					})
					var d *Dispatcher
					if native {
						// Native-to-native also exercises the budgeted instance producer.
						d, _ = instanceDispatchFixtureDocument(t, 2, func(doc *credentials.RouterDocument) {
							doc.Providers[0].Protocol = protocol.OpenAIResponses
						}, rt)
					} else {
						d, _ = attemptDispatcher(t, 2, rt)
					}
					control := ""
					if tc.effort != "" {
						control = `,"reasoning":{"effort":` + tc.effort + `}`
					}
					body := fmt.Appendf(nil, `{"model":"build","input":"synthetic-prompt","stream":%t%s}`, stream, control)
					facts := &requestFacts{}
					ctx := context.WithValue(t.Context(), requestLogKey{}, facts)
					rc := configured.RequestContext{EndpointID: "build", Resource: string(protocol.OpenAIResponses), Protocol: protocol.OpenAIResponses, Stream: stream}
					wantSends := 1
					if tc.status == 502 {
						wantSends = 3
						for _, id := range []string{"warm-one", "warm-two"} {
							warm := httptest.NewRecorder()
							_ = d.DispatchRequest(t.Context(), warm, rc, sessionHeader(id), body)
							if warm.Code != 200 {
								t.Fatalf("priming zero failed: %d %s", warm.Code, warm.Body)
							}
						}
					}
					err := d.DispatchRequest(ctx, w, rc, sessionHeader("selected-thinking"), body)
					if w.Code != tc.status || sends != wantSends || facts.thinkingVerification != tc.observation {
						t.Fatalf("status=%d want=%d sends=%d verification=%q want=%q err=%v body=%s", w.Code, tc.status, sends, facts.thinkingVerification, tc.observation, err, w.Body)
					}
					if tc.status == 502 {
						if w.Flushed || strings.Contains(w.Body.String(), "synthetic-answer") || !strings.Contains(w.Body.String(), `"thinking_not_observed"`) {
							t.Fatalf("paid zero reasoning committed or leaked the answer: %s", w.Body)
						}
					} else if err != nil || !strings.Contains(w.Body.String(), "synthetic-answer") || stream && !strings.Contains(w.Body.String(), `"response.completed"`) {
						t.Fatalf("successful answer not released: err=%v body=%s", err, w.Body)
					}
				})
			}
		}
	}
}

func selectedResponsesFixture(native, stream bool, counter string) *http.Response {
	frame := func(body string) string { return "data: " + body + "\n\n" }
	usage := `{"input_tokens":5,"output_tokens":6`
	details := "output_tokens_details"
	if !native {
		usage = `{"prompt_tokens":5,"completion_tokens":6`
		details = "completion_tokens_details"
	}
	if counter != "" {
		usage += `,"` + details + `":{"reasoning_tokens":` + counter + `}`
	}
	usage += `}`
	var wire string
	if native {
		response := `{"id":"resp_fake","model":"vendor/large","status":"completed","output":[{"type":"message","id":"msg_fake","role":"assistant","content":[{"type":"output_text","text":"synthetic-answer","annotations":[]}]}],"usage":` + usage + `}`
		if !stream {
			return hotResponse(200, response)
		}
		wire = frame(`{"type":"response.created","response":{"id":"resp_fake","model":"vendor/large","status":"in_progress","output":[]}}`) +
			frame(`{"type":"response.output_item.added","output_index":0,"item":{"type":"message","id":"msg_fake","role":"assistant","content":[]}}`) +
			frame(`{"type":"response.output_text.delta","item_id":"msg_fake","output_index":0,"content_index":0,"delta":"synthetic-answer"}`) +
			frame(`{"type":"response.completed","response":`+response+`}`)
	} else {
		if !stream {
			return hotResponse(200, `{"choices":[{"index":0,"message":{"role":"assistant","content":"synthetic-answer"},"finish_reason":"stop"}],"usage":`+usage+`}`)
		}
		wire = frame(`{"choices":[{"index":0,"delta":{"content":"synthetic-answer"}}]}`) +
			frame(`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`) +
			frame(`{"choices":[],"usage":`+usage+`}`) + frame(`[DONE]`)
	}
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(wire))}
}

type thinkingReadCloser struct {
	io.Reader
	closed bool
}

func (r *thinkingReadCloser) Close() error { r.closed = true; return nil }

func TestThinkingVerificationStreamBufferLimit(t *testing.T) {
	frame := ": " + strings.Repeat("x", gateway.MaxSSEEventBytes-4) + "\n\n"
	readers := make([]io.Reader, gateway.MaxNonStreamResponseBytes/gateway.MaxSSEEventBytes+1)
	for i := range readers {
		readers[i] = strings.NewReader(frame)
	}
	body := &thinkingReadCloser{Reader: io.MultiReader(readers...)}
	w := httptest.NewRecorder()
	// The baseline streams the comments; discard them while retaining the true commit/flush state.
	d := knownChatHarness(t, knownChatTarget{baseURL: "https://unlisted.example/v1", wireModel: "synthetic-no-template"}, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: body}, nil
	}))
	writer := &thinkingLimitWriter{ResponseRecorder: w}
	_ = d.DispatchRequest(t.Context(), writer, configured.RequestContext{EndpointID: "build", Resource: "chat"}, http.Header{"X-Session-Id": {"thinking-limit"}}, knownChatBody(true, `"reasoning_effort":"high"`))
	if w.Code != 502 || w.Flushed || !body.closed || !strings.Contains(w.Body.String(), `"thinking_verification_buffer_limit"`) {
		t.Fatalf("status=%d flushed=%t closed=%t body=%q", w.Code, w.Flushed, body.closed, w.Body.String())
	}
}

type thinkingLimitWriter struct{ *httptest.ResponseRecorder }

func (w *thinkingLimitWriter) Write(p []byte) (int, error) {
	if len(p) != 0 && p[0] == ':' {
		return len(p), nil
	}
	return w.ResponseRecorder.Write(p)
}
