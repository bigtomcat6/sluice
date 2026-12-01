package app

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"

	"sluice/internal/lifecycle"
	"sluice/internal/platform"
)

const (
	migrationPreflightSchemaVersion = 1
	migrationPreflightKind          = "migration_preflight"
	migrationPreflightNone          = "none"
	migrationPreflightMigrate       = "migrate"
)

// migrationPreflightReceipt is the bounded, path-free result of the shared
// read-only preflight. It never carries credentials, request data or directory
// names, so it is safe to hand to the native owner that validates it before it
// retires a legacy manager.
type migrationPreflightReceipt struct {
	SchemaVersion       int    `json:"schema_version"`
	Kind                string `json:"kind"`
	Action              string `json:"action"`
	LegacyRuntime       bool   `json:"legacy_runtime"`
	LegacyManagerLock   string `json:"legacy_manager_lock"`
	LegacyManagerSocket bool   `json:"legacy_manager_socket"`
	LegacyCoreRunning   bool   `json:"legacy_core_running"`
}

// migrationPreflight is the one production read-only preflight. It repeats the
// migration's classification, secure path pinning, conflict refusal,
// pending-stop receipt check and live Core identity/eligibility proof, but
// creates no directory, lock file, socket or telemetry, writes no stop record,
// and never posts a stop request or signals a process. The migration repeats
// all of these checks itself before it changes anything.
func migrationPreflight(ctx context.Context) (migrationPreflightReceipt, error) {
	legacy, current, guiSettings, err := migrationDefaultLayouts()
	if err != nil {
		return migrationPreflightReceipt{}, err
	}
	return migrationPreflightLayouts(ctx, runtime.GOOS, legacy, current, guiSettings)
}

