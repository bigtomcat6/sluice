package privacy

import (
	"context"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"sluice/internal/platform"
)

func privacyFileMode(t *testing.T, path string) os.FileMode {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat private fixture: %v", err)
	}
	return info.Mode().Perm()
}

func TestPrivacyPrivatePathIdentity(t *testing.T) {
	t.Run("unicode and space path permissions", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "测试 state with spaces")
		repo := mustOpenPrivacy(t, dir)
		if got := repo.Inspect(); !got.Available {
			t.Fatalf("unicode path unavailable: %+v", got)
		}
		if runtime.GOOS != "windows" {
			if got := privacyFileMode(t, dir); got != 0o700 {
				t.Fatalf("state directory mode = %#o, want 0700", got)
			}
			if got := privacyFileMode(t, filepath.Join(dir, privateSettingsName)); got != 0o600 {
				t.Fatalf("settings mode = %#o, want 0600", got)
			}
			if got := privacyFileMode(t, filepath.Join(dir, privateKeyName)); got != 0o600 {
				t.Fatalf("key mode = %#o, want 0600", got)
			}
		}
		got := updateWithSettings(t, repo, repo.Inspect().Revision, func(s *Settings) {
			s.Enabled = true
			s.Words = []string{"hello"}
		})
		if !got.Available {
			t.Fatal("update on unicode path failed")
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("read state directory: %v", err)
		}
		for _, entry := range entries {
			if strings.Contains(entry.Name(), ".staged") {
				t.Fatalf("atomic staging residue remained: %s", entry.Name())
			}
			if entry.Name() == privateRepairName {
				t.Fatal("successful update left a repair transaction marker")
			}
		}
	})

	t.Run("symlinked state path is rejected", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("creating symlinks is not part of the Windows test profile")
		}
		root := t.TempDir()
		realDir := filepath.Join(root, "real state")
		if err := os.Mkdir(realDir, 0o700); err != nil {
			t.Fatal("create real state fixture")
		}
		link := filepath.Join(root, "linked state")
		if err := os.Symlink(realDir, link); err != nil {
			t.Fatal("create state symlink fixture")
		}
		repo := mustOpenPrivacy(t, link)
		got := repo.Inspect()
		if got.Available || got.ErrorCode != CodeConfigurationUnavailable {
			t.Fatalf("symlinked state accepted: %+v", got)
		}
		if _, err := os.Stat(filepath.Join(realDir, privateSettingsName)); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("symlinked state was written through")
		}
	})

	t.Run("symlinked settings file is rejected", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("creating symlinks is not part of the Windows test profile")
		}
		root := t.TempDir()
		dir := filepath.Join(root, "state")
		repo := mustOpenPrivacy(t, dir)
		raw, err := os.ReadFile(filepath.Join(dir, privateSettingsName))
		if err != nil {
			t.Fatal("read settings fixture")
		}
		settingsPath := filepath.Join(dir, privateSettingsName)
		if err := os.Remove(settingsPath); err != nil {
			t.Fatal("remove settings fixture")
		}
		decoy := filepath.Join(root, "decoy.json")
		if err := platform.WritePrivateFile(decoy, raw); err != nil {
			t.Fatal("write private decoy fixture")
		}
		if err := os.Symlink(decoy, settingsPath); err != nil {
			t.Fatal("create settings symlink fixture")
		}
		repo = mustOpenPrivacy(t, dir)
		if got := repo.Inspect(); got.Available || got.ErrorCode != CodeConfigurationUnavailable {
			t.Fatalf("symlinked settings accepted: %+v", got)
		}
		unchanged, err := os.ReadFile(decoy)
		if err != nil || string(unchanged) != string(raw) {
			t.Fatal("privacy opened through a settings symlink")
		}
	})

	t.Run("insecure directory and file modes are unavailable", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Windows uses owner/DACL checks covered by platform tests")
		}
		dir := filepath.Join(t.TempDir(), "state")
		repo := mustOpenPrivacy(t, dir)
		revision := repo.Inspect().Revision
		if err := os.Chmod(dir, 0o755); err != nil {
			t.Fatal("make directory insecure")
		}
		repo = mustOpenPrivacy(t, dir)
		if got := repo.Inspect(); got.Available {
			t.Fatal("insecure directory became available")
		}
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatal("restore directory mode")
		}
		repo = mustOpenPrivacy(t, dir)
		if got := repo.Inspect(); !got.Available || got.Revision != revision {
			t.Fatal("restoring directory mode did not restore availability")
		}
		settingsPath := filepath.Join(dir, privateSettingsName)
		if err := os.Chmod(settingsPath, 0o644); err != nil {
			t.Fatal("make settings insecure")
		}
		repo = mustOpenPrivacy(t, dir)
		if got := repo.Inspect(); got.Available {
			t.Fatal("insecure settings file became available")
		}
		if err := os.Chmod(settingsPath, 0o600); err != nil {
			t.Fatal("restore settings mode")
		}
		repo = mustOpenPrivacy(t, dir)
		if got := repo.Inspect(); !got.Available {
			t.Fatal("restoring settings mode did not restore availability")
		}
	})

	t.Run("parent replacement is rejected without publishing", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("renaming an open state directory is not portable to this Windows test profile")
		}
		root := t.TempDir()
		dir := filepath.Join(root, "state")
		repo := mustOpenPrivacy(t, dir)
		before := repo.Inspect()
		moved := filepath.Join(root, "state-moved")
		if err := os.Rename(dir, moved); err != nil {
			t.Fatal("move pinned state directory")
		}
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal("create replacement state directory")
		}
		s := before.Settings
		s.Enabled = true
		got, err := repo.Update(context.Background(), UpdateRequest{BaseRevision: before.Revision, Settings: s})
		if err == nil || StatusCode(err) != http.StatusServiceUnavailable {
			t.Fatalf("parent replacement: err = %v, want 503", err)
		}
		if got.Revision != before.Revision || got.Available {
			t.Fatal("parent replacement changed the published snapshot")
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("read replacement state directory: %v", err)
		}
		if len(entries) != 0 {
			t.Fatalf("parent replacement received %d new entries", len(entries))
		}
		if _, err := os.Stat(filepath.Join(moved, privateSettingsName)); err != nil {
			t.Fatal("pinned directory lost its original settings")
		}
	})

	t.Run("parent swap between check and anchored provisioning writes nothing outside", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("creating symlinks is not part of the Windows test profile")
		}
		anchorDir := t.TempDir()
		outside := t.TempDir()
		if err := os.Chmod(outside, 0o755); err != nil {
			t.Fatal("make outside directory distinguishable")
		}
		outsideBefore, err := os.Stat(outside)
		if err != nil {
			t.Fatal("stat outside directory")
		}
		parent := filepath.Join(anchorDir, "parent")
		if err := os.Mkdir(parent, 0o700); err != nil {
			t.Fatal("create valid parent fixture")
		}
		anchor, err := os.OpenRoot(anchorDir)
		if err != nil {
			t.Fatal("open anchor fixture")
		}
		defer anchor.Close()
		dir := filepath.Join(parent, "state")
		swapped := false
		repo, err := OpenRepository(dir, RepositoryOptions{
			DurableAncestor: anchor,
			fs: &repositoryFS{beforeCreateDir: func(string) {
				if swapped {
					return
				}
				swapped = true
				if renameErr := os.Rename(parent, parent+"-moved"); renameErr != nil {
					t.Fatalf("move checked parent: %v", renameErr)
				}
				if linkErr := os.Symlink(outside, parent); linkErr != nil {
					t.Fatalf("replace checked parent with symlink: %v", linkErr)
				}
			}},
		})
		if err != nil || repo == nil {
			t.Fatalf("parent swap: repo=%v err=%v", repo, err)
		}
		t.Cleanup(repo.closeHandles)
		if got := repo.Inspect(); got.Available || got.ErrorCode != CodeConfigurationUnavailable {
			t.Fatalf("parent swap was accepted: %+v", got)
		}
		if !swapped {
			t.Fatal("test did not reach the pre-create checkpoint")
		}
		entries, err := os.ReadDir(outside)
		if err != nil {
			t.Fatalf("read outside directory: %v", err)
		}
		if len(entries) != 0 {
			t.Fatalf("anchored provisioning created %d entries outside the anchor", len(entries))
		}
		outsideAfter, err := os.Stat(outside)
		if err != nil {
			t.Fatal("stat outside directory after provisioning")
		}
		if outsideAfter.Mode().Perm() != outsideBefore.Mode().Perm() {
			t.Fatalf("outside directory mode changed from %#o to %#o",
				outsideBefore.Mode().Perm(), outsideAfter.Mode().Perm())
		}
		if _, err := os.Stat(filepath.Join(parent+"-moved", "state")); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("provisioning wrote into the replaced parent")
		}
	})

	t.Run("durable ancestor chain is confirmed below the anchor only", func(t *testing.T) {
		root := t.TempDir()
		anchor, err := os.OpenRoot(root)
		if err != nil {
			t.Fatal("open anchor fixture")
		}
		defer anchor.Close()
		dir := filepath.Join(root, "a", "b", "state")
		defaultFS := defaultRepositoryFS()
		type syncedLevel struct {
			name string
			info fs.FileInfo
		}
		var synced []syncedLevel
		repo, err := OpenRepository(dir, RepositoryOptions{
			DurableAncestor: anchor,
			fs: &repositoryFS{syncAncestor: func(level *os.Root) error {
				info, err := level.Stat(".")
				if err != nil {
					return err
				}
				synced = append(synced, syncedLevel{name: level.Name(), info: info})
				return defaultFS.syncAncestor(level)
			}},
		})
		if err != nil || repo == nil {
			t.Fatalf("open with ancestor chain: repo=%v err=%v", repo, err)
		}
		if got := repo.Inspect(); !got.Available {
			t.Fatalf("fresh anchored repository unavailable: %+v", got)
		}
		if runtime.GOOS != "windows" {
			for _, path := range []string{filepath.Join(root, "a"), filepath.Join(root, "a", "b"), dir} {
				if mode := privacyFileMode(t, path); mode != 0o700 {
					t.Fatalf("anchored-created directory %q mode = %#o, want 0700", path, mode)
				}
			}
		}
		if len(synced) == 0 {
			t.Fatal("durable ancestor chain was never confirmed")
		}
		// syncAncestor receives pinned *os.Root handles, not paths. Root.Name is
		// only the name presented to OpenRoot, so a nested level opened through
		// the anchor reports an anchor-relative name even though its handle is
		// confined. Confirm the actual directory identities, deepest first,
		// instead of resolving those names again.
		want := []string{dir, filepath.Join(root, "a", "b"), filepath.Join(root, "a"), root}
		if len(synced) != len(want) {
			t.Fatalf("confirmed %d levels, want %d", len(synced), len(want))
		}
		for i, path := range want {
			info, err := os.Stat(path)
			if err != nil {
				t.Fatalf("stat expected confirmed directory %q: %v", path, err)
			}
			if !os.SameFile(synced[i].info, info) {
				t.Fatalf("confirmed level %d = %q, want directory %q", i, synced[i].name, path)
			}
		}
	})

	t.Run("synthetic secrets stay out of errors and non-settings files", func(t *testing.T) {
		const sentinel = "PRIVACY_FILE_SENTINEL_2f8c"
		dir := filepath.Join(t.TempDir(), "state")
		repo := mustOpenPrivacy(t, dir)
		s := repo.Inspect().Settings
		s.Words = []string{sentinel}
		s.Allow = []string{sentinel}
		s.Rules = []Rule{{Kind: "GW_KEY", Prefix: sentinel}}
		if _, err := repo.Update(context.Background(), UpdateRequest{BaseRevision: repo.Inspect().Revision, Settings: s}); err != nil {
			t.Fatalf("update configured sentinel: %v", err)
		}
		bad := repo.Inspect().Settings
		bad.Actions = map[string]string{"API_KEY": sentinel}
		_, err := repo.Update(context.Background(), UpdateRequest{BaseRevision: repo.Inspect().Revision, Settings: bad})
		if err == nil {
			t.Fatal("invalid sentinel action accepted")
		}
		if strings.Contains(err.Error(), sentinel) || strings.Contains((&Error{Code: CodeConfigurationUnavailable}).Error(), sentinel) {
			t.Fatal("privacy error leaked synthetic secret material")
		}
		if strings.Contains(repo.Inspect().String(), sentinel) {
			t.Fatal("snapshot formatting leaked synthetic secret material")
		}
		err = filepath.WalkDir(dir, func(path string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if entry.IsDir() || path == filepath.Join(dir, privateSettingsName) {
				return nil
			}
			raw, readErr := os.ReadFile(path)
			if readErr != nil {
				return readErr
			}
			if strings.Contains(string(raw), sentinel) {
				t.Fatalf("synthetic secret appeared outside the settings file: %s", entry.Name())
			}
			return nil
		})
		if err != nil {
			t.Fatalf("scan private state: %v", err)
		}
	})
}
