package platform_test

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Exercise Git's checkout filter with Windows-style autocrlf, not a normalized
// copy of the fixture: the existing protocol/generated-byte assertions stay exact.
func TestByteSensitiveFixturesStayLFWithAutoCRLF(t *testing.T) {
	root := filepath.Join("..", "..")
	paths := []string{"internal/config/testdata/config-valid.toml", "apps/tui/src/api/schema.d.ts"}
	err := filepath.WalkDir(filepath.Join(root, "tests", "fixtures", "wire"), func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.IsDir() && filepath.Ext(path) == ".sse" {
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			paths = append(paths, filepath.ToSlash(rel))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range paths {
		t.Run(path, func(t *testing.T) {
			// A successful tree lookup distinguishes a missing HEAD path from
			// invalid HEAD/repository errors; only the former uses a temp object.
			tree, err := fixtureGit(root, nil, "ls-tree", "HEAD", "--", path)
			if err != nil {
				t.Fatal(err)
			}
			if len(tree) == 0 {
				if err := checkNewFixtureRoundTrip(root, path, t.TempDir()); err != nil {
					t.Fatal(err)
				}
				return
			}
			cmd := exec.Command("git", "-c", "core.autocrlf=true", "cat-file", "--filters", "HEAD:"+path)
			cmd.Dir = root
			got, err := cmd.Output()
			if err != nil {
				t.Fatal(err)
			}
			if bytes.Contains(got, []byte("\r\n")) || !bytes.Contains(got, []byte("\n")) {
				t.Fatal("byte-sensitive fixture must remain LF under core.autocrlf=true")
			}
			original, err := fixtureGit(root, nil, "cat-file", "blob", "HEAD:"+path)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, original) {
				t.Fatal("HEAD checkout filter changed byte-sensitive fixture")
			}
		})
	}
}

// All writes, including hash-object -w, are confined to the caller's TempDir.
// Compare against working bytes, never against a normalized copy of them.
func checkNewFixtureRoundTrip(root, path, temp string) error {
	raw, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(path)))
	if err != nil {
		return err
	}
	if bytes.Contains(raw, []byte("\r")) || !bytes.Contains(raw, []byte("\n")) {
		return fmt.Errorf("%s: working fixture must remain nonempty LF", path)
	}
	if filepath.Ext(path) == ".sse" && !bytes.HasSuffix(raw, []byte("\n\n")) {
		return fmt.Errorf("%s: missing exact SSE event delimiter", path)
	}
	attrs, err := fixtureGit(root, nil, "check-attr", "text", "eol", "whitespace", "--", path)
	if err != nil {
		return err
	}
	if !bytes.Contains(attrs, []byte(": text: set\n")) || !bytes.Contains(attrs, []byte(": eol: lf\n")) ||
		(filepath.Ext(path) == ".sse" && !bytes.Contains(attrs, []byte(": whitespace: -blank-at-eof\n"))) {
		return fmt.Errorf("%s: missing byte-sensitive Git attributes: %s", path, attrs)
	}
	if _, err := fixtureGit(temp, nil, "init", "--quiet"); err != nil {
		return err
	}
	// Copy applicable working rules, including any directory overrides.
	for dir := filepath.Dir(filepath.FromSlash(path)); ; dir = filepath.Dir(dir) {
		name := filepath.Join(dir, ".gitattributes")
		rules, err := os.ReadFile(filepath.Join(root, name))
		if err == nil {
			if err := os.MkdirAll(filepath.Join(temp, dir), 0700); err != nil {
				return err
			}
			if err := os.WriteFile(filepath.Join(temp, name), rules, 0600); err != nil {
				return err
			}
		} else if !os.IsNotExist(err) {
			return err
		}
		if dir == "." {
			break
		}
	}
	copiedAttrs, err := fixtureGit(temp, nil, "check-attr", "text", "eol", "whitespace", "--", path)
	if err != nil {
		return err
	}
	if !bytes.Equal(attrs, copiedAttrs) {
		return fmt.Errorf("%s: temporary Git attributes differ from working rules", path)
	}
	oid, err := fixtureGit(temp, raw, "-c", "core.autocrlf=true", "hash-object", "-w", "--stdin", "--path="+path)
	if err != nil {
		return err
	}
	got, err := fixtureGit(temp, nil, "-c", "core.autocrlf=true", "cat-file", "--filters", "--path="+path, strings.TrimSpace(string(oid)))
	if err != nil {
		return err
	}
	if !bytes.Equal(got, raw) || bytes.Contains(got, []byte("\r")) {
		return fmt.Errorf("%s: checkout filter changed working fixture bytes", path)
	}
	return nil
}

