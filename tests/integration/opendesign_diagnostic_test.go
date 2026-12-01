package integration

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sluice/internal/credentials"
	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
)

// Exercise serve.go's actual composition, not a separately assembled logger.
func TestOpenDesignDiagnosticServeWiring(t *testing.T) {
	for _, stage := range []string{"token_exchange", "current_workspace"} {
		t.Run(stage, func(t *testing.T) {
			f := newConfiguredCoreFixture(t, hotConfigTemplate)
			wire := installOpenDesignWire(t, f)
			wire.setApproved(true)
			want := "opendesign_auth_validation " + stage + " "
			if stage == "token_exchange" {
				wire.tokenFailure = `{"status":"approved","controlKey":123}`
				want += "typed_decode"
			} else {
				wire.workspaceFailure = `{"workspaceId":"ws-int"}`
				want += "member_missing"
			}
			t.Setenv("OPEN_DESIGN_TEST_KEY", integrationOpenDesignKey)
			_, stop := startConfiguredCore(t, f)
			doc, err := credentials.ReadRouter(filepath.Join(f.StateDir, "router.json"))
			if err != nil {
				t.Fatal(err)
			}
			doc.Providers = append(doc.Providers, credentials.RouterProvider{
				ID: "od", Name: "OpenDesign", BaseURL: integrationOpenDesignBase, Protocol: protocol.OpenAIChat,
				Auth:   credentials.RouterAuth{Type: credentials.AuthTypeEnv, Env: "OPEN_DESIGN_TEST_KEY"},
				Models: []credentials.RouterProviderModel{{Model: doc.Models[0].ID, Upstream: "design/model"}},
			})
			doc.Links[0].Route = append(doc.Links[0].Route, routepolicy.Card{Provider: "od"})
			c2Put(t, f, doc)
			revision := c2Get(t, f).Revision
			status, raw := quotaAuthHTTP(t, f, "POST", "/api/v3/providers/od/quota-auth/start", `{"config_revision":"`+revision+`"}`)
			state := decodeQuotaAuth(t, status, raw)
			if state.Attempt == nil {
				t.Fatal("missing attempt")
			}
			body := `{"attempt_id":"` + state.Attempt.ID + `"}`
			time.Sleep(2100 * time.Millisecond)
			for i := 0; i < 2; i++ {
				status, raw = quotaAuthHTTP(t, f, "POST", "/api/v3/providers/od/quota-auth/poll", body)
				state = decodeQuotaAuth(t, status, raw)
				if state.Status != "error" || state.ErrorCode != "invalid_response" || state.Attempt != nil || state.BindingRevision != "" {
					t.Fatalf("public state changed: %s", raw)
				}
				if strings.Contains(string(raw), "reason") || strings.Contains(string(raw), "stage") {
					t.Fatal("private fields in public state")
				}
			}
			stop()
			log := f.stderr.String()
			if strings.Count(log, want) != 1 {
				t.Fatalf("missing/duplicate diagnostic: %s", log)
			}
			for _, secret := range []string{integrationOpenDesignControl, integrationOpenDesignSecret, integrationOpenDesignKey, "ws-int", "member-int", "device-integration"} {
				if strings.Contains(log, secret) {
					t.Fatal("secret in Core log")
				}
			}
			if _, err := os.Stat(filepath.Join(f.StateDir, "quota-accounts.json")); !os.IsNotExist(err) {
				t.Fatal("failed attempt wrote binding")
			}
			if stage == "token_exchange" {
				for _, path := range wire.paths() {
					if strings.Contains(path, "workspaces") {
						t.Fatal("workspace request after token failure")
					}
				}
			}
		})
	}
}
