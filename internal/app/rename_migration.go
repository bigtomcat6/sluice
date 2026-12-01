package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"sluice/internal/platform"
)

const (
	migrationPollInterval = 100 * time.Millisecond
	maxInstanceBytes      = 16384
	maxManagerStateBytes  = 256 << 10
	maxGUISettingsBytes   = 64 << 10
	maxManifestBytes      = 256 << 10
)

type migrationPair struct {
	name  string
	old   string
	new   string
	isLog bool
}

type migrationPairState struct {
	migrationPair
	oldExists        bool
	newExists        bool
	source, from, to *platform.PinnedDir
}

type migrationPathPair struct {
	old string
	new string
}

// migrateLegacyDefaultPaths is the one production entry point. Root-creating
// CLI commands reach it through cliDeps after their own argument validation and
// before any code that could create a new default directory. Read-only commands
// do not call it.
func migrateLegacyDefaultPaths(ctx context.Context) error {
	legacyLayout, currentLayout, guiSettings, err := migrationDefaultLayouts()
	if err != nil {
		return err
	}
	return migrateLegacyLayouts(ctx, legacyLayout, currentLayout, guiSettings)
}

// migrationDefaultLayouts derives the one legacy/current layout pair and the
// GUI settings path. Migration and its read-only preflight must classify the
// same paths, so both callers share this derivation.
func migrationDefaultLayouts() (platform.AppLayout, platform.AppLayout, string, error) {
	current, err := platform.DefaultPaths()
	if err != nil {
		return platform.AppLayout{}, platform.AppLayout{}, "", err
	}
	legacy, err := platform.LegacyDefaultPaths()
	if err != nil {
		return platform.AppLayout{}, platform.AppLayout{}, "", err
	}
	guiSettings, err := platform.DefaultGUISettingsPath()
	if err != nil {
		return platform.AppLayout{}, platform.AppLayout{}, "", err
	}
	currentLayout := platform.LayoutFor(current)
	if currentLayout.LogRoot, err = platform.DefaultLogsRoot(); err != nil {
		return platform.AppLayout{}, platform.AppLayout{}, "", err
	}
	legacyLayout := platform.LayoutFor(legacy)
	if legacyLayout.LogRoot, err = platform.LegacyDefaultLogsRoot(); err != nil {
		return platform.AppLayout{}, platform.AppLayout{}, "", err
	}
	return legacyLayout, currentLayout, guiSettings, nil
}

func migrationFailure(code, format string, args ...any) error {
	return &platform.Error{Code: code, Detail: fmt.Sprintf(format, args...)}
}

func migrationRootPairs(legacy, current platform.AppLayout) []migrationPair {
	pairs := make([]migrationPair, 0, 3)
	seen := make(map[string]bool, 3)
	add := func(name, old, new string, isLog bool) {
		key := old + "\x00" + new
		if old == "" || new == "" || seen[key] {
			return
		}
		seen[key] = true
		pairs = append(pairs, migrationPair{name: name, old: old, new: new, isLog: isLog})
	}
	add("config", legacy.ConfigRoot, current.ConfigRoot, false)
	add("state", legacy.StateRoot, current.StateRoot, false)
	add("logs", legacy.LogRoot, current.LogRoot, true)
	return pairs
}

func migrateLegacyLayouts(ctx context.Context, legacyLayout, currentLayout platform.AppLayout, guiSettingsPath string) error {
	return migrateLegacyLayoutsOn(ctx, runtime.GOOS, legacyLayout, currentLayout, guiSettingsPath)
}

