package app

import (
	"context"
	"testing"

	"sluice/internal/credentials"
	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
	"sluice/internal/session"
)

// officialCommandCodeProvider publishes one provider on the official Command
// Code base through the existing configuration publication path, so the
// vendor-scoped classifier sees the same frozen provider a real deployment has.
func officialCommandCodeProvider(t *testing.T, d *Dispatcher, runtime *session.Runtime, id string) {
	t.Helper()
	doc := credentials.RouterDocument{
		Version: credentials.RouterVersionCurrent,
		Models:  []credentials.RouterModel{{ID: "large", ContextLimit: 1000, OutputLimit: 200}},
		Providers: []credentials.RouterProvider{{
			ID: id, Name: "Command Code", BaseURL: "https://api.commandcode.ai/provider/v1",
			Protocol: protocol.OpenAIChat,
			Auth:     credentials.RouterAuth{Type: credentials.AuthTypeAPI, Key: "OFFICIAL_CC_SYNTHETIC"},
			Models:   []credentials.RouterProviderModel{{Model: "large", Upstream: "deepseek/deepseek-v4.1-flash"}},
		}},
		Links:   []credentials.RouterLink{{ID: "build", Models: []string{"large"}, Model: "large", Route: []routepolicy.Card{{Provider: id}}, Attempts: 3}},
		Retired: credentials.RouterRetired{Providers: []string{}},
	}
	if _, err := d.router.PutConfig(context.Background(), session.ConfigUpdate{BaseRevision: runtime.Load().Revision(), Models: doc.Models, Providers: doc.Providers, Links: doc.Links}); err != nil {
		t.Fatal(err)
	}
	d.syncHealthConfig()
}
