package app

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sluice/internal/catalog"
	"strings"
	"syscall"
	"testing"

	"sluice/internal/credentials"
	"sluice/internal/gateway"
	"sluice/internal/platform"
	"sluice/internal/store"
)

// Removing startup explanations must fail at the real pre-listen boundary.
func TestFollowupServePlatformReasons(t *testing.T) {
	for _, tc := range []struct{ name, code, reason string }{
		{"unsafe", platform.CodeUnsafePath, "safe directory"},
		{"permissions", platform.CodeInsecurePermissions, "permissions or ownership"},
		{"locked", platform.CodeLocked, "another router instance"},
		{"missing_secret", platform.CodeStateSecretMissing, "missing or invalid"},
		{"invalid_secret", platform.CodeStateSecretMissing, "missing or invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task6PrivateHome(t)
			state := filepath.Join(t.TempDir(), "PATH_PRIVATE_SENTINEL")
			switch tc.name {
			case "unsafe":
				if err := os.WriteFile(state, []byte("FILE_PRIVATE_SENTINEL"), 0600); err != nil {
					t.Fatal(err)
				}
			case "permissions":
				if runtime.GOOS == "windows" {
					t.Skip("Unix mode fixture; Windows ownership/ACL policy has separate native tests")
				}
				if err := os.Mkdir(state, 0o755); err != nil {
					t.Fatal(err)
				}
				// Creation applies the caller's umask; this fixture must have the
				// exact permissive mode the startup guard rejects.
				if err := os.Chmod(state, 0o755); err != nil {
					t.Fatal(err)
				}
			case "locked", "invalid_secret":
				if err := platform.EnsureState(state); err != nil {
					t.Fatal(err)
				}
				if tc.name == "locked" {
					release, err := platform.AcquireLock(state)
					if err != nil {
						t.Fatal(err)
					}
					defer release()
				} else {
					if err := os.WriteFile(filepath.Join(state, platform.SecretDataToken), []byte("SECRET_PRIVATE_SENTINEL"), 0600); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(state, platform.DatabaseName), []byte("DB_PRIVATE_SENTINEL"), 0600); err != nil {
						t.Fatal(err)
					}
				}
			case "missing_secret":
				if err := platform.EnsurePrivateDir(state); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(state, platform.DatabaseName), []byte("DB_PRIVATE_SENTINEL"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			before := diagnosticStateFiles(t, state)
			var stderr bytes.Buffer
			listens := 0
			r := &serveRuntime{loaded: hotConfig(t), stateDir: state, stdout: io.Discard, stderr: &stderr, listen: func(string, string) (net.Listener, error) { listens++; return nil, errors.New("unexpected listen") }}
			if code := r.run(context.Background()); code != ExitUnavailable || listens != 0 {
				t.Fatalf("code=%d listens=%d", code, listens)
			}
			if !strings.Contains(stderr.String(), tc.code) || !strings.Contains(stderr.String(), tc.reason) {
				t.Errorf("missing safe category/reason: %q", stderr.String())
			}
			if strings.Contains(stderr.String(), "PRIVATE_SENTINEL") || len(stderr.String()) > 1024 {
				t.Errorf("unbounded/private startup output: %q", stderr.String())
			}
			if after := diagnosticStateFiles(t, state); !reflect.DeepEqual(before, after) {
				t.Fatal("refusal changed existing database/sidecars/secrets")
			}
		})
	}
}

type diagnosticFile struct {
	Data   string
	Mode   os.FileMode
	Exists bool
}

