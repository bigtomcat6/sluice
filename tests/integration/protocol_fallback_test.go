package integration

// T25 real-Core finite fallback acceptance. These cases consume only the frozen
// T23 fixture and the production store/history projection. Every decision is
// checked against the fake upstream's actual send sequence, not against a
// client-visible status alone.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"sluice/internal/control"
	"sluice/internal/credentials"
	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
	"sluice/internal/targetgroup"
)

func testProtocolFallback(t *testing.T) {
	t.Run("attempts_1_to_4", testProtocolFallbackAttempts)
	t.Run("status_classes", testProtocolFallbackStatusClasses)
	t.Run("status_representatives", testProtocolFallbackRepresentatives)
	t.Run("native_auth_status_and_scope", testProtocolFallbackNativeAuthScope)
	t.Run("vetoes", testProtocolFallbackVetoes)
	t.Run("schedule_freezes_plan", testProtocolFallbackScheduleFreeze)
	t.Run("observation_limit", testProtocolFallbackObservationLimit)
	t.Run("truncated_rejection", testProtocolFallbackTruncatedRejection)
	t.Run("read_failure", testProtocolFallbackReadFailure)
	t.Run("transport_failure", testProtocolFallbackTransport)
	t.Run("all_cooling", testProtocolFallbackAllCooling)
	t.Run("n1_bypass", testProtocolFallbackN1Bypass)
	t.Run("recovery_busy", testProtocolFallbackRecoveryBusy)
	t.Run("continuation_ttl", testProtocolFallbackContinuationTTL)
}

// protocolFallbackPlan changes only the route plan/attempts while keeping the
// current provider list, so health identities survive several publication
// steps in one fixture.
func protocolFallbackPlan(t testing.TB, f *protocolCoreFixture, attempts int, ids ...string) {
	t.Helper()
	f.Configure(t, func(doc *credentials.RouterDocument) {
		doc.Links[0].Route = make([]routepolicy.Card, len(ids))
		for i, id := range ids {
			doc.Links[0].Route[i] = routepolicy.Card{Provider: id}
		}
		doc.Links[0].Providers = nil
		doc.Links[0].Failover = nil
		doc.Links[0].Attempts = attempts
	})
}

func protocolFallbackErrorBody(size int) []byte {
	const prefix, suffix = `{"error":"`, `"}`
	if size < len(prefix)+len(suffix) {
		panic("error body too small")
	}
	out := make([]byte, 0, size)
	out = append(out, prefix...)
	out = append(out, bytes.Repeat([]byte("x"), size-len(prefix)-len(suffix))...)
	return append(out, suffix...)
}

func protocolFallbackChatResponse(text string) []byte {
	return protocolUpstreamResponseText(protocol.OpenAIChat, false, false, text)
}

func protocolFallbackLatestForEndpoint(t testing.TB, f *protocolCoreFixture, endpoint string, want int) (control.RoutingRequest, control.HistoryDetail) {
	t.Helper()
	items := protocolLifecycleWaitHistory(t, f, endpoint, want)
	return items[0], protocolLifecycleDetail(t, f, items[0].RequestID)
}

func testProtocolFallbackAttempts(t *testing.T) {
	ids := []string{"p1", "p2", "p3", "p4", "p5"}
	for _, attempts := range []int{1, 2, 3, 4} {
		attempts := attempts
		t.Run(fmt.Sprintf("attempts_%d", attempts), func(t *testing.T) {
			f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
			protocolLifecycleRoute(t, f, attempts, ids...)
			f.Upstream.SetReply(protocolLifecycleJSONReply(http.StatusServiceUnavailable, []byte(`{"error":"T25_ATTEMPTS_PRIVATE"}`)))

			status, _, raw := f.SendClient(t, protocol.OpenAIChat, false, fmt.Sprintf("T25-ATTEMPTS-%d", attempts), protocolLifecycleRequest(protocol.OpenAIChat, protocolRouteID, "user", false))
			if status != http.StatusBadGateway || bytes.Contains(raw, []byte("T25_ATTEMPTS_PRIVATE")) {
				t.Fatalf("attempts=%d terminal status=%d body=%s", attempts, status, raw)
			}
			wantIDs := ids[:attempts]
			if got := protocolLifecycleSenders(t, f, ids); !sameStrings(got, wantIDs) {
				t.Fatalf("attempts=%d actual sends=%v want=%v", attempts, got, wantIDs)
			}
			item, detail := protocolFallbackLatestForEndpoint(t, f, protocolRouteID, 1)
			if item.AttemptCount != int64(attempts) || item.FailoverState != "failed" || item.EffectiveProvider != nil {
				t.Fatalf("attempts=%d request projection=%+v", attempts, item)
			}
			if len(detail.Attempts) != attempts {
				t.Fatalf("attempts=%d rows=%+v", attempts, detail.Attempts)
			}
			for i, attempt := range detail.Attempts {
				wantReason := "initial"
				if i > 0 {
					wantReason = "retryable_http"
				}
				if attempt.Number != int64(i+1) || attempt.Provider != wantIDs[i] || attempt.Reason != wantReason ||
					attempt.Status != "failed" || attempt.UpstreamStatus == nil || *attempt.UpstreamStatus != http.StatusServiceUnavailable ||
					attempt.Model != protocolPublicModel {
					t.Fatalf("attempts=%d row[%d]=%+v", attempts, i, attempt)
				}
			}
		})
	}
}

