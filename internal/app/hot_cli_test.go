package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"sluice/internal/catalog"
	"sluice/internal/config"
	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/platform"
)

// hotCLIConfig is the provider-free schema-3 declaration shared by the CLI and
// doctor fixtures. Providers/accounts come only from the injected catalog and
// the private accounts document.
const hotCLIConfig = `schema_version=3
[server]
data_addr="127.0.0.1:8787"
control_addr="127.0.0.1:8788"
[endpoints.chat]
path_prefix="/chat"
model="deepseek-v4.1-flash"
[endpoints.solo]
path_prefix="/solo"
model="deepseek-v4.1-flash"
`

// hotCLIPaths writes the declaration config and seeds the synthetic key-free
// accounts the doctor fixtures project through the injected catalog.
func hotCLIPaths(t *testing.T) (string, string) {
	t.Helper()
	path, state := writeDocumentFixture(t, []byte(hotCLIConfig))
	seedAccounts(t, state, hotCLIAccounts())
	return path, state
}

// doctorCatalog is the synthetic key-free catalog the doctor CLI fixtures inject.
// It mirrors hotCatalog with a provider-level temperature body so the shared
// assembly/probe path is exercised without any real provider.
func doctorCatalog() []catalog.Template {
	templates := hotCatalog()
	templates[0].Body = map[string]json.RawMessage{"temperature": json.RawMessage("0.5")}
	return templates
}

