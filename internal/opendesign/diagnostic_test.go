package opendesign

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestDiagnosticTerminalStages(t *testing.T) {
	for _, tc := range []struct{ name, token, workspace, want string }{
		{"token", `{"status":"approved","controlKey":12}`, "", "token_exchange typed_decode"},
		{"framing", `{"status":"approved","status":"secret"}`, "", "token_exchange response_framing"},
		{"member_missing", "", `{"workspaceId":"secret"}`, "current_workspace member_missing"},
		{"member_conflict", "", `{"workspaceId":"secret","workspaceMemberId":"a","membership":{"workspaceMemberId":"b"}}`, "current_workspace member_conflicting_or_invalid"},
		{"shape", "", `{"membership":[]}`, "current_workspace exact_shape_or_alias"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := newFakeManagerUpstream()
			if tc.token != "" {
				u.tokenResponses[0].body = tc.token
			}
			if tc.workspace != "" {
				u.directoryResponses[0].body = tc.workspace
			}
			clock := newManagerClock(managerTestBaseTime)
			h := newManagerHarness(t, clock, u, nil)
			id := managerIdentity("diagnostic", 1, "rev-1")
			var logs []string
			h.manager.diagnostic = func(d Diagnostic) {
				// Reentry would deadlock if the callback ran under the manager lock.
				if !h.manager.mu.TryLock() {
					t.Error("diagnostic callback holds manager lock")
					return
				}
				h.manager.mu.Unlock()
				_, _ = h.manager.Status(context.Background(), id)
				logs = append(logs, d.String())
			}
			state, err := h.manager.Start(context.Background(), id)
			if err != nil {
				t.Fatal(err)
			}
			attempt := state.Attempt.ID
			clock.Advance(3 * time.Second)
			state, err = h.manager.Poll(context.Background(), id, attempt)
			if err != nil {
				t.Fatal(err)
			}
			want := `{"provider":"diagnostic","config_revision":"` + id.ConfigRevision + `","status":"error","binding_revision":"","account_label":"","workspace_label":"","attempt":null,"error_code":"invalid_response","warnings":[]}`
			body, _ := json.Marshal(state)
			if string(body) != want {
				t.Fatalf("public JSON changed: %s", body)
			}
			_, _ = h.manager.Poll(context.Background(), id, attempt)
			if len(logs) != 1 || logs[0] != "opendesign_auth_validation "+tc.want {
				t.Fatalf("logs: %v", logs)
			}
			if tc.token != "" && u.directories.Load() != 0 {
				t.Fatal("workspace requested after token failure")
			}
		})
	}
}

type diagnosticHostileError struct{}

func (diagnosticHostileError) Error() string { panic("must never format an underlying error") }

func TestDiagnosticWhitelist(t *testing.T) {
	secret := "SECRET https://private.invalid user@private.invalid"
	for _, err := range []error{diagnosticHostileError{}, errors.New(secret), fmt.Errorf("%s: %w", secret, invalidResponse(reasonMemberMissing)), &Error{Code: secret, reason: validationReason(255)}, &Error{Code: CodeInvalidResponse, reason: validationReason(255)}} {
		d := diagnosticFor(stageTokenExchange, err)
		if strings.Contains(d.String(), "SECRET") || strings.Contains(d.String(), "private") {
			t.Fatal("unsafe diagnostic")
		}
	}
	if got := (Diagnostic{stage: diagnosticStage(255), reason: validationReason(255)}).String(); got != "opendesign_auth_validation unknown unknown" {
		t.Fatal(got)
	}
	err := invalidResponse(reasonMemberMissing)
	var typed *Error
	if !errors.As(err, &typed) || err.Error() != CodeInvalidResponse || typed.Code != CodeInvalidResponse {
		t.Fatal("public error changed")
	}
}

