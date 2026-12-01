//go:build !windows

package platform_test

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sluice/scripts/pkgbuild"
)

// Run the actual setup and control launch against a synthetic archive. This is
// a harness regression, NOT native package acceptance or a substitute for it.
func TestUnixSmokeIsolationAndRuntimeRejection(t *testing.T) {
	raw, err := os.ReadFile("../../scripts/smoke/package-smoke.sh")
	if err != nil {
		t.Fatal(err)
	}
	setup, _, ok := strings.Cut(string(raw), `echo "== version =="`)
	if !ok {
		t.Fatal("smoke setup boundary missing")
	}
	const launchStart = `env -i PATH="$STRIPPED" HOME="$WORK/home" sh -c '`
	_, control, ok := strings.Cut(string(raw), launchStart)
	if !ok {
		t.Fatal("clean control launch missing")
	}
	control, _, ok = strings.Cut(control, "CONTROL_EXIT=$?")
	if !ok {
		t.Fatal("control launch boundary missing")
	}
	control = launchStart + control
	root := filepath.Join(t.TempDir(), "archive 空间 with spaces")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	probe := []byte("#!/bin/sh\n" + `test -z "${OPENROUTER_API_KEY+x}${OPENCODE_GO_API_KEY+x}${PYTHONPATH+x}${PYTHONHOME+x}" || exit 31
test "$ROUTER_TUI_CONTROL_SELFTEST" = 1 || exit 32
test "$ROUTER_CONTROL_TOKEN" = synthetic-control || exit 33
test "$ROUTER_CONTROL_URL" = http://127.0.0.1:18788 || exit 34
echo CONTROL_ENV_OK >&2
`)
	var archive bytes.Buffer
	if err := pkgbuild.WriteTarGz(&archive, "package", []pkgbuild.Entry{
		{Name: "sluice", Mode: 0o755, Data: []byte("#!/bin/sh\nexit 0\n")},
		{Name: "router-tui", Mode: 0o755, Data: probe},
	}, time.Unix(0, 0)); err != nil {
		t.Fatal(err)
	}
	archivePath := filepath.Join(root, "synthetic.tar.gz")
	if err := os.WriteFile(archivePath, archive.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	run := func(extraEnv []string) ([]byte, error) {
		cmd := exec.Command("/bin/bash", "-c", setup+`
clean_python -c 'import os; assert set(os.listdir(os.environ["PATH"])) == {"sh", "curl", "python3", "cat"}; assert not any(k in os.environ for k in ("PYTHONPATH", "PYTHONHOME", "OPENROUTER_API_KEY", "OPENCODE_GO_API_KEY"))'
PRIVACY_STATE="$WORK/state"
mkdir "$PRIVACY_STATE"
printf synthetic-control > "$PRIVACY_STATE/control-token"
`+control+`
test ! -s "$WORK/tui-control.out"
grep -qx CONTROL_ENV_OK "$WORK/tui-control.err"
echo ISOLATION_OK
`, "smoke-test", archivePath, "synthetic")
		cmd.Env = append([]string{"PATH=/usr/bin:/bin", "HOME=" + root,
			"PYTHONPATH=/does-not-exist", "PYTHONHOME=/does-not-exist",
			"OPENROUTER_API_KEY=synthetic-poison", "OPENCODE_GO_API_KEY=synthetic-poison"}, extraEnv...)
		return cmd.CombinedOutput()
	}
	if out, err := run(nil); err != nil || !bytes.Contains(out, []byte("ISOLATION_OK")) {
		t.Fatalf("isolated tools/Python/control child failed: %v: %s", err, out)
	}
	for _, runtime := range []string{"bun", "node", "go"} {
		t.Run(runtime, func(t *testing.T) {
			tools := t.TempDir()
			for _, tool := range []string{"sh", "python3", runtime} {
				target := "/bin/sh"
				if tool == "python3" {
					target = "/usr/bin/python3"
				}
				if err := os.Symlink(target, filepath.Join(tools, tool)); err != nil {
					t.Fatal(err)
				}
			}
			out, err := run([]string{"ROUTER_SMOKE_PATH=" + tools})
			if err == nil || !bytes.Contains(out, []byte("a development runtime leaked into the stripped PATH")) {
				t.Fatalf("%s must fail closed before execution: %v: %s", runtime, err, out)
			}
		})
	}
}