// migrateLegacyLayoutsOn is the platform-injectable form used by tests to
// exercise the Windows guard on any host.
func migrateLegacyLayoutsOn(ctx context.Context, goos string, legacyLayout, currentLayout platform.AppLayout, guiSettingsPath string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	pairs, err := inspectMigrationPairs(migrationRootPairs(legacyLayout, currentLayout))
	if err != nil {
		return err
	}

	anyLegacy, anyCurrent, anyLegacyLog := false, false, false
	anyLegacyData, anyCurrentData := false, false
	for _, pair := range pairs {
		if pair.oldExists && pair.newExists {
			return migrationFailure(platform.CodeMigrationConflict,
				"both the legacy and current %s directories exist; quit ModelRouter and resolve the conflict by hand; nothing was changed", pair.name)
		}
		anyLegacy = anyLegacy || pair.oldExists
		anyCurrent = anyCurrent || pair.newExists
		if pair.isLog {
			anyLegacyLog = anyLegacyLog || pair.oldExists
		} else {
			anyLegacyData = anyLegacyData || pair.oldExists
			anyCurrentData = anyCurrentData || pair.newExists
		}
	}
	if !anyLegacy && !anyCurrent {
		return nil
	}
	// Native NTFS safe-lock and atomic-directory-rename behavior has not been
	// proven, so Windows never performs a real directory migration. This guard
	// runs after the read-only four-state inspection and before any process is
	// stopped, lock is taken, current root is created or state is rewritten.
	if migrationBlockedOnPlatform(goos, anyLegacy) {
		return migrationFailure(platform.CodeMigrationFailed,
			"native Windows directory migration is not verified; the legacy directory was left untouched; nothing was changed")
	}
	// A legacy log root alone does not justify taking a lock in a current data
	// root that does not exist yet. Creating that root here would pre-create
	// the default baseline before a normal install. Leave the logs for a later
	// start that has a current data root to lock.
	if !anyLegacyData && !anyCurrentData {
		return nil
	}
	var migrationParent *platform.PinnedDir
	if goos == "linux" {
		parent := filepath.Dir(legacyLayout.StateRoot)
		if parent != filepath.Dir(currentLayout.StateRoot) {
			return migrationFailure(platform.CodeMigrationFailed, "migration state roots do not share a lock parent")
		}
		pin, ok, err := pinExistingDir(parent)
		if err != nil || !ok {
			return migrationFailure(platform.CodeMigrationFailed, "the migration lock parent is unsafe")
		}
		defer pin.Close()
		migrationParent = pin
		unlock, err := pin.LockMigration()
		if isLocked(err) {
			return migrationFailure(platform.CodeMigrationLocked, "another migration is in progress; retry after it exits")
		}
		if err != nil {
			return migrationFailure(platform.CodeMigrationFailed, "the migration lock could not be acquired")
		}
		defer unlock()
		// The read-only classification predates the lock. Never act on it
		// if another transaction moved a root while we were taking the lock.
		latest, err := inspectMigrationPairs(migrationRootPairs(legacyLayout, currentLayout))
		if err != nil {
			return err
		}
		for i := range pairs {
			if latest[i] != pairs[i] {
				return migrationFailure(platform.CodeMigrationFailed, "migration roots changed; retry with the current layout")
			}
		}
	}
	legacyTree, err := pinMigrationTree(legacyLayout)
	if err != nil {
		return err
	}
	defer legacyTree.close()
	currentTree, err := pinMigrationTree(currentLayout)
	if err != nil {
		return err
	}
	defer currentTree.close()
	defer func() {
		for _, pair := range pairs {
			_ = pair.source.Close()
			_ = pair.from.Close()
			_ = pair.to.Close()
		}
	}()
	for i := range pairs {
		if err := pairs[i].pinRename(); err != nil {
			return err
		}
		if pairs[i].old == legacyLayout.StateRoot {
			if !pairs[i].source.SameDir(legacyTree.root) || (migrationParent != nil && pairs[i].oldExists &&
				(!migrationParent.SameDir(pairs[i].from) || !migrationParent.SameDir(pairs[i].to))) {
				return migrationFailure(platform.CodeMigrationFailed, "the legacy data root changed during preflight")
			}
		}
	}
	gui, _, err := pinExistingDir(settingsParent(guiSettingsPath))
	if err != nil {
		return err
	}
	defer gui.Close()
	if gui != nil {
		if err := verifyPinnedOptionalFile(gui, filepath.Base(guiSettingsPath)); err != nil {
			return err
		}
	}
	checkLegacy := func() error {
		for _, pair := range pairs {
			if !pair.oldExists {
				continue
			}
			if err := pair.checkParents(); err != nil {
				return err
			}
			from, _, err := pinOptionalChildDir(pair.from, filepath.Base(pair.old))
			matches := pair.source.SameDir(from)
			_ = from.Close()
			if err != nil || !matches {
				return migrationFailure(platform.CodeMigrationFailed, "the legacy %s root changed after preflight", pair.name)
			}
			if _, err := pair.to.LstatAny(filepath.Base(pair.new)); !errors.Is(err, os.ErrNotExist) {
				return migrationFailure(platform.CodeMigrationConflict, "the current %s name changed after preflight; nothing was overwritten", pair.name)
			}
		}
		return legacyTree.check(legacyLayout)
	}
	if err := currentTree.check(currentLayout); err != nil {
		return err
	}
	if err := verifyMigrationStopProof(currentTree.state); err != nil {
		return err
	}

	locks := &migrationLocks{}
	defer func() { _ = locks.release() }()
	if anyLegacy {
		if err := checkLegacy(); err != nil {
			return err
		}
		if err := locks.acquireLegacy(ctx, legacyLayout, legacyTree, checkLegacy); err != nil {
			return err
		}
		if err := checkLegacy(); err != nil {
			return err
		}
		// Data roots move first. A log root is not data: an interrupted run can
		// leave the current data roots already in place with only the old log
		// root behind, and that log must not move until the current data roots
		// are locked.
		if err := renameLegacyPairs(dataMigrationPairs(pairs)); err != nil {
			return err
		}
	}

	// A previous invocation may have stopped the legacy Core and been
	// interrupted after renaming the state root, so a pending stop record can
	// now live under the current state directory. Its clean receipt must be
	// confirmed before this run moves any remaining data.
	correction := currentTree
	if legacyTree.root != nil {
		correction = legacyTree
	}
	if err := verifyMigrationStopProof(correction.state); err != nil {
		return err
	}

	// A data rename in this invocation creates current roots too, so the lock
	// pass is unconditional once any root exists. Never rewrite files or move
	// the old logs while another owner holds the current roots; the next idle
	// start can finish the remaining work.
	locked, err := locks.acquireTree(correction)
	if err != nil {
		return err
	}
	if locked {
		return nil
	}
	if err := correction.check(currentLayout); err != nil {
		return err
	}
	if anyLegacyLog {
		if err := renameLegacyPairs(logMigrationPairs(pairs)); err != nil {
			return err
		}
	}
	// Rewrite saved paths only once a data root is current. A log-only move does
	// not justify pointing GUI settings or instance metadata at data roots that
	// were never migrated.
	if anyLegacyData || anyCurrentData {
		if err := correction.correct(legacyLayout, currentLayout, gui, guiSettingsPath); err != nil {
			return err
		}
	}
	return locks.release()
}

func dataMigrationPairs(pairs []migrationPairState) []migrationPairState {
	data := make([]migrationPairState, 0, len(pairs))
	for _, pair := range pairs {
		if !pair.isLog {
			data = append(data, pair)
		}
	}
	return data
}

func logMigrationPairs(pairs []migrationPairState) []migrationPairState {
	logs := make([]migrationPairState, 0, 1)
	for _, pair := range pairs {
		if pair.isLog {
			logs = append(logs, pair)
		}
	}
	return logs
}

func inspectMigrationPairs(pairs []migrationPair) ([]migrationPairState, error) {
	states := make([]migrationPairState, 0, len(pairs))
	for _, pair := range pairs {
		oldExists, err := migrationRootExists(pair.old)
		if err != nil {
			return nil, migrationFailure(platform.CodeMigrationFailed, "legacy %s directory is unsafe: %v", pair.name, err)
		}
		newExists, err := migrationRootExists(pair.new)
		if err != nil {
			return nil, migrationFailure(platform.CodeMigrationFailed, "current %s directory is unsafe: %v", pair.name, err)
		}
		states = append(states, migrationPairState{migrationPair: pair, oldExists: oldExists, newExists: newExists})
	}
	return states, nil
}

func migrationRootExists(path string) (bool, error) {
	pin, exists, err := pinExistingDir(path)
	_ = pin.Close()
	return exists, err
}