func TestDiagnosticDiscardAndCoalesce(t *testing.T) {
	for _, workspace := range []bool{false, true} {
		for _, action := range []string{"coalesce", "cancel", "close", "stale", "expire", "caller_cancel"} {
			t.Run(fmt.Sprintf("workspace_%v/%s", workspace, action), func(t *testing.T) {
				u := newFakeManagerUpstream()
				clock := newManagerClock(managerTestBaseTime)
				h := newManagerHarness(t, clock, u, nil)
				entered, release := make(chan struct{}), make(chan struct{})
				h.manager.client = testClient(func(r *http.Request) (*http.Response, error) {
					if (!workspace && strings.HasSuffix(r.URL.Path, "/token")) || (workspace && r.URL.Path == "/api/v1/workspaces/current") {
						close(entered)
						<-release // Deliberately ignore cancellation: late invalid responses must not log.
						return response(200, `{"status":"SECRET","workspaceId":"SECRET"}`), nil
					}
					return u.RoundTrip(r)
				})
				var logs atomic.Int32
				h.manager.diagnostic = func(Diagnostic) { logs.Add(1) }
				id := managerIdentity("diagnostic", 1, "rev-1")
				state, err := h.manager.Start(context.Background(), id)
				if err != nil {
					t.Fatal(err)
				}
				attempt := state.Attempt.ID
				clock.Advance(3 * time.Second)
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				var wg sync.WaitGroup
				wg.Add(1)
				go func() { defer wg.Done(); _, _ = h.manager.Poll(ctx, id, attempt) }()
				<-entered
				switch action {
				case "coalesce":
					for i := 0; i < 8; i++ {
						wg.Add(1)
						go func() { defer wg.Done(); _, _ = h.manager.Poll(context.Background(), id, attempt) }()
					}
				case "cancel":
					_, _ = h.manager.Cancel(context.Background(), id, attempt)
				case "close":
					h.manager.Close()
				case "stale":
					_, _ = h.manager.Start(context.Background(), id)
				case "expire":
					clock.Advance(time.Hour)
				case "caller_cancel":
					cancel()
				}
				close(release)
				wg.Wait()
				want := int32(0)
				if action == "coalesce" {
					want = 1
				}
				if logs.Load() != want {
					t.Fatalf("logs=%d want=%d", logs.Load(), want)
				}
			})
		}
	}
}

func TestDiagnosticValidationGates(t *testing.T) {
	for _, tc := range []struct {
		body      string
		workspace bool
		reason    validationReason
	}{
		{`{`, false, reasonResponseFraming},
		{"{\"status\":\"\xff\"}", false, reasonResponseFraming},
		{`{"status":"pending","status":"approved"}`, false, reasonResponseFraming},
		{`{"Status":"approved"}`, false, reasonExactShapeOrAlias},
		{`{"user":[]}`, false, reasonExactShapeOrAlias},
		{`{"controlKey":42}`, false, reasonTypedDecode},
		{`{}`, false, reasonTokenStatusAndKeyMissing},
		{`{"status":null}`, false, reasonTokenStatusInvalid},
		{`{"status":12}`, false, reasonTokenStatusInvalid},
		{`{"status":"SECRET"}`, false, reasonTokenStatusUnsupported},
		{`{"status":"approved"}`, false, reasonControlKeyMissing},
		{`{"controlKey":"a","user":{"controlKey":"b"}}`, false, reasonControlKeyConflict},
		{`{"controlKey":" a"}`, false, reasonControlKeyInvalid},
		{`[]`, true, reasonExactShapeOrAlias},
		{`{"workspaceId":12}`, true, reasonTypedDecode},
		{`{}`, true, reasonWorkspaceMissing},
		{`{"workspaceId":"a","activeWorkspaceId":"b"}`, true, reasonWorkspaceInvalid},
		{`{"workspaceId":"a","workspaceMemberId":"\n"}`, true, reasonMemberInvalid},
		{`{"workspaceId":"a","workspaceMemberId":"b","userId":"x","appUserId":"y\n"}`, true, reasonUserIdentityInvalid},
	} {
		t.Run(tc.reason.String()+fmt.Sprint(tc.workspace, len(tc.body)), func(t *testing.T) {
			client := testClient(func(*http.Request) (*http.Response, error) { return response(200, tc.body), nil })
			var err error
			if tc.workspace {
				_, err = client.CurrentWorkspace(context.Background(), "synthetic-key")
			} else {
				_, err = client.Poll(context.Background(), DeviceGrant{DeviceID: "synthetic", DeviceSecret: "synthetic"})
			}
			var typed *Error
			if !errors.As(err, &typed) || typed.Code != CodeInvalidResponse || typed.reason != tc.reason {
				t.Fatalf("wrong fixed reason: %v", diagnosticFor(stageTokenExchange, err))
			}
		})
	}
}