func testProtocolFallbackStatusClasses(t *testing.T) {
	// Each listed non-2xx status is the first terminal of a distinct finite
	// class in its own fixture. A real 402 now freezes that account for the
	// scheduled horizon, so reusing one fixture would turn later steps into
	// cooling skips instead of the status under test.
	steps := []struct {
		status   int
		fallback bool
	}{
		// A complete ordinary 400/422 advances under the frozen attempt policy.
		{http.StatusBadRequest, true},
		{http.StatusUnauthorized, true},
		{http.StatusPaymentRequired, true},
		{http.StatusForbidden, true},
		{http.StatusNotFound, true},
		{http.StatusUnprocessableEntity, true},
		{http.StatusRequestTimeout, true},
	}
	for _, step := range steps {
		step := step
		t.Run(fmt.Sprintf("status_%d", step.status), func(t *testing.T) {
			f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
			protocolLifecycleRoute(t, f, 2, "target", "backup")
			statusBody := []byte(fmt.Sprintf(`{"error":"T25_STATUS_%d_PRIVATE"}`, step.status))
			f.Upstream.SetReply(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasPrefix(r.URL.Path, "/target/") {
					protocolLifecycleJSONReply(step.status, statusBody)(w, r)
					return
				}
				protocolLifecycleJSONReply(http.StatusOK, protocolFallbackChatResponse("status backup"))(w, r)
			})
			wantSends := 1
			wantClient := step.status
			if step.fallback {
				wantSends++
				wantClient = http.StatusOK
			}
			status, _, raw := f.SendClient(t, protocol.OpenAIChat, false, fmt.Sprintf("T25-STATUS-%d", step.status), protocolLifecycleRequest(protocol.OpenAIChat, protocolRouteID, "user", false))
			if status != wantClient || bytes.Contains(raw, []byte(fmt.Sprintf("T25_STATUS_%d_PRIVATE", step.status))) {
				t.Fatalf("status %d client=%d body=%s", step.status, status, raw)
			}
			if got := len(f.Upstream.Sends()); got != wantSends {
				t.Fatalf("status %d sends=%d want=%d", step.status, got, wantSends)
			}
			item, detail := protocolFallbackLatestForEndpoint(t, f, protocolRouteID, 1)
			wantAttempts := 1
			if step.fallback {
				wantAttempts = 2
			}
			if len(detail.Attempts) != wantAttempts || item.AttemptCount != int64(wantAttempts) {
				t.Fatalf("status %d attempts=%+v count=%d", step.status, detail.Attempts, item.AttemptCount)
			}
			first := detail.Attempts[0]
			if first.Provider != "target" || first.UpstreamStatus == nil || *first.UpstreamStatus != int64(step.status) || first.Status != "failed" {
				t.Fatalf("status %d first attempt=%+v", step.status, first)
			}
			if step.fallback {
				second := detail.Attempts[1]
				if second.Provider != "backup" || second.Status != "completed" || item.EffectiveProvider == nil || *item.EffectiveProvider != "backup" {
					t.Fatalf("status %d fallback attempt=%+v request=%+v", step.status, second, item)
				}
			}
		})
	}
}

func testProtocolFallbackRepresentatives(t *testing.T) {
	// Retryable representatives are isolated fixtures because a rate-limit or
	// Temporary failure cools the candidate immediately; later steps would then
	// exercise cooling rather than the status under test.
	for _, statusCode := range []int{429, 500, 503, 599} {
		statusCode := statusCode
		t.Run(fmt.Sprintf("status_%d", statusCode), func(t *testing.T) {
			f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
			protocolLifecycleRoute(t, f, 2, "target", "backup")
			f.Upstream.SetReply(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasPrefix(r.URL.Path, "/target/") {
					protocolLifecycleJSONReply(statusCode, []byte(`{"error":"T25_5XX_PRIVATE"}`))(w, r)
					return
				}
				protocolLifecycleJSONReply(http.StatusOK, protocolFallbackChatResponse("5xx backup"))(w, r)
			})
			status, _, raw := f.SendClient(t, protocol.OpenAIChat, false, fmt.Sprintf("T25-5XX-%d", statusCode), protocolLifecycleRequest(protocol.OpenAIChat, protocolRouteID, "user", false))
			if status != http.StatusOK || bytes.Contains(raw, []byte("T25_5XX_PRIVATE")) {
				t.Fatalf("status %d client=%d body=%s", statusCode, status, raw)
			}
			if got := protocolLifecycleSenders(t, f, []string{"target", "backup"}); !sameStrings(got, []string{"target", "backup"}) {
				t.Fatalf("status %d sends=%v", statusCode, got)
			}
			item, detail := protocolFallbackLatestForEndpoint(t, f, protocolRouteID, 1)
			if item.AttemptCount != 2 || len(detail.Attempts) != 2 || detail.Attempts[0].UpstreamStatus == nil || *detail.Attempts[0].UpstreamStatus != int64(statusCode) {
				t.Fatalf("status %d projection=%+v attempts=%+v", statusCode, item, detail.Attempts)
			}
		})
	}
}

// protocolFallbackScopeRoutes keeps large and small public models on the same
// provider/key. A credential-wide recovery scope would cool both candidates;
// the approved native auth evidence is candidate-scoped only.
func protocolFallbackScopeRoutes(t testing.TB, f *protocolCoreFixture) {
	t.Helper()
	f.Configure(t, func(doc *credentials.RouterDocument) {
		out := doc.Providers[0].Protocol
		target := doc.Providers[0]
		target.ID = "target"
		target.Name = "Synthetic target"
		target.BaseURL = protocolBaseURL(out, f.Upstream.URL+"/target")
		target.Models = []credentials.RouterProviderModel{
			{Model: protocolPublicModel, Upstream: protocolWireModel},
			{Model: "small", Upstream: "wire-small"},
		}
		backup := target
		backup.ID = "backup"
		backup.Name = "Synthetic backup"
		backup.BaseURL = protocolBaseURL(out, f.Upstream.URL+"/backup")
		backup.Models = []credentials.RouterProviderModel{{Model: protocolPublicModel, Upstream: protocolWireModel}}
		doc.Providers = []credentials.RouterProvider{target, backup}
		doc.Models = append(doc.Models, credentials.RouterModel{ID: "small", Name: "Synthetic Small", ContextLimit: 1000000, OutputLimit: 384000})
		doc.Links = []credentials.RouterLink{
			{
				ID: protocolRouteID, Models: []string{protocolPublicModel}, Model: protocolPublicModel,
				Route:    []routepolicy.Card{{Provider: "target"}, {Provider: "backup"}},
				Attempts: 2,
			},
			{
				ID: "small", Models: []string{"small"}, Model: "small",
				Route:    []routepolicy.Card{{Provider: "target"}},
				Attempts: 1,
			},
		}
	})
}

