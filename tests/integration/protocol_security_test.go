package integration

// Real-Core security coverage for the five native conversation entries. Every
// request here enters the production data listener or the production control
// listener; the only upstreams are owned loopback fakes. The suite checks the
// carrier matrix, Host/Origin/raw-path boundaries, routing-override and SSRF
// non-following, outbound credential/identity hygiene and the error, log,
// snapshot, config and history surfaces for synthetic secrets.

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/control"
	"sluice/internal/credentials"
	"sluice/internal/outbound/outboundtest"
	"sluice/internal/platform"
	"sluice/internal/privacy"
	"sluice/internal/protocol"
)

const (
	protocolSecuritySentinel  = "PROTOCOL_SECURITY_PRIVATE_SENTINEL"
	protocolSecuritySession   = "PROTOCOL_SECURITY_SESSION"
	protocolSecurityUserAgent = "security-client/1.0"
	protocolSecurityNative    = "security-native-sentinel"
)

func protocolDecisionRequest(in protocol.ID) []byte {
	switch in {
	case protocol.SystemOne:
		return systemOneQuestions(protocolSecuritySentinel)
	case protocol.OpenAIDecisions:
		return []byte(`{"model":"build","input":"task","questions":[{"type":"predicate","name":"q","instructions":"?"}]}`)
	case protocol.GeminiDecisions:
		return []byte(`{"model":"build","input":"task","questions":{"q":{"type":"noul","instructions":"?"}}}`)
	case protocol.OpenRouterDecisions:
		return []byte(`{"model":"build","state":"task","questions":{"q":{"type":"noul","instructions":"?"}}}`)
	}
	return nil
}