func TestHotInitAndIntegrate(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	isolateTestHome(t, filepath.Join(root, "home"))
	path, state := filepath.Join(root, "cfg", "config.toml"), filepath.Join(root, "state")
	flags := []string{"--config", path, "--state-dir", state}
	code, _, stderr := runCLIWithPrivacyContainer(t, root, append(flags, "init")...)
	if code != 0 {
		t.Fatal(code, stderr)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.ParseLoaded(raw)
	if err != nil {
		t.Fatal("init must emit new valid format", err)
	}
	ps, eps := cfg.Graph.Providers(), cfg.Graph.Endpoints()
	if cfg.SchemaVersion != 4 || len(ps) != 0 || len(eps) != 0 {
		t.Fatal("schema4 template must be server-only")
	}
	blob, err := openCodeRoutingFragmentJSON(cfg, filepath.Join(state, platform.SecretDataToken), "1")
	var fragment openCodeFragment
	if err != nil || json.Unmarshal(blob, &fragment) != nil || len(fragment.Provider) != 1 || len(fragment.Provider["sluice"].Models) != 0 || bytes.Contains(blob, []byte(`"variants"`)) {
		t.Fatal("init fragment contract")
	}
	if doc, err := credentials.ReadRouter(filepath.Join(state, "router.json")); err != nil || len(doc.Models) != 0 || len(doc.Providers) != 0 || len(doc.Links) != 0 {
		t.Fatal("init router is not empty", err)
	}
	if code, _, stderr = runCLI(t, append(flags, "config", "check")...); code != 0 {
		t.Fatal(code, stderr)
	}
	before := map[string][]byte{path: raw}
	for _, name := range []string{platform.SecretDataToken, platform.SecretControlToken, platform.SecretSessionHMACKey} {
		p := filepath.Join(state, name)
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		before[p] = b
		fi, err := os.Stat(p)
		if err != nil || fi.Mode().Perm()&0077 != 0 {
			t.Fatal("secret not private")
		}
	}
	if code, _, stderr = runCLIWithPrivacyContainer(t, root, append(flags, "init")...); code != 0 {
		t.Fatal(code, stderr)
	}
	for p, b := range before {
		after, err := os.ReadFile(p)
		if err != nil || !bytes.Equal(b, after) {
			t.Fatal("init overwrote existing file")
		}
	}
	for _, p := range []string{filepath.Dir(path), path, state} {
		fi, err := os.Stat(p)
		if err != nil || fi.Mode().Perm()&0077 != 0 {
			t.Fatal("init path is not private")
		}
	}
	if _, err := os.Stat(filepath.Join(state, platform.DatabaseName)); !os.IsNotExist(err) {
		t.Fatal("init created DB")
	}
}

func TestHotCLIReadOnlyCandidate(t *testing.T) {
	path, state := hotCLIPaths(t)
	t.Setenv("HOT_CLI_A", "SECRET_SENTINEL")
	t.Setenv("HOT_CLI_B", "")
	deps := cliDeps{controlFetch: func(context.Context, string, string) ([]byte, error) {
		t.Fatal("candidate contacted Core")
		return nil, nil
	}, probeTransport: roundTripFunc(func(*http.Request) (*http.Response, error) { t.Fatal("candidate contacted provider"); return nil, nil })}
	for _, cmd := range [][]string{{"config", "check"}, {"integrate", "opencode", "--print"}, {"provider", "list", "--json"}} {
		code, out, stderr := runCLIWithDeps(t, deps, append([]string{"--config", path, "--state-dir", state}, cmd...)...)
		if code != 0 {
			t.Fatalf("%v: %d %s", cmd, code, stderr)
		}
		for _, s := range []string{"SECRET_SENTINEL", "HOT_CLI_A", "HOT_CLI_B", "current", "selected", "variants", "display_name", "offerings", "registry"} {
			if strings.Contains(out, s) {
				t.Fatalf("%v leaked %s", cmd, s)
			}
		}
		if cmd[0] == "integrate" {
			var f openCodeFragment
			if json.Unmarshal([]byte(out), &f) != nil || len(f.Provider) != 1 {
				t.Fatal("fragment shape")
			}
			for id, limit := range map[string]openCodeLimit{"chat": {Context: 1000000, Output: 384000}, "solo": {Context: 1000000, Output: 384000}} {
				p := f.Provider["sluice"]
				if p.Name != "Sluice" || p.NPM != "@ai-sdk/openai-compatible" || p.Options.BaseURL != "http://127.0.0.1:8787/v1" || p.Options.APIKey != "{file:"+filepath.Join(state, platform.SecretDataToken)+"}" || len(p.Models) != 2 || p.Models[id].Limit != limit {
					t.Fatal("endpoint fragment/minimum limit", p)
				}
			}
		}
		if cmd[0] == "provider" {
			if !strings.Contains(out, "DeepSeek") || !strings.Contains(out, "1000000") || !strings.Contains(out, `"verified": false`) {
				t.Fatal("provider facts missing", out)
			}
		}
	}
	if _, err := os.Stat(filepath.Join(state, platform.DatabaseName)); !os.IsNotExist(err) {
		t.Fatal("readonly command opened state")
	}
}

func TestHotDoctorOfflineAndLive(t *testing.T) {
	for _, filter := range []string{"", "a"} {
		t.Run("filter="+filter, func(t *testing.T) {
			path, state := hotCLIPaths(t)
			t.Setenv("HOT_CLI_A", "SECRET_SENTINEL_A")
			t.Setenv("HOT_CLI_B", "SECRET_SENTINEL_B")
			calls := map[string]int{}
			deps := cliDeps{probeTransport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				calls[req.URL.Host]++
				if req.GetBody != nil {
					t.Error("probe permits replay")
				}
				deadline, ok := req.Context().Deadline()
				if !ok || deadline.IsZero() {
					t.Error("probe has no deadline")
				}
				raw, _ := io.ReadAll(req.Body)
				var b map[string]any
				_ = json.Unmarshal(raw, &b)
				model := "model-b"
				key := "SECRET_SENTINEL_B"
				if req.URL.Host == "a.example.invalid" {
					model = "model-a"
					key = "SECRET_SENTINEL_A"
					if req.Header.Get("X-Session") != liveProbeSession || b["temperature"] != 0.5 {
						t.Error("shared assembly/session not applied")
					}
				}
				if req.Method != "POST" || req.URL.Path != "/v1/chat/completions" || b["model"] != model || b["max_tokens"] != float64(1) || b["stream"] != false || req.Header.Get("Authorization") != "Bearer "+key {
					t.Error("wrong probe spec")
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("RAW_RESPONSE_SENTINEL")), Header: http.Header{}, Request: req}, nil
			})}
			flags := []string{"--config", path, "--state-dir", state}
			code, out, stderr := runCLIWithDeps(t, deps, append(flags, "doctor", "--json")...)
			if code != 0 || len(calls) != 0 || !strings.Contains(out, "locally_available") {
				t.Fatal(code, out, stderr)
			}
			args := append(flags, "doctor", "--live", "--json")
			if filter != "" {
				args = append(args, "--provider", filter)
			}
			code, out, stderr = runCLIWithDeps(t, deps, args...)
			if code != 0 {
				t.Fatal(code, out, stderr)
			}
			want := 2
			if filter != "" {
				want = 1
			}
			if len(calls) != want {
				t.Fatal("provider filter", calls)
			}
			for _, n := range calls {
				if n != 1 {
					t.Fatal("retry", calls)
				}
			}
			for _, secret := range []string{"SECRET_SENTINEL_A", "SECRET_SENTINEL_B", "RAW_RESPONSE_SENTINEL"} {
				if strings.Contains(out+stderr, secret) {
					t.Fatal("leak")
				}
			}
			if _, err := os.Stat(filepath.Join(state, platform.DatabaseName)); !os.IsNotExist(err) {
				t.Fatal("doctor opened or created Core state")
			}
		})
	}
}