func testProtocolFallbackNativeAuthScope(t *testing.T) {
	f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIResponses)
	protocolFallbackScopeRoutes(t, f)
	const authError = `{"error":{"code":"invalid_api_key"}}`

	// Establish a healthy observation on the same provider/key for another
	// public model. The later native auth failures must not cool this model.
	smallBody := wireJSON(map[string]any{
		"model": "small", "stream": false, "max_tokens": 64,
		"messages": []any{map[string]any{"role": "user", "content": "T25_SMALL_PRIVATE"}},
	})
	f.Upstream.SetReply(protocolLifecycleJSONReply(http.StatusOK, protocolUpstreamResponseText(protocol.OpenAIResponses, false, false, "small warm")))
	status, _, raw := f.SendClient(t, protocol.OpenAIChat, false, "T25-SCOPE-SMALL", smallBody)
	if status != http.StatusOK {
		t.Fatalf("small-model warm-up status=%d body=%s", status, raw)
	}
	protocolLifecycleWaitHistory(t, f, "small", 1)

	f.Upstream.SetReply(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/target/") {
			protocolLifecycleJSONReply(http.StatusUnauthorized, []byte(authError))(w, r)
			return
		}
		protocolLifecycleJSONReply(http.StatusOK, protocolUpstreamResponseText(protocol.OpenAIResponses, false, false, "native backup"))(w, r)
	})
	for i := 0; i < 2; i++ {
		status, _, raw := f.SendClient(t, protocol.OpenAIChat, false, fmt.Sprintf("T25-SCOPE-LARGE-%d", i), protocolLifecycleRequest(protocol.OpenAIChat, protocolRouteID, "user", false))
		if status != http.StatusOK {
			t.Fatalf("native auth fallback %d status=%d body=%s", i, status, raw)
		}
	}
	items := protocolLifecycleWaitHistory(t, f, protocolRouteID, 2)
	detail := protocolLifecycleDetail(t, f, items[0].RequestID)
	if len(detail.Attempts) != 2 || detail.Attempts[0].Provider != "target" || detail.Attempts[0].UpstreamStatus == nil ||
		*detail.Attempts[0].UpstreamStatus != http.StatusUnauthorized || detail.Attempts[0].Status != "failed" ||
		detail.Attempts[1].Provider != "backup" || detail.Attempts[1].Status != "completed" {
		t.Fatalf("native auth fallback facts=%+v", detail.Attempts)
	}
	report := protocolLifecycleHealth(t, f, "target")
	largeState, largeOK := protocolLifecycleHealthModel(report, protocolPublicModel)
	smallState, smallOK := protocolLifecycleHealthModel(report, "small")
	if !largeOK || largeState != "cooling" || !smallOK || smallState != "healthy" {
		t.Fatalf("native auth scope expanded to the credential: %+v", report.Observations)
	}
}

func testProtocolFallbackVetoes(t *testing.T) {
	f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIResponses)
	protocolLifecycleRoute(t, f, 2, "target", "backup")
	// Structured content and context rejections advance like the ordinary 400
	// status policy; the backup accepts the converted request.
	cases := []struct {
		name string
		body []byte
	}{
		{"content", []byte(`{"error":{"code":"content_filter","message":"T25_VETO_CONTENT_PRIVATE"}}`)},
		{"context", []byte(`{"error":{"code":"context_length_exceeded","message":"T25_VETO_CONTEXT_PRIVATE"}}`)},
	}
	for i, tc := range cases {
		tc := tc
		f.Upstream.SetReply(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/target/") {
				protocolLifecycleJSONReply(http.StatusBadRequest, tc.body)(w, r)
				return
			}
			protocolLifecycleJSONReply(http.StatusOK, protocolUpstreamResponseText(protocol.OpenAIResponses, false, false, "veto backup"))(w, r)
		})
		status, _, raw := f.SendClient(t, protocol.OpenAIChat, false, "T25-VETO-"+tc.name, protocolLifecycleRequest(protocol.OpenAIChat, protocolRouteID, "user", false))
		if status != http.StatusOK || bytes.Contains(raw, []byte("T25_VETO_")) {
			t.Fatalf("%s rejection status=%d body=%s", tc.name, status, raw)
		}
		if got := len(f.Upstream.Sends()); got != 2*(i+1) {
			t.Fatalf("%s rejection sends=%d want=%d", tc.name, got, 2*(i+1))
		}
		item, detail := protocolFallbackLatestForEndpoint(t, f, protocolRouteID, i+1)
		if item.AttemptCount != 2 || len(detail.Attempts) != 2 ||
			detail.Attempts[0].Provider != "target" ||
			detail.Attempts[0].UpstreamStatus == nil || *detail.Attempts[0].UpstreamStatus != http.StatusBadRequest ||
			detail.Attempts[1].Provider != "backup" || detail.Attempts[1].Status != "completed" ||
			item.EffectiveProvider == nil || *item.EffectiveProvider != "backup" {
			t.Fatalf("%s rejection projection=%+v attempts=%+v", tc.name, item, detail.Attempts)
		}
	}
}