func diagnosticStateFiles(t *testing.T, state string) map[string]diagnosticFile {
	t.Helper()
	out := map[string]diagnosticFile{}
	for _, name := range []string{platform.DatabaseName, platform.DatabaseName + "-wal", platform.DatabaseName + "-shm", platform.DatabaseName + "-journal", platform.SecretDataToken, platform.SecretControlToken, platform.SecretSessionHMACKey} {
		path := filepath.Join(state, name)
		info, err := os.Stat(path)
		if os.IsNotExist(err) || errors.Is(err, syscall.ENOTDIR) {
			out[name] = diagnosticFile{}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		out[name] = diagnosticFile{string(raw), info.Mode(), true}
	}
	return out
}

// Store.Open must refuse both closed DBs and actual live WAL without mutation.
func TestFollowupServeStoreRefusalReasons(t *testing.T) {
	for _, live := range []bool{false, true} {
		for _, tc := range []struct{ name, stmt, code string }{
			{"checksum", `UPDATE schema_migrations SET checksum=printf('%064d',0)`, store.CodeSchemaChecksumMismatch},
			{"newer", `UPDATE schema_migrations SET version=999 WHERE version=(SELECT MAX(version) FROM schema_migrations)`, store.CodeSchemaTooNew},
			{"surface", `ALTER TABLE session_bindings RENAME COLUMN provider_id TO target_id`, store.CodeSchemaMalformed},
		} {
			t.Run(fmt.Sprintf("%s/live=%t", tc.name, live), func(t *testing.T) {
				task6PrivateHome(t)
				state := filepath.Join(t.TempDir(), "state")
				if err := platform.EnsureState(state); err != nil {
					t.Fatal(err)
				}
				path := filepath.Join(state, platform.DatabaseName)
				st, err := store.Open(path)
				if err != nil {
					t.Fatal(err)
				}
				defer st.Close()
				if !live {
					if err := st.Close(); err != nil {
						t.Fatal(err)
					}
				}
				db, err := sql.Open("sqlite", path)
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				if !live {
					if _, err := db.Exec(`PRAGMA journal_mode=DELETE`); err != nil {
						t.Fatal(err)
					}
				}
				if _, err := db.Exec(tc.stmt); err != nil {
					t.Fatal(err)
				}
				if !live {
					if err := db.Close(); err != nil {
						t.Fatal(err)
					}
				}
				writeTestRouter(t, state, hotConfig(t), catalog.Builtins(), credentials.AccountFile{Version: 1, Accounts: []credentials.Account{}, Retired: []string{}})
				before := diagnosticStateFiles(t, state)
				if live && len(before[platform.DatabaseName+"-wal"].Data) == 0 {
					t.Fatal("not a real WAL fixture")
				}
				var stderr bytes.Buffer
				listens := 0
				r := &serveRuntime{loaded: hotConfig(t), stateDir: state, stdout: io.Discard, stderr: &stderr, listen: func(string, string) (net.Listener, error) { listens++; return nil, errors.New("unexpected listen") }}
				if code := r.run(context.Background()); code != ExitUnavailable || listens != 0 {
					t.Fatalf("code=%d listens=%d", code, listens)
				}
				for _, want := range []string{tc.code, "incompatible or corrupted", "no supported in-place migration", "preserve the existing state", "separate fresh state directory"} {
					if !strings.Contains(stderr.String(), want) {
						t.Errorf("missing %q: %q", want, stderr.String())
					}
				}
				if !reflect.DeepEqual(before, diagnosticStateFiles(t, state)) {
					t.Fatal("serve refusal mutated DB/sidecars/secrets")
				}
				release, err := platform.AcquireLock(state)
				if err != nil {
					t.Fatal("startup leaked lock", err)
				}
				release()
			})
		}
	}
}

func TestFollowupStartupFormattersNeverForwardDetail(t *testing.T) {
	for _, err := range []error{
		&platform.Error{Code: platform.CodeInsecurePermissions, Detail: strings.Repeat("RAW_SECRET_PRIVATE_SENTINEL\x1b\n", 1000)},
		&platform.Error{Code: platform.CodeUnsafePath, Detail: "RAW_SECRET_PRIVATE_SENTINEL"},
		&store.Error{Code: store.CodeSchemaChecksumMismatch, Detail: "RAW_SECRET_PRIVATE_SENTINEL"},
		errors.New("RAW_SECRET_PRIVATE_SENTINEL"),
		hotForeignError{},
		(*platform.Error)(nil), (*store.Error)(nil),
	} {
		var stderr bytes.Buffer
		r := &serveRuntime{stderr: &stderr}
		if r.failPlatform(err) != ExitUnavailable || r.failStore(err) != ExitUnavailable {
			t.Fatal("exit code changed")
		}
		if strings.Contains(stderr.String(), "PRIVATE_SENTINEL") || strings.ContainsAny(stderr.String(), "\x1b\r") || len(stderr.String()) > 1024 {
			t.Fatal("formatter disclosed raw detail")
		}
	}
}

// Dropping the owned reason, or forwarding Detail, must fail on the actual HTTP
// rejection. Every fixture reaches real validation, not a replacement validator.
func TestFollowupLocalValidationReasons(t *testing.T) {
	tests := []struct{ name, fields, messages, code, message string }{
		{"n", `,"n":2`, "", "unsupported_parameter", "n must be omitted or 1"},
		{"n_null", `,"n":null`, "", "unsupported_parameter", "n must be omitted or 1"},
		{"cap_conflict", `,"max_tokens":1,"max_completion_tokens":2`, "", "conflicting_max_tokens", "max_tokens and max_completion_tokens cannot both be set"},
		{"selected_limit", `,"max_tokens":384001`, "", "invalid_request", "the effective output token limit must be a positive integer within the selected model's output limit"},
		{"completion_limit", `,"max_completion_tokens":384001`, "", "invalid_request", "the effective output token limit must be a positive integer within the selected model's output limit"},
		{"cap_type", `,"max_tokens":"CAP_PRIVATE_SENTINEL"`, "", "invalid_request", "the effective output token limit must be a positive integer within the selected model's output limit"},
		{"cap_zero", `,"max_tokens":0`, "", "invalid_request", "the effective output token limit must be a positive integer within the selected model's output limit"},
		{"reasoning_collision", "", `[{"role":"assistant","content":"MSG_PRIVATE_SENTINEL","reasoning_content":"REASON_PRIVATE_SENTINEL","reasoning":"VENDOR_PRIVATE_SENTINEL"},{"role":"user","content":"MSG_PRIVATE_SENTINEL"}]`, "invalid_request", "assistant reasoning_content conflicts with the selected provider's reasoning field"},
		{"unknown_stream_options", `,"stream_options":"OPTIONS_PRIVATE_SENTINEL"`, "", "invalid_request", "the request could not be completed"},
		{"unknown_role", "", `[{"role":"ROLE_PRIVATE_SENTINEL","content":"MSG_PRIVATE_SENTINEL"}]`, "invalid_messages", "the request could not be completed"},
		{"unknown_tool_id", "", `[{"role":"assistant","content":null,"tool_calls":[{"id":"ID_PRIVATE_SENTINEL","type":"function","function":{"name":"FN_PRIVATE_SENTINEL","arguments":"ARGS_PRIVATE_SENTINEL"}}]},{"role":"tool","tool_call_id":"WRONG_ID_PRIVATE_SENTINEL","content":"RESULT_PRIVATE_SENTINEL"}]`, "invalid_tool_history", "the request could not be completed"},
	}
	for _, field := range []string{"provider", "models", "route", "transforms", "plugins", "base_url", "api_key"} {
		tests = append(tests, struct{ name, fields, messages, code, message string }{field, `,"` + field + `":"BYPASS_PRIVATE_SENTINEL"`, "", "unsupported_parameter", "routing override fields are not allowed"})
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			credentialCalls, attempts := 0, 0
			d, st, _, _, runtime := hotHarnessRT(t, seams{
				resolveCredential: func(context.Context, credentials.Ref) (string, error) {
					credentialCalls++
					return "KEY_PRIVATE_SENTINEL", nil
				},
				roundTrip: hotRoundTripFunc(func(*http.Request) (*http.Response, error) {
					attempts++
					return hotResponse(500, `{"error":{"message":"PROVIDER_PRIVATE_SENTINEL"}}`), nil
				}),
			})
			h := &dataHandler{runtime: runtime, dispatcher: d, hostPort: "127.0.0.1:8787", token: "TOKEN_PRIVATE_SENTINEL", limiter: gateway.NewLimiter(8)}
			messages := tc.messages
			if messages == "" {
				messages = `[{"role":"user","content":"MSG_PRIVATE_SENTINEL"}]`
			}
			body := `{"model":"deepseek","messages":` + messages + tc.fields + `}`
			w := configuredRequest(h, "POST", "/v1/chat/completions", "TOKEN_PRIVATE_SENTINEL", body)
			var envelope map[string]map[string]string
			if json.Unmarshal(w.Body.Bytes(), &envelope) != nil || w.Code != 400 || w.Header().Get("Content-Type") != "application/json" {
				t.Fatalf("HTTP contract changed: %d %s", w.Code, w.Body.String())
			}
			want := map[string]map[string]string{"error": {"code": tc.code, "message": tc.message, "request_id": ""}}
			if !reflect.DeepEqual(envelope, want) {
				t.Errorf("wrong bounded reason/shape: %s", w.Body.String())
			}
			if strings.Contains(w.Body.String(), "PRIVATE_SENTINEL") {
				t.Error("private request/provider data in local error")
			}
			data, err := st.ReadRoutingSnapshot(context.Background(), 0)
			if err != nil || data.SessionsTotal != 0 || data.RequestsRetainedTotal != 0 || credentialCalls != 0 || attempts != 0 {
				t.Fatalf("rejection dispatched or wrote durable admission: credentials=%d attempts=%d data=%+v err=%v", credentialCalls, attempts, data, err)
			}
		})
	}
}

