package app

import (
	"errors"
	"fmt"
	"path/filepath"

	"sluice/internal/credentials"
	"sluice/internal/platform"
)

const keysUsage = `usage: sluice keys unprotect --confirm`

// runKeys is the explicit offline unprotect entry point. Protection itself is
// applied automatically by the next `sluice serve`; only decrypting a protected
// document remains an operator action. It takes the same state-directory lock
// as serve and migrate, refuses to rewrite router.json while an allocation
// publication journal is pending, and delegates every codec, staging and
// rollback detail to internal/credentials. It never prints a key, key digest,
// router value, arbitrary state path or migration error, and it never lists or
// deletes existing backups. A conversion failure is therefore described without
// claiming which document bytes are on disk: the rename may already have
// committed the new document before durability confirmation failed, and
// rerunning the same subcommand finishes or confirms it.
func (e cliEnv) runKeys(args []string) int {
	verb := ""
	switch {
	case len(args) == 2 && args[0] == "unprotect" && args[1] == "--confirm":
		verb = "unprotect"
	case len(args) == 0:
		fmt.Fprintln(e.stderr, keysUsage)
		return ExitInput
	case args[0] == "unprotect":
		fmt.Fprintln(e.stderr, "usage: sluice keys unprotect --confirm")
		return ExitInput
	default:
		fmt.Fprintln(e.stderr, "sluice: unknown keys command")
		fmt.Fprintln(e.stderr, keysUsage)
		return ExitInput
	}

	// Unprotect never migrates the default roots, but its user lock would create one.
	if code := e.refusePendingLegacyRoot(); code != ExitSuccess {
		return code
	}

	userRelease, err := acquireUserInstance(e.stderr)
	if err != nil {
		return ExitUnavailable
	}
	defer userRelease()

	_, stateDir, err := e.paths()
	if err != nil {
		return e.fail(ExitInput, "could not resolve the state path")
	}
	release, err := platform.AcquireLock(stateDir)
	if err != nil {
		var perr *platform.Error
		if errors.As(err, &perr) && perr.Code == platform.CodeLocked {
			fmt.Fprintf(e.stderr, "sluice: %s: another router instance holds the state directory lock\n", platform.CodeLocked)
			return ExitUnavailable
		}
		return e.fail(ExitUnavailable, "the state directory is unavailable; stop the Core and retry")
	}
	defer release()

	// A prepared allocation publication describes different router.json bytes.
	// It must be settled by a normal Core startup before this command may
	// rewrite the document; resolving it here would mutate the store. This
	// read-only check runs before any cleanup or write.
	if err := requireSettledAllocationPublication(e.ctx, stateDir); err != nil {
		if errors.Is(err, errAllocationPublicationPending) {
			return e.fail(ExitUnavailable, "allocation publication is pending; start the current Core to recover it, stop the Core, then rerun sluice keys "+verb)
		}
		return e.fail(ExitUnavailable, "allocation publication state could not be verified; no changes were made")
	}

	// Remove any staged key-migration copy left by an interrupted run before
	// validating or rewriting the document.
	cleanupStage := e.deps.routerKeyStageCleanup
	if cleanupStage == nil {
		cleanupStage = credentials.CleanupRouterKeyStage
	}
	if err := cleanupStage(stateDir); err != nil {
		return e.fail(ExitUnavailable, "encrypted key staging could not be cleaned up; no changes were made")
	}

	readRouter := e.deps.readRouterSnapshot
	if readRouter == nil {
		readRouter = credentials.ReadRouterSnapshot
	}
	routerPath := filepath.Join(stateDir, "router.json")
	document, present, err := readPresentRouterDocument(routerPath, readRouter)
	if err != nil {
		return e.fail(ExitInput, "encrypted key state is incomplete or invalid; no changes were made")
	}
	if !present {
		return e.fail(ExitInput, "router configuration is missing; run sluice init")
	}
	if document.Version != credentials.RouterVersionCurrent && document.Version != credentials.RouterVersionInstances {
		return e.fail(ExitInput, "sluice keys require router document version 6 or 7; run sluice serve to upgrade it")
	}

	migrate := e.deps.routerKeyMigration
	if migrate == nil {
		migrate = credentials.MigrateRouterKeys
	}
	if err := migrate(e.ctx, stateDir, false); err != nil {
		// The migration's rename may have committed the new document before a
		// durability confirmation failure, so this text must not claim the
		// previous bytes are preserved. It is fixed rather than derived from
		// err, which may carry key material. Rerunning the same subcommand
		// either completes the conversion or confirms the committed entry.
		return e.fail(ExitUnavailable, "provider key unprotection could not be completed or confirmed; rerun sluice keys unprotect --confirm")
	}

	fmt.Fprintln(e.stdout, "provider keys unprotected")
	return ExitSuccess
}
