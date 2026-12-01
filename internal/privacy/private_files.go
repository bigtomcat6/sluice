package privacy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unicode/utf8"

	"sluice/internal/jsonstrict"
	"sluice/internal/platform"
)

const (
	privateSettingsName = "privacy.json"
	privateKeyName      = "privacy.key"
	privateRepairName   = "privacy.repair"

	privateSettingsStage = ".privacy.json.staged"
	privateKeyStage      = ".privacy.key.staged"
	privateRepairStage   = ".privacy.repair.staged"
	privateTempPattern   = ".privacy-*.staged"

	repairKindSettings = "settings"
	repairKindKey      = "key"
	maxRepairFileBytes = 1024
)

type repairMarker struct {
	Version   int       `json:"version"`
	Kind      string    `json:"kind"`
	CreatedAt time.Time `json:"created_at"`
}

type repositoryFS struct {
	createTemp func(root *os.Root, name string) (*os.File, error)
	write      func(*os.File, []byte) (int, error)
	syncFile   func(*os.File) error
	rename     func(*os.Root, string, string) error
	remove     func(*os.Root, string) error
	syncDir    func(*os.Root) error
	// syncAncestor confirms one existing directory between stateDir and the
	// explicit durable anchor. It is separate from syncDir so callers and tests
	// can distinguish the bounded ancestor chain from data/marker publication.
	syncAncestor func(*os.Root) error
	// beforeCreateDir is a deterministic test seam invoked after an anchored
	// component was checked as missing and immediately before its anchored
	// creation. Production leaves it nil.
	beforeCreateDir func(string)
}

func defaultRepositoryFS() *repositoryFS {
	return &repositoryFS{
		createTemp:   createPrivateTempAtRoot,
		write:        func(f *os.File, data []byte) (int, error) { return f.Write(data) },
		syncFile:     func(f *os.File) error { return f.Sync() },
		rename:       func(root *os.Root, oldName, newName string) error { return root.Rename(oldName, newName) },
		remove:       func(root *os.Root, name string) error { return root.Remove(name) },
		syncDir:      syncRootDirectory,
		syncAncestor: syncRootDirectory,
	}
}

func mergeRepositoryFS(in *repositoryFS) *repositoryFS {
	out := defaultRepositoryFS()
	if in == nil {
		return out
	}
	if in.createTemp != nil {
		out.createTemp = in.createTemp
	}
	if in.write != nil {
		out.write = in.write
	}
	if in.syncFile != nil {
		out.syncFile = in.syncFile
	}
	if in.rename != nil {
		out.rename = in.rename
	}
	if in.remove != nil {
		out.remove = in.remove
	}
	if in.syncDir != nil {
		out.syncDir = in.syncDir
	}
	if in.syncAncestor != nil {
		out.syncAncestor = in.syncAncestor
	}
	if in.beforeCreateDir != nil {
		out.beforeCreateDir = in.beforeCreateDir
	}
	return out
}

// createPrivateTempAtRoot creates with the final private mode on Unix. Windows
// cannot express its owner/DACL policy with chmod, so it uses the platform's
// existing native creation primitive against the pinned root's verified name.
func createPrivateTempAtRoot(root *os.Root, name string) (*os.File, error) {
	if runtime.GOOS == "windows" {
		// Windows needs the platform's native owner/DACL at creation. Publish
		// the secure temporary file under the fixed, root-relative staging name
		// used by crash recovery, then reopen it beneath the pinned root.
		f, err := platform.CreatePrivateTemp(root.Name(), privateTempPattern)
		if err != nil {
			return nil, err
		}
		temp := filepath.Base(f.Name())
		if err := f.Close(); err != nil {
			_ = root.Remove(temp)
			return nil, err
		}
		if err := root.Rename(temp, name); err != nil {
			_ = root.Remove(temp)
			return nil, err
		}
		reopened, err := root.OpenFile(name, os.O_RDWR, 0)
		if err != nil {
			_ = root.Remove(name)
			return nil, err
		}
		return reopened, nil
	}
	f, err := root.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, err
	}
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		root.Remove(name)
		return nil, err
	}
	return f, nil
}

