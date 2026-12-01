package credentials_test

import (
	"encoding/json"
	"strings"
	"testing"

	"sluice/internal/credentials"
)

func decodeExtDocument(t *testing.T, mutate func(map[string]any)) credentials.RouterDocument {
	t.Helper()
	raw := `{
		"version": 7,
		"models": [{"id":"m","context_limit":100000,"output_limit":10000,"price":{"input":1.5,"output":2,"cache_read":0.1}}],
		"providers": [{"id":"p","preset":"p","protocol":"openai-chat","auth":{"type":"api","key":"k"},"models":[{"model":"m"}],
			"first_token_timeout_exempt": true, "upstream_stream":"whole",
			"billing":{"kind":"metered","price_multiplier":0.5}}],
		"links": [{"id":"r","models":["m"],"model":"m","attempts":1,"route":[{"provider":"p"}],
			"first_token_timeout":{"mode":"custom","seconds":45}}],
		"groups": [{"id":"g","name":"g","kind":"allocation","mode":"weighted","members":[{"provider":"p","weight":3}]}],
		"retired":{"providers":[]},
		"first_token_timeout":{"enabled":true,"seconds":20,"large_request_tokens":150000},
		"failover_patience_seconds": 90,
		"image_fallback":{"mode":"describe","describer":{"provider":"p","model":"m"}},
		"pricing":{"cny_per_usd": 7.1}
	}`
	var doc map[string]any
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatal(err)
	}
	if mutate != nil {
		mutate(doc)
	}
	encoded, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := credentials.ParseRouter(encoded)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	return parsed
}

func rejectExtDocument(t *testing.T, mutate func(map[string]any), wantPath, wantReason string) {
	t.Helper()
	raw := `{"version":7,"models":[{"id":"m","context_limit":1000,"output_limit":100,"price":{"input":1,"output":2}}],"providers":[{"id":"p","preset":"p","protocol":"openai-chat","auth":{"type":"api","key":"k"},"models":[{"model":"m"}],"first_token_timeout_exempt":false,"upstream_stream":"follow","billing":{"kind":"auto"}}],"links":[{"id":"r","models":["m"],"model":"m","attempts":1,"route":[{"provider":"p"}],"first_token_timeout":{"mode":"inherit"}}],"retired":{"providers":[]},"first_token_timeout":{"enabled":false,"seconds":30,"large_request_tokens":200000},"failover_patience_seconds":60,"image_fallback":{"mode":"describe"},"pricing":{"cny_per_usd":7.2}}`
	var doc map[string]any
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatal(err)
	}
	mutate(doc)
	encoded, _ := json.Marshal(doc)
	_, err := credentials.ParseRouter(encoded)
	if err == nil {
		t.Fatal("expected rejection")
	}
	ve, ok := err.(*credentials.RouterValidationError)
	if !ok {
		t.Fatalf("error type %T: %v", err, err)
	}
	if ve.Path != wantPath || ve.Reason != wantReason {
		t.Fatalf("got %s: %s, want %s: %s", ve.Path, ve.Reason, wantPath, wantReason)
	}
	if strings.Contains(err.Error(), "secret") {
		t.Fatal("error carries values")
	}
}