func renameLegacyPairs(pairs []migrationPairState) error {
	for _, pair := range pairs {
		if !pair.oldExists {
			continue
		}
		if err := pair.checkParents(); err != nil {
			return err
		}
		if err := platform.RenamePinnedDirNoReplace(pair.from, filepath.Base(pair.old), pair.to, filepath.Base(pair.new), pair.source); err != nil {
			var perr *platform.Error
			if errors.As(err, &perr) && perr.Code == platform.CodeFileExists {
				return migrationFailure(platform.CodeMigrationConflict,
					"the legacy %s directory was replaced or the current directory appeared; nothing was overwritten", pair.name)
			}
			return migrationFailure(platform.CodeMigrationFailed, "the %s directory could not be renamed atomically", pair.name)
		}
	}
	for _, pair := range pairs {
		if !pair.oldExists {
			continue
		}
		oldExists, err := migrationRootExists(pair.old)
		if err != nil {
			return migrationFailure(platform.CodeMigrationFailed, "the renamed %s directory could not be verified", pair.name)
		}
		newExists, err := migrationRootExists(pair.new)
		if err != nil {
			return migrationFailure(platform.CodeMigrationFailed, "the renamed %s directory could not be verified", pair.name)
		}
		if oldExists || !newExists {
			return migrationFailure(platform.CodeMigrationFailed, "the %s directory rename did not complete cleanly", pair.name)
		}
	}
	return nil
}

func (pair *migrationPairState) pinRename() error {
	if !pair.oldExists {
		return nil
	}
	var err error
	pair.from, _, err = pinExistingDir(filepath.Dir(pair.old))
	if err != nil || pair.from == nil {
		return migrationFailure(platform.CodeMigrationFailed, "the legacy %s parent is unsafe", pair.name)
	}
	pair.to, _, err = pinExistingDir(filepath.Dir(pair.new))
	if err != nil || pair.to == nil {
		return migrationFailure(platform.CodeMigrationFailed, "the current %s parent is unsafe", pair.name)
	}
	pair.source, err = pair.from.OpenDir(filepath.Base(pair.old))
	if err != nil {
		return migrationFailure(platform.CodeMigrationFailed, "the legacy %s root is unsafe", pair.name)
	}
	return nil
}

func (pair migrationPairState) checkParents() error {
	from, _, err := pinExistingDir(filepath.Dir(pair.old))
	defer from.Close()
	if err != nil || !pair.from.SameDir(from) {
		return migrationFailure(platform.CodeMigrationFailed, "the legacy %s parent changed after preflight", pair.name)
	}
	to, _, err := pinExistingDir(filepath.Dir(pair.new))
	defer to.Close()
	if err != nil || !pair.to.SameDir(to) {
		return migrationFailure(platform.CodeMigrationFailed, "the current %s parent changed after preflight", pair.name)
	}
	return nil
}

type migrationLocks struct {
	manager     func() error
	user        func() error
	state       func() error
	managerHeld bool
	userHeld    bool
	stateHeld   bool
}

func (m *migrationLocks) release() error {
	var errs []error
	for _, release := range []func() error{m.state, m.user, m.manager} {
		if release != nil {
			errs = append(errs, release())
		}
	}
	m.manager, m.user, m.state = nil, nil, nil
	m.managerHeld, m.userHeld, m.stateHeld = false, false, false
	return errors.Join(errs...)
}

