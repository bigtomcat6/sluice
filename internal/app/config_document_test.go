package app

import (
	"bytes"
	"context"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sluice/internal/catalog"
	"sluice/internal/config"
	"sluice/internal/credentials"
	"sluice/internal/platform"
)

func TestDoctorPublicRevisionOracle(t *testing.T) {
	raw := []byte(hotCLIConfig)
	t.Setenv("HOT_CLI_A", "synthetic-secret-key-a")
	t.Setenv("HOT_CLI_B", "synthetic-secret-key-b")
	path, state := writeDocumentFixture(t, raw)
	seedAccounts(t, state, hotCLIAccounts())
	cfg, err := loadRoutingConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	deps := cliDeps{loadCatalog: func() ([]catalog.Template, error) { return hotCatalog(), nil }}
	view, err := (cliEnv{deps: deps}).doctorView(cfg, state)
	if err != nil {
		t.Fatal(err)
	}
	private, public := view.Graph().PrivateRevision(), view.Graph().PublicRevision()
	if private == public {
		t.Fatal("fixture does not distinguish revisions")
	}
	for _, args := range [][]string{{"doctor", "--json"}, {"doctor"}, {"config", "check"}} {
		code, out, stderr := runCLIWithDeps(t, deps, append([]string{"--config", path, "--state-dir", state}, args...)...)
		if code != ExitSuccess || strings.Contains(out, private) || strings.Contains(stderr, private) {
			t.Fatal("CLI leaked private revision or omitted public revision")
		}
		if !strings.Contains(out, public) {
			t.Fatal("CLI omitted public revision")
		}
		if len(args) == 2 && args[0] == "doctor" {
			var report doctorReport
			if json.Unmarshal([]byte(out), &report) != nil || report.ConfigRevision != public || report.Live || len(report.Targets) != 2 {
				t.Fatal("diagnose public revision")
			}
		}
	}
}

func writeDocumentFixture(t *testing.T, raw []byte) (string, string) {
	t.Helper()
	path, state := documentFixturePaths(t)
	startup, cfg, declared, err := fixtureStartupDocument(string(raw))
	if err != nil {
		t.Fatalf("fixture declaration does not compile: %v", err)
	}
	if declared {
		if err := platform.EnsurePrivateDir(state); err != nil {
			t.Fatal(err)
		}
		writeTestRouter(t, state, cfg, catalog.Builtins(), credentials.AccountFile{Version: 1, Accounts: []credentials.Account{}, Retired: []string{}})
		raw = []byte(startup)
	}
	if os.WriteFile(path, raw, 0600) != nil {
		t.Fatal("fixture write")
	}
	return path, state
}

// writeRawDocumentFixture writes bytes without declaration translation, for
// fixtures that deliberately contain an invalid declaration.
func writeRawDocumentFixture(t *testing.T, raw []byte) (string, string) {
	t.Helper()
	path, state := documentFixturePaths(t)
	if os.WriteFile(path, raw, 0600) != nil {
		t.Fatal("fixture write")
	}
	return path, state
}

func documentFixturePaths(t *testing.T) (string, string) {
	t.Helper()
	root := t.TempDir()
	isolateTestHome(t, filepath.Join(root, "home"))
	return filepath.Join(root, "config.toml"), filepath.Join(root, "state")
}

func configuredFixture(t *testing.T) []byte {
	t.Helper()
	raw, err := os.ReadFile("../../configs/example-v2.toml")
	if err != nil {
		t.Fatal("fixture read")
	}
	return raw
}

func TestConfiguredServeProductionStartsAndStops(t *testing.T) {
	dataAddr, controlAddr := freeLoopbackPair(t)
	raw := strings.NewReplacer("127.0.0.1:8787", dataAddr, "127.0.0.1:8788", controlAddr).Replace(string(configuredFixture(t)))
	path, state := writeDocumentFixture(t, []byte(raw))
	seedAccounts(t, state, productAccountsDoc())
	var out, stderr bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if Run(ctx, []string{"--config", path, "--state-dir", state, "serve"}, cancelOnServeReady{&out, cancel}, &stderr) != ExitSuccess || !strings.Contains(out.String(), "sluice serving data=") {
		t.Fatal("configured production startup/shutdown", stderr.String())
	}
	cfg, err := loadRoutingConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	view, err := (cliEnv{}).doctorView(cfg, state)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Graph = view.Graph()
	lines := strings.Split(strings.TrimSpace(stripProviderKeyBackupNotices(stderr.String())), "\n")
	if len(lines) != len(cfg.Graph.Endpoints()) {
		t.Fatal("startup log count differs")
	}
	for _, line := range lines {
		var record map[string]any
		if json.Unmarshal([]byte(line), &record) != nil || record["msg"] != "startup_selection" || record["level"] != "INFO" || record["selection_generation"] != "1" {
			t.Fatal("unsafe startup log", line)
		}
		endpoint, ok := record["endpoint"].(string)
		_, found := cfg.Graph.Endpoint(endpoint)
		if !ok || !found || record["provider"] != "a" {
			t.Fatal("startup did not log actual selection")
		}
	}
	release, err := platform.AcquireLock(state)
	if err != nil {
		t.Fatal("configured shutdown leaked lock")
	}
	_ = release()
}