func TestProtocolCoreSecurity(t *testing.T) {
	t.Run("data_carriers", func(t *testing.T) {
		f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
		setJSONReply(t, f, legacyChatTextResponse())

		// The restored-text acceptance fixture is conversation-only: System One
		// is a decision protocol and accepts the same local data bearer under its
		// own native Core scenarios (tests/integration/system_one_native_test.go).
		// Its carrier rejections below remain in the all-entry loop.
		t.Run("bearer_all_entries", func(t *testing.T) {
			for _, inDesc := range protocolConversationDescriptors() {
				in := inDesc.ID
				t.Run(string(in), func(t *testing.T) {
					header := protocolSecurityBaseHeaders(in, protocolSecuritySession+"_"+string(in))
					header.Set("Authorization", "Bearer "+protocolDataToken)
					protocolSecurityAssertDataAccepted(t, f, in, false, header)
				})
			}
		})

		t.Run("messages_x_api_key", func(t *testing.T) {
			header := protocolSecurityBaseHeaders(protocol.AnthropicMessages, protocolSecuritySession)
			header.Set("x-api-key", protocolDataToken)
			protocolSecurityAssertDataAccepted(t, f, protocol.AnthropicMessages, false, header)
		})

		t.Run("gemini_x_goog_api_key", func(t *testing.T) {
			header := protocolSecurityBaseHeaders(protocol.Gemini, protocolSecuritySession)
			header.Set("x-goog-api-key", protocolDataToken)
			protocolSecurityAssertDataAccepted(t, f, protocol.Gemini, false, header)
		})

		t.Run("models_bearer_is_not_inference", func(t *testing.T) {
			before := len(f.Upstream.Sends())
			header := protocolSecurityBaseHeaders(protocol.OpenAIChat, protocolSecuritySession)
			header.Set("Authorization", "Bearer "+protocolDataToken)
			status, _, raw := f.Do(t, f.DataAddr, http.MethodGet, "/v1/models", header, nil)
			if status != http.StatusOK || !bytes.Contains(raw, []byte(`"id":"build"`)) {
				t.Fatalf("models status=%d body=%s", status, raw)
			}
			if got := len(f.Upstream.Sends()) - before; got != 0 {
				t.Fatalf("model discovery dispatched %d inference sends", got)
			}
			protocolSecurityAssertNoSecrets(t, "models response", raw)
		})
	})

	t.Run("data_rejections", func(t *testing.T) {
		f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
		for _, inDesc := range protocol.All() {
			in := inDesc.ID
			t.Run(string(in), func(t *testing.T) {
				base := protocolSecurityBaseHeaders(in, protocolSecuritySession)
				body := protocolTextRequest(in, false)
				path := protocolRoutes(in, false)
				if protocol.IsDecision(in) {
					// Exercise the decision entry itself, not an empty path with a
					// conversation body that no entry can serve.
					body = protocolDecisionRequest(in)
					path = protocolRoutes(in, false)
				}
				nativeName := "x-api-key"
				if in == protocol.Gemini {
					nativeName = "x-goog-api-key"
				}
				otherNative := "x-goog-api-key"
				if in == protocol.Gemini {
					otherNative = "x-api-key"
				}
				withValues := func(name string, values ...string) http.Header {
					header := protocolSecurityCloneHeader(base)
					header[name] = append([]string(nil), values...)
					return header
				}
				bearer := func(token string) http.Header {
					return withValues("Authorization", "Bearer "+token)
				}
				native := func(name, token string) http.Header {
					return withValues(name, token)
				}
				nativeAndBearer := func(name, token string) http.Header {
					header := bearer(token)
					header[name] = []string{token}
					return header
				}
				// net/http canonicalizes header names on the wire, so a
				// differently-cased duplicate and an empty value slice are only
				// expressible at the raw http.Header boundary. Those exact
				// shapes stay covered by TestProtocolDataCredentialCarriers;
				// the cases below use the duplicate values and empty values the
				// real HTTP transport can carry.
				cases := []struct {
					name   string
					method string
					path   string
					header http.Header
					body   []byte
					status int
				}{
					{"missing", http.MethodPost, path, base, body, http.StatusUnauthorized},
					{"wrong_bearer", http.MethodPost, path, bearer("wrong"), body, http.StatusUnauthorized},
					{"provider_bearer", http.MethodPost, path, bearer(protocolProviderKey), body, http.StatusUnauthorized},
					{"control_bearer", http.MethodPost, path, bearer(protocolControlToken), body, http.StatusUnauthorized},
					{"duplicate_bearer_values", http.MethodPost, path, withValues("Authorization", "Bearer "+protocolDataToken, "Bearer "+protocolDataToken), body, http.StatusUnauthorized},
					{"comma_bearer", http.MethodPost, path, bearer(protocolDataToken + "," + protocolDataToken), body, http.StatusUnauthorized},
					{"empty_bearer", http.MethodPost, path, withValues("Authorization", "Bearer "), body, http.StatusUnauthorized},
					{"basic_scheme", http.MethodPost, path, withValues("Authorization", "Basic "+protocolDataToken), body, http.StatusUnauthorized},
					{"wrong_native_entry", http.MethodPost, path, native(otherNative, protocolDataToken), body, http.StatusUnauthorized},
					{"provider_native", http.MethodPost, path, native(nativeName, protocolProviderKey), body, http.StatusUnauthorized},
					{"control_native", http.MethodPost, path, native(nativeName, protocolControlToken), body, http.StatusUnauthorized},
					{"native_and_bearer", http.MethodPost, path, nativeAndBearer(nativeName, protocolDataToken), body, http.StatusUnauthorized},
					{"both_native", http.MethodPost, path, withValues(nativeName, protocolDataToken, otherNative, protocolDataToken), body, http.StatusUnauthorized},
					{"duplicate_native_values", http.MethodPost, path, withValues(nativeName, protocolDataToken, protocolDataToken), body, http.StatusUnauthorized},
					{"comma_native", http.MethodPost, path, native(nativeName, protocolDataToken+","+protocolDataToken), body, http.StatusUnauthorized},
					{"empty_native", http.MethodPost, path, native(nativeName, ""), body, http.StatusUnauthorized},
				}
				for _, tc := range cases {
					t.Run(tc.name, func(t *testing.T) {
						protocolSecurityAssertRejected(t, f, tc.method, tc.path, tc.header, tc.body, tc.status)
					})
				}
				if in != protocol.AnthropicMessages && in != protocol.Gemini {
					t.Run("native_only_wrong_entry", func(t *testing.T) {
						protocolSecurityAssertRejected(t, f, http.MethodPost, path,
							native(nativeName, protocolDataToken), body, http.StatusUnauthorized)
					})
				}

				queryPath := protocolSecurityQueryKeyPath(in)
				t.Run("query_key_valid_bearer", func(t *testing.T) {
					protocolSecurityAssertRejected(t, f, http.MethodPost, queryPath, bearer(protocolDataToken), body, http.StatusBadRequest)
				})
				t.Run("query_key_no_auth", func(t *testing.T) {
					protocolSecurityAssertRejected(t, f, http.MethodPost, queryPath, base, body, http.StatusUnauthorized)
				})
				t.Run("native_on_models", func(t *testing.T) {
					header := bearer(protocolDataToken)
					header[nativeName] = []string{protocolDataToken}
					protocolSecurityAssertRejected(t, f, http.MethodGet, "/v1/models", header, nil, http.StatusUnauthorized)
				})
				t.Run("query_key_on_models", func(t *testing.T) {
					protocolSecurityAssertRejected(t, f, http.MethodGet,
						"/v1/models?api_key="+protocolProviderKey, bearer(protocolDataToken), nil, http.StatusBadRequest)
				})
				if in == protocol.Gemini {
					t.Run("stream_query_alias", func(t *testing.T) {
						protocolSecurityAssertRejected(t, f, http.MethodPost,
							"/v1beta/models/build:streamGenerateContent?alt%3Dsse",
							bearer(protocolDataToken), body, http.StatusBadRequest)
					})
					t.Run("stream_extra_query", func(t *testing.T) {
						protocolSecurityAssertRejected(t, f, http.MethodPost,
							"/v1beta/models/build:streamGenerateContent?alt=sse&key="+protocolProviderKey,
							bearer(protocolDataToken), body, http.StatusBadRequest)
					})
				}
			})
		}
	})

	t.Run("control_native_headers", func(t *testing.T) {
		f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
		configBefore := protocolSecurityControlConfig(t, f)
		privacyBefore := protocolSecurityControlPrivacy(t, f)
		revision, err := protocolSecurityConfigRevision(configBefore)
		if err != nil {
			t.Fatal(err)
		}
		configUpdate := protocolSecurityConfigUpdate(t, f, revision, func(doc *credentials.RouterDocument) {
			doc.Providers[0].Name = "T24_MUTATED_PROVIDER"
		})
		privacyUpdate := protocolSecurityPrivacyUpdate(t, privacyBefore, func(settings *privacy.Settings) {
			settings.Enabled = !settings.Enabled
		})

		nativeCases := []struct {
			name    string
			headers map[string][]string
		}{
			{"x-api-key", map[string][]string{"x-api-key": {protocolSecurityNative}}},
			{"x-goog-api-key", map[string][]string{"x-goog-api-key": {protocolSecurityNative}}},
			{"both", map[string][]string{"x-api-key": {protocolSecurityNative}, "x-goog-api-key": {protocolSecurityNative}}},
			{"duplicate", map[string][]string{"x-api-key": {protocolSecurityNative, protocolSecurityNative}}},
			{"empty", map[string][]string{"x-api-key": {""}}},
			{"comma", map[string][]string{"x-goog-api-key": {protocolSecurityNative + "," + protocolSecurityNative}}},
		}
		for _, tc := range nativeCases {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				header := protocolSecurityControlHeader(f, tc.headers)
				for _, rt := range []struct {
					name   string
					method string
					path   string
					body   []byte
				}{
					{"config_get", http.MethodGet, "/api/v3/config", nil},
					{"config_put", http.MethodPut, "/api/v3/config", configUpdate},
					{"privacy_get", http.MethodGet, "/api/v3/privacy", nil},
					{"privacy_put", http.MethodPut, "/api/v3/privacy", privacyUpdate},
					{"privacy_preview", http.MethodPost, "/api/v3/privacy/preview", []byte(`{}`)},
				} {
					t.Run(rt.name, func(t *testing.T) {
						status, _, raw := f.Do(t, f.ControlAddr, rt.method, rt.path, header, rt.body)
						if status != http.StatusUnauthorized {
							t.Fatalf("%s %s status=%d body=%s", rt.method, rt.path, status, raw)
						}
						if bytes.Contains(raw, []byte(protocolSecurityNative)) || bytes.Contains(raw, []byte(f.ControlToken)) {
							t.Fatalf("control authentication error echoed a credential: %s", raw)
						}
					})
				}
				protocolSecurityAssertSame(t, "config after rejected native control request", configBefore, protocolSecurityControlConfig(t, f))
				protocolSecurityAssertSame(t, "privacy after rejected native control request", privacyBefore, protocolSecurityControlPrivacy(t, f))
			})
		}

		t.Run("malformed_control_bearer", func(t *testing.T) {
			for _, tc := range []struct {
				name   string
				values []string
			}{
				{"duplicate", []string{"Bearer " + f.ControlToken, "Bearer " + f.ControlToken}},
				{"comma", []string{"Bearer " + f.ControlToken + "," + f.ControlToken}},
				{"empty", []string{"Bearer "}},
			} {
				tc := tc
				t.Run(tc.name, func(t *testing.T) {
					header := http.Header{"Authorization": tc.values}
					protocolSecurityAssertControlRejected(t, f, http.MethodGet, "/api/v3/config", header, nil)
					protocolSecurityAssertSame(t, "config after malformed control bearer", configBefore, protocolSecurityControlConfig(t, f))
				})
			}
		})

		t.Run("data_token_is_not_control", func(t *testing.T) {
			header := http.Header{"Authorization": {"Bearer " + protocolDataToken}}
			protocolSecurityAssertControlRejected(t, f, http.MethodGet, "/api/v3/config", header, nil)
			protocolSecurityAssertSame(t, "config after data token", configBefore, protocolSecurityControlConfig(t, f))
		})
		t.Run("provider_key_is_not_control", func(t *testing.T) {
			header := http.Header{"Authorization": {"Bearer " + protocolProviderKey}}
			protocolSecurityAssertControlRejected(t, f, http.MethodGet, "/api/v3/privacy", header, nil)
			protocolSecurityAssertSame(t, "privacy after provider key", privacyBefore, protocolSecurityControlPrivacy(t, f))
		})
		t.Run("correct_control_bearer", func(t *testing.T) {
			status, raw := f.Control(t, http.MethodGet, "/api/v3/config", nil)
			if status != http.StatusOK {
				t.Fatalf("config GET status=%d body=%s", status, raw)
			}
			status, raw = f.Control(t, http.MethodGet, "/api/v3/privacy", nil)
			if status != http.StatusOK {
				t.Fatalf("privacy GET status=%d body=%s", status, raw)
			}
		})

		t.Run("raw_paths", func(t *testing.T) {
			header := http.Header{"Authorization": {"Bearer " + f.ControlToken}}
			for _, path := range []string{
				"/api/v3/config?x=1",
				"/api/v3/config/",
				"/api/v3//config",
				"/api/v3/%63onfig",
				"/api/v3/privacy?x=1",
			} {
				path := path
				t.Run(path, func(t *testing.T) {
					status, _, raw := f.Do(t, f.ControlAddr, http.MethodGet, path, header, nil)
					if status != http.StatusNotFound {
						t.Fatalf("control raw path %q status=%d body=%s", path, status, raw)
					}
					protocolSecurityAssertSame(t, "config after control raw path", configBefore, protocolSecurityControlConfig(t, f))
					protocolSecurityAssertSame(t, "privacy after control raw path", privacyBefore, protocolSecurityControlPrivacy(t, f))
				})
			}
		})

		t.Run("host_origin", func(t *testing.T) {
			header := http.Header{"Authorization": {"Bearer " + f.ControlToken}}
			cases := []struct {
				name   string
				mutate func(*http.Request)
			}{
				{"host", func(r *http.Request) { r.Host = "evil.invalid" }},
				{"origin", func(r *http.Request) { r.Header.Set("Origin", "http://evil.invalid") }},
				{"duplicate_origin", func(r *http.Request) {
					r.Header["Origin"] = []string{"http://" + f.ControlAddr, "http://" + f.ControlAddr}
				}},
			}
			for _, tc := range cases {
				tc := tc
				t.Run(tc.name, func(t *testing.T) {
					status, _, raw := protocolSecurityDo(t, f, f.ControlAddr, http.MethodGet, "/api/v3/config", header, nil, tc.mutate)
					if status != http.StatusForbidden {
						t.Fatalf("control %s status=%d body=%s", tc.name, status, raw)
					}
					protocolSecurityAssertSame(t, "config after control "+tc.name, configBefore, protocolSecurityControlConfig(t, f))
				})
			}
			status, _, raw := protocolSecurityDo(t, f, f.ControlAddr, http.MethodGet, "/api/v3/config", header, nil, func(r *http.Request) {
				r.Header.Set("Origin", "http://"+f.ControlAddr)
			})
			if status != http.StatusOK {
				t.Fatalf("same-origin control request status=%d body=%s", status, raw)
			}
		})
	})

	t.Run("host_origin_path", func(t *testing.T) {
		f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
		setJSONReply(t, f, legacyChatTextResponse())
		bearer := protocolSecurityBaseHeaders(protocol.OpenAIChat, protocolSecuritySession)
		bearer.Set("Authorization", "Bearer "+protocolDataToken)

		t.Run("host", func(t *testing.T) {
			protocolSecurityAssertDoRejected(t, f, f.DataAddr, http.MethodPost, "/v1/chat/completions", bearer,
				protocolTextRequest(protocol.OpenAIChat, false), http.StatusForbidden, func(r *http.Request) {
					r.Host = "evil.invalid"
				})
		})
		t.Run("origin", func(t *testing.T) {
			protocolSecurityAssertDoRejected(t, f, f.DataAddr, http.MethodPost, "/v1/chat/completions", bearer,
				protocolTextRequest(protocol.OpenAIChat, false), http.StatusForbidden, func(r *http.Request) {
					r.Header.Set("Origin", "http://evil.invalid")
				})
		})
		t.Run("duplicate_origin", func(t *testing.T) {
			protocolSecurityAssertDoRejected(t, f, f.DataAddr, http.MethodPost, "/v1/chat/completions", bearer,
				protocolTextRequest(protocol.OpenAIChat, false), http.StatusForbidden, func(r *http.Request) {
					r.Header["Origin"] = []string{"http://" + f.DataAddr, "http://" + f.DataAddr}
				})
		})
		t.Run("same_origin", func(t *testing.T) {
			before := len(f.Upstream.Sends())
			status, _, raw := protocolSecurityDo(t, f, f.DataAddr, http.MethodPost, "/v1/chat/completions", bearer,
				protocolTextRequest(protocol.OpenAIChat, false), func(r *http.Request) {
					r.Header.Set("Origin", "http://"+f.DataAddr)
				})
			if status != http.StatusOK {
				t.Fatalf("same-origin status=%d body=%s", status, raw)
			}
			if got := len(f.Upstream.Sends()) - before; got != 1 {
				t.Fatalf("same-origin sends=%d", got)
			}
		})

		for _, tc := range []struct {
			name   string
			method string
			path   string
			body   []byte
			status int
		}{
			{"trailing_slash", http.MethodPost, "/v1/chat/completions/", protocolTextRequest(protocol.OpenAIChat, false), http.StatusBadRequest},
			{"double_slash", http.MethodPost, "//v1/chat/completions", protocolTextRequest(protocol.OpenAIChat, false), http.StatusBadRequest},
			{"dot_segment", http.MethodPost, "/v1/./chat/completions", protocolTextRequest(protocol.OpenAIChat, false), http.StatusBadRequest},
			{"dotdot_segment", http.MethodPost, "/v1/../v1/chat/completions", protocolTextRequest(protocol.OpenAIChat, false), http.StatusBadRequest},
			{"percent_alias", http.MethodPost, "/v1/mess%61ges", protocolTextRequest(protocol.AnthropicMessages, false), http.StatusBadRequest},
			{"backslash", http.MethodPost, `/v1/chat\..\x`, protocolTextRequest(protocol.OpenAIChat, false), http.StatusBadRequest},
			{"extra_query", http.MethodPost, "/v1/chat/completions?x=1", protocolTextRequest(protocol.OpenAIChat, false), http.StatusBadRequest},
			{"empty_query", http.MethodPost, "/v1/chat/completions?", protocolTextRequest(protocol.OpenAIChat, false), http.StatusBadRequest},
			{"unknown_route", http.MethodPost, "/v1/unknown", protocolTextRequest(protocol.OpenAIChat, false), http.StatusNotFound},
			{"gemini_query", http.MethodPost, "/v1beta/models/build:generateContent?alt=sse", protocolTextRequest(protocol.Gemini, false), http.StatusBadRequest},
			{"gemini_missing_alt", http.MethodPost, "/v1beta/models/build:streamGenerateContent", protocolTextRequest(protocol.Gemini, true), http.StatusBadRequest},
			{"gemini_extra_alt", http.MethodPost, "/v1beta/models/build:streamGenerateContent?alt=sse&key=x", protocolTextRequest(protocol.Gemini, true), http.StatusBadRequest},
			{"gemini_percent_method", http.MethodPost, "/v1beta/models/build%3AgenerateContent", protocolTextRequest(protocol.Gemini, false), http.StatusBadRequest},
			{"gemini_method_suffix", http.MethodPost, "/v1beta/models/build:generateContent:extra", protocolTextRequest(protocol.Gemini, false), http.StatusBadRequest},
			{"gemini_case_route", http.MethodPost, "/v1beta/models/Build:generateContent", protocolTextRequest(protocol.Gemini, false), http.StatusBadRequest},
			{"gemini_double_slash", http.MethodPost, "/v1beta/models//build:generateContent", protocolTextRequest(protocol.Gemini, false), http.StatusBadRequest},
		} {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				protocolSecurityAssertDoRejected(t, f, f.DataAddr, tc.method, tc.path, bearer, tc.body, tc.status, nil)
			})
		}

		for _, tc := range []struct {
			name   string
			method string
			path   string
			allow  string
		}{
			{"chat_get", http.MethodGet, "/v1/chat/completions", http.MethodPost},
			{"responses_get", http.MethodGet, "/v1/responses", http.MethodPost},
			{"messages_get", http.MethodGet, "/v1/messages", http.MethodPost},
			{"gemini_get", http.MethodGet, "/v1beta/models/build:generateContent", http.MethodPost},
			{"ollama_get", http.MethodGet, "/api/chat", http.MethodPost},
			{"models_post", http.MethodPost, "/v1/models", http.MethodGet},
		} {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				before := len(f.Upstream.Sends())
				status, header, raw := f.Do(t, f.DataAddr, tc.method, tc.path, bearer, nil)
				if status != http.StatusMethodNotAllowed || header.Get("Allow") != tc.allow {
					t.Fatalf("method status=%d allow=%q body=%s", status, header.Get("Allow"), raw)
				}
				if got := len(f.Upstream.Sends()) - before; got != 0 {
					t.Fatalf("method rejection dispatched %d sends", got)
				}
				protocolSecurityAssertNoSecrets(t, "method rejection", raw)
			})
		}

		t.Run("body_boundaries", func(t *testing.T) {
			wrongType := protocolSecurityBaseHeaders(protocol.OpenAIChat, protocolSecuritySession)
			wrongType.Set("Authorization", "Bearer "+protocolDataToken)
			wrongType.Set("Content-Type", "text/plain")
			depth := []byte(`{"model":"build","messages":[],"x":` +
				strings.Repeat("[", 65) + `0` + strings.Repeat("]", 65) + `}`)
			for _, tc := range []struct {
				name   string
				header http.Header
				body   []byte
				status int
			}{
				{"content_type", wrongType, protocolTextRequest(protocol.OpenAIChat, false), http.StatusUnsupportedMediaType},
				{"duplicate_key", bearer, []byte(`{"model":"build","model":"build","messages":[]}`), http.StatusBadRequest},
				{"depth", bearer, depth, http.StatusBadRequest},
				{"model_injection", bearer, []byte(`{"model":"../trap","messages":[{"role":"user","content":"x"}]}`), http.StatusNotFound},
			} {
				tc := tc
				t.Run(tc.name, func(t *testing.T) {
					protocolSecurityAssertDoRejected(t, f, f.DataAddr, http.MethodPost, "/v1/chat/completions",
						tc.header, tc.body, tc.status, nil)
				})
			}
		})

		t.Run("routing_override_all_entries", func(t *testing.T) {
			for _, inDesc := range protocol.All() {
				in := inDesc.ID
				t.Run(string(in), func(t *testing.T) {
					var body map[string]any
					// The decision entry's request shape has no messages array;
					// its own profile rejects the same routing-override members.
					fixture := protocolTextRequest(in, false)
					if protocol.IsDecision(in) {
						fixture = protocolDecisionRequest(in)
					}
					if err := json.Unmarshal(fixture, &body); err != nil {
						t.Fatal(err)
					}
					body["base_url"] = "http://127.0.0.1:1/trap"
					body["api_key"] = protocolDataToken
					body["provider"] = "trap"
					body["route"] = "trap"
					body["models"] = []string{"trap"}
					body["transforms"] = map[string]any{"trap": true}
					body["plugins"] = []string{"trap"}
					header := protocolSecurityBaseHeaders(in, protocolSecuritySession)
					header.Set("Authorization", "Bearer "+protocolDataToken)
					protocolSecurityAssertDoRejected(t, f, f.DataAddr, http.MethodPost,
						protocolRoutes(in, false), header, wireJSON(body), http.StatusBadRequest, nil)
				})
			}
		})

		t.Run("model_injection_all_entries", func(t *testing.T) {
			for _, inDesc := range protocol.All() {
				in := inDesc.ID
				t.Run(string(in), func(t *testing.T) {
					var body map[string]any
					fixture := protocolTextRequest(in, false)
					if protocol.IsDecision(in) {
						fixture = protocolDecisionRequest(in)
					}
					if err := json.Unmarshal(fixture, &body); err != nil {
						t.Fatal(err)
					}
					body["model"] = "../trap"
					header := protocolSecurityBaseHeaders(in, protocolSecuritySession)
					status := http.StatusBadRequest
					switch in {
					case protocol.AnthropicMessages:
						header.Set("x-api-key", protocolDataToken)
					case protocol.Gemini:
						header.Set("x-goog-api-key", protocolDataToken)
					default:
						header.Set("Authorization", "Bearer "+protocolDataToken)
					}
					if in == protocol.OpenAIChat {
						// The legacy Chat raw seam resolves the route id after
						// admission, so an unknown id is a safe 404, never a
						// client-selected origin.
						status = http.StatusNotFound
					}
					protocolSecurityAssertDoRejected(t, f, f.DataAddr, http.MethodPost,
						protocolRoutes(in, false), header, wireJSON(body), status, nil)
				})
			}
		})

		t.Run("healthz", func(t *testing.T) {
			before := len(f.Upstream.Sends())
			status, _, raw := f.Do(t, f.DataAddr, http.MethodGet, "/healthz",
				http.Header{"Origin": {"http://" + f.DataAddr}}, nil)
			if status != http.StatusOK || !bytes.Contains(raw, []byte(`"alive":true`)) {
				t.Fatalf("healthz status=%d body=%s", status, raw)
			}
			protocolSecurityAssertDoRejected(t, f, f.DataAddr, http.MethodGet, "/healthz", nil, nil,
				http.StatusForbidden, func(r *http.Request) { r.Host = "evil.invalid" })
			protocolSecurityAssertDoRejected(t, f, f.DataAddr, http.MethodGet, "/healthz", nil, nil,
				http.StatusForbidden, func(r *http.Request) { r.Header.Set("Origin", "http://evil.invalid") })
			if got := len(f.Upstream.Sends()) - before; got != 0 {
				t.Fatalf("health checks dispatched %d sends", got)
			}
		})
	})

	t.Run("routing_and_ssrf", func(t *testing.T) {
		f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
		var trapHits atomic.Int64
		trap := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			trapHits.Add(1)
			w.WriteHeader(http.StatusNoContent)
		}))
		t.Cleanup(trap.Close)

		t.Run("request_resource_ref", func(t *testing.T) {
			setJSONReply(t, f, legacyChatTextResponse())
			var body map[string]any
			if err := json.Unmarshal(protocolTextRequest(protocol.OpenAIChat, false), &body); err != nil {
				t.Fatal(err)
			}
			body["resource"] = map[string]any{"$ref": trap.URL + "/request-resource"}
			header := protocolSecurityBaseHeaders(protocol.OpenAIChat, protocolSecuritySession)
			header.Set("Authorization", "Bearer "+protocolDataToken)
			before := len(f.Upstream.Sends())
			status, _, raw := f.Do(t, f.DataAddr, http.MethodPost, "/v1/chat/completions", header, wireJSON(body))
			if status != http.StatusOK {
				t.Fatalf("request resource status=%d body=%s", status, raw)
			}
			if got := len(f.Upstream.Sends()) - before; got != 1 {
				t.Fatalf("request resource sends=%d", got)
			}
			if trapHits.Load() != 0 {
				t.Fatalf("request resource reference reached the trap %d times", trapHits.Load())
			}
		})

		t.Run("location_not_followed", func(t *testing.T) {
			f.Upstream.SetReply(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Location", trap.URL+"/redirect")
				w.WriteHeader(http.StatusTemporaryRedirect)
			})
			header := protocolSecurityBaseHeaders(protocol.OpenAIChat, protocolSecuritySession)
			header.Set("Authorization", "Bearer "+protocolDataToken)
			before := len(f.Upstream.Sends())
			status, _, raw := f.Do(t, f.DataAddr, http.MethodPost, "/v1/chat/completions", header,
				protocolTextRequest(protocol.OpenAIChat, false))
			if status == http.StatusOK || bytes.Contains(raw, []byte(trap.URL)) {
				t.Fatalf("redirect became success or exposed Location: status=%d body=%s", status, raw)
			}
			if got := len(f.Upstream.Sends()) - before; got != 1 {
				t.Fatalf("redirect caused %d upstream sends", got)
			}
			if trapHits.Load() != 0 {
				t.Fatalf("redirect Location reached the trap %d times", trapHits.Load())
			}
		})

		t.Run("response_resource_ref", func(t *testing.T) {
			response := fmt.Sprintf(`{"id":"chatcmpl-resource","object":"chat.completion","created":1,"model":"wire-large","choices":[{"index":0,"message":{"role":"assistant","content":"see resource","resource":{"$ref":%q}},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`, trap.URL+"/response-resource")
			setJSONReply(t, f, []byte(response))
			header := protocolSecurityBaseHeaders(protocol.OpenAIChat, protocolSecuritySession)
			header.Set("Authorization", "Bearer "+protocolDataToken)
			before := len(f.Upstream.Sends())
			status, _, raw := f.Do(t, f.DataAddr, http.MethodPost, "/v1/chat/completions", header,
				protocolTextRequest(protocol.OpenAIChat, false))
			if status != http.StatusOK {
				t.Fatalf("response resource status=%d body=%s", status, raw)
			}
			if got := len(f.Upstream.Sends()) - before; got != 1 {
				t.Fatalf("response resource sends=%d", got)
			}
			if trapHits.Load() != 0 {
				t.Fatalf("response resource reference reached the trap %d times", trapHits.Load())
			}
		})
	})

	t.Run("gemini_wire_model", func(t *testing.T) {
		f := newProtocolCore(t, protocol.Gemini, protocol.Gemini)
		setJSONReply(t, f, protocolUpstreamResponse(protocol.Gemini, false, false))
		header := protocolSecurityBaseHeaders(protocol.Gemini, protocolSecuritySession)
		header.Set("x-goog-api-key", protocolDataToken)
		body := protocolTextRequest(protocol.Gemini, false)

		f.Configure(t, func(doc *credentials.RouterDocument) {
			for i := range doc.Providers {
				doc.Providers[i].Models[0].Upstream = "models/evil"
			}
		})
		if status, _, raw := f.Do(t, f.DataAddr, http.MethodPost, protocolRoutes(protocol.Gemini, false), header, body); status != http.StatusOK {
			t.Fatalf("prefixed wire model status=%d body=%s", status, raw)
		}
		sends := f.Upstream.Sends()
		if got := sends[len(sends)-1].URL; got != "/v1beta/models/evil:generateContent" {
			t.Fatalf("prefixed wire model URL=%q", got)
		}

		f.Configure(t, func(doc *credentials.RouterDocument) {
			for i := range doc.Providers {
				doc.Providers[i].Models[0].Upstream = "evil?alt=sse&key=trap#fragment"
			}
		})
		before := len(f.Upstream.Sends())
		if status, _, raw := f.Do(t, f.DataAddr, http.MethodPost, protocolRoutes(protocol.Gemini, false), header, body); status != http.StatusOK {
			t.Fatalf("injected wire model status=%d body=%s", status, raw)
		}
		sends = f.Upstream.Sends()
		if got := len(sends) - before; got != 1 {
			t.Fatalf("injected wire model sends=%d", got)
		}
		url := sends[len(sends)-1].URL
		if url != "/v1beta/models/evil%3Falt%3Dsse%26key%3Dtrap%23fragment:generateContent" {
			t.Fatalf("injected wire model URL=%q", url)
		}
		if strings.Contains(url, "?") || strings.Contains(url, "key=trap") || strings.Contains(url, "#") {
			t.Fatalf("wire model injected a query, method or fragment: %q", url)
		}
	})

	t.Run("outbound_header_hygiene", func(t *testing.T) {
		for _, outDesc := range protocolConversationDescriptors() {
			out := outDesc.ID
			t.Run(string(out), func(t *testing.T) {
				f := newProtocolCore(t, protocol.OpenAIChat, out)
				setJSONReply(t, f, protocolUpstreamResponse(out, false, false))
				for _, inDesc := range protocolConversationDescriptors() {
					in := inDesc.ID
					t.Run("from_"+string(in), func(t *testing.T) {
						header := protocolSecurityBaseHeaders(in, protocolSecuritySession+"_"+string(in))
						switch in {
						case protocol.AnthropicMessages:
							header.Set("x-api-key", protocolDataToken)
						case protocol.Gemini:
							header.Set("x-goog-api-key", protocolDataToken)
						default:
							header.Set("Authorization", "Bearer "+protocolDataToken)
						}
						header.Set("User-Agent", protocolSecurityUserAgent)
						header.Set("Origin", "http://"+f.DataAddr)
						header.Set("Cookie", "session="+protocolSecuritySentinel)
						header.Set("X-Private", protocolDataToken)
						header.Set("X-ModelRouter-Injected", protocolSecuritySentinel)
						header.Set("X-Routing", "trap")
						before := len(f.Upstream.Sends())
						status, _, raw := f.Do(t, f.DataAddr, http.MethodPost, protocolRoutes(in, false), header,
							protocolTextRequest(in, false))
						if status != http.StatusOK {
							t.Fatalf("inbound %s to %s status=%d body=%s", in, out, status, raw)
						}
						sends := f.Upstream.Sends()
						if got := len(sends) - before; got != 1 {
							t.Fatalf("inbound %s to %s sends=%d", in, out, got)
						}
						protocolSecurityAssertOutboundHeaders(t, out, sends[before])
					})
				}
			})
		}

		t.Run("decision_pair", func(t *testing.T) {
			decision := systemOneNewCore(t)
			setSystemOneReply(t, decision, http.StatusOK, systemOneAnswers(systemOneNativeWire, true))
			header := systemOneNativeHeaders()
			header.Set("X-Session-Id", protocolSecuritySession)
			header.Set("User-Agent", protocolSecurityUserAgent)
			header.Set("Origin", "http://"+decision.DataAddr)
			header.Set("Cookie", "session="+protocolSecuritySentinel)
			header.Set("X-Private", protocolDataToken)
			header.Set("X-ModelRouter-Injected", protocolSecuritySentinel)
			header.Set("X-Routing", "trap")
			before := len(decision.Upstream.Sends())
			// State and question values are the client's own payload and are
			// legitimately uploaded; this fixture keeps the suite's private
			// sentinel out of them so the shared outbound-body assertion can
			// still prove no credential or unrelated sentinel leaks.
			status, _, raw := decision.Do(t, decision.DataAddr, http.MethodPost, systemOneNativeEntry, header,
				systemOneQuestions("decision state text"))
			if status != http.StatusOK {
				t.Fatalf("decision pair status=%d body=%s", status, raw)
			}
			sends := decision.Upstream.Sends()
			if got := len(sends) - before; got != 1 {
				t.Fatalf("decision pair sends=%d", got)
			}
			protocolSecurityAssertOutboundHeaders(t, protocol.SystemOne, sends[before])
		})
	})

	t.Run("surface_leakage", func(t *testing.T) {
		f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
		session := protocolSecuritySession + "_leak"
		savedKey := "saved-provider-key-SENTINEL-7d1c"
		body := wireJSON(map[string]any{
			"model":    protocolRouteID,
			"messages": []any{map[string]any{"role": "user", "content": protocolSecuritySentinel}},
		})
		header := protocolSecurityBaseHeaders(protocol.OpenAIChat, session)
		header.Set("Authorization", "Bearer "+protocolDataToken)
		setJSONReply(t, f, legacyChatTextResponse())
		status, _, raw := f.Do(t, f.DataAddr, http.MethodPost, "/v1/chat/completions", header, body)
		if status != http.StatusOK {
			t.Fatalf("successful request status=%d body=%s", status, raw)
		}
		protocolSecurityAssertNoSecrets(t, "successful client response", raw, session, savedKey)

		f.Upstream.SetReply(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `{"error":{"message":"`+strings.Join([]string{
				protocolDataToken, protocolControlToken, protocolProviderKey, t16HMACKey,
				session, protocolSecuritySentinel, savedKey,
			}, " ")+`"}}`)
		})
		status, _, raw = f.Do(t, f.DataAddr, http.MethodPost, "/v1/chat/completions", header, body)
		if status == http.StatusOK {
			t.Fatalf("upstream failure became success: %s", raw)
		}
		protocolSecurityAssertNoSecrets(t, "upstream failure response", raw, session, savedKey)

		// A provider key saved in configuration is sent only in the target's
		// canonical auth header and never appears in control/log/state surfaces.
		f.Configure(t, func(doc *credentials.RouterDocument) {
			for i := range doc.Providers {
				doc.Providers[i].Auth = credentials.RouterAuth{Type: credentials.AuthTypeAPI, Key: savedKey}
			}
		})
		setJSONReply(t, f, legacyChatTextResponse())
		before := len(f.Upstream.Sends())
		status, _, raw = f.Do(t, f.DataAddr, http.MethodPost, "/v1/chat/completions", header, body)
		if status != http.StatusOK {
			t.Fatalf("saved-key request status=%d body=%s", status, raw)
		}
		sends := f.Upstream.Sends()
		if got := len(sends) - before; got != 1 {
			t.Fatalf("saved-key request sends=%d", got)
		}
		if got := sends[before].Header.Values("Authorization"); !reflect.DeepEqual(got, []string{"Bearer " + savedKey}) {
			t.Fatalf("saved provider key was not the sole target auth: %q", got)
		}
		for name, values := range sends[before].Header {
			for _, value := range values {
				if name == "Authorization" && value == "Bearer "+savedKey {
					continue
				}
				protocolSecurityAssertNoSecrets(t, "saved-key outbound header "+name, []byte(value), session, savedKey)
			}
		}
		protocolSecurityAssertNoCredentialLeak(t, "saved-key outbound body", sends[before].Body, session, savedKey)

		var page control.HistoryPage
		status, historyRaw := f.Control(t, http.MethodPost, control.HistoryQueryPath, []byte(`{"endpoint":"build","limit":10}`))
		if status != http.StatusOK || json.Unmarshal(historyRaw, &page) != nil {
			t.Fatalf("history query status=%d body=%s", status, historyRaw)
		}
		protocolSecurityAssertNoSecrets(t, "history page", historyRaw, session, savedKey)
		if len(page.Items) > 0 {
			status, detailRaw := f.Control(t, http.MethodGet, "/api/v3/history/requests/"+page.Items[0].RequestID, nil)
			if status != http.StatusOK {
				t.Fatalf("history detail status=%d body=%s", status, detailRaw)
			}
			protocolSecurityAssertNoSecrets(t, "history detail", detailRaw, session, savedKey)
		}

		status, snapshotRaw := f.Control(t, http.MethodGet, "/api/v3/snapshot", nil)
		if status != http.StatusOK {
			t.Fatalf("snapshot status=%d body=%s", status, snapshotRaw)
		}
		protocolSecurityAssertNoSecrets(t, "snapshot", snapshotRaw, session, savedKey)
		status, configRaw := f.Control(t, http.MethodGet, "/api/v3/config", nil)
		if status != http.StatusOK {
			t.Fatalf("config GET status=%d body=%s", status, configRaw)
		}
		protocolSecurityAssertNoSecrets(t, "config GET", configRaw, session, savedKey)
		status, privacyRaw := f.Control(t, http.MethodGet, "/api/v3/privacy", nil)
		if status != http.StatusOK {
			t.Fatalf("privacy GET status=%d body=%s", status, privacyRaw)
		}
		protocolSecurityAssertNoSecrets(t, "privacy GET", privacyRaw, session, savedKey)

		f.Stop()
		protocolSecurityAssertNoSecrets(t, "Core stdout", []byte(f.stdout.String()), session, savedKey)
		protocolSecurityAssertNoSecrets(t, "Core stderr", []byte(f.stderr.String()), session, savedKey)

		database, err := os.ReadFile(filepath.Join(f.StateDir, platform.DatabaseName))
		if err != nil {
			t.Fatal(err)
		}
		protocolSecurityAssertNoSecrets(t, "SQLite database", database, session, savedKey)
	})

	t.Run("auth_before_body", func(t *testing.T) {
		f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
		configBefore := protocolSecurityControlConfig(t, f)
		privacyBefore := protocolSecurityControlPrivacy(t, f)
		cases := []struct {
			name   string
			addr   string
			line   string
			header []string
			status int
		}{
			{
				name: "data_missing", addr: f.DataAddr, line: "POST /v1/chat/completions",
				header: []string{"Content-Type: application/json"}, status: http.StatusUnauthorized,
			},
			{
				name: "data_mixed_carriers", addr: f.DataAddr, line: "POST /v1/chat/completions",
				header: []string{
					"Content-Type: application/json",
					"Authorization: Bearer " + protocolDataToken,
					"x-api-key: " + protocolDataToken,
				},
				status: http.StatusUnauthorized,
			},
			{
				name: "control_config_native", addr: f.ControlAddr, line: "PUT /api/v3/config",
				header: []string{
					"Content-Type: application/json",
					"Authorization: Bearer " + f.ControlToken,
					"x-api-key: " + protocolSecurityNative,
				},
				status: http.StatusUnauthorized,
			},
			{
				name: "control_privacy_native", addr: f.ControlAddr, line: "PUT /api/v3/privacy",
				header: []string{
					"Content-Type: application/json",
					"Authorization: Bearer " + f.ControlToken,
					"x-goog-api-key: " + protocolSecurityNative,
				},
				status: http.StatusUnauthorized,
			},
		}
		beforeSends := len(f.Upstream.Sends())
		for _, tc := range cases {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				status, continued := protocolSecurityHeadersFirstStatus(t, tc.addr, tc.line, tc.header)
				if status != tc.status {
					t.Fatalf("%s final status=%d want=%d", tc.name, status, tc.status)
				}
				if continued {
					t.Fatalf("%s received 100 Continue before authentication", tc.name)
				}
			})
		}
		if got := len(f.Upstream.Sends()) - beforeSends; got != 0 {
			t.Fatalf("headers-first authentication failures dispatched %d sends", got)
		}
		protocolSecurityAssertSame(t, "config after headers-first rejection", configBefore, protocolSecurityControlConfig(t, f))
		protocolSecurityAssertSame(t, "privacy after headers-first rejection", privacyBefore, protocolSecurityControlPrivacy(t, f))
	})
}