// Removing the effective-body guard must allow unsafe configuration to reach
// this fake transport; validating the original synthetic body is insufficient.
func TestHotDoctorEffectiveProbeBudget(t *testing.T) {
	type budgetCase struct {
		name, provider, model string
		safe                  bool
	}
	cases := []budgetCase{
		{"default", "", "", true},
		{"provider_one", `1`, "", true},
		{"model_one", "", `1`, true},
		{"provider_large", `8192`, "", false},
		{"model_large", "", `8192`, false},
		{"model_priority_safe", `8192`, `1`, true},
		{"provider_conflict", "completion", "", false},
		{"model_conflict", "", "completion", false},
		{"both_one", `1`, "completion", false},
	}
	for _, raw := range []string{`-1`, `0`, `92233720368547758081234567890`, `"1"`, `null`, `1.0`, `0.5`, `1e0`, `true`, `false`, `"BODY_SECRET_SENTINEL"`} {
		cases = append(cases, budgetCase{"provider_invalid_" + raw, raw, "", false}, budgetCase{"model_invalid_" + raw, "", raw, false})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			route := configured.Route{ProviderID: "a", UpstreamModel: "first", API: "openai-compatible", BaseURL: "https://a.example.invalid/v1",
				Headers:      map[string]string{"X-Session": "{session}"},
				ProviderBody: map[string]json.RawMessage{"temperature": json.RawMessage(`0.5`)},
				ModelBody:    map[string]json.RawMessage{"temperature": json.RawMessage(`0.25`)}}
			for i, raw := range []string{tc.provider, tc.model} {
				body := route.ProviderBody
				if i == 1 {
					body = route.ModelBody
				}
				if raw == "completion" {
					body["max_completion_tokens"] = json.RawMessage(`1`)
				} else if raw != "" {
					body["max_tokens"] = json.RawMessage(raw)
				}
			}
			before, err := json.Marshal(route)
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			deps := cliDeps{probeTransport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				if tc.safe {
					raw, err := io.ReadAll(req.Body)
					var body map[string]json.RawMessage
					if err != nil || json.Unmarshal(raw, &body) != nil {
						t.Fatal("invalid prepared body")
					}
					if string(body["max_tokens"]) != "1" || body["max_completion_tokens"] != nil || string(body["temperature"]) != "0.25" || string(body["model"]) != `"first"` || req.Header.Get("X-Session") != liveProbeSession || req.Header.Get("Authorization") != "Bearer KEY_SECRET_SENTINEL" {
						t.Error("safe probe did not reuse effective body and headers")
					}
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("RESPONSE_SECRET_SENTINEL")), Header: http.Header{}, Request: req}, nil
			})}
			err = probeRoute(context.Background(), deps, route, "KEY_SECRET_SENTINEL")
			if tc.safe {
				if err != nil || calls != 1 {
					t.Errorf("safe effective cap: err=%v attempts=%d, want one", err, calls)
				}
			} else {
				if calls != 0 {
					t.Errorf("unsafe effective cap reached transport: attempts=%d, want zero", calls)
				}
				if err == nil || !strings.Contains(err.Error(), "probe_budget") || !strings.Contains(err.Error(), "configuration") || !strings.Contains(err.Error(), "JSON integer 1") {
					t.Errorf("missing safe human-readable budget refusal: %v", err)
				} else if strings.Contains(err.Error(), "SENTINEL") || strings.Contains(err.Error(), "8192") || strings.Contains(err.Error(), "92233720368547758081234567890") {
					t.Error("budget diagnostic leaked body or credential content")
				}
			}
			after, err := json.Marshal(route)
			if err != nil || !bytes.Equal(before, after) {
				t.Error("probe mutated route/body/header maps")
			}
		})
	}
}

