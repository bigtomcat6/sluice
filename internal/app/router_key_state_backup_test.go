package app

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"sluice/internal/credentials"
)

// TestServeReportsLegacyBackupsUnderGlobMetacharacterStatePath is the regression
// for a basename scan over the literal state directory. When the state path
// contains glob metacharacters such as '[', an embedded glob pattern cannot
// match the legacy backups that startup conversion deliberately leaves in
// place, so the one-time warning would be lost.
func TestServeReportsLegacyBackupsUnderGlobMetacharacterStatePath(t *testing.T) {
	configPath, stateDir := prepareTestRouterConfig(t, filepath.Join(t.TempDir(), "state[legacy]"))
	routerPath := writeKeysRouter(t, stateDir, credentials.RouterVersionInstances)
	routerBackupName := "router.json.v7-0123456789ab.bak"
	if err := os.WriteFile(filepath.Join(stateDir, routerBackupName), []byte("synthetic legacy router backup"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "accounts.json"), []byte(`{"version":1,"accounts":[],"retired":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	accountsBackupName := "accounts.json.v1.bak"
	if err := os.WriteFile(filepath.Join(stateDir, accountsBackupName), []byte("synthetic legacy accounts backup"), 0o600); err != nil {
		t.Fatal(err)
	}

	r, stderr := serveKeysRuntime(t, configPath, stateDir, func(string) error { return nil })
	if code := r.run(context.Background()); code != ExitUnavailable || !strings.Contains(stderr.String(), "sluice: the data listener could not be bound") {
		t.Fatalf("startup with unavailable listener = %d %q", code, stderr.String())
	}
	after, err := os.ReadFile(routerPath)
	if err != nil || !strings.Contains(string(after), `"key_protection"`) {
		t.Fatalf("startup did not convert the plaintext router: %v", err)
	}

	wantNames := []string{"accounts.json", accountsBackupName, routerBackupName}
	var reported [][]string
	for _, line := range strings.Split(stderr.String(), "\n") {
		if !strings.Contains(line, `"msg":"provider_key_backups_present"`) {
			continue
		}
		if strings.Contains(line, stateDir) {
			t.Fatal("backup notice exposed a full path")
		}
		var entry struct {
			Basenames []string `json:"basenames"`
		}
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("decode backup notice: %v", err)
		}
		reported = append(reported, entry.Basenames)
	}
	if len(reported) != 1 || !reflect.DeepEqual(reported[0], wantNames) {
		t.Fatalf("backup notices = %v, want one with %v", reported, wantNames)
	}
}
