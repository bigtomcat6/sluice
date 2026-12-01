package supervisor

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sluice/internal/platform"
)

func TestManagerLogPrivateBoundedAndCodesOnly(t *testing.T) {
	root := t.TempDir()
	if err := os.Chmod(root, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "logs", platform.ManagerLogName)
	if err := platform.EnsurePrivateDir(filepath.Dir(path)); err != nil {
		t.Fatal(err)
	}
	large := bytes.Repeat([]byte("x"), int(managerLogLimit))
	if err := platform.WritePrivateFile(path, large); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{".1", ".2"} {
		if err := platform.WritePrivateFile(path+name, []byte("old"+name)); err != nil {
			t.Fatal(err)
		}
	}
	log := newManagerLog(path)
	defer log.Close()
	log.code("core_force_sent")
	log.code("/Users/example/secret/path")
	raw, err := platform.ReadPrivateFile(path, managerLogLimit)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "secret") || !strings.Contains(string(raw), "core_force_sent") {
		t.Fatalf("manager log content = %q", raw)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("manager log mode = %v, %v", info, err)
	}
	for _, name := range []string{".1", ".2", ".3"} {
		if _, err := platform.ReadPrivateFile(path+name, managerLogLimit); err != nil {
			t.Fatalf("retained %s: %v", name, err)
		}
	}
}