// verifyPinnedRoot proves that the still-open root refers to the same private
// directory currently at stateDir. A replacement path cannot redirect later
// operations because every create, rename, remove and sync uses the root handle.
func verifyPinnedRoot(root *os.Root, stateDir string) error {
	if root == nil {
		return unavailableError()
	}
	rootInfo, err := root.Stat(".")
	if err != nil || !rootInfo.IsDir() {
		return unavailableError()
	}
	pathInfo, err := os.Lstat(stateDir)
	if err != nil || pathInfo.Mode()&os.ModeSymlink != 0 || !pathInfo.IsDir() ||
		!os.SameFile(rootInfo, pathInfo) {
		return unavailableError()
	}
	if err := platform.VerifyPrivateDir(stateDir); err != nil {
		return unavailableError()
	}
	rootAfter, err := root.Stat(".")
	pathAfter, pathErr := os.Lstat(stateDir)
	if err != nil || pathErr != nil || !os.SameFile(rootInfo, rootAfter) ||
		!os.SameFile(rootAfter, pathAfter) || pathAfter.Mode()&os.ModeSymlink != 0 {
		return unavailableError()
	}
	return nil
}

func lstatAtRoot(root *os.Root, name string) (os.FileInfo, error) {
	if root == nil {
		return nil, unavailableError()
	}
	return root.Lstat(name)
}

func pathExistsAtRoot(root *os.Root, name string) (bool, error) {
	_, err := root.Lstat(name)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, err
}

// verifyPrivateRelativeFile validates the object by both its pinned relative
// name and the platform's OS-aware private-file primitive. The two identities
// must remain the same before and after the check.
func verifyPrivateRelativeFile(root *os.Root, name string) (os.FileInfo, error) {
	before, err := root.Lstat(name)
	if err != nil || before.Mode()&os.ModeSymlink != 0 || !before.Mode().IsRegular() {
		return nil, unavailableError()
	}
	absolute := filepath.Join(root.Name(), name)
	pathInfo, err := os.Lstat(absolute)
	if err != nil || !os.SameFile(before, pathInfo) || pathInfo.Mode()&os.ModeSymlink != 0 {
		return nil, unavailableError()
	}
	if err := platform.VerifyPrivateFile(absolute); err != nil {
		return nil, unavailableError()
	}
	after, err := root.Lstat(name)
	pathAfter, pathErr := os.Lstat(absolute)
	if err != nil || pathErr != nil || after.Mode()&os.ModeSymlink != 0 || !after.Mode().IsRegular() ||
		!os.SameFile(before, after) || !os.SameFile(after, pathAfter) ||
		pathAfter.Mode()&os.ModeSymlink != 0 {
		return nil, unavailableError()
	}
	return before, nil
}

func rootPathStillPinned(root *os.Root) bool {
	rootInfo, err := root.Stat(".")
	if err != nil {
		return false
	}
	pathInfo, err := os.Lstat(root.Name())
	return err == nil && pathInfo.Mode()&os.ModeSymlink == 0 && os.SameFile(rootInfo, pathInfo)
}

func readPrivateRelative(root *os.Root, name string, maxBytes int64) ([]byte, error) {
	if !rootPathStillPinned(root) {
		return nil, unavailableError()
	}
	before, err := verifyPrivateRelativeFile(root, name)
	if err != nil {
		return nil, err
	}
	absolute := filepath.Join(root.Name(), name)
	raw, err := platform.ReadPrivateFile(absolute, maxBytes)
	if err != nil {
		return nil, unavailableError()
	}
	after, err := root.Lstat(name)
	absoluteAfter, absoluteErr := os.Lstat(absolute)
	if err != nil || absoluteErr != nil || after.Mode()&os.ModeSymlink != 0 ||
		!after.Mode().IsRegular() || absoluteAfter.Mode()&os.ModeSymlink != 0 ||
		!os.SameFile(before, after) || !os.SameFile(after, absoluteAfter) ||
		!rootPathStillPinned(root) {
		return nil, unavailableError()
	}
	return raw, nil
}

func removePrivateRelative(root *os.Root, fs *repositoryFS, name string) error {
	info, err := root.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || info.Mode()&os.ModeSymlink != 0 || info.IsDir() {
		return unavailableError()
	}
	if err := fs.remove(root, name); err != nil {
		return unavailableError()
	}
	return nil
}