// acquireLegacy first fences the manager, then normally stops a running legacy
// Core and only then takes the remaining legacy-root locks. A held manager lock
// is never broken: the GUI-owned manager must be stopped by its owner.
func (m *migrationLocks) acquireLegacy(ctx context.Context, layout platform.AppLayout, tree *migrationTree, check func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if tree.runtime != nil {
		release, err := tree.runtime.LockMigrationRoot(platform.ManagerLockName)
		if isLocked(err) {
			return migrationFailure(platform.CodeMigrationLocked,
				"the legacy manager is still running; quit the GUI or stop the manager normally, then retry; nothing was changed")
		}
		if err != nil {
			return migrationFailure(platform.CodeMigrationFailed, "the legacy manager lock could not be acquired")
		}
		m.manager, m.managerHeld = release, true
	}

	coreHeld, err := tree.coreLocksHeld()
	if err != nil {
		return migrationFailure(platform.CodeMigrationFailed, "the legacy Core locks could not be inspected")
	}
	if coreHeld {
		// A live Core is stopped through its authenticated lifecycle surface and
		// must publish a clean maintenance receipt before any root is renamed.
		if err := stopLegacyCore(ctx, layout.StateDir, tree, check); err != nil {
			return err
		}
	} else {
		// The Core may already be gone because an earlier migration was
		// interrupted after committing the idle stop. The recorded operation's
		// clean receipt is still mandatory before this run touches the roots.
		if err := verifyMigrationStopProof(tree.state); err != nil {
			return err
		}
	}
	locked, err := m.acquireTree(tree)
	if locked {
		return migrationFailure(platform.CodeMigrationLocked, "the legacy Core is still running; nothing was changed")
	}
	return err
}

// acquireTree keeps the existing manager/user/state lock order. Busy is
// distinct from an I/O failure so current-only corrections can wait for idle.
func (m *migrationLocks) acquireTree(tree *migrationTree) (bool, error) {
	for _, lock := range []struct {
		pin     *platform.PinnedDir
		name    string
		held    *bool
		release *func() error
	}{
		{tree.runtime, platform.ManagerLockName, &m.managerHeld, &m.manager},
		{tree.user, platform.UserLockName, &m.userHeld, &m.user},
		{tree.state, platform.LockName, &m.stateHeld, &m.state},
	} {
		if lock.pin == nil || *lock.held {
			continue
		}
		release, err := lock.pin.LockMigrationRoot(lock.name)
		if isLocked(err) {
			return true, nil
		}
		if err != nil {
			return false, migrationFailure(platform.CodeMigrationFailed, "the migration could not lock %s", lock.name)
		}
		*lock.release, *lock.held = release, true
	}
	return false, nil
}

func isLocked(err error) bool {
	var perr *platform.Error
	return errors.As(err, &perr) && perr.Code == platform.CodeLocked
}

func (tree *migrationTree) coreLocksHeld() (bool, error) {
	probe := &migrationLocks{}
	held, err := probe.acquireTree(&migrationTree{user: tree.user, state: tree.state})
	return held, errors.Join(err, probe.release())
}

func validLegacyInstance(identity platform.Instance, stateDir string) bool {
	return identity.PID > 0 && identity.StartedAt > 0 && !identity.Test &&
		canonicalDataAddr(identity.ControlAddr) && canonicalDataAddr(identity.DataAddr) &&
		identity.StateDir != "" && filepath.Clean(identity.StateDir) == filepath.Clean(stateDir)
}

// migrationBlockedOnPlatform keeps native Windows migration disabled until
// NTFS safe locking and atomic directory renames have been proven there.
// Read-only classification and dual-root conflict reporting still run first.
func migrationBlockedOnPlatform(goos string, anyLegacy bool) bool {
	return goos == "windows" && anyLegacy
}

type migrationTree struct {
	root, state, user, runtime, versions *platform.PinnedDir
	manifests                            map[string]*platform.PinnedDir
}

func (tree *migrationTree) close() {
	for _, dir := range tree.manifests {
		_ = dir.Close()
	}
	for _, dir := range []*platform.PinnedDir{tree.versions, tree.runtime, tree.user, tree.state, tree.root} {
		if dir != tree.root {
			_ = dir.Close()
		}
	}
	_ = tree.root.Close()
}

