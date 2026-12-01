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
	"sync"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/gateway"
	"sluice/internal/ratelimit"
	"sluice/internal/session"
)

func TestRateLimitDispatchBeforeBody(t *testing.T) {
	const sseOK = "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\"}}]}\n\ndata: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"
	for _, tc := range []struct {
		name         string
		stream       bool
		status       int
		contentType  string
		body         string
		retryAfter   string
		expectRelay  bool
		expectStatus int
	}{
		{name: "ordinary", status: http.StatusOK, contentType: "application/json", body: hotOK, expectRelay: true, expectStatus: http.StatusOK},
		{name: "stream", stream: true, status: http.StatusOK, contentType: "text/event-stream", body: sseOK, expectRelay: true, expectStatus: http.StatusOK},
		{name: "429", status: http.StatusTooManyRequests, contentType: "application/json", body: `{"error":{"code":"rate_limit_exceeded","message":"slow"}}`, retryAfter: "2", expectStatus: http.StatusTooManyRequests},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var captured *http.Request
			var store *ratelimit.Store
			var target ratelimit.Target
			readChecked, readObserved := false, false
			relayChecked, relayObserved := false, false
			var d *Dispatcher
			d, runtime, _ := rateLimitOfficialDispatcher(t, nil, func(s *seams) {
				s.roundTrip = roundTripFunc(func(r *http.Request) (*http.Response, error) {
					captured = r
					resp := hotResponse(tc.status, tc.body)
					resp.Header.Set("Content-Type", tc.contentType)
					addRateLimitHeaders(resp.Header)
					if tc.retryAfter != "" {
						resp.Header.Set("Retry-After", tc.retryAfter)
					}
					resp.Body = &rateLimitObserveBody{ReadCloser: resp.Body, check: func() {
						readChecked = true
						if captured != nil && store != nil {
							_, readObserved = store.Snapshot(target, captured, d.now().UTC())
						}
					}}
					return resp, nil
				})
				if tc.expectRelay {
					s.relay = func(ctx context.Context, w http.ResponseWriter, resp *http.Response, options gateway.RelayOptions) (gateway.RelayResult, error) {
						relayChecked = true
						if captured != nil && store != nil {
							_, relayObserved = store.Snapshot(target, captured, d.now().UTC())
						}
						return gateway.Relay(ctx, w, resp, options)
					}
				}
			})
			store = d.runtime.RateLimits()
			target = rateLimitTarget(t, runtime, "build", "fake")
			w, _ := rateLimitDispatch(t, d, "build", tc.stream)
			if w.Code != tc.expectStatus {
				t.Fatalf("status = %d, want %d", w.Code, tc.expectStatus)
			}
			if !readChecked || !readObserved {
				t.Fatal("first body read could not observe this request")
			}
			if tc.expectRelay && (!relayChecked || !relayObserved) {
				t.Fatal("relay entry could not observe this request")
			}
		})
	}
}