func TestRouterExtensionsRoundTripAndEffective(t *testing.T) {
	doc := decodeExtDocument(t, nil)
	if doc.FirstTokenTimeout == nil || !doc.FirstTokenTimeout.Enabled || doc.FirstTokenTimeout.Seconds != 20 {
		t.Fatalf("first token timeout = %+v", doc.FirstTokenTimeout)
	}
	// An explicit timeout keeps its saved value; only an absent declaration
	// uses the calibrated default.
	if got := doc.EffectiveFirstTokenTimeout(); !got.Enabled || got.Seconds != 20 || got.LargeRequestTokens != 150000 {
		t.Fatalf("explicit timeout rewritten: %+v", got)
	}
	if got := doc.EffectiveFailoverPatienceSeconds(); got != 90 {
		t.Fatalf("patience = %d", got)
	}
	if got := doc.EffectivePricing().CNYPerUSD; got != 7.1 {
		t.Fatalf("pricing = %v", got)
	}
	if got := doc.EffectiveImageFallback(); got.Mode != "describe" || got.Describer == nil {
		t.Fatalf("image fallback = %+v", got)
	}
	provider := doc.Providers[0]
	if !provider.EffectiveFirstTokenTimeoutExempt() || provider.EffectiveUpstreamStream() != "whole" || provider.EffectiveBilling().Kind != "metered" {
		t.Fatalf("provider effective = %+v", provider)
	}
	if got, ok := doc.Models[0].EffectivePrice(); !ok || got.Input != 1.5 || got.CacheWrite != nil {
		t.Fatalf("price = %+v ok=%v", got, ok)
	}
	// An explicit all-zero price is declared; an absent one is not. Task 7
	// must not conflate the two when deciding whether to use catalog pricing.
	if got, ok := (credentials.RouterModel{Price: &credentials.RouterPrice{}}).EffectivePrice(); !ok || got.Input != 0 || got.Output != 0 {
		t.Fatalf("explicit zero price = %+v ok=%v", got, ok)
	}
	if _, ok := (credentials.RouterModel{}).EffectivePrice(); ok {
		t.Fatal("absent price must report no declaration")
	}
	link := doc.Links[0]
	if got := link.EffectiveFirstTokenTimeout(); got.Mode != "custom" || got.Seconds != 45 {
		t.Fatalf("link timeout = %+v", got)
	}
	// Defaults are exposed by the same methods.
	empty := credentials.EmptyRouter()
	if got := empty.EffectiveFirstTokenTimeout(); got.Enabled || got.Seconds != 45 || got.LargeRequestTokens != 200000 {
		t.Fatalf("default timeout = %+v", got)
	}
	explicit := credentials.RouterDocument{FirstTokenTimeout: &credentials.RouterFirstTokenTimeout{Enabled: true, Seconds: 30, LargeRequestTokens: 200000}}
	if got := explicit.EffectiveFirstTokenTimeout(); !got.Enabled || got.Seconds != 30 || got.LargeRequestTokens != 200000 {
		t.Fatalf("explicit 30 s timeout rewritten: %+v", got)
	}
	if got := empty.EffectiveFailoverPatienceSeconds(); got != 60 {
		t.Fatalf("default patience = %d", got)
	}
	// Absent and describe-without-target both resolve to note at runtime;
	// neither persists a new field or mutates the saved document.
	if got := empty.EffectiveImageFallback(); got.Mode != "note" || got.Describer != nil {
		t.Fatalf("default image fallback = %+v", got)
	}
	if got := empty.EffectivePricing().CNYPerUSD; got != 7.2 {
		t.Fatalf("default pricing = %v", got)
	}
	if got := empty.Links; len(got) != 0 {
		t.Fatal("empty router has links")
	}
}

func TestRouterExtensionsFollowNormalization(t *testing.T) {
	doc := decodeExtDocument(t, func(d map[string]any) {
		d["providers"].([]any)[0].(map[string]any)["upstream_stream"] = "follow"
		d["links"].([]any)[0].(map[string]any)["first_token_timeout"] = map[string]any{"mode": "inherit"}
	})
	if doc.Providers[0].UpstreamStream != "" {
		t.Fatalf("follow should normalize away: %q", doc.Providers[0].UpstreamStream)
	}
	if doc.Links[0].FirstTokenTimeout != nil {
		t.Fatalf("inherit should normalize away: %+v", doc.Links[0].FirstTokenTimeout)
	}
}