func stagingResidueNames(root *os.Root) ([]string, error) {
	dir, err := root.Open(".")
	if err != nil {
		return nil, unavailableError()
	}
	entries, err := dir.ReadDir(-1)
	closeErr := dir.Close()
	if err != nil || closeErr != nil {
		return nil, unavailableError()
	}
	var names []string
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".privacy-") && strings.HasSuffix(name, ".staged") {
			names = append(names, name)
		}
	}
	return names, nil
}

func cleanupStagingFiles(root *os.Root, fs *repositoryFS) error {
	for _, name := range []string{privateSettingsStage, privateKeyStage, privateRepairStage} {
		if err := removePrivateRelative(root, fs, name); err != nil {
			return err
		}
	}
	residue, err := stagingResidueNames(root)
	if err != nil {
		return err
	}
	for _, name := range residue {
		if err := removePrivateRelative(root, fs, name); err != nil {
			return err
		}
	}
	return nil
}

type stagedFile struct {
	name string
	info os.FileInfo
}

// verifyStagedIdentity proves the staging pathname still names the exact object
// whose descriptor was written, is a private regular file, and is reachable
// through the pinned root.
func verifyStagedIdentity(root *os.Root, staged stagedFile) error {
	current, err := verifyPrivateRelativeFile(root, staged.name)
	if err != nil || !os.SameFile(staged.info, current) {
		return unavailableError()
	}
	return nil
}

// writeStaged writes and verifies one private staging file. The caller owns the
// returned relative name until it is renamed or removed.
func writeStaged(root *os.Root, fs *repositoryFS, requestedName string, data []byte) (stagedFile, error) {
	f, err := fs.createTemp(root, requestedName)
	if err != nil {
		return stagedFile{}, unavailableError()
	}
	stage := filepath.Base(f.Name())
	cleanup := true
	defer func() {
		if cleanup {
			f.Close()
			_ = fs.remove(root, stage)
		}
	}()
	opened, err := f.Stat()
	if err != nil || opened.Mode()&os.ModeSymlink != 0 || !opened.Mode().IsRegular() {
		return stagedFile{}, unavailableError()
	}
	entry, err := root.Lstat(stage)
	if err != nil || entry.Mode()&os.ModeSymlink != 0 || !entry.Mode().IsRegular() ||
		!os.SameFile(opened, entry) {
		return stagedFile{}, unavailableError()
	}
	if current, err := verifyPrivateRelativeFile(root, stage); err != nil || !os.SameFile(opened, current) {
		return stagedFile{}, unavailableError()
	}

	remaining := data
	for len(remaining) > 0 {
		n, writeErr := fs.write(f, remaining)
		if writeErr != nil {
			return stagedFile{}, unavailableError()
		}
		if n <= 0 || n > len(remaining) {
			return stagedFile{}, unavailableError()
		}
		remaining = remaining[n:]
	}
	if err := fs.syncFile(f); err != nil {
		return stagedFile{}, unavailableError()
	}
	if err := f.Close(); err != nil {
		return stagedFile{}, unavailableError()
	}
	cleanup = false
	current, err := verifyPrivateRelativeFile(root, stage)
	if err != nil || !os.SameFile(opened, current) || current.Size() != int64(len(data)) {
		_ = fs.remove(root, stage)
		return stagedFile{}, unavailableError()
	}
	return stagedFile{name: stage, info: current}, nil
}

func writeRepairMarker(root *os.Root, fs *repositoryFS, stateDir, kind string, now time.Time) error {
	return writeRepairMarkerAt(root, fs, stateDir, privateRepairName, privateRepairStage, kind, now)
}

func writeRepairMarkerAt(root *os.Root, fs *repositoryFS, stateDir, target, stageName, kind string, now time.Time) error {
	if kind != repairKindSettings && kind != repairKindKey {
		return unavailableError()
	}
	raw, err := json.Marshal(repairMarker{
		Version:   1,
		Kind:      kind,
		CreatedAt: now.UTC(),
	})
	if err != nil {
		return unavailableError()
	}
	if err := removePrivateRelative(root, fs, stageName); err != nil {
		return err
	}
	staged, err := writeStaged(root, fs, stageName, raw)
	if err != nil {
		return err
	}
	if err := verifyPinnedRoot(root, stateDir); err != nil {
		_ = fs.remove(root, staged.name)
		return err
	}
	if err := verifyStagedIdentity(root, staged); err != nil {
		_ = fs.remove(root, staged.name)
		return err
	}
	if err := fs.rename(root, staged.name, target); err != nil {
		_ = fs.remove(root, staged.name)
		return unavailableError()
	}
	if err := fs.syncDir(root); err != nil {
		return unavailableError()
	}
	return nil
}

