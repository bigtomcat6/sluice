package configured

import (
	"strings"
	"testing"

	"sluice/internal/protocol"
)

func TestProtocolRawPaths(t *testing.T) {
	for _, tc := range []struct {
		name string
		uri  string
		want RequestContext
		code string
	}{
		{"models", "/v1/models", RequestContext{Resource: "models"}, ""},
		{"chat", "/v1/chat/completions", RequestContext{Resource: "chat", Protocol: protocol.OpenAIChat}, ""},
		{"responses", "/v1/responses", RequestContext{Resource: string(protocol.OpenAIResponses), Protocol: protocol.OpenAIResponses}, ""},
		{"messages", "/v1/messages", RequestContext{Resource: string(protocol.AnthropicMessages), Protocol: protocol.AnthropicMessages}, ""},
		{"gemini generate", "/v1beta/models/build:generateContent", RequestContext{EndpointID: "build", Resource: string(protocol.Gemini), Protocol: protocol.Gemini}, ""},
		{"gemini stream", "/v1beta/models/build:streamGenerateContent?alt=sse", RequestContext{EndpointID: "build", Resource: string(protocol.Gemini), Protocol: protocol.Gemini, Stream: true}, ""},
		{"ollama", "/api/chat", RequestContext{Resource: string(protocol.Ollama), Protocol: protocol.Ollama}, ""},

		{"chat query", "/v1/chat/completions?x=1", RequestContext{}, "invalid_path"},
		{"chat empty query", "/v1/chat/completions?", RequestContext{}, "invalid_path"},
		{"responses query", "/v1/responses?stream=false", RequestContext{}, "invalid_path"},
		{"messages query", "/v1/messages?key=x", RequestContext{}, "invalid_path"},
		{"ollama query", "/api/chat?stream=true", RequestContext{}, "invalid_path"},
		{"models query", "/v1/models?key=x", RequestContext{}, "invalid_path"},
		{"gemini generate query", "/v1beta/models/build:generateContent?alt=sse", RequestContext{}, "invalid_path"},
		{"gemini stream missing alt", "/v1beta/models/build:streamGenerateContent", RequestContext{}, "invalid_path"},
		{"gemini stream empty query", "/v1beta/models/build:streamGenerateContent?", RequestContext{}, "invalid_path"},
		{"gemini stream extra key", "/v1beta/models/build:streamGenerateContent?alt=sse&x=1", RequestContext{}, "invalid_path"},
		{"gemini stream duplicate alt", "/v1beta/models/build:streamGenerateContent?alt=sse&alt=sse", RequestContext{}, "invalid_path"},
		{"gemini stream case", "/v1beta/models/build:streamGenerateContent?alt=SSE", RequestContext{}, "invalid_path"},
		{"gemini stream order", "/v1beta/models/build:streamGenerateContent?x=1&alt=sse", RequestContext{}, "invalid_path"},

		{"percent alias", "/v1/%63hat/completions", RequestContext{}, "invalid_path"},
		{"dot segment", "/v1/./chat/completions", RequestContext{}, "invalid_path"},
		{"dotdot segment", "/v1/../chat/completions", RequestContext{}, "invalid_path"},
		{"empty segment", "/v1//chat/completions", RequestContext{}, "invalid_path"},
		{"backslash", "/v1\\chat/completions", RequestContext{}, "invalid_path"},
		{"trailing slash", "/v1/chat/completions/", RequestContext{}, "invalid_path"},
		{"non ascii", "/v1/chät/completions", RequestContext{}, "invalid_path"},
		{"fragment", "/v1/chat/completions#x", RequestContext{}, "invalid_path"},

		{"retired alias", "/v1/chat/completion", RequestContext{}, "not_found"},
		{"messages alias", "/messages", RequestContext{}, "not_found"},
		{"responses alias", "/responses", RequestContext{}, "not_found"},
		{"tags", "/api/tags", RequestContext{}, "not_found"},
		{"gemini models alias", "/v1/models/build:generateContent", RequestContext{}, "not_found"},
		{"gemini extra segment", "/v1beta/models/build/generateContent", RequestContext{}, "invalid_path"},
		{"gemini missing method", "/v1beta/models/build", RequestContext{}, "invalid_path"},
		{"gemini extra colon", "/v1beta/models/build:generateContent:extra", RequestContext{}, "invalid_path"},
		{"gemini wrong method", "/v1beta/models/build:generatecontent", RequestContext{}, "invalid_path"},
		{"gemini percent route", "/v1beta/models/%62uild:generateContent", RequestContext{}, "invalid_path"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := DataResource(tc.uri)
			if tc.code != "" {
				if err == nil || err.Error() != tc.code || got != (RequestContext{}) {
					t.Fatalf("uri=%q got=%+v err=%v want=%s", tc.uri, got, err, tc.code)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("uri=%q got=%+v err=%v want=%+v", tc.uri, got, err, tc.want)
			}
		})
	}
}