func protocolFallbackPolicy(t testing.TB, f *protocolCoreFixture, schedules []routepolicy.Schedule, groups []routepolicy.Group, link credentials.RouterLink) {
	t.Helper()
	status, raw := f.Control(t, "GET", "/api/v3/config", nil)
	var published control.ConfigDocument
	if status != http.StatusOK || json.Unmarshal(raw, &published) != nil {
		t.Fatalf("policy config GET status=%d body=%s", status, raw)
	}
	f.mu.Lock()
	blob, err := json.Marshal(f.doc)
	f.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	var next credentials.RouterDocument
	if err := json.Unmarshal(blob, &next); err != nil {
		t.Fatal(err)
	}
	next.Schedules = schedules
	next.Groups = groups
	next.Links = []credentials.RouterLink{link}
	update, err := json.Marshal(control.ConfigUpdate{
		RouterVersion: credentials.RouterVersionCurrent,
		BaseRevision:  published.Revision,
		Models:        next.Models,
		Providers:     next.Providers,
		Links:         next.Links,
		Schedules:     &next.Schedules,
		Groups:        &next.Groups,
	})
	if err != nil {
		t.Fatal(err)
	}
	status, raw = f.Control(t, "PUT", "/api/v3/config", update)
	if status != http.StatusOK {
		t.Fatalf("policy config PUT status=%d body=%s", status, raw)
	}
	var receipt control.ConfigResult
	if err := json.Unmarshal(raw, &receipt); err != nil || receipt.Revision == "" || receipt.Revision == published.Revision {
		t.Fatalf("policy config receipt=%v body=%s", err, raw)
	}
	f.mu.Lock()
	f.doc = next
	f.mu.Unlock()
}

func testProtocolFallbackScheduleFreeze(t *testing.T) {
	f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
	protocolLifecycleRoute(t, f, 2, "target", "backup", "third")
	link := credentials.RouterLink{
		ID:       protocolRouteID,
		Models:   []string{protocolPublicModel},
		Model:    protocolPublicModel,
		Route:    []routepolicy.Card{{Group: "auto"}, {Provider: "third"}},
		Attempts: 2,
	}
	activeWindow := targetgroup.Condition{Time: &targetgroup.TimeCondition{Start: "00:00", End: "24:00"}}
	makeSchedule := func(active bool) routepolicy.Schedule {
		when := activeWindow
		if !active {
			when = targetgroup.Condition{Date: &targetgroup.DateCondition{Op: "in", Values: []string{"1990-01-01"}}}
		}
		return routepolicy.Schedule{ID: "window", Name: "Window", Timezone: "UTC", When: when}
	}
	makeGroup := func() []routepolicy.Group {
		return []routepolicy.Group{{
			ID: "auto", Name: "Auto", Kind: routepolicy.KindRules,
			Rules: []routepolicy.Rule{{ID: "day", If: "window", Then: routepolicy.Card{Provider: "target"}}},
			Else:  &routepolicy.Card{Provider: "backup"},
		}}
	}
	protocolFallbackPolicy(t, f, []routepolicy.Schedule{makeSchedule(true)}, makeGroup(), link)

	started := make(chan struct{}, 1)
	release := make(chan struct{})
	f.Upstream.SetReply(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/target/"):
			started <- struct{}{}
			<-release
			protocolLifecycleJSONReply(http.StatusServiceUnavailable, []byte(`{"error":"T25_SCHEDULE_PRIVATE"}`))(w, r)
		case strings.HasPrefix(r.URL.Path, "/third/"):
			protocolLifecycleJSONReply(http.StatusOK, protocolFallbackChatResponse("schedule third"))(w, r)
		default:
			protocolLifecycleJSONReply(http.StatusOK, protocolFallbackChatResponse("schedule backup"))(w, r)
		}
	})
	first := make(chan struct {
		status int
		raw    []byte
		err    error
	}, 1)
	go func() {
		status, _, raw, err := f.DoRaw(t, f.DataAddr, "POST", protocolRoutes(protocol.OpenAIChat, false), protocolHeaders(protocol.OpenAIChat, "T25-SCHEDULE-HELD"), protocolLifecycleRequest(protocol.OpenAIChat, protocolRouteID, "user", false))
		first <- struct {
			status int
			raw    []byte
			err    error
		}{status, raw, err}
	}()
	select {
	case <-started:
	case <-time.After(waitBudget(5 * time.Second)):
		close(release)
		t.Fatal("active schedule did not select the admitted target")
	}
	protocolFallbackPolicy(t, f, []routepolicy.Schedule{makeSchedule(false)}, makeGroup(), link)
	close(release)
	select {
	case result := <-first:
		if result.err != nil || result.status != http.StatusOK || !bytes.Contains(result.raw, []byte("schedule third")) {
			t.Fatalf("schedule publication rewrote the in-flight plan: status=%d err=%v body=%s", result.status, result.err, result.raw)
		}
	case <-time.After(waitBudget(10 * time.Second)):
		t.Fatal("in-flight scheduled request did not finish")
	}
	if got := protocolLifecycleSenders(t, f, []string{"target", "backup", "third"}); !sameStrings(got, []string{"target", "third"}) {
		t.Fatalf("schedule publication rewrote frozen candidates: %v", got)
	}
	items := protocolLifecycleWaitHistory(t, f, protocolRouteID, 1)
	detail := protocolLifecycleDetail(t, f, items[0].RequestID)
	if len(detail.Attempts) != 2 || detail.Attempts[0].Provider != "target" || detail.Attempts[1].Provider != "third" ||
		detail.Attempts[0].Model != protocolPublicModel || detail.Attempts[1].Model != protocolPublicModel {
		t.Fatalf("schedule-frozen attempt plan=%+v", detail.Attempts)
	}

	status, _, raw := f.SendClient(t, protocol.OpenAIChat, false, "T25-SCHEDULE-NEXT", protocolLifecycleRequest(protocol.OpenAIChat, protocolRouteID, "user", false))
	if status != http.StatusOK || !bytes.Contains(raw, []byte("schedule backup")) {
		t.Fatalf("next scheduled turn status=%d body=%s", status, raw)
	}
	if got := protocolLifecycleSenders(t, f, []string{"target", "backup", "third"}); !sameStrings(got, []string{"target", "third", "backup"}) {
		t.Fatalf("schedule change was not limited to the later turn: %v", got)
	}
	items = protocolLifecycleWaitHistory(t, f, protocolRouteID, 2)
	next := protocolLifecycleDetail(t, f, items[0].RequestID)
	if next.Request.Provider != "backup" || next.Request.AttemptCount != 1 || len(next.Attempts) != 1 || next.Attempts[0].Provider != "backup" {
		t.Fatalf("next scheduled turn plan=%+v attempts=%+v", next.Request, next.Attempts)
	}
}

