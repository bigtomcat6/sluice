package session

// T5 synthetic fixtures only. They exercise the configured admission/attempt
// boundary and do not claim a real provider, model or System One exchange.

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/gateway"
	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
	"sluice/internal/store"
)

const decisionEndpointDomain = "local-llm-router/v1/decision-endpoint-session"

func decisionIdentityOracle(t *testing.T, secret []byte, endpoint, source, value string) string {
	t.Helper()
	mac := hmac.New(sha256.New, secret)
	for _, part := range []string{decisionEndpointDomain, endpoint, source, value} {
		var size [8]byte
		binary.BigEndian.PutUint64(size[:], uint64(len(part)))
		_, _ = mac.Write(size[:])
		_, _ = mac.Write([]byte(part))
	}
	return hex.EncodeToString(mac.Sum(nil))
}

func TestSystemOneDecisionIdentityIsolation(t *testing.T) {
	secret := testSecret()
	endpoint := "build"

	t.Run("headerless unique nonce", func(t *testing.T) {
		first, err := IdentifyDecisionEndpoint(nil, endpoint, secret)
		if err != nil || len(first) != 64 {
			t.Fatalf("first headerless identity: %q %v", first, err)
		}
		second, err := IdentifyDecisionEndpoint(http.Header{"X-Unrelated": {"value"}}, endpoint, secret)
		if err != nil || len(second) != 64 || first == second {
			t.Fatalf("headerless identities are not request-unique: %q %q %v", first, second, err)
		}
	})

	t.Run("valid header stable and associated", func(t *testing.T) {
		header := http.Header{"X-Session-Id": {"synthetic-decision-session"}}
		got, err := IdentifyDecisionEndpoint(header, endpoint, secret)
		if err != nil || got != decisionIdentityOracle(t, secret, endpoint, "header", "synthetic-decision-session") {
			t.Fatalf("decision header identity: %q %v", got, err)
		}
		again, err := IdentifyDecisionEndpoint(header, endpoint, secret)
		if err != nil || again != got {
			t.Fatalf("valid header was not stable: %q %q %v", got, again, err)
		}
		for _, alias := range sessionAliases {
			for _, spelling := range []string{alias, http.CanonicalHeaderKey(alias), strings.ToUpper(alias)} {
				aliasID, err := IdentifyDecisionEndpoint(http.Header{spelling: {"synthetic-decision-session"}}, endpoint, secret)
				if err != nil || aliasID != got {
					t.Fatalf("alias %q changed decision identity: %v", spelling, err)
				}
			}
		}
	})

	t.Run("cross alias same value accepted", func(t *testing.T) {
		want, err := IdentifyDecisionEndpoint(http.Header{"X-Session-Id": {"same"}}, endpoint, secret)
		if err != nil {
			t.Fatal(err)
		}
		got, err := IdentifyDecisionEndpoint(http.Header{"X-Router-Session": {"same"}, "x-session-affinity": {"same"}}, endpoint, secret)
		if err != nil || got != want {
			t.Fatalf("identical aliases changed decision identity: %v", err)
		}
	})

	t.Run("domain route and source isolation", func(t *testing.T) {
		header := http.Header{"X-Session-Id": {"same"}}
		chat, err := IdentifyEndpoint(header, endpoint, secret)
		if err != nil {
			t.Fatal(err)
		}
		decision, err := IdentifyDecisionEndpoint(header, endpoint, secret)
		if err != nil || decision == chat {
			t.Fatal("decision identity reused the conversation domain")
		}
		otherRoute, err := IdentifyDecisionEndpoint(header, "other", secret)
		if err != nil || otherRoute == decision {
			t.Fatal("decision identity ignored the route")
		}
		headerSource := decisionIdentityOracle(t, secret, endpoint, "header", "same")
		requestSource := decisionIdentityOracle(t, secret, endpoint, "request", "same")
		if headerSource == requestSource || decision != headerSource {
			t.Fatal("decision identity did not label the source")
		}
	})

	t.Run("strict rejection does not fall back to headerless", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			h    http.Header
			code string
		}{
			{"duplicate same alias same value", http.Header{"X-Session-Id": {"same", "same"}}, CodeSessionHeaderConflict},
			{"duplicate same alias different value", http.Header{"X-Session-Id": {"one", "two"}}, CodeSessionHeaderConflict},
			{"cross alias conflict", http.Header{"X-Session-Id": {"one"}, "X-Session-Affinity": {"two"}}, CodeSessionHeaderConflict},
			{"empty value", http.Header{"X-Session-Id": {""}}, CodeSessionInvalid},
			{"zero value slice", http.Header{"X-Session-Id": {}}, CodeSessionInvalid},
			{"zero value and valid alias", http.Header{"X-Session-Id": {}, "X-Session-Affinity": {"valid"}}, CodeSessionInvalid},
			{"comma joined", http.Header{"X-Session-Id": {"a,b"}}, CodeSessionHeaderConflict},
			{"space", http.Header{"X-Session-Id": {"a b"}}, CodeSessionInvalid},
			{"control", http.Header{"X-Session-Id": {"a\x01b"}}, CodeSessionInvalid},
			{"non ascii", http.Header{"X-Session-Id": {"caf\u00e9"}}, CodeSessionInvalid},
			{"too long", http.Header{"X-Session-Id": {strings.Repeat("x", 257)}}, CodeSessionInvalid},
		} {
			t.Run(tc.name, func(t *testing.T) {
				if _, err := IdentifyDecisionEndpoint(tc.h, endpoint, secret); err == nil {
					t.Fatal("invalid header fell back to a headerless decision identity")
				} else {
					assertSessionCode(t, err, tc.code)
				}
			})
		}
	})

	t.Run("required inputs", func(t *testing.T) {
		if _, err := IdentifyDecisionEndpoint(nil, "", secret); err == nil {
			t.Fatal("missing route accepted")
		} else {
			assertSessionCode(t, err, CodeModelRequired)
		}
		if _, err := IdentifyDecisionEndpoint(nil, endpoint, nil); err == nil {
			t.Fatal("missing secret accepted")
		} else {
			assertSessionCode(t, err, CodeSecretInvalid)
		}
	})
}

