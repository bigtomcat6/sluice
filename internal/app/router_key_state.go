package app

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"sort"

	"sluice/internal/catalog"
	"sluice/internal/config"
	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/imagecapability"
	"sluice/internal/platform"
	"sluice/internal/store"
)

// readPresentRouterDocument reads router.json through the caller's path reader
// and reports whether the file exists at all. The reader owns the
// encrypted-key codec, so an incomplete or tampered protected key state is
// reported as an error instead of a partial document. A genuinely missing
// document is reported as absent and left to the caller's normal path.
func readPresentRouterDocument(routerPath string, read func(string) (credentials.RouterDocument, string, error)) (credentials.RouterDocument, bool, error) {
	doc, _, present, err := readPresentRouterSnapshot(routerPath, read)
	return doc, present, err
}

// readPresentRouterSnapshot is readPresentRouterDocument plus the SHA-256 of
// the exact bytes that produced the document. The digest is the disk revision
// a caller may hand to the allocation publication store; it is never derived
// from a second read.
func readPresentRouterSnapshot(routerPath string, read func(string) (credentials.RouterDocument, string, error)) (credentials.RouterDocument, string, bool, error) {
	if _, err := os.Lstat(routerPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return credentials.RouterDocument{}, "", false, nil
		}
		return credentials.RouterDocument{}, "", false, err
	}
	doc, digest, err := read(routerPath)
	if err != nil {
		return credentials.RouterDocument{}, "", false, err
	}
	return doc, digest, true, nil
}

// The fixed startup key-protection failures are mapped to content-free command
// messages by serve. They never carry a path, document byte or digest.
var (
	errStartupRouterSnapshot   = errors.New("startup router snapshot is invalid")
	errStartupRouterAllocation = errors.New("startup allocation publication could not be reconciled")
	errStartupRouterProtection = errors.New("startup provider key protection could not be completed or confirmed")
	errStartupRouterVerify     = errors.New("startup protected router configuration could not be verified")
)

// protectStartupRouterKeys converts a plaintext v6/v7 router document during
// startup, after the legacy version upgrade and before any view, worker or
// listener is published. It returns the view compiled from the final committed
// bytes and whether this startup performed the conversion. A genuinely missing
// document returns a nil view and no error so serve keeps its existing
// first-start failure path.
//
// The conversion changes router.json's disk digest, so the durable allocation
// publication must first be reconciled against the actual post-upgrade bytes.
// Otherwise a prepared journal staged for the plaintext document could never
// be settled. An already protected document is never rewritten; it only retries
// the directory durability confirmation. The final protected bytes are then
// re-read, compiled and reconciled again before returning.
//
// Existing plaintext backups are reported once after validation and allocation
// restoration but immediately before the rewrite. A failed attempt can report
// again on retry, while a normal protected restart never does; reporting after
// the rename could lose the notice if durability or reconciliation then failed.
func protectStartupRouterKeys(ctx context.Context, st *store.Store, cfg config.Loaded, routerPath string, templates []catalog.Template, logger *slog.Logger, readSnapshot func(string) (credentials.RouterDocument, string, error), migrate func(context.Context, string, bool) error) (*configured.View, bool, error) {
	return protectStartupRouterKeysWithStore(ctx, st, cfg, routerPath, templates, logger, readSnapshot, migrate, nil)
}