func testProtocolFallbackObservationLimit(t *testing.T) {
	t.Run("exact_64KiB", func(t *testing.T) {
		f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
		protocolLifecycleRoute(t, f, 2, "target", "backup")
		body := protocolFallbackErrorBody(64 << 10)
		f.Upstream.SetReply(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/target/") {
				protocolLifecycleJSONReply(http.StatusPaymentRequired, body)(w, r)
				return
			}
			protocolLifecycleJSONReply(http.StatusOK, protocolFallbackChatResponse("64KiB backup"))(w, r)
		})
		status, _, raw := f.SendClient(t, protocol.OpenAIChat, false, "T25-64K-EXACT", protocolLifecycleRequest(protocol.OpenAIChat, protocolRouteID, "user", false))
		if status != http.StatusOK {
			t.Fatalf("complete 64KiB rejection did not fall back: status=%d body=%s", status, raw)
		}
		if got := protocolLifecycleSenders(t, f, []string{"target", "backup"}); !sameStrings(got, []string{"target", "backup"}) {
			t.Fatalf("complete 64KiB sends=%v", got)
		}
		item, detail := protocolFallbackLatestForEndpoint(t, f, protocolRouteID, 1)
		if item.AttemptCount != 2 || len(detail.Attempts) != 2 || detail.Attempts[0].UpstreamStatus == nil ||
			*detail.Attempts[0].UpstreamStatus != http.StatusPaymentRequired {
			t.Fatalf("complete 64KiB projection=%+v attempts=%+v", item, detail.Attempts)
		}
	})

	t.Run("over_64KiB", func(t *testing.T) {
		f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
		protocolLifecycleRoute(t, f, 2, "target", "backup")
		body := protocolFallbackErrorBody(64<<10 + 1)
		f.Upstream.SetReply(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/target/") {
				protocolLifecycleJSONReply(http.StatusPaymentRequired, body)(w, r)
				return
			}
			protocolLifecycleJSONReply(http.StatusOK, protocolFallbackChatResponse("oversize backup"))(w, r)
		})
		status, _, raw := f.SendClient(t, protocol.OpenAIChat, false, "T25-64K-OVER", protocolLifecycleRequest(protocol.OpenAIChat, protocolRouteID, "user", false))
		if status != http.StatusPaymentRequired {
			t.Fatalf("oversized rejection status=%d body=%s", status, raw)
		}
		if got := protocolLifecycleSenders(t, f, []string{"target", "backup"}); !sameStrings(got, []string{"target"}) {
			t.Fatalf("oversized rejection fell back: %v", got)
		}
		item, detail := protocolFallbackLatestForEndpoint(t, f, protocolRouteID, 1)
		if item.AttemptCount != 1 || len(detail.Attempts) != 1 || detail.Attempts[0].UpstreamStatus == nil ||
			*detail.Attempts[0].UpstreamStatus != http.StatusPaymentRequired || detail.Attempts[0].DispatchStarted == nil ||
			!*detail.Attempts[0].DispatchStarted {
			t.Fatalf("oversized rejection facts=%+v %+v", item, detail.Attempts)
		}
	})
}

func protocolFallbackHijackError(w http.ResponseWriter, status int, sent string) {
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, `{"error":"synthetic hijack unavailable"}`, http.StatusInternalServerError)
		return
	}
	conn, buffer, err := hijacker.Hijack()
	if err != nil {
		return
	}
	_, _ = fmt.Fprintf(buffer, "HTTP/1.1 %d Synthetic\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n", status, len(sent)+64)
	_, _ = buffer.WriteString(sent)
	_ = buffer.Flush()
	_ = conn.Close()
}

func testProtocolFallbackTruncatedRejection(t *testing.T) {
	f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
	protocolLifecycleRoute(t, f, 2, "target", "backup")
	f.Upstream.SetReply(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/target/") {
			protocolFallbackHijackError(w, http.StatusPaymentRequired, `{"error":"T25_TRUNCATED_PRIVATE`)
			return
		}
		protocolLifecycleJSONReply(http.StatusOK, protocolFallbackChatResponse("truncated backup"))(w, r)
	})
	status, _, raw := f.SendClient(t, protocol.OpenAIChat, false, "T25-TRUNCATED-REJECT", protocolLifecycleRequest(protocol.OpenAIChat, protocolRouteID, "user", false))
	if status != http.StatusPaymentRequired || bytes.Contains(raw, []byte("T25_TRUNCATED_PRIVATE")) {
		t.Fatalf("truncated rejection status=%d body=%s", status, raw)
	}
	if got := protocolLifecycleSenders(t, f, []string{"target", "backup"}); !sameStrings(got, []string{"target"}) {
		t.Fatalf("truncated rejection fell back: %v", got)
	}
	item, detail := protocolFallbackLatestForEndpoint(t, f, protocolRouteID, 1)
	if item.AttemptCount != 1 || len(detail.Attempts) != 1 || detail.Attempts[0].UpstreamStatus == nil ||
		*detail.Attempts[0].UpstreamStatus != http.StatusPaymentRequired {
		t.Fatalf("truncated rejection facts=%+v %+v", item, detail.Attempts)
	}
}