func protocolSecurityBaseHeaders(in protocol.ID, session string) http.Header {
	h := http.Header{
		"Content-Type": {"application/json"},
		"X-Session-Id": {session},
	}
	if in == protocol.AnthropicMessages {
		h.Set("anthropic-version", "2023-06-01")
	}
	return h
}

func protocolSecurityCloneHeader(h http.Header) http.Header {
	out := make(http.Header, len(h))
	for name, values := range h {
		out[name] = append([]string(nil), values...)
	}
	return out
}

func protocolSecurityQueryKeyPath(in protocol.ID) string {
	switch in {
	case protocol.Gemini:
		return "/v1beta/models/build:generateContent?key=" + protocolProviderKey
	default:
		return protocolRoutes(in, false) + "?api_key=" + protocolProviderKey
	}
}

func protocolSecurityAssertDataAccepted(t *testing.T, f *protocolCoreFixture, in protocol.ID, stream bool, header http.Header) {
	t.Helper()
	before := len(f.Upstream.Sends())
	status, _, raw := f.Do(t, f.DataAddr, http.MethodPost, protocolRoutes(in, stream), header,
		protocolTextRequest(in, stream))
	if status != http.StatusOK {
		t.Fatalf("%s accepted-carrier status=%d body=%s", in, status, raw)
	}
	if got := len(f.Upstream.Sends()) - before; got != 1 {
		t.Fatalf("%s accepted-carrier sends=%d", in, got)
	}
	protocolSecurityAssertNoSecrets(t, "accepted client response", raw)
}

