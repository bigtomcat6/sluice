package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pelletier/go-toml/v2"

	"sluice/internal/catalog"
	"sluice/internal/config"
	"sluice/internal/configured"
	"sluice/internal/control"
	"sluice/internal/credentials"
	"sluice/internal/gateway"
	"sluice/internal/outbound/outboundtest"
	"sluice/internal/platform"
	"sluice/internal/requestbudget"
	"sluice/internal/session"
	"sluice/internal/store"
)

// cliTestConfigTOML is a minimal, fully valid synthetic configuration for the
// CLI tests. It names environment credential sources only; no user config,
// credential file or network endpoint is ever read.
const cliTestConfigTOML = `schema_version = 1

[server]
data_addr = "127.0.0.1:8787"
control_addr = "127.0.0.1:8788"

[model]
alias = "deepseek-auto"
context_limit = 262144
output_limit = 32768

[routing]
calendar_timezone = "UTC"
peak_weekdays = ["mon", "tue", "wed", "thu", "fri"]
peak_windows = ["01:00-04:00", "06:00-10:00"]
peak_target = "openrouter"
off_peak_target = "opencode-go"
session_idle_ttl = "24h"

[targets.opencode-go]
model = "deepseek-v4.1-flash"
credential_source = "env"
credential_env = "OPENCODE_GO_API_KEY"
wire_profile = "go-deepseek-v1"

[targets.openrouter]
model = "deepseek/deepseek-v4.1-flash"
credential_source = "env"
credential_env = "OPENROUTER_API_KEY"
wire_profile = "openrouter-deepseek-v1"
provider_slug = "deepinfra"
zdr = true
max_prompt_price_usd_per_million = "0.25"
max_completion_price_usd_per_million = "0.75"
`

// testDataTokenSentinel is exactly 43 bytes of printable base64url text (32
// bytes of entropy) so it satisfies the bearer-token contract while remaining
// greppable in assertions.
const testDataTokenSentinel = "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY"

const testControlTokenSentinel = "YWJjZGVmZ2hpamtsbW5vcHFyc3R1dnd4eXpBQkNERUY" // 43-byte base64url

// testWrongControlTokenSentinel is a distinct, syntactically valid control
// token used to prove the control endpoint rejects a well-formed wrong value.
const testWrongControlTokenSentinel = "ZmVkY2JhOTg3NjU0MzIxMGZlZGNiYTk4NzY1NDMyMTA"

// prepareTestRouterConfig creates a synthetic config and an initialized state
// directory containing the three private secrets. It never touches a real home
// directory or OpenCode file.
func prepareTestRouterConfig(t *testing.T, root string) (configPath, stateDir string) {
	t.Helper()
	isolateTestHome(t, filepath.Join(root, "home"))
	stateDir = filepath.Join(root, "state")
	if err := platform.EnsureState(stateDir); err != nil {
		t.Fatalf("ensure state: %v", err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, platform.SecretDataToken), []byte(testDataTokenSentinel), 0o600); err != nil {
		t.Fatalf("write data token: %v", err)
	}
	// The declaration config carries no providers; seed the ordered private
	// accounts document so lifecycle/dispatch fixtures have two real-template
	// providers with the sole public model.
	seedAccounts(t, stateDir, productAccountsDoc())
	configPath = filepath.Join(root, "config.toml")
	if err := os.WriteFile(configPath, []byte(c1Server), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return configPath, stateDir
}

func TestServeValidEditsUseCurrentTOMLPreserveSelection(t *testing.T) {
	path, stateDir := prepareTestRouterConfig(t, t.TempDir())
	dbPath := filepath.Join(stateDir, platform.DatabaseName)
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	before := store.EndpointSelection{EndpointID: "chat", ProviderID: "b", Generation: 5, SelectedAtMS: 1000}
	if err := st.PutEndpointSelection(context.Background(), before); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	writeConfig(t, path, strings.ReplaceAll(testConfigTOML(freeLoopbackPair(t)), "HOT_CLI_A", "CURRENT_REFERENCE_SENTINEL"))
	cfg, err := loadRoutingConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var out, errBuf bytes.Buffer
	listens := 0
	rt := &recordingTransport{}
	r := &serveRuntime{loaded: cfg, configPath: path, stateDir: stateDir, stdout: &out, stderr: &errBuf, grace: time.Second,
		listen: func(network, addr string) (net.Listener, error) {
			ln, err := net.Listen(network, addr)
			listens++
			if listens == 2 {
				cancel()
			}
			return ln, err
		},
		newRoutingDispatcher: func(actual config.Loaded, s *store.Store, q *store.CompletionQueue, key []byte, runtime *session.Runtime) (*Dispatcher, error) {
			if actual.Graph.PrivateRevision() != cfg.Graph.PrivateRevision() {
				t.Fatal("startup replaced current TOML")
			}
			return newRoutingDispatcher(actual, s, q, key, runtime, seams{roundTrip: rt, resolveCredential: defaultResolver})
		},
	}
	if code := r.run(ctx); code != ExitSuccess {
		t.Fatalf("valid drift did not start/stop: %d %s", code, errBuf.String())
	}
	if listens != 2 || rt.callCount() != 0 {
		t.Fatal("valid drift blocked listen or probed upstream")
	}
	st, err = store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	after, err := st.LoadEndpointSelection(context.Background(), "chat")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, after) {
		t.Fatal("startup drift overwrote records/provenance")
	}
	for _, secret := range []string{"CURRENT_REFERENCE_SENTINEL", testDataTokenSentinel, testControlTokenSentinel} {
		if strings.Contains(out.String()+errBuf.String(), secret) {
			t.Fatal("startup output leaked private bytes")
		}
	}
}

func TestRegistryServeInvalidConfigNoFallback(t *testing.T) {
	path, stateDir := prepareTestRouterConfig(t, t.TempDir())
	st, err := store.Open(filepath.Join(stateDir, platform.DatabaseName))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	writeRawConfig(t, path, hotCLIConfig+"bogus = 1\n")
	// Holding the lock proves invalid TOML is rejected before state/lock access,
	// rather than falling back to a healthy registry and attempting startup.
	release, err := platform.AcquireLock(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	code, out, errOut := runCLI(t, "--config", path, "--state-dir", stateDir, "serve")
	if code != ExitInput || out != "" || !strings.Contains(errOut, config.CodeInvalidSchema) {
		t.Fatal("invalid TOML fell back to registry", code, errOut)
	}
}

func TestRegistryServeInstanceLockAcrossProcesses(t *testing.T) {
	if path := os.Getenv("REGISTRY_LOCK_HELPER_CONFIG"); path != "" {
		stateDir := os.Getenv("REGISTRY_LOCK_HELPER_STATE")
		cfg, err := loadRoutingConfig(path)
		if err != nil {
			t.Fatal(err)
		}
		var out, errBuf bytes.Buffer
		r := &serveRuntime{loaded: cfg, configPath: path, stateDir: stateDir, stdout: &out, stderr: &errBuf,
			listen: func(string, string) (net.Listener, error) {
				t.Fatal("second process listened")
				return nil, errors.New("unreachable")
			},
			newRoutingDispatcher: func(config.Loaded, *store.Store, *store.CompletionQueue, []byte, *session.Runtime) (*Dispatcher, error) {
				t.Fatal("second process reached registry/core composition")
				return nil, errors.New("unreachable")
			},
		}
		if code := r.run(context.Background()); code != ExitUnavailable || errBuf.String() != "sluice: "+platform.CodeLocked+": another router instance holds the state directory lock\n" || out.Len() != 0 {
			t.Fatal("second process not refused safely", code, errBuf.String())
		}
		return
	}
	path, stateDir := prepareTestRouterConfig(t, t.TempDir())
	release, err := platform.AcquireLock(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestRegistryServeInstanceLockAcrossProcesses$", "-test.v")
	cmd.Env = append(os.Environ(), "REGISTRY_LOCK_HELPER_CONFIG="+path, "REGISTRY_LOCK_HELPER_STATE="+stateDir)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("lock child failed: %v\n%s", err, output)
	}
	if _, err := os.Stat(filepath.Join(stateDir, platform.DatabaseName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("second process opened/created registry")
	}
}

// fixtureStartupDocument converts a schema-3 declaration fixture into the
// schema-4 startup document Core reads. declared reports whether body claims
// schema 3 at all: raw startup documents and deliberately malformed bodies stay
// verbatim for rejection tests. A declared schema-3 body that does not compile
// is a broken fixture and must surface its parser error; writing it verbatim
// would defer the failure to a misleading "schema 3 requires migration"
// diagnostic from Core.
func fixtureStartupDocument(body string) (startup string, cfg config.Loaded, declared bool, err error) {
	var tree map[string]any
	if toml.Unmarshal([]byte(body), &tree) != nil {
		return "", config.Loaded{}, false, nil
	}
	if version, _ := tree["schema_version"].(int64); version != 3 {
		return "", config.Loaded{}, false, nil
	}
	cfg, err = config.ParseSchema3([]byte(body))
	if err != nil {
		return "", config.Loaded{}, true, err
	}
	startup = fmt.Sprintf("schema_version=4\n[server]\ndata_addr=%q\ncontrol_addr=%q\n", cfg.Server.DataAddr, cfg.Server.ControlAddr)
	return startup, cfg, true, nil
}

// TestFixtureDeclarationParseErrorsAreNotSilent pins the fixture contract: a
// body that declares schema 3 but does not compile is a broken fixture, not a
// raw startup file. Writing it verbatim deferred the failure to Core's unrelated
// "schema 3 requires migration" diagnostic.
func TestFixtureDeclarationParseErrorsAreNotSilent(t *testing.T) {
	colliding := testConfigTOML("127.0.0.1:18787", "127.0.0.1:18787")
	_, _, declared, err := fixtureStartupDocument(colliding)
	if !declared || err == nil {
		t.Fatalf("colliding declaration: declared=%v err=%v, want the compile error", declared, err)
	}
	if !strings.Contains(err.Error(), "server.control_addr") {
		t.Fatalf("error does not name the rejected listener: %v", err)
	}
	startup, cfg, declared, err := fixtureStartupDocument(hotCLIConfig)
	if !declared || err != nil || !strings.HasPrefix(startup, "schema_version=4\n") || cfg.SchemaVersion != 3 {
		t.Fatalf("valid declaration: declared=%v err=%v startup=%q", declared, err, startup)
	}
	if _, _, declared, err := fixtureStartupDocument(c1Server); declared || err != nil {
		t.Fatalf("raw startup document misclassified: declared=%v err=%v", declared, err)
	}
}

func writeConfig(t *testing.T, path, body string) {
	t.Helper()
	startup, cfg, declared, err := fixtureStartupDocument(body)
	if err != nil {
		t.Fatalf("fixture declaration does not compile: %v", err)
	}
	if declared {
		routerPath := filepath.Join(filepath.Dir(path), "state", "router.json")
		if doc, err := credentials.ReadRouter(routerPath); err == nil {
			ids := []string{}
			for _, p := range doc.Providers {
				ids = append(ids, p.ID)
			}
			doc.Links = []credentials.RouterLink{}
			for _, ep := range cfg.Graph.Endpoints() {
				doc.Links = append(doc.Links, credentials.RouterLink{ID: ep.ID, Models: []string{ep.Model}, Model: ep.Model, Providers: ids, Body: ep.Body})
			}
			if _, err := credentials.WriteRouter(routerPath, doc); err != nil {
				t.Fatal(err)
			}
		}
		body = startup
	}
	writeRawConfig(t, path, body)
}

// writeRawConfig writes fixture bytes verbatim, including deliberately invalid
// documents whose rejection the test asserts.
func writeRawConfig(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func writeSecret(t *testing.T, stateDir, name, value string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(stateDir, name), []byte(value), 0o600); err != nil {
		t.Fatal(err)
	}
}

func runCLI(t *testing.T, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errBuf bytes.Buffer
	code = Run(context.Background(), args, &out, &errBuf)
	return code, out.String(), errBuf.String()
}

func testConfigTOML(dataAddr, controlAddr string) string {
	return strings.NewReplacer(
		"127.0.0.1:8787", dataAddr,
		"127.0.0.1:8788", controlAddr,
	).Replace(hotCLIConfig)
}

// loopbackAddrs reserves count distinct free loopback addresses. Every probe
// stays bound until all addresses are chosen, so the kernel cannot hand the same
// ephemeral port to two of them. Two sequential single-address probes could,
// which made a fixture declaration fail its distinct-listener validation.
func loopbackAddrs(t *testing.T, count int) []string {
	t.Helper()
	listeners := make([]net.Listener, 0, count)
	for i := 0; i < count; i++ {
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			for _, held := range listeners {
				_ = held.Close()
			}
			t.Fatal(err)
		}
		listeners = append(listeners, ln)
	}
	addrs := make([]string, 0, count)
	for _, ln := range listeners {
		addrs = append(addrs, ln.Addr().String())
	}
	for _, ln := range listeners {
		_ = ln.Close()
	}
	return addrs
}

// freeLoopbackPair returns a distinct data/control pair for fixtures that start
// a Core with two real listeners.
func freeLoopbackPair(t *testing.T) (dataAddr, controlAddr string) {
	t.Helper()
	addrs := loopbackAddrs(t, 2)
	return addrs[0], addrs[1]
}

// TestIntegratePrintHasNoWrites is the T15 first RED: printing the OpenCode
// fragment must never modify an existing OpenCode configuration, and the output
// must reference the state data-token file literally rather than printing any
// token bytes.
func TestIntegratePrintHasNoWrites(t *testing.T) {
	// A literal backslash on Unix also exercises JSON escaping without pretending
	// to execute Windows. On Windows it is a normal directory separator.
	root := filepath.Join(t.TempDir(), `escaped\空间 with spaces`)
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(root, "opencode.json")
	before := []byte(`{"agent":{"build":{"model":"existing/model"}}}`)
	if err := os.WriteFile(target, before, 0600); err != nil {
		t.Fatal(err)
	}
	configPath, stateDir := prepareTestRouterConfig(t, root)
	writeConfig(t, configPath, hotCLIConfig)
	t.Setenv("HOME", root)
	t.Setenv("USERPROFILE", root)
	var out, stderr bytes.Buffer
	code := Run(context.Background(), []string{
		"--config", configPath, "--state-dir", stateDir,
		"integrate", "opencode", "--print",
	}, &out, &stderr)
	if code != 0 {
		t.Fatalf("integrate print failed: code=%d stderr=%s", code, stderr.String())
	}
	after, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("external config was modified")
	}
	assertIntegrationTokenPath(t, out.String(), stateDir)
	if strings.Contains(out.String(), testDataTokenSentinel) {
		t.Fatal("output leaked the data token value")
	}
}