func readRepairMarker(root *os.Root) (repairMarker, bool, error) {
	exists, err := pathExistsAtRoot(root, privateRepairName)
	if err != nil {
		return repairMarker{}, false, unavailableError()
	}
	if !exists {
		return repairMarker{}, false, nil
	}
	raw, err := readPrivateRelative(root, privateRepairName, maxRepairFileBytes)
	if err != nil {
		// An unreadable or unsafe residual marker is still a key-repair fault:
		// keep admission closed but let the explicit repair path replace it.
		return repairMarker{Version: 1, Kind: repairKindKey}, true, nil
	}
	marker, err := parseRepairMarker(raw)
	if err != nil {
		return repairMarker{Version: 1, Kind: repairKindKey}, true, nil
	}
	return marker, true, nil
}

func parseRepairMarker(raw []byte) (repairMarker, error) {
	if !utf8.Valid(raw) || len(raw) > maxRepairFileBytes {
		return repairMarker{}, unavailableError()
	}
	if err := jsonstrict.CheckNoDuplicateKeys(raw); err != nil {
		return repairMarker{}, unavailableError()
	}
	obj, err := jsonObject(raw)
	if err != nil || len(obj) != 3 {
		return repairMarker{}, unavailableError()
	}
	for _, name := range []string{"version", "kind", "created_at"} {
		if _, ok := obj[name]; !ok {
			return repairMarker{}, unavailableError()
		}
	}
	for name := range obj {
		if name != "version" && name != "kind" && name != "created_at" {
			return repairMarker{}, unavailableError()
		}
	}
	var version int
	if err := json.Unmarshal(obj["version"], &version); err != nil || version != 1 {
		return repairMarker{}, unavailableError()
	}
	kind, err := jsonString(obj["kind"])
	if err != nil || (kind != repairKindSettings && kind != repairKindKey) {
		return repairMarker{}, unavailableError()
	}
	created, err := jsonString(obj["created_at"])
	if err != nil {
		return repairMarker{}, unavailableError()
	}
	at, err := time.Parse(time.RFC3339Nano, created)
	if err != nil {
		return repairMarker{}, unavailableError()
	}
	return repairMarker{Version: version, Kind: kind, CreatedAt: at}, nil
}

func verifyRepairMarker(root *os.Root, kind string) error {
	raw, err := readPrivateRelative(root, privateRepairName, maxRepairFileBytes)
	if err != nil {
		return unavailableError()
	}
	marker, err := parseRepairMarker(raw)
	if err != nil || marker.Kind != kind {
		return unavailableError()
	}
	return nil
}

// finishRepairMarker is the post-commit cleanup. There is exactly one bounded
// marker and no compensating evidence or rearm write: reaching this function
// means the data commit point was already published. A failure here is a
// cleanup warning, never a save failure.
func finishRepairMarker(root *os.Root, fs *repositoryFS) error {
	if err := removePrivateRelative(root, fs, privateRepairName); err != nil {
		return err
	}
	if err := fs.syncDir(root); err != nil {
		return unavailableError()
	}
	return nil
}

// confirmFileContent re-reads a published private file and requires the exact
// expected bytes, so identity, mode and content all still match after rename.
func confirmFileContent(root *os.Root, name string, expected []byte, maxBytes int64) error {
	raw, err := readPrivateRelative(root, name, maxBytes)
	if err != nil || !bytes.Equal(raw, expected) {
		return unavailableError()
	}
	return nil
}

