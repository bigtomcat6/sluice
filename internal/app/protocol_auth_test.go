package app

import (
	"net/http"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/protocol"
)

func TestProtocolDataCredentialCarriers(t *testing.T) {
	chat := configured.RequestContext{Resource: "chat", Protocol: protocol.OpenAIChat}
	models := configured.RequestContext{Resource: "models"}
	messages := configured.RequestContext{Resource: string(protocol.AnthropicMessages), Protocol: protocol.AnthropicMessages}
	gemini := configured.RequestContext{Resource: string(protocol.Gemini), Protocol: protocol.Gemini}
	responses := configured.RequestContext{Resource: string(protocol.OpenAIResponses), Protocol: protocol.OpenAIResponses}
	ollama := configured.RequestContext{Resource: string(protocol.Ollama), Protocol: protocol.Ollama}

	for _, tc := range []struct {
		name    string
		rc      configured.RequestContext
		headers map[string][]string
		token   string
		ok      bool
	}{
		{"bearer chat", chat, map[string][]string{"Authorization": {"Bearer data-token"}}, "data-token", true},
		{"bearer models", models, map[string][]string{"Authorization": {"Bearer data-token"}}, "data-token", true},
		{"bearer messages", messages, map[string][]string{"Authorization": {"Bearer data-token"}}, "data-token", true},
		{"bearer gemini", gemini, map[string][]string{"Authorization": {"Bearer data-token"}}, "data-token", true},
		{"bearer lowercase", chat, map[string][]string{"authorization": {"Bearer data-token"}}, "data-token", true},
		{"bearer duplicate case", chat, map[string][]string{"Authorization": {"Bearer data-token"}, "authorization": {"Bearer data-token"}}, "", false},
		{"bearer duplicate values", chat, map[string][]string{"Authorization": {"Bearer data-token", "Bearer data-token"}}, "", false},
		{"bearer empty", chat, map[string][]string{"Authorization": {""}}, "", false},
		{"bearer empty slice", chat, map[string][]string{"Authorization": {}}, "", false},
		{"bearer comma", chat, map[string][]string{"Authorization": {"Bearer data,token"}}, "", false},
		{"bearer control", chat, map[string][]string{"Authorization": {"Bearer data\x01token"}}, "", false},
		{"bearer non ascii", chat, map[string][]string{"Authorization": {"Bearer data\u00a0token"}}, "", false},
		{"bearer blank token", chat, map[string][]string{"Authorization": {"Bearer  "}}, "", false},
		{"messages native key", messages, map[string][]string{"x-api-key": {"msg-token"}}, "msg-token", true},
		{"messages native key case", messages, map[string][]string{"X-Api-Key": {"msg-token"}}, "msg-token", true},
		{"gemini native key", gemini, map[string][]string{"x-goog-api-key": {"gem-token"}}, "gem-token", true},
		{"gemini native key case", gemini, map[string][]string{"X-Goog-Api-Key": {"gem-token"}}, "gem-token", true},
		{"messages wrong native", messages, map[string][]string{"x-goog-api-key": {"gem-token"}}, "", false},
		{"gemini wrong native", gemini, map[string][]string{"x-api-key": {"msg-token"}}, "", false},
		{"chat native key", chat, map[string][]string{"x-api-key": {"msg-token"}}, "", false},
		{"responses native key", responses, map[string][]string{"x-goog-api-key": {"gem-token"}}, "", false},
		{"ollama native key", ollama, map[string][]string{"x-api-key": {"msg-token"}}, "", false},
		{"models native no fallback", models, map[string][]string{"Authorization": {"Bearer data-token"}, "x-api-key": {"msg-token"}}, "", false},
		{"native plus bearer", messages, map[string][]string{"Authorization": {"Bearer data-token"}, "x-api-key": {"msg-token"}}, "", false},
		{"both native", messages, map[string][]string{"x-api-key": {"msg-token"}, "x-goog-api-key": {"gem-token"}}, "", false},
		{"duplicate native case", messages, map[string][]string{"x-api-key": {"msg-token"}, "X-Api-Key": {"msg-token"}}, "", false},
		{"duplicate native empty", messages, map[string][]string{"x-api-key": {}, "X-Api-Key": {"msg-token"}}, "", false},
		{"duplicate native values", messages, map[string][]string{"x-api-key": {"msg-token", "msg-token"}}, "", false},
		{"native empty slice", messages, map[string][]string{"x-api-key": {}}, "", false},
		{"native empty value", messages, map[string][]string{"x-api-key": {""}}, "", false},
		{"native comma", gemini, map[string][]string{"x-goog-api-key": {"gem,token"}}, "", false},
		{"native plus empty bearer", messages, map[string][]string{"Authorization": {}, "x-api-key": {"msg-token"}}, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := http.Header{}
			for key, values := range tc.headers {
				h[key] = append([]string(nil), values...)
			}
			token, ok := dataCredential(h, tc.rc)
			if token != tc.token || ok != tc.ok {
				t.Fatalf("got=%q,%v want=%q,%v", token, ok, tc.token, tc.ok)
			}
		})
	}
}

