package session

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/gateway"
	"sluice/internal/protocol"
	"sluice/internal/requestbudget"
	"sluice/internal/routepolicy"
	"sluice/internal/store"
)

// legacyCapabilityInput is a legacy (non-instance) endpoint with two providers
// for one public model. The explicit specs make each provider's resolved tool
// capability independent, which is the only thing these tests vary.
func legacyCapabilityInput(toolsA, toolsB bool) configured.GraphInput {
	in := configured.GraphInput{DataAddr: "127.0.0.1:8787", ControlAddr: "127.0.0.1:8788"}
	add := func(id string, tools bool) {
		in.Providers = append(in.Providers, configured.ProviderSpec{ID: id, Name: id, CacheTTLSeconds: 300, API: "openai-compatible",
			BaseURL: "https://" + id + ".example.invalid/v1", Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "LEGACY_" + strings.ToUpper(id)},
			Models: map[string]configured.ModelSpec{"deepseek": {WireModel: "deepseek", Limit: configured.Limit{Context: 8192, Output: 4096},
				Spec: &configured.InstanceSpec{Limit: configured.Limit{Context: 8192, Output: 4096}, Tools: tools}}}})
	}
	add("a", toolsA)
	add("b", toolsB)
	in.Endpoints = []configured.EndpointSpec{{ID: "deepseek", Default: "a", Models: []string{"deepseek"}, Model: "deepseek", Attempts: 2,
		Upstreams: []configured.Upstream{{Provider: "a", Model: "deepseek"}, {Provider: "b", Model: "deepseek"}},
		Route:     []routepolicy.Card{{Provider: "a"}, {Provider: "b"}}}}
	return in
}

func TestLegacyImagesRejectWithoutMediaFallback(t *testing.T) {
	in := legacyCapabilityInput(true, true)
	second := in.Providers[1].Models["deepseek"]
	second.Spec.Images = true
	second.ImageSetting = explicitImageSetting(true)
	in.Providers[1].Models["deepseek"] = second
	request := hotRaw(t, `{"model":"router","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://media.example.test/a.png"}}]}]}`)
	r := hotNew(t, NewRuntime(capacityView(t, in, strings.Repeat("f", 64))), hotStoreReturn(t))
	_, _, err := r.Begin(context.Background(), "deepseek", strings.Repeat("a", 64), request, hotTime)
	var ge *gateway.Error
	if !errors.As(err, &ge) || ge.Code != gateway.CodeUnsupportedContent {
		t.Fatalf("image request rebound to capable fallback: %v", err)
	}
	// A legacy, non-strict source inspector may still inspect images when
	// deciding tool requirements. Strict instance media now admits user image
	// input; it is the per-candidate capability gate that still rejects this
	// legacy image target.
	route, _ := r.runtime.Load().Graph().Route("deepseek", "b")
	tools, images, err := gateway.CandidateSourceCapabilities(request, route)
	if err != nil || tools || !images {
		t.Fatalf("source requirements tools=%v images=%v err=%v", tools, images, err)
	}
	if err := gateway.AuditInstanceBody(protocol.OpenAIChat, request.Body); err != nil {
		t.Fatalf("strict instance image audit rejected a user image: %v", err)
	}
}

func legacyToolRequest(t *testing.T, continuation bool) gateway.ValidatedRequest {
	t.Helper()
	role := "user"
	if continuation {
		role = "assistant"
	}
	return hotRaw(t, `{"model":"router","messages":[{"role":"`+role+`","content":"x"}],"tools":[{"type":"function","function":{"name":"x","parameters":{"type":"object"}}}]}`)
}

func hotStoreReturn(t *testing.T) *store.Store {
	t.Helper()
	st, _ := hotStore(t)
	return st
}

func legacyProviders(sel *RequestSelection) []string {
	return sel.FailoverCandidates()
}

func TestLegacyToolsSkipIncapableCandidates(t *testing.T) {
	r := hotNew(t, NewRuntime(capacityView(t, legacyCapabilityInput(false, true), strings.Repeat("f", 64))), hotStoreReturn(t))
	sel, _, err := r.Begin(context.Background(), "deepseek", strings.Repeat("a", 64), legacyToolRequest(t, false), hotTime)
	if err != nil {
		t.Fatal(err)
	}
	defer r.End(sel, hotTime, nil, false)
	if sel.Route.ProviderID != "b" {
		t.Fatalf("incapable start point was used: %+v", sel.Route)
	}
	if got := legacyProviders(sel); len(got) != 1 || got[0] != "b" {
		t.Fatalf("incapable candidate stayed frozen: %v", got)
	}
}