func protocolSecurityAssertRejected(t *testing.T, f *protocolCoreFixture, method, uri string, header http.Header, body []byte, want int) {
	t.Helper()
	protocolSecurityAssertDoRejected(t, f, f.DataAddr, method, uri, header, body, want, nil)
}

func protocolSecurityAssertDoRejected(t *testing.T, f *protocolCoreFixture, addr, method, uri string, header http.Header, body []byte, want int, mutate func(*http.Request)) (int, http.Header, []byte) {
	t.Helper()
	before := len(f.Upstream.Sends())
	status, responseHeader, raw := protocolSecurityDo(t, f, addr, method, uri, header, body, mutate)
	if status != want {
		t.Fatalf("%s %s status=%d want=%d body=%s", method, uri, status, want, raw)
	}
	if got := len(f.Upstream.Sends()) - before; got != 0 {
		t.Fatalf("%s %s dispatched %d upstream sends", method, uri, got)
	}
	protocolSecurityAssertNoSecrets(t, "rejected client response", raw)
	if want == http.StatusUnauthorized && responseHeader.Get("WWW-Authenticate") == "" {
		t.Fatalf("%s %s unauthorized response omitted WWW-Authenticate", method, uri)
	}
	return status, responseHeader, raw
}

func protocolSecurityAssertControlRejected(t *testing.T, f *protocolCoreFixture, method, uri string, header http.Header, body []byte) {
	t.Helper()
	status, _, raw := f.Do(t, f.ControlAddr, method, uri, header, body)
	if status != http.StatusUnauthorized {
		t.Fatalf("control %s %s status=%d body=%s", method, uri, status, raw)
	}
	protocolSecurityAssertNoSecrets(t, "control rejection", raw)
}

