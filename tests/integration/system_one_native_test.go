package integration

// System One native-only real-Core coverage. Every request enters the
// production data listener, traverses the real admission/session/privacy/relay
// path, and only talks to the owned loopback fake. Requests and expected
// answers are handwritten standard System One JSON: no production encoder or
// conversation codec constructs or interprets the fixture.

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"
	"sluice/internal/app"

	"sluice/internal/control"
	"sluice/internal/credentials"
	"sluice/internal/platform"
	"sluice/internal/privacy"
	"sluice/internal/privacy/journal"
	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
)

const (
	// systemOneNativeEntry is the only accepted local decision entry.
	systemOneNativeEntry = "/v1/systemone"
	// systemOneNativeSecret is one synthetic state value that must never reach
	// logs, control surfaces, journal payloads or the database.
	systemOneNativeSecret = "SYSTEM_ONE_PRIVATE_STATE_SENTINEL"
	// systemOneNativeWire is the saved provider's wire model for the route.
	systemOneNativeWire = "synthetic-decision-wire"
	// systemOneNativeSession is a synthetic associated decision session alias.
	systemOneNativeSession = "SYSTEM_ONE_SESSION"
)

// systemOneNativeHeaders returns the standard decision carrier: the local data
// Bearer and a JSON content type. No session alias is supplied here.
func systemOneNativeHeaders() http.Header {
	return http.Header{
		"Content-Type":  {"application/json"},
		"Authorization": {"Bearer " + protocolDataToken},
	}
}

// systemOneNativeSend performs one standard POST /v1/systemone call.
func (f *protocolCoreFixture) systemOneNativeSend(t testing.TB, body []byte) (int, http.Header, []byte) {
	t.Helper()
	return f.Do(t, f.DataAddr, http.MethodPost, systemOneNativeEntry, systemOneNativeHeaders(), body)
}

// systemOneQuestions is the handwritten request with all three question kinds.
// state holds raw numeric tokens no float64 round trip could keep: a 30-digit
// integer, a long exponent, a tiny exponent, negative zero and a nested string.
func systemOneQuestions(secret string) []byte {
	return []byte(`{"model":"build","state":{"big":123456789012345678901234567890,` +
		`"exponent":1.2300e+45,"tiny":1e-1000,"negzero":-0.0,"text":"` + secret + `",` +
		`"model":"inside-state","stream":true},` +
		`"questions":{` +
		`"kind":{"type":"choice","instructions":"Pick one.","criteria":{"first":"a","second":"b"}},` +
		`"quality":{"type":"score","criteria":[123456789012345678901234567890,1e-1000]},` +
		`"risky":{"type":"noul","criteria":{"nested":{"ok":true}}}}}`)
}

// systemOneAnswers is the handwritten native answer. model is the actual
// upstream declaration, not the configured wire name; usage carries only the two
// verified counters; zero decisions and extra members are business output and
// must survive byte-for-byte.
func systemOneAnswers(model any, includeUsage bool) []byte {
	modelMember, usageMember := "", ""
	if model != nil {
		modelJSON, _ := json.Marshal(model)
		modelMember = `"model":` + string(modelJSON) + `,`
	}
	if includeUsage {
		usageMember = `,"usage":{"input_tokens":11,"output_tokens":7}`
	}
	return []byte(`{` + modelMember +
		`"answers":{` +
		`"kind":{"type":"choice","choice":"first","confidence":0.9,"note":"raw <>&\u4e2d"},` +
		`"quality":{"type":"score","score":0,"probabilities":{"first":0.5,"second":1}},` +
		`"risky":{"type":"noul","noul":0}}` + usageMember +
		`,"extra_member":{"big":123456789012345678901234567890,"exponent":1.2300e+45,"tiny":1e-1000,"negzero":-0.0}}`)
}

func setSystemOneReply(t *testing.T, f *protocolCoreFixture, status int, body []byte) {
	t.Helper()
	f.Upstream.SetReply(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write(body)
	})
}

// systemOneConfigureRoute replaces the fixture document with the decision
// provider(s) and route. Every provider keeps the fixture's synthetic env
// reference and a distinct loopback path prefix, so the actual target is
// visible in the fake's recorded URL without reading credentials.
func systemOneConfigureRoute(t testing.TB, f *protocolCoreFixture, attempts int, ids ...string) {
	t.Helper()
	f.mu.Lock()
	base := f.doc.Providers[0]
	f.mu.Unlock()
	base.Protocol = protocol.SystemOne
	base.Models = []credentials.RouterProviderModel{{Model: protocolPublicModel, Upstream: systemOneNativeWire}}
	f.Configure(t, func(doc *credentials.RouterDocument) {
		providers := make([]credentials.RouterProvider, 0, len(ids))
		for _, id := range ids {
			provider := base
			provider.ID, provider.Name = id, "Synthetic "+id
			provider.BaseURL = f.Upstream.URL + "/" + id
			providers = append(providers, provider)
		}
		doc.Providers = providers
		doc.Links[0].Route = make([]routepolicy.Card, len(ids))
		for i, id := range ids {
			doc.Links[0].Route[i] = routepolicy.Card{Provider: id}
		}
		doc.Links[0].Providers = nil
		doc.Links[0].Failover = nil
		doc.Links[0].Attempts = attempts
	})
}

// systemOneNewCore starts the real Core on the decision protocol with one
// standard provider and a one-candidate route.
func systemOneNewCore(t testing.TB) *protocolCoreFixture {
	t.Helper()
	f := newProtocolCore(t, protocol.SystemOne, protocol.SystemOne)
	systemOneConfigureRoute(t, f, 1, "decision")
	return f
}