func testProtocolFallbackReadFailure(t *testing.T) {
	f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
	protocolLifecycleRoute(t, f, 2, "target", "backup")
	f.Upstream.SetReply(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/target/") {
			protocolFallbackHijackError(w, http.StatusOK, `{"id":"chatcmpl-short","choices":[`)
			return
		}
		protocolLifecycleJSONReply(http.StatusOK, protocolFallbackChatResponse("read backup"))(w, r)
	})
	status, _, raw := f.SendClient(t, protocol.OpenAIChat, false, "T25-READ-FAILURE", protocolLifecycleRequest(protocol.OpenAIChat, protocolRouteID, "user", false))
	if status != http.StatusBadGateway {
		t.Fatalf("upstream read failure status=%d body=%s", status, raw)
	}
	if got := protocolLifecycleSenders(t, f, []string{"target", "backup"}); !sameStrings(got, []string{"target"}) {
		t.Fatalf("upstream read failure fell back: %v", got)
	}
	item, detail := protocolFallbackLatestForEndpoint(t, f, protocolRouteID, 1)
	if item.AttemptCount != 1 || len(detail.Attempts) != 1 {
		t.Fatalf("upstream read failure attempts=%+v", detail.Attempts)
	}
	attempt := detail.Attempts[0]
	if attempt.Provider != "target" || attempt.Status != "failed" || attempt.CommitState != "no" ||
		attempt.UpstreamStatus == nil || *attempt.UpstreamStatus != http.StatusOK ||
		attempt.DispatchStarted == nil || !*attempt.DispatchStarted ||
		attempt.ErrorCode == nil || *attempt.ErrorCode != "upstream_read_failed" {
		t.Fatalf("upstream read failure facts=%+v", attempt)
	}
}

func testProtocolFallbackTransport(t *testing.T) {
	f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
	protocolLifecycleRoute(t, f, 2, "target", "backup")
	closedAddr := protocolFreeLoopback(t)
	f.Configure(t, func(doc *credentials.RouterDocument) {
		doc.Providers[0].BaseURL = protocolBaseURL(protocol.OpenAIChat, "http://"+closedAddr)
	})
	f.Upstream.SetReply(protocolLifecycleJSONReply(http.StatusOK, protocolFallbackChatResponse("transport backup")))

	status, _, raw := f.SendClient(t, protocol.OpenAIChat, false, "T25-TRANSPORT", protocolLifecycleRequest(protocol.OpenAIChat, protocolRouteID, "user", false))
	if status != http.StatusBadGateway {
		t.Fatalf("transport failure status=%d body=%s", status, raw)
	}
	if sends := f.Upstream.Sends(); len(sends) != 0 {
		t.Fatalf("transport failure reached a later candidate: %+v", sends)
	}
	item, detail := protocolFallbackLatestForEndpoint(t, f, protocolRouteID, 1)
	if item.AttemptCount != 1 || len(detail.Attempts) != 1 {
		t.Fatalf("transport failure attempts=%+v", detail.Attempts)
	}
	attempt := detail.Attempts[0]
	if attempt.Provider != "target" || attempt.DispatchStarted == nil || !*attempt.DispatchStarted ||
		attempt.UpstreamStatus != nil || attempt.ErrorCode == nil || *attempt.ErrorCode != "upstream_connect_failed" {
		t.Fatalf("transport failure facts=%+v", attempt)
	}
}

func testProtocolFallbackAllCooling(t *testing.T) {
	f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
	protocolLifecycleRoute(t, f, 2, "target", "backup")
	const authError = `{"error":"T25_ALL_COOLING_PRIVATE"}`
	f.Upstream.SetReply(protocolLifecycleJSONReply(http.StatusUnauthorized, []byte(authError)))
	for i := 0; i < 2; i++ {
		status, _, raw := f.SendClient(t, protocol.OpenAIChat, false, fmt.Sprintf("T25-ALL-COOL-WARM-%d", i), protocolLifecycleRequest(protocol.OpenAIChat, protocolRouteID, "user", false))
		if status != http.StatusUnauthorized || bytes.Contains(raw, []byte("T25_ALL_COOLING_PRIVATE")) {
			t.Fatalf("all-cooling warm-up %d status=%d body=%s", i, status, raw)
		}
	}
	if got := protocolLifecycleSenders(t, f, []string{"target", "backup"}); !sameStrings(got, []string{"target", "backup", "target", "backup"}) {
		t.Fatalf("all-cooling warm-up sends=%v", got)
	}
	f.Upstream.SetReply(protocolLifecycleJSONReply(http.StatusOK, protocolFallbackChatResponse("must not be sent")))

	status, header, raw := f.SendClient(t, protocol.OpenAIChat, false, "T25-ALL-COOL", protocolLifecycleRequest(protocol.OpenAIChat, protocolRouteID, "user", false))
	if status != http.StatusServiceUnavailable || !bytes.Contains(raw, []byte("failover_all_cooling")) {
		t.Fatalf("all-cooling status=%d body=%s", status, raw)
	}
	retryAfter := header.Get("Retry-After")
	seconds, err := strconv.Atoi(retryAfter)
	if err != nil || seconds < 1 || seconds > 300 {
		t.Fatalf("all-cooling Retry-After=%q", retryAfter)
	}
	if got := protocolLifecycleSenders(t, f, []string{"target", "backup"}); !sameStrings(got, []string{"target", "backup", "target", "backup"}) {
		t.Fatalf("all-cooling skipped candidates sent: %v", got)
	}
	item, detail := protocolFallbackLatestForEndpoint(t, f, protocolRouteID, 3)
	if item.AttemptCount != 0 || item.FailoverState != "all_cooling" || len(detail.Attempts) != 0 {
		t.Fatalf("all-cooling projection=%+v attempts=%+v", item, detail.Attempts)
	}
	if len(detail.Skips) != 2 {
		t.Fatalf("all-cooling skip records=%+v", detail.Skips)
	}
	seen := map[string]bool{}
	for _, skip := range detail.Skips {
		if skip.Reason != "cooling_skip" || skip.RetryAtMS == nil {
			t.Fatalf("all-cooling skip=%+v", skip)
		}
		seen[skip.Provider] = true
	}
	if !seen["target"] || !seen["backup"] {
		t.Fatalf("all-cooling skip identity=%+v", detail.Skips)
	}
}

