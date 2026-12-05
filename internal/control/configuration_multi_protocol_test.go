package control

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"sluice/internal/protocol"
)

const multiProtocolConfigPutFixture = `{"router_version":6,"base_revision":"rev","models":[{"id":"m","context_limit":100,"output_limit":10}],"providers":[{"id":"p","protocol":"openai-chat","preset":null,"base_url":"http://127.0.0.1:1234","auth":{"type":"keep"},"additional_protocols":["openai-responses"],"models":[{"model":"m"}]}],"links":[{"id":"build","models":["m"],"model":"m","route":[{"provider":"p"}],"attempts":2}]}`

func TestMultiProtocolConfigPutReachesMutation(t *testing.T) {
	var got []protocol.ID
	h := NewConfigurationHandler(staticSource{snap: staticSnapshot()}, "control-token", "127.0.0.1:8788", nil, ConfigurationAPI{Put: func(_ context.Context, in ConfigUpdate) (ConfigResult, error) {
		if len(in.Providers) != 1 {
			t.Fatalf("providers = %d", len(in.Providers))
		}
		got = in.Providers[0].AdditionalProtocols
		return ConfigResult{Revision: "next"}, nil
	}})
	w := c2ControlRequest(h, "PUT", "/api/v3/config", multiProtocolConfigPutFixture)
	if w.Code != 200 {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	want := []protocol.ID{protocol.OpenAIResponses}
	if len(got) != 1 || got[0] != want[0] {
		t.Fatalf("additional = %v, want %v", got, want)
	}
}

func TestMultiProtocolConfigPresence(t *testing.T) {
	// Omitted keeps nil; an explicit empty array stays non-nil so the candidate
	// builder can distinguish clear from preserve.
	for _, tc := range []struct {
		name    string
		member  string
		wantNil bool
		wantLen int
	}{
		{"omitted", "", true, 0},
		{"empty", `"additional_protocols":[],`, false, 0},
		{"list", `"additional_protocols":["openai-responses"],`, false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := strings.Replace(multiProtocolConfigPutFixture,
				`"additional_protocols":["openai-responses"],`, tc.member, 1)
			var got []protocol.ID
			var nonNil bool
			h := NewConfigurationHandler(staticSource{snap: staticSnapshot()}, "control-token", "127.0.0.1:8788", nil, ConfigurationAPI{Put: func(_ context.Context, in ConfigUpdate) (ConfigResult, error) {
				got, nonNil = in.Providers[0].AdditionalProtocols, in.Providers[0].AdditionalProtocols != nil
				return ConfigResult{Revision: "next"}, nil
			}})
			w := c2ControlRequest(h, "PUT", "/api/v3/config", body)
			if w.Code != 200 {
				t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
			}
			if !tc.wantNil && !nonNil {
				t.Fatal("explicit list became nil")
			}
			if tc.wantNil && nonNil {
				t.Fatal("omission did not stay nil")
			}
			if len(got) != tc.wantLen {
				t.Fatalf("additional = %v, want len %d", got, tc.wantLen)
			}
		})
	}
}

func TestMultiProtocolConfigRejectedShapes(t *testing.T) {
	for _, tc := range []struct{ name, body string }{
		{"duplicate primary", strings.Replace(multiProtocolConfigPutFixture, `["openai-responses"]`, `["openai-chat"]`, 1)},
		{"duplicate entry", strings.Replace(multiProtocolConfigPutFixture, `["openai-responses"]`, `["openai-responses","openai-responses"]`, 1)},
		{"decision protocol", strings.Replace(multiProtocolConfigPutFixture, `["openai-responses"]`, `["system-one"]`, 1)},
		{"unknown", strings.Replace(multiProtocolConfigPutFixture, `["openai-responses"]`, `["chat"]`, 1)},
		{"too many", strings.Replace(multiProtocolConfigPutFixture, `["openai-responses"]`, `["openai-responses","anthropic-messages","gemini","ollama","openai-chat"]`, 1)},
		{"null", strings.Replace(multiProtocolConfigPutFixture, `["openai-responses"]`, `null`, 1)},
		{"string", strings.Replace(multiProtocolConfigPutFixture, `["openai-responses"]`, `"openai-responses"`, 1)},
		{"preset", strings.Replace(multiProtocolConfigPutFixture, `"preset":null`, `"preset":"deepseek"`, 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			h := NewConfigurationHandler(staticSource{snap: staticSnapshot()}, "control-token", "127.0.0.1:8788", nil, ConfigurationAPI{Put: func(_ context.Context, in ConfigUpdate) (ConfigResult, error) {
				calls++
				return ConfigResult{Revision: "next"}, nil
			}})
			w := c2ControlRequest(h, "PUT", "/api/v3/config", tc.body)
			if w.Code != 400 {
				t.Fatalf("status=%d want=400 body=%s", w.Code, w.Body.String())
			}
			if calls != 0 {
				t.Fatal("invalid request reached mutation")
			}
			if strings.Contains(w.Body.String(), "openai-responses") {
				t.Fatalf("input echoed: %s", w.Body.String())
			}
		})
	}
}

func TestMultiProtocolConfigGetShape(t *testing.T) {
	raw, err := json.Marshal(ConfigDocument{Providers: []ConfigProvider{
		{ID: "one", Protocol: protocol.OpenAIChat},
		{ID: "two", Protocol: protocol.OpenAIChat, AdditionalProtocols: []protocol.ID{protocol.OpenAIResponses}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		Providers []map[string]json.RawMessage `json:"providers"`
	}
	if json.Unmarshal(raw, &decoded) != nil {
		t.Fatal("invalid document")
	}
	if _, present := decoded.Providers[0]["additional_protocols"]; present {
		t.Fatal("single-protocol provider emitted additional_protocols")
	}
	if string(decoded.Providers[1]["additional_protocols"]) != `["openai-responses"]` {
		t.Fatalf("additional_protocols = %s", decoded.Providers[1]["additional_protocols"])
	}

	// ProviderConfig (snapshot) uses the compiled API spelling and the same
	// additive omission rule.
	raw, err = json.Marshal([]ProviderConfig{
		{ID: "one", API: "openai-compatible"},
		{ID: "two", API: "openai-compatible", AdditionalProtocols: []string{"openai-responses"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var snap []map[string]json.RawMessage
	if json.Unmarshal(raw, &snap) != nil {
		t.Fatal("invalid snapshot")
	}
	if _, present := snap[0]["additional_protocols"]; present {
		t.Fatal("single-protocol snapshot emitted additional_protocols")
	}
	if string(snap[1]["additional_protocols"]) != `["openai-responses"]` {
		t.Fatalf("snapshot additional = %s", snap[1]["additional_protocols"])
	}
}

// Keep the httptest import used by this file's helper-free requests explicit.
var _ = httptest.NewRecorder