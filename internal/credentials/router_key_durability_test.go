package credentials

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// migrateKeyFixture prepares a plaintext document for protect, or a committed
// protected document for unprotect. It returns the file bytes before the
// migration under test.
func migrateKeyFixture(t *testing.T, protect bool) (string, string, []byte) {
	t.Helper()
	dir := t.TempDir()
	path := writeKeyProtectionRouter(t, dir, keyProtectionTestDocument())
	if !protect {
		if err := MigrateRouterKeys(context.Background(), dir, true); err != nil {
			t.Fatalf("prepare protected router: %v", err)
		}
	}
	return dir, path, readTestFile(t, path)
}

func assertNoRouterKeyStage(t *testing.T, dir string) {
	t.Helper()
	if _, err := os.Lstat(filepath.Join(dir, routerKeyStageName)); !os.IsNotExist(err) {
		t.Fatalf("migration left the reserved staging file behind: %v", err)
	}
}

// migrateKeyConvertedFixture commits a document already in the conversion's
// target state, so the next run must take the already-converted retry path.
func migrateKeyConvertedFixture(t *testing.T, protect bool) (string, string, []byte) {
	t.Helper()
	dir, path, _ := migrateKeyFixture(t, protect)
	if err := MigrateRouterKeys(context.Background(), dir, protect); err != nil {
		t.Fatalf("prepare converted router: %v", err)
	}
	return dir, path, readTestFile(t, path)
}

func TestMigrateRouterKeysDoesNotUseAccountsDirectorySync(t *testing.T) {
	for _, protect := range []bool{true, false} {
		name := "protect"
		if !protect {
			name = "unprotect"
		}
		t.Run(name, func(t *testing.T) {
			dir, _, _ := migrateKeyFixture(t, protect)
			originalSync := syncAccountsDir
			// Model Windows rejecting a flush on the accounts writer's read-only handle.
			calls := 0
			syncAccountsDir = func(string) error {
				calls++
				return errors.New("synthetic read-only directory sync failure")
			}
			t.Cleanup(func() { syncAccountsDir = originalSync })

			if err := MigrateRouterKeys(context.Background(), dir, protect); err != nil {
				t.Fatal("conversion failed when the legacy accounts sync could not flush")
			}
			if err := MigrateRouterKeys(context.Background(), dir, protect); err != nil {
				t.Fatal("already-converted retry failed when the legacy accounts sync could not flush")
			}
			if calls != 0 {
				t.Fatal("credential migration called the legacy accounts sync")
			}
		})
	}
}

// TestMigrateRouterKeysSyncsReusedCredentialKeyBeforeSealing covers the real
// retry path after an interrupted protect: the key link exists, but its
// directory entry was never confirmed durable. Sealing must not proceed until
// the reused key is synced again, and a failed sync must leave router.json in
// plaintext for the next retry.
func TestMigrateRouterKeysSyncsReusedCredentialKeyBeforeSealing(t *testing.T) {
	dir := t.TempDir()
	path := writeKeyProtectionRouter(t, dir, keyProtectionTestDocument())
	key := bytes.Repeat([]byte{11}, credentialKeyBytes)
	writeCredentialKey(t, dir, key)
	before := readTestFile(t, path)
	originalSync := syncRouterKeyDir
	syncRouterKeyDir = func(string) error {
		return errors.New("synthetic reused-key directory sync failure")
	}
	t.Cleanup(func() { syncRouterKeyDir = originalSync })

	if err := MigrateRouterKeys(context.Background(), dir, true); err == nil {
		t.Fatal("protect sealed plaintext with an unconfirmed reused key")
	}
	if after := readTestFile(t, path); !bytes.Equal(after, before) {
		t.Fatal("failed reused-key sync still rewrote router.json")
	}
	if after := readTestFile(t, filepath.Join(dir, CredentialKeyFileName)); !bytes.Equal(after, key) {
		t.Fatal("failed reused-key sync replaced the credential key")
	}

	syncRouterKeyDir = originalSync
	if err := MigrateRouterKeys(context.Background(), dir, true); err != nil {
		t.Fatalf("retry after reused-key sync failure: %v", err)
	}
	if after := readTestFile(t, path); bytes.Equal(after, before) || !bytes.Contains(after, []byte(`"key_protection"`)) {
		t.Fatal("retry did not protect the document")
	}
	if after := readTestFile(t, filepath.Join(dir, CredentialKeyFileName)); !bytes.Equal(after, key) {
		t.Fatal("retry replaced the reused credential key")
	}
}

// TestMigrateRouterKeysAlreadyConvertedRetryRequiresSync proves the retry does
// not regain the old skip: an already-converted document still confirms the
// directory entry, and a failed sync is the fixed durability error rather than
// a second silent success.
func TestMigrateRouterKeysAlreadyConvertedRetryRequiresSync(t *testing.T) {
	for _, protect := range []bool{true, false} {
		name := "protect"
		if !protect {
			name = "unprotect"
		}
		t.Run(name, func(t *testing.T) {
			dir, path, committed := migrateKeyConvertedFixture(t, protect)
			originalSync := syncRouterKeyDir
			syncRouterKeyDir = func(string) error {
				return errors.New("synthetic directory sync failure")
			}
			t.Cleanup(func() { syncRouterKeyDir = originalSync })

			err := MigrateRouterKeys(context.Background(), dir, protect)
			if !errors.Is(err, errRouterKeyDurabilityUnconfirmed) {
				t.Fatal("already-converted retry did not return the fixed durability error")
			}
			if after := readTestFile(t, path); !bytes.Equal(after, committed) {
				t.Fatal("already-converted retry rewrote the committed document")
			}
			assertNoRouterKeyStage(t, dir)
		})
	}
}

// TestMigrateRouterKeysPostRenameSyncFailure covers both conversions: a
// directory fsync failure after the rename is never reported as success, the
// committed document is not rolled back, and the already-converted retry
// confirms durability by syncing the state directory without rewriting.
func TestMigrateRouterKeysPostRenameSyncFailure(t *testing.T) {
	for _, protect := range []bool{true, false} {
		name := "protect"
		if !protect {
			name = "unprotect"
		}
		t.Run(name, func(t *testing.T) {
			dir, path, before := migrateKeyFixture(t, protect)
			originalSync := syncRouterKeyDir
			syncRouterKeyDir = func(string) error {
				return errors.New("synthetic directory sync failure")
			}
			t.Cleanup(func() { syncRouterKeyDir = originalSync })

			err := MigrateRouterKeys(context.Background(), dir, protect)
			if !errors.Is(err, errRouterKeyDurabilityUnconfirmed) {
				t.Fatal("migration did not return the fixed unconfirmed-durability error")
			}
			if !strings.Contains(err.Error(), "rerun the same conversion") {
				t.Fatal("migration error lacks rerun guidance")
			}
			if strings.Contains(err.Error(), keyProtectionSyntheticKey) {
				t.Fatal("durability error exposed the provider key")
			}

			committed := readTestFile(t, path)
			if bytes.Equal(committed, before) {
				t.Fatal("post-rename failure rolled back or skipped the committed rename")
			}
			if protect {
				if !bytes.Contains(committed, []byte(`"key_protection"`)) ||
					bytes.Contains(committed, []byte(keyProtectionSyntheticKey)) {
					t.Fatal("committed protect result is not the protected document")
				}
			} else if bytes.Contains(committed, []byte(`"key_protection"`)) ||
				!bytes.Contains(committed, []byte(keyProtectionSyntheticKey)) {
				t.Fatal("committed unprotect result is not the plaintext document")
			}
			assertNoRouterKeyStage(t, dir)

			// A rerun of an already-converted document must sync the directory;
			// it must not rewrite the committed bytes or report success silently.
			syncs := 0
			syncRouterKeyDir = func(dir string) error {
				syncs++
				return originalSync(dir)
			}
			if err := MigrateRouterKeys(context.Background(), dir, protect); err != nil {
				t.Fatal("confirming retry failed")
			}
			if syncs != 1 {
				t.Fatalf("already-converted directory sync calls = %d, want 1", syncs)
			}
			if after := readTestFile(t, path); !bytes.Equal(after, committed) {
				t.Fatal("confirming retry rewrote the committed document")
			}
		})
	}
}

// TestMigrateRouterKeysTransientPostRenameSyncFailure proves the writer's
// warning is retried through the same owner: one transient failure recovers
// without a second conversion.
func TestMigrateRouterKeysTransientPostRenameSyncFailure(t *testing.T) {
	for _, protect := range []bool{true, false} {
		name := "protect"
		if !protect {
			name = "unprotect"
		}
		t.Run(name, func(t *testing.T) {
			dir, path, before := migrateKeyFixture(t, protect)
			originalSync := syncRouterKeyDir
			calls := 0
			syncRouterKeyDir = func(syncDir string) error {
				calls++
				if filepath.Clean(syncDir) != filepath.Clean(dir) {
					t.Fatal("migration did not sync the state directory")
				}
				if bytes.Equal(readTestFile(t, path), before) {
					t.Fatal("migration attempted to sync the document entry before the rename")
				}
				if calls == 1 {
					return errors.New("synthetic transient directory sync failure")
				}
				return originalSync(syncDir)
			}
			t.Cleanup(func() { syncRouterKeyDir = originalSync })

			if err := MigrateRouterKeys(context.Background(), dir, protect); err != nil {
				t.Fatal("transient post-rename sync failure was not recovered")
			}
			if calls != 2 {
				t.Fatalf("directory sync calls = %d, want the writer plus a confirming retry", calls)
			}
			committed := readTestFile(t, path)
			if bytes.Equal(committed, before) {
				t.Fatal("transient recovery did not commit the conversion")
			}
			if protect {
				if !bytes.Contains(committed, []byte(`"key_protection"`)) {
					t.Fatal("transient protect recovery did not produce a protected document")
				}
			} else if bytes.Contains(committed, []byte(`"key_protection"`)) {
				t.Fatal("transient unprotect recovery did not produce a plaintext document")
			}
			assertNoRouterKeyStage(t, dir)
		})
	}
}

// TestMigrateRouterKeysPreRenameFailureIsNotDurabilitySuccess fixes the other
// side of the boundary: before the rename there is no committed conversion, so
// the prior document stays in place and the failure is not the fixed
// post-rename durability error.
func TestMigrateRouterKeysPreRenameFailureIsNotDurabilitySuccess(t *testing.T) {
	for _, protect := range []bool{true, false} {
		name := "protect"
		if !protect {
			name = "unprotect"
		}
		t.Run(name, func(t *testing.T) {
			dir, path, before := migrateKeyFixture(t, protect)
			originalRename := accountsRename
			accountsRename = func(string, string) error {
				return errors.New("synthetic pre-rename failure")
			}
			t.Cleanup(func() { accountsRename = originalRename })
			originalSync := syncRouterKeyDir
			syncRouterKeyDir = func(string) error {
				t.Fatal("migration attempted to confirm a failed rename")
				return nil
			}
			t.Cleanup(func() { syncRouterKeyDir = originalSync })

			err := MigrateRouterKeys(context.Background(), dir, protect)
			if err == nil {
				t.Fatal("pre-rename failure reported success")
			}
			if errors.Is(err, errRouterKeyDurabilityUnconfirmed) {
				t.Fatal("pre-rename failure was reported as a committed conversion")
			}
			if after := readTestFile(t, path); !bytes.Equal(after, before) {
				t.Fatal("pre-rename failure changed router.json")
			}
			assertNoRouterKeyStage(t, dir)

			// Restore the real operations before retrying the conversion.
			accountsRename = originalRename
			syncRouterKeyDir = originalSync
			if err := MigrateRouterKeys(context.Background(), dir, protect); err != nil {
				t.Fatal("retry after pre-rename failure did not complete")
			}
			if protect {
				if after := readTestFile(t, path); !bytes.Contains(after, []byte(`"key_protection"`)) {
					t.Fatal("retry after pre-rename failure did not protect")
				}
			} else if after := readTestFile(t, path); bytes.Contains(after, []byte(`"key_protection"`)) {
				t.Fatal("retry after pre-rename failure did not unprotect")
			}
		})
	}
}