func fixtureGit(root string, input []byte, args ...string) ([]byte, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = root
	// Inherited GIT_DIR/GIT_OBJECT_DIRECTORY must never redirect temp writes
	// into the working repository (or another shared object store).
	for _, env := range os.Environ() {
		if !strings.HasPrefix(env, "GIT_") {
			cmd.Env = append(cmd.Env, env)
		}
	}
	cmd.Stdin = bytes.NewReader(input)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git %v: %w: %s", args, err, stderr.Bytes())
	}
	return out, nil
}

func TestNewFixtureRoundTrip(t *testing.T) {
	const path = "tests/fixtures/wire/new/tool.sse"
	rules, err := os.ReadFile("../../.gitattributes")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, body, override string
		wantError            bool
	}{
		{name: "LF accepted", body: "data: [DONE]\n\n"},
		{name: "CRLF rejected", body: "data: [DONE]\r\n\r\n", wantError: true},
		{name: "empty rejected", wantError: true},
		{name: "delimiter rejected", body: "data: [DONE]\n", wantError: true},
		{name: "unknown attributes rejected", body: "data: [DONE]\n\n", override: "*.sse !text !eol !whitespace\n", wantError: true},
		{name: "CRLF attribute drift rejected", body: "data: [DONE]\n\n", override: "*.sse text eol=crlf\n", wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			if _, err := fixtureGit(root, nil, "init", "--quiet"); err != nil {
				t.Fatal(err)
			}
			for name, data := range map[string][]byte{
				".gitattributes": rules, path: []byte(tc.body),
				"tests/fixtures/wire/new/.gitattributes": []byte(tc.override),
			} {
				if err := os.MkdirAll(filepath.Dir(filepath.Join(root, name)), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(root, name), data, 0600); err != nil {
					t.Fatal(err)
				}
			}
			err := checkNewFixtureRoundTrip(root, path, t.TempDir())
			if (err != nil) != tc.wantError {
				t.Fatalf("round trip error = %v, wantError = %v", err, tc.wantError)
			}
			if _, err := fixtureGit(root, nil, "ls-tree", "HEAD", "--", path); err == nil {
				t.Fatal("invalid HEAD must be an error, not a missing-path result")
			}
		})
	}
}

func TestUnixSmokeUsesDedicatedUtilitiesAndCleanChildren(t *testing.T) {
	raw, err := os.ReadFile("../../scripts/smoke/package-smoke.sh")
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	for _, want := range []string{
		`STRIPPED="${ROUTER_SMOKE_PATH:-$WORK/tools}"`,
		`for tool in sh curl python3 cat; do`,
		`ln -s "$source" "$STRIPPED/$tool"`,
		`command -v bun >/dev/null 2>&1 || command -v node >/dev/null 2>&1 || command -v go >/dev/null 2>&1`,
		`/usr/bin/script -q -e -c 'exec ./router-tui' "$WORK/tui.log"`,
		`env -i PATH="$STRIPPED" HOME="$WORK/home" sh -c '`,
		`ROUTER_CONTROL_TOKEN="$(cat "$1")"`,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("Unix smoke missing isolation/quotation contract: %s", want)
		}
	}
}