func TestHotDoctorProbeBudgetCLIAndGraphUnchanged(t *testing.T) {
	for _, tc := range []struct {
		name, provider, model string
		safe                  bool
	}{
		{"default", "", "", true},
		{"configured_one", ",max_tokens=1", "", true},
		{"provider_large", ",max_tokens=8192", "", false},
		{"model_large", "", ",max_tokens=8192", false},
		{"model_priority_safe", ",max_tokens=8192", ",max_tokens=1", true},
		{"completion_conflict", ",max_completion_tokens=1", "", false},
		{"both_one", ",max_tokens=1", ",max_completion_tokens=1", false},
		{"negative", ",max_tokens=-1", "", false},
		{"zero", ",max_tokens=0", "", false},
		{"large", ",max_tokens=9223372036854775807", "", false},
		{"string", `,max_tokens="BODY_SECRET_SENTINEL"`, "", false},
		{"decimal", ",max_tokens=0.5", "", false},
		{"boolean", ",max_tokens=true", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The probe body overlay now lives in the injected key-free template
			// catalog, not in the declaration configuration.
			root := filepath.Join(t.TempDir(), "owned-8192")
			if err := os.Mkdir(root, 0700); err != nil {
				t.Fatal(err)
			}
			path, state := filepath.Join(root, "config.toml"), filepath.Join(root, "state")
			writeConfig(t, path, hotCLIConfig)
			t.Setenv("HOT_CLI_A", "KEY_SECRET_SENTINEL")
			t.Setenv("HOT_CLI_B", "KEY_SECRET_SENTINEL_B")
			if err := platform.EnsureState(state); err != nil {
				t.Fatal(err)
			}
			seedAccounts(t, state, hotCLIAccounts())
			if err := os.WriteFile(filepath.Join(state, platform.DatabaseName), []byte("NOT_SQLITE_SELECTION_BINDING_SENTINEL"), 0600); err != nil {
				t.Fatal(err)
			}
			configBefore, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			before := map[string][]byte{path: configBefore}
			entries, err := os.ReadDir(state)
			if err != nil {
				t.Fatal(err)
			}
			for _, entry := range entries {
				p := filepath.Join(state, entry.Name())
				before[p], err = os.ReadFile(p)
				if err != nil {
					t.Fatal(err)
				}
			}
			catalogTemplates := doctorCatalog()
			body := budgetBody(tc.provider)
			for k, v := range budgetBody(tc.model) {
				body[k] = v
			}
			catalogTemplates[0].Body = body
			calls := 0
			deps := cliDeps{probeTransport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				if req.URL.Host != "a.example.invalid" {
					t.Error("probe fell back to another provider")
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("RESPONSE_SECRET_SENTINEL")), Header: http.Header{}, Request: req}, nil
			}), loadCatalog: func() ([]catalog.Template, error) { return catalogTemplates, nil }}
			for _, asJSON := range []bool{false, true} {
				calls = 0
				args := []string{"--config", path, "--state-dir", state, "doctor", "--live", "--provider", "a"}
				if asJSON {
					args = append(args, "--json")
				}
				code, out, stderr := runCLIWithDeps(t, deps, args...)
				wantCode, wantCalls := 4, 0
				if tc.safe {
					wantCode, wantCalls = 0, 1
				}
				if code != wantCode || calls != wantCalls {
					t.Errorf("code=%d attempts=%d, want code=%d attempts=%d", code, calls, wantCode, wantCalls)
				}
				if !tc.safe && (!strings.Contains(out, "probe_budget") || !strings.Contains(out, "configuration") || !strings.Contains(out, "JSON integer 1")) {
					t.Error("caller hid unsafe configuration or omitted readable reason")
				}
				if asJSON {
					var report doctorReport
					if json.Unmarshal([]byte(out), &report) != nil || len(report.Targets) != 1 || report.Targets[0].TargetID != "a" || report.Targets[0].ModelID != catalog.PublicModel {
						t.Error("report did not truthfully identify requested provider/model")
					}
				} else if !strings.Contains(out, "provider a:") {
					t.Error("human report missing provider identity")
				}
				// Sensitive content is forbidden anywhere, including displayed paths.
				for _, secret := range []string{"KEY_SECRET_SENTINEL", "BODY_SECRET_SENTINEL", "RESPONSE_SECRET_SENTINEL", "NOT_SQLITE_SELECTION_BINDING_SENTINEL"} {
					if strings.Contains(out+stderr, secret) {
						t.Errorf("doctor output leaked sensitive contents or configured budget value %q (json=%t)", secret, asJSON)
					}
				}
				// Only the exact top-level path fields may contain budget-looking
				// digits; keep every other field (including unknown JSON fields).
				numericOut := out
				if asJSON {
					var fields map[string]json.RawMessage
					if err := json.Unmarshal([]byte(out), &fields); err != nil {
						t.Fatal(err)
					}
					for key, want := range map[string]string{"config_path": path, "state_dir": state} {
						var got string
						if json.Unmarshal(fields[key], &got) != nil || got != want {
							t.Fatalf("unexpected %s: %q", key, got)
						}
						delete(fields, key)
					}
					blob, err := json.Marshal(fields)
					if err != nil {
						t.Fatal(err)
					}
					numericOut = string(blob)
				} else {
					numericOut = "\n" + out
					for _, line := range []string{"config_path: " + path, "state_dir: " + state} {
						field := "\n" + line + "\n"
						if strings.Count(numericOut, field) != 1 {
							t.Fatalf("missing or duplicate path field: %s", line)
						}
						numericOut = strings.Replace(numericOut, field, "\n", 1)
					}
				}
				for _, budget := range []string{"8192", "9223372036854775807"} {
					if strings.Contains(numericOut+stderr, budget) {
						t.Errorf("doctor output leaked configured budget %s outside path fields (json=%t)", budget, asJSON)
					}
				}
			}
			cfg, err := parseDeclarationFixture([]byte(hotCLIConfig))
			if err != nil {
				t.Fatal(err)
			}
			public, private := cfg.Graph.PublicRevision(), cfg.Graph.PrivateRevision()
			e := cliEnv{ctx: context.Background(), deps: deps}
			calls = 0
			view, err := e.doctorView(cfg, state)
			if err != nil {
				t.Fatal(err)
			}
			report := e.diagnoseRouting(cfg, path, state, view, true, "a")
			wantCalls := 0
			if tc.safe {
				wantCalls = 1
			}
			if calls != wantCalls || liveFailure(report) == tc.safe {
				t.Error("Graph diagnostic did not preserve safe/refused probe outcome")
			}
			if public != cfg.Graph.PublicRevision() || private != cfg.Graph.PrivateRevision() || len(cfg.Graph.Providers()) != 0 {
				t.Error("doctor mutated declaration configuration or defaults")
			}
			after, err := os.ReadDir(state)
			if err != nil || len(after) != len(entries) {
				t.Error("doctor created/deleted state files")
			}
			for p, b := range before {
				after, err := os.ReadFile(p)
				if err != nil || !bytes.Equal(after, b) {
					t.Error("doctor changed config/selection/binding/token state")
				}
			}
		})
	}
}

func TestHotDoctorCredentialFailures(t *testing.T) {
	for _, live := range []bool{false, true} {
		for _, asJSON := range []bool{false, true} {
			t.Run(strings.Join([]string{boolLabel(live), boolLabel(asJSON)}, "/"), func(t *testing.T) {
				path, state := hotCLIPaths(t)
				t.Setenv("HOT_CLI_A", "")
				t.Setenv("HOT_CLI_B", "")
				deps := cliDeps{probeTransport: roundTripFunc(func(*http.Request) (*http.Response, error) {
					t.Fatal("missing credential attempted HTTP")
					return nil, nil
				})}
				args := []string{"--config", path, "--state-dir", state, "doctor"}
				want := 0
				if live {
					args = append(args, "--live")
					want = 4
				}
				if asJSON {
					args = append(args, "--json")
				}
				code, out, stderr := runCLIWithDeps(t, deps, args...)
				if code != want {
					t.Fatal(code, stderr)
				}
				for _, s := range []string{"provider a", "{env:HOT_CLI_A}", "environment variable is missing or empty", "provider b", "{env:HOT_CLI_B}"} {
					if !strings.Contains(out+stderr, s) {
						t.Fatal("missing readable credential failure", s, out, stderr)
					}
				}
				if strings.Contains(out+stderr, "SECRET_SENTINEL") {
					t.Fatal("leak")
				}
			})
		}
	}
}

func boolLabel(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

func TestHotDoctorInputAndSafeTransportFailure(t *testing.T) {
	path, state := hotCLIPaths(t)
	t.Setenv("HOT_CLI_A", "SECRET_SENTINEL")
	t.Setenv("HOT_CLI_B", "SECRET_SENTINEL")
	calls := 0
	deps := cliDeps{probeTransport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		return nil, errors.New("SECRET_SENTINEL transport raw")
	})}
	for _, cmd := range [][]string{{"doctor", "--provider", "a"}, {"doctor", "--live", "--provider", "unknown"}, {"doctor", "--live", "--provider"}, {"doctor", "--live", "--provider="}, {"doctor", "--live", "--provider", "a", "--provider", "b"}, {"doctor", "--live=SECRET_SENTINEL"}} {
		code, out, stderr := runCLIWithDeps(t, deps, append([]string{"--config", path, "--state-dir", state}, cmd...)...)
		if code != 2 || out != "" || stderr == "" || calls != 0 || strings.Contains(stderr, "SECRET_SENTINEL") {
			t.Fatal(code, out, stderr, calls)
		}
	}
	code, out, stderr := runCLIWithDeps(t, deps, "--config", path, "--state-dir", state, "doctor", "--live", "--provider", "a", "--json")
	if code != 4 || calls != 1 || !strings.Contains(out, "probe_unreachable") || strings.Contains(out+stderr, "SECRET_SENTINEL") {
		t.Fatal(code, calls, out, stderr)
	}
}