func testProtocolFallbackN1Bypass(t *testing.T) {
	f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
	protocolLifecycleRoute(t, f, 1, "target", "backup")
	const authError = `{"error":"T25_N1_COOLING_PRIVATE"}`
	f.Upstream.SetReply(protocolLifecycleJSONReply(http.StatusUnauthorized, []byte(authError)))
	protocolFallbackPlan(t, f, 1, "target")
	for i := 0; i < 2; i++ {
		status, _, _ := f.SendClient(t, protocol.OpenAIChat, false, fmt.Sprintf("T25-N1-TARGET-%d", i), protocolLifecycleRequest(protocol.OpenAIChat, protocolRouteID, "user", false))
		if status != http.StatusUnauthorized {
			t.Fatalf("target warm-up %d status=%d", i, status)
		}
	}
	protocolFallbackPlan(t, f, 1, "backup")
	for i := 0; i < 2; i++ {
		status, _, _ := f.SendClient(t, protocol.OpenAIChat, false, fmt.Sprintf("T25-N1-BACKUP-%d", i), protocolLifecycleRequest(protocol.OpenAIChat, protocolRouteID, "user", false))
		if status != http.StatusUnauthorized {
			t.Fatalf("backup warm-up %d status=%d", i, status)
		}
	}
	protocolFallbackPlan(t, f, 1, "target", "backup")
	status, rawSelection := f.Control(t, "POST", "/api/v3/endpoints/"+protocolRouteID+"/selection", []byte(`{"provider":"target"}`))
	if status != http.StatusOK {
		t.Fatalf("pin target status=%d body=%s", status, rawSelection)
	}
	f.Upstream.SetReply(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/target/") {
			protocolLifecycleJSONReply(http.StatusOK, protocolFallbackChatResponse("n1 start point"))(w, r)
			return
		}
		protocolLifecycleJSONReply(http.StatusOK, protocolFallbackChatResponse("n1 wrong target"))(w, r)
	})
	status, _, raw := f.SendClient(t, protocol.OpenAIChat, false, "T25-N1-BYPASS", protocolLifecycleRequest(protocol.OpenAIChat, protocolRouteID, "user", false))
	if status != http.StatusOK || !bytes.Contains(raw, []byte("n1 start point")) {
		t.Fatalf("N=1 all-cooling bypass status=%d body=%s", status, raw)
	}
	got := protocolLifecycleSenders(t, f, []string{"target", "backup"})
	if len(got) != 5 || got[4] != "target" {
		t.Fatalf("N=1 bypass send sequence=%v", got)
	}
	item, detail := protocolFallbackLatestForEndpoint(t, f, protocolRouteID, 5)
	if item.AttemptCount != 1 || len(detail.Attempts) != 1 || len(detail.Skips) != 0 ||
		detail.Attempts[0].Provider != "target" || detail.Attempts[0].Reason != "initial" {
		t.Fatalf("N=1 bypass metadata=%+v attempts=%+v skips=%+v", item, detail.Attempts, detail.Skips)
	}
}

func testProtocolFallbackRecoveryBusy(t *testing.T) {
	f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
	protocolLifecycleRoute(t, f, 2, "target", "backup")
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	var mu sync.Mutex
	targetCalls := 0
	f.Upstream.SetReply(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/target/") {
			protocolLifecycleJSONReply(http.StatusOK, protocolFallbackChatResponse("busy backup"))(w, r)
			return
		}
		mu.Lock()
		targetCalls++
		call := targetCalls
		mu.Unlock()
		switch call {
		case 1:
			w.Header().Set("Retry-After", "1")
			protocolLifecycleJSONReply(http.StatusTooManyRequests, []byte(`{"error":"T25_BUSY_WARM"}`))(w, r)
		case 2:
			started <- struct{}{}
			<-release
			protocolLifecycleJSONReply(http.StatusOK, protocolFallbackChatResponse("busy target recovered"))(w, r)
		default:
			protocolLifecycleJSONReply(http.StatusOK, protocolFallbackChatResponse("busy target after recovery"))(w, r)
		}
	})

	status, _, raw := f.SendClient(t, protocol.OpenAIChat, false, "T25-BUSY-WARM", protocolLifecycleRequest(protocol.OpenAIChat, protocolRouteID, "user", false))
	if status != http.StatusOK {
		t.Fatalf("recovery-busy warm-up status=%d body=%s", status, raw)
	}
	protocolLifecycleWaitHistory(t, f, protocolRouteID, 1)
	// The rate-limit cooldown is a real one-second bound. Wait for that wall
	// clock to expire; no routing/dispatch order is inferred from the sleep.
	time.Sleep(1200 * time.Millisecond)

	held := make(chan struct {
		status int
		raw    []byte
		err    error
	}, 1)
	go func() {
		status, _, raw, err := f.DoRaw(t, f.DataAddr, "POST", protocolRoutes(protocol.OpenAIChat, false), protocolHeaders(protocol.OpenAIChat, "T25-BUSY-HELD"), protocolLifecycleRequest(protocol.OpenAIChat, protocolRouteID, "user", false))
		held <- struct {
			status int
			raw    []byte
			err    error
		}{status, raw, err}
	}()
	select {
	case <-started:
	case <-time.After(waitBudget(5 * time.Second)):
		t.Fatal("expired cooling did not dispatch the owner-holding target")
	}

	status, _, raw = f.SendClient(t, protocol.OpenAIChat, false, "T25-BUSY-SKIP", protocolLifecycleRequest(protocol.OpenAIChat, protocolRouteID, "user", false))
	if status != http.StatusOK || !bytes.Contains(raw, []byte("busy backup")) {
		t.Fatalf("recovery-busy skip status=%d body=%s", status, raw)
	}
	got := protocolLifecycleSenders(t, f, []string{"target", "backup"})
	if !sameStrings(got, []string{"target", "backup", "target", "backup"}) {
		t.Fatalf("recovery owner was not skipped without a send: %v", got)
	}

	close(release)
	select {
	case result := <-held:
		if result.err != nil || result.status != http.StatusOK || !bytes.Contains(result.raw, []byte("busy target recovered")) {
			t.Fatalf("owner-holding target status=%d err=%v body=%s", result.status, result.err, result.raw)
		}
	case <-time.After(waitBudget(10 * time.Second)):
		t.Fatal("owner-holding target did not finish")
	}
	items := protocolLifecycleWaitHistory(t, f, protocolRouteID, 3)
	var busyDetail *control.HistoryDetail
	for i := range items {
		detail := protocolLifecycleDetail(t, f, items[i].RequestID)
		if len(detail.Skips) > 0 {
			copy := detail
			busyDetail = &copy
			break
		}
	}
	if busyDetail == nil || busyDetail.Request.AttemptCount != 1 || len(busyDetail.Attempts) != 1 ||
		busyDetail.Attempts[0].Provider != "backup" || busyDetail.Attempts[0].Reason != "cooling_skip" ||
		len(busyDetail.Skips) != 1 || busyDetail.Skips[0].Provider != "target" || busyDetail.Skips[0].RetryAtMS != nil {
		t.Fatalf("recovery-busy metadata=%+v", busyDetail)
	}

	// Only the actual delivered success clears the owner; the next real turn
	// starts at the original candidate in place.
	f.Upstream.SetReply(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/target/") {
			protocolLifecycleJSONReply(http.StatusOK, protocolFallbackChatResponse("busy target after recovery"))(w, r)
			return
		}
		protocolLifecycleJSONReply(http.StatusOK, protocolFallbackChatResponse("busy backup after recovery"))(w, r)
	})
	status, _, raw = f.SendClient(t, protocol.OpenAIChat, false, "T25-BUSY-AFTER", protocolLifecycleRequest(protocol.OpenAIChat, protocolRouteID, "user", false))
	if status != http.StatusOK || !bytes.Contains(raw, []byte("busy target after recovery")) {
		t.Fatalf("post-recovery turn status=%d body=%s", status, raw)
	}
	got = protocolLifecycleSenders(t, f, []string{"target", "backup"})
	if len(got) != 5 || got[4] != "target" {
		t.Fatalf("delivered success did not release the recovery owner: %v", got)
	}
}

