package configured

import (
	"strings"

	"sluice/internal/credentials"
	"sluice/internal/protocol"
)

// DataResource only accepts the unmodified origin-form RequestURI, never URL.Path.
func DataResource(rawRequestURI string) (RequestContext, error) {
	bad := func() (RequestContext, error) { return RequestContext{}, failure("invalid_path") }
	path, query, hasQuery := strings.Cut(rawRequestURI, "?")
	if strings.Contains(query, "?") || !strings.HasPrefix(path, "/") || strings.ContainsAny(path, "%\\#") || strings.HasSuffix(path, "/") || strings.Contains(path, "//") {
		return bad()
	}
	for _, b := range []byte(path) {
		if b < 0x21 || b > 0x7e {
			return bad()
		}
	}
	parts := strings.Split(path[1:], "/")
	for _, p := range parts {
		if p == "." || p == ".." {
			return bad()
		}
	}
	switch {
	case path == "/v1/models":
		if hasQuery {
			return bad()
		}
		return RequestContext{Resource: "models"}, nil
	case path == "/v1/chat/completions":
		if hasQuery {
			return bad()
		}
		return RequestContext{Resource: "chat", Protocol: protocol.OpenAIChat}, nil
	case path == "/v1/responses":
		if hasQuery {
			return bad()
		}
		return RequestContext{Resource: string(protocol.OpenAIResponses), Protocol: protocol.OpenAIResponses}, nil
	case path == "/v1/messages":
		if hasQuery {
			return bad()
		}
		return RequestContext{Resource: string(protocol.AnthropicMessages), Protocol: protocol.AnthropicMessages}, nil
	case path == "/api/chat":
		if hasQuery {
			return bad()
		}
		return RequestContext{Resource: string(protocol.Ollama), Protocol: protocol.Ollama}, nil
	case path == "/v1/systemone":
		if hasQuery {
			return bad()
		}
		return RequestContext{Resource: string(protocol.SystemOne), Protocol: protocol.SystemOne}, nil
	case path == "/v1/decisions":
		if hasQuery {
			return bad()
		}
		return RequestContext{Resource: string(protocol.OpenAIDecisions), Protocol: protocol.OpenAIDecisions}, nil
	case path == "/v1beta/decisions":
		if hasQuery {
			return bad()
		}
		return RequestContext{Resource: string(protocol.GeminiDecisions), Protocol: protocol.GeminiDecisions}, nil
	case path == "/api/alpha/decisions":
		if hasQuery {
			return bad()
		}
		return RequestContext{Resource: string(protocol.OpenRouterDecisions), Protocol: protocol.OpenRouterDecisions}, nil
	}
	const geminiPrefix = "/v1beta/models/"
	if strings.HasPrefix(path, geminiPrefix) {
		entry := strings.TrimPrefix(path, geminiPrefix)
		route, method, ok := strings.Cut(entry, ":")
		if !ok || strings.Contains(method, ":") || !credentials.ValidLinkID(route) {
			return bad()
		}
		switch method {
		case "generateContent":
			if hasQuery {
				return bad()
			}
			return RequestContext{EndpointID: route, Resource: string(protocol.Gemini), Protocol: protocol.Gemini}, nil
		case "streamGenerateContent":
			if !hasQuery || query != "alt=sse" {
				return bad()
			}
			return RequestContext{EndpointID: route, Resource: string(protocol.Gemini), Protocol: protocol.Gemini, Stream: true}, nil
		default:
			return bad()
		}
	}
	if hasQuery {
		return bad()
	}
	return RequestContext{}, failure("not_found")
}