func assertIntegrationTokenPath(t *testing.T, output, stateDir string) {
	t.Helper()
	var fragment struct {
		Provider map[string]struct {
			Options struct {
				APIKey string `json:"apiKey"`
			} `json:"options"`
		} `json:"provider"`
	}
	if err := json.Unmarshal([]byte(output), &fragment); err != nil {
		t.Fatalf("fragment is not valid JSON: %v", err)
	}
	want := "{file:" + filepath.Join(stateDir, platform.SecretDataToken) + "}"
	if got := fragment.Provider["sluice"].Options.APIKey; got != want {
		t.Fatalf("apiKey reference = %q, want %q", got, want)
	}
}

// TestIntegrateFragmentShape checks the exact OpenCode custom-provider fields
// and the authoritative model limits from the loaded configuration.
func TestIntegrateFragmentShape(t *testing.T) {
	root := t.TempDir()
	configPath, stateDir := prepareTestRouterConfig(t, root)
	writeConfig(t, configPath, hotCLIConfig)
	code, out, stderr := runCLI(t, "--config", configPath, "--state-dir", stateDir, "integrate", "opencode", "--print")
	if code != 0 {
		t.Fatalf("code=%d stderr=%s", code, stderr)
	}
	var fragment struct {
		Provider map[string]struct {
			NPM     string `json:"npm"`
			Options struct {
				BaseURL string `json:"baseURL"`
				APIKey  string `json:"apiKey"`
			} `json:"options"`
			Models map[string]struct {
				Limit struct {
					Context int64 `json:"context"`
					Output  int64 `json:"output"`
				} `json:"limit"`
			} `json:"models"`
		} `json:"provider"`
	}
	if err := json.Unmarshal([]byte(out), &fragment); err != nil {
		t.Fatalf("fragment is not valid JSON: %v", err)
	}
	provider, ok := fragment.Provider["sluice"]
	if !ok {
		t.Fatalf("provider sluice missing: %s", out)
	}
	if provider.NPM != "@ai-sdk/openai-compatible" {
		t.Fatalf("unexpected npm: %q", provider.NPM)
	}
	if provider.Options.BaseURL != "http://127.0.0.1:8787/v1" {
		t.Fatalf("unexpected baseURL: %q", provider.Options.BaseURL)
	}
	if provider.Options.APIKey != "{file:"+filepath.Join(stateDir, platform.SecretDataToken)+"}" {
		t.Fatalf("unexpected apiKey reference: %q", provider.Options.APIKey)
	}
	model, ok := provider.Models["chat"]
	if !ok {
		t.Fatal("router model missing")
	}
	if model.Limit.Context != 1000000 || model.Limit.Output != 384000 {
		t.Fatalf("unexpected fixed declaration limits: %+v", model.Limit)
	}
}

