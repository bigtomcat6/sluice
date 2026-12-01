package credentials_test

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	"sluice/internal/credentials"
	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
)

func TestFormatIdentity(t *testing.T) {
	if got := credentials.FormatIdentity(); got != "router-json-v7+system-one-v1+key-enc-v1+routing-ext-v1" {
		t.Fatalf("router document format identity = %q", got)
	}
	if got := credentials.AccountsFormatIdentity(); got != "accounts-v1+router-auth-v1" {
		t.Fatalf("account format identity = %q", got)
	}
}

// TestEncryptedKeyFormatIdentityBump pins the identity change that forces an
// explicit supervisor restart: the new contract must be distinguishable from
// the previous build while the accepted router document versions stay 6 and 7.
func TestEncryptedKeyFormatIdentityBump(t *testing.T) {
	const previous = "router-json-v7+system-one-v1"
	if got := credentials.FormatIdentity(); got != "router-json-v7+system-one-v1+key-enc-v1+routing-ext-v1" {
		t.Fatalf("router document format identity = %q, want an encrypted-key bump from %q", got, previous)
	}
	if credentials.RouterVersionCurrent != 6 || credentials.RouterVersionInstances != 7 {
		t.Fatalf("router document versions = %d/%d, want 6/7", credentials.RouterVersionCurrent, credentials.RouterVersionInstances)
	}
}

// TestSystemOneFormatCompatibility keeps the new format identity distinct from
// the old router-json-v6 identity without renumbering the document or rewriting
// an existing five-protocol v6 file.
func TestSystemOneFormatCompatibility(t *testing.T) {
	if credentials.FormatIdentity() == "router-json-v6" {
		t.Fatal("system-one format identity must not claim the old v6 identity")
	}
	if credentials.RouterVersionCurrent != 6 {
		t.Fatalf("router document version = %d, want 6", credentials.RouterVersionCurrent)
	}

	protocols := []protocol.ID{
		protocol.OpenAIChat,
		protocol.OpenAIResponses,
		protocol.AnthropicMessages,
		protocol.Gemini,
		protocol.Ollama,
	}
	doc := credentials.RouterDocument{
		Version: credentials.RouterVersionCurrent,
		Models:  []credentials.RouterModel{{ID: "m", ContextLimit: 100, OutputLimit: 10}},
		Links: []credentials.RouterLink{{
			ID:       "build",
			Models:   []string{"m"},
			Model:    "m",
			Route:    []routepolicy.Card{{Provider: "p0"}},
			Attempts: 1,
		}},
		Retired: credentials.RouterRetired{Providers: []string{}},
	}
	for i, id := range protocols {
		doc.Providers = append(doc.Providers, credentials.RouterProvider{
			ID:       fmt.Sprintf("p%d", i),
			BaseURL:  fmt.Sprintf("http://127.0.0.1:%d/v1", 19001+i),
			Protocol: id,
			Auth:     credentials.RouterAuth{Type: credentials.AuthTypeEnv, Env: "SYNTHETIC_ROUTER_KEY"},
			Models:   []credentials.RouterProviderModel{{Model: "m"}},
		})
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := credentials.ParseRouterForLoad(raw)
	if err != nil {
		t.Fatal(err)
	}
	got := make([]protocol.ID, 0, len(parsed.Providers))
	for _, provider := range parsed.Providers {
		got = append(got, provider.Protocol)
	}
	if parsed.Version != 6 || !slices.Equal(got, protocols) {
		t.Fatalf("five-protocol v6 document was rewritten: version=%d protocols=%v", parsed.Version, got)
	}
}
