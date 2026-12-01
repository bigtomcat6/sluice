package opendesign

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func TestClientWorkspaceOptionalUserIDs(t *testing.T) {
	fields := []struct {
		name string
		json string
	}{
		{"userId", `"userId":%s`},
		{"appUserId", `"appUserId":%s`},
		{"user.id", `"user":{"id":%s}`},
		{"user.appUserId", `"user":{"appUserId":%s}`},
	}
	for _, field := range fields {
		t.Run(field.name, func(t *testing.T) {
			for _, tc := range []struct {
				name, id, labels string
			}{
				{"ordinary metadata", "optional-private-id", `"name":"Alice","workspaceName":"Design"`},
				{"raw labels", "optional-private-id", `"name":"optional-private-id","email":"optional-private-id","workspaceName":"optional-private-id"`},
				{"masked name", "A***e", `"name":"Alice","workspaceName":"Design"`},
				{"masked email", "a***@example.invalid", `"email":"alice@example.invalid","workspaceName":"alice@example.invalid"`},
				{"cleaned label", "optional-private-id", `"name":"optional-\nprivate-id","workspaceName":"optional-\nprivate-id"`},
			} {
				t.Run(tc.name, func(t *testing.T) {
					body := `{"workspaceId":"ws-1","workspaceMemberId":"member-1",` + fmt.Sprintf(field.json, fmt.Sprintf("%q", tc.id)) + `,` + tc.labels + `}`
					client := testClient(func(*http.Request) (*http.Response, error) { return response(200, body), nil })
					workspace, err := client.CurrentWorkspace(context.Background(), "ctl-synthetic")
					if err != nil {
						t.Fatalf("CurrentWorkspace: %v", err)
					}
					if workspace.UserID != "" {
						t.Fatal("optional metadata became an authoritative user ID")
					}
					requireSafeLabel(t, workspace.AccountLabel, tc.id, "ws-1", "member-1")
					requireSafeLabel(t, workspace.WorkspaceLabel, tc.id, "ws-1", "member-1")
				})
			}
			for _, bad := range []string{`12`, `[]`, `{}`, `"bad\nvalue"`, fmt.Sprintf("%q", strings.Repeat("x", 513)), fmt.Sprintf("%q", strings.Repeat("界", 171))} {
				t.Run("invalid/"+bad[:min(len(bad), 20)], func(t *testing.T) {
					body := `{"workspaceId":"ws-1","workspaceMemberId":"member-1",` + fmt.Sprintf(field.json, bad) + `}`
					client := testClient(func(*http.Request) (*http.Response, error) { return response(200, body), nil })
					_, err := client.CurrentWorkspace(context.Background(), "ctl-synthetic")
					requireErrorCode(t, err, CodeInvalidResponse)
				})
			}
		})
	}
}

func TestStoreWorkspaceOptionalIdentityCompatibility(t *testing.T) {
	const body = `{"workspaceId":"ws-new","workspaceMemberId":"member-new","userId":"principal-new","appUserId":"app-new","user":{"id":"nested-new","appUserId":"nested-app-new"},"name":"Alice","workspaceName":"Design"}`
	client := testClient(func(*http.Request) (*http.Response, error) { return response(200, body), nil })
	workspace, err := client.CurrentWorkspace(context.Background(), "ctl-synthetic")
	if err != nil {
		t.Fatal(err)
	}
	old := quotaTestBinding("old", 1)
	newBinding := quotaTestBinding("new", 2)
	newBinding.Workspace = workspace
	path := newQuotaTestPath(t)
	mustWriteQuotaBindings(t, path, []Binding{old, newBinding})
	loaded, err := ReadBindings(path)
	if err != nil || len(loaded) != 2 {
		t.Fatalf("ReadBindings count=%d err=%v", len(loaded), err)
	}
	if loaded[0].Workspace.UserID != old.Workspace.UserID || loaded[1].Workspace.UserID != "" || loaded[1].Workspace.WorkspaceID != "ws-new" || loaded[1].Workspace.MemberID != "member-new" {
		t.Fatal("old identity or new workspace changed across restart")
	}
	raw := string(readQuotaRaw(t, path))
	for _, id := range []string{"principal-new", "app-new", "nested-new", "nested-app-new"} {
		if strings.Contains(raw, id) {
			t.Fatal("optional ID persisted in the binding")
		}
	}
}

func TestClientWorkspacePrivateFallbackLabels(t *testing.T) {
	for _, tc := range []struct{ kind, label string }{
		{"team", "Team workspace"},
		{"personal", "Personal workspace"},
		{"", "OpenDesign workspace"},
	} {
		t.Run(tc.label, func(t *testing.T) {
			body := fmt.Sprintf(`{"workspaceId":"ws-1","workspaceMemberId":"member-1","userId":"OpenDesign account","appUserId":%q,"workspaceType":%q}`, tc.label, tc.kind)
			client := testClient(func(*http.Request) (*http.Response, error) { return response(200, body), nil })
			workspace, err := client.CurrentWorkspace(context.Background(), "ctl-synthetic")
			if err != nil {
				t.Fatal(err)
			}
			if workspace.AccountLabel != "" || workspace.WorkspaceLabel != "" {
				t.Fatal("generated fallback exposed an optional identifier")
			}
		})
	}
}