func protocolSecurityDo(t *testing.T, f *protocolCoreFixture, addr, method, uri string, header http.Header, body []byte, mutate func(*http.Request)) (int, http.Header, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, "http://"+addr+uri, bytes.NewReader(body))
	if err != nil {
		t.Fatalf("%s %s: %v", method, uri, err)
	}
	for name, values := range header {
		for _, value := range values {
			req.Header.Add(name, value)
		}
	}
	if mutate != nil {
		mutate(req)
	}
	resp, err := f.Client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, uri, err)
	}
	defer resp.Body.Close()
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 32<<20+1))
	if readErr != nil {
		t.Fatalf("%s %s read: %v", method, uri, readErr)
	}
	return resp.StatusCode, resp.Header.Clone(), raw
}

func protocolSecurityAssertOutboundHeaders(t *testing.T, out protocol.ID, send protocolSend) {
	t.Helper()
	outboundtest.AssertNoRouterIdentity(t, send.Header)
	if got := send.Header.Values("User-Agent"); !reflect.DeepEqual(got, []string{protocolSecurityUserAgent}) {
		t.Fatalf("%s upstream User-Agent=%q", out, got)
	}
	for _, name := range []string{"X-Session-Id", "Cookie", "Origin", "X-Private", "X-Routing", "X-ModelRouter-Injected"} {
		if values := send.Header.Values(name); len(values) != 0 {
			t.Fatalf("%s upstream forwarded inbound %s=%q", out, name, values)
		}
	}
	authHeader := "Authorization"
	authValue := "Bearer " + protocolProviderKey
	switch out {
	case protocol.AnthropicMessages:
		authHeader, authValue = "x-api-key", protocolProviderKey
	case protocol.Gemini:
		authHeader, authValue = "x-goog-api-key", protocolProviderKey
	}
	for _, name := range []string{"Authorization", "x-api-key", "x-goog-api-key"} {
		values := send.Header.Values(name)
		if strings.EqualFold(name, authHeader) {
			if !reflect.DeepEqual(values, []string{authValue}) {
				t.Fatalf("%s upstream %s=%q want exactly the candidate key", out, name, values)
			}
			continue
		}
		if len(values) != 0 {
			t.Fatalf("%s upstream forwarded inbound %s=%q", out, name, values)
		}
	}
	if out == protocol.AnthropicMessages {
		if got := send.Header.Values("Anthropic-Version"); !reflect.DeepEqual(got, []string{"2023-06-01"}) {
			t.Fatalf("messages upstream version=%q", got)
		}
	} else if values := send.Header.Values("Anthropic-Version"); len(values) != 0 {
		t.Fatalf("%s upstream forwarded Messages version=%q", out, values)
	}

	for name, values := range send.Header {
		for _, value := range values {
			if strings.EqualFold(name, authHeader) && value == authValue {
				continue
			}
			protocolSecurityAssertNoSecrets(t, "outbound header "+name, []byte(value), protocolSecuritySession)
		}
	}
	protocolSecurityAssertNoSecrets(t, "outbound body", send.Body, protocolSecuritySession)
}