func TestRateLimitDispatchFinalIdentity(t *testing.T) {
	const credentialBase = "rate-limit-final-"
	for _, tc := range []struct {
		name string
		auth func(*credentials.RouterDocument, string, *testing.T)
	}{
		{"api", func(doc *credentials.RouterDocument, _ string, _ *testing.T) {
			doc.Providers[0].Auth = credentials.RouterAuth{Type: credentials.AuthTypeAPI, Key: credentialBase + "api"}
		}},
		{"env", func(doc *credentials.RouterDocument, _ string, t *testing.T) {
			t.Setenv("RATE_LIMIT_FINAL_ENV", credentialBase+"env")
			doc.Providers[0].Auth = credentials.RouterAuth{Type: credentials.AuthTypeEnv, Env: "RATE_LIMIT_FINAL_ENV"}
		}},
		{"opencode", func(doc *credentials.RouterDocument, authFile string, t *testing.T) {
			if err := os.WriteFile(authFile, []byte(`{"rate-limit":{"type":"api","key":"`+credentialBase+`opencode"}}`), 0o600); err != nil {
				t.Fatal(err)
			}
			doc.Providers[0].Auth = credentials.RouterAuth{Type: credentials.AuthTypeOpenCode, Ref: "rate-limit"}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var captured *http.Request
			d, runtime, _ := rateLimitOfficialDispatcher(t, func(doc *credentials.RouterDocument, authFile string) {
				tc.auth(doc, authFile, t)
			}, func(s *seams) {
				s.roundTrip = roundTripFunc(func(r *http.Request) (*http.Response, error) {
					captured = r
					resp := hotResponse(200, hotOK)
					addRateLimitHeaders(resp.Header)
					return resp, nil
				})
			})
			store := d.runtime.RateLimits()
			target := rateLimitTarget(t, runtime, "build", "fake")
			if _, err := rateLimitDispatch(t, d, "build", false); err != nil {
				t.Fatal(err)
			}
			if captured.Header.Get("Authorization") != "Bearer "+credentialBase+tc.name {
				t.Fatalf("final Authorization = %q", captured.Header.Get("Authorization"))
			}
			if _, ok := store.Snapshot(target, captured, d.now().UTC()); !ok {
				t.Fatalf("final request identity was not observable: url=%s target=%+v auth=%q", captured.URL.String(), target, captured.Header.Get("Authorization"))
			}
			wrong := captured.Clone(context.Background())
			wrong.Header = captured.Header.Clone()
			wrong.Header.Set("Authorization", "Bearer other-final-key")
			if _, ok := store.Snapshot(target, wrong, d.now().UTC()); ok {
				t.Fatal("different final credential shared an observation")
			}
		})
	}

	t.Run("template headers", func(t *testing.T) {
		templates := hotCatalog()
		templates[0].BaseURL = "https://api.openai.com/v1"
		templates[0].Headers = map[string]string{
			"OpenAI-Organization": "org-final",
			"OpenAI-Project":      "project-final",
		}
		var captured *http.Request
		d, _, _, _, runtime := hotHarnessCatalogRT(t, seams{roundTrip: hotRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			captured = r
			resp := hotResponse(200, hotOK)
			addRateLimitHeaders(resp.Header)
			return resp, nil
		})}, templates)
		store := d.runtime.RateLimits()
		target := rateLimitTarget(t, runtime, "deepseek", "a")
		if _, err := rateLimitDispatch(t, d, "deepseek", false); err != nil {
			t.Fatal(err)
		}
		if captured.Header.Get("Authorization") != "Bearer synthetic-key" || captured.Header.Get("OpenAI-Organization") != "org-final" || captured.Header.Get("OpenAI-Project") != "project-final" {
			t.Fatalf("template identity headers not final: %v", captured.Header)
		}
		if _, ok := store.Snapshot(target, captured, d.now().UTC()); !ok {
			t.Fatal("template identity headers were not observable")
		}
		for name, mutate := range map[string]func(*http.Request){
			"missing org":     func(req *http.Request) { req.Header.Del("OpenAI-Organization") },
			"missing project": func(req *http.Request) { req.Header.Del("OpenAI-Project") },
		} {
			candidate := captured.Clone(context.Background())
			candidate.Header = captured.Header.Clone()
			mutate(candidate)
			if _, ok := store.Snapshot(target, candidate, d.now().UTC()); ok {
				t.Fatalf("%s shared the template observation", name)
			}
		}
	})

	// The configuration boundary rejects template Authorization today, so the
	// final-request precedence is exercised directly on the dispatcher seam.
	t.Run("authorization override boundary", func(t *testing.T) {
		d, runtime, _ := rateLimitOfficialDispatcher(t, nil)
		target := rateLimitTarget(t, runtime, "build", "fake")
		req := httptest.NewRequest(http.MethodPost, "https://api.openai.com/v1/chat/completions", nil)
		req.Header.Set("Authorization", "Bearer template-final")
		req.Header.Set("OpenAI-Organization", "org-final")
		req.Header.Set("OpenAI-Project", "project-final")
		store, handle := d.prepareRateLimitObservation(target, req)
		if store == nil || handle == (ratelimit.Handle{}) {
			t.Fatal("final template request was rejected")
		}
		store.Observe(handle, ratelimit.Parse(http.Header{"x-ratelimit-reset-requests": {"30s"}}, d.now().UTC()))
		if _, ok := store.Snapshot(target, req, d.now().UTC()); !ok {
			t.Fatal("template-overridden identity was not observable")
		}
		credential := req.Clone(context.Background())
		credential.Header = req.Header.Clone()
		credential.Header.Set("Authorization", "Bearer synthetic-key")
		if _, ok := store.Snapshot(target, credential, d.now().UTC()); ok {
			t.Fatal("underlying credential shared the template observation")
		}
	})
}

