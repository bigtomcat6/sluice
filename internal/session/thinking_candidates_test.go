package session

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"sluice/internal/capacity"
	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/gateway"
	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
	"sluice/internal/store"
	"sluice/internal/upstream"
)

// thinkingRouteInput puts an exact Mistral target that cannot express low first
// and a target with no thinking rule second. Both are the same public model.
func thinkingRouteInput(attempts int) configured.GraphInput {
	limit := configured.Limit{Context: 8192, Output: 4096}
	in := configured.GraphInput{DataAddr: "127.0.0.1:8787", ControlAddr: "127.0.0.1:8788"}
	in.Providers = []configured.ProviderSpec{
		{
			ID: "bad", Name: "bad", API: "openai-compatible", BaseURL: "https://api.mistral.ai/v1",
			Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "BAD_KEY"},
			Models:     map[string]configured.ModelSpec{"m1": {WireModel: "deepseek-v4-1-flash-1017", Limit: limit}},
		},
		{
			ID: "good", Name: "good", API: "openai-compatible", BaseURL: "https://good.example.invalid/v1",
			Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "GOOD_KEY"},
			Models:     map[string]configured.ModelSpec{"m1": {WireModel: "good-one", Limit: limit}},
		},
	}
	in.Endpoints = []configured.EndpointSpec{{
		ID: "route", Default: "bad", Attempts: attempts, Models: []string{"m1"},
		Upstreams: []configured.Upstream{{Provider: "bad", Model: "m1"}, {Provider: "good", Model: "m1"}},
		Thinking:  map[string]string{"m1": "low"},
	}}
	return in
}

func thinkingRouter(t *testing.T, in configured.GraphInput) (*Router, *[]string) {
	t.Helper()
	return thinkingRouterResolve(t, in, func(context.Context, credentials.Ref) (string, error) {
		return "synthetic-key", nil
	})
}

