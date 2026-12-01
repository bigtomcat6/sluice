package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"sluice/internal/credentials"
	"sluice/internal/platform"
	"sluice/internal/store"
)

// routerUpgradeWrite is the atomic router.json commit seam. Production uses the
// shared private rename/sync writer; the upgrade only needs its committed facts.
var routerUpgradeWrite = credentials.WriteRouterContext

// routerUpgradeReport is the report barrier seam. Production uses the report
// writer that confirms the rename and its parent directory sync.
var routerUpgradeReport = credentials.EnsureConversionReport

// errRouterUpgradeDurabilityUnconfirmed reports that router.json was replaced
// but its directory sync did not confirm durability. The new document remains
// authoritative; callers must not restore the backup or rewrite the old file.
var errRouterUpgradeDurabilityUnconfirmed = errors.New("router upgrade committed with unconfirmed durability")

// upgradeRouterDocument upgrades a version 1-5 router.json at startup, before
// the first view compile. Versions 1-4 first convert to 5 (with the stored
// selections) and then to 6; version 5 only gains explicit protocols. It writes
// a content-digested backup of the original bytes, validates the converted
// document and the compiled view, ensures the legacy conversion report before
// the commit, and replaces router.json atomically. A version 6 or 7 document is
// left untouched; accepting v7 never triggers a startup write-back.
func upgradeRouterDocument(ctx context.Context, routerPath string, selection func(context.Context, string) (store.EndpointSelection, error), now time.Time, syncBackup func(string) error, validate func(credentials.RouterDocument) error) (bool, error) {
	raw, err := platform.ReadPrivateFile(routerPath, maxConfigReadBytes)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	doc, err := credentials.ParseRouterForLoad(raw)
	if err != nil {
		// A protected document cannot be parsed from raw bytes: its inline keys
		// are authenticated with the state-directory credential key. Authenticate
		// it through the path-aware reader; a current protected document has no
		// upgrade to perform and must keep its exact protected bytes. Legacy
		// versions cannot be protected, so this fallback never hides one.
		if current, _, loadErr := credentials.ReadRouterSnapshot(routerPath); loadErr == nil && current.Version >= credentials.RouterVersionCurrent {
			return false, nil
		}
		return false, err
	}
	if doc.Version >= credentials.RouterVersionCurrent {
		return false, nil
	}

	sum := sha256.Sum256(raw)
	backupPath := fmt.Sprintf("%s.v%d-%s.bak", routerPath, doc.Version, hex.EncodeToString(sum[:])[:12])
	if err := migrationBackup(backupPath, raw, syncBackup); err != nil {
		return false, err
	}

	converted := doc
	legacy := doc.Version < 5
	legacyReport := credentials.ConversionReport{}
	if legacy {
		current := routerUpgradeCurrent(ctx, doc, selection)
		var report credentials.ConversionReport
		converted, report, err = credentials.ConvertRouterToV5(doc, current, now)
		if err != nil {
			return false, err
		}
		legacyReport = report
	}
	converted, err = credentials.ConvertRouterToV6(converted)
	if err != nil {
		return false, err
	}
	// The strict v6 shape rejects null arrays. An empty provider library is a
	// valid router state, so keep the conversion's empty slice explicit.
	if converted.Providers == nil {
		converted.Providers = []credentials.RouterProvider{}
	}
	serialized, err := json.Marshal(converted)
	if err != nil {
		return false, err
	}
	if _, err := credentials.ParseRouter(serialized); err != nil {
		return false, err
	}
	if err := validate(converted); err != nil {
		return false, err
	}
	if legacy {
		if err := routerUpgradeReport(filepath.Dir(routerPath), legacyReport); err != nil {
			return false, err
		}
	}
	result, err := routerUpgradeWrite(ctx, routerPath, converted)
	if err != nil {
		return result.Committed, err
	}
	if result.Committed && len(result.Warnings) > 0 {
		return true, errRouterUpgradeDurabilityUnconfirmed
	}
	return result.Committed, nil
}

// routerUpgradeCurrent collects the verified current provider per link: the
// stored selection counts only when the provider is still active and supports
// the link's current model.
func routerUpgradeCurrent(ctx context.Context, doc credentials.RouterDocument, selection func(context.Context, string) (store.EndpointSelection, error)) map[string]string {
	current := map[string]string{}
	for _, link := range doc.Links {
		sel, err := selection(ctx, link.ID)
		if err != nil {
			continue
		}
		if providerSupportsRouterModel(doc, sel.ProviderID, link.Model) {
			current[link.ID] = sel.ProviderID
		}
	}
	return current
}

func providerSupportsRouterModel(doc credentials.RouterDocument, providerID, model string) bool {
	for _, p := range doc.Providers {
		if p.ID != providerID {
			continue
		}
		return slices.ContainsFunc(p.Models, func(row credentials.RouterProviderModel) bool {
			return row.Model == model
		})
	}
	return false
}