func TestRateLimitDispatchRevision(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var captured *http.Request
	d, runtime, path := rateLimitOfficialDispatcher(t, nil, func(s *seams) {
		s.roundTrip = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			captured = r
			close(entered)
			<-release
			resp := hotResponse(200, hotOK)
			addRateLimitHeaders(resp.Header)
			return resp, nil
		})
	})
	oldTarget := rateLimitTarget(t, runtime, "build", "fake")
	done := make(chan error, 1)
	go func() {
		_, err := rateLimitDispatch(t, d, "build", false)
		done <- err
	}()
	<-entered
	doc, err := credentials.ReadRouter(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.router.PutConfig(context.Background(), session.ConfigUpdate{BaseRevision: runtime.Load().Revision(), Models: doc.Models, Providers: doc.Providers, Links: doc.Links}); err != nil {
		t.Fatal(err)
	}
	newTarget := rateLimitTarget(t, runtime, "build", "fake")
	if newTarget.Revision == oldTarget.Revision {
		t.Fatal("publication did not create a new revision")
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	store := d.runtime.RateLimits()
	if _, ok := store.Snapshot(oldTarget, captured, d.now().UTC()); !ok {
		t.Fatal("in-flight request lost its frozen revision observation")
	}
	if _, ok := store.Snapshot(newTarget, captured, d.now().UTC()); ok {
		t.Fatal("new revision inherited an in-flight old observation")
	}
}

func TestRateLimitDispatchNeutral(t *testing.T) {
	t.Run("nonofficial target", func(t *testing.T) {
		var captured *http.Request
		d, runtime, _, _, _ := c2MutationCompositionFull(t, func(s *seams) {
			s.roundTrip = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				captured = r
				return hotResponse(200, hotOK), nil
			})
		})
		store := d.runtime.RateLimits()
		target := rateLimitTarget(t, runtime, "build", "fake")
		w, err := rateLimitDispatch(t, d, "build", false)
		if err != nil || w.Code != http.StatusOK {
			t.Fatalf("nonofficial target changed: status=%d err=%v", w.Code, err)
		}
		if _, ok := store.Snapshot(target, captured, d.now().UTC()); ok {
			t.Fatal("nonofficial target was observed")
		}
	})
	t.Run("transport error with response", func(t *testing.T) {
		var captured *http.Request
		d, runtime, _ := rateLimitOfficialDispatcher(t, nil, func(s *seams) {
			s.roundTrip = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				captured = r
				resp := hotResponse(200, hotOK)
				addRateLimitHeaders(resp.Header)
				return resp, errors.New("synthetic transport failure")
			})
		})
		store := d.runtime.RateLimits()
		target := rateLimitTarget(t, runtime, "build", "fake")
		w, err := rateLimitDispatch(t, d, "build", false)
		if err == nil || w.Code != http.StatusBadGateway {
			t.Fatalf("transport error result changed: status=%d err=%v", w.Code, err)
		}
		if _, ok := store.Snapshot(target, captured, d.now().UTC()); ok {
			t.Fatal("transport error headers were observed")
		}
	})
	t.Run("nil response", func(t *testing.T) {
		d, _, _ := rateLimitOfficialDispatcher(t, nil, func(s *seams) {
			s.roundTrip = roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, nil })
		})
		w, err := rateLimitDispatch(t, d, "build", false)
		if err == nil || w.Code != http.StatusBadGateway {
			t.Fatalf("nil response result changed: status=%d err=%v", w.Code, err)
		}
	})
	t.Run("invalid response headers", func(t *testing.T) {
		var captured *http.Request
		calls := 0
		d, runtime, _ := rateLimitOfficialDispatcher(t, nil, func(s *seams) {
			s.roundTrip = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				captured = r
				resp := hotResponse(200, hotOK)
				resp.Header["x-ratelimit-limit-requests"] = []string{"10", "20"}
				resp.Header.Set("x-ratelimit-reset-requests", "invalid")
				return resp, nil
			})
		})
		store := d.runtime.RateLimits()
		target := rateLimitTarget(t, runtime, "build", "fake")
		w, err := rateLimitDispatch(t, d, "build", false)
		if err != nil || w.Code != http.StatusOK || calls != 1 {
			t.Fatalf("invalid headers changed result: status=%d err=%v calls=%d", w.Code, err, calls)
		}
		if _, ok := store.Snapshot(target, captured, d.now().UTC()); ok {
			t.Fatal("invalid headers produced an observation")
		}
	})
}