func TestLegacyToolsFilterKeepsCapableCandidates(t *testing.T) {
	r := hotNew(t, NewRuntime(capacityView(t, legacyCapabilityInput(true, false), strings.Repeat("f", 64))), hotStoreReturn(t))
	sel, _, err := r.Begin(context.Background(), "deepseek", strings.Repeat("a", 64), legacyToolRequest(t, false), hotTime)
	if err != nil {
		t.Fatal(err)
	}
	defer r.End(sel, hotTime, nil, false)
	if sel.Route.ProviderID != "a" {
		t.Fatalf("capable start point changed: %+v", sel.Route)
	}
	if got := legacyProviders(sel); len(got) != 1 || got[0] != "a" {
		t.Fatalf("incapable fallback stayed frozen: %v", got)
	}
}

func TestLegacyToolsAllIncapableIsUnsupported(t *testing.T) {
	r := hotNew(t, NewRuntime(capacityView(t, legacyCapabilityInput(false, false), strings.Repeat("f", 64))), hotStoreReturn(t))
	_, _, err := r.Begin(context.Background(), "deepseek", strings.Repeat("a", 64), legacyToolRequest(t, false), hotTime)
	var ge *gateway.Error
	if !errors.As(err, &ge) || ge.Code != gateway.CodeUnsupportedFeature {
		t.Fatalf("err=%v", err)
	}
	// A request without tool content keeps the ordinary path.
	sel, _, err := r.Begin(context.Background(), "deepseek", strings.Repeat("a", 64), hotRequest(t, "user"), hotTime)
	if err != nil {
		t.Fatal(err)
	}
	defer r.End(sel, hotTime, nil, false)
	if sel.Route.ProviderID != "a" {
		t.Fatalf("plain request changed: %+v", sel.Route)
	}
}

// legacyGeminiInput is a legacy endpoint whose start point is Gemini. Gemini
// declares image support, but its wire shape cannot carry an image URL, so the
// declaration alone is not a complete media compatibility check.
func legacyGeminiInput(tools bool) configured.GraphInput {
	in := legacyCapabilityInput(tools, true)
	in.Providers[0].API = "gemini"
	in.Providers[0].BaseURL = "https://a.example.invalid/v1beta"
	a := in.Providers[0].Models["deepseek"]
	a.Spec.Images = true
	a.ImageSetting = explicitImageSetting(true)
	in.Providers[0].Models["deepseek"] = a
	b := in.Providers[1].Models["deepseek"]
	b.Spec.Images = true
	b.ImageSetting = explicitImageSetting(true)
	in.Providers[1].Models["deepseek"] = b
	return in
}

func legacyImageToolRequest(t *testing.T, imageURL string) gateway.ValidatedRequest {
	t.Helper()
	return hotRaw(t, `{"model":"router","messages":[{"role":"user","content":[`+
		`{"type":"text","text":"x"},`+
		`{"type":"image_url","image_url":{"url":"`+imageURL+`"}}]}],`+
		`"tools":[{"type":"function","function":{"name":"x","parameters":{"type":"object"}}}],"parallel_tool_calls":false}`)
}