// migrationPreflightLayouts is the platform-injectable form used by tests.
func migrationPreflightLayouts(ctx context.Context, goos string, legacyLayout, currentLayout platform.AppLayout, guiSettingsPath string) (migrationPreflightReceipt, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	receipt := migrationPreflightReceipt{
		SchemaVersion:     migrationPreflightSchemaVersion,
		Kind:              migrationPreflightKind,
		Action:            migrationPreflightNone,
		LegacyManagerLock: migrationLockAbsent,
	}
	pairs, err := inspectMigrationPairs(migrationRootPairs(legacyLayout, currentLayout))
	if err != nil {
		return migrationPreflightReceipt{}, err
	}
	anyLegacy, anyCurrent, anyLegacyData, anyCurrentData := false, false, false, false
	for _, pair := range pairs {
		if pair.oldExists && pair.newExists {
			return migrationPreflightReceipt{}, migrationFailure(platform.CodeMigrationConflict,
				"both the legacy and current %s directories exist; quit ModelRouter and resolve the conflict by hand; nothing was changed", pair.name)
		}
		anyLegacy = anyLegacy || pair.oldExists
		anyCurrent = anyCurrent || pair.newExists
		if !pair.isLog {
			anyLegacyData = anyLegacyData || pair.oldExists
			anyCurrentData = anyCurrentData || pair.newExists
		}
	}
	if !anyLegacy && !anyCurrent {
		return receipt, nil
	}
	// Mirror the migration guard: a legacy root that cannot be migrated must
	// never look ready for native retirement. Read-only classification and the
	// two-root conflict above still run first.
	if migrationBlockedOnPlatform(goos, anyLegacy) {
		return migrationPreflightReceipt{}, migrationFailure(platform.CodeMigrationFailed,
			"native Windows directory migration is not verified; the legacy directory was left untouched; nothing was changed")
	}
	// A legacy log root alone does not justify retiring a manager or moving
	// data; it moves only once a current data root exists to lock.
	if !anyLegacyData && !anyCurrentData {
		return receipt, nil
	}
	if !anyLegacyData {
		// A current-only correction retires nothing, but it must still start
		// from an intact tree and a proven interrupted stop.
		if err := verifyCurrentOnlyPreflight(currentLayout, guiSettingsPath); err != nil {
			return migrationPreflightReceipt{}, err
		}
		return receipt, nil
	}
	receipt.Action = migrationPreflightMigrate

	legacyTree, err := pinMigrationTree(legacyLayout)
	if err != nil {
		return migrationPreflightReceipt{}, err
	}
	defer legacyTree.close()
	currentTree, err := pinMigrationTree(currentLayout)
	if err != nil {
		return migrationPreflightReceipt{}, err
	}
	defer currentTree.close()
	gui, _, err := pinExistingDir(settingsParent(guiSettingsPath))
	if err != nil {
		return migrationPreflightReceipt{}, err
	}
	defer gui.Close()
	if err := verifyPinnedOptionalSettingsFile(gui, guiSettingsPath); err != nil {
		return migrationPreflightReceipt{}, err
	}
	// Re-pin every directory once, exactly as the migration does before it
	// takes a lock, so a tree that moved during inspection can never authorize
	// a retirement or a later rename.
	if currentTree.root != nil {
		if err := currentTree.check(currentLayout); err != nil {
			return migrationPreflightReceipt{}, err
		}
		if err := verifyMigrationStopProof(currentTree.state); err != nil {
			return migrationPreflightReceipt{}, err
		}
	}
	if err := legacyTree.check(legacyLayout); err != nil {
		return migrationPreflightReceipt{}, err
	}
	if err := verifyMigrationStopProof(legacyTree.state); err != nil {
		return migrationPreflightReceipt{}, err
	}
	if legacyTree.runtime != nil {
		receipt.LegacyRuntime = true
		// The real migration takes the manager lock through
		// LockMigrationRoot, which refuses an unsafe private directory. Repeat
		// that check read-only here so the native owner never retires a manager
		// for a layout the migration is already unable to lock.
		if err := legacyTree.runtime.VerifyMigrationLockRoot(platform.ManagerLockName); err != nil {
			return migrationPreflightReceipt{}, migrationFailure(platform.CodeMigrationFailed,
				"the legacy runtime directory is unsafe; nothing was changed")
		}
		lock, err := probeMigrationLock(legacyTree.runtime, filepath.Join(legacyLayout.RuntimeRoot, platform.ManagerLockName), platform.ManagerLockName)
		if err != nil {
			return migrationPreflightReceipt{}, err
		}
		receipt.LegacyManagerLock = lock
		socket, err := migrationManagerSocketPresent(legacyTree.runtime)
		if err != nil {
			return migrationPreflightReceipt{}, err
		}
		receipt.LegacyManagerSocket = socket
	}
	userHeld, stateHeld, err := probeLegacyCoreLocks(legacyLayout, legacyTree)
	if err != nil {
		return migrationPreflightReceipt{}, err
	}
	if !userHeld && !stateHeld {
		return receipt, nil
	}
	receipt.LegacyCoreRunning = true
	view, err := inspectLegacyCore(ctx, legacyLayout.StateDir, legacyTree)
	if err != nil {
		return migrationPreflightReceipt{}, err
	}
	// Mirror the Core's atomic stop-if-idle gate, including the fixed
	// continuous-idle policy. Zero counters alone do not prove the real stop
	// request would commit, so a recently busy Core must not authorise manager
	// retirement.
	if !legacyCoreIdleForStop(view) {
		return migrationPreflightReceipt{}, migrationFailure(platform.CodeMigrationInflight,
			"the legacy Core is not idle enough for a maintenance stop; retry after it has been idle for at least %d seconds; nothing was changed",
			lifecycle.MinimumIdleSeconds)
	}
	return receipt, nil
}

func verifyPinnedOptionalSettingsFile(pin *platform.PinnedDir, guiSettingsPath string) error {
	if pin == nil || guiSettingsPath == "" {
		return nil
	}
	return verifyPinnedOptionalFile(pin, filepath.Base(guiSettingsPath))
}

func verifyCurrentOnlyPreflight(currentLayout platform.AppLayout, guiSettingsPath string) error {
	tree, err := pinMigrationTree(currentLayout)
	if err != nil {
		return err
	}
	defer tree.close()
	gui, _, err := pinExistingDir(settingsParent(guiSettingsPath))
	if err != nil {
		return err
	}
	defer gui.Close()
	if err := verifyPinnedOptionalSettingsFile(gui, guiSettingsPath); err != nil {
		return err
	}
	if tree.root == nil {
		return nil
	}
	if err := tree.check(currentLayout); err != nil {
		return err
	}
	return verifyMigrationStopProof(tree.state)
}