func (tree *migrationTree) check(layout platform.AppLayout) error {
	now, err := pinMigrationTree(layout)
	if err != nil {
		return err
	}
	defer now.close()
	changed := migrationFailure(platform.CodeMigrationFailed, "a migration directory changed after preflight")
	if !tree.root.SameDir(now.root) || !tree.state.SameDir(now.state) || !tree.user.SameDir(now.user) ||
		!tree.runtime.SameDir(now.runtime) || !tree.versions.SameDir(now.versions) || len(tree.manifests) != len(now.manifests) {
		return changed
	}
	for name, dir := range tree.manifests {
		if !dir.SameDir(now.manifests[name]) {
			return changed
		}
	}
	return nil
}

func settingsParent(path string) string {
	if path == "" {
		return ""
	}
	return filepath.Dir(path)
}

func (tree *migrationTree) correct(legacy, current platform.AppLayout, gui *platform.PinnedDir, guiSettingsPath string) error {
	pairs := migrationPathPairs(legacy, current)
	now, _, err := pinExistingDir(settingsParent(guiSettingsPath))
	if err != nil {
		return err
	}
	defer now.Close()
	if !gui.SameDir(now) {
		return migrationFailure(platform.CodeMigrationFailed, "the GUI settings directory changed after preflight")
	}
	if gui != nil {
		if err := verifyPinnedOptionalFile(gui, filepath.Base(guiSettingsPath)); err != nil {
			return err
		}
	}
	if tree.user != nil {
		if err := rewritePinnedJSON(tree.user, platform.InstanceName, maxInstanceBytes, pairs); err != nil {
			return err
		}
	}
	if tree.runtime != nil {
		if err := rewritePinnedJSON(tree.runtime, platform.ManagerStateName, maxManagerStateBytes, pairs); err != nil {
			return err
		}
	}
	for _, dir := range tree.manifests {
		if err := rewritePinnedJSON(dir, platform.RuntimeManifestName, maxManifestBytes, pairs); err != nil {
			return err
		}
	}
	if gui != nil {
		if err := rewritePinnedJSON(gui, filepath.Base(guiSettingsPath), maxGUISettingsBytes, pairs); err != nil {
			return err
		}
	}
	return finalizeMigrationStopJournal(tree.state)
}

// Open from the volume root one component at a time. In particular, a
// missing child below a symlink is not mistaken for an absent directory.
func pinExistingDir(path string) (*platform.PinnedDir, bool, error) {
	if path == "" {
		return nil, false, nil
	}
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return nil, false, migrationFailure(platform.CodeMigrationFailed, "a migrated state directory is unsafe: %s", filepath.Base(path))
	}
	if parent := filepath.Dir(path); parent != path {
		pin, ok, err := pinExistingDir(parent)
		if err != nil || !ok {
			return nil, false, err
		}
		defer pin.Close()
		return pinOptionalChildDir(pin, filepath.Base(path))
	}
	pin, err := platform.PinDir(path)
	return pin, err == nil, err
}

// pinOptionalChildDir opens an existing child directory or reports its absence.
// A symlink or non-directory child is a migration failure.
func pinOptionalChildDir(parent *platform.PinnedDir, name string) (*platform.PinnedDir, bool, error) {
	info, err := parent.LstatAny(name)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, migrationFailure(platform.CodeMigrationFailed, "a migrated state directory is unsafe: %s", name)
	}
	if !info.IsDir() {
		return nil, false, migrationFailure(platform.CodeMigrationFailed, "a migrated state path is not a directory: %s", name)
	}
	child, err := parent.OpenDir(name)
	if err != nil {
		return nil, false, migrationFailure(platform.CodeMigrationFailed, "a migrated state directory is unsafe: %s", name)
	}
	return child, true, nil
}