func TestFollowupLocalValidationNeverUsesArbitraryDetail(t *testing.T) {
	for _, code := range []string{"invalid_request", "unsupported_parameter", "invalid_messages", "invalid_tool_history"} {
		for _, detail := range []string{"RAW_PRIVATE_SENTINEL\x1b\n", "n must be omitted or 1", "effective output limit is invalid", "assistant reasoning fields conflict"} {
			t.Run(code+"/"+detail, func(t *testing.T) {
				d, _, _, _ := hotHarness(t, seams{validate: func([]byte) (gateway.ValidatedRequest, error) {
					return gateway.ValidatedRequest{}, &gateway.Error{Code: code, Detail: detail}
				}})
				w := httptest.NewRecorder()
				err := hotDispatch(d, w, hotBody)
				var ae *Error
				if !errors.As(err, &ae) || ae.Message != "the request could not be completed" || ae.Code != code || ae.Status != 400 {
					t.Fatalf("detail became presentation: %#v", ae)
				}
				var envelope map[string]map[string]string
				if json.Unmarshal(w.Body.Bytes(), &envelope) != nil || envelope["error"]["message"] != "the request could not be completed" || strings.Contains(w.Body.String(), "PRIVATE_SENTINEL") {
					t.Fatal("arbitrary detail forwarded", w.Body.String())
				}
			})
		}
	}
}