func thinkingRouterResolve(t *testing.T, in configured.GraphInput, resolve func(context.Context, credentials.Ref) (string, error)) (*Router, *[]string) {
	t.Helper()
	// A legacy endpoint still expands its attempt order from Route cards; derive
	// them from the fixture's upstreams so overriding the order stays coherent.
	for i := range in.Endpoints {
		ep := &in.Endpoints[i]
		if len(ep.Route) != 0 {
			continue
		}
		for _, u := range ep.Upstreams {
			ep.Route = append(ep.Route, routepolicy.Card{Provider: u.Provider})
		}
	}
	st, _ := hotStore(t)
	reads := new([]string)
	r, err := NewRouter(RouterDeps{
		Runtime: NewRuntime(capacityView(t, in, strings.Repeat("f", 64))),
		Store:   st,
		Now:     func() time.Time { return hotTime },
		ResolveCredential: func(ctx context.Context, ref credentials.Ref) (string, error) {
			*reads = append(*reads, ref.Env)
			return resolve(ctx, ref)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Settle primary coordination once so the assertion sees only the
	// request's own credential preflight, not the endpoint-level check.
	if err := r.EnsurePrimary(context.Background(), in.Endpoints[0].ID); err != nil {
		t.Fatal(err)
	}
	*reads = nil
	return r, reads
}

func TestLegacyAdmissionSkipsThinkingUnsupportedStart(t *testing.T) {
	for _, attempts := range []int{1, 2} {
		t.Run(string(rune('0'+attempts)), func(t *testing.T) {
			r, reads := thinkingRouter(t, thinkingRouteInput(attempts))
			sel, _, err := r.Begin(context.Background(), "route", strings.Repeat("a", 64), hotRequest(t, "user"), hotTime)
			if err != nil {
				t.Fatal(err)
			}
			defer r.End(sel, hotTime, nil, false)
			if sel.Route.ProviderID != "good" || sel.Route.UpstreamModel != "good-one" {
				t.Fatalf("start=%+v, want good", sel.Route)
			}
			if got := sel.FailoverCandidates(); len(got) != 1 || got[0] != "good" {
				t.Fatalf("candidates=%v, want [good]", got)
			}
			if len(*reads) != 1 || (*reads)[0] != "GOOD_KEY" {
				t.Fatalf("credential reads=%v, want only GOOD_KEY", *reads)
			}
		})
	}
}

func TestLegacyAdmissionKeepsCapableFirstAndDropsLaterRefusal(t *testing.T) {
	in := thinkingRouteInput(2)
	in.Endpoints[0].Default = "good"
	in.Endpoints[0].Upstreams = []configured.Upstream{{Provider: "good", Model: "m1"}, {Provider: "bad", Model: "m1"}}
	r, reads := thinkingRouter(t, in)
	sel, _, err := r.Begin(context.Background(), "route", strings.Repeat("a", 64), hotRequest(t, "user"), hotTime)
	if err != nil {
		t.Fatal(err)
	}
	defer r.End(sel, hotTime, nil, false)
	if sel.Route.ProviderID != "good" {
		t.Fatalf("start=%+v, want good", sel.Route)
	}
	if got := sel.FailoverCandidates(); len(got) != 1 || got[0] != "good" {
		t.Fatalf("candidates=%v, want [good]", got)
	}
	if len(*reads) != 1 || (*reads)[0] != "GOOD_KEY" {
		t.Fatalf("credential reads=%v, want only GOOD_KEY", *reads)
	}
}

func TestLegacyAdmissionAllThinkingUnsupportedIsTypedAndUnsent(t *testing.T) {
	in := thinkingRouteInput(2)
	in.Endpoints[0].Default = "bad"
	in.Endpoints[0].Upstreams = []configured.Upstream{{Provider: "bad", Model: "m1"}}
	r, reads := thinkingRouter(t, in)
	_, _, err := r.Begin(context.Background(), "route", strings.Repeat("a", 64), hotRequest(t, "user"), hotTime)
	var refusal *upstream.ThinkingUnsupportedError
	if !errors.As(err, &refusal) {
		t.Fatalf("err=%T %v, want *upstream.ThinkingUnsupportedError", err, err)
	}
	if refusal.Field != "reasoning_effort" || len(*reads) != 0 {
		t.Fatalf("refusal=%+v reads=%v", refusal, *reads)
	}
}

// TestFixedEntryThinkingUnsupportedIsDirectTypedError pins that a managed fixed
// target never rebinds: the typed refusal is returned before any credential is
// resolved or a row is written.
func TestFixedEntryThinkingUnsupportedIsDirectTypedError(t *testing.T) {
	r, reads := thinkingRouter(t, thinkingRouteInput(2))
	revision := r.runtime.Load().Revision()
	sel, _, err := r.BeginFixedEntry(context.Background(), "route", strings.Repeat("a", 64), hotRequest(t, "user"), hotTime, "bad", "m1", revision)
	var refusal *upstream.ThinkingUnsupportedError
	if !errors.As(err, &refusal) || sel != nil {
		t.Fatalf("sel=%v err=%T %v, want nil and *upstream.ThinkingUnsupportedError", sel, err, err)
	}
	if refusal.Field != "reasoning_effort" || refusal.Target.UpstreamModel != "deepseek-v4-1-flash-1017" {
		t.Fatalf("refusal=%+v", refusal)
	}
	if len(*reads) != 0 {
		t.Fatalf("fixed refusal resolved credentials: %v", *reads)
	}
}

// TestLiveContinuationThinkingUnsupportedNeverRebinds changes the bound
// provider into an exact target that cannot express the configured intent while
// its cache TTL is live. The continuation stays bound and reports the typed
// refusal instead of moving to another frozen candidate.
func TestLiveContinuationThinkingUnsupportedNeverRebinds(t *testing.T) {
	doc := c2Document()
	h := newConfigHarness(t, doc)
	first := h.begin(t, "user")
	h.r.End(first, h.now, nil, false)
	doc.Providers[0].BaseURL = "https://api.mistral.ai/v1"
	doc.Providers[0].Models[0].Upstream = "deepseek-v4-1-flash-1017"
	h.update(t, doc)
	sel, _, err := h.r.Begin(context.Background(), "build", strings.Repeat("a", 64), hotRequest(t, "assistant"), h.now)
	var refusal *upstream.ThinkingUnsupportedError
	if !errors.As(err, &refusal) || sel != nil {
		t.Fatalf("sel=%v err=%T %v, want nil and *upstream.ThinkingUnsupportedError", sel, err, err)
	}
	if refusal.Field != "reasoning_effort" || refusal.Target.UpstreamModel != "deepseek-v4-1-flash-1017" {
		t.Fatalf("refusal=%+v", refusal)
	}
	binding, err := h.st.LoadTurnBinding(context.Background(), strings.Repeat("a", 64), "build")
	if err != nil || binding.ProviderID != "a" || binding.ModelID != "m1" {
		t.Fatalf("continuation changed its durable binding: %+v %v", binding, err)
	}
}

// TestBoundContinuationThinkingRefusalPrecedesCredentialResolution keeps an
// ordinary live continuation on its exact bound target. The effective wire
// thinking check must run before any credential preflight; a missing bound
// credential is not a reason to switch when the target itself is inexpressible.
func TestBoundContinuationThinkingRefusalPrecedesCredentialResolution(t *testing.T) {
	in := thinkingRouteInput(2)
	in.Endpoints[0].Thinking = nil
	failBad := false
	r, readRefs := thinkingRouterResolve(t, in, func(_ context.Context, ref credentials.Ref) (string, error) {
		if failBad && ref.Env == "BAD_KEY" {
			return "", &credentials.Error{Code: credentials.CodeMissing}
		}
		return "synthetic-key", nil
	})
	first, _, err := r.Begin(context.Background(), "route", strings.Repeat("a", 64), hotRequest(t, "user"), hotTime)
	if err != nil {
		t.Fatal(err)
	}
	if first.Route.ProviderID != "bad" {
		t.Fatalf("first turn start = %s, want bad", first.Route.ProviderID)
	}
	r.End(first, hotTime, nil, false)
	*readRefs = nil
	failBad = true
	request := hotRaw(t, `{"model":"router","messages":[{"role":"assistant","content":"x"}],"reasoning_effort":"low"}`)
	sel, _, err := r.Begin(context.Background(), "route", strings.Repeat("a", 64), request, hotTime)
	var refusal *upstream.ThinkingUnsupportedError
	if !errors.As(err, &refusal) || sel != nil {
		t.Fatalf("sel=%v err=%T %v, want nil and *upstream.ThinkingUnsupportedError", sel, err, err)
	}
	if refusal.Field != "reasoning_effort" || refusal.Target.UpstreamModel != "deepseek-v4-1-flash-1017" {
		t.Fatalf("refusal=%+v", refusal)
	}
	if len(*readRefs) != 0 {
		t.Fatalf("bound refusal resolved credentials: %v", *readRefs)
	}
	binding, err := r.store.LoadTurnBinding(context.Background(), strings.Repeat("a", 64), "route")
	if err != nil || binding.ProviderID != "bad" || binding.ModelID != "m1" {
		t.Fatalf("continuation changed its durable binding: %+v %v", binding, err)
	}
}

func thinkingInstanceInput(attempts int) configured.GraphInput {
	limit := configured.Limit{Context: 8192, Output: 4096}
	spec := &configured.InstanceSpec{Limit: limit, Tools: true}
	specModel := func(wire string) configured.ModelSpec {
		return configured.ModelSpec{WireModel: wire, Limit: limit, Spec: spec}
	}
	in := configured.GraphInput{DataAddr: "127.0.0.1:8787", ControlAddr: "127.0.0.1:8788"}
	in.Providers = []configured.ProviderSpec{
		{
			ID: "bad", Name: "bad", API: "openai-compatible", BaseURL: "https://api.mistral.ai/v1",
			Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "BAD_KEY"},
			Models:     map[string]configured.ModelSpec{"m1": specModel("deepseek-v4-1-flash-1017")},
		},
		{
			ID: "good", Name: "good", API: "openai-compatible", BaseURL: "https://good.example.invalid/v1",
			Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "GOOD_KEY"},
			Models:     map[string]configured.ModelSpec{"m1": specModel("good-one")},
		},
	}
	in.Endpoints = []configured.EndpointSpec{{
		ID: "route", SpecMode: routepolicy.SpecModeMin, Attempts: attempts,
		Route:    []routepolicy.Card{{Provider: "bad", Model: "m1"}, {Provider: "good", Model: "m1"}},
		Thinking: map[string]string{"m1": "low"},
	}}
	return in
}

// TestInstanceThinkingRefusalDoesNotMaskExistingLocalTerminal keeps the old
// local error when another candidate was removed for a non-thinking reason. The
// typed refusal is returned only when every candidate refused that way.
func TestInstanceThinkingRefusalDoesNotMaskExistingLocalTerminal(t *testing.T) {
	in := thinkingInstanceInput(1)
	in.Providers[1].Models["m1"] = configured.ModelSpec{
		WireModel: "good-one",
		Limit:     configured.Limit{Context: 8192, Output: 1000},
		Spec:      &configured.InstanceSpec{Limit: configured.Limit{Context: 8192, Output: 1000}, Tools: true},
	}
	r, reads := thinkingRouter(t, in)
	request := hotRaw(t, `{"model":"route","messages":[{"role":"user","content":"x"}],"max_tokens":2000}`)
	_, _, err := r.Begin(context.Background(), "route", strings.Repeat("a", 64), request, hotTime)
	var thinking *upstream.ThinkingUnsupportedError
	if errors.As(err, &thinking) {
		t.Fatalf("mixed local outcome became a thinking refusal: %v", err)
	}
	var failure *gateway.Error
	if !errors.As(err, &failure) || failure.Code != gateway.CodeInvalidRequest || !strings.Contains(failure.SafeReason(), "output limit") {
		t.Fatalf("mixed local outcome = %v, want the existing output-limit terminal", err)
	}
	if len(*reads) != 0 {
		t.Fatalf("mixed local outcome resolved credentials: %v", *reads)
	}
}

// TestAllocationThinkingSkipAdvancesCursorWithoutFacts proves the typed local
// advance consumes one cursor occurrence without an attempt row, binding write
// or health fact, and never exposes a target already blocked for this request.
func TestAllocationThinkingSkipAdvancesCursorWithoutFacts(t *testing.T) {
	h := allocationHarnessFromInput(t, allocationReviewInput())
	hash := strings.Repeat("b8", 32)
	sel, pick := commitPrepared(t, h, h.prepareRequest(t, "outside", hash, "user"))
	// The first durable member is the simple group's provider a.
	if state := stateBinding(t, h, hash, "outside"); len(state.Bindings) != 1 ||
		state.Bindings[0].Member != (store.AllocationMember{Kind: "provider", ID: "a"}) {
		t.Fatalf("initial binding = %+v", state.Bindings)
	}
	sel.allocation.setTargetRefusals(map[string]error{
		"b": &upstream.ThinkingUnsupportedError{Field: "reasoning_effort"},
	})
	key := pick.Path[len(pick.Path)-1]
	next, err := sel.NextAllocation(AllocationAdvance{Key: key, Cause: allocationAdvanceThinking})
	if err != nil {
		t.Fatal(err)
	}
	if got := selectedProvider(t, h.r, capacity.Holder{Session: hash, Route: "outside"}, next); got != "c" {
		t.Fatalf("thinking skip exposed %q, want the compatible later target c", got)
	}
	if rows, err := h.st.ReadAttempts(context.Background(), sel.RequestID); err != nil || len(rows) != 0 {
		t.Fatalf("thinking skip created attempt rows: %+v %v", rows, err)
	}
	if state := stateBinding(t, h, hash, "outside"); len(state.Bindings) != 1 ||
		state.Bindings[0].Member != (store.AllocationMember{Kind: "provider", ID: "a"}) {
		t.Fatalf("thinking skip rewrote the durable binding: %+v", state.Bindings)
	}
}

func TestInstanceAdmissionSkipsThinkingUnsupportedTarget(t *testing.T) {
	for _, attempts := range []int{1, 2} {
		t.Run(string(rune('0'+attempts)), func(t *testing.T) {
			r, reads := thinkingRouter(t, thinkingInstanceInput(attempts))
			sel, _, err := r.Begin(context.Background(), "route", strings.Repeat("a", 64), hotRequest(t, "user"), hotTime)
			if err != nil {
				t.Fatal(err)
			}
			defer r.End(sel, hotTime, nil, false)
			if sel.Route.ProviderID != "good" || sel.Route.UpstreamModel != "good-one" {
				t.Fatalf("start=%+v, want good", sel.Route)
			}
			if got := routeOrder(sel.FailoverTargets()); len(got) != 1 || got[0] != "good/m1" {
				t.Fatalf("targets=%v, want [good/m1]", got)
			}
			if len(*reads) != 1 || (*reads)[0] != "GOOD_KEY" {
				t.Fatalf("credential reads=%v, want only GOOD_KEY", *reads)
			}
		})
	}
}

// TestCrossProtocolBareOnSkipsUnlistedMistralAndSendsNextOnce covers the reviewed
// Mistral boundary end to end: its official address is not the empty-style
// transition exception, so a cross-protocol on-without-level intent with no
// exact model row is refused before any send. The compatible later candidate is
// the only credential resolved and the only frozen candidate left.
func TestCrossProtocolBareOnSkipsUnlistedMistralAndSendsNextOnce(t *testing.T) {
	for _, attempts := range []int{1, 2} {
		t.Run(string(rune('0'+attempts)), func(t *testing.T) {
			in := thinkingRouteInput(attempts)
			in.Endpoints[0].Thinking = nil
			in.Providers[0].Models["m1"] = configured.ModelSpec{
				WireModel: "mistral-large-latest",
				Limit:     configured.Limit{Context: 8192, Output: 4096},
			}
			r, reads := thinkingRouter(t, in)
			request := protocolNativeRequest(t, configured.RequestContext{EndpointID: "route", Protocol: protocol.Gemini},
				`{"contents":[{"role":"user","parts":[{"text":"x"}]}],"generationConfig":{"thinkingConfig":{}}}`)
			sel, _, err := r.Begin(context.Background(), "route", strings.Repeat("a", 64), request, hotTime)
			if err != nil {
				t.Fatal(err)
			}
			defer r.End(sel, hotTime, nil, false)
			if sel.Route.ProviderID != "good" || sel.Route.UpstreamModel != "good-one" {
				t.Fatalf("start=%+v, want the compatible later target", sel.Route)
			}
			if got := sel.FailoverCandidates(); len(got) != 1 || got[0] != "good" {
				t.Fatalf("candidates=%v, want [good]", got)
			}
			if len(*reads) != 1 || (*reads)[0] != "GOOD_KEY" {
				t.Fatalf("credential reads=%v, want only GOOD_KEY", *reads)
			}
		})
	}
}

// TestLiveGeminiContinuationKeepsForcedMistralTarget covers the reviewed live
// continuation: the client's Gemini budget is overridden by the bound route's
// saved high level, so the policy-only preflight must not reinterpret it against
// a synthetic follow route. The exact bound target and intent stay unchanged.
func TestLiveGeminiContinuationKeepsForcedMistralTarget(t *testing.T) {
	in := thinkingRouteInput(2)
	in.Endpoints[0].Thinking = map[string]string{"m1": "high"}
	r, reads := thinkingRouter(t, in)
	hash := strings.Repeat("a", 64)
	if err := r.store.StartTurn(context.Background(), store.TurnStartInput{
		RequestID: strings.Repeat("f", 32),
		Binding: store.TurnBinding{
			SessionHash: hash, EndpointID: "route", ProviderID: "bad", ModelID: "m1",
			CreatedAtMS: hotTime.UnixMilli(), LastActivityAtMS: hotTime.UnixMilli(),
		},
		UpstreamModel:       "deepseek-v4-1-flash-1017",
		ConfigRevision:      r.runtime.Load().Revision(),
		TurnKind:            "new_turn",
		Decision:            "new_session",
		SelectionGeneration: 1,
		StartedAtMS:         hotTime.UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	*reads = nil

	continuation := protocolNativeRequest(t, configured.RequestContext{EndpointID: "route", Protocol: protocol.Gemini},
		`{"contents":[{"role":"user","parts":[{"text":"hello"}]},{"role":"model","parts":[{"text":"reply"}]}],`+
			`"generationConfig":{"thinkingConfig":{"thinkingBudget":4096}}}`)
	if continuation.TurnKind != "continuation" {
		t.Fatalf("fixture turn = %q, want continuation", continuation.TurnKind)
	}
	sel, _, err := r.Begin(context.Background(), "route", hash, continuation, hotTime)
	if err != nil {
		t.Fatal(err)
	}
	defer r.End(sel, hotTime, nil, false)
	if sel.Route.ProviderID != "bad" || sel.Route.UpstreamModel != "deepseek-v4-1-flash-1017" {
		t.Fatalf("continuation route=%+v, want the bound Mistral target", sel.Route)
	}
	if got := sel.FailoverCandidates(); len(got) != 2 || got[0] != "bad" || got[1] != "good" {
		t.Fatalf("candidates=%v, want the frozen [bad good] order", got)
	}
	if len(*reads) != 1 || (*reads)[0] != "BAD_KEY" {
		t.Fatalf("credential reads=%v, want only the bound BAD_KEY", *reads)
	}
}
