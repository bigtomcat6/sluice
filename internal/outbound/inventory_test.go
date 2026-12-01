package outbound_test

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// TestOutboundClientInventory guards the reviewed list of every client
// construction in non-test source under internal and cmd. A new file, a
// dropped file, or a changed count fails here, forcing each new external
// client to be reviewed and wrapped with outbound.Transport (or registered as
// a base transport wrapped elsewhere, or local-only).
func TestOutboundClientInventory(t *testing.T) {
	pattern := regexp.MustCompile(`http\.Client\{|http\.Transport\{|http\.DefaultTransport|http\.DefaultClient|http\.(Get|Post|Head|PostForm)\(`)
	// kind "outbound": external client, the file must wrap it with
	// outbound.Transport. kind "wrapper": the outbound package itself, whose
	// default-transport fallback is expected. kind "base": builds a base
	// transport that another file wraps. kind "local": talks to this machine
	// only and must not carry router identity to the outside.
	inventory := map[string]struct {
		count int
		kind  string
	}{
		"internal/outbound/outbound.go":         {1, "wrapper"},
		"internal/app/dispatch.go":              {1, "outbound"},
		"internal/app/doctor.go":                {2, "outbound"},
		"internal/app/run.go":                   {3, "base"},
		"internal/app/serve.go":                 {2, "base"},
		"internal/app/control_client.go":        {1, "local"},
		"internal/app/stop.go":                  {1, "local"},
		"internal/modelcatalog/service.go":      {2, "outbound"},
		"internal/imagecapability/refresher.go": {2, "outbound"},
		"internal/quota/service.go":             {2, "outbound"},
		"internal/opendesign/client.go":         {3, "outbound"},
		"internal/privacy/pii/fetch.go":         {1, "outbound"},
		"internal/supervisor/core_client.go":    {2, "local"},
		"internal/supervisor/engine.go":         {2, "local"},

		"internal/app/rename_migration_stop.go": {2, "local"},
	}
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	actual := map[string]int{}
	for _, dir := range []string{"internal", "cmd"} {
		walkErr := filepath.WalkDir(filepath.Join(repoRoot, dir), func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			if hits := len(pattern.FindAllString(string(raw), -1)); hits > 0 {
				relative, err := filepath.Rel(repoRoot, path)
				if err != nil {
					return err
				}
				actual[filepath.ToSlash(relative)] = hits
			}
			return nil
		})
		if walkErr != nil {
			t.Fatal(walkErr)
		}
	}
	for file, hits := range actual {
		entry, registered := inventory[file]
		if !registered {
			t.Errorf("%s constructs an HTTP client %d times but is not registered; 新增对外客户端须套 outbound.Transport 后再登记", file, hits)
			continue
		}
		if entry.count != hits {
			t.Errorf("%s has %d client constructions, inventory lists %d; 新增对外客户端须套 outbound.Transport 后再登记", file, hits, entry.count)
		}
	}
	for file, entry := range inventory {
		_, found := actual[file]
		if !found {
			t.Errorf("%s is registered with %d client constructions but has none left; update the inventory", file, entry.count)
			continue
		}
		if entry.kind == "outbound" {
			raw, err := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(file)))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(raw), "outbound.Transport(") {
				t.Errorf("%s is registered as external but never wraps with outbound.Transport; 新增对外客户端须套 outbound.Transport 后再登记", file)
			}
		}
	}
}
