package configured

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"sluice/internal/credentials"
)

// TestRelocatedConfigModelLimits relocates the schema-2 config provider/model
// limit assertions to direct compiler injection. A declaration no longer
// carries per-model limits, but the compiler still enforces every boundary.
func TestRelocatedConfigModelLimits(t *testing.T) {
	for _, tc := range []struct {
		name, path string
		edit       func(*GraphInput)
	}{
		{"context zero", `providers.a.models."deepseek/a".limit.context`, func(i *GraphInput) {
			m := i.Providers[0].Models["deepseek/a"]
			m.Limit.Context = 0
			i.Providers[0].Models["deepseek/a"] = m
		}},
		{"context negative", `providers.a.models."deepseek/a".limit.context`, func(i *GraphInput) {
			m := i.Providers[0].Models["deepseek/a"]
			m.Limit.Context = -1
			i.Providers[0].Models["deepseek/a"] = m
		}},
		{"output zero", `providers.a.models."deepseek/a".limit.output`, func(i *GraphInput) {
			m := i.Providers[0].Models["deepseek/a"]
			m.Limit.Output = 0
			i.Providers[0].Models["deepseek/a"] = m
		}},
		{"output negative", `providers.a.models."deepseek/a".limit.output`, func(i *GraphInput) {
			m := i.Providers[0].Models["deepseek/a"]
			m.Limit.Output = -1
			i.Providers[0].Models["deepseek/a"] = m
		}},
		{"output too large", `providers.a.models."deepseek/a".limit.output`, func(i *GraphInput) {
			m := i.Providers[0].Models["deepseek/a"]
			m.Limit.Output = m.Limit.Context + 1
			i.Providers[0].Models["deepseek/a"] = m
		}},
		{"limit missing", `providers.a.models."deepseek/a".limit.context`, func(i *GraphInput) {
			i.Providers[0].Models["deepseek/a"] = ModelSpec{}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := routingFixture()
			tc.edit(&in)
			_, err := CompileGraph(in)
			var ce *Error
			if !errors.As(err, &ce) || ce.Path != tc.path || ce.Reason == "" {
				t.Fatalf("want %s, got %v", tc.path, err)
			}
		})
	}
}

// TestRelocatedConfigReasoningDefaults relocates the schema-2 config
// TestV2ApprovedDefaults assertion and the standard-message-field rejections:
// an unset reasoning field defaults to reasoning_content, while a standard
// chat message field may never be used as the reasoning passthrough name.
func TestRelocatedConfigReasoningDefaults(t *testing.T) {
	in := routingFixture()
	in.Providers[0].ReasoningField = ""
	g := mustGraph(t, in)
	r, err := g.Route("deepseek", "a")
	if err != nil || r.ReasoningField != "reasoning_content" {
		t.Fatal("generic reasoning default differs", r, err)
	}
	for _, name := range []string{"role", "content", "tool_calls", "tool_call_id", "name", "refusal", "function_call", "audio"} {
		t.Run(name, func(t *testing.T) {
			in := routingFixture()
			in.Providers[0].ReasoningField = name
			_, err := CompileGraph(in)
			var ce *Error
			if !errors.As(err, &ce) || ce.Path != "providers.a.reasoning_field" || ce.Reason == "" {
				t.Fatal("standard message field accepted as reasoning field", err)
			}
		})
	}
	// A nonstandard name is fine (routingFixture provider b uses "reasoning").
	if in := routingFixture(); func() bool { _, err := CompileGraph(in); return err == nil }() == false {
		t.Fatal("nonstandard reasoning field rejected")
	}
}