func TestSystemOneExactEntry(t *testing.T) {
	got, err := DataResource("/v1/systemone")
	want := RequestContext{Resource: "system-one", Protocol: protocol.SystemOne}
	if err != nil || got != want {
		t.Fatalf("exact entry: %+v err=%v want=%+v", got, err, want)
	}
	for _, tc := range []struct{ name, uri, code string }{
		{"hyphen alias", "/v1/system-one", "not_found"},
		{"unversioned alias", "/systemone", "not_found"},
		{"case alias", "/v1/systemOne", "not_found"},
		{"query", "/v1/systemone?x=1", "invalid_path"},
		{"empty query", "/v1/systemone?", "invalid_path"},
		{"encoded alias", "/v1/%73ystemone", "invalid_path"},
		{"trailing slash", "/v1/systemone/", "invalid_path"},
		{"dot segment", "/v1/./systemone", "invalid_path"},
		{"dotdot segment", "/v1/../systemone", "invalid_path"},
		{"double slash", "/v1//systemone", "invalid_path"},
		{"fragment", "/v1/systemone#x", "invalid_path"},
		{"backslash", "/v1\\systemone", "invalid_path"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := DataResource(tc.uri)
			if err == nil || err.Error() != tc.code || got != (RequestContext{}) {
				t.Fatalf("uri=%q got=%+v err=%v want=%s", tc.uri, got, err, tc.code)
			}
		})
	}
}

func TestDecisionExactEntries(t *testing.T) {
	for _, tc := range []struct {
		path string
		id   protocol.ID
	}{
		{"/v1/systemone", protocol.SystemOne},
		{"/v1/decisions", protocol.OpenAIDecisions},
		{"/v1beta/decisions", protocol.GeminiDecisions},
		{"/api/alpha/decisions", protocol.OpenRouterDecisions},
	} {
		got, err := DataResource(tc.path)
		if err != nil || got.Resource != string(tc.id) || got.Protocol != tc.id || got.Stream {
			t.Fatalf("%s: %+v %v", tc.path, got, err)
		}
	}
	for _, uri := range []string{"/v1/Decision", "/v1/decisions/", "/v1beta/Decisions", "/api/alpha/decision", "/api/alpha/decisions?x=1", "/v1/decisions?x=1"} {
		if got, err := DataResource(uri); err == nil || got != (RequestContext{}) {
			t.Fatalf("%s accepted: %+v %v", uri, got, err)
		}
	}
}

func TestProtocolRawPathsGeminiRouteID(t *testing.T) {
	for _, route := range []string{"a", "build-1_x", strings.Repeat("a", 32)} {
		rc, err := DataResource("/v1beta/models/" + route + ":generateContent")
		if err != nil || rc.EndpointID != route || rc.Protocol != protocol.Gemini || rc.Stream {
			t.Fatalf("valid route %q: %+v %v", route, rc, err)
		}
	}
	for _, route := range []string{"", "A", "1build", "build.dot", strings.Repeat("a", 33), "build:extra"} {
		rc, err := DataResource("/v1beta/models/" + route + ":generateContent")
		if err == nil || err.Error() != "invalid_path" || rc != (RequestContext{}) {
			t.Fatalf("invalid route %q: %+v %v", route, rc, err)
		}
	}
}