func TestDocumentInputErrorsAreContentFree(t *testing.T) {
	for _, raw := range [][]byte{[]byte("schema_version = 3\nsecret_SYNTAX_SENTINEL = \"unterminated"), []byte(hotCLIConfig + "unexpected_field = 1\n"), []byte(strings.Replace(hotCLIConfig, `model="deepseek-v4.1-flash"`, `model="SOURCE_SENTINEL"`, 1)), []byte(strings.Repeat("#", maxConfigReadBytes+1))} {
		path, state := writeRawDocumentFixture(t, raw)
		for _, args := range [][]string{{"config", "check"}, {"doctor", "--json"}, {"integrate", "opencode", "--print"}, {"serve"}} {
			var out, stderr bytes.Buffer
			if Run(context.Background(), append([]string{"--config", path, "--state-dir", state}, args...), &out, &stderr) != ExitInput || out.Len() != 0 || strings.Contains(stderr.String(), "SENTINEL") {
				t.Fatal("unsafe input error")
			}
			if _, err := os.Lstat(state); !os.IsNotExist(err) {
				t.Fatal("input error created state")
			}
		}
	}
}

// Like the legacy bootstrap boundary oracle, this checks the owning functions
// without adding production reader permissions or touching user credentials.
func TestConfiguredOfflineSourceBoundary(t *testing.T) {
	owners := map[string]map[string]bool{
		"run.go":                     {"loadRoutingConfig": true, "runConfigCheck": true},
		"registry_cli_configured.go": {"runRoutingList": true},
		"integrate.go":               {"runIntegrate": true, "openCodeRoutingFragmentJSON": true},
	}
	for path, names := range owners {
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if err != nil {
			t.Fatal("source parse")
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || !names[fn.Name.Name] {
				continue
			}
			delete(names, fn.Name.Name)
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				switch sel.Sel.Name {
				case "Resolve", "Stat", "Lstat", "StatAuth", "ReadFile", "ReadSecret", "Open", "Getenv", "LookupEnv", "LookupHost", "LookupIP", "Dial", "RoundTrip", "ReadRegistry", "EnsureState":
					t.Fatal("offline owner touches secret, filesystem, registry or network")
				}
				return true
			})
		}
		if len(names) != 0 {
			t.Fatal("missing offline owner")
		}
	}
}

func TestLoadRoutingConfigTypedAndBounded(t *testing.T) {
	for _, fixture := range []string{"../../configs/example.toml", "../../configs/example-v2.toml"} {
		raw, err := os.ReadFile(fixture)
		if err != nil {
			t.Fatal("fixture read")
		}
		path, _ := writeDocumentFixture(t, raw)
		cfg, err := loadRoutingConfig(path)
		if err != nil || cfg.Graph == nil || cfg.SchemaVersion != 4 || cfg.Server.DataAddr != "127.0.0.1:8787" {
			t.Fatal("typed document contract")
		}
	}
	path, _ := writeDocumentFixture(t, []byte(strings.Repeat("#", maxConfigReadBytes+1)))
	if _, err := loadRoutingConfig(path); err == nil {
		t.Fatal("oversized document accepted")
	}
}

func TestRouterGroupV1DocumentIsNotRewritten(t *testing.T) {
	cfg, err := config.ParseLoaded([]byte(c1Server))
	if err != nil {
		t.Fatal(err)
	}
	state := t.TempDir()
	path := filepath.Join(state, "router.json")
	original := []byte(c1Document)
	if err := os.MkdirAll(state, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, original, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := routerView(cfg, state, catalog.Builtins()); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(after, original) {
		t.Fatal("unrequested v1 rewrite")
	}
	doc, err := credentials.ParseRouter(after)
	if err != nil || doc.Version != 5 || doc.TargetGroups != nil {
		t.Fatalf("document changed: %#v %v", doc, err)
	}
}