// TestCLICommandGrammarAndExitCodes covers the command surface, exit codes and
// stdout/stderr split without touching a real home directory.
func TestCLICommandGrammarAndExitCodes(t *testing.T) {
	root := t.TempDir()
	configPath, stateDir := prepareTestRouterConfig(t, root)
	writeConfig(t, configPath, hotCLIConfig)

	t.Run("version", func(t *testing.T) {
		code, out, errOut := runCLI(t, "version")
		if code != ExitSuccess || !strings.Contains(out, "sluice dev") || errOut != "" {
			t.Fatalf("version: code=%d out=%q err=%q", code, out, errOut)
		}
	})

	t.Run("help", func(t *testing.T) {
		code, out, _ := runCLI(t, "help")
		if code != ExitSuccess || !strings.Contains(out, "Usage:") {
			t.Fatalf("help: code=%d out=%q", code, out)
		}
	})

	t.Run("unknown-command", func(t *testing.T) {
		if code, _, errOut := runCLI(t, "frobnicate"); code != ExitInput || !strings.Contains(errOut, "unknown command") {
			t.Fatalf("unknown command: code=%d err=%q", code, errOut)
		}
	})

	t.Run("no-command", func(t *testing.T) {
		if code, _, _ := runCLI(t); code != ExitInput {
			t.Fatalf("no command should be an input error, got %d", code)
		}
	})

	t.Run("config-check-valid", func(t *testing.T) {
		code, out, errOut := runCLI(t, "--config", configPath, "--state-dir", stateDir, "config", "check")
		if code != ExitSuccess || !strings.Contains(out, "configuration OK") {
			t.Fatalf("valid config check: code=%d out=%q err=%q", code, out, errOut)
		}
	})

	t.Run("config-check-missing", func(t *testing.T) {
		code, _, errOut := runCLI(t, "--config", filepath.Join(root, "absent.toml"), "--state-dir", stateDir, "config", "check")
		if code != ExitInput || !strings.Contains(errOut, "does not exist") {
			t.Fatalf("missing config: code=%d err=%q", code, errOut)
		}
	})

	t.Run("init-idempotent", func(t *testing.T) {
		initRoot, canonicalErr := filepath.EvalSymlinks(t.TempDir())
		if canonicalErr != nil || os.Chmod(initRoot, 0700) != nil {
			t.Fatal("private synthetic container")
		}
		container, pinErr := os.OpenRoot(initRoot)
		if pinErr != nil {
			t.Fatal("synthetic container pin")
		}
		defer container.Close()
		runInit := func(args ...string) (int, string, string) {
			var out, errBuf bytes.Buffer
			code := RunWithPrivacyContainer(context.Background(), args, &out, &errBuf, container)
			return code, out.String(), errBuf.String()
		}
		cfgPath := filepath.Join(initRoot, "cfg", "config.toml")
		stateDir := filepath.Join(initRoot, "state")
		code, out, errOut := runInit("--config", cfgPath, "--state-dir", stateDir, "init")
		if code != ExitSuccess {
			t.Fatalf("init: code=%d err=%q", code, errOut)
		}
		if !strings.Contains(out, "next:") {
			t.Fatalf("init output lacks the next step: %q", out)
		}
		first, err := os.ReadFile(cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		code, _, _ = runInit("--config", cfgPath, "--state-dir", stateDir, "init")
		if code != ExitSuccess {
			t.Fatalf("second init: code=%d", code)
		}
		second, err := os.ReadFile(cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(first, second) {
			t.Fatal("init overwrote an existing config template")
		}
		for _, name := range []string{platform.SecretDataToken, platform.SecretControlToken, platform.SecretSessionHMACKey} {
			if _, err := platform.ReadSecret(stateDir, name); err != nil {
				t.Fatalf("init did not create %s: %v", name, err)
			}
		}
		// Reference syntax validates without resolving an environment value.
		code, _, errOut = runCLI(t, "--config", cfgPath, "--state-dir", stateDir, "config", "check")
		if code != ExitSuccess {
			t.Fatalf("template should validate: code=%d err=%q", code, errOut)
		}
	})

	t.Run("template-vs-example", func(t *testing.T) {
		if _, err := config.ParseLoaded([]byte(initConfigTemplate)); err != nil {
			t.Fatal("init template must validate without a credential value")
		}
		example, err := os.ReadFile(filepath.Join("..", "..", "configs", "example.toml"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := config.ParseSchema3(example); err != nil {
			t.Fatalf("configs/example.toml must remain independently valid: %v", err)
		}
	})

	t.Run("state-secret-missing", func(t *testing.T) {
		brokenRoot := t.TempDir()
		stateDir := filepath.Join(brokenRoot, "state")
		if err := platform.EnsurePrivateDir(stateDir); err != nil {
			t.Fatal(err)
		}
		if err := platform.WritePrivateFile(filepath.Join(stateDir, platform.DatabaseName), []byte("not-a-real-db")); err != nil {
			t.Fatal(err)
		}
		code, _, errOut := runCLI(t, "--config", filepath.Join(stateDir, "config.toml"), "--state-dir", stateDir, "init")
		if code != ExitUnavailable || !strings.Contains(errOut, platform.CodeStateSecretMissing) {
			t.Fatalf("existing db without secret must fail closed: code=%d err=%q", code, errOut)
		}
	})

	t.Run("spaces-and-cjk-paths", func(t *testing.T) {
		cjkRoot := filepath.Join(t.TempDir(), `escaped\空间 with spaces`)
		if err := os.MkdirAll(cjkRoot, 0o700); err != nil {
			t.Fatal(err)
		}
		cjkConfig, cjkState := prepareTestRouterConfig(t, cjkRoot)
		writeConfig(t, cjkConfig, hotCLIConfig)
		if code, _, errOut := runCLI(t, "--config", cjkConfig, "--state-dir", cjkState, "config", "check"); code != ExitSuccess {
			t.Fatalf("cjk config check: code=%d err=%q", code, errOut)
		}
		code, out, errOut := runCLI(t, "--config", cjkConfig, "--state-dir", cjkState, "integrate", "opencode", "--print")
		if code != ExitSuccess {
			t.Fatalf("cjk integrate: code=%d err=%q out=%q", code, errOut, out)
		}
		assertIntegrationTokenPath(t, out, cjkState)
	})

	t.Run("init-rejects-trailing-args", func(t *testing.T) {
		sideRoot := t.TempDir()
		t.Setenv("HOME", sideRoot)
		t.Setenv("USERPROFILE", sideRoot)
		code, _, _ := runCLI(t, "init", "--state-dir", filepath.Join(sideRoot, "wanted"))
		if code != ExitInput {
			t.Fatalf("init with a trailing flag = %d, want %d", code, ExitInput)
		}
		entries, err := os.ReadDir(sideRoot)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Fatalf("init with trailing args touched the home directory: %v", entries)
		}
	})

	t.Run("version-rejects-trailing-args", func(t *testing.T) {
		if code, _, _ := runCLI(t, "version", "extra"); code != ExitInput {
			t.Fatalf("version with trailing args = %d, want %d", code, ExitInput)
		}
	})

	t.Run("help-rejects-trailing-args", func(t *testing.T) {
		if code, _, _ := runCLI(t, "help", "extra"); code != ExitInput {
			t.Fatalf("help with trailing args = %d, want %d", code, ExitInput)
		}
	})

	t.Run("version-help-no-side-effects", func(t *testing.T) {
		sideRoot := t.TempDir()
		t.Setenv("HOME", sideRoot)
		t.Setenv("USERPROFILE", sideRoot)
		if code, _, _ := runCLI(t, "version"); code != ExitSuccess {
			t.Fatalf("version: %d", code)
		}
		if code, _, _ := runCLI(t, "help"); code != ExitSuccess {
			t.Fatalf("help: %d", code)
		}
		entries, err := os.ReadDir(sideRoot)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Fatalf("version/help created filesystem entries: %v", entries)
		}
	})
}

// TestStatusReadsSnapshot proves the bounded, no-redirect loopback control
// read, its exact Host/bearer auth and the structured --json output.
func TestStatusReadsSnapshot(t *testing.T) {
	snapshotJSON := string(hotUseSnapshot(t, false))
	var expected control.Snapshot
	if err := json.Unmarshal([]byte(snapshotJSON), &expected); err != nil {
		t.Fatal(err)
	}
	var followed atomic.Int32
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, _ := net.SplitHostPort(r.Host)
		if host != "127.0.0.1" {
			http.Error(w, "bad host", http.StatusBadRequest)
			return
		}
		if r.URL.Path == "/elsewhere" {
			followed.Add(1)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+testControlTokenSentinel {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, snapshotJSON)
	})
	controlSrv := httptest.NewServer(handler)
	defer controlSrv.Close()
	controlAddr := strings.TrimPrefix(controlSrv.URL, "http://")

	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	if err := platform.EnsureState(stateDir); err != nil {
		t.Fatal(err)
	}
	writeSecret(t, stateDir, platform.SecretControlToken, testControlTokenSentinel)
	configPath := filepath.Join(root, "config.toml")
	// Invalid unactivated routing edits must not prevent running-Core status.
	writeConfig(t, configPath, "schema_version=4\n[server]\ndata_addr=\"127.0.0.1:18787\"\ncontrol_addr="+strconv.Quote(controlAddr)+"\nbogus = 1\n")

	code, out, errOut := runCLI(t, "--config", configPath, "--state-dir", stateDir, "status", "--json")
	if code != ExitSuccess {
		t.Fatalf("status: code=%d err=%q", code, errOut)
	}
	var snapshot control.Snapshot
	if err := json.Unmarshal([]byte(out), &snapshot); err != nil {
		t.Fatalf("status --json is not valid JSON: %v (%s)", err, out)
	}
	if snapshot.DataState != expected.DataState || snapshot.Status.Ready != expected.Status.Ready || snapshot.ConfigRevision != expected.ConfigRevision || len(snapshot.Endpoints) != 1 || snapshot.Endpoints[0].ID != "running" {
		t.Fatalf("unexpected snapshot: %+v", snapshot)
	}
	if strings.Contains(out, testControlTokenSentinel) || strings.Contains(errOut, testControlTokenSentinel) {
		t.Fatal("status leaked the control token")
	}
	if followed.Load() != 0 {
		t.Fatal("status followed a redirect")
	}

	// Wrong token fails without exposing the raw response. Legacy status keeps
	// reporting a snapshot transport failure as control_unavailable.
	writeSecret(t, stateDir, platform.SecretControlToken, testWrongControlTokenSentinel)
	code, _, errOut = runCLI(t, "--config", configPath, "--state-dir", stateDir, "status", "--json")
	if code != ExitUnavailable || strings.Contains(errOut, testControlTokenSentinel) {
		t.Fatalf("wrong token: code=%d err=%q", code, errOut)
	}
	if !strings.Contains(errOut, "control_unavailable") || strings.Contains(errOut, "unauthorized") {
		t.Fatalf("status transport error changed: %q", errOut)
	}

	// A redirect response is never followed.
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v3/snapshot" {
			http.Redirect(w, r, "http://127.0.0.1:1/elsewhere", http.StatusFound)
			return
		}
		followed.Add(1)
	}))
	defer redirect.Close()
	redirectAddr := strings.TrimPrefix(redirect.URL, "http://")
	writeSecret(t, stateDir, platform.SecretControlToken, testControlTokenSentinel)
	configPath = filepath.Join(root, "redirect.toml")
	writeConfig(t, configPath, "schema_version=4\n[server]\ndata_addr=\"127.0.0.1:18787\"\ncontrol_addr="+strconv.Quote(redirectAddr)+"\n")
	code, _, _ = runCLI(t, "--config", configPath, "--state-dir", stateDir, "status", "--json")
	if code != ExitUnavailable {
		t.Fatalf("redirect should be unavailable, got %d", code)
	}
	if followed.Load() != 0 {
		t.Fatal("status followed a redirect target")
	}
}

// newTestDataHandler builds the thin data edge over a deterministic harness.
func newTestDataHandler(t *testing.T, token string) (*dataHandler, *harness) {
	t.Helper()
	cfg := hotConfig(t)
	rt := &recordingTransport{}
	d, st, q, _, runtime := hotHarnessRT(t, seams{roundTrip: rt})
	h := &harness{t: t, d: d, st: st, q: q, rt: rt}
	handler := &dataHandler{
		runtime:           runtime,
		hostPort:          cfg.Server.DataAddr,
		token:             token,
		dispatcher:        h.d,
		limiter:           gateway.NewLimiter(gateway.MaxConcurrentRequests),
		processCtx:        context.Background(),
		telemetryDegraded: h.q.TelemetryDegraded,
	}
	return handler, h
}

// runCLIWithDeps runs one CLI invocation with explicitly injected dependencies
// instead of mutating package state.
func runCLIWithDeps(t *testing.T, deps cliDeps, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	if deps.loadCatalog == nil {
		// Doctor fixtures seed synthetic key-free accounts that reference this
		// injected catalog; production Run uses the frozen catalog explicitly.
		deps.loadCatalog = func() ([]catalog.Template, error) { return doctorCatalog(), nil }
	}
	var out, errBuf bytes.Buffer
	code = runWithDeps(context.Background(), args, &out, &errBuf, deps)
	return code, out.String(), errBuf.String()
}