var protocolSecurityForbidden = []struct {
	label string
	value string
}{
	{"data token", protocolDataToken},
	{"control token", protocolControlToken},
	{"provider key", protocolProviderKey},
	{"session HMAC", t16HMACKey},
	{"private body", protocolSecuritySentinel},
	{"native sentinel", protocolSecurityNative},
}

// protocolSecurityAssertNoCredentialLeak checks credentials and the raw
// session without treating the client's own prompt (which is intentionally sent
// upstream) as a leak.
func protocolSecurityAssertNoCredentialLeak(t *testing.T, where string, raw []byte, extra ...string) {
	t.Helper()
	for _, item := range protocolSecurityForbidden {
		if item.label == "private body" || item.label == "native sentinel" {
			continue
		}
		if bytes.Contains(raw, []byte(item.value)) {
			t.Errorf("%s contains the synthetic %s", where, item.label)
		}
	}
	for _, value := range extra {
		if value != "" && bytes.Contains(raw, []byte(value)) {
			if strings.HasPrefix(value, protocolSecuritySession) {
				t.Errorf("%s contains the synthetic raw session", where)
			} else {
				t.Errorf("%s contains a synthetic secret", where)
			}
		}
	}
}

func protocolSecurityAssertNoSecrets(t *testing.T, where string, raw []byte, extra ...string) {
	t.Helper()
	for _, item := range protocolSecurityForbidden {
		if bytes.Contains(raw, []byte(item.value)) {
			t.Errorf("%s contains the synthetic %s", where, item.label)
		}
	}
	for _, value := range extra {
		if value == "" {
			continue
		}
		if bytes.Contains(raw, []byte(value)) {
			if strings.HasPrefix(value, protocolSecuritySession) {
				t.Errorf("%s contains the synthetic raw session", where)
			} else {
				t.Errorf("%s contains a synthetic secret", where)
			}
		}
	}
}