func TestRateLimitDispatch429Unchanged(t *testing.T) {
	// Stay above short429RetryMaxWait so this ordinary-terminal test keeps its
	// single send; the dedicated short-retry tests cover the retried hint.
	const retryAfter = "9"
	var captured *http.Request
	calls := 0
	d, runtime, _ := rateLimitOfficialDispatcher(t, nil, func(s *seams) {
		s.roundTrip = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			captured = r
			resp := hotResponse(http.StatusTooManyRequests, `{"error":{"code":"rate_limit_exceeded","message":"slow"}}`)
			addRateLimitHeaders(resp.Header)
			resp.Header.Set("Retry-After", retryAfter)
			return resp, nil
		})
	})
	store := d.runtime.RateLimits()
	target := rateLimitTarget(t, runtime, "build", "fake")
	w, err := rateLimitDispatch(t, d, "build", false)
	if err == nil || w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") != retryAfter || calls != 1 {
		t.Fatalf("429 changed: status=%d retry=%q calls=%d err=%v", w.Code, w.Header().Get("Retry-After"), calls, err)
	}
	state, retryAt := finalHealthState(t, d, "fake", "large", "C1_FAKE_SECRET")
	if state != "cooling" || retryAt == nil {
		t.Fatalf("429 cooldown changed: state=%q retry=%v", state, retryAt)
	}
	if _, ok := store.Snapshot(target, captured, d.now().UTC()); !ok {
		t.Fatal("429 headers were not observed")
	}
}

func rateLimitOfficialDispatcher(t *testing.T, mutate func(*credentials.RouterDocument, string), configure ...func(*seams)) (*Dispatcher, *session.Runtime, string) {
	t.Helper()
	d, runtime, cfg, path, _ := c2MutationCompositionFull(t, configure...)
	doc, err := credentials.ReadRouter(path)
	if err != nil {
		t.Fatal(err)
	}
	doc.Providers[0].BaseURL = "https://api.openai.com/v1"
	if mutate != nil {
		mutate(&doc, cfg.OpenCodeAuthFile)
	}
	if _, err := d.router.PutConfig(context.Background(), session.ConfigUpdate{BaseRevision: runtime.Load().Revision(), Models: doc.Models, Providers: doc.Providers, Links: doc.Links}); err != nil {
		t.Fatal(err)
	}
	d.syncHealthConfig()
	return d, runtime, path
}

func rateLimitTarget(t *testing.T, runtime *session.Runtime, endpoint, provider string) ratelimit.Target {
	t.Helper()
	route, err := runtime.Load().Graph().Route(endpoint, provider)
	if err != nil {
		t.Fatal(err)
	}
	return ratelimit.Target{Revision: runtime.Load().Revision(), ProviderID: route.ProviderID, UpstreamModel: route.UpstreamModel}
}

func rateLimitDispatch(t *testing.T, d *Dispatcher, endpoint string, stream bool) (*httptest.ResponseRecorder, error) {
	t.Helper()
	raw := json.RawMessage(fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"synthetic"}],"stream":%t}`, endpoint, stream))
	w := httptest.NewRecorder()
	err := d.DispatchRequest(context.Background(), w, configured.RequestContext{Resource: "chat"}, http.Header{"X-Session-Id": {"synthetic-rate-limit-session"}}, raw)
	return w, err
}

func addRateLimitHeaders(header http.Header) {
	for name, value := range map[string]string{
		"x-ratelimit-limit-requests":           "100",
		"x-ratelimit-remaining-requests":       "90",
		"x-ratelimit-reset-requests":           "30s",
		"x-ratelimit-limit-tokens":             "1000",
		"x-ratelimit-remaining-tokens":         "900",
		"x-ratelimit-reset-tokens":             "1m",
		"x-ratelimit-limit-project-tokens":     "10000",
		"x-ratelimit-remaining-project-tokens": "9000",
		"x-ratelimit-reset-project-tokens":     "2m",
	} {
		header.Set(name, value)
	}
}

type rateLimitObserveBody struct {
	io.ReadCloser
	once  sync.Once
	check func()
}

func (b *rateLimitObserveBody) Read(p []byte) (int, error) {
	b.once.Do(b.check)
	return b.ReadCloser.Read(p)
}