func systemOneProviderSpec(id, api string, models ...string) configured.ProviderSpec {
	spec := configured.ProviderSpec{
		ID:         id,
		Name:       id,
		API:        api,
		BaseURL:    "https://" + id + ".example.invalid/v1",
		Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "SYS_" + strings.ToUpper(strings.ReplaceAll(id, "-", "_"))},
		Models:     map[string]configured.ModelSpec{},
	}
	for _, model := range models {
		spec.Models[model] = configured.ModelSpec{WireModel: "wire-" + id + "-" + model, Limit: configured.Limit{Context: 1000, Output: 100}}
	}
	return spec
}

func systemOneTestGraphInput(providers []configured.ProviderSpec, endpoints []configured.EndpointSpec, policy routepolicy.Policy) configured.GraphInput {
	return configured.GraphInput{
		DataAddr:     "127.0.0.1:8787",
		ControlAddr:  "127.0.0.1:8788",
		DefaultLimit: configured.Limit{Context: 1000, Output: 100},
		Providers:    providers,
		Endpoints:    endpoints,
		Policy:       policy,
	}
}

func systemOneTestRouter(t *testing.T, in configured.GraphInput) (*Router, *store.Store, *sql.DB) {
	t.Helper()
	g, err := configured.CompileGraph(in)
	if err != nil {
		t.Fatal(err)
	}
	view, err := configured.NewView(g, nil, strings.Repeat("1", 64))
	if err != nil {
		t.Fatal(err)
	}
	st, db := hotStore(t)
	r, err := NewRouter(RouterDeps{
		Runtime: NewRuntime(view),
		Store:   st,
		Now:     func() time.Time { return hotTime },
		ResolveCredential: func(context.Context, credentials.Ref) (string, error) {
			return "synthetic-decision-key", nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return r, st, db
}

func systemOneValidatedRequest(t *testing.T, state string) gateway.ValidatedRequest {
	t.Helper()
	body := `{"model":"build","state":` + state + `,"questions":{"kind":{"type":"noul"}}}`
	request, err := gateway.ValidateNativeRequest(configured.RequestContext{Resource: "system-one", Protocol: protocol.SystemOne}, []byte(body))
	if err != nil {
		t.Fatal(err)
	}
	return request
}

func systemOneTestEndpoint(id string, upstreamProviders []string, route []routepolicy.Card, attempts int) configured.EndpointSpec {
	ep := configured.EndpointSpec{
		ID:       id,
		Model:    "m1",
		Models:   []string{"m1"},
		Limit:    configured.Limit{Context: 1000, Output: 100},
		Route:    route,
		Attempts: attempts,
	}
	for _, provider := range upstreamProviders {
		ep.Upstreams = append(ep.Upstreams, configured.Upstream{Provider: provider, Model: "m1"})
		ep.Providers = append(ep.Providers, provider)
	}
	if len(upstreamProviders) > 0 {
		ep.Default = upstreamProviders[0]
	}
	return ep
}

func countRows(t *testing.T, db *sql.DB, query string) int {
	t.Helper()
	var count int
	if err := db.QueryRow(query).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func TestSystemOneStateAndHeaderDoNotContinue(t *testing.T) {
	r, st, _ := systemOneTestRouter(t, systemOneTestGraphInput(
		[]configured.ProviderSpec{
			systemOneProviderSpec("a", "system-one", "m1"),
			systemOneProviderSpec("b", "system-one", "m1"),
		},
		[]configured.EndpointSpec{
			systemOneTestEndpoint("build", []string{"a", "b"}, []routepolicy.Card{{Provider: "a"}, {Provider: "b"}}, 2),
		},
		routepolicy.Policy{},
	))
	header := http.Header{"X-Router-Session": {"synthetic-stable-decision-session"}}
	hash, err := IdentifyDecisionEndpoint(header, "build", testSecret())
	if err != nil {
		t.Fatal(err)
	}

	first, _, err := r.Begin(context.Background(), "build", hash, systemOneValidatedRequest(t, `{"number":12345678901234567890,"client":"marker","state":"first"}`), hotTime)
	if err != nil {
		t.Fatal(err)
	}
	if first.SessionHMAC != hash || first.ClientProtocol != protocol.SystemOne || first.TurnKind != "new_turn" || first.Route.ProviderID != "a" || first.Decision != "new_session" {
		t.Fatalf("first decision admission: %+v", first)
	}
	r.End(first, hotTime, nil, false)

	if _, err := r.Pin(context.Background(), "build", "b", ""); err != nil {
		t.Fatal(err)
	}
	// The same header with different opaque state is still an independent
	// decision request: the new current primary is the start point, not the old
	// binding or its TTL.
	second, _, err := r.Begin(context.Background(), "build", hash, systemOneValidatedRequest(t, `{"client":"marker","state":"second"}`), hotTime.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if second.SessionHMAC != hash || second.TurnKind != "new_turn" || second.Route.ProviderID != "b" || second.Decision == "turn_continuation" {
		t.Fatalf("second decision admission continued: %+v", second)
	}
	r.End(second, hotTime.Add(time.Minute), nil, false)

	binding, err := st.LoadTurnBinding(context.Background(), hash, "build")
	if err != nil || binding.ProviderID != "b" || binding.ModelID != "m1" {
		t.Fatalf("decision binding: %+v %v", binding, err)
	}
}

func TestSystemOneHeaderlessCapacity(t *testing.T) {
	r, st, db := systemOneTestRouter(t, systemOneTestGraphInput(
		[]configured.ProviderSpec{
			systemOneProviderSpec("a", "system-one", "m1"),
			systemOneProviderSpec("chat", "openai-compatible", "m1"),
		},
		[]configured.EndpointSpec{
			systemOneTestEndpoint("build", []string{"a"}, []routepolicy.Card{{Provider: "a"}}, 1),
			systemOneTestEndpoint("chat", []string{"chat"}, []routepolicy.Card{{Provider: "chat"}}, 1),
		},
		routepolicy.Policy{},
	))
	hash1, err := IdentifyDecisionEndpoint(nil, "build", testSecret())
	if err != nil {
		t.Fatal(err)
	}
	hash2, err := IdentifyDecisionEndpoint(nil, "build", testSecret())
	if err != nil || hash1 == hash2 {
		t.Fatalf("headerless hashes: %q %q %v", hash1, hash2, err)
	}
	for _, hash := range []string{hash1, hash2} {
		sel, _, err := r.Begin(context.Background(), "build", hash, systemOneValidatedRequest(t, `{}`), hotTime)
		if err != nil {
			t.Fatal(err)
		}
		r.End(sel, hotTime, nil, false)
		if _, err := st.LoadTurnBinding(context.Background(), hash, "build"); err != nil {
			t.Fatalf("headerless request did not own a shared binding: %v", err)
		}
	}

	// A held conversation state is ordinary shared capacity. The decision path
	// must reject safely rather than evict it or create a second registry.
	chatHash := strings.Repeat("c", 64)
	chatState, err := r.acquire(turnKey{SessionHMAC: chatHash, EndpointID: "chat"}, hotTime)
	if err != nil {
		t.Fatal(err)
	}
	held := []*turnState{chatState}
	for _, key := range []turnKey{{hash1, "build"}, {hash2, "build"}} {
		state, err := r.acquire(key, hotTime)
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, state)
	}
	for len(r.states) < maxSessionStates {
		state, err := r.acquire(turnKey{SessionHMAC: fmt.Sprintf("%064x", len(r.states)+20_000), EndpointID: "build"}, hotTime)
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, state)
	}
	hash3, err := IdentifyDecisionEndpoint(nil, "build", testSecret())
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = r.Begin(context.Background(), "build", hash3, systemOneValidatedRequest(t, `{}`), hotTime)
	hotCode(t, err, "session_capacity")
	r.mapMu.Lock()
	_, chatPresent := r.states[turnKey{SessionHMAC: chatHash, EndpointID: "chat"}]
	r.mapMu.Unlock()
	if !chatPresent {
		t.Fatal("decision capacity evicted the held conversation state")
	}
	if countRows(t, db, `SELECT COUNT(*) FROM request_records`) != 2 {
		t.Fatal("capacity rejection created request metadata")
	}

	for _, state := range held {
		r.release(state)
	}
	sel3, _, err := r.Begin(context.Background(), "build", hash3, systemOneValidatedRequest(t, `{}`), hotTime)
	if err != nil {
		t.Fatal(err)
	}
	r.End(sel3, hotTime, nil, false)

	// Headerless bindings use the existing 14-day durable retention.
	if _, err := st.RunRetention(context.Background(), hotTime.Add(15*24*time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	for _, hash := range []string{hash1, hash2, hash3} {
		if _, err := st.LoadTurnBinding(context.Background(), hash, "build"); err == nil {
			t.Fatal("headerless binding outlived the shared retention window")
		}
	}
}

func TestSystemOneAttemptFailureReleasesAccounting(t *testing.T) {
	r, _, _ := systemOneTestRouter(t, systemOneTestGraphInput(
		[]configured.ProviderSpec{systemOneProviderSpec("a", "system-one", "m1")},
		[]configured.EndpointSpec{systemOneTestEndpoint("build", []string{"a"}, []routepolicy.Card{{Provider: "a"}}, 1)},
		routepolicy.Policy{},
	))
	hash, err := IdentifyDecisionEndpoint(nil, "build", testSecret())
	if err != nil {
		t.Fatal(err)
	}
	sel, _, err := r.Begin(context.Background(), "build", hash, systemOneValidatedRequest(t, `{}`), hotTime)
	if err != nil {
		t.Fatal(err)
	}
	lease, _, err := r.BeginAttempt(context.Background(), sel, "a")
	if err != nil {
		t.Fatal(err)
	}
	if lease.Stream {
		t.Fatal("decision attempt was not frozen non-streaming")
	}
	lease.End()
	r.End(sel, hotTime, nil, true)
	if got := r.runtime.logicalInflight.Load(); got != 0 {
		t.Fatalf("failed decision request leaked logical inflight: %d", got)
	}
	if got := r.runtime.accountCounter("a").Load(); got != 0 {
		t.Fatalf("failed decision attempt leaked account inflight: %d", got)
	}
	if obs := r.Observations(); len(obs) != 1 || obs[0].Inflight != 0 {
		t.Fatalf("failed decision observation: %+v", obs)
	}
}

func TestSystemOneCancellationReleasesAccounting(t *testing.T) {
	r, _, _ := systemOneTestRouter(t, systemOneTestGraphInput(
		[]configured.ProviderSpec{systemOneProviderSpec("a", "system-one", "m1")},
		[]configured.EndpointSpec{systemOneTestEndpoint("build", []string{"a"}, []routepolicy.Card{{Provider: "a"}}, 1)},
		routepolicy.Policy{},
	))
	hash, err := IdentifyDecisionEndpoint(nil, "build", testSecret())
	if err != nil {
		t.Fatal(err)
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := r.Begin(canceled, "build", hash, systemOneValidatedRequest(t, `{}`), hotTime); err == nil {
		t.Fatal("cancelled admission succeeded")
	}
	if got := r.runtime.logicalInflight.Load(); got != 0 {
		t.Fatalf("cancelled admission leaked logical inflight: %d", got)
	}

	sel, _, err := r.Begin(context.Background(), "build", hash, systemOneValidatedRequest(t, `{}`), hotTime)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.BeginAttempt(canceled, sel, "a"); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled attempt: %v", err)
	}
	r.End(sel, hotTime, nil, true)
	if got := r.runtime.logicalInflight.Load(); got != 0 {
		t.Fatalf("cancelled decision leaked logical inflight: %d", got)
	}
	if got := r.runtime.accountCounter("a").Load(); got != 0 {
		t.Fatalf("cancelled decision attempt leaked account inflight: %d", got)
	}
}

func TestSystemOneMixedFamilyAdmission(t *testing.T) {
	decisionA := systemOneProviderSpec("dec-a", "system-one", "m1")
	decisionB := systemOneProviderSpec("dec-b", "system-one", "m1")
	chat := systemOneProviderSpec("chat-c", "openai-compatible", "m1")
	chatOnlyOtherModel := systemOneProviderSpec("chat-m2", "openai-compatible", "m2")

	checkRejected := func(t *testing.T, in configured.GraphInput, hash string) {
		t.Helper()
		r, _, db := systemOneTestRouter(t, in)
		_, _, err := r.Begin(context.Background(), "build", hash, systemOneValidatedRequest(t, `{}`), hotTime)
		if err == nil {
			t.Fatal("mixed-family frozen plan was admitted")
		}
		var gatewayErr *gateway.Error
		if !errors.As(err, &gatewayErr) || gatewayErr.Code != gateway.CodeUnsupportedFeature {
			t.Fatalf("mixed-family admission error: %v", err)
		}
		if countRows(t, db, `SELECT COUNT(*) FROM request_records`) != 0 || countRows(t, db, `SELECT COUNT(*) FROM request_attempts`) != 0 {
			t.Fatal("mixed-family rejection wrote admission or attempt metadata")
		}
		if got := r.runtime.logicalInflight.Load(); got != 0 {
			t.Fatalf("mixed-family rejection registered inflight work: %d", got)
		}
	}

	t.Run("tail after N one", func(t *testing.T) {
		checkRejected(t, systemOneTestGraphInput(
			[]configured.ProviderSpec{decisionA, chat},
			[]configured.EndpointSpec{systemOneTestEndpoint("build", []string{"dec-a", "chat-c"}, []routepolicy.Card{{Provider: "dec-a"}, {Provider: "chat-c"}}, 1)},
			routepolicy.Policy{},
		), strings.Repeat("a", 64))
	})

	t.Run("tail after N two", func(t *testing.T) {
		checkRejected(t, systemOneTestGraphInput(
			[]configured.ProviderSpec{decisionA, decisionB, chat},
			[]configured.EndpointSpec{systemOneTestEndpoint("build", []string{"dec-a", "dec-b", "chat-c"}, []routepolicy.Card{{Provider: "dec-a"}, {Provider: "dec-b"}, {Provider: "chat-c"}}, 2)},
			routepolicy.Policy{},
		), strings.Repeat("b", 64))
	})

	t.Run("pinned start", func(t *testing.T) {
		in := systemOneTestGraphInput(
			[]configured.ProviderSpec{decisionA, decisionB, chat},
			[]configured.EndpointSpec{systemOneTestEndpoint("build", []string{"dec-a", "dec-b", "chat-c"}, []routepolicy.Card{{Provider: "dec-a"}, {Provider: "dec-b"}}, 2)},
			routepolicy.Policy{},
		)
		r, _, db := systemOneTestRouter(t, in)
		if _, err := r.Pin(context.Background(), "build", "chat-c", ""); err != nil {
			t.Fatal(err)
		}
		hash := strings.Repeat("d", 64)
		_, _, err := r.Begin(context.Background(), "build", hash, systemOneValidatedRequest(t, `{}`), hotTime)
		var gatewayErr *gateway.Error
		if err == nil || !errors.As(err, &gatewayErr) || gatewayErr.Code != gateway.CodeUnsupportedFeature {
			t.Fatalf("pinned mixed-family admission: %v", err)
		}
		if countRows(t, db, `SELECT COUNT(*) FROM request_records`) != 0 {
			t.Fatal("pinned mixed-family rejection wrote request metadata")
		}
	})

	t.Run("group candidate", func(t *testing.T) {
		checkRejected(t, systemOneTestGraphInput(
			[]configured.ProviderSpec{decisionA, chat},
			[]configured.EndpointSpec{systemOneTestEndpoint("build", []string{"dec-a", "chat-c"}, []routepolicy.Card{{Provider: "dec-a"}, {Group: "tail"}}, 1)},
			routepolicy.Policy{Groups: []routepolicy.Group{{ID: "tail", Name: "tail", Kind: routepolicy.KindFailover, Members: []routepolicy.Card{{Provider: "chat-c"}}}}},
		), strings.Repeat("e", 64))
	})

	t.Run("frozen public model filters the tail", func(t *testing.T) {
		r, _, db := systemOneTestRouter(t, systemOneTestGraphInput(
			[]configured.ProviderSpec{decisionA, chatOnlyOtherModel},
			[]configured.EndpointSpec{systemOneTestEndpoint("build", []string{"dec-a"}, []routepolicy.Card{{Provider: "dec-a"}, {Provider: "chat-m2"}}, 1)},
			routepolicy.Policy{},
		))
		hash := strings.Repeat("f", 64)
		sel, _, err := r.Begin(context.Background(), "build", hash, systemOneValidatedRequest(t, `{}`), hotTime)
		if err != nil {
			t.Fatalf("model-incompatible tail was not filtered: %v", err)
		}
		if got := sel.FailoverCandidates(); len(got) != 1 || got[0] != "dec-a" {
			t.Fatalf("frozen candidates: %v", got)
		}
		r.End(sel, hotTime, nil, false)
		if countRows(t, db, `SELECT COUNT(*) FROM request_records`) != 1 {
			t.Fatal("model-filtered decision admission did not persist exactly one request")
		}
	})

	t.Run("unlisted provider is not scanned", func(t *testing.T) {
		r, _, _ := systemOneTestRouter(t, systemOneTestGraphInput(
			[]configured.ProviderSpec{decisionA, chat},
			[]configured.EndpointSpec{systemOneTestEndpoint("build", []string{"dec-a"}, []routepolicy.Card{{Provider: "dec-a"}}, 1)},
			routepolicy.Policy{},
		))
		hash := strings.Repeat("9", 64)
		sel, _, err := r.Begin(context.Background(), "build", hash, systemOneValidatedRequest(t, `{}`), hotTime)
		if err != nil {
			t.Fatalf("admission scanned an unlisted provider: %v", err)
		}
		if got := sel.FailoverCandidates(); len(got) != 1 || got[0] != "dec-a" {
			t.Fatalf("frozen candidates: %v", got)
		}
		r.End(sel, hotTime, nil, false)
	})

	t.Run("conversation source rejects decision candidate", func(t *testing.T) {
		r, _, db := systemOneTestRouter(t, systemOneTestGraphInput(
			[]configured.ProviderSpec{systemOneProviderSpec("chat-a", "openai-compatible", "m1"), decisionA},
			[]configured.EndpointSpec{systemOneTestEndpoint("build", []string{"chat-a", "dec-a"}, []routepolicy.Card{{Provider: "chat-a"}, {Provider: "dec-a"}}, 1)},
			routepolicy.Policy{},
		))
		_, _, err := r.Begin(context.Background(), "build", strings.Repeat("8", 64), hotRequest(t, "user"), hotTime)
		var gatewayErr *gateway.Error
		if err == nil || !errors.As(err, &gatewayErr) || gatewayErr.Code != gateway.CodeUnsupportedFeature {
			t.Fatalf("conversation-to-decision admission: %v", err)
		}
		if countRows(t, db, `SELECT COUNT(*) FROM request_records`) != 0 {
			t.Fatal("conversation-to-decision rejection wrote request metadata")
		}
	})
}

func TestAdmissionFamiliesUseCredentialFallbackStart(t *testing.T) {
	doc := c2Document()
	doc.Providers[0].Protocol = protocol.SystemOne
	doc.Links[0].Route = []routepolicy.Card{{Provider: "b"}}
	doc.Links[0].Body = nil
	h := newConfigHarness(t, doc)
	if _, err := h.r.Pin(context.Background(), "build", "a", ""); err != nil {
		t.Fatal(err)
	}
	hash := strings.Repeat("a", 64)
	stamp := h.now.UnixMilli()
	if err := h.st.StartTurn(context.Background(), store.TurnStartInput{RequestID: strings.Repeat("f", 32), Binding: store.TurnBinding{SessionHash: hash, EndpointID: "build", ProviderID: "b", ModelID: "m1", CreatedAtMS: stamp, LastActivityAtMS: stamp}, UpstreamModel: "b-one", ConfigRevision: h.r.runtime.Load().Revision(), TurnKind: "new_turn", Decision: "new_session", SelectionGeneration: 1, StartedAtMS: stamp}); err != nil {
		t.Fatal(err)
	}
	h.r.resolve = func(_ context.Context, ref credentials.Ref) (string, error) {
		if ref.ProviderID == "b" {
			return "", &credentials.Error{Code: credentials.CodeMissing}
		}
		return "fake-a", nil
	}
	_, _, err := h.r.Begin(context.Background(), "build", hash, hotRequest(t, "assistant"), h.now)
	var gatewayErr *gateway.Error
	if !errors.As(err, &gatewayErr) || gatewayErr.Code != gateway.CodeUnsupportedFeature {
		t.Fatalf("credential fallback start bypassed family check: %v", err)
	}
	if countRows(t, h.db, `SELECT COUNT(*) FROM request_records`) != 1 || countRows(t, h.db, `SELECT COUNT(*) FROM request_attempts`) != 0 {
		t.Fatal("rejected final start persisted admission/attempt metadata")
	}
}

func TestHotNeverInsertsUnlistedOrModelFilteredProvider(t *testing.T) {
	for _, mode := range []string{"unlisted", "model-filtered"} {
		t.Run(mode, func(t *testing.T) {
			model := "m1"
			plan := []string{"a", "b"}
			if mode == "model-filtered" {
				model = "m2"
				plan = append(plan, "hot")
			}
			in := systemOneTestGraphInput(
				[]configured.ProviderSpec{systemOneProviderSpec("a", "openai-compatible", "m1"), systemOneProviderSpec("b", "openai-compatible", "m1"), systemOneProviderSpec("hot", "system-one", model)},
				[]configured.EndpointSpec{systemOneTestEndpoint("build", []string{"a", "b"}, nil, 1)}, routepolicy.Policy{})
			in.Schema4 = true
			graph := hotGraph(t, in)
			route, err := graph.Route("build", "a")
			if err != nil {
				t.Fatal(err)
			}
			frozen := freezeAttempts(hotRequest(t, "user"), route, plan, 1, graph, "hot", 0, nil)
			if !reflectDeepEqual(frozen.candidates, []string{"a", "b"}) || frozen.hot != "" {
				t.Fatalf("hot inserted a foreign candidate: %v hot=%q", frozen.candidates, frozen.hot)
			}
			if err := validateAdmissionFamilies(protocol.OpenAIChat, graph, route, frozen); err != nil {
				t.Fatalf("family admission scanned outside the frozen plan: %v", err)
			}
		})
	}
}