// confirmRetainedKey confirms the settings-only transaction's retained key by
// identity, content and an actual descriptor fsync before any final data rename.
func confirmRetainedKey(root *os.Root, fs *repositoryFS, expected []byte) error {
	before, err := verifyPrivateRelativeFile(root, privateKeyName)
	if err != nil {
		return err
	}
	f, err := root.OpenFile(privateKeyName, os.O_RDWR, 0)
	if err != nil {
		return unavailableError()
	}
	opened, statErr := f.Stat()
	if statErr != nil || !opened.Mode().IsRegular() || !os.SameFile(before, opened) {
		_ = f.Close()
		return unavailableError()
	}
	raw, err := io.ReadAll(io.LimitReader(f, int64(len(expected))+1))
	if err != nil || !bytes.Equal(raw, expected) {
		_ = f.Close()
		return unavailableError()
	}
	if err := fs.syncFile(f); err != nil {
		_ = f.Close()
		return unavailableError()
	}
	if err := f.Close(); err != nil {
		return unavailableError()
	}
	after, err := verifyPrivateRelativeFile(root, privateKeyName)
	if err != nil || !os.SameFile(before, after) {
		return unavailableError()
	}
	return nil
}

// installPair drives one key-repair attempt up to the data commit point. It
// rewrites and confirms the single kind marker on every attempt, renames both
// data files only after that confirmation, verifies the final identities and
// content, and leaves the marker in place. Marker cleanup belongs to the
// post-commit caller; a pre-C failure must retain the marker.
func installPair(ctx context.Context, root *os.Root, fs *repositoryFS, stateDir string, settingsRaw, key []byte, now time.Time) error {
	if err := cleanupStagingFiles(root, fs); err != nil {
		return err
	}
	keyStage, err := writeStaged(root, fs, privateKeyStage, key)
	if err != nil {
		return err
	}
	settingsStage, err := writeStaged(root, fs, privateSettingsStage, settingsRaw)
	if err != nil {
		_ = fs.remove(root, keyStage.name)
		return err
	}
	cleanup := func() {
		_ = fs.remove(root, settingsStage.name)
		_ = fs.remove(root, keyStage.name)
	}
	if err := ctx.Err(); err != nil {
		cleanup()
		return &Error{Code: CodeCanceled}
	}
	if err := writeRepairMarker(root, fs, stateDir, repairKindKey, now); err != nil {
		cleanup()
		return err
	}
	if err := verifyRepairMarker(root, repairKindKey); err != nil {
		cleanup()
		return err
	}
	if err := verifyPinnedRoot(root, stateDir); err != nil {
		cleanup()
		return err
	}
	if err := fs.syncDir(root); err != nil {
		cleanup()
		return unavailableError()
	}
	if err := verifyStagedIdentity(root, keyStage); err != nil {
		cleanup()
		return err
	}
	if err := verifyStagedIdentity(root, settingsStage); err != nil {
		cleanup()
		return err
	}
	if err := ctx.Err(); err != nil {
		cleanup()
		return &Error{Code: CodeCanceled}
	}
	if err := fs.rename(root, keyStage.name, privateKeyName); err != nil {
		cleanup()
		return unavailableError()
	}
	// Cancellation after any visible data rename is still pre-C. The marker
	// stays in place so a restart cannot accept a partial pair; the caller
	// aborts and retains the old live revision.
	if err := ctx.Err(); err != nil {
		return &Error{Code: CodeCanceled}
	}
	if err := fs.rename(root, settingsStage.name, privateSettingsName); err != nil {
		// The key has been replaced already; the durable marker is the only safe
		// state and must remain for pre-C recovery.
		_ = fs.remove(root, settingsStage.name)
		return unavailableError()
	}
	if err := ctx.Err(); err != nil {
		return &Error{Code: CodeCanceled}
	}
	if err := confirmFileContent(root, privateKeyName, key, maxKeyFileBytes); err != nil {
		return err
	}
	if err := confirmFileContent(root, privateSettingsName, settingsRaw, maxSettingsFileBytes); err != nil {
		return err
	}
	if err := fs.syncDir(root); err != nil {
		return unavailableError()
	}
	if err := ctx.Err(); err != nil {
		return &Error{Code: CodeCanceled}
	}
	return nil
}

