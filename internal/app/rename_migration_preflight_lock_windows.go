//go:build windows

package app

import (
	"sluice/internal/platform"
)

// Native Windows migration is refused before any lock is inspected, so the
// read-only preflight never needs Windows lock probing. The stub keeps the
// package cross-buildable without claiming Windows support.
const (
	migrationLockAbsent = "absent"
	migrationLockHeld   = "held"
)

func probeMigrationLock(*platform.PinnedDir, string, string) (string, error) {
	return "", migrationFailure(platform.CodeMigrationFailed,
		"native Windows directory migration is not verified; the legacy directory was left untouched; nothing was changed")
}

func migrationOwner(interface{}) int { return -1 }

func migrationLinkCount(interface{}) uint64 { return 0 }
