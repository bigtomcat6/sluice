package control

import (
	"context"
	"slices"
	"strings"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/protocol"
)

const configV6PutFixture = `{"router_version":6,"base_revision":"rev","models":[{"id":"m","context_limit":100,"output_limit":10}],"providers":[{"id":"p","protocol":"openai-chat","preset":null,"base_url":"http://127.0.0.1:1234","auth":{"type":"keep"},"models":[{"model":"m"}]}],"links":[{"id":"build","models":["m"],"model":"m","route":[{"provider":"p"}],"attempts":2}]}`

func TestConfigV6ContractEnums(t *testing.T) {
	schemas, err := parseOpenAPISchemas(readOpenAPI(t))
	if err != nil {
		t.Fatal(err)
	}
	enum := func(schema, property string) []string {
		t.Helper()
		properties, _ := schemas[schema]["properties"].(map[string]any)
		values, _ := properties[property].(map[string]any)["enum"].([]any)
		out := make([]string, 0, len(values))
		for _, value := range values {
			text, ok := value.(string)
			if !ok {
				t.Fatalf("%s.%s enum has a non-string value", schema, property)
			}
			out = append(out, text)
		}
		return out
	}
	protocols := make([]string, 0, 9)
	apis := make([]string, 0, 9)
	for _, descriptor := range protocol.All() {
		api, ok := configured.APIForProtocol(descriptor.ID)
		if !ok {
			t.Fatalf("no compiled API for %s", descriptor.ID)
		}
		protocols = append(protocols, string(descriptor.ID))
		apis = append(apis, api)
	}
	wantProtocols := []string{"openai-chat", "openai-responses", "anthropic-messages", "gemini", "ollama", "system-one", "openai-decisions", "gemini-decisions", "openrouter-decisions"}
	if !slices.Equal(protocols, wantProtocols) {
		t.Fatalf("protocol.All()=%v want=%v", protocols, wantProtocols)
	}
	wantAPIs := []string{"openai-compatible", "openai-responses", "anthropic-messages", "gemini", "ollama", "system-one", "openai-decisions", "gemini-decisions", "openrouter-decisions"}
	if !slices.Equal(apis, wantAPIs) {
		t.Fatalf("compiled APIs=%v want=%v", apis, wantAPIs)
	}
	if got := enum("ConfigProvider", "protocol"); !slices.Equal(got, protocols) {
		t.Fatalf("ConfigProvider.protocol=%v want=%v", got, protocols)
	}
	if got := enum("ProviderConfig", "api"); !slices.Equal(got, apis) {
		t.Fatalf("ProviderConfig.api=%v want=%v", got, apis)
	}
	properties, _ := schemas["ConfigDocument"]["properties"].(map[string]any)
	if version, _ := properties["router_version"].(map[string]any); !slices.Equal(version["enum"].([]any), []any{float64(6), float64(7)}) {
		t.Fatalf("ConfigDocument.router_version=%v", properties["router_version"])
	}
}

const systemOnePutFixture = `{"router_version":6,"base_revision":"rev","models":[{"id":"m","context_limit":100,"output_limit":10}],"providers":[{"id":"p","protocol":"system-one","preset":null,"base_url":"http://127.0.0.1:1234","auth":{"type":"keep"},"models":[{"model":"m"}]}],"links":[{"id":"build","models":["m"],"model":"m","route":[{"provider":"p"}],"attempts":2}]}`