func TestHotDoctorOriginalReferencesAndReadableCauses(t *testing.T) {
	for _, kind := range []string{"env", "opencode"} {
		for _, category := range []string{"missing", "invalid", "permission", "oauth"} {
			if kind == "env" && category != "missing" || kind == "file" && category == "oauth" {
				continue
			}
			t.Run(kind+"/"+category, func(t *testing.T) {
				path, state := writeDocumentFixture(t, []byte(hotCLIConfig))
				root := t.TempDir()
				auth := filepath.Join(root, "opencode", "auth.json")
				keyFile := filepath.Join(root, "key")
				ref := "{env:HOT_CLI_A}"
				reason := "environment variable is missing or empty"
				t.Setenv("HOT_CLI_A", "")
				if kind == "opencode" {
					t.Setenv("XDG_DATA_HOME", root)
					ref = "{opencode:original-selector}"
					reason = "auth file or API-key entry is missing"
					if category != "missing" {
						if err := os.MkdirAll(filepath.Dir(auth), 0700); err != nil {
							t.Fatal(err)
						}
					}
				}
				file := keyFile
				if kind == "opencode" {
					file = auth
				}
				switch category {
				case "invalid":
					reason = "credential source is invalid or does not contain a valid API key"
					if err := os.WriteFile(file, []byte("SECRET_SENTINEL invalid\nkey"), 0600); err != nil {
						t.Fatal(err)
					}
				case "permission":
					reason = "credential source is not readable or its permissions are not private"
					if err := os.WriteFile(file, []byte("SECRET_SENTINEL"), 0o644); err != nil {
						t.Fatal(err)
					}
					// Creation applies the caller's umask; the fixture must be
					// exactly group/world readable so doctor reports the mode.
					if err := os.Chmod(file, 0o644); err != nil {
						t.Fatal(err)
					}
				case "oauth":
					reason = "credential type is not supported; an API-key entry is required"
					if err := os.WriteFile(file, []byte(`{"original-selector":{"type":"oauth","access":"SECRET_SENTINEL","refresh":"SECRET_SENTINEL"}}`), 0600); err != nil {
						t.Fatal(err)
					}
				}
				if kind == "opencode" {
					seedAccounts(t, state, credentials.AccountFile{Version: 1, Accounts: []credentials.Account{
						{ID: "a", Provider: "prof-a", Auth: credentials.AccountAuth{Type: credentials.AuthTypeOpenCode, Ref: "original-selector"}},
						{ID: "b", Provider: "prof-b", Auth: credentials.AccountAuth{Type: credentials.AuthTypeEnv, Env: "HOT_CLI_B"}},
					}, Retired: []string{}})
				} else {
					seedAccounts(t, state, hotCLIAccounts())
				}
				t.Setenv("HOT_CLI_B", "")
				for _, live := range []bool{false, true} {
					for _, asJSON := range []bool{false, true} {
						calls := 0
						deps := cliDeps{probeTransport: roundTripFunc(func(*http.Request) (*http.Response, error) { calls++; return nil, errors.New("SECRET_SENTINEL") })}
						args := []string{"--config", path, "--state-dir", state, "doctor"}
						want := 0
						if live {
							args = append(args, "--live")
							want = 4
						}
						if asJSON {
							args = append(args, "--json")
						}
						code, out, stderr := runCLIWithDeps(t, deps, args...)
						if code != want || calls != 0 {
							t.Fatal(code, calls, out, stderr)
						}
						for _, s := range []string{"provider a", ref, reason} {
							if !strings.Contains(out+stderr, s) {
								t.Fatal("incomplete credential diagnostic", s, out, stderr)
							}
						}
						if strings.Contains(out+stderr, "SECRET_SENTINEL") {
							t.Fatal("credential content leaked")
						}
					}
				}
			})
		}
	}
}

type hotProbeBody struct {
	read, closed int
	fail         bool
}

func (b *hotProbeBody) Read(p []byte) (int, error) {
	if b.fail {
		return 0, errors.New("SECRET_SENTINEL")
	}
	for i := range p {
		p[i] = 'x'
	}
	b.read += len(p)
	return len(p), nil
}
func (b *hotProbeBody) Close() error { b.closed++; return nil }

func TestHotDoctorProbeBoundsNoRedirectOrStateWrites(t *testing.T) {
	for _, status := range []int{200, 302, 500, 0} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			path, state := hotCLIPaths(t)
			t.Setenv("HOT_CLI_A", "SECRET_SENTINEL")
			t.Setenv("HOT_CLI_B", "")
			if err := platform.EnsureState(state); err != nil {
				t.Fatal(err)
			}
			db := filepath.Join(state, platform.DatabaseName)
			if err := os.WriteFile(db, []byte("NOT_SQLITE_SELECTION_BINDING_SENTINEL"), 0600); err != nil {
				t.Fatal(err)
			}
			before := map[string][]byte{}
			entries, _ := os.ReadDir(state)
			for _, e := range entries {
				p := filepath.Join(state, e.Name())
				before[p], _ = os.ReadFile(p)
			}
			calls := 0
			body := &hotProbeBody{fail: status == 0}
			deps := cliDeps{probeTransport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				deadline, ok := req.Context().Deadline()
				left := time.Until(deadline)
				if !ok || left <= 0 || left > 30*time.Second || req.GetBody != nil {
					t.Error("unbounded/replayable probe")
				}
				code := status
				if code == 0 {
					code = 200
				}
				return &http.Response{StatusCode: code, Header: http.Header{"Location": []string{"https://b.example.invalid/v1/chat/completions"}}, Body: body, Request: req}, nil
			})}
			code, out, stderr := runCLIWithDeps(t, deps, "--config", path, "--state-dir", state, "doctor", "--live", "--provider", "a", "--json")
			want := 4
			if status == 200 {
				want = 0
			}
			if code != want || calls != 1 || body.closed != 1 || (status != 0 && body.read != 64<<10) {
				t.Fatal(code, calls, body)
			}
			if strings.Contains(out+stderr, "SECRET_SENTINEL") {
				t.Fatal("probe secret leaked")
			}
			after, _ := os.ReadDir(state)
			if len(after) != len(entries) {
				t.Fatal("doctor created state files")
			}
			for p, b := range before {
				a, err := os.ReadFile(p)
				if err != nil || !bytes.Equal(a, b) {
					t.Fatal("doctor changed state")
				}
			}
		})
	}
}