// Delaying turn assignment until Begin succeeds must fail these real edge logs.
// No provider, decision or durable request exists for any rejected admission.
func TestFollowupRejectedAdmissionLogsKnownTurn(t *testing.T) {
	for _, turn := range []struct{ role, messages, want string }{
		{"user", `[{"role":"user","content":"MSG_PRIVATE_SENTINEL"}]`, "new_turn"},
		{"system", `[{"role":"system","content":"MSG_PRIVATE_SENTINEL"}]`, "new_turn"},
		{"assistant", `[{"role":"assistant","content":"MSG_PRIVATE_SENTINEL"}]`, "continuation"},
		{"tool", `[{"role":"assistant","content":null,"tool_calls":[{"id":"ID_PRIVATE_SENTINEL","type":"function","function":{"name":"FN_PRIVATE_SENTINEL","arguments":"ARGS_PRIVATE_SENTINEL"}}]},{"role":"tool","tool_call_id":"ID_PRIVATE_SENTINEL","content":"RESULT_PRIVATE_SENTINEL"}]`, "continuation"},
	} {
		for _, phase := range []struct {
			name, fields, code string
			status             int
		}{
			{"selected_validation", `,"max_tokens":384001`, "invalid_request", 400},
			{"credential", "", "credential_unavailable", 503},
			{"store_start", "", "store_unavailable", 503},
			{"store_read", "", "store_unavailable", 503},
			{"session", "", "session_required", 400},
			{"inbound_invalid", `,"n":2`, "unsupported_parameter", 400},
		} {
			t.Run(turn.role+"/"+phase.name, func(t *testing.T) {
				attempts := 0
				hooks := seams{roundTrip: hotRoundTripFunc(func(*http.Request) (*http.Response, error) { attempts++; return hotResponse(200, hotOK), nil })}
				if phase.name == "credential" {
					hooks.resolveCredential = func(context.Context, credentials.Ref) (string, error) {
						return "", errors.New("CREDENTIAL_PRIVATE_SENTINEL")
					}
				}
				if phase.name == "store_start" {
					hooks.newRequestID = func() (string, error) { return "BAD_ID_PRIVATE_SENTINEL", nil }
				}
				d, st, _, path, runtime := hotHarnessRT(t, hooks)
				var logs bytes.Buffer
				d.logger = newRequestLogger(&logs)
				if phase.name == "store_read" {
					if err := st.Close(); err != nil {
						t.Fatal(err)
					}
				}
				h := &dataHandler{runtime: runtime, dispatcher: d, hostPort: "127.0.0.1:8787", token: "TOKEN_PRIVATE_SENTINEL", limiter: gateway.NewLimiter(8), processCtx: context.Background()}
				r := httptest.NewRequest("POST", "http://127.0.0.1:8787/v1/chat/completions", strings.NewReader(`{"model":"deepseek","messages":`+turn.messages+phase.fields+`}`))
				r.RequestURI = r.URL.RequestURI()
				r.Header.Set("Content-Type", "application/json")
				r.Header.Set("Authorization", "Bearer TOKEN_PRIVATE_SENTINEL")
				if phase.name != "session" {
					r.Header.Set("X-Session-Id", "SESSION_PRIVATE_SENTINEL")
				}
				w := httptest.NewRecorder()
				h.ServeHTTP(w, r)
				var event map[string]any
				if json.Unmarshal(logs.Bytes(), &event) != nil {
					t.Fatal("missing or duplicate actual request log", logs.String())
				}
				wantTurn, wantEndpoint := turn.want, "deepseek"
				if phase.name == "inbound_invalid" {
					wantTurn = ""
					wantEndpoint = ""
				}
				if w.Code != phase.status || event["turn"] != wantTurn || event["error_code"] != phase.code || event["status"] != "failed" || event["endpoint"] != wantEndpoint {
					t.Errorf("lost known turn/classification: HTTP=%d log=%s", w.Code, logs.String())
				}
				for _, field := range []string{"provider", "upstream_model", "decision", "selection_generation", "request_id"} {
					if event[field] != "" {
						t.Errorf("fabricated %s: %v", field, event[field])
					}
				}
				for _, field := range []string{"upstream_status", "ttft_ms", "prompt_tokens", "cached_tokens", "output_tokens"} {
					if event[field] != nil {
						t.Errorf("fabricated %s: %v", field, event[field])
					}
				}
				if attempts != 0 || strings.Contains(logs.String()+w.Body.String(), "PRIVATE_SENTINEL") {
					t.Fatal("rejection dispatched or leaked private data")
				}
				// Use a separate real read-only connection, including after Store.Close.
				db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				for _, table := range []string{"session_bindings", "request_records"} {
					var count int
					if err := db.QueryRow(`SELECT count(*) FROM ` + table).Scan(&count); err != nil || count != 0 {
						t.Fatalf("rejection persisted %s: %d err=%v", table, count, err)
					}
				}
			})
		}
	}
}