func pinMigrationTree(layout platform.AppLayout) (tree *migrationTree, err error) {
	tree = &migrationTree{}
	defer func(pins *migrationTree) {
		if err != nil {
			pins.close()
		}
	}(tree)
	tree.root, _, err = pinExistingDir(layout.StateRoot)
	if err != nil || tree.root == nil {
		return tree, err
	}
	for _, child := range []struct {
		path  string
		dest  **platform.PinnedDir
		files []string
	}{
		{layout.StateDir, &tree.state, []string{platform.LockName, platform.SecretControlToken, migrationStopJournalName}},
		{layout.UserRoot, &tree.user, []string{platform.UserLockName, platform.InstanceName}},
		{layout.RuntimeRoot, &tree.runtime, []string{platform.ManagerLockName, platform.ManagerStateName}},
	} {
		*child.dest, err = pinMigrationDescendant(tree.root, layout.StateRoot, child.path)
		if err != nil {
			return nil, err
		}
		if *child.dest != nil {
			for _, name := range child.files {
				if err := verifyPinnedOptionalFile(*child.dest, name); err != nil {
					return nil, err
				}
			}
		}
	}
	if tree.state != nil {
		maintenance, _, err := pinOptionalChildDir(tree.state, maintenanceDirName)
		if err != nil {
			return nil, err
		}
		_ = maintenance.Close()
	}
	if tree.runtime == nil {
		return tree, nil
	}
	tree.versions, _, err = pinOptionalChildDir(tree.runtime, platform.VersionsDirName)
	if err != nil || tree.versions == nil {
		return tree, err
	}
	entries, err := tree.versions.ReadDir(".")
	if err != nil {
		return nil, migrationFailure(platform.CodeMigrationFailed, "the runtime versions directory could not be read")
	}
	tree.manifests = make(map[string]*platform.PinnedDir)
	for _, entry := range entries {
		if entry.Type()&os.ModeSymlink != 0 {
			return nil, migrationFailure(platform.CodeMigrationFailed, "a runtime version directory is a symlink")
		}
		if !entry.IsDir() {
			continue
		}
		child, ok, err := pinOptionalChildDir(tree.versions, entry.Name())
		if err != nil || !ok {
			return nil, migrationFailure(platform.CodeMigrationFailed, "a runtime version directory changed during preflight")
		}
		tree.manifests[entry.Name()] = child
		if err := verifyPinnedOptionalFile(child, platform.RuntimeManifestName); err != nil {
			return nil, err
		}
	}
	return tree, nil
}

func pinMigrationDescendant(root *platform.PinnedDir, base, path string) (*platform.PinnedDir, error) {
	if path == "" {
		return nil, nil
	}
	rel, err := filepath.Rel(base, path)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil, migrationFailure(platform.CodeMigrationFailed, "a migration path is outside the data root")
	}
	if rel == "." {
		return root, nil
	}
	parent := root
	for _, name := range strings.Split(rel, string(filepath.Separator)) {
		child, _, err := pinOptionalChildDir(parent, name)
		if parent != root {
			_ = parent.Close()
		}
		if err != nil || child == nil {
			return nil, err
		}
		parent = child
	}
	return parent, nil
}

func verifyPinnedOptionalFile(pin *platform.PinnedDir, name string) error {
	info, err := pin.LstatAny(name)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return migrationFailure(platform.CodeMigrationFailed, "a migrated state file is unsafe: %s", name)
	}
	if !info.Mode().IsRegular() {
		return migrationFailure(platform.CodeMigrationFailed, "a migrated state path is not a regular file: %s", name)
	}
	return nil
}

func migrationPathPairs(legacy, current platform.AppLayout) []migrationPathPair {
	pairs := make([]migrationPathPair, 0, 6)
	seen := make(map[string]bool, 6)
	add := func(old, new string) {
		if old == "" || new == "" || old == new || seen[old+"\x00"+new] {
			return
		}
		seen[old+"\x00"+new] = true
		pairs = append(pairs, migrationPathPair{old: filepath.Clean(old), new: filepath.Clean(new)})
	}
	add(legacy.ConfigRoot, current.ConfigRoot)
	add(legacy.StateRoot, current.StateRoot)
	add(legacy.StateDir, current.StateDir)
	add(legacy.UserRoot, current.UserRoot)
	add(legacy.RuntimeRoot, current.RuntimeRoot)
	add(legacy.LogRoot, current.LogRoot)
	return pairs
}