// installSingleSettings drives one settings-only attempt up to the data commit
// point. It confirms the retained key by identity, content and descriptor fsync
// before renaming, and leaves the marker in place for post-commit cleanup.
func installSingleSettings(ctx context.Context, root *os.Root, fs *repositoryFS, stateDir string, settingsRaw, retainedKey []byte, now time.Time) error {
	if err := removePrivateRelative(root, fs, privateSettingsStage); err != nil {
		return err
	}
	staged, err := writeStaged(root, fs, privateSettingsStage, settingsRaw)
	if err != nil {
		return err
	}
	cleanup := func() { _ = fs.remove(root, staged.name) }
	if err := ctx.Err(); err != nil {
		cleanup()
		return &Error{Code: CodeCanceled}
	}
	if err := writeRepairMarker(root, fs, stateDir, repairKindSettings, now); err != nil {
		cleanup()
		return err
	}
	if err := verifyRepairMarker(root, repairKindSettings); err != nil {
		cleanup()
		return err
	}
	if err := verifyPinnedRoot(root, stateDir); err != nil {
		cleanup()
		return err
	}
	if err := fs.syncDir(root); err != nil {
		cleanup()
		return unavailableError()
	}
	if err := verifyStagedIdentity(root, staged); err != nil {
		cleanup()
		return err
	}
	if err := confirmRetainedKey(root, fs, retainedKey); err != nil {
		cleanup()
		return err
	}
	if err := ctx.Err(); err != nil {
		cleanup()
		return &Error{Code: CodeCanceled}
	}
	if err := fs.rename(root, staged.name, privateSettingsName); err != nil {
		cleanup()
		return unavailableError()
	}
	// Cancellation after the visible data rename is still pre-C. Keep the
	// marker and let the caller abort into the old revision + unavailable state.
	if err := ctx.Err(); err != nil {
		return &Error{Code: CodeCanceled}
	}
	if err := confirmFileContent(root, privateSettingsName, settingsRaw, maxSettingsFileBytes); err != nil {
		return err
	}
	if err := fs.syncDir(root); err != nil {
		return unavailableError()
	}
	if err := ctx.Err(); err != nil {
		return &Error{Code: CodeCanceled}
	}
	return nil
}

// openDurableAncestor takes an independent pinned handle to the caller's
// explicit durable anchor. The caller may close its own handle as soon as Open
// returns; the repository keeps this one. The opened object is compared with
// the caller's handle and its current pathname so a replacement is rejected.
func openDurableAncestor(in *os.Root) (*os.Root, error) {
	if in == nil {
		return nil, unavailableError()
	}
	before, err := in.Stat(".")
	if err != nil || !before.IsDir() {
		return nil, unavailableError()
	}
	name := in.Name()
	if !filepath.IsAbs(name) {
		return nil, unavailableError()
	}
	pathInfo, err := os.Lstat(name)
	if err != nil || pathInfo.Mode()&os.ModeSymlink != 0 || !pathInfo.IsDir() ||
		!os.SameFile(before, pathInfo) {
		return nil, unavailableError()
	}
	dup, err := os.OpenRoot(name)
	if err != nil {
		return nil, unavailableError()
	}
	dupInfo, err := dup.Stat(".")
	if err != nil || !os.SameFile(before, dupInfo) {
		_ = dup.Close()
		return nil, unavailableError()
	}
	return dup, nil
}

// relativeToAncestor returns the cleaned stateDir path relative to the explicit
// durable anchor. Both paths must be absolute, and the result may never escape
// the anchor.
func relativeToAncestor(ancestor *os.Root, stateDir string) (string, error) {
	if ancestor == nil {
		return "", unavailableError()
	}
	anchorName := ancestor.Name()
	if !filepath.IsAbs(anchorName) || !filepath.IsAbs(stateDir) {
		return "", unavailableError()
	}
	rel, err := filepath.Rel(anchorName, stateDir)
	if err != nil || filepath.IsAbs(rel) || rel == ".." ||
		strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", unavailableError()
	}
	return filepath.Clean(rel), nil
}

// verifyNoSymlinkComponents rejects an existing symlink or non-directory on the
// path from the anchor to stateDir. Missing suffixes are left to the caller's
// private directory creation; they are created below the anchor.
func verifyNoSymlinkComponents(ancestor *os.Root, rel string) error {
	if rel == "." {
		return nil
	}
	prefix := ""
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		if part == "" || part == "." {
			continue
		}
		prefix = filepath.Join(prefix, part)
		info, err := ancestor.Lstat(prefix)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return unavailableError()
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return unavailableError()
		}
	}
	return nil
}