// migrationManagerSocketPresent inspects the released manager endpoint without
// connecting to it. A symlink, non-socket or foreign-owned object is refused
// because neither retirement nor migration could prove what answers there.
func migrationManagerSocketPresent(runtime *platform.PinnedDir) (bool, error) {
	if runtime == nil {
		return false, nil
	}
	info, err := runtime.LstatAny(platform.ManagerSocketName)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, migrationFailure(platform.CodeMigrationIdentity,
			"the legacy manager socket is unsafe; nothing was changed")
	}
	if info.Mode()&os.ModeSocket == 0 || migrationOwner(info) != os.Getuid() {
		return false, migrationFailure(platform.CodeMigrationIdentity,
			"the legacy manager endpoint is not this user's socket; nothing was changed")
	}
	return true, nil
}

// probeLegacyCoreLocks probes the two Core-owned legacy locks without creating
// them or retaining either. A held lock means a Core may still exist even when
// the registration file is missing.
func probeLegacyCoreLocks(layout platform.AppLayout, tree *migrationTree) (user, state bool, err error) {
	if tree.user != nil {
		// The real migration takes the user lock through LockMigrationRoot,
		// which applies the same private-directory policy. Refuse it here,
		// before any retirement, instead of after the Core is stopped.
		if err := tree.user.VerifyMigrationLockRoot(platform.UserLockName); err != nil {
			return false, false, migrationFailure(platform.CodeMigrationFailed,
				"the legacy user directory is unsafe; nothing was changed")
		}
		lock, err := probeMigrationLock(tree.user, filepath.Join(layout.UserRoot, platform.UserLockName), platform.UserLockName)
		if err != nil {
			return false, false, err
		}
		user = lock == migrationLockHeld
	}
	if tree.state != nil {
		lock, err := probeMigrationLock(tree.state, filepath.Join(layout.StateDir, platform.LockName), platform.LockName)
		if err != nil {
			return false, false, err
		}
		state = lock == migrationLockHeld
	}
	return user, state, nil
}

// inspectLegacyCore binds the registered instance to its authenticated
// lifecycle projection and re-reads the registration to detect a change. It
// performs no write, lock or stop; the migration repeats the same proof before
// it commits a stop intent.
func inspectLegacyCore(ctx context.Context, stateDir string, tree *migrationTree) (lifecycle.CoreLifecycle, error) {
	if tree.user == nil || tree.state == nil {
		return lifecycle.CoreLifecycle{}, migrationFailure(platform.CodeMigrationIdentity,
			"the running legacy Core identity could not be verified; nothing was changed")
	}
	readInstance := func() (platform.Instance, error) {
		var instance platform.Instance
		raw, err := tree.user.ReadFile(platform.InstanceName, maxInstanceBytes)
		if err != nil {
			return instance, err
		}
		err = json.Unmarshal(raw, &instance)
		return instance, err
	}
	identity, err := readInstance()
	if err != nil || !validLegacyInstance(identity, stateDir) {
		return lifecycle.CoreLifecycle{}, migrationFailure(platform.CodeMigrationIdentity,
			"the running legacy Core identity could not be verified; nothing was changed")
	}
	token, err := tree.state.ReadSecret(platform.SecretControlToken)
	if err != nil {
		return lifecycle.CoreLifecycle{}, migrationFailure(platform.CodeMigrationIdentity,
			"the legacy control credential is unavailable; nothing was changed")
	}
	view, err := fetchLegacyLifecycle(ctx, identity.ControlAddr, string(token))
	if err != nil || !legacyLifecycleMatches(view, identity) {
		return lifecycle.CoreLifecycle{}, migrationFailure(platform.CodeMigrationIdentity,
			"the running legacy Core identity could not be verified; nothing was changed")
	}
	current, err := readInstance()
	if err != nil || current != identity {
		return lifecycle.CoreLifecycle{}, migrationFailure(platform.CodeMigrationIdentity,
			"the running legacy Core identity changed; nothing was stopped")
	}
	return view, nil
}