func rewritePinnedJSON(pin *platform.PinnedDir, name string, maxBytes int64, pairs []migrationPathPair) error {
	raw, err := pin.ReadFile(name, maxBytes)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		var perr *platform.Error
		if errors.As(err, &perr) && (perr.Code == platform.CodeUnsafePath || perr.Code == platform.CodeInsecurePermissions) {
			return migrationFailure(platform.CodeMigrationFailed, "a migrated state file is unsafe: %s", name)
		}
		return migrationFailure(platform.CodeMigrationFailed, "a migrated state file could not be read: %s", name)
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		if preserveErr := preserveUnusablePinned(pin, name); preserveErr != nil {
			return migrationFailure(platform.CodeMigrationFailed, "an unusable migrated state file could not be preserved: %s", name)
		}
		return nil
	}
	var extra any
	if err := decoder.Decode(&extra); err == nil || !errors.Is(err, io.EOF) {
		if preserveErr := preserveUnusablePinned(pin, name); preserveErr != nil {
			return migrationFailure(platform.CodeMigrationFailed, "an unusable migrated state file could not be preserved: %s", name)
		}
		return nil
	}
	if !rewriteMigrationJSON(&value, pairs) {
		return nil
	}
	updated, err := json.Marshal(value)
	if err != nil {
		return migrationFailure(platform.CodeMigrationFailed, "a migrated state file could not be encoded: %s", name)
	}
	if err := pin.ReplaceFile(name, updated); err != nil {
		return migrationFailure(platform.CodeMigrationFailed, "a migrated state file could not be replaced: %s", name)
	}
	return nil
}

func rewriteMigrationJSON(value *any, pairs []migrationPathPair) bool {
	changed := false
	var walk func(any) any
	walk = func(current any) any {
		switch typed := current.(type) {
		case string:
			if updated, ok := rewriteMigrationString(typed, pairs); ok {
				changed = true
				return updated
			}
			return typed
		case []any:
			for index := range typed {
				typed[index] = walk(typed[index])
			}
			return typed
		case map[string]any:
			for key, child := range typed {
				typed[key] = walk(child)
			}
			return typed
		default:
			return current
		}
	}
	*value = walk(*value)
	return changed
}

func rewriteMigrationString(value string, pairs []migrationPathPair) (string, bool) {
	if value == "" {
		return value, false
	}
	cleaned := filepath.Clean(value)
	for _, pair := range pairs {
		if migrationPathEqual(cleaned, pair.old) {
			return pair.new, true
		}
		prefix := pair.old + string(filepath.Separator)
		if remainder, ok := migrationPathRemainder(cleaned, prefix, runtime.GOOS == "windows"); ok {
			return filepath.Join(pair.new, remainder), true
		}
	}
	return value, false
}

func migrationPathEqual(a, b string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// migrationPathRemainder compares by length so a case-insensitive match keeps
// the original child spelling instead of trimming a differently cased prefix.
func migrationPathRemainder(value, prefix string, caseInsensitive bool) (string, bool) {
	if len(value) <= len(prefix) {
		return "", false
	}
	if caseInsensitive {
		if !strings.EqualFold(value[:len(prefix)], prefix) {
			return "", false
		}
	} else if value[:len(prefix)] != prefix {
		return "", false
	}
	return value[len(prefix):], true
}

func preserveUnusablePinned(pin *platform.PinnedDir, name string) error {
	base := name + ".legacy"
	target := base
	for index := 1; ; index++ {
		if _, err := pin.LstatAny(target); errors.Is(err, os.ErrNotExist) {
			break
		} else if err != nil {
			return err
		}
		target = fmt.Sprintf("%s.%d", base, index)
	}
	if err := pin.VerifyFile(name); err != nil {
		return err
	}
	return pin.Rename(name, target)
}