// systemOneErrorCode reads the decision client's fixed error code. The generic
// client envelope helper lives in the existing fixture suite.
func systemOneErrorCode(t *testing.T, raw []byte) string {
	t.Helper()
	var envelope struct {
		Error struct {
			Code json.RawMessage `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		t.Fatalf("System One error is not JSON: %v body=%s", err, raw)
	}
	var code string
	if json.Unmarshal(envelope.Error.Code, &code) != nil {
		return ""
	}
	return code
}

func systemOneMap(t *testing.T, where string, raw []byte) map[string]json.RawMessage {
	t.Helper()
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		t.Fatalf("%s is not a JSON object: %v\n%s", where, err, raw)
	}
	return top
}

func requireRawToken(t *testing.T, where string, raw []byte, token string) {
	t.Helper()
	if !bytes.Contains(raw, []byte(token)) {
		t.Fatalf("%s lost raw token %q: %s", where, token, raw)
	}
}

func requireDecisionAcceptJSON(t *testing.T, header http.Header) {
	t.Helper()
	if got := header.Get("Accept"); got != "application/json" {
		t.Fatalf("upstream Accept=%q want application/json", got)
	}
	if got := header.Get("Content-Type"); got != "application/json" {
		t.Fatalf("upstream Content-Type=%q", got)
	}
}

func requireNoOutboundIdentity(t *testing.T, header http.Header) {
	t.Helper()
	for name := range header {
		if strings.HasPrefix(strings.ToLower(name), "x-modelrouter-") {
			t.Fatalf("upstream request carried %s", name)
		}
	}
	if ua := strings.ToLower(header.Get("User-Agent")); strings.Contains(ua, "sluice") {
		t.Fatalf("upstream User-Agent=%q", ua)
	}
}

func mustHistoryRaw(t *testing.T, f *protocolCoreFixture) []byte {
	t.Helper()
	status, raw := f.Control(t, http.MethodPost, control.HistoryQueryPath, []byte(`{"endpoint":"build","limit":10}`))
	if status != http.StatusOK {
		t.Fatalf("history query status=%d body=%s", status, raw)
	}
	return raw
}

// obsWaitTelemetryDegraded waits until an accepted metadata-only retry has
// reported its write failure. The retry is handed off only after the reply is
// delivered, so a follow-up sent before this point can be legitimately admitted;
// waiting keeps a barrier test deterministic without changing the barrier.
func obsWaitTelemetryDegraded(t *testing.T, f *protocolCoreFixture) {
	t.Helper()
	deadline := time.Now().Add(waitBudget(5 * time.Second))
	for {
		status, raw := f.Control(t, http.MethodGet, "/api/v3/snapshot", nil)
		if status != http.StatusOK {
			t.Fatalf("snapshot status=%d body=%s", status, raw)
		}
		var snapshot control.Snapshot
		if err := json.Unmarshal(raw, &snapshot); err != nil {
			t.Fatalf("snapshot: %v", err)
		}
		if snapshot.Status.TelemetryDegraded {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("metadata retry never reported its write failure")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// obsPageLoose returns the current history page without waiting for every
// terminal row; barrier cases need the immediate, possibly pending projection.
func obsPageLoose(t *testing.T, f *protocolCoreFixture, want int) control.HistoryPage {
	t.Helper()
	deadline := time.Now().Add(waitBudget(3 * time.Second))
	for {
		status, raw := f.Control(t, http.MethodPost, control.HistoryQueryPath, []byte(`{"endpoint":"build","limit":10}`))
		if status != http.StatusOK {
			t.Fatalf("history query status=%d body=%s", status, raw)
		}
		var page control.HistoryPage
		if err := json.Unmarshal(raw, &page); err != nil {
			t.Fatalf("history page: %v %s", err, raw)
		}
		if len(page.Items) >= want {
			return page
		}
		if time.Now().After(deadline) {
			t.Fatalf("history retained %d rows, want %d", len(page.Items), want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func mustControlRaw(t *testing.T, f *protocolCoreFixture, method, path string) []byte {
	t.Helper()
	status, raw := f.Control(t, method, path, nil)
	if status != http.StatusOK {
		t.Fatalf("%s %s status=%d body=%s", method, path, status, raw)
	}
	return raw
}

// TestSystemOneCoreNativeRoundTrip covers the native exchange through the real
// Core: custom base path, bearer isolation, raw numbers, history/attempt facts
// and usage/model observation. Expected bytes and values are handwritten.
func TestSystemOneCoreNativeRoundTrip(t *testing.T) {
	f := systemOneNewCore(t)
	f.Upstream.SetReply(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(systemOneAnswers(systemOneNativeWire, true))
	})
	request := systemOneQuestions(systemOneNativeSecret)
	status, header, raw := f.systemOneNativeSend(t, request)
	requireClientSuccess(t, status, raw)
	requireJSONMedia(t, header)

	// Byte preservation: the delivered answer must be the exact upstream bytes,
	// including extra members and every raw numeric token.
	if !bytes.Equal(raw, systemOneAnswers(systemOneNativeWire, true)) {
		t.Fatalf("client answer was re-encoded:\n got %s", raw)
	}
	for _, token := range []string{
		`123456789012345678901234567890`, `1.2300e+45`, `1e-1000`, `-0.0`,
		`"score":0`, `"noul":0`, `"probabilities":{"first":0.5,"second":1}`,
		`"extra_member"`, `"confidence":0.9`, `\u4e2d`, systemOneNativeWire,
	} {
		requireRawToken(t, "client answer", raw, token)
	}

	// Exactly one real send. It goes to the saved base plus /systemone and uses
	// only the saved provider credential, not the local data token.
	sends := f.Upstream.Sends()
	if len(sends) != 1 {
		t.Fatalf("upstream sends=%d want 1", len(sends))
	}
	send := sends[0]
	if send.URL != "/decision/systemone" {
		t.Fatalf("upstream URL=%q want /decision/systemone", send.URL)
	}
	if got := send.Header.Get("Authorization"); got != "Bearer "+protocolProviderKey {
		t.Fatalf("upstream Authorization=%q want the saved provider key", got)
	}
	requireDecisionAcceptJSON(t, send.Header)
	for _, name := range []string{"X-Session-Id", "X-Router-Session", "X-Opencode-Session", "X-Session-Affinity", "Cookie"} {
		if len(send.Header.Values(name)) != 0 {
			t.Fatalf("headerless decision forwarded %s=%q", name, send.Header.Values(name))
		}
	}
	requireNoOutboundIdentity(t, send.Header)

	// The assembled body forces the saved wire model and keeps raw state and
	// question tokens byte-for-byte.
	target := systemOneMap(t, "upstream request", send.Body)
	if string(target["model"]) != `"`+systemOneNativeWire+`"` {
		t.Fatalf("upstream model=%s want saved wire model", target["model"])
	}
	original := systemOneMap(t, "client request", request)
	if !bytes.Equal(target["state"], original["state"]) {
		t.Fatalf("state was rewritten upstream:\n got %s\nwant %s", target["state"], original["state"])
	}
	if !bytes.Equal(target["questions"], original["questions"]) {
		t.Fatalf("questions were rewritten upstream:\n got %s\nwant %s", target["questions"], original["questions"])
	}
	for _, token := range []string{
		`123456789012345678901234567890`, `1.2300e+45`, `1e-1000`, `-0.0`,
		`"model":"inside-state"`, `"stream":true`, systemOneNativeSecret,
	} {
		requireRawToken(t, "upstream request", send.Body, token)
	}
	for _, key := range []string{"messages", "stream", "stream_options", "thinking", "reasoning_effort", "max_tokens", "provider"} {
		if _, exists := target[key]; exists {
			t.Fatalf("assembly injected conversation parameter %q: %s", key, send.Body)
		}
	}

	// Real history/attempt/usage/model facts, exactly one completed attempt.
	got := obsWaitDetail(t, f, 1)
	if got.item.Status != "completed" || got.item.CommitState != "yes" || got.item.AttemptCount != 1 ||
		got.item.Provider != "decision" || got.item.EffectiveProvider == nil || *got.item.EffectiveProvider != "decision" ||
		got.item.UpstreamModel != systemOneNativeWire || got.item.Turn != "new_turn" || got.item.Decision != "new_session" {
		t.Fatalf("request projection: %+v", got.item)
	}
	if got.detail.ResponseModel == nil || got.detail.ResponseModel.State != "match" ||
		got.detail.ResponseModel.ReturnedModel != systemOneNativeWire {
		t.Fatalf("response model observation: %+v", got.detail.ResponseModel)
	}
	usage := got.detail.Request.Usage
	if obsUsageStateValue(usage.State) != "partial" ||
		usage.PromptTokens == nil || *usage.PromptTokens != 11 ||
		usage.OutputTokens == nil || *usage.OutputTokens != 7 {
		t.Fatalf("decision usage: %+v want partial 11/7", usage)
	}
	if usage.CachedTokens != nil {
		t.Fatalf("decision cache became a known zero: %v", *usage.CachedTokens)
	}
	if len(got.detail.Attempts) != 1 {
		t.Fatalf("attempt rows=%+v", got.detail.Attempts)
	}
	attempt := got.detail.Attempts[0]
	if attempt.Number != 1 || attempt.Provider != "decision" || attempt.UpstreamModel != systemOneNativeWire ||
		attempt.Status != "completed" || attempt.CommitState != "yes" ||
		attempt.UpstreamStatus == nil || *attempt.UpstreamStatus != http.StatusOK ||
		attempt.DispatchStarted == nil || !*attempt.DispatchStarted {
		t.Fatalf("attempt row=%+v", attempt)
	}
	if attempt.TTFTMS == nil || got.detail.Request.TTFTMS == nil || got.detail.Request.FirstByteAt == nil ||
		got.detail.Request.DurationMS == nil {
		t.Fatalf("semantic/business timing missing: %+v", got.detail.Request)
	}
	if got.detail.AttemptUsage == nil || got.detail.AttemptUsage.Known ||
		got.detail.AttemptUsage.PromptTokens != nil || got.detail.AttemptUsage.OutputTokens != nil {
		t.Fatalf("partial decision usage became a known aggregate: %+v", got.detail.AttemptUsage)
	}

	// Neither the state sentinel, the answer body nor any credential reached a
	// control surface.
	surfaces := map[string][]byte{
		"history page":   mustHistoryRaw(t, f),
		"history detail": got.raw,
	}
	for _, path := range []string{"/api/v3/snapshot", "/api/v3/config", "/api/v3/privacy"} {
		surfaces[path] = mustControlRaw(t, f, http.MethodGet, path)
	}
	for where, payload := range surfaces {
		protocolSecurityAssertNoSecrets(t, where, payload, systemOneNativeSecret)
		if bytes.Contains(payload, []byte(`"confidence":0.9`)) || bytes.Contains(payload, []byte(`raw <>&`)) {
			t.Fatalf("%s contains the raw decision answer payload", where)
		}
	}

	// A second headerless request is another independent new turn: no
	// continuation binding selects a target and no session identity is reused.
	before := len(f.Upstream.Sends())
	status, _, raw = f.systemOneNativeSend(t, request)
	requireClientSuccess(t, status, raw)
	if got := len(f.Upstream.Sends()); got != before+1 {
		t.Fatalf("second decision sends=%d want 1", got-before)
	}
	page := obsPage(t, f, 2)
	if page.Items[0].SessionHash == page.Items[1].SessionHash {
		t.Fatalf("headerless decisions reused a session identity: %q", page.Items[0].SessionHash)
	}
	if page.Items[0].Turn != "new_turn" || page.Items[0].Decision != "new_session" {
		t.Fatalf("second decision became a continuation: %+v", page.Items[0])
	}
}

// TestSystemOneCoreStringStateExactBytes relays the official string-state shape
// through the real Core. The saved wire name equals the local route id and the
// request members are already in assembly order, so exact equality also proves
// state, instructions and criteria keep their original bytes.
func TestSystemOneCoreStringStateExactBytes(t *testing.T) {
	f := systemOneNewCore(t)
	f.Configure(t, func(doc *credentials.RouterDocument) {
		doc.Providers[0].Models = []credentials.RouterProviderModel{{Model: protocolPublicModel, Upstream: protocolRouteID}}
	})
	setSystemOneReply(t, f, http.StatusOK, systemOneAnswers(protocolRouteID, true))
	request := []byte(`{"model":"` + protocolRouteID + `","questions":{` +
		`"billing":{"type":"noul","instructions":"Is this message about billing?"}},` +
		`"state":"I was charged twice for my subscription this month. Please refund the extra charge."}`)
	status, _, raw := f.systemOneNativeSend(t, request)
	requireClientSuccess(t, status, raw)
	sends := f.Upstream.Sends()
	if len(sends) != 1 {
		t.Fatalf("upstream sends=%d want 1", len(sends))
	}
	if sends[0].URL != "/decision/systemone" {
		t.Fatalf("upstream URL=%q want /decision/systemone", sends[0].URL)
	}
	if !bytes.Equal(sends[0].Body, request) {
		t.Fatalf("upstream request bytes changed:\n got %s\nwant %s", sends[0].Body, request)
	}
}

// TestSystemOneCoreCrossFamilyZeroSend fixes the two-way family boundary: every
// conversation request against a decision target, every decision request against
// a conversation target, stream probes, and mixed-family plans are rejected
// before any upstream send. Entry path/method categories stay precise.
func TestSystemOneCoreCrossFamilyZeroSend(t *testing.T) {
	t.Run("conversation_to_decision", func(t *testing.T) {
		for _, inDesc := range protocolConversationDescriptors() {
			in := inDesc.ID
			t.Run(string(in), func(t *testing.T) {
				f := newProtocolCore(t, in, protocol.SystemOne)
				systemOneConfigureRoute(t, f, 1, "decision")
				before := len(f.Upstream.Sends())
				status, _, raw := f.SendClient(t, in, false, protocolSessionID, protocolTextRequest(in, false))
				if status != http.StatusBadRequest {
					t.Fatalf("%s->system-one status=%d body=%s", in, status, raw)
				}
				// The error envelope belongs to the inbound conversation client;
				// only shapes that carry a stable code can assert its value. Chat
				// and Responses are required to name the finite category.
				if code := clientErrorCode(raw); code != "" && code != "unsupported_feature" {
					t.Fatalf("%s->system-one code=%q body=%s", in, code, raw)
				}
				switch in {
				case protocol.OpenAIChat, protocol.OpenAIResponses:
					if code := clientErrorCode(raw); code != "unsupported_feature" {
						t.Fatalf("%s->system-one lost its stable code: body=%s", in, raw)
					}
				}
				protocolSecurityAssertNoSecrets(t, "cross-family rejection", raw)
				if got := len(f.Upstream.Sends()); got != before {
					t.Fatalf("%s->system-one dispatched %d sends", in, got-before)
				}
				requireNoHistoryRows(t, f)
			})
		}
	})

	t.Run("decision_to_conversation", func(t *testing.T) {
		source := systemOneQuestions(systemOneNativeSecret)
		for _, outDesc := range protocolConversationDescriptors() {
			out := outDesc.ID
			t.Run(string(out), func(t *testing.T) {
				f := newProtocolCore(t, protocol.SystemOne, out)
				before := len(f.Upstream.Sends())
				status, _, raw := f.systemOneNativeSend(t, source)
				if status != http.StatusBadRequest || systemOneErrorCode(t, raw) != "unsupported_feature" {
					t.Fatalf("system-one->%s status=%d body=%s", out, status, raw)
				}
				if got := len(f.Upstream.Sends()); got != before {
					t.Fatalf("system-one->%s dispatched %d sends", out, got-before)
				}
				requireNoHistoryRows(t, f)
			})
		}
	})

	t.Run("decision_entries_zero_send", func(t *testing.T) {
		f := systemOneNewCore(t)
		setSystemOneReply(t, f, http.StatusOK, systemOneAnswers(systemOneNativeWire, true))
		bearer := systemOneNativeHeaders()
		body := systemOneQuestions(systemOneNativeSecret)
		for _, tc := range []struct {
			name   string
			method string
			path   string
			mutate func(*http.Request)
			status int
		}{
			// No stream entry exists for the decision protocol.
			{"stream_query", http.MethodPost, systemOneNativeEntry + "?stream=true", nil, http.StatusBadRequest},
			{"stream_alias", http.MethodPost, systemOneNativeEntry + "/stream", nil, http.StatusNotFound},
			{"wrong_method", http.MethodGet, systemOneNativeEntry, nil, http.StatusMethodNotAllowed},
			{"wrong_host", http.MethodPost, systemOneNativeEntry, func(r *http.Request) { r.Host = "evil.invalid" }, http.StatusForbidden},
			{"wrong_origin", http.MethodPost, systemOneNativeEntry, func(r *http.Request) {
				r.Header.Set("Origin", "http://evil.invalid")
			}, http.StatusForbidden},
			{"missing_bearer", http.MethodPost, systemOneNativeEntry, func(r *http.Request) {
				r.Header.Del("Authorization")
			}, http.StatusUnauthorized},
			{"provider_bearer", http.MethodPost, systemOneNativeEntry, func(r *http.Request) {
				r.Header.Set("Authorization", "Bearer "+protocolProviderKey)
			}, http.StatusUnauthorized},
			{"query_key", http.MethodPost, systemOneNativeEntry + "?api_key=" + protocolProviderKey, nil, http.StatusBadRequest},
			{"alias_entry", http.MethodPost, "/v1/system-one", nil, http.StatusNotFound},
			{"danger_zone_header", http.MethodPost, systemOneNativeEntry, func(r *http.Request) {
				r.Header.Set("TypeSafe-Danger-Zone-Images", "true")
			}, http.StatusBadRequest},
			{"compressed_body", http.MethodPost, systemOneNativeEntry, func(r *http.Request) {
				r.Header.Set("Content-Encoding", "gzip")
			}, http.StatusBadRequest},
			{"multipart_body", http.MethodPost, systemOneNativeEntry, func(r *http.Request) {
				r.Header.Set("Content-Type", "multipart/form-data; boundary=synthetic")
			}, http.StatusUnsupportedMediaType},
		} {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				protocolSecurityAssertDoRejected(t, f, f.DataAddr, tc.method, tc.path, bearer, body, tc.status, tc.mutate)
			})
		}

		// A structurally valid but empty questions object is rejected by the
		// native profile boundary, before any target work.
		before := len(f.Upstream.Sends())
		status, _, raw := f.systemOneNativeSend(t, []byte(`{"model":"build","state":{},"questions":{}}`))
		if status != http.StatusBadRequest || systemOneErrorCode(t, raw) != "invalid_request" {
			t.Fatalf("empty questions status=%d body=%s", status, raw)
		}
		if got := len(f.Upstream.Sends()); got != before {
			t.Fatalf("empty questions dispatched %d sends", got-before)
		}
	})

	t.Run("stream_fields_unsupported", func(t *testing.T) {
		f := systemOneNewCore(t)
		valid := systemOneQuestions(systemOneNativeSecret)
		for _, value := range []string{"true", "false", "null"} {
			body := append(append([]byte(nil), valid[:len(valid)-1]...), []byte(`,"stream":`+value+`}`)...)
			before := len(f.Upstream.Sends())
			status, _, raw := f.systemOneNativeSend(t, body)
			if status != http.StatusBadRequest || systemOneErrorCode(t, raw) != "unsupported_feature" {
				t.Fatalf("stream=%s status=%d body=%s", value, status, raw)
			}
			if got := len(f.Upstream.Sends()); got != before {
				t.Fatalf("stream=%s dispatched %d sends", value, got-before)
			}
			protocolSecurityAssertNoSecrets(t, "stream rejection", raw, systemOneNativeSecret)
			requireNoHistoryRows(t, f)
		}
	})

	for _, tc := range []struct {
		name     string
		attempts int
		route    []routepolicy.Card
		pin      string
	}{
		// A mixed provider after the attempt bound: rejected even though N=1
		// would never send to it.
		{"tail_after_attempts", 1, []routepolicy.Card{{Provider: "decision"}, {Provider: "chat"}}, ""},
		// The frozen start point itself is conversation.
		{"start_point_conversation", 2, []routepolicy.Card{{Provider: "chat"}, {Provider: "decision"}}, ""},
		// A pin may name a provider outside plan order; it becomes the start.
		{"pin_mixed_start", 1, []routepolicy.Card{{Provider: "decision"}}, "chat"},
	} {
		tc := tc
		t.Run("mixed_"+tc.name, func(t *testing.T) {
			f := systemOneNewCore(t)
			f.Configure(t, func(doc *credentials.RouterDocument) {
				decision := doc.Providers[0]
				chat := decision
				chat.ID, chat.Name = "chat", "Synthetic chat"
				chat.Protocol = protocol.OpenAIChat
				chat.BaseURL = f.Upstream.URL + "/chat"
				chat.Models = []credentials.RouterProviderModel{{Model: protocolPublicModel, Upstream: protocolWireModel}}
				doc.Providers = []credentials.RouterProvider{decision, chat}
				doc.Links[0].Route = tc.route
				doc.Links[0].Attempts = tc.attempts
			})
			if tc.pin != "" {
				if status, raw := f.Control(t, http.MethodPost, "/api/v3/endpoints/"+protocolRouteID+"/selection", []byte(`{"provider":"`+tc.pin+`"}`)); status != http.StatusOK {
					t.Fatalf("pin mixed start status=%d body=%s", status, raw)
				}
			}
			setSystemOneReply(t, f, http.StatusOK, systemOneAnswers(systemOneNativeWire, true))
			before := len(f.Upstream.Sends())
			status, _, raw := f.systemOneNativeSend(t, systemOneQuestions(systemOneNativeSecret))
			if status != http.StatusBadRequest || systemOneErrorCode(t, raw) != "unsupported_feature" {
				t.Fatalf("%s status=%d body=%s", tc.name, status, raw)
			}
			if got := len(f.Upstream.Sends()); got != before {
				t.Fatalf("%s dispatched %d sends", tc.name, got-before)
			}
			requireNoHistoryRows(t, f)
		})
	}

	t.Run("frozen_model_filters_other_family_tail", func(t *testing.T) {
		// A card whose provider lost the route's public model outside Core is
		// tolerated at load and filtered at admission (the save path would
		// reject it strictly). Editing the private document while Core is
		// stopped is the documented hand-edit flow; the conversation tail then
		// never enters the frozen candidate list, so this is not a mixed-family
		// admission rejection and it receives no send.
		f := systemOneNewCore(t)
		f.Configure(t, func(doc *credentials.RouterDocument) {
			decision := doc.Providers[0]
			other := decision
			other.ID, other.Name = "chat-m2", "Synthetic chat"
			other.Protocol = protocol.OpenAIChat
			other.BaseURL = f.Upstream.URL + "/chat-m2"
			other.Models = []credentials.RouterProviderModel{
				{Model: protocolPublicModel, Upstream: protocolWireModel},
				{Model: "small", Upstream: protocolWireModel},
			}
			doc.Providers = []credentials.RouterProvider{decision, other}
			doc.Models = append(doc.Models, credentials.RouterModel{ID: "small", Name: "Synthetic Small", ContextLimit: 1_000_000, OutputLimit: 384_000})
			doc.Links[0].Route = []routepolicy.Card{{Provider: "decision"}, {Provider: "chat-m2"}}
			doc.Links[0].Attempts = 1
		})
		f.Stop()
		routerPath := filepath.Join(f.StateDir, "router.json")
		doc, err := credentials.ReadRouter(routerPath)
		if err != nil {
			t.Fatal(err)
		}
		for i := range doc.Providers {
			if doc.Providers[i].ID != "chat-m2" {
				continue
			}
			models := make([]credentials.RouterProviderModel, 0, len(doc.Providers[i].Models))
			for _, model := range doc.Providers[i].Models {
				if model.Model != protocolPublicModel {
					models = append(models, model)
				}
			}
			doc.Providers[i].Models = models
		}
		blob, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(routerPath, blob, 0600); err != nil {
			t.Fatal(err)
		}
		f.Restart(t)
		setSystemOneReply(t, f, http.StatusOK, systemOneAnswers(systemOneNativeWire, true))
		status, _, raw := f.systemOneNativeSend(t, systemOneQuestions(systemOneNativeSecret))
		requireClientSuccess(t, status, raw)
		sends := f.Upstream.Sends()
		if len(sends) != 1 || sends[0].URL != "/decision/systemone" {
			t.Fatalf("filtered-model sends=%+v", sends)
		}
	})
}

// TestSystemOneCoreSafety fixes session association, privacy fail-closed
// behavior, cancellation, attempt bounds and the restart/no-replay boundary on
// the real Core. It reads only actual sends, rows and raw bodies.
func TestSystemOneCoreSafety(t *testing.T) {
	t.Run("session_header_optional", func(t *testing.T) {
		f := systemOneNewCore(t)
		setSystemOneReply(t, f, http.StatusOK, systemOneAnswers(systemOneNativeWire, true))
		for i := 0; i < 2; i++ {
			if status, _, raw := f.systemOneNativeSend(t, systemOneQuestions(systemOneNativeSecret)); status != http.StatusOK {
				t.Fatalf("headerless request %d status=%d body=%s", i, status, raw)
			}
		}
		page := obsPage(t, f, 2)
		if page.Items[0].SessionHash == page.Items[1].SessionHash {
			t.Fatalf("headerless requests reused session hash %q", page.Items[0].SessionHash)
		}
		if got := len(f.Upstream.Sends()); got != 2 {
			t.Fatalf("headerless sends=%d want 2", got)
		}

		// A carried alias associates later requests; it is never forwarded to
		// the upstream and state/client markers are not identity.
		header := systemOneNativeHeaders()
		header.Set("X-Session-Id", systemOneNativeSession)
		before := len(f.Upstream.Sends())
		if status, _, raw := f.Do(t, f.DataAddr, http.MethodPost, systemOneNativeEntry, header, systemOneQuestions(systemOneNativeSecret)); status != http.StatusOK {
			t.Fatalf("associated request status=%d body=%s", status, raw)
		}
		send := f.Upstream.Sends()[before]
		for _, name := range []string{"X-Session-Id", "X-Router-Session", "X-Opencode-Session", "X-Session-Affinity"} {
			if len(send.Header.Values(name)) != 0 {
				t.Fatalf("alias %s reached upstream", name)
			}
		}
		page = obsPage(t, f, 3)
		if page.Items[0].SessionHash == page.Items[2].SessionHash {
			t.Fatalf("associated request joined the wrong session: %+v", page.Items[:3])
		}

		// Same alias duplicate (even equal), empty, comma-joined and conflicting
		// aliases are rejected, never degraded into a new headerless nonce.
		for _, tc := range []struct {
			name    string
			headers map[string][]string
		}{
			{"same_alias_duplicate", map[string][]string{"X-Session-Id": {systemOneNativeSession, systemOneNativeSession}}},
			{"same_alias_empty", map[string][]string{"X-Session-Id": {""}}},
			{"comma_joined", map[string][]string{"X-Session-Id": {systemOneNativeSession + ",other"}}},
			{"conflicting_aliases", map[string][]string{"X-Session-Id": {systemOneNativeSession}, "X-Router-Session": {"other"}}},
		} {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				before := len(f.Upstream.Sends())
				header := systemOneNativeHeaders()
				for name, values := range tc.headers {
					header[name] = append([]string(nil), values...)
				}
				status, _, raw := f.Do(t, f.DataAddr, http.MethodPost, systemOneNativeEntry, header, systemOneQuestions(systemOneNativeSecret))
				if status != http.StatusBadRequest {
					t.Fatalf("%s status=%d body=%s", tc.name, status, raw)
				}
				if got := len(f.Upstream.Sends()); got != before {
					t.Fatalf("%s dispatched %d sends", tc.name, got-before)
				}
			})
		}

		// Cross-alias equal values are one valid association.
		header = systemOneNativeHeaders()
		header.Set("X-Session-Id", systemOneNativeSession)
		header.Set("X-Router-Session", systemOneNativeSession)
		before = len(f.Upstream.Sends())
		if status, _, raw := f.Do(t, f.DataAddr, http.MethodPost, systemOneNativeEntry, header, systemOneQuestions(systemOneNativeSecret)); status != http.StatusOK {
			t.Fatalf("cross-alias equal status=%d body=%s", status, raw)
		}
		page = obsPage(t, f, 4)
		if page.Items[0].SessionHash != page.Items[1].SessionHash {
			t.Fatalf("cross-alias equal values did not associate: %+v", page.Items[:2])
		}
		if got := len(f.Upstream.Sends()); got != before+1 {
			t.Fatalf("cross-alias equal sends=%d", got-before)
		}
		// The raw alias and state are not readable on the retained surfaces:
		// only the full-width hash and content-free telemetry remain.
		for _, raw := range []string{string(mustHistoryRaw(t, f)), string(mustControlRaw(t, f, http.MethodGet, "/api/v3/snapshot"))} {
			if strings.Contains(raw, systemOneNativeSession) {
				t.Fatalf("raw decision session reached a control surface: %s", raw)
			}
			if strings.Contains(raw, systemOneNativeSecret) {
				t.Fatalf("decision state reached a control surface: %s", raw)
			}
		}
	})

	t.Run("privacy_off_exempt_and_blocked", func(t *testing.T) {
		f := systemOneNewCore(t)
		protocolEnablePrivacy(t, f, nil)
		setSystemOneReply(t, f, http.StatusOK, systemOneAnswers(systemOneNativeWire, true))

		// The default target is unlisted even though its address is a private
		// loopback literal, so enabled masking blocks before any mapping lease or
		// send. The decision protocol has no masking profile.
		before := len(f.Upstream.Sends())
		status, _, raw := f.systemOneNativeSend(t, systemOneQuestions(systemOneNativeSecret))
		if status != http.StatusBadRequest || systemOneErrorCode(t, raw) != "privacy_blocked" {
			t.Fatalf("enabled non-exempt status=%d body=%s", status, raw)
		}
		if got := len(f.Upstream.Sends()); got != before {
			t.Fatalf("blocked decision dispatched %d sends", got-before)
		}
		protocolSecurityAssertNoSecrets(t, "privacy_blocked body", raw, systemOneNativeSecret)
		// A blocked admitted request keeps one failed/no-dispatch audit row; it
		// must never claim a send.
		blocked := obsPage(t, f, 1).Items[0]
		if blocked.Provider != "decision" || blocked.Status != "failed" ||
			blocked.CommitState != "no" || blocked.DispatchAt != nil || blocked.UpstreamStatus != nil ||
			blocked.ErrorCode == nil || *blocked.ErrorCode != "privacy_blocked" {
			t.Fatalf("blocked decision row=%+v", blocked)
		}
		blockedDetail := protocolLifecycleDetail(t, f, blocked.RequestID)
		if len(blockedDetail.Attempts) != 1 || blockedDetail.Attempts[0].DispatchStarted == nil ||
			*blockedDetail.Attempts[0].DispatchStarted || blockedDetail.Attempts[0].UpstreamStatus != nil {
			t.Fatalf("blocked decision attempts=%+v", blockedDetail.Attempts)
		}
		for _, surface := range []string{"/api/v3/privacy/masking/summary", "/api/v3/privacy/masking/records?limit=50"} {
			if bytes.Contains(mustControlRaw(t, f, http.MethodGet, surface), []byte(systemOneNativeSecret)) {
				t.Fatalf("%s leaked private decision state", surface)
			}
		}
		var summary journal.Summary
		raw = mustControlRaw(t, f, http.MethodGet, "/api/v3/privacy/masking/summary")
		if err := json.Unmarshal(raw, &summary); err != nil || summary.Counts.Masked != 0 {
			t.Fatalf("blocked request produced a mask fact: %v %s", err, raw)
		}

		// An existing qualifying local exemption keeps the raw decision request
		// unchanged; it is not a new masking profile.
		protocolEnablePrivacy(t, f, func(settings *privacy.Settings) {
			settings.UnmaskedProviders = []string{"decision"}
		})
		before = len(f.Upstream.Sends())
		status, _, raw = f.systemOneNativeSend(t, systemOneQuestions(systemOneNativeSecret))
		requireClientSuccess(t, status, raw)
		if got := len(f.Upstream.Sends()); got != before+1 {
			t.Fatalf("exempt sends=%d want 1", got-before)
		}
		send := f.Upstream.Sends()[before]
		if !bytes.Contains(send.Body, []byte(systemOneNativeSecret)) {
			t.Fatalf("exempt raw request was altered: %s", send.Body)
		}
		if bytes.Contains(raw, []byte(`{{`)) || !bytes.Equal(raw, systemOneAnswers(systemOneNativeWire, true)) {
			t.Fatalf("exempt answer bytes changed: %s", raw)
		}
		// The exempt path performs no masking: there is no placeholder, no
		// capture value and no readable payload for this decision request.
		raw = mustControlRaw(t, f, http.MethodGet, "/api/v3/privacy/masking/summary")
		if err := json.Unmarshal(raw, &summary); err != nil || summary.Counts.Masked != 0 || summary.Counts.Restored != 0 {
			t.Fatalf("exempt decision produced masking facts: %v %s", err, raw)
		}
		records := mustControlRaw(t, f, http.MethodGet, "/api/v3/privacy/masking/records?limit=50")
		if bytes.Contains(records, []byte(systemOneNativeSecret)) || bytes.Contains(records, []byte(`"{{`)) {
			t.Fatalf("exempt decision journal exposed content: %s", records)
		}

		// The exemption is address-bound: the listed provider at a public URL
		// must still block, and policy stays enabled.
		f.Configure(t, func(doc *credentials.RouterDocument) {
			doc.Providers[0].BaseURL = "https://decision.example.invalid/v1"
		})
		before = len(f.Upstream.Sends())
		status, _, raw = f.systemOneNativeSend(t, systemOneQuestions(systemOneNativeSecret))
		if status != http.StatusBadRequest || systemOneErrorCode(t, raw) != "privacy_blocked" {
			t.Fatalf("non-literal exempt status=%d body=%s", status, raw)
		}
		if got := len(f.Upstream.Sends()); got != before {
			t.Fatalf("non-literal exempt dispatched %d sends", got-before)
		}
		var doc privacy.PrivacyDocument
		raw = mustControlRaw(t, f, http.MethodGet, "/api/v3/privacy")
		if err := json.Unmarshal(raw, &doc); err != nil || !doc.Settings.Enabled {
			t.Fatalf("privacy policy changed by a blocked request: %v %s", err, raw)
		}
	})

	t.Run("blocked_later_candidate_keeps_earlier_send", func(t *testing.T) {
		f := systemOneNewCore(t)
		f.Configure(t, func(doc *credentials.RouterDocument) {
			provider := doc.Providers[0]
			provider.ID, provider.Name = "local", "Synthetic local"
			provider.BaseURL = f.Upstream.URL + "/local"
			remote := provider
			remote.ID, remote.Name = "remote", "Synthetic remote"
			remote.BaseURL = "https://remote.example.invalid/v1"
			doc.Providers = []credentials.RouterProvider{provider, remote}
			doc.Links[0].Route = []routepolicy.Card{{Provider: "local"}, {Provider: "remote"}}
			doc.Links[0].Attempts = 2
		})
		protocolEnablePrivacy(t, f, func(settings *privacy.Settings) {
			settings.UnmaskedProviders = []string{"local"}
		})
		f.Upstream.SetReply(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/local/systemone" {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":{"message":"synthetic local outage"}}`))
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(systemOneAnswers(systemOneNativeWire, true))
		})
		before := len(f.Upstream.Sends())
		status, _, raw := f.systemOneNativeSend(t, systemOneQuestions(systemOneNativeSecret))
		// The first local send is fallback-eligible; the second target is privacy
		// blocked and terminates the request as 400.
		if status != http.StatusBadRequest || systemOneErrorCode(t, raw) != "privacy_blocked" {
			t.Fatalf("later blocked status=%d body=%s", status, raw)
		}
		if got := len(f.Upstream.Sends()); got != before+1 {
			t.Fatalf("later blocked sends=%d want exactly the local send", got-before)
		}
		got := obsWaitDetail(t, f, 2)
		first, second := got.detail.Attempts[0], got.detail.Attempts[1]
		if first.Provider != "local" || first.Status != "failed" || first.CommitState != "no" ||
			first.UpstreamStatus == nil || *first.UpstreamStatus != http.StatusServiceUnavailable ||
			first.DispatchStarted == nil || !*first.DispatchStarted {
			t.Fatalf("earlier real send was erased: %+v", first)
		}
		if second.Provider != "remote" || second.ErrorCode == nil || *second.ErrorCode != "privacy_blocked" ||
			second.CommitState != "no" || second.DispatchStarted == nil || *second.DispatchStarted ||
			second.UpstreamStatus != nil {
			t.Fatalf("blocked later candidate facts: %+v", second)
		}
		if got.detail.Request.CommitState == "yes" || got.detail.Request.Status == "completed" {
			t.Fatalf("blocked later candidate became a commit: %+v", got.detail.Request)
		}
	})

	t.Run("attempt_boundary", func(t *testing.T) {
		ids := []string{"p1", "p2", "p3", "p4"}
		newRoute := func(t *testing.T, attempts int) *protocolCoreFixture {
			t.Helper()
			f := systemOneNewCore(t)
			f.Configure(t, func(doc *credentials.RouterDocument) {
				base := doc.Providers[0]
				providers := make([]credentials.RouterProvider, 0, len(ids))
				for _, id := range ids {
					provider := base
					provider.ID, provider.Name = id, "Synthetic "+id
					provider.BaseURL = f.Upstream.URL + "/" + id
					providers = append(providers, provider)
				}
				doc.Providers = providers
				doc.Links[0].Route = make([]routepolicy.Card, len(ids))
				for i, id := range ids {
					doc.Links[0].Route[i] = routepolicy.Card{Provider: id}
				}
				doc.Links[0].Attempts = attempts
			})
			return f
		}
		for _, attempts := range []int{1, 2, 3, 4} {
			attempts := attempts
			t.Run(fmt.Sprintf("attempts_%d", attempts), func(t *testing.T) {
				f := newRoute(t, attempts)
				f.Upstream.SetReply(func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusServiceUnavailable)
					_, _ = w.Write([]byte(`{"error":{"message":"synthetic finite class outage"}}`))
				})
				status, _, raw := f.systemOneNativeSend(t, systemOneQuestions(systemOneNativeSecret))
				if status != http.StatusBadGateway {
					t.Fatalf("attempts=%d terminal status=%d body=%s", attempts, status, raw)
				}
				if got := len(f.Upstream.Sends()); got != attempts {
					t.Fatalf("attempts=%d real sends=%d want=%d", attempts, got, attempts)
				}
				got := obsWaitDetail(t, f, attempts)
				if len(got.detail.Attempts) != attempts || got.item.AttemptCount != int64(attempts) ||
					got.item.FailoverState != "failed" || got.item.EffectiveProvider != nil {
					t.Fatalf("attempts=%d projection=%+v rows=%d", attempts, got.item, len(got.detail.Attempts))
				}
				for i := 0; i < attempts; i++ {
					row := got.detail.Attempts[i]
					wantReason := "initial"
					if i > 0 {
						wantReason = "retryable_http"
					}
					if row.Provider != ids[i] || row.Reason != wantReason || row.Status != "failed" ||
						row.CommitState != "no" || row.UpstreamStatus == nil || *row.UpstreamStatus != http.StatusServiceUnavailable ||
						row.DispatchStarted == nil || !*row.DispatchStarted {
						t.Fatalf("attempts=%d row[%d]=%+v", attempts, i, row)
					}
				}
			})
		}

		// A complete ordinary 400/422 advances through the frozen attempt
		// budget; the ordinary 422 keeps the request-rejection client mapping.
		for _, tc := range []struct {
			status     int
			wantStatus int
			wantSends  int
			providers  []string
		}{
			{http.StatusBadRequest, http.StatusBadRequest, 2, []string{"p1", "p2"}},
			{http.StatusUnprocessableEntity, http.StatusBadRequest, 2, []string{"p1", "p2"}},
		} {
			tc := tc
			t.Run(fmt.Sprintf("ordinary_%d", tc.status), func(t *testing.T) {
				f := newRoute(t, 2)
				f.Upstream.SetReply(func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte(`{"error":{"message":"synthetic ordinary rejection"}}`))
				})
				status, _, raw := f.systemOneNativeSend(t, systemOneQuestions(systemOneNativeSecret))
				if status != tc.wantStatus {
					t.Fatalf("ordinary=%d client status=%d want=%d body=%s", tc.status, status, tc.wantStatus, raw)
				}
				if got := len(f.Upstream.Sends()); got != tc.wantSends {
					t.Fatalf("ordinary=%d sends=%d want=%d", tc.status, got, tc.wantSends)
				}
				got := obsWaitDetail(t, f, tc.wantSends)
				if len(got.detail.Attempts) != tc.wantSends || got.item.EffectiveProvider != nil ||
					got.item.AttemptCount != int64(tc.wantSends) {
					t.Fatalf("ordinary=%d facts=%+v attempts=%+v", tc.status, got.item, got.detail.Attempts)
				}
				for i, provider := range tc.providers {
					attempt := got.detail.Attempts[i]
					if attempt.Provider != provider || attempt.UpstreamStatus == nil ||
						*attempt.UpstreamStatus != int64(tc.status) {
						t.Fatalf("ordinary=%d attempt[%d]=%+v", tc.status, i, attempt)
					}
				}
			})
		}
	})

	t.Run("metadata_barrier_no_success_no_replay", func(t *testing.T) {
		// A used failover success whose terminal write fails keeps the session
		// barrier: the accepted reply already reached the client, but the
		// original terminal facts stay frozen pending until the bounded metadata
		// retry commits them exactly once. A same-session follow-up waits out
		// that barrier and is refused; it never becomes success or a replay.
		f := systemOneNewCore(t)
		systemOneConfigureRoute(t, f, 2, "p1", "p2")
		// The deliberate metadata fault ends in the existing safe degraded
		// shutdown; the fixture asserts that diagnostic instead of a clean exit.
		f.expectedStopExit = app.ExitUnavailable
		answer := systemOneAnswers(systemOneNativeWire, true)
		f.Upstream.SetReply(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/p1/systemone" {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":{"message":"synthetic p1 complete outage"}}`))
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(answer)
		})
		header := systemOneNativeHeaders()
		header.Set("X-Session-Id", systemOneNativeSession)
		db, err := sql.Open("sqlite", filepath.Join(f.StateDir, platform.DatabaseName))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_, _ = db.Exec(`DROP TRIGGER IF EXISTS fail_decision_terminal`)
			_, _ = db.Exec(`DROP TRIGGER IF EXISTS count_decision_terminal`)
			_, _ = db.Exec(`DROP TABLE IF EXISTS test_decision_terminal_commits`)
			_ = db.Close()
		})
		db.SetMaxOpenConns(1)
		if _, err := db.Exec(waitBusyTimeoutPragma()); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`CREATE TRIGGER fail_decision_terminal BEFORE UPDATE OF finalization_hash ON request_records BEGIN SELECT RAISE(ABORT,'synthetic'); END`); err != nil {
			t.Fatal(err)
		}
		// Count only successful terminal updates: the BEFORE trigger aborts
		// before the AFTER trigger can run, so one counter step proves the
		// original digest committed exactly once.
		if _, err := db.Exec(`CREATE TABLE test_decision_terminal_commits (n INTEGER NOT NULL)`); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO test_decision_terminal_commits(n) VALUES (0)`); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`CREATE TRIGGER count_decision_terminal AFTER UPDATE OF finalization_hash ON request_records BEGIN UPDATE test_decision_terminal_commits SET n=n+1; END`); err != nil {
			t.Fatal(err)
		}
		before := len(f.Upstream.Sends())
		status, _, raw := f.Do(t, f.DataAddr, http.MethodPost, systemOneNativeEntry, header, systemOneQuestions(systemOneNativeSecret))
		requireClientSuccess(t, status, raw)
		if !bytes.Equal(raw, answer) {
			t.Fatalf("accepted failover reply changed:\n got %s", raw)
		}
		sends := f.Upstream.Sends()
		if len(sends) != before+2 || sends[before].URL != "/p1/systemone" || sends[before+1].URL != "/p2/systemone" {
			t.Fatalf("failover sends=%+v want p1 then p2", sends[before:])
		}
		// Immediately after the reply the terminal write is blocked: the row is
		// not reported completed and no effective target is published.
		page := obsPageLoose(t, f, 1)
		if len(page.Items) == 0 || page.Items[0].Status == "completed" || page.Items[0].CommitState == "yes" || page.Items[0].FinishedAt != nil {
			t.Fatalf("blocked terminal write already reported success: %+v", page.Items)
		}
		// Track the accepted request itself; the retained barrier is installed
		// on the completion worker after the reply is delivered. Wait for that
		// handoff so the follow-up tests the barrier instead of racing it.
		requestID := page.Items[0].RequestID
		obsWaitTelemetryDegraded(t, f)
		detailStatus, pendingRaw := f.Control(t, http.MethodGet, "/api/v3/history/requests/"+requestID, nil)
		if detailStatus != http.StatusOK {
			t.Fatalf("pending decision detail status=%d body=%s", detailStatus, pendingRaw)
		}
		var pending control.HistoryDetail
		if err := json.Unmarshal(pendingRaw, &pending); err != nil {
			t.Fatalf("pending decision detail: %v %s", err, pendingRaw)
		}
		if pending.Request.Status != "inflight" || pending.Request.CommitState == "yes" ||
			pending.Request.FinishedAt != nil || pending.Request.EffectiveProvider != nil ||
			pending.Request.Provider != "p1" || pending.Request.AttemptCount != 2 ||
			pending.Request.FailoverState != "attempting" ||
			pending.Request.ActiveProvider == nil || *pending.Request.ActiveProvider != "p2" {
			t.Fatalf("accepted failover is not frozen pending: %+v", pending.Request)
		}
		if len(pending.Attempts) != 2 {
			t.Fatalf("pending attempt rows=%+v", pending.Attempts)
		}
		if first := pending.Attempts[0]; first.Provider != "p1" || first.Status != "failed" ||
			first.CommitState != "no" || first.UpstreamStatus == nil ||
			*first.UpstreamStatus != http.StatusServiceUnavailable || first.DispatchStarted == nil || !*first.DispatchStarted {
			t.Fatalf("pending first attempt facts=%+v", first)
		}
		if second := pending.Attempts[1]; second.Provider != "p2" || second.Status != "inflight" || second.CommitState == "yes" {
			t.Fatalf("pending accepted attempt facts=%+v", second)
		}
		// The pending surface keeps no raw session, state or accepted reply.
		protocolSecurityAssertNoSecrets(t, "pending decision detail", pendingRaw, systemOneNativeSecret, systemOneNativeSession)
		if bytes.Contains(pendingRaw, []byte(`"answers"`)) || bytes.Contains(pendingRaw, []byte(`"confidence":0.9`)) {
			t.Fatalf("pending decision detail exposed the accepted reply: %s", pendingRaw)
		}
		// The same-session follow-up waits the full absolute admission budget
		// and is refused before any send; the delivered reply cannot become a
		// successful replay or a second attempt.
		before = len(f.Upstream.Sends())
		started := time.Now()
		status, _, raw = f.Do(t, f.DataAddr, http.MethodPost, systemOneNativeEntry, header, systemOneQuestions(systemOneNativeSecret))
		elapsed := time.Since(started)
		if status != http.StatusServiceUnavailable || systemOneErrorCode(t, raw) != "session_finalize_pending" {
			t.Fatalf("pending decision status=%d body=%s", status, raw)
		}
		if elapsed < 4*time.Second {
			t.Fatalf("pending decision did not wait out the bounded barrier: %s", elapsed)
		}
		if bytes.Contains(raw, []byte(`"answers"`)) {
			t.Fatalf("pending decision became success: status=%d body=%s", status, raw)
		}
		protocolSecurityAssertNoSecrets(t, "pending decision refusal", raw, systemOneNativeSecret, systemOneNativeSession)
		if got := len(f.Upstream.Sends()); got != before {
			t.Fatalf("pending decision dispatched %d sends", got-before)
		}
		page = obsPageLoose(t, f, 1)
		if len(page.Items) != 1 || page.Items[0].RequestID != requestID {
			t.Fatalf("pending refusal created metadata: %+v", page.Items)
		}
		if _, err := db.Exec(`DROP TRIGGER fail_decision_terminal`); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(waitBudget(5 * time.Second))
		var repaired control.HistoryDetail
		var repairedRaw []byte
		for {
			detailStatus, repairedRaw = f.Control(t, http.MethodGet, "/api/v3/history/requests/"+requestID, nil)
			if detailStatus == http.StatusOK && json.Unmarshal(repairedRaw, &repaired) == nil && repaired.Request.Status == "completed" {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("decision metadata never retried: status=%d %s", detailStatus, repairedRaw)
			}
			time.Sleep(20 * time.Millisecond)
		}
		// The repair commits the original failover terminal facts, including
		// the used state and the effective second provider.
		if repaired.Request.CommitState != "yes" || repaired.Request.Provider != "p1" ||
			repaired.Request.EffectiveProvider == nil || *repaired.Request.EffectiveProvider != "p2" ||
			repaired.Request.FailoverState != "used" || repaired.Request.AttemptCount != 2 ||
			repaired.Request.FinishedAt == nil {
			t.Fatalf("repaired failover terminal facts: %+v", repaired.Request)
		}
		if len(repaired.Attempts) != 2 {
			t.Fatalf("repaired attempt rows=%+v", repaired.Attempts)
		}
		if first := repaired.Attempts[0]; first.Provider != "p1" || first.Status != "failed" ||
			first.CommitState != "no" || first.FinishedAtMS == nil || first.UpstreamStatus == nil ||
			*first.UpstreamStatus != http.StatusServiceUnavailable || first.DispatchStarted == nil || !*first.DispatchStarted {
			t.Fatalf("repaired first attempt facts=%+v", first)
		}
		if second := repaired.Attempts[1]; second.Provider != "p2" || second.Status != "completed" ||
			second.CommitState != "yes" || second.FinishedAtMS == nil || second.UpstreamStatus == nil ||
			*second.UpstreamStatus != http.StatusOK || second.DispatchStarted == nil || !*second.DispatchStarted {
			t.Fatalf("repaired accepted attempt facts=%+v", second)
		}
		protocolSecurityAssertNoSecrets(t, "repaired decision detail", repairedRaw, systemOneNativeSecret, systemOneNativeSession)
		if bytes.Contains(repairedRaw, []byte(`"answers"`)) || bytes.Contains(repairedRaw, []byte(`"confidence":0.9`)) {
			t.Fatalf("repaired decision detail exposed the accepted reply: %s", repairedRaw)
		}
		var digest sql.NullString
		if err := db.QueryRow(`SELECT finalization_hash FROM request_records WHERE request_id=?`, requestID).Scan(&digest); err != nil {
			t.Fatal(err)
		}
		if !digest.Valid || digest.String == "" {
			t.Fatalf("repaired terminal digest missing: %+v", digest)
		}
		var commits int
		if err := db.QueryRow(`SELECT n FROM test_decision_terminal_commits`).Scan(&commits); err != nil {
			t.Fatal(err)
		}
		if commits != 1 {
			t.Fatalf("terminal digest committed %d times, want exactly once", commits)
		}
		if got := len(f.Upstream.Sends()); got != before {
			t.Fatalf("metadata retry replayed the network: sends=%d", got-before)
		}
	})

	t.Run("pin_applies_only_to_later_turn", func(t *testing.T) {
		// A pin published after admission neither rewrites the frozen target nor
		// the candidate order; the next decision admission starts at the pin.
		f := systemOneNewCore(t)
		f.Configure(t, func(doc *credentials.RouterDocument) {
			first := doc.Providers[0]
			first.ID, first.Name = "first", "Synthetic first"
			first.BaseURL = f.Upstream.URL + "/first"
			second := first
			second.ID, second.Name = "second", "Synthetic second"
			second.BaseURL = f.Upstream.URL + "/second"
			doc.Providers = []credentials.RouterProvider{first, second}
			doc.Links[0].Route = []routepolicy.Card{{Provider: "first"}, {Provider: "second"}}
			doc.Links[0].Attempts = 1
		})
		setSystemOneReply(t, f, http.StatusOK, systemOneAnswers(systemOneNativeWire, true))
		if status, _, raw := f.systemOneNativeSend(t, systemOneQuestions(systemOneNativeSecret)); status != http.StatusOK {
			t.Fatalf("pre-pin status=%d body=%s", status, raw)
		}
		if status, raw := f.Control(t, http.MethodPost, "/api/v3/endpoints/"+protocolRouteID+"/selection", []byte(`{"provider":"second"}`)); status != http.StatusOK {
			t.Fatalf("pin status=%d body=%s", status, raw)
		}
		before := len(f.Upstream.Sends())
		if status, _, raw := f.systemOneNativeSend(t, systemOneQuestions(systemOneNativeSecret)); status != http.StatusOK {
			t.Fatalf("post-pin status=%d body=%s", status, raw)
		}
		sends := f.Upstream.Sends()
		if len(sends) != before+1 || sends[before].URL != "/second/systemone" {
			t.Fatalf("post-pin target=%q want /second/systemone", sends[before].URL)
		}
		detail := protocolLifecycleDetail(t, f, obsPage(t, f, 2).Items[0].RequestID)
		if detail.Request.Provider != "second" || detail.Request.Decision != "new_session" {
			t.Fatalf("post-pin request projection=%+v", detail.Request)
		}
	})

	t.Run("cancel_before_response_and_no_replay", func(t *testing.T) {
		f := systemOneNewCore(t)
		started := make(chan struct{}, 1)
		upstreamDone := make(chan struct{})
		f.Upstream.SetReply(func(_ http.ResponseWriter, r *http.Request) {
			started <- struct{}{}
			<-r.Context().Done()
			close(upstreamDone)
		})
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+f.DataAddr+systemOneNativeEntry, bytes.NewReader(systemOneQuestions(systemOneNativeSecret)))
		if err != nil {
			t.Fatal(err)
		}
		for name, values := range systemOneNativeHeaders() {
			for _, value := range values {
				req.Header.Add(name, value)
			}
		}
		done := make(chan error, 1)
		go func() {
			resp, err := f.Client.Do(req)
			if resp != nil {
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
			}
			done <- err
		}()
		select {
		case <-started:
		case <-time.After(waitBudget(5 * time.Second)):
			t.Fatal("decision request never reached the fake")
		}
		cancel()
		if err := <-done; err == nil {
			t.Fatal("cancelled decision request reported success")
		}
		select {
		case <-upstreamDone:
		case <-time.After(waitBudget(5 * time.Second)):
			t.Fatal("cancellation did not reach the upstream request context")
		}
		if got := len(f.Upstream.Sends()); got != 1 {
			t.Fatalf("cancelled decision sends=%d want 1", got)
		}
		items := protocolLifecycleWaitHistory(t, f, protocolRouteID, 1)
		detail := protocolLifecycleDetail(t, f, items[0].RequestID)
		if items[0].Status == "completed" || items[0].CommitState == "yes" ||
			detail.Attempts[0].Status == "completed" || detail.Attempts[0].DispatchStarted == nil || !*detail.Attempts[0].DispatchStarted {
			t.Fatalf("cancelled decision facts=%+v attempt=%+v", detail.Request, detail.Attempts[0])
		}

		before := len(f.Upstream.Sends())
		setSystemOneReply(t, f, http.StatusOK, systemOneAnswers(systemOneNativeWire, true))
		if status, _, raw := f.systemOneNativeSend(t, systemOneQuestions(systemOneNativeSecret)); status != http.StatusOK {
			t.Fatalf("post-cancel status=%d body=%s", status, raw)
		}
		if got := len(f.Upstream.Sends()); got != before+1 {
			t.Fatalf("post-cancel replay sends=%d", got-before)
		}
	})

	t.Run("restart_metadata_no_replay", func(t *testing.T) {
		f := systemOneNewCore(t)
		setSystemOneReply(t, f, http.StatusOK, systemOneAnswers(systemOneNativeWire, true))
		if status, _, raw := f.systemOneNativeSend(t, systemOneQuestions(systemOneNativeSecret)); status != http.StatusOK {
			t.Fatalf("pre-restart status=%d body=%s", status, raw)
		}
		got := obsWaitDetail(t, f, 1)
		requestID := got.detail.Request.RequestID
		f.Restart(t)
		setSystemOneReply(t, f, http.StatusOK, systemOneAnswers(systemOneNativeWire, true))
		detail := protocolLifecycleDetail(t, f, requestID)
		if detail.Request.Status != "completed" || len(detail.Attempts) != 1 {
			t.Fatalf("restart rewrote terminal metadata: %+v %+v", detail.Request, detail.Attempts)
		}
		if got := len(f.Upstream.Sends()); got != 1 {
			t.Fatalf("restart replayed network: sends=%d want 1", got)
		}
		protocolSecurityAssertNoSecrets(t, "post-restart snapshot", mustControlRaw(t, f, http.MethodGet, "/api/v3/snapshot"), systemOneNativeSecret)
		database, err := os.ReadFile(filepath.Join(f.StateDir, platform.DatabaseName))
		if err != nil {
			t.Fatal(err)
		}
		protocolSecurityAssertNoSecrets(t, "SQLite database", database, systemOneNativeSecret)
		// The structured Core log is joined by Stop; assert both captured
		// streams before this fixture's cleanup joins the Core.
		protocolSecurityAssertNoSecrets(t, "Core stdout", []byte(f.stdout.String()), systemOneNativeSecret)
		protocolSecurityAssertNoSecrets(t, "Core stderr", []byte(f.stderr.String()), systemOneNativeSecret)
	})
}

// TestSystemOneCoreObservation fixes facts that depend on actual answer content:
// zero answers are business output, HTTP 200 error and short write are not,
// unknown/invalid usage is never zero-filled, and a returned model is kept.
func TestSystemOneCoreObservation(t *testing.T) {
	t.Run("zero_answers_and_recovery", func(t *testing.T) {
		f := systemOneNewCore(t)
		setSystemOneReply(t, f, http.StatusOK, systemOneAnswers(systemOneNativeWire, true))
		status, _, raw := f.systemOneNativeSend(t, systemOneQuestions(systemOneNativeSecret))
		requireClientSuccess(t, status, raw)
		got := obsWaitDetail(t, f, 1)
		if got.detail.Request.CommitState != "yes" || got.item.Status != "completed" ||
			got.detail.Attempts[0].TTFTMS == nil || got.detail.Request.TTFTMS == nil {
			t.Fatalf("zero-valued answers had no business facts: %+v", got.detail.Request)
		}
		if got.item.EffectiveProvider == nil || *got.item.EffectiveProvider != "decision" {
			t.Fatalf("delivered decision recovery not recorded: %+v", got.item)
		}
	})

	t.Run("http200_error_no_penalty_no_fallback", func(t *testing.T) {
		f := systemOneNewCore(t)
		f.Configure(t, func(doc *credentials.RouterDocument) {
			provider := doc.Providers[0]
			provider.ID, provider.Name = "first", "Synthetic first"
			provider.BaseURL = f.Upstream.URL + "/first"
			second := provider
			second.ID, second.Name = "second", "Synthetic second"
			second.BaseURL = f.Upstream.URL + "/second"
			doc.Providers = []credentials.RouterProvider{provider, second}
			doc.Links[0].Route = []routepolicy.Card{{Provider: "first"}, {Provider: "second"}}
			doc.Links[0].Attempts = 2
		})
		f.Upstream.SetReply(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/first/systemone" {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"error":{"code":"SYNTHETIC_UPSTREAM_ERROR","message":"synthetic upstream failure"},"answers":{"q":{"type":"noul","noul":1}}}`))
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(systemOneAnswers(systemOneNativeWire, true))
		})
		before := len(f.Upstream.Sends())
		status, _, raw := f.systemOneNativeSend(t, systemOneQuestions(systemOneNativeSecret))
		if status != http.StatusBadGateway || systemOneErrorCode(t, raw) != "upstream_protocol_mismatch" {
			t.Fatalf("HTTP 200 error status=%d body=%s", status, raw)
		}
		protocolSecurityAssertNoSecrets(t, "HTTP 200 error body", raw, systemOneNativeSecret)
		if got := len(f.Upstream.Sends()); got != before+1 {
			t.Fatalf("HTTP 200 error fell back: sends=%d want 1", got-before)
		}
		got := obsWaitDetail(t, f, 1)
		attempt := got.detail.Attempts[0]
		// The Core commits its own local 502 error body, so commit_state is yes;
		// what matters is that the answer itself was never business output, the
		// candidate never recovered and no second target was sent.
		if attempt.Provider != "first" || attempt.Status != "failed" ||
			attempt.UpstreamStatus == nil || *attempt.UpstreamStatus != http.StatusOK ||
			attempt.ErrorCode == nil || *attempt.ErrorCode != "upstream_protocol_mismatch" ||
			attempt.DispatchStarted == nil || !*attempt.DispatchStarted ||
			got.item.Status != "failed" || got.item.EffectiveProvider != nil {
			t.Fatalf("HTTP 200 error attempt facts=%+v item=%+v", attempt, got.item)
		}
		if attempt.TTFTMS != nil || got.detail.Request.TTFTMS != nil {
			t.Fatalf("HTTP 200 error manufactured business timing: %+v", got.detail.Request)
		}
		if got.detail.ResponseModel != nil {
			t.Fatalf("error envelope declared a response model: %+v", got.detail.ResponseModel)
		}
		// A 200 representation failure must not become a cooling or recovery
		// observation the way a finite HTTP rejection would.
		report := obsProviderHealth(t, f, "first")
		for _, observation := range report.Observations {
			if observation.Status != nil || observation.ErrorCode != nil || observation.RetryAt != nil {
				t.Fatalf("HTTP 200 error recorded finite health evidence: %+v", observation)
			}
		}
	})

	t.Run("wrong_media_type_or_stream_body", func(t *testing.T) {
		// A successful status with a non-JSON representation is a local shape
		// failure: it must not be relayed, recovered or retried as SSE/text.
		f := systemOneNewCore(t)
		for _, tc := range []struct {
			name        string
			contentType string
			body        []byte
		}{
			{"plain_text", "text/plain", append(systemOneAnswers(nil, false), []byte("\n")...)},
			{"sse", "text/event-stream", []byte("data: " + string(systemOneAnswers(nil, false)) + "\n\n")},
			{"json_with_bad_answers", "application/json", []byte(`{"answers":{}}`)},
			{"json_duplicate_key", "application/json", []byte(`{"answers":{"q":{"type":"noul","noul":0}},"answers":{"q":{"type":"noul","noul":0}}}`)},
		} {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				before := len(f.Upstream.Sends())
				f.Upstream.SetReply(func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", tc.contentType)
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write(tc.body)
				})
				status, _, raw := f.systemOneNativeSend(t, systemOneQuestions(systemOneNativeSecret))
				if status != http.StatusBadGateway || systemOneErrorCode(t, raw) != "upstream_protocol_mismatch" {
					t.Fatalf("%s status=%d body=%s", tc.name, status, raw)
				}
				if bytes.Contains(raw, []byte(systemOneNativeSecret)) || bytes.Contains(raw, tc.body) {
					t.Fatalf("%s reflected the upstream body: %s", tc.name, raw)
				}
				if got := len(f.Upstream.Sends()); got != before+1 {
					t.Fatalf("%s sends=%d want 1", tc.name, got-before)
				}
				got := obsWaitDetail(t, f, 1)
				if got.detail.ResponseModel != nil || got.item.Status != "failed" || got.item.EffectiveProvider != nil {
					t.Fatalf("%s facts=%+v model=%+v", tc.name, got.item, got.detail.ResponseModel)
				}
			})
		}
	})

	t.Run("transport_failure_no_retry", func(t *testing.T) {
		// A connection failure is not a complete HTTP rejection: it must not
		// become success, a second send, or a fabricated response.
		f := systemOneNewCore(t)
		f.Configure(t, func(doc *credentials.RouterDocument) {
			provider := doc.Providers[0]
			provider.ID, provider.Name = "first", "Synthetic first"
			provider.BaseURL = "http://127.0.0.1:1/first"
			second := provider
			second.ID, second.Name = "second", "Synthetic second"
			second.BaseURL = "http://127.0.0.1:1/second"
			doc.Providers = []credentials.RouterProvider{provider, second}
			doc.Links[0].Route = []routepolicy.Card{{Provider: "first"}, {Provider: "second"}}
			doc.Links[0].Attempts = 2
		})
		status, _, raw := f.systemOneNativeSend(t, systemOneQuestions(systemOneNativeSecret))
		if status != http.StatusBadGateway || systemOneErrorCode(t, raw) != "upstream_connect_failed" {
			t.Fatalf("connect failure status=%d body=%s", status, raw)
		}
		if got := len(f.Upstream.Sends()); got != 0 {
			t.Fatalf("connect failure reached the owned fake: sends=%d", got)
		}
		got := obsWaitDetail(t, f, 1)
		attempt := got.detail.Attempts[0]
		if attempt.Provider != "first" || attempt.Status != "failed" || attempt.UpstreamStatus != nil ||
			attempt.DispatchStarted == nil || !*attempt.DispatchStarted || got.item.EffectiveProvider != nil {
			t.Fatalf("connect failure attempt=%+v item=%+v", attempt, got.item)
		}
	})

	t.Run("redirect_not_followed", func(t *testing.T) {
		f := systemOneNewCore(t)
		const trap = "http://127.0.0.1:1/redirect-trap"
		f.Upstream.SetReply(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", trap)
			w.WriteHeader(http.StatusTemporaryRedirect)
		})
		status, _, raw := f.systemOneNativeSend(t, systemOneQuestions(systemOneNativeSecret))
		if status == http.StatusOK || bytes.Contains(raw, []byte(trap)) {
			t.Fatalf("redirect became success or exposed Location: %d %s", status, raw)
		}
		if got := len(f.Upstream.Sends()); got != 1 {
			t.Fatalf("redirect caused %d upstream sends", got)
		}
		got := obsWaitDetail(t, f, 1)
		attempt := got.detail.Attempts[0]
		if attempt.UpstreamStatus == nil || *attempt.UpstreamStatus != http.StatusTemporaryRedirect ||
			attempt.CommitState == "yes" || got.item.Status == "completed" {
			t.Fatalf("redirect facts=%+v item=%+v", attempt, got.item)
		}
	})

	t.Run("unknown_usage_and_model", func(t *testing.T) {
		f := systemOneNewCore(t)
		setSystemOneReply(t, f, http.StatusOK, systemOneAnswers(nil, false))
		status, _, raw := f.systemOneNativeSend(t, systemOneQuestions(systemOneNativeSecret))
		requireClientSuccess(t, status, raw)
		got := obsWaitDetail(t, f, 1)
		if obsUsageStateValue(got.detail.Request.Usage.State) != "missing" ||
			got.detail.Request.Usage.PromptTokens != nil || got.detail.Request.Usage.OutputTokens != nil {
			t.Fatalf("missing usage was zero-filled: %+v", got.detail.Request.Usage)
		}
		if got.detail.ResponseModel == nil || got.detail.ResponseModel.State != "missing" {
			t.Fatalf("missing model was filled from configuration: %+v", got.detail.ResponseModel)
		}
	})

	t.Run("invalid_usage_and_different_model", func(t *testing.T) {
		f := systemOneNewCore(t)
		invalid := []byte(`{"model":"different-wire","answers":{"q":{"type":"noul","noul":0}},"usage":{"input_tokens":-1,"output_tokens":9223372036854775808}}`)
		setSystemOneReply(t, f, http.StatusOK, invalid)
		status, _, raw := f.systemOneNativeSend(t, systemOneQuestions(systemOneNativeSecret))
		requireClientSuccess(t, status, raw)
		if !bytes.Equal(raw, invalid) {
			t.Fatalf("invalid usage changed the answers body:\n got %s", raw)
		}
		got := obsWaitDetail(t, f, 1)
		if obsUsageStateValue(got.detail.Request.Usage.State) != "invalid" ||
			got.detail.Request.Usage.PromptTokens != nil || got.detail.Request.Usage.OutputTokens != nil {
			t.Fatalf("invalid usage became known: %+v", got.detail.Request.Usage)
		}
		if got.detail.ResponseModel == nil || got.detail.ResponseModel.State != "different" ||
			got.detail.ResponseModel.ReturnedModel != "different-wire" {
			t.Fatalf("returned model was rewritten: %+v", got.detail.ResponseModel)
		}
	})

	t.Run("truncated_upstream_no_success_no_fallback", func(t *testing.T) {
		// The decision relay reads the complete bounded body before any commit,
		// so a truncated upstream body is a local read failure: it must not
		// become success, recovery or a second send. A downstream partial write
		// after commit is covered by the gateway relay unit boundaries.
		f := systemOneNewCore(t)
		f.Configure(t, func(doc *credentials.RouterDocument) {
			provider := doc.Providers[0]
			provider.ID, provider.Name = "first", "Synthetic first"
			provider.BaseURL = f.Upstream.URL + "/first"
			second := provider
			second.ID, second.Name = "second", "Synthetic second"
			second.BaseURL = f.Upstream.URL + "/second"
			doc.Providers = []credentials.RouterProvider{provider, second}
			doc.Links[0].Route = []routepolicy.Card{{Provider: "first"}, {Provider: "second"}}
			doc.Links[0].Attempts = 2
		})
		body := systemOneAnswers(systemOneNativeWire, true)
		f.Upstream.SetReply(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/second/systemone" {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(body)
				return
			}
			hijacker, ok := w.(http.Hijacker)
			if !ok {
				http.Error(w, `{"error":"synthetic hijack unavailable"}`, http.StatusInternalServerError)
				return
			}
			conn, buffer, err := hijacker.Hijack()
			if err != nil {
				return
			}
			_, _ = fmt.Fprintf(buffer, "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n", len(body))
			_, _ = buffer.WriteString(string(body[:len(body)/2]))
			_ = buffer.Flush()
			_ = conn.Close()
		})
		status, _, raw := f.systemOneNativeSend(t, systemOneQuestions(systemOneNativeSecret))
		if status != http.StatusBadGateway || systemOneErrorCode(t, raw) != "upstream_read_failed" {
			t.Fatalf("truncated upstream body status=%d body=%s", status, raw)
		}
		protocolSecurityAssertNoSecrets(t, "truncated upstream body", raw, systemOneNativeSecret)
		if got := len(f.Upstream.Sends()); got != 1 {
			t.Fatalf("truncated upstream body fell back: sends=%d want 1", got)
		}
		items := protocolLifecycleWaitHistory(t, f, protocolRouteID, 1)
		detail := protocolLifecycleDetail(t, f, items[0].RequestID)
		if items[0].Status == "completed" || items[0].CommitState == "yes" || len(detail.Attempts) != 1 ||
			detail.Attempts[0].Status == "completed" || detail.Attempts[0].CommitState != "no" {
			t.Fatalf("truncated upstream body recorded success: %+v %+v", items[0], detail.Attempts)
		}
		if detail.Attempts[0].TTFTMS != nil || items[0].TTFTMS != nil {
			t.Fatalf("truncated upstream body produced semantic timing: %+v", items[0])
		}
	})
}