func protectStartupRouterKeysWithStore(ctx context.Context, st *store.Store, cfg config.Loaded, routerPath string, templates []catalog.Template, logger *slog.Logger, readSnapshot func(string) (credentials.RouterDocument, string, error), migrate func(context.Context, string, bool) error, imageStore *imagecapability.Store) (*configured.View, bool, error) {
	if readSnapshot == nil {
		readSnapshot = credentials.ReadRouterSnapshot
	}
	if migrate == nil {
		migrate = credentials.MigrateRouterKeys
	}
	doc, digest, present, err := readPresentRouterSnapshot(routerPath, readSnapshot)
	if err != nil {
		return nil, false, errStartupRouterSnapshot
	}
	if !present {
		return nil, false, nil
	}
	compile := func(document credentials.RouterDocument) (*configured.View, error) {
		revision, revisionErr := randomViewRevision()
		if revisionErr != nil {
			return nil, revisionErr
		}
		return compileRouterDocumentWithStore(cfg, routerPath, templates, document, revision, imageStore)
	}
	view, err := compile(doc)
	if err != nil {
		return nil, false, errStartupRouterSnapshot
	}
	if _, err := st.ResolveAllocationRules(ctx, digest, view.Graph().AllocationRules()); err != nil {
		return nil, false, errStartupRouterAllocation
	}
	// A plaintext v6/v7 document is sealed; a protected document only confirms
	// that the committed directory entry is durable. Neither path rewrites a
	// protected file.
	converted := doc.KeyProtection == nil
	if converted && logger != nil {
		if names := routerKeyBackupBasenames(filepath.Dir(routerPath)); len(names) > 0 {
			logger.Warn("provider_key_backups_present", "basenames", names)
		}
	}
	if err := migrate(ctx, filepath.Dir(routerPath), true); err != nil {
		return nil, false, errStartupRouterProtection
	}
	finalDoc, finalDigest, present, err := readPresentRouterSnapshot(routerPath, readSnapshot)
	if err != nil || !present {
		return nil, false, errStartupRouterVerify
	}
	finalView, err := compile(finalDoc)
	if err != nil || finalView.Graph().PrivateRevision() != view.Graph().PrivateRevision() {
		return nil, false, errStartupRouterVerify
	}
	// The final bytes must still be an authenticated protected document; a
	// conversion seam that left plaintext in place is not a completed
	// conversion.
	if finalDoc.KeyProtection == nil {
		return nil, false, errStartupRouterVerify
	}
	if _, err := st.ResolveAllocationRules(ctx, finalDigest, finalView.Graph().AllocationRules()); err != nil {
		return nil, false, errStartupRouterVerify
	}
	return finalView, converted, nil
}

// routerKeyBackupBasenames lists only existing backup files that may still
// contain plaintext provider keys after a startup conversion. It returns
// basenames only, sorted for a deterministic report: never a path, document
// content or freshly computed digest. Nothing is deleted or rewritten.
//
// The scan reads the literal state directory and matches basenames, so glob
// metacharacters in the state path cannot suppress the report.
func routerKeyBackupBasenames(stateDir string) []string {
	names := make([]string, 0, 3)
	if entries, err := os.ReadDir(stateDir); err == nil {
		for _, entry := range entries {
			if matched, matchErr := filepath.Match("router.json.v*-*.bak", entry.Name()); matchErr != nil || !matched {
				continue
			}
			if info, infoErr := entry.Info(); infoErr == nil && info.Mode().IsRegular() {
				names = append(names, entry.Name())
			}
		}
	}
	for _, name := range []string{"accounts.json", "accounts.json.v1.bak"} {
		if info, statErr := os.Lstat(filepath.Join(stateDir, name)); statErr == nil && info.Mode().IsRegular() {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

// allocationPublicationPending is the read-only probe for an unsettled
// allocation publication journal. It never opens, migrates or resolves the
// durable store.
func allocationPublicationPending(ctx context.Context, stateDir string) (bool, error) {
	return store.AllocationPublicationPending(ctx, filepath.Join(stateDir, platform.DatabaseName))
}

// requireSettledAllocationPublication refuses a router.json rewrite while a
// prepared allocation publication journal is pending. The check is read-only:
// settling the journal belongs to a normal Core startup, never to an offline
// document rewrite. The caller must hold the state-directory lock.
func requireSettledAllocationPublication(ctx context.Context, stateDir string) error {
	pending, err := allocationPublicationPending(ctx, stateDir)
	if err != nil {
		return err
	}
	if pending {
		return errAllocationPublicationPending
	}
	return nil
}

// errAllocationPublicationPending is mapped to a fixed, content-free message by
// every caller. It never carries a digest or any router-document bytes.
var errAllocationPublicationPending = errors.New("allocation publication is pending")