func TestRouterExtensionsRejections(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(map[string]any)
		path   string
		reason string
	}{
		{"seconds low", func(d map[string]any) { d["first_token_timeout"].(map[string]any)["seconds"] = 4 }, "first_token_timeout.seconds", "must be an integer from 5 through 600"},
		{"large low", func(d map[string]any) { d["first_token_timeout"].(map[string]any)["large_request_tokens"] = 999 }, "first_token_timeout.large_request_tokens", "must be an integer from 1000 through 10000000"},
		{"missing large", func(d map[string]any) { delete(d["first_token_timeout"].(map[string]any), "large_request_tokens") }, "router.first_token_timeout.large_request_tokens", "required field"},
		{"patience high", func(d map[string]any) { d["failover_patience_seconds"] = 241 }, "failover_patience_seconds", "must be an integer from 0 through 240"},
		{"pricing low", func(d map[string]any) { d["pricing"].(map[string]any)["cny_per_usd"] = 0.09 }, "pricing.cny_per_usd", "must be a number from 0.1 through 100"},
		{"image mode", func(d map[string]any) { d["image_fallback"].(map[string]any)["mode"] = "guess" }, "image_fallback.mode", "must be error, note or describe"},
		{"describer on note", func(d map[string]any) {
			d["image_fallback"] = map[string]any{"mode": "note", "describer": map[string]any{"provider": "p", "model": "m"}}
		}, "image_fallback.describer", "only allowed for describe"},
		{"describer provider", func(d map[string]any) {
			d["image_fallback"] = map[string]any{"mode": "describe", "describer": map[string]any{"provider": "missing", "model": "m"}}
		}, "image_fallback.describer.provider", "unknown provider"},
		{"describer model", func(d map[string]any) {
			d["image_fallback"] = map[string]any{"mode": "describe", "describer": map[string]any{"provider": "p", "model": "unknown"}}
		}, "image_fallback.describer.model", "provider does not serve this model"},
		{"stream value", func(d map[string]any) {
			d["providers"].([]any)[0].(map[string]any)["upstream_stream"] = "sometimes"
		}, "providers[0].upstream_stream", "must be follow or whole"},
		{"billing kind", func(d map[string]any) {
			d["providers"].([]any)[0].(map[string]any)["billing"].(map[string]any)["kind"] = "free"
		}, "providers[0].billing.kind", "must be auto, metered or subscription"},
		{"multiplier high", func(d map[string]any) {
			d["providers"].([]any)[0].(map[string]any)["billing"].(map[string]any)["price_multiplier"] = 11
		}, "providers[0].billing.price_multiplier", "must be a number from 0.01 through 10"},
		{"price missing input", func(d map[string]any) {
			delete(d["models"].([]any)[0].(map[string]any)["price"].(map[string]any), "input")
		}, "router.models[0].price.input", "required field"},
		{"price high", func(d map[string]any) {
			d["models"].([]any)[0].(map[string]any)["price"].(map[string]any)["output"] = 10001
		}, "models[0].price.output", "must be a number from 0 through 10000"},
		{"link custom seconds", func(d map[string]any) {
			d["links"].([]any)[0].(map[string]any)["first_token_timeout"] = map[string]any{"mode": "custom"}
		}, "links[0].first_token_timeout.seconds", "must be an integer from 5 through 600"},
		{"link mode", func(d map[string]any) {
			d["links"].([]any)[0].(map[string]any)["first_token_timeout"].(map[string]any)["mode"] = "auto"
		}, "links[0].first_token_timeout.mode", "must be inherit, custom or off"},
		{"weight failover", func(d map[string]any) {
			d["groups"] = []any{map[string]any{"id": "f", "kind": "failover", "members": []any{map[string]any{"provider": "p", "model": "m", "weight": 2}}}}
		}, "groups[0].members[0].weight", "not allowed unless the group mode is weighted"},
		{"weight sequential allocation", func(d map[string]any) {
			d["groups"] = []any{map[string]any{"id": "g", "kind": "allocation", "mode": "sequential", "members": []any{map[string]any{"provider": "p", "weight": 2}}}}
		}, "groups[0].members[0].weight", "not allowed unless the group mode is weighted"},
		{"weight route", func(d map[string]any) {
			d["links"].([]any)[0].(map[string]any)["route"] = []any{map[string]any{"provider": "p", "model": "m", "weight": 2}}
		}, "links[0].route[0].weight", "not allowed here"},
		{"version 5", func(d map[string]any) {
			d["version"] = 5
			delete(d, "failover_patience_seconds")
			delete(d, "image_fallback")
			delete(d, "pricing")
			delete(d["models"].([]any)[0].(map[string]any), "price")
			provider := d["providers"].([]any)[0].(map[string]any)
			delete(provider, "first_token_timeout_exempt")
			delete(provider, "upstream_stream")
			delete(provider, "billing")
			delete(d["links"].([]any)[0].(map[string]any), "first_token_timeout")
			delete(provider, "protocol")
		}, "first_token_timeout", "requires router version 6"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) { rejectExtDocument(t, tc.mutate, tc.path, tc.reason) })
	}
}

func TestBuildRouterCandidatePreservesOrClearsModelPrice(t *testing.T) {
	current := decodeExtDocument(t, nil)
	models := append([]credentials.RouterModel(nil), current.Models...)
	models[0].Price = nil

	// Omission preserves the saved custom price. This is what makes an
	// unrelated save safe.
	next, err := credentials.BuildRouterCandidate(current, models, current.Providers, current.Links, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if next.Models[0].Price == nil || next.Models[0].Price.Input != 1.5 {
		t.Fatalf("omitted price was not preserved: %+v", next.Models[0].Price)
	}

	// Only the explicit clear action removes it.
	next, err = credentials.BuildRouterCandidateExt(current, models, current.Providers, current.Links, nil, nil, nil,
		credentials.RouterCandidateExtras{ClearModelPrices: []string{"m"}})
	if err != nil {
		t.Fatal(err)
	}
	if next.Models[0].Price != nil {
		t.Fatalf("clear price left a declaration: %+v", next.Models[0].Price)
	}
}