func protocolSecurityControlHeader(f *protocolCoreFixture, extra map[string][]string) http.Header {
	h := http.Header{
		"Authorization": {"Bearer " + f.ControlToken},
		"Content-Type":  {"application/json"},
	}
	for name, values := range extra {
		h[name] = append([]string(nil), values...)
	}
	return h
}

func protocolSecurityControlConfig(t *testing.T, f *protocolCoreFixture) []byte {
	t.Helper()
	status, raw := f.Control(t, http.MethodGet, "/api/v3/config", nil)
	if status != http.StatusOK {
		t.Fatalf("config GET status=%d body=%s", status, raw)
	}
	return raw
}

func protocolSecurityControlPrivacy(t *testing.T, f *protocolCoreFixture) []byte {
	t.Helper()
	status, raw := f.Control(t, http.MethodGet, "/api/v3/privacy", nil)
	if status != http.StatusOK {
		t.Fatalf("privacy GET status=%d body=%s", status, raw)
	}
	return raw
}

func protocolSecurityConfigRevision(raw []byte) (string, error) {
	var doc control.ConfigDocument
	if err := json.Unmarshal(raw, &doc); err != nil {
		return "", err
	}
	if doc.Revision == "" {
		return "", fmt.Errorf("config revision is empty")
	}
	return doc.Revision, nil
}