// TestProtocolRequestHeadersSystemOneCapabilities keeps the decision profile
// explicit about the two wire capabilities it cannot represent: danger-zone
// headers and compressed bodies. Identity encoding is not compression and is
// left to the JSON boundary like any other body.
func TestProtocolRequestHeadersSystemOneCapabilities(t *testing.T) {
	for _, tc := range []struct {
		name    string
		headers map[string][]string
		status  int
		code    string
	}{
		{"plain", nil, 0, ""},
		{"unrelated header", map[string][]string{"X-Trace": {"synthetic"}}, 0, ""},
		{"danger images", map[string][]string{"TypeSafe-Danger-Zone-Images": {"true"}}, http.StatusBadRequest, "unsupported_feature"},
		{"danger long context lower", map[string][]string{"typesafe-danger-zone-long-context": {"true"}}, http.StatusBadRequest, "unsupported_feature"},
		{"danger zone other value", map[string][]string{"TYPESAFE-DANGER-ZONE-IMAGES": {"false"}}, http.StatusBadRequest, "unsupported_feature"},
		{"content encoding gzip", map[string][]string{"Content-Encoding": {"gzip"}}, http.StatusBadRequest, "unsupported_feature"},
		{"content encoding br", map[string][]string{"content-encoding": {"Br"}}, http.StatusBadRequest, "unsupported_feature"},
		{"content encoding identity", map[string][]string{"Content-Encoding": {"identity"}}, 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			header := http.Header{}
			for name, values := range tc.headers {
				header[name] = append([]string(nil), values...)
			}
			status, code, _ := protocolRequestHeaders(&http.Request{Header: header}, protocol.SystemOne)
			if status != tc.status || code != tc.code {
				t.Fatalf("status=%d code=%q want status=%d code=%q", status, code, tc.status, tc.code)
			}
		})
	}
}

// TestDataTokenAbsentClassification pins the message-only distinction between
// "nothing was sent" and "something wrong was sent". It does not change
// dataCredential acceptance: every case below is rejected either way.
func TestDataTokenAbsentClassification(t *testing.T) {
	for _, tc := range []struct {
		name    string
		headers map[string][]string
		absent  bool
	}{
		{"no headers", nil, true},
		{"bearer token", map[string][]string{"Authorization": {"Bearer data-token"}}, false},
		{"bare bearer", map[string][]string{"Authorization": {"Bearer"}}, true},
		{"empty bearer wire value", map[string][]string{"Authorization": {"Bearer "}}, true},
		{"trailing whitespace bearer", map[string][]string{"Authorization": {"Bearer \t "}}, true},
		{"empty authorization value", map[string][]string{"Authorization": {""}}, false},
		{"non bearer scheme", map[string][]string{"Authorization": {"Token data-token"}}, false},
		{"lowercase bearer", map[string][]string{"Authorization": {"bearer data-token"}}, false},
		{"bearer only token", map[string][]string{"Authorization": {"Bearer data-token extra"}}, false},
		{"duplicate values", map[string][]string{"Authorization": {"Bearer data-token", "Bearer data-token"}}, false},
		{"duplicate keys", map[string][]string{"Authorization": {"Bearer data-token"}, "authorization": {"Bearer data-token"}}, false},
		{"native messages carrier", map[string][]string{"x-api-key": {"msg-token"}}, false},
		{"native gemini carrier", map[string][]string{"x-goog-api-key": {"gem-token"}}, false},
		{"native empty carrier", map[string][]string{"x-api-key": {""}}, false},
		{"empty bearer plus native", map[string][]string{"Authorization": {"Bearer"}, "x-api-key": {"msg-token"}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := http.Header{}
			for key, values := range tc.headers {
				h[key] = append([]string(nil), values...)
			}
			if got := dataTokenAbsent(h); got != tc.absent {
				t.Fatalf("dataTokenAbsent=%v want=%v", got, tc.absent)
			}
		})
	}
}