// TestSystemOneConfigContract keeps system-one behind the same v6 writer gate
// as the five conversation protocols: protocol is the only writable authority,
// and the compiled snapshot API is never accepted in a PUT.
func TestSystemOneConfigContract(t *testing.T) {
	cases := []struct {
		name   string
		body   string
		status int
	}{
		{"valid", systemOnePutFixture, 200},
		{"missing_version", strings.Replace(systemOnePutFixture, `"router_version":6,`, "", 1), 409},
		{"missing_protocol", strings.Replace(systemOnePutFixture, `"protocol":"system-one",`, "", 1), 409},
		{"protocol_alias", strings.Replace(systemOnePutFixture, `"protocol":"system-one"`, `"protocol":"systemone"`, 1), 400},
		{"protocol_unknown", strings.Replace(systemOnePutFixture, `"protocol":"system-one"`, `"protocol":"system-two"`, 1), 400},
		{"protocol_upper_case", strings.Replace(systemOnePutFixture, `"protocol":"system-one"`, `"protocol":"System-One"`, 1), 400},
		{"protocol_null", strings.Replace(systemOnePutFixture, `"protocol":"system-one"`, `"protocol":null`, 1), 400},
		{"protocol_wrong_type", strings.Replace(systemOnePutFixture, `"protocol":"system-one"`, `"protocol":1`, 1), 400},
		{"read_only_api", strings.Replace(systemOnePutFixture, `"protocol":"system-one"`, `"protocol":"system-one","api":"system-one"`, 1), 400},
		{"saved_key_not_echoed", strings.Replace(systemOnePutFixture, `"auth":{"type":"keep"}`, `"auth":{"type":"keep","key":"SYNTHETIC_PRIVATE_KEY"}`, 1), 400},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			h := NewConfigurationHandler(staticSource{snap: staticSnapshot()}, "control-token", "127.0.0.1:8788", nil,
				ConfigurationAPI{Put: func(_ context.Context, in ConfigUpdate) (ConfigResult, error) {
					calls++
					if in.RouterVersion != 6 || len(in.Providers) != 1 || in.Providers[0].Protocol != protocol.SystemOne {
						t.Fatalf("PUT decoded router_version=%d providers=%+v", in.RouterVersion, in.Providers)
					}
					return ConfigResult{Revision: "next", Warnings: []string{}}, nil
				}})
			w := c2ControlRequest(h, "PUT", "/api/v3/config", tc.body)
			if w.Code != tc.status {
				t.Fatalf("status=%d want=%d body=%s", w.Code, tc.status, w.Body.String())
			}
			wantCalls := 0
			if tc.status == 200 {
				wantCalls = 1
			}
			if calls != wantCalls {
				t.Fatalf("Put calls=%d want=%d", calls, wantCalls)
			}
			if strings.Contains(w.Body.String(), "SYNTHETIC_PRIVATE_KEY") {
				t.Fatal("saved key leaked")
			}
		})
	}
}

func TestConfigV6WriterGate(t *testing.T) {
	cases := []struct {
		name   string
		body   string
		status int
	}{
		{"valid", configV6PutFixture, 200},
		{"empty_valid", `{"router_version":6,"base_revision":"rev","models":[],"providers":[],"links":[]}`, 200},
		{"missing_version_empty", `{"base_revision":"rev","models":[],"providers":[],"links":[]}`, 409},
		{"missing_version_with_providers", strings.Replace(configV6PutFixture, `"router_version":6,`, "", 1), 409},
		{"missing_protocol", strings.Replace(configV6PutFixture, `"protocol":"openai-chat",`, "", 1), 409},
		{"version_wrong_type", strings.Replace(configV6PutFixture, `"router_version":6`, `"router_version":"6"`, 1), 400},
		{"version_not_v6", strings.Replace(configV6PutFixture, `"router_version":6`, `"router_version":5`, 1), 400},
		{"protocol_wrong_type", strings.Replace(configV6PutFixture, `"protocol":"openai-chat"`, `"protocol":1`, 1), 400},
		{"protocol_alias", strings.Replace(configV6PutFixture, `"protocol":"openai-chat"`, `"protocol":"chat"`, 1), 400},
		{"protocol_empty", strings.Replace(configV6PutFixture, `"protocol":"openai-chat"`, `"protocol":""`, 1), 400},
		{"protocol_upper_case", strings.Replace(configV6PutFixture, `"protocol":"openai-chat"`, `"protocol":"OpenAI-Chat"`, 1), 400},
		{"unknown_field", strings.Replace(configV6PutFixture, `"router_version":6,`, `"router_version":6,"unknown_private":"UNKNOWN_PRIVATE",`, 1), 400},
		{"duplicate_protocol", strings.Replace(configV6PutFixture, `"protocol":"openai-chat"`, `"protocol":"openai-chat","\u0070rotocol":"openai-chat"`, 1), 400},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			h := NewConfigurationHandler(staticSource{snap: staticSnapshot()}, "control-token", "127.0.0.1:8788", nil,
				ConfigurationAPI{Put: func(_ context.Context, in ConfigUpdate) (ConfigResult, error) {
					calls++
					if in.RouterVersion != 6 {
						t.Fatalf("router_version=%d", in.RouterVersion)
					}
					for _, provider := range in.Providers {
						if provider.Protocol != "openai-chat" {
							t.Fatalf("protocol=%q", provider.Protocol)
						}
					}
					return ConfigResult{Revision: "next", Warnings: []string{}}, nil
				}})
			w := c2ControlRequest(h, "PUT", "/api/v3/config", tc.body)
			if w.Code != tc.status {
				t.Fatalf("status=%d want=%d body=%s", w.Code, tc.status, w.Body.String())
			}
			wantCalls := 0
			if tc.status == 200 {
				wantCalls = 1
			}
			if calls != wantCalls {
				t.Fatalf("Put calls=%d want=%d", calls, wantCalls)
			}
			if strings.Contains(w.Body.String(), "UNKNOWN_PRIVATE") {
				t.Fatal("input leaked")
			}
		})
	}
}