type hotForeignError struct{}

func (hotForeignError) Error() string { panic("foreign Error called") }
func (hotForeignError) As(any) bool   { panic("foreign As called") }
func (hotForeignError) Unwrap() error { panic("foreign Unwrap called") }

func TestHotCLITypedSafeErrors(t *testing.T) {
	var stderr bytes.Buffer
	e := cliEnv{stderr: &stderr}
	if e.failConfig(&config.Error{Code: config.CodeInvalidSchema, Detail: "providers.a.models.z.limit.output: must be positive"}) != 2 || !strings.Contains(stderr.String(), "limit.output: must be positive") {
		t.Fatal(stderr.String())
	}
	stderr.Reset()
	if e.failPlatform(&platform.Error{Code: platform.CodeUnsafePath, Detail: "state path is not a directory"}) != 3 || !strings.Contains(stderr.String(), "state path is not a directory") {
		t.Fatal(stderr.String())
	}
	stderr.Reset()
	e.failConfig(hotForeignError{})
	e.failPlatform(hotForeignError{})
	if strings.Contains(stderr.String(), "SECRET_SENTINEL") {
		t.Fatal("leak")
	}
	stderr.Reset()
	e.failConfig(&config.Error{Code: config.CodeInvalidSchema, Detail: strings.Repeat("x", 10000) + "\x1b\n"})
	if stderr.Len() > 8300 || strings.ContainsAny(stderr.String()[:stderr.Len()-1], "\x1b\n") {
		t.Fatal("unbounded/unsafe detail")
	}
}

