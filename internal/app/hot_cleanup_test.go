package app

import (
	"bytes"
	"encoding/json"
	"go/parser"
	"go/token"
	"io"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// The product dependency graph, not comments or historical documents, defines
// the runtime closure. A restored legacy dependency must fail this guard.
func TestHotNoLegacyRuntimeImports(t *testing.T) {
	command := exec.Command("go", "list", "-deps", "-json", "./cmd/sluice")
	command.Dir = filepath.Join("..", "..")
	raw, err := command.Output()
	if err != nil {
		t.Fatal("product dependency graph unavailable", err)
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	for {
		var pkg struct {
			ImportPath string
			Dir        string
			GoFiles    []string
		}
		if err := decoder.Decode(&pkg); err == io.EOF {
			break
		} else if err != nil {
			t.Fatal("product dependency metadata unavailable", err)
		}
		if !strings.HasPrefix(pkg.ImportPath, "sluice/") {
			continue
		}
		for _, file := range pkg.GoFiles {
			ast, err := parser.ParseFile(token.NewFileSet(), filepath.Join(pkg.Dir, file), nil, parser.ImportsOnly)
			if err != nil {
				t.Fatal("product imports unavailable", err)
			}
			for _, spec := range ast.Imports {
				name, err := strconv.Unquote(spec.Path.Value)
				if err != nil {
					t.Fatal(err)
				}
				for _, obsolete := range []string{"routing", "provider", "model", "endpoint", "routeidentity"} {
					if name == "sluice/internal/"+obsolete {
						t.Errorf("legacy product dependency: %s imports %s in %s", pkg.ImportPath, obsolete, file)
					}
				}
			}
		}
	}
}