// TestRelocatedConfigBodyJSONBoundary relocates the schema-2 config
// TestHotBodyJSONBoundary provider/model levels. Dates, times and nonfinite
// numbers arriving as raw JSON are rejected at their nested field, and the
// same key under different providers/models stays distinct.
func TestRelocatedConfigBodyJSONBoundary(t *testing.T) {
	for _, level := range []string{"provider", "model"} {
		for _, value := range []string{"nan", "+nan", "-nan", "inf", "+inf", "-inf", "2026-10-07", "12:13:14", "2026-10-07T12:13:14", "2026-10-07T12:13:14Z", "2026-10-07T12:13:14+01:00"} {
			for _, nested := range []bool{false, true} {
				t.Run(level+"/"+value+"/nested="+boolLabel(nested), func(t *testing.T) {
					raw := json.RawMessage(value)
					if nested {
						raw = json.RawMessage(`[{"deep":` + value + `}]`)
					}
					in, path := routingFixture(), "providers.a.body.free"
					if level == "provider" {
						in.Providers[0].Body["free"] = raw
					} else {
						in.Providers[0].Models["deepseek/a"].Body["free"] = raw
						path = `providers.a.models."deepseek/a".body.free`
					}
					_, err := CompileGraph(in)
					var ce *Error
					if !errors.As(err, &ce) || ce.Path != path || ce.Reason == "" {
						t.Fatalf("want %s, got %v", path, err)
					}
				})
			}
		}
	}
}

func boolLabel(v bool) string {
	if v {
		return "true"
	}
	return "false"
}

// TestViewRevisionKeyFreeAndReferenceSensitive relocates the schema-2
// config revision-privacy assertions to the key-free View contract: graph
// revisions are a function of references only (never a resolved key value), a
// changed reference changes the private projection but not the public one, and
// the published View identity is the caller-supplied opaque 64-hex value.
func TestViewRevisionKeyFreeAndReferenceSensitive(t *testing.T) {
	const model = "deepseek-v4.1-flash"
	base := func() GraphInput {
		return GraphInput{DataAddr: "127.0.0.1:8787", ControlAddr: "127.0.0.1:8788", DefaultLimit: Limit{1000000, 384000},
			Providers: []ProviderSpec{{ID: "openrouter", Name: "OpenRouter", API: "openai-compatible", BaseURL: "https://openrouter.ai/api/v1", Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "ACCT_KEY"}, Models: map[string]ModelSpec{model: {WireModel: "deepseek/" + model, Limit: Limit{1048576, 943718}}}}},
			Endpoints: []EndpointSpec{{ID: "main", Model: model}}}
	}
	accounts := func(env string) []AccountMetadata {
		return []AccountMetadata{{ID: "acct", Provider: "openrouter", AuthType: credentials.AuthTypeEnv, Credential: credentials.Ref{Kind: credentials.KindEnv, Env: env}}}
	}
	a, err := CompileView(base(), accounts("ACCT_KEY"), strings.Repeat("a", 64))
	if err != nil {
		t.Fatal(err)
	}
	// Changing only the environment variable value cannot change a revision:
	// the key is never read or hashed during compilation.
	t.Setenv("ACCT_KEY", "first-synthetic-value")
	if _, err := CompileView(base(), accounts("ACCT_KEY"), strings.Repeat("b", 64)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ACCT_KEY", "second-synthetic-value")
	c, err := CompileView(base(), accounts("ACCT_KEY"), strings.Repeat("c", 64))
	if err != nil {
		t.Fatal(err)
	}
	if a.Graph().PrivateRevision() != c.Graph().PrivateRevision() || a.Graph().PublicRevision() != c.Graph().PublicRevision() {
		t.Fatal("resolved key value entered a graph revision")
	}
	d, err := CompileView(base(), accounts("OTHER_KEY"), strings.Repeat("d", 64))
	if err != nil {
		t.Fatal(err)
	}
	if d.Graph().PrivateRevision() == a.Graph().PrivateRevision() || d.Graph().PublicRevision() != a.Graph().PublicRevision() {
		t.Fatal("credential reference privacy")
	}
	if a.Revision() != strings.Repeat("a", 64) || d.Revision() != strings.Repeat("d", 64) {
		t.Fatal("view revision identity is not the caller-supplied opaque value")
	}
}