func TestHotCLIReferenceOnlyNoCredentialFileReads(t *testing.T) {
	root := t.TempDir()
	auth := filepath.Join(root, "auth.json")
	key := filepath.Join(root, "key")
	if err := os.WriteFile(auth, []byte("SECRET_SENTINEL malformed auth"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(key, []byte("SECRET_SENTINEL malformed key\nvalue"), 0644); err != nil {
		t.Fatal(err)
	}
	path, state := writeDocumentFixture(t, []byte(hotCLIConfig))
	// The references live in the private accounts document; no read-only command
	// may resolve them. The paths/detail below are sentinels only.
	seedAccounts(t, state, credentials.AccountFile{Version: 1, Accounts: []credentials.Account{
		{ID: "a", Provider: "prof-a", Auth: credentials.AccountAuth{Type: credentials.AuthTypeOpenCode, Ref: "original-id"}},
		{ID: "b", Provider: "prof-b", Auth: credentials.AccountAuth{Type: credentials.AuthTypeEnv, Env: "HOT_CLI_B"}},
	}, Retired: []string{}})
	for _, cmd := range [][]string{{"config", "check"}, {"provider", "list", "--json"}, {"integrate", "opencode", "--print"}} {
		code, out, stderr := runCLIWithDeps(t, cliDeps{loadCatalog: func() ([]catalog.Template, error) { return hotCatalog(), nil }}, append([]string{"--config", path, "--state-dir", state}, cmd...)...)
		if code != 0 || strings.Contains(out+stderr, "SECRET_SENTINEL") || strings.Contains(out+stderr, "original-id") || strings.Contains(out+stderr, auth) || strings.Contains(out+stderr, key) {
			t.Fatal("reference-only command observed/leaked credentials", cmd, code, out, stderr)
		}
	}
	if _, err := os.Stat(filepath.Join(state, platform.DatabaseName)); !os.IsNotExist(err) {
		t.Fatal("read-only command opened state")
	}
}

func TestHotCLIRejectLegacyConfigurationWithoutIO(t *testing.T) {
	for _, raw := range []string{cliTestConfigTOML, strings.Replace(hotCLIConfig, "schema_version=3", "schema_version=2", 1)} {
		path, state := writeDocumentFixture(t, []byte(raw))
		deps := cliDeps{controlFetch: func(context.Context, string, string) ([]byte, error) {
			t.Fatal("legacy config contacted Core")
			return nil, nil
		}, probeTransport: roundTripFunc(func(*http.Request) (*http.Response, error) { t.Fatal("legacy config probed upstream"); return nil, nil })}
		for _, cmd := range [][]string{{"config", "check"}, {"integrate", "opencode", "--print"}, {"doctor", "--json"}, {"doctor", "--live"}} {
			code, out, stderr := runCLIWithDeps(t, deps, append([]string{"--config", path, "--state-dir", state}, cmd...)...)
			if code != 2 || out != "" || !strings.Contains(stderr, "config_invalid_schema") {
				t.Fatal("legacy config accepted", cmd, code, out, stderr)
			}
		}
		if _, err := os.Stat(state); !os.IsNotExist(err) {
			t.Fatal("legacy config created state")
		}
	}
}

// budgetBody converts a ",key=jsonvalue" overlay suffix into the template body
// map the doctor probe fixtures inject.
func budgetBody(s string) map[string]json.RawMessage {
	body := map[string]json.RawMessage{}
	for _, part := range strings.Split(strings.TrimPrefix(s, ","), ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		key, value, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		body[key] = json.RawMessage(value)
	}
	return body
}

// P2 regression: doctor must not conflate a malformed, insecure or
// unknown-template accounts document with the legitimate zero-account view. A
// missing or empty document stays a clean zero-target success (exit 0); any
// other document exits nonzero with no probe and no secret echo. The
// account-backed View is read exactly once.
func TestHotDoctorRejectsBadAccountsWithoutProbeOrLeak(t *testing.T) {
	const sentinel = "HOT_DOCTOR_ACCOUNTS_SENTINEL"
	insecure := []byte(`{"version":1,"models":[],"providers":[{"id":"a","preset":"prof-a","auth":{"type":"env","env":"` + sentinel + `"},"models":[]}],"links":[],"retired":{"providers":[]}}`)
	malformed := insecure[:len(insecure)-1]
	unknown := bytes.Replace(insecure, []byte(`"preset":"prof-a"`), []byte(`"preset":"not-a-template"`), 1)
	for _, tc := range []struct {
		name     string
		write    bool
		content  []byte
		mode     os.FileMode
		wantExit int
	}{
		{"zero accounts", false, nil, 0, ExitSuccess},
		{"malformed", true, malformed, 0o600, ExitUnavailable},
		{"insecure", true, insecure, 0o644, ExitUnavailable},
		{"unknown template", true, unknown, 0o600, ExitUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, state := writeDocumentFixture(t, []byte(hotCLIConfig))
			if tc.write {
				if err := os.MkdirAll(state, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(state, "router.json"), tc.content, tc.mode); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(filepath.Join(state, "router.json"), tc.mode); err != nil {
					t.Fatal(err)
				}
			}
			calls, loads := 0, 0
			deps := cliDeps{
				probeTransport: roundTripFunc(func(*http.Request) (*http.Response, error) {
					calls++
					return nil, errors.New("must not probe")
				}),
				loadCatalog: func() ([]catalog.Template, error) { loads++; return doctorCatalog(), nil },
			}
			code, out, stderr := runCLIWithDeps(t, deps, "--config", path, "--state-dir", state, "doctor", "--live", "--json")
			if code != tc.wantExit {
				t.Fatalf("exit=%d want=%d stderr=%s", code, tc.wantExit, stderr)
			}
			if calls != 0 || loads != 1 {
				t.Fatalf("calls=%d loads=%d", calls, loads)
			}
			if strings.Contains(out+stderr, sentinel) || strings.Contains(out+stderr, "HOT_CLI_A") {
				t.Fatal("account content leaked")
			}
			if tc.wantExit == ExitSuccess {
				var report doctorReport
				if out == "" || json.Unmarshal([]byte(out), &report) != nil || len(report.Targets) != 0 {
					t.Fatalf("zero-account doctor not a clean empty success: %q", out)
				}
			} else if out != "" {
				t.Fatalf("bad accounts produced a report: %q", out)
			}
		})
	}
}

// P2 regression: the filter and the diagnostics projection share one
// account-backed View, so a provider-filtered doctor run reads the accounts
// document exactly once.
func TestHotDoctorLoadsAccountsOnceForFilter(t *testing.T) {
	path, state := hotCLIPaths(t)
	t.Setenv("HOT_CLI_A", "HOT_CLI_SENTINEL")
	t.Setenv("HOT_CLI_B", "HOT_CLI_SENTINEL")
	loads, calls := 0, 0
	deps := cliDeps{
		probeTransport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			calls++
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("{}")), Header: http.Header{}}, nil
		}),
		loadCatalog: func() ([]catalog.Template, error) { loads++; return doctorCatalog(), nil },
	}
	code, out, stderr := runCLIWithDeps(t, deps, "--config", path, "--state-dir", state, "doctor", "--live", "--provider", "a", "--json")
	if code != ExitSuccess || loads != 1 || calls != 1 {
		t.Fatalf("code=%d loads=%d calls=%d out=%s stderr=%s", code, loads, calls, out, stderr)
	}
}