// The original start point is validated against the actual target protocol
// before a tool-incapable candidate may be replaced. A Gemini URL image cannot
// be represented and must be rejected locally instead of succeeding on the
// later Chat candidate. A representable inline image keeps the tool rebind.
func TestLegacyMediaValidationPrecedesToolRebinding(t *testing.T) {
	urlImage := "https://media.example.test/a.png"
	inlineImage := "data:image/png;base64," + mediaAttemptPNG("legacy-tool-rebind")

	for _, tc := range []struct {
		name    string
		image   string
		tools   bool
		wantErr bool
	}{
		{"url image rejected when start lacks tools", urlImage, false, true},
		{"url image rejected when start supports tools", urlImage, true, true},
		{"inline image still rebinds for tools", inlineImage, false, false},
		{"inline image still validates final Gemini tool parameters", inlineImage, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, db := hotStore(t)
			r := hotNew(t, NewRuntime(capacityView(t, legacyGeminiInput(tc.tools), strings.Repeat("f", 64))), st)
			sel, _, err := r.Begin(context.Background(), "deepseek", strings.Repeat("a", 64), legacyImageToolRequest(t, tc.image), hotTime)
			var attempts int
			if e := db.QueryRow(`SELECT count(*) FROM request_attempts`).Scan(&attempts); e != nil {
				t.Fatal(e)
			}
			if tc.wantErr {
				var ge *gateway.Error
				if !errors.As(err, &ge) || ge.Code != gateway.CodeUnsupportedFeature {
					t.Fatalf("unsupported Gemini request was not rejected locally: %v", err)
				}
				if sel != nil {
					t.Fatalf("rejected request returned a selection: %+v", sel)
				}
				if attempts != 0 {
					t.Fatalf("rejected request persisted %d attempts", attempts)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer r.End(sel, hotTime, nil, false)
			if sel.Route.ProviderID != "b" {
				t.Fatalf("representable media did not rebind to the tool-capable target: %+v", sel.Route)
			}
			if got := legacyProviders(sel); len(got) != 1 || got[0] != "b" {
				t.Fatalf("frozen candidates=%v", got)
			}
			var body map[string]json.RawMessage
			if err := json.Unmarshal(sel.Body, &body); err != nil {
				t.Fatal(err)
			}
			if string(body["parallel_tool_calls"]) != "false" || !strings.Contains(string(sel.Body), tc.image) {
				t.Fatal("tool rebind lost the final tool parameter or inline image")
			}
			if attempts != 0 {
				t.Fatalf("admission persisted %d attempts before any send", attempts)
			}
		})
	}

	t.Run("text-only tools still rebind", func(t *testing.T) {
		r := hotNew(t, NewRuntime(capacityView(t, legacyGeminiInput(false), strings.Repeat("f", 64))), hotStoreReturn(t))
		sel, _, err := r.Begin(context.Background(), "deepseek", strings.Repeat("a", 64), legacyToolRequest(t, false), hotTime)
		if err != nil {
			t.Fatal(err)
		}
		defer r.End(sel, hotTime, nil, false)
		if sel.Route.ProviderID != "b" {
			t.Fatalf("text-only tool request did not rebind: %+v", sel.Route)
		}
	})
}

func TestLegacyCapabilityPreflightBudgetStopsToolRebinding(t *testing.T) {
	in := legacyGeminiInput(false)
	request := legacyImageToolRequest(t, "data:image/png;base64,"+mediaAttemptPNG(strings.Repeat("x", 32<<10)))
	// The start point's assembled body fits, but its media projection does not.
	// Rebinding straight to Chat would fit, so a skip would incorrectly succeed.
	bound := requestbudget.AssemblyBound(int64(len(request.Body)), 0)
	request.Limits = requestbudget.Limits{Budget: requestbudget.NewBudget(bound)}
	request.Limits.Hold = request.Limits.NewHold()
	defer request.Limits.Hold.Release()
	st, db := hotStore(t)
	r := hotNew(t, NewRuntime(capacityView(t, in, strings.Repeat("f", 64))), st)
	sel, _, err := r.Begin(context.Background(), "deepseek", strings.Repeat("a", 64), request, hotTime)
	var ge *gateway.Error
	if sel != nil || !errors.As(err, &ge) || ge.Code != gateway.CodeBudgetUnavailable {
		t.Fatalf("expected terminal preflight budget refusal, got selection=%v err=%v", sel != nil, err)
	}
	if held := request.Limits.Budget.Held(); held != bound {
		t.Fatalf("assembled source reserved %d bytes, want %d", held, bound)
	}
	var attempts int
	if err := db.QueryRow(`SELECT count(*) FROM request_attempts`).Scan(&attempts); err != nil || attempts != 0 {
		t.Fatalf("refused preflight persisted %d attempts: %v", attempts, err)
	}
}

func TestLegacyContinuationDoesNotRebindForTools(t *testing.T) {
	r := hotNew(t, NewRuntime(capacityView(t, legacyCapabilityInput(true, true), strings.Repeat("f", 64))), hotStoreReturn(t))
	first, _, err := r.Begin(context.Background(), "deepseek", strings.Repeat("a", 64), hotRequest(t, "user"), hotTime)
	if err != nil {
		t.Fatal(err)
	}
	if first.Route.ProviderID != "a" {
		t.Fatalf("first turn: %+v", first.Route)
	}
	r.End(first, hotTime, nil, false)

	// The bound provider loses tool support. The continuation must stop rather
	// than silently moving the session to the capable provider b.
	view := capacityView(t, legacyCapabilityInput(false, true), strings.Repeat("e", 64))
	r.runtime.DecisionRW.Lock()
	r.runtime.publishCandidateLocked(view)
	r.runtime.DecisionRW.Unlock()

	_, _, err = r.Begin(context.Background(), "deepseek", strings.Repeat("a", 64), legacyToolRequest(t, true), hotTime)
	var ge *gateway.Error
	if !errors.As(err, &ge) || ge.Code != gateway.CodeUnsupportedFeature {
		t.Fatalf("continuation rebind: err=%v", err)
	}
}