func testProtocolFallbackContinuationTTL(t *testing.T) {
	f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
	protocolLifecycleRoute(t, f, 2, "target", "backup")
	f.Upstream.SetReply(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/target/") {
			protocolLifecycleJSONReply(http.StatusServiceUnavailable, []byte(`{"error":"T25_CONT_PRIVATE"}`))(w, r)
			return
		}
		protocolLifecycleJSONReply(http.StatusOK, protocolFallbackChatResponse("continuation backup"))(w, r)
	})
	session := "T25-CONTINUATION"
	status, _, raw := f.SendClient(t, protocol.OpenAIChat, false, session, protocolLifecycleRequest(protocol.OpenAIChat, protocolRouteID, "user", false))
	if status != http.StatusOK {
		t.Fatalf("initial fallback status=%d body=%s", status, raw)
	}
	protocolLifecycleWaitHistory(t, f, protocolRouteID, 1)

	f.Upstream.SetReply(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/target/") {
			protocolLifecycleJSONReply(http.StatusOK, protocolFallbackChatResponse("continuation target"))(w, r)
			return
		}
		protocolLifecycleJSONReply(http.StatusOK, protocolFallbackChatResponse("continuation backup"))(w, r)
	})
	status, _, raw = f.SendClient(t, protocol.OpenAIChat, false, session, protocolLifecycleRequest(protocol.OpenAIChat, protocolRouteID, "assistant", false))
	if status != http.StatusOK || !bytes.Contains(raw, []byte("continuation backup")) {
		t.Fatalf("continuation status=%d body=%s", status, raw)
	}
	items := protocolLifecycleWaitHistory(t, f, protocolRouteID, 2)
	continuation := protocolLifecycleDetail(t, f, items[0].RequestID)
	if continuation.Request.Decision != "turn_continuation" || continuation.Request.Provider != "backup" ||
		continuation.Request.AttemptCount != 1 || len(continuation.Attempts) != 1 || continuation.Attempts[0].Provider != "backup" {
		t.Fatalf("fallback continuation facts=%+v %+v", continuation.Request, continuation.Attempts)
	}

	// A zero provider TTL makes the durable backup binding expire on the next
	// admission only; the in-flight/committed turn above is untouched.
	f.Configure(t, func(doc *credentials.RouterDocument) {
		ttl := 0
		for i := range doc.Providers {
			doc.Providers[i].CacheTTLSeconds = &ttl
		}
	})
	status, _, raw = f.SendClient(t, protocol.OpenAIChat, false, session, protocolLifecycleRequest(protocol.OpenAIChat, protocolRouteID, "assistant", false))
	if status != http.StatusOK || !bytes.Contains(raw, []byte("continuation target")) {
		t.Fatalf("expired TTL turn status=%d body=%s", status, raw)
	}
	items = protocolLifecycleWaitHistory(t, f, protocolRouteID, 3)
	expired := protocolLifecycleDetail(t, f, items[0].RequestID)
	if expired.Request.Decision != "cache_expired" || expired.Request.Provider != "target" ||
		expired.Request.AttemptCount != 1 || len(expired.Attempts) != 1 || expired.Attempts[0].Provider != "target" {
		t.Fatalf("TTL handoff facts=%+v %+v", expired.Request, expired.Attempts)
	}
	if got := protocolLifecycleSenders(t, f, []string{"target", "backup"}); !sameStrings(got, []string{"target", "backup", "backup", "target"}) {
		t.Fatalf("continuation/TTL send sequence=%v", got)
	}
}