func doDataRequest(handler http.Handler, method, path string, body io.Reader, host string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "http://127.0.0.1:8787"+path, body)
	req.RequestURI = path
	if host != "" {
		req.Host = host
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

// TestDataHTTPAdapter exercises the exact routes, methods, Host/Origin checks,
// auth separation, body bounds, limiter and no-dispatch-on-rejection rules.
func TestDataHTTPAdapter(t *testing.T) {
	const dataToken = "dddddddddddddddddddddddddddddddd"
	const controlToken = "cccccccccccccccccccccccccccccccc"
	auth := map[string]string{"Authorization": "Bearer " + dataToken}
	chat := map[string]string{
		"Authorization":      "Bearer " + dataToken,
		"Content-Type":       "application/json",
		"X-Opencode-Session": "sess-1",
	}

	t.Run("health-ok", func(t *testing.T) {
		handler, _ := newTestDataHandler(t, dataToken)
		rec := doDataRequest(handler, http.MethodGet, "/healthz", nil, "", nil)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"alive":true`) {
			t.Fatalf("health: %d %s", rec.Code, rec.Body.String())
		}
	})
	t.Run("health-wrong-host", func(t *testing.T) {
		handler, _ := newTestDataHandler(t, dataToken)
		rec := doDataRequest(handler, http.MethodGet, "/healthz", nil, "evil.example", nil)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("health wrong host: %d", rec.Code)
		}
	})
	t.Run("health-foreign-origin", func(t *testing.T) {
		handler, _ := newTestDataHandler(t, dataToken)
		rec := doDataRequest(handler, http.MethodGet, "/healthz", nil, "", map[string]string{"Origin": "http://evil.example"})
		if rec.Code != http.StatusForbidden {
			t.Fatalf("health foreign origin: %d", rec.Code)
		}
	})
	t.Run("health-same-origin", func(t *testing.T) {
		handler, _ := newTestDataHandler(t, dataToken)
		rec := doDataRequest(handler, http.MethodGet, "/healthz", nil, "", map[string]string{"Origin": "http://127.0.0.1:8787"})
		if rec.Code != http.StatusOK {
			t.Fatalf("health same origin: %d", rec.Code)
		}
	})
	t.Run("health-method", func(t *testing.T) {
		handler, _ := newTestDataHandler(t, dataToken)
		rec := doDataRequest(handler, http.MethodPost, "/healthz", nil, "", nil)
		if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != "GET" {
			t.Fatalf("health method: %d allow=%q", rec.Code, rec.Header().Get("Allow"))
		}
	})
	t.Run("unknown-route", func(t *testing.T) {
		handler, _ := newTestDataHandler(t, dataToken)
		rec := doDataRequest(handler, http.MethodGet, "/nope", nil, "", auth)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("unknown route: %d", rec.Code)
		}
	})
	t.Run("models-method", func(t *testing.T) {
		handler, _ := newTestDataHandler(t, dataToken)
		rec := doDataRequest(handler, http.MethodPost, "/v1/models", nil, "", auth)
		if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != "GET" {
			t.Fatalf("models method: %d allow=%q", rec.Code, rec.Header().Get("Allow"))
		}
	})
	t.Run("chat-method", func(t *testing.T) {
		handler, _ := newTestDataHandler(t, dataToken)
		rec := doDataRequest(handler, http.MethodGet, "/v1/chat/completions", nil, "", auth)
		if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != "POST" {
			t.Fatalf("chat method: %d allow=%q", rec.Code, rec.Header().Get("Allow"))
		}
	})
	t.Run("no-implicit-head", func(t *testing.T) {
		handler, _ := newTestDataHandler(t, dataToken)
		rec := doDataRequest(handler, http.MethodHead, "/v1/models", nil, "", auth)
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("HEAD must not be treated as GET: %d", rec.Code)
		}
	})
	t.Run("models-unauthorized", func(t *testing.T) {
		handler, h := newTestDataHandler(t, dataToken)
		rec := doDataRequest(handler, http.MethodGet, "/v1/models", nil, "", nil)
		if rec.Code != http.StatusUnauthorized || rec.Header().Get("WWW-Authenticate") == "" {
			t.Fatalf("models unauthorized: %d", rec.Code)
		}
		if h.rt.callCount() != 0 {
			t.Fatal("rejected request dispatched upstream")
		}
	})
	t.Run("models-duplicate-auth", func(t *testing.T) {
		handler, _ := newTestDataHandler(t, dataToken)
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8787/v1/models", nil)
		req.RequestURI = "/v1/models"
		req.Header.Add("Authorization", "Bearer "+dataToken)
		req.Header.Add("Authorization", "Bearer "+dataToken)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("duplicate auth must fail: %d", rec.Code)
		}
	})
	t.Run("models-control-token-rejected", func(t *testing.T) {
		handler, _ := newTestDataHandler(t, dataToken)
		rec := doDataRequest(handler, http.MethodGet, "/v1/models", nil, "", map[string]string{"Authorization": "Bearer " + controlToken})
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("control token must not authorize data: %d", rec.Code)
		}
	})
	t.Run("models-ok", func(t *testing.T) {
		handler, _ := newTestDataHandler(t, dataToken)
		rec := doDataRequest(handler, http.MethodGet, "/v1/models", nil, "", auth)
		if rec.Code != http.StatusOK {
			t.Fatalf("models ok: %d %s", rec.Code, rec.Body.String())
		}
		var models struct {
			Data []struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		if json.Unmarshal(rec.Body.Bytes(), &models) != nil || len(models.Data) != 1 || models.Data[0].ID != "deepseek" {
			t.Fatalf("models must list configured links: %s", rec.Body.String())
		}
	})
	t.Run("chat-content-type", func(t *testing.T) {
		handler, h := newTestDataHandler(t, dataToken)
		rec := doDataRequest(handler, http.MethodPost, "/v1/chat/completions", bytes.NewReader(hotBody), "", map[string]string{
			"Authorization":      "Bearer " + dataToken,
			"X-Opencode-Session": "sess-1",
		})
		if rec.Code != http.StatusUnsupportedMediaType {
			t.Fatalf("missing content type: %d", rec.Code)
		}
		if h.rt.callCount() != 0 {
			t.Fatal("rejected request dispatched upstream")
		}
	})
	t.Run("chat-oversize-declared", func(t *testing.T) {
		handler, h := newTestDataHandler(t, dataToken)
		// A small injected bound exercises the same edge path without a 512 MiB
		// fixture; the shared room is ample so the hard cap decides.
		handler.requestLimits = requestbudget.Limits{HardCap: 64 << 10, Budget: requestbudget.NewBudget(1 << 20)}
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8787/v1/chat/completions", bytes.NewReader(hotBody))
		req.RequestURI = "/v1/chat/completions"
		req.ContentLength = 64<<10 + 1
		for key, value := range chat {
			req.Header.Set(key, value)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("declared oversize: %d", rec.Code)
		}
		if h.rt.callCount() != 0 {
			t.Fatal("rejected request dispatched upstream")
		}
	})
	t.Run("chat-oversize-chunked", func(t *testing.T) {
		handler, h := newTestDataHandler(t, dataToken)
		handler.requestLimits = requestbudget.Limits{HardCap: 64 << 10, Budget: requestbudget.NewBudget(1 << 20)}
		body := io.LimitReader(neverEnding('x'), 64<<10+2)
		rec := doDataRequest(handler, http.MethodPost, "/v1/chat/completions", body, "", chat)
		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("chunked oversize: %d %s", rec.Code, rec.Body.String())
		}
		if h.rt.callCount() != 0 {
			t.Fatal("rejected request dispatched upstream")
		}
	})
	t.Run("chat-chunked-budget-unavailable", func(t *testing.T) {
		handler, h := newTestDataHandler(t, dataToken)
		// An unknown-length body that outgrows the shared room is refused with
		// 503 at the admission boundary; it never reaches validation or upstream.
		handler.requestLimits = requestbudget.Limits{HardCap: 1 << 20, Budget: requestbudget.NewBudget(32 << 10)}
		body := io.LimitReader(neverEnding('x'), 64<<10)
		rec := doDataRequest(handler, http.MethodPost, "/v1/chat/completions", body, "", chat)
		if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), `"request_budget_unavailable"`) {
			t.Fatalf("chunked budget exhaustion: %d %s", rec.Code, rec.Body.String())
		}
		if h.rt.callCount() != 0 {
			t.Fatal("budget-refused request dispatched upstream")
		}
	})
	t.Run("chat-limiter", func(t *testing.T) {
		handler, h := newTestDataHandler(t, dataToken)
		// The edge waits for a released slot instead of rejecting immediately.
		// A short injected wait keeps this focused fixture bounded; the default
		// 60-second wait and the separate queue bound have their own queue tests.
		handler.queueWait = 25 * time.Millisecond
		fillConcurrencySlots(t, handler)
		t.Cleanup(func() { releaseHeldSlots(t, handler) })
		rec := doDataRequest(handler, http.MethodPost, "/v1/chat/completions", bytes.NewReader(hotBody), "", chat)
		if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), `"router_busy"`) {
			t.Fatalf("limiter: %d %s", rec.Code, rec.Body.String())
		}
		if h.rt.callCount() != 0 {
			t.Fatal("limited request dispatched upstream")
		}
		if handler.limiter.Queued() != 0 || handler.limiter.InFlight() != gateway.MaxConcurrentRequests {
			t.Fatalf("queue timeout in-flight=%d queued=%d", handler.limiter.InFlight(), handler.limiter.Queued())
		}
	})
	t.Run("chat-dispatches-once", func(t *testing.T) {
		handler, h := newTestDataHandler(t, dataToken)
		h.rt.set(jsonResponse(200, hotOK))
		rec := doDataRequest(handler, http.MethodPost, "/v1/chat/completions", bytes.NewReader(hotBody), "", chat)
		if rec.Code != http.StatusOK {
			t.Fatalf("chat: %d %s", rec.Code, rec.Body.String())
		}
		if h.rt.callCount() != 1 {
			t.Fatalf("expected exactly one upstream attempt, got %d", h.rt.callCount())
		}
		if strings.Contains(rec.Body.String(), dataToken) {
			t.Fatal("response leaked the data token")
		}
	})
	t.Run("old-route-removed", func(t *testing.T) {
		handler, h := newTestDataHandler(t, dataToken)
		rec := doDataRequest(handler, http.MethodPost, "/deepseek/v1/chat/completions", bytes.NewReader(hotBody), "", chat)
		if rec.Code != http.StatusNotFound || h.rt.callCount() != 0 {
			t.Fatal("root route admitted or dispatched")
		}
	})
	t.Run("legacy-model-rejected", func(t *testing.T) {
		handler, h := newTestDataHandler(t, dataToken)
		rec := doDataRequest(handler, http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"deepseek-auto","messages":[{"role":"user","content":"hello"}]}`), "", chat)
		if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), `"link_not_found"`) || h.rt.callCount() != 0 {
			t.Fatal("legacy model admitted or dispatched")
		}
	})
}

