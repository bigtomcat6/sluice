package catalog

import (
	"testing"

	"sluice/internal/configured"
)

// TestCatalogFrozenProviders pins the frozen provider catalog against design
// B §3.1 and the 2026-11-04 gateway evidence: exact IDs, display names, base
// URLs, wire models, per-template declared limits, thinking wire styles, the
// OpenCode Go session header, the common default reasoning field, and the
// unverified markers. It also proves Builtins returns an independent deep copy
// so callers cannot mutate the frozen constants.
func TestCatalogFrozenProviders(t *testing.T) {
	// Evidence: docs/superpowers/specs/2026-10-12-provider-accounts-design.md §3.1
	// and the inline live-evidence comments in catalog.go.
	want := []struct {
		id, name, base, wire, style string
		context, output             int64
		verified                    bool
	}{
		{"opencode-go", "OpenCode Go", "https://opencode.ai/zen/go/v1", "deepseek-v4.1-flash", "", 1_000_000, 384_000, true},
		{"commandcode", "Command Code", "https://api.commandcode.ai/provider/v1", "deepseek/deepseek-v4.1-flash", "", 1_000_000, 393_216, true},
		{"deepseek", "DeepSeek", "https://api.deepseek.com", "deepseek-flash", "", 1_000_000, 384_000, true},
		{"openrouter", "OpenRouter", "https://openrouter.ai/api/v1", "deepseek/deepseek-v4.1-flash", "", 1_048_576, 943_718, false},
		{"bigmodel", "智谱 BigModel", "https://open.bigmodel.cn/api/coding/paas/v4", "deepseek-v4.1-flash", "", 1_000_000, 128_000, true},
		{"zai", "Z.ai", "https://api.z.ai/api/paas/v4", "deepseek-v4.1-flash", "", 1_000_000, 128_000, false},
		{"amd-radeon-cloud", "AMD Radeon Cloud", "https://developer.amd.com.cn/radeon/api/v1", "DeepSeek-V4-Flash", "chat_template_kwargs", 1_000_000, 384_000, true},
		{"zro", "Zro", "https://zro.moonmath.ai/v1", "deepseek-v4.1-flash", "", 1_000_000, 65_536, false},
		{"ratecloud", "Rate Cloud", "https://llm.rate-cloud.com/v1", "deepseek-v4.1-flash", "", 1_000_000, 65_536, false},
		{"openscale", "OpenScale", "https://api.openscale.so/v1", "deepseek/deepseek-v4.1-flash", "", 1_048_568, 384_000, false},
		{"openkodo", "OpenKodo", "https://api.openkodo.dev/v1", "deepseek-v4.1-flash-1017", "", 1_000_000, 65_536, false},
	}

	got := Builtins()
	if len(got) != len(want) {
		t.Fatalf("Builtins() returned %d templates, want %d", len(got), len(want))
	}
	for i, w := range want {
		g := got[i]
		if g.ID != w.id {
			t.Errorf("template[%d].ID = %q, want %q", i, g.ID, w.id)
		}
		if g.Name != w.name {
			t.Errorf("%s.Name = %q, want %q", g.ID, g.Name, w.name)
		}
		if g.BaseURL != w.base {
			t.Errorf("%s.BaseURL = %q, want %q", g.ID, g.BaseURL, w.base)
		}
		if g.WireModel != w.wire {
			t.Errorf("%s.WireModel = %q, want %q", g.ID, g.WireModel, w.wire)
		}
		if g.ThinkingStyle != w.style {
			t.Errorf("%s.ThinkingStyle = %q, want %q", g.ID, g.ThinkingStyle, w.style)
		}
		if g.Limit != (configured.Limit{Context: w.context, Output: w.output}) {
			t.Errorf("%s.Limit = %+v, want context=%d output=%d", g.ID, g.Limit, w.context, w.output)
		}
		if g.Verified != w.verified {
			t.Errorf("%s.Verified = %v, want %v", g.ID, g.Verified, w.verified)
		}
		if g.ReasoningField != "reasoning_content" {
			t.Errorf("%s.ReasoningField = %q, want common default reasoning_content", g.ID, g.ReasoningField)
		}
		if len(g.Body) != 0 {
			t.Errorf("%s.Body = %v, want no production body parameters", g.ID, g.Body)
		}
		if w.id == "opencode-go" {
			if len(g.Headers) != 1 || g.Headers["x-opencode-session"] != "{session}" {
				t.Errorf("opencode-go.Headers = %v, want exactly x-opencode-session={session}", g.Headers)
			}
		} else if w.id == "openscale" {
			if len(g.Headers) != 1 || g.Headers["X-Wait-For-Slot"] != "false" {
				t.Errorf("openscale.Headers = %v, want exactly X-Wait-For-Slot=false", g.Headers)
			}
		} else if len(g.Headers) != 0 {
			t.Errorf("%s.Headers = %v, want none", g.ID, g.Headers)
		}
	}

	// The declared default limit is the minimum across the frozen catalog. It
	// must not depend on any test override that removes templates.
	if min := minBuiltinLimit(); min != (configured.Limit{Context: 1_000_000, Output: 65_536}) {
		t.Errorf("declared default limit = %+v, want 1000000/65536", min)
	}

	// Mutating a returned slice, header map and scalar must not leak into the
	// frozen constants seen by the next caller.
	mutated := Builtins()
	mutated[0].Name = "mutated"
	mutated[0].Headers["x-opencode-session"] = "mutated"
	mutated[0].Limit.Context = 1
	mutated[0].Verified = false
	fresh := Builtins()
	if fresh[0].Name != "OpenCode Go" || fresh[0].Headers["x-opencode-session"] != "{session}" ||
		fresh[0].Limit != (configured.Limit{Context: 1_000_000, Output: 384_000}) || !fresh[0].Verified {
		t.Fatalf("Builtins() constants were mutated through a returned copy: %+v", fresh[0])
	}

	// The OpenScale static header is also a per-call copy.
	openscale := Builtins()
	for i := range openscale {
		if openscale[i].ID == "openscale" {
			openscale[i].Headers["X-Wait-For-Slot"] = "true"
		}
	}
	for _, tpl := range Builtins() {
		if tpl.ID == "openscale" && tpl.Headers["X-Wait-For-Slot"] != "false" {
			t.Fatalf("openscale header was mutated through a returned copy: %v", tpl.Headers)
		}
	}
}

// minBuiltinLimit is the declared default upper bound across the frozen catalog.
func minBuiltinLimit() configured.Limit {
	out := configured.Limit{}
	for i, tpl := range Builtins() {
		if i == 0 {
			out = tpl.Limit
			continue
		}
		if tpl.Limit.Context < out.Context {
			out.Context = tpl.Limit.Context
		}
		if tpl.Limit.Output < out.Output {
			out.Output = tpl.Limit.Output
		}
	}
	return out
}