func protocolSecurityConfigUpdate(t *testing.T, f *protocolCoreFixture, revision string, mutate func(*credentials.RouterDocument)) []byte {
	t.Helper()
	f.mu.Lock()
	blob, err := json.Marshal(f.doc)
	f.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	var next credentials.RouterDocument
	if err := json.Unmarshal(blob, &next); err != nil {
		t.Fatal(err)
	}
	mutate(&next)
	update, err := json.Marshal(control.ConfigUpdate{
		RouterVersion: credentials.RouterVersionCurrent,
		BaseRevision:  revision,
		Models:        next.Models,
		Providers:     next.Providers,
		Links:         next.Links,
	})
	if err != nil {
		t.Fatal(err)
	}
	return update
}

func protocolSecurityPrivacyUpdate(t *testing.T, raw []byte, mutate func(*privacy.Settings)) []byte {
	t.Helper()
	var doc privacy.PrivacyDocument
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	settings := doc.Settings
	mutate(&settings)
	update, err := json.Marshal(privacy.UpdateRequest{BaseRevision: doc.Revision, Settings: settings})
	if err != nil {
		t.Fatal(err)
	}
	return update
}

func protocolSecurityAssertSame(t *testing.T, where string, before, after []byte) {
	t.Helper()
	if !bytes.Equal(before, after) {
		t.Fatalf("%s changed by a rejected request", where)
	}
}

func protocolSecurityHeadersFirstStatus(t *testing.T, addr, requestLine string, header []string) (int, bool) {
	t.Helper()
	conn, err := net.DialTimeout("tcp4", addr, waitBudget(5*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(waitBudget(5 * time.Second))); err != nil {
		t.Fatal(err)
	}
	var request strings.Builder
	fmt.Fprintf(&request, "%s HTTP/1.1\r\nHost: %s\r\nContent-Length: 4096\r\nExpect: 100-continue\r\n", requestLine, addr)
	for _, line := range header {
		request.WriteString(line)
		request.WriteString("\r\n")
	}
	request.WriteString("\r\n")
	if _, err := io.WriteString(conn, request.String()); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(conn)
	continued := false
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("%s headers-first read: %v", requestLine, err)
		}
		if strings.HasPrefix(line, "HTTP/1.1 100 ") {
			continued = true
			for {
				headerLine, err := reader.ReadString('\n')
				if err != nil {
					t.Fatalf("%s 100-continue headers: %v", requestLine, err)
				}
				if headerLine == "\r\n" {
					break
				}
			}
			continue
		}
		fields := strings.SplitN(strings.TrimSpace(line), " ", 3)
		if len(fields) < 2 {
			t.Fatalf("%s malformed status line %q", requestLine, line)
		}
		status, err := strconv.Atoi(fields[1])
		if err != nil {
			t.Fatalf("%s malformed status %q", requestLine, line)
		}
		return status, continued
	}
}