func neverEnding(b byte) io.Reader {
	return &repeatReader{b: b}
}

type repeatReader struct{ b byte }

func (r *repeatReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = r.b
	}
	return len(p), nil
}

// TestDataHealthReadiness proves readiness reflects both draining and the
// admission state; completion-queue telemetry degradation is display-only.
func TestDataHealthReadiness(t *testing.T) {
	const dataToken = "dddddddddddddddddddddddddddddddd"
	t.Run("ready", func(t *testing.T) {
		handler, _ := newTestDataHandler(t, dataToken)
		rec := doDataRequest(handler, http.MethodGet, "/healthz", nil, "", nil)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ready":true`) {
			t.Fatalf("ready health: %d %s", rec.Code, rec.Body.String())
		}
	})
	t.Run("draining", func(t *testing.T) {
		handler, _ := newTestDataHandler(t, dataToken)
		handler.beginDrain()
		rec := doDataRequest(handler, http.MethodGet, "/healthz", nil, "", nil)
		if rec.Code != http.StatusServiceUnavailable ||
			!strings.Contains(rec.Body.String(), `"alive":true`) ||
			!strings.Contains(rec.Body.String(), `"ready":false`) {
			t.Fatalf("draining health: %d %s", rec.Code, rec.Body.String())
		}
	})
	t.Run("telemetry-degraded", func(t *testing.T) {
		handler, h := newTestDataHandler(t, dataToken)
		if err := h.q.Enqueue(store.Completion{RequestID: "invalid-completion"}); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(3 * time.Second)
		for !h.q.TelemetryDegraded() && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		if !h.q.TelemetryDegraded() {
			t.Fatal("completion failure did not latch telemetry degradation")
		}
		rec := doDataRequest(handler, http.MethodGet, "/healthz", nil, "", nil)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ready":true`) {
			t.Fatalf("degraded health: %d %s", rec.Code, rec.Body.String())
		}
	})
}

// TestHTTPServerBounds checks the production server constructors directly
// instead of asserting on source text.
func TestHTTPServerBounds(t *testing.T) {
	data := newDataHTTPServer(http.NotFoundHandler())
	control := newControlHTTPServer(context.Background(), http.NotFoundHandler())
	for name, srv := range map[string]*http.Server{"data": data, "control": control} {
		if srv.MaxHeaderBytes != config.MaxRequestHeaderBytes {
			t.Fatalf("%s MaxHeaderBytes = %d, want %d", name, srv.MaxHeaderBytes, config.MaxRequestHeaderBytes)
		}
		if srv.WriteTimeout != 0 {
			t.Fatalf("%s WriteTimeout must stay zero so long SSE responses are not cut off", name)
		}
		if srv.ReadHeaderTimeout <= 0 || srv.ReadTimeout <= 0 || srv.IdleTimeout <= 0 {
			t.Fatalf("%s must set fixed read/idle bounds", name)
		}
	}
}

// TestDataHandlerDrainRejectsAdmission proves a draining handler refuses new
// chat admission without dispatching.
func TestDataHandlerDrainRejectsAdmission(t *testing.T) {
	const dataToken = "dddddddddddddddddddddddddddddddd"
	handler, h := newTestDataHandler(t, dataToken)
	handler.beginDrain()
	rec := doDataRequest(handler, http.MethodPost, "/v1/chat/completions", bytes.NewReader(hotBody), "", map[string]string{
		"Authorization":      "Bearer " + dataToken,
		"Content-Type":       "application/json",
		"X-Opencode-Session": "sess-1",
	})
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("draining admission: %d", rec.Code)
	}
	if h.rt.callCount() != 0 {
		t.Fatal("draining handler dispatched upstream")
	}
}

// TestDataHandlerGraceCancellation proves an active request context is
// cancelled when the process context is cancelled at grace expiry, and that the
// upstream attempt count stays exactly one.
func TestDataHandlerGraceCancellation(t *testing.T) {
	const dataToken = "dddddddddddddddddddddddddddddddd"
	var attempts atomic.Int64
	upstreamCancelled := make(chan struct{})
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		attempts.Add(1)
		if req.URL.Path != "/v1/chat/completions" || req.Header.Get("Authorization") != "Bearer synthetic-grace-key" {
			t.Error("wrong configured upstream request")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"stream-start\"},\"finish_reason\":null}]}\n\n")
		w.(http.Flusher).Flush()
		<-req.Context().Done()
		close(upstreamCancelled)
	}))
	t.Cleanup(fake.Close)
	t.Setenv("HOT_CLI_A", "synthetic-grace-key")
	cfg := schema3Config(t, "127.0.0.1:8787", "127.0.0.1:8788", configured.EndpointSpec{ID: "chat", Model: catalog.PublicModel})
	templates := []catalog.Template{{ID: "prof-a", Name: "A", BaseURL: fake.URL + "/v1", WireModel: "model-a", ReasoningField: "reasoning", Limit: configured.Limit{Context: 8192, Output: 4096}}}
	doc := credentials.AccountFile{Version: 1, Accounts: []credentials.Account{{ID: "a", Provider: "prof-a", Auth: credentials.AccountAuth{Type: credentials.AuthTypeEnv, Env: "HOT_CLI_A"}}}, Retired: []string{}}
	runtime, _ := testRuntimeFor(t, t.TempDir(), cfg, templates, doc)
	st, err := openFixtureStore(t, filepath.Join(t.TempDir(), "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	q := store.NewCompletionQueue(st)
	t.Cleanup(func() { _ = q.Shutdown(context.Background()); _ = st.Close() })
	d, err := NewRoutingDispatcher(cfg, st, q, testSecret(), runtime)
	if err != nil {
		t.Fatal(err)
	}
	procCtx, procCancel := context.WithCancel(context.Background())
	defer procCancel()
	handler := &dataHandler{
		runtime:    runtime,
		hostPort:   cfg.Server.DataAddr,
		token:      dataToken,
		dispatcher: d,
		limiter:    gateway.NewLimiter(gateway.MaxConcurrentRequests),
		processCtx: procCtx,
	}
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8787/v1/chat/completions", strings.NewReader(`{"model":"chat","stream":true,"messages":[{"role":"user","content":"synthetic-grace-prompt"}]}`))
	req.RequestURI = "/v1/chat/completions"
	req.Header.Set("Authorization", "Bearer "+dataToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Opencode-Session", "sess-1")
	rec := &graceStreamWriter{ResponseRecorder: httptest.NewRecorder(), forwarded: make(chan struct{})}
	done := make(chan struct{})
	aborted := false
	t.Cleanup(func() { procCancel(); handler.beginDrain(); handler.drain() })
	go func() {
		defer close(done)
		aborted = serveHTTPAborted(handler, rec, req)
	}()
	select {
	case <-rec.forwarded:
	case <-done:
		t.Fatalf("request returned before reaching upstream: status=%d body=%s", rec.Code, rec.Body.String())
	case <-time.After(3 * time.Second):
		t.Fatal("stream never reached the downstream")
	}
	procCancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("handler did not cancel after the process context ended")
	}
	select {
	case <-upstreamCancelled:
	case <-time.After(3 * time.Second):
		t.Fatal("grace cancellation did not reach the loopback upstream")
	}
	if attempts.Load() != 1 {
		t.Fatalf("expected exactly one attempt, got %d", attempts.Load())
	}
	if !aborted {
		t.Fatal("cancelled committed stream ended as a successful HTTP response")
	}
	if !strings.Contains(rec.Body.String(), "stream-start") || strings.Contains(rec.Body.String(), "[DONE]") || rec.Code != http.StatusOK {
		t.Fatal("cancelled committed stream was lost or rewritten")
	}
	if handler.limiter.InFlight() != 0 {
		t.Fatal("cancelled request leaked a limiter slot")
	}
	for _, o := range d.router.Observations() {
		if o.Inflight != 0 {
			t.Fatal("cancelled request leaked runtime activity")
		}
	}
	if err := q.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	snapshot, err := st.ReadRoutingSnapshot(context.Background(), time.Now().UTC().UnixMilli())
	if err != nil || len(snapshot.RecentRequests) != 1 || snapshot.RecentRequests[0].Status != "cancelled" || snapshot.RecentRequests[0].CommitState != "yes" {
		t.Fatal("cancelled stream completion was not persisted", err)
	}
}

type graceStreamWriter struct {
	*httptest.ResponseRecorder
	forwarded chan struct{}
	once      sync.Once
}

func (w *graceStreamWriter) Flush() {
	w.ResponseRecorder.Flush()
	w.once.Do(func() { close(w.forwarded) })
}

// TestDataHandlerAdmissionBarrier proves admission and drain share one lock: a
// handler accepted before beginDrain is waited for, and a request arriving after
// beginDrain can never enter dispatch.
func TestDataHandlerAdmissionBarrier(t *testing.T) {
	handler := &dataHandler{hostPort: "127.0.0.1:8787"}
	if !handler.tryEnter() {
		t.Fatal("a request before beginDrain must be admitted")
	}
	handler.beginDrain()
	if handler.tryEnter() {
		t.Fatal("a request after beginDrain must not be admitted")
	}
	drained := make(chan struct{})
	go func() {
		handler.drain()
		close(drained)
	}()
	select {
	case <-drained:
		t.Fatal("drain returned before the accepted handler left")
	case <-time.After(50 * time.Millisecond):
	}
	handler.leave()
	select {
	case <-drained:
	case <-time.After(2 * time.Second):
		t.Fatal("drain did not return after the accepted handler left")
	}
}

// TestDataHandlerNoDispatchAfterBeginDrain proves a valid chat reaching
// admission after beginDrain is rejected with 503, never dispatches, and
// releases its limiter slot.
func TestDataHandlerNoDispatchAfterBeginDrain(t *testing.T) {
	const dataToken = "dddddddddddddddddddddddddddddddd"
	handler, h := newTestDataHandler(t, dataToken)
	handler.beginDrain()
	rec := doDataRequest(handler, http.MethodPost, "/v1/chat/completions", bytes.NewReader(hotBody), "", map[string]string{
		"Authorization":      "Bearer " + dataToken,
		"Content-Type":       "application/json",
		"X-Opencode-Session": "sess-1",
	})
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("post-drain admission: %d", rec.Code)
	}
	if h.rt.callCount() != 0 {
		t.Fatal("a request admitted after beginDrain dispatched upstream")
	}
	if handler.limiter.InFlight() != 0 {
		t.Fatal("a rejected admission leaked a limiter slot")
	}
}