// provisionPrivatePath creates every missing component of rel relative to the
// pinned durable anchor. Existing components must be real directories. Each
// new component is created with the platform's private owner/mode/DACL policy
// through anchored operations, so a parent replaced after the caller's earlier
// check cannot redirect creation outside the anchor.
func provisionPrivatePath(anchor *os.Root, rel string, beforeCreate func(string)) error {
	if anchor == nil {
		return unavailableError()
	}
	if rel == "." {
		return nil
	}
	prefix := ""
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		if part == "" || part == "." {
			continue
		}
		prefix = filepath.Join(prefix, part)
		info, err := anchor.Lstat(prefix)
		switch {
		case err == nil:
			if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
				return unavailableError()
			}
			continue
		case !errors.Is(err, os.ErrNotExist):
			return unavailableError()
		}
		if beforeCreate != nil {
			beforeCreate(prefix)
		}
		if err := platform.CreatePrivateDirAt(anchor, prefix); err != nil {
			if errors.Is(err, os.ErrExist) {
				info, lerr := anchor.Lstat(prefix)
				if lerr != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
					return unavailableError()
				}
				continue
			}
			return unavailableError()
		}
	}
	return nil
}

// validateDurableAncestor proves the pinned state root is the same directory
// reached through the caller's explicit durable anchor, on the same volume and
// without a symlink component. It never inspects or flushes above the anchor.
func validateDurableAncestor(root, ancestor *os.Root, stateDir string) (string, error) {
	if root == nil {
		return "", unavailableError()
	}
	rel, err := relativeToAncestor(ancestor, stateDir)
	if err != nil {
		return "", err
	}
	if err := verifyNoSymlinkComponents(ancestor, rel); err != nil {
		return "", err
	}
	via, err := ancestor.OpenRoot(rel)
	if err != nil {
		return "", unavailableError()
	}
	defer via.Close()
	rootInfo, err := root.Stat(".")
	if err != nil {
		return "", unavailableError()
	}
	viaInfo, err := via.Stat(".")
	if err != nil || !os.SameFile(rootInfo, viaInfo) {
		return "", unavailableError()
	}
	same, err := sameVolume(ancestor, root)
	if err != nil || !same {
		return "", unavailableError()
	}
	return rel, nil
}

// confirmDurableAncestor confirms every directory entry from stateDir up to and
// including the explicit anchor, in deepest-first order. The anchor's own
// parent and any system ancestor above it are never opened or flushed.
func confirmDurableAncestor(root, ancestor *os.Root, stateDir string, fs *repositoryFS) error {
	rel, err := validateDurableAncestor(root, ancestor, stateDir)
	if err != nil {
		return err
	}
	if fs == nil || fs.syncAncestor == nil {
		return unavailableError()
	}
	if rel == "." {
		if err := fs.syncAncestor(ancestor); err != nil {
			return unavailableError()
		}
		return nil
	}
	parts := strings.Split(rel, string(filepath.Separator))
	for i := len(parts); i >= 0; i-- {
		var level *os.Root
		closeLevel := false
		switch {
		case i == len(parts):
			level = root
		case i == 0:
			level = ancestor
		default:
			level, err = ancestor.OpenRoot(filepath.Join(parts[:i]...))
			if err != nil {
				return unavailableError()
			}
			closeLevel = true
		}
		syncErr := fs.syncAncestor(level)
		if closeLevel {
			_ = level.Close()
		}
		if syncErr != nil {
			return unavailableError()
		}
	}
	return nil
}

func privacyStateExists(root *os.Root) (bool, error) {
	for _, name := range []string{
		privateSettingsName, privateKeyName, privateRepairName,
		privateSettingsStage, privateKeyStage, privateRepairStage, "privacy",
	} {
		exists, err := pathExistsAtRoot(root, name)
		if err != nil {
			return false, unavailableError()
		}
		if exists {
			return true, nil
		}
	}
	residue, err := stagingResidueNames(root)
	if err != nil {
		return false, err
	}
	return len(residue) > 0, nil
}