// TestDataHandlerProcessCancelBeforeDispatch pauses an accepted request after
// tryEnter but before the dispatch context is built, cancels the process root,
// then releases it. The dispatch context must already be done, so no upstream
// attempt is made.
func TestDataHandlerProcessCancelBeforeDispatch(t *testing.T) {
	const dataToken = "dddddddddddddddddddddddddddddddd"
	handler, h := newTestDataHandler(t, dataToken)
	procCtx, procCancel := context.WithCancel(context.Background())
	admitted := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	handler.processCtx = procCtx
	handler.afterAdmission = func() {
		close(admitted)
		<-release
	}
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8787/v1/chat/completions", bytes.NewReader(hotBody))
	req.RequestURI = "/v1/chat/completions"
	req.Header.Set("Authorization", "Bearer "+dataToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Opencode-Session", "sess-1")
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	t.Cleanup(func() {
		procCancel()
		releaseOnce.Do(func() { close(release) })
		handler.beginDrain()
		handler.drain()
	})
	go func() {
		handler.ServeHTTP(rec, req)
		close(done)
	}()
	select {
	case <-admitted:
	case <-done:
		t.Fatal("request returned before admission")
	case <-time.After(3 * time.Second):
		t.Fatal("request never reached admission")
	}
	procCancel()
	releaseOnce.Do(func() { close(release) })
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("handler did not complete after the process root was cancelled")
	}
	if h.rt.callCount() != 0 {
		t.Fatalf("an already-cancelled process made %d upstream attempts", h.rt.callCount())
	}
	if handler.limiter.InFlight() != 0 {
		t.Fatal("process cancellation leaked a limiter slot")
	}
}

// TestDataHandlerClientCancellationPropagates proves ordinary client-request
// cancellation still reaches the dispatch context through the process child.
func TestDataHandlerClientCancellationPropagates(t *testing.T) {
	const dataToken = "dddddddddddddddddddddddddddddddd"
	handler, h := newTestDataHandler(t, dataToken)
	started := make(chan struct{})
	unblocked := make(chan struct{})
	var startedOnce, unblockedOnce sync.Once
	h.rt.set(func(req *http.Request, _ int) (*http.Response, error) {
		startedOnce.Do(func() { close(started) })
		<-req.Context().Done()
		unblockedOnce.Do(func() { close(unblocked) })
		return nil, req.Context().Err()
	})
	procCtx, procCancel := context.WithCancel(context.Background())
	defer procCancel()
	handler.processCtx = procCtx
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8787/v1/chat/completions", bytes.NewReader(hotBody))
	req.RequestURI = "/v1/chat/completions"
	clientCtx, cancelClient := context.WithCancel(context.Background())
	req = req.WithContext(clientCtx)
	req.Header.Set("Authorization", "Bearer "+dataToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Opencode-Session", "sess-1")
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	t.Cleanup(func() { cancelClient(); procCancel(); handler.beginDrain(); handler.drain() })
	go func() {
		handler.ServeHTTP(rec, req)
		close(done)
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("request never reached the upstream")
	}
	cancelClient()
	select {
	case <-unblocked:
	case <-time.After(3 * time.Second):
		t.Fatal("client cancellation did not reach the dispatch context")
	}
	<-done
	if h.rt.callCount() != 1 || handler.limiter.InFlight() != 0 {
		t.Fatal("client cancellation retried or leaked a limiter slot")
	}
}

// TestDoctorDefaultNoTransport proves the default doctor never contacts a
// provider: the injected transport fails the test on any RoundTrip.
func TestDoctorDefaultNoTransport(t *testing.T) {
	root := t.TempDir()
	configPath, stateDir := prepareTestRouterConfig(t, root)
	writeConfig(t, configPath, hotCLIConfig)
	rt := &recordingTransport{}
	rt.set(func(*http.Request, int) (*http.Response, error) {
		t.Error("default doctor performed a network round trip")
		return nil, errors.New("network disabled")
	})
	deps := productionCLIDeps()
	deps.probeTransport = rt

	code, out, errOut := runCLIWithDeps(t, deps, "--config", configPath, "--state-dir", stateDir, "doctor", "--json")
	if code != ExitSuccess {
		t.Fatalf("default doctor: code=%d err=%q", code, errOut)
	}
	if rt.callCount() != 0 {
		t.Fatalf("default doctor made %d round trips", rt.callCount())
	}
	var report doctorReport
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatalf("doctor --json: %v", err)
	}
	if report.Live {
		t.Fatal("default doctor reported live")
	}
}

// TestDoctorLiveProbesEachTargetOnce proves an explicit --live probe sends
// exactly one fixed request per target with no fallback or retry.
func TestDoctorLiveProbesEachTargetOnce(t *testing.T) {
	root := t.TempDir()
	configPath, stateDir := prepareTestRouterConfig(t, root)
	writeConfig(t, configPath, hotCLIConfig)
	seedAccounts(t, stateDir, hotCLIAccounts())
	t.Setenv("HOT_CLI_A", "synthetic-go-key")
	t.Setenv("HOT_CLI_B", "synthetic-or-key")

	rt := &recordingTransport{}
	rt.set(func(req *http.Request, _ int) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"ok":true}`)),
			Request:    req,
		}, nil
	})
	deps := productionCLIDeps()
	deps.probeTransport = rt
	deps.loadCatalog = func() ([]catalog.Template, error) { return doctorCatalog(), nil }

	code, out, errOut := runCLIWithDeps(t, deps, "--config", configPath, "--state-dir", stateDir, "doctor", "--live", "--json")
	if code != ExitSuccess {
		t.Fatalf("live doctor: code=%d err=%q", code, errOut)
	}
	if rt.callCount() != 2 {
		t.Fatalf("expected exactly two probe attempts, got %d", rt.callCount())
	}
	seen := map[string]int{}
	for i := 0; i < rt.callCount(); i++ {
		seen[rt.request(i).URL.String()]++
	}
	if seen["https://a.example.invalid/v1/chat/completions"] != 1 || seen["https://b.example.invalid/v1/chat/completions"] != 1 {
		t.Fatalf("expected one attempt per target, got %v", seen)
	}
	for i := 0; i < rt.callCount(); i++ {
		if !bytes.Contains(rt.body(i), []byte("Reply with OK.")) {
			t.Fatal("probe did not use the fixed non-sensitive content")
		}
		outboundtest.AssertBlankUserAgent(t, rt.request(i).Header)
		outboundtest.AssertNoRouterIdentity(t, rt.request(i).Header)
	}
	var report doctorReport
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatalf("decoding report: %v", err)
	}
	for _, target := range report.Targets {
		if target.LiveState != "ok" {
			t.Fatalf("target %s not ok: %+v", target.TargetID, target)
		}
	}
}

// TestDoctorLiveFailureExitsFour proves a failed probe is exactly exit 4 with
// no retry or fallback.
func TestDoctorLiveFailureExitsFour(t *testing.T) {
	root := t.TempDir()
	configPath, stateDir := prepareTestRouterConfig(t, root)
	writeConfig(t, configPath, hotCLIConfig)
	seedAccounts(t, stateDir, hotCLIAccounts())
	t.Setenv("HOT_CLI_A", "synthetic-go-key")
	t.Setenv("HOT_CLI_B", "synthetic-or-key")

	rt := &recordingTransport{}
	rt.set(func(req *http.Request, _ int) (*http.Response, error) {
		if req.URL.Host == "b.example.invalid" {
			return nil, errors.New("synthetic transport failure")
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"ok":true}`)),
			Request:    req,
		}, nil
	})
	deps := productionCLIDeps()
	deps.probeTransport = rt
	deps.loadCatalog = func() ([]catalog.Template, error) { return doctorCatalog(), nil }

	code, _, _ := runCLIWithDeps(t, deps, "--config", configPath, "--state-dir", stateDir, "doctor", "--live", "--json")
	if code != ExitLiveFailed {
		t.Fatalf("failed live probe: code=%d want %d", code, ExitLiveFailed)
	}
	if rt.callCount() != 2 {
		t.Fatalf("expected one attempt per target with no retry, got %d", rt.callCount())
	}
}

// closeTrackingListener records whether a listener was closed; it is never
// served.
type closeTrackingListener struct {
	closed atomic.Bool
}

func (l *closeTrackingListener) Accept() (net.Conn, error) { select {} }
func (l *closeTrackingListener) Close() error {
	l.closed.Store(true)
	return nil
}
func (l *closeTrackingListener) Addr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1}
}

// offlineDispatcherFactory builds a dispatcher over the runtime's own store
// with a recording transport, so lifecycle tests never touch a provider.
func offlineDispatcherFactory(rt http.RoundTripper) func(config.Loaded, *store.Store, *store.CompletionQueue, []byte, *session.Runtime) (*Dispatcher, error) {
	return func(cfg config.Loaded, st *store.Store, q *store.CompletionQueue, secret []byte, runtime *session.Runtime) (*Dispatcher, error) {
		return newRoutingDispatcher(cfg, st, q, secret, runtime, seams{
			roundTrip:         rt,
			resolveCredential: defaultResolver,
		})
	}
}

// TestShutdownPartialBindCleanup proves a second-bind failure closes the first
// listener and releases the instance lock.
func TestShutdownPartialBindCleanup(t *testing.T) {
	root := t.TempDir()
	configPath, stateDir := prepareTestRouterConfig(t, root)
	cfg, err := loadRoutingConfig(configPath)
	if err != nil {
		t.Fatal(err)
	}
	first := &closeTrackingListener{}
	calls := 0
	r := &serveRuntime{
		loaded:     cfg,
		configPath: configPath,
		stateDir:   stateDir,
		stdout:     io.Discard,
		stderr:     io.Discard,
		grace:      50 * time.Millisecond,
		now:        time.Now,
		listen: func(network, addr string) (net.Listener, error) {
			calls++
			if calls == 1 {
				return first, nil
			}
			return nil, errors.New("synthetic bind failure")
		},
		newRoutingDispatcher: offlineDispatcherFactory(&recordingTransport{}),
	}
	code := r.run(context.Background())
	if code != ExitUnavailable {
		t.Fatalf("partial bind: code=%d", code)
	}
	if !first.closed.Load() {
		t.Fatal("partial bind left the first listener open")
	}
	release, err := platform.AcquireLock(stateDir)
	if err != nil {
		t.Fatalf("instance lock was not released: %v", err)
	}
	_ = release()
}

// TestServeStartupShutdownFlushesQueue runs the real lifecycle against
// ephemeral loopback ports with an offline dispatcher, then proves the
// completion was flushed before the store closed and the lock was released.
func TestServeStartupShutdownFlushesQueue(t *testing.T) {
	root := t.TempDir()
	configPath, stateDir := prepareTestRouterConfig(t, root)
	dataAddr, controlAddr := freeLoopbackPair(t)
	writeConfig(t, configPath, testConfigTOML(dataAddr, controlAddr))
	cfg, err := loadRoutingConfig(configPath)
	if err != nil {
		t.Fatal(err)
	}

	rt := &recordingTransport{}
	rt.set(jsonResponse(200, `{"id":"x","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))
	ctx, cancel := context.WithCancel(context.Background())
	r := &serveRuntime{
		newPrivacyRuntime:    testPrivacyRuntime,
		loaded:               cfg,
		configPath:           configPath,
		stateDir:             stateDir,
		stdout:               io.Discard,
		stderr:               io.Discard,
		grace:                2 * time.Second,
		now:                  time.Now,
		listen:               net.Listen,
		newRoutingDispatcher: offlineDispatcherFactory(rt),
	}
	done := make(chan int, 1)
	go func() { done <- r.run(ctx) }()
	joined := false
	t.Cleanup(func() {
		cancel()
		if !joined {
			<-done
		}
	})

	healthClient := newOwnedHTTPClient(200 * time.Millisecond)
	chatClient := newOwnedHTTPClient(5 * time.Second)

	waitForHealthWithClient(t, healthClient, dataAddr)
	resp, err := postChatWithClient(chatClient, dataAddr, testDataTokenSentinel)
	if err != nil {
		t.Fatalf("chat: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("chat status=%d body=%s", resp.StatusCode, body)
	}
	_ = resp.Body.Close()

	// Close this test's own sockets before draining: the data server must not
	// hold a pooled StateNew connection that the 2 s grace cannot reap.
	healthClient.CloseIdleConnections()
	chatClient.CloseIdleConnections()
	cancel()
	select {
	case code := <-done:
		joined = true
		if code != ExitSuccess {
			t.Fatalf("serve shutdown: code=%d", code)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("serve did not shut down")
	}

	reopened, err := store.Open(filepath.Join(stateDir, platform.DatabaseName))
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer reopened.Close()
	data, err := reopened.ReadRoutingSnapshot(context.Background(), time.Now().UnixMilli())
	if err != nil {
		t.Fatalf("read snapshot: %v", err)
	}
	if len(data.RecentRequests) != 1 {
		t.Fatalf("completion was not flushed before close: %d records", len(data.RecentRequests))
	}
	if data.RecentRequests[0].Status != "completed" {
		t.Fatalf("unexpected terminal status: %s", data.RecentRequests[0].Status)
	}
	release, err := platform.AcquireLock(stateDir)
	if err != nil {
		t.Fatalf("instance lock was not released: %v", err)
	}
	_ = release()
}

// TestServeGraceKeepsActiveRequestAlive proves a process signal only starts
// draining: the active request survives until the grace deadline, then is
// cancelled and joined before the store and lock are released.
func TestServeGraceKeepsActiveRequestAlive(t *testing.T) {
	root := t.TempDir()
	configPath, stateDir := prepareTestRouterConfig(t, root)
	dataAddr, controlAddr := freeLoopbackPair(t)
	writeConfig(t, configPath, testConfigTOML(dataAddr, controlAddr))
	cfg, err := loadRoutingConfig(configPath)
	if err != nil {
		t.Fatal(err)
	}

	rt := &recordingTransport{}
	started := make(chan struct{})
	unblocked := make(chan struct{})
	var startedOnce, unblockedOnce sync.Once
	rt.set(func(req *http.Request, _ int) (*http.Response, error) {
		startedOnce.Do(func() { close(started) })
		<-req.Context().Done()
		unblockedOnce.Do(func() { close(unblocked) })
		return nil, req.Context().Err()
	})

	ctx, cancel := context.WithCancel(context.Background())
	r := &serveRuntime{
		newPrivacyRuntime:    testPrivacyRuntime,
		loaded:               cfg,
		configPath:           configPath,
		stateDir:             stateDir,
		stdout:               io.Discard,
		stderr:               io.Discard,
		grace:                250 * time.Millisecond,
		now:                  time.Now,
		listen:               net.Listen,
		newRoutingDispatcher: offlineDispatcherFactory(rt),
	}
	done := make(chan int, 1)
	go func() { done <- r.run(ctx) }()
	waitForHealth(t, dataAddr)

	chatDone := make(chan struct{})
	go func() {
		resp, err := postChat(dataAddr, testDataTokenSentinel)
		if err == nil {
			_ = resp.Body.Close()
		}
		close(chatDone)
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("request never reached the upstream")
	}

	// A signal starts draining; it must not cancel the active request yet.
	cancel()
	select {
	case <-unblocked:
		t.Fatal("active request was cancelled before the grace deadline")
	case <-time.After(60 * time.Millisecond):
	}

	select {
	case <-unblocked:
	case <-time.After(3 * time.Second):
		t.Fatal("active request was not cancelled at the grace deadline")
	}
	select {
	case code := <-done:
		// The request was force-cancelled at the drain deadline, so the queue
		// could not complete within the shared window: non-clean exit 3, but
		// every producer was still joined and the state released.
		if code != ExitUnavailable {
			t.Fatalf("expiry shutdown code=%d, want %d", code, ExitUnavailable)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serve did not shut down")
	}
	<-chatDone
	release, err := platform.AcquireLock(stateDir)
	if err != nil {
		t.Fatalf("lock not released after the post-cancel joins: %v", err)
	}
	_ = release()
}

// degradingDispatcherFactory latches the completion queue degraded before
// serving, so shutdown must report the queue failure while still joining the
// worker and releasing the store and lock.
func degradingDispatcherFactory(t *testing.T, rt http.RoundTripper) func(config.Loaded, *store.Store, *store.CompletionQueue, []byte, *session.Runtime) (*Dispatcher, error) {
	t.Helper()
	return func(cfg config.Loaded, st *store.Store, q *store.CompletionQueue, secret []byte, runtime *session.Runtime) (*Dispatcher, error) {
		if err := q.Enqueue(store.Completion{RequestID: "no-such-request"}); err != nil {
			return nil, err
		}
		deadline := time.Now().Add(2 * time.Second)
		for !q.TelemetryDegraded() && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		if !q.TelemetryDegraded() {
			t.Fatal("completion queue never latched degraded")
		}
		return newRoutingDispatcher(cfg, st, q, secret, runtime, seams{roundTrip: rt, resolveCredential: defaultResolver})
	}
}

// TestServeQueueDegradedStillClosesResources proves a degraded completion queue
// is reported with exit 3 while the queue worker, store and lock are all still
// joined and released.
func TestServeQueueDegradedStillClosesResources(t *testing.T) {
	root := t.TempDir()
	configPath, stateDir := prepareTestRouterConfig(t, root)
	dataAddr, controlAddr := freeLoopbackPair(t)
	writeConfig(t, configPath, testConfigTOML(dataAddr, controlAddr))
	cfg, err := loadRoutingConfig(configPath)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	r := &serveRuntime{
		loaded:               cfg,
		configPath:           configPath,
		stateDir:             stateDir,
		stdout:               io.Discard,
		stderr:               io.Discard,
		grace:                100 * time.Millisecond,
		now:                  time.Now,
		listen:               net.Listen,
		newRoutingDispatcher: degradingDispatcherFactory(t, &recordingTransport{}),
	}
	done := make(chan int, 1)
	go func() { done <- r.run(ctx) }()
	waitForDataUp(t, dataAddr)
	cancel()
	select {
	case code := <-done:
		if code != ExitUnavailable {
			t.Fatalf("degraded shutdown code=%d, want %d", code, ExitUnavailable)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serve did not return")
	}
	release, err := platform.AcquireLock(stateDir)
	if err != nil {
		t.Fatalf("store/lock must be released after the queue worker joined: %v", err)
	}
	_ = release()
}

// blockedChatTransport blocks until the request context ends and reports when
// it started and when it was cancelled.
type blockedChatTransport struct {
	rt        *recordingTransport
	started   chan struct{}
	unblocked chan struct{}
}

func newBlockedChatTransport() *blockedChatTransport {
	b := &blockedChatTransport{
		rt:        &recordingTransport{},
		started:   make(chan struct{}),
		unblocked: make(chan struct{}),
	}
	var startedOnce, unblockedOnce sync.Once
	b.rt.set(func(req *http.Request, _ int) (*http.Response, error) {
		startedOnce.Do(func() { close(b.started) })
		<-req.Context().Done()
		unblockedOnce.Do(func() { close(b.unblocked) })
		return nil, req.Context().Err()
	})
	return b
}

// TestShutdownExpiredDeadlineStillCancelsRequests proves the post-drain check
// handles a deadline that has already expired even if server completion and the
// deadline become ready simultaneously: the blocked request is still cancelled.
func TestShutdownExpiredDeadlineStillCancelsRequests(t *testing.T) {
	root := t.TempDir()
	configPath, stateDir := prepareTestRouterConfig(t, root)
	dataAddr, controlAddr := freeLoopbackPair(t)
	writeConfig(t, configPath, testConfigTOML(dataAddr, controlAddr))
	cfg, err := loadRoutingConfig(configPath)
	if err != nil {
		t.Fatal(err)
	}

	blocked := newBlockedChatTransport()
	ctx, cancel := context.WithCancel(context.Background())
	r := &serveRuntime{
		newPrivacyRuntime:    testPrivacyRuntime,
		loaded:               cfg,
		configPath:           configPath,
		stateDir:             stateDir,
		stdout:               io.Discard,
		stderr:               io.Discard,
		grace:                time.Nanosecond, // deadline is already expired
		now:                  time.Now,
		listen:               net.Listen,
		newRoutingDispatcher: offlineDispatcherFactory(blocked.rt),
	}
	done := make(chan int, 1)
	go func() { done <- r.run(ctx) }()
	waitForHealth(t, dataAddr)

	go func() {
		resp, err := postChat(dataAddr, testDataTokenSentinel)
		if err == nil {
			_ = resp.Body.Close()
		}
	}()
	select {
	case <-blocked.started:
	case <-time.After(3 * time.Second):
		t.Fatal("request never reached the upstream")
	}
	cancel()
	select {
	case <-blocked.unblocked:
	case <-time.After(3 * time.Second):
		t.Fatal("an already-expired deadline did not cancel the active request")
	}
	select {
	case code := <-done:
		if code != ExitUnavailable {
			t.Fatalf("expired-deadline shutdown code=%d, want %d", code, ExitUnavailable)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serve did not shut down")
	}
	release, err := platform.AcquireLock(stateDir)
	if err != nil {
		t.Fatalf("lock not released: %v", err)
	}
	_ = release()
}

// TestShutdownRetentionCannotDelayRequestCancellation proves a blocked retention
// loop does not delay cancellation at the request-drain deadline.
func TestShutdownRetentionCannotDelayRequestCancellation(t *testing.T) {
	root := t.TempDir()
	configPath, stateDir := prepareTestRouterConfig(t, root)
	dataAddr, controlAddr := freeLoopbackPair(t)
	writeConfig(t, configPath, testConfigTOML(dataAddr, controlAddr))
	cfg, err := loadRoutingConfig(configPath)
	if err != nil {
		t.Fatal(err)
	}

	retentionStarted := make(chan struct{})
	releaseRetention := make(chan struct{})
	blocked := newBlockedChatTransport()
	ctx, cancel := context.WithCancel(context.Background())
	r := &serveRuntime{
		newPrivacyRuntime:    testPrivacyRuntime,
		loaded:               cfg,
		configPath:           configPath,
		stateDir:             stateDir,
		stdout:               io.Discard,
		stderr:               io.Discard,
		grace:                200 * time.Millisecond,
		now:                  time.Now,
		listen:               net.Listen,
		newRoutingDispatcher: offlineDispatcherFactory(blocked.rt),
		retention: func(_ context.Context, _ *store.Store, _ func() time.Time, done chan<- struct{}) {
			close(retentionStarted)
			<-releaseRetention
			close(done)
		},
	}
	done := make(chan int, 1)
	go func() { done <- r.run(ctx) }()
	waitForHealth(t, dataAddr)
	select {
	case <-retentionStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("injected retention never started")
	}

	go func() {
		resp, err := postChat(dataAddr, testDataTokenSentinel)
		if err == nil {
			_ = resp.Body.Close()
		}
	}()
	select {
	case <-blocked.started:
	case <-time.After(3 * time.Second):
		t.Fatal("request never reached the upstream")
	}
	cancel()
	select {
	case <-blocked.unblocked:
	case <-time.After(3 * time.Second):
		t.Fatal("blocked retention delayed request cancellation at grace")
	}

	// The runtime must still join retention affirmatively before releasing.
	select {
	case <-done:
		t.Fatal("serve returned before the blocked retention was joined")
	case <-time.After(100 * time.Millisecond):
	}
	close(releaseRetention)
	select {
	case code := <-done:
		if code != ExitUnavailable {
			t.Fatalf("post-expiry shutdown code=%d, want %d", code, ExitUnavailable)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serve did not shut down after retention was released")
	}
	release, err := platform.AcquireLock(stateDir)
	if err != nil {
		t.Fatalf("lock not released: %v", err)
	}
	_ = release()
}

// TestShutdownExpiredDeadlineNonCleanEvenWhenQueueDrained is the deterministic
// regression for the post-expiry classification race. It forces the exact
// product condition the probabilistic retention test only sometimes reaches:
// the grace window expires with a force-cancelled in-flight request while the
// completion queue is already cleanly stopped, so the runtime's own
// expired-context q.Shutdown observes a clean result no matter how the worker
// and caller goroutines are scheduled. An elapsed grace window with a
// force-cancelled request is never a clean stop: exit must be ExitUnavailable
// (3) even though q.Shutdown returns nil.
func TestShutdownExpiredDeadlineNonCleanEvenWhenQueueDrained(t *testing.T) {
	root := t.TempDir()
	configPath, stateDir := prepareTestRouterConfig(t, root)
	dataAddr, controlAddr := freeLoopbackPair(t)
	writeConfig(t, configPath, testConfigTOML(dataAddr, controlAddr))
	cfg, err := loadRoutingConfig(configPath)
	if err != nil {
		t.Fatal(err)
	}

	blocked := newBlockedChatTransport()
	queues := make(chan *store.CompletionQueue, 1)
	ctx, cancel := context.WithCancel(context.Background())
	r := &serveRuntime{
		newPrivacyRuntime: testPrivacyRuntime,
		loaded:            cfg,
		configPath:        configPath,
		stateDir:          stateDir,
		stdout:            io.Discard,
		stderr:            io.Discard,
		grace:             200 * time.Millisecond,
		now:               time.Now,
		listen:            net.Listen,
		newRoutingDispatcher: func(cfg config.Loaded, st *store.Store, q *store.CompletionQueue, secret []byte, runtime *session.Runtime) (*Dispatcher, error) {
			queues <- q
			return newRoutingDispatcher(cfg, st, q, secret, runtime, seams{
				roundTrip:         blocked.rt,
				resolveCredential: defaultResolver,
			})
		},
	}
	done := make(chan int, 1)
	go func() { done <- r.run(ctx) }()
	waitForHealth(t, dataAddr)

	var queue *store.CompletionQueue
	select {
	case queue = <-queues:
	case <-time.After(3 * time.Second):
		t.Fatal("dispatcher factory never ran")
	}

	go func() {
		resp, err := postChat(dataAddr, testDataTokenSentinel)
		if err == nil {
			_ = resp.Body.Close()
		}
	}()
	select {
	case <-blocked.started:
	case <-time.After(3 * time.Second):
		t.Fatal("request never reached the upstream")
	}

	// Force the deterministic branch: stop the queue cleanly before the runtime
	// reaches its own expired-context Shutdown, so queueErr can only be nil and
	// the exit must be decided by the observed deadline alone.
	if err := queue.Shutdown(context.Background()); err != nil {
		t.Fatalf("pre-drain queue shutdown: %v", err)
	}

	cancel()
	select {
	case <-blocked.unblocked:
	case <-time.After(3 * time.Second):
		t.Fatal("expired grace did not force-cancel the in-flight request")
	}
	select {
	case code := <-done:
		if code != ExitUnavailable {
			t.Fatalf("clean-queue post-expiry shutdown code=%d, want %d", code, ExitUnavailable)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serve did not shut down")
	}
	release, err := platform.AcquireLock(stateDir)
	if err != nil {
		t.Fatalf("lock not released: %v", err)
	}
	_ = release()
}

// waitForDataUp waits until the data listener answers, regardless of status
// (a degraded router answers /healthz with 503). Like waitForHealth, a
// fresh-state Core may need more than the ordinary bound under -race; see
// coreWaitBudget.
func waitForDataUp(t *testing.T, addr string) {
	t.Helper()
	client := &http.Client{Timeout: 200 * time.Millisecond}
	deadline := time.Now().Add(coreWaitBudget(5 * time.Second))
	for time.Now().Before(deadline) {
		resp, err := client.Get("http://" + addr + "/healthz")
		if err == nil {
			_ = resp.Body.Close()
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("router data listener never became reachable")
}

// newOwnedHTTPClient returns a client whose transport is owned by the caller
// (never the process-global http.DefaultTransport) and which does not keep
// connections alive. A test can therefore close every socket it opened before
// it triggers graceful shutdown, instead of leaving a pooled connection in the
// server's StateNew bookkeeping that a sub-5s shutdown grace cannot reap.
func newOwnedHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			Proxy:             nil,
			DisableKeepAlives: true,
		},
	}
}

func waitForHealth(t *testing.T, addr string) {
	t.Helper()
	waitForHealthWithClient(t, &http.Client{Timeout: 200 * time.Millisecond}, addr)
}

func waitForHealthWithClient(t *testing.T, client *http.Client, addr string) {
	t.Helper()
	// A fresh-state Core startup under -race in the nightly's parallel
	// packages can need more than 5s; see coreWaitBudget.
	deadline := time.Now().Add(coreWaitBudget(5 * time.Second))
	for time.Now().Before(deadline) {
		resp, err := client.Get("http://" + addr + "/healthz")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("router never became healthy")
}

func postChat(addr, token string) (*http.Response, error) {
	return postChatWithClient(&http.Client{Timeout: 5 * time.Second}, addr, token)
}

func postChatWithClient(client *http.Client, addr, token string) (*http.Response, error) {
	req, err := http.NewRequest(http.MethodPost, "http://"+addr+"/v1/chat/completions", strings.NewReader(`{"model":"chat","messages":[{"role":"user","content":"hello"}]}`))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Opencode-Session", "sess-1")
	return client.Do(req)
}

// TestShutdownRepeatedCancelSafe proves repeated process cancellation does not
// panic or block the lifecycle.
func TestShutdownRepeatedCancelSafe(t *testing.T) {
	root := t.TempDir()
	configPath, stateDir := prepareTestRouterConfig(t, root)
	dataAddr, controlAddr := freeLoopbackPair(t)
	writeConfig(t, configPath, testConfigTOML(dataAddr, controlAddr))
	cfg, err := loadRoutingConfig(configPath)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	r := &serveRuntime{
		loaded:               cfg,
		configPath:           configPath,
		stateDir:             stateDir,
		stdout:               io.Discard,
		stderr:               io.Discard,
		grace:                time.Second,
		now:                  time.Now,
		listen:               net.Listen,
		newRoutingDispatcher: offlineDispatcherFactory(&recordingTransport{}),
	}
	done := make(chan int, 1)
	go func() { done <- r.run(ctx) }()
	waitForHealth(t, dataAddr)
	cancel()
	cancel()
	select {
	case code := <-done:
		if code != ExitSuccess {
			t.Fatalf("repeated cancel: code=%d", code)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("serve did not shut down after repeated cancel")
	}
}
