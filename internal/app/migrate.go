package app

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/pelletier/go-toml/v2"
	"sluice/internal/catalog"
	"sluice/internal/config"
	"sluice/internal/credentials"
	"sluice/internal/platform"
	"sluice/internal/store"
)

func migrationBackup(path string, raw []byte, syncBackup func(string) error) error {
	if existing, err := platform.ReadPrivateFile(path, maxConfigReadBytes); err == nil {
		if !bytes.Equal(existing, raw) {
			return fmt.Errorf("migration backup already exists with different contents")
		}
	} else if !os.IsNotExist(err) {
		return err
	} else if err := platform.WritePrivateFile(path, raw); err != nil {
		return err
	}
	if syncBackup == nil {
		syncBackup = syncMigrationBackup
	}
	// Also flush matching backups on retry: a prior sync may have failed.
	return syncBackup(path)
}

func syncMigrationBackup(path string) error {
	if err := platform.VerifyPrivateFile(path); err != nil {
		return err
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

// requireMigrationBackup verifies a backup that must already exist. A resumed
// v6 commit is evidence the legacy transaction reached its router step, so a
// missing or different TOML/accounts backup is a conflict, not something to
// recreate from the source.
func requireMigrationBackup(path string, want []byte, syncBackup func(string) error) error {
	existing, err := platform.ReadPrivateFile(path, maxConfigReadBytes)
	if err != nil {
		return err
	}
	if !bytes.Equal(existing, want) {
		return fmt.Errorf("migration backup differs")
	}
	if syncBackup == nil {
		syncBackup = syncMigrationBackup
	}
	return syncBackup(path)
}

func syncMigrationPath(path string, sync func(string) error) error {
	if sync == nil {
		sync = syncMigrationBackup
	}
	return sync(path)
}

func migrationRoutersEqual(existing, candidate credentials.RouterDocument) bool {
	var parsed [2]any
	for i, doc := range [...]credentials.RouterDocument{existing, candidate} {
		// A protected snapshot has already authenticated and populated Auth.Key.
		// Ignore only its storage metadata; KeyEnc would hide Key when marshaled.
		if doc.KeyProtection != nil {
			doc.KeyProtection = nil
			doc.Providers = slices.Clone(doc.Providers)
			for j := range doc.Providers {
				doc.Providers[j].Auth.KeyEnc = ""
			}
		}
		raw, err := json.Marshal(doc)
		if err != nil {
			return false
		}
		dec := json.NewDecoder(bytes.NewReader(raw))
		// Body contains RawMessages: compare nested objects, not their formatting,
		// without rounding opaque integers or decimals through float64.
		dec.UseNumber()
		if err := dec.Decode(&parsed[i]); err != nil {
			return false
		}
	}
	return reflect.DeepEqual(parsed[0], parsed[1])
}

// migrationLegacyRouter reconstructs the original version 1 routing document
// from the schema 3 declaration and accounts. The explicit version and legacy
// link provider list are converted through the existing C1->C5->C6 path; this
// function never substitutes the current empty router shape.
func migrationLegacyRouter(cfg config.Loaded, accounts credentials.AccountFile, templates []catalog.Template) credentials.RouterDocument {
	doc := credentials.RouterDocument{
		Version:   1,
		Models:    []credentials.RouterModel{},
		Providers: []credentials.RouterProvider{},
		Links:     []credentials.RouterLink{},
		Retired:   credentials.RouterRetired{Providers: []string{}},
	}
	doc.Models = append(doc.Models, credentials.RouterModel{ID: catalog.PublicModel, Name: "DeepSeek V4.1 Flash", ContextLimit: 1_000_000, OutputLimit: 384_000})
	doc.Retired.Providers = append(doc.Retired.Providers, accounts.Retired...)
	byID := map[string]catalog.Template{}
	for _, t := range templates {
		byID[t.ID] = t
	}
	providerIDs := []string{}
	for _, a := range accounts.Accounts {
		t := byID[a.Provider]
		preset := t.ID
		doc.Providers = append(doc.Providers, credentials.RouterProvider{ID: a.ID, Name: t.Name, Preset: &preset, Auth: credentials.RouterAuth{Type: a.Auth.Type, Key: a.Auth.Key, Ref: a.Auth.Ref, Env: a.Auth.Env}, Models: []credentials.RouterProviderModel{{Model: catalog.PublicModel, Upstream: t.WireModel}}, OpenRouterQuantizations: a.OpenRouterQuantizations})
		providerIDs = append(providerIDs, a.ID)
	}
	for _, ep := range cfg.Graph.Endpoints() {
		doc.Links = append(doc.Links, credentials.RouterLink{ID: ep.ID, Models: []string{catalog.PublicModel}, Model: catalog.PublicModel, Providers: append([]string{}, providerIDs...), Body: ep.Body})
	}
	return doc
}

// migrationRouterCurrent keeps only stored selections that still point at an
// active provider supporting the link's current model.
func migrationRouterCurrent(doc credentials.RouterDocument, selections map[string]store.EndpointSelection) map[string]string {
	current := map[string]string{}
	for _, link := range doc.Links {
		selection, ok := selections[link.ID]
		if ok && providerSupportsRouterModel(doc, selection.ProviderID, link.Model) {
			current[link.ID] = selection.ProviderID
		}
	}
	return current
}

type migrationRouterState int

const (
	migrationRouterAbsent migrationRouterState = iota
	migrationRouterV1
	migrationRouterV6
)

// inspectMigrationRouter admits exactly three on-disk states: no router, a
// strict version 1 document equal to the reconstructed C1, or a current
// version document equal to the C1->C5->C6 candidate. Any other version or
// semantic difference is a conflict; an existing unknown document is never
// converted first and accepted because its result happens to be similar.
//
// The current-version comparison reads through the path-aware reader so an
// explicitly protected router document is authenticated and decrypted before
// the comparison. That read never rewrites the protected file.
func inspectMigrationRouter(routerPath string, legacy, candidate credentials.RouterDocument, readSnapshot func(string) (credentials.RouterDocument, string, error)) (migrationRouterState, []byte, error) {
	raw, err := platform.ReadPrivateFile(routerPath, maxConfigReadBytes)
	if errors.Is(err, os.ErrNotExist) {
		return migrationRouterAbsent, nil, nil
	}
	if err != nil {
		return migrationRouterAbsent, nil, err
	}
	if doc, err := credentials.ParseRouterForLoad(raw); err == nil && doc.Version == 1 && migrationRoutersEqual(doc, legacy) {
		return migrationRouterV1, raw, nil
	}
	if readSnapshot == nil {
		readSnapshot = credentials.ReadRouterSnapshot
	}
	doc, _, err := readSnapshot(routerPath)
	if err != nil {
		return migrationRouterAbsent, nil, err
	}
	if doc.Version == credentials.RouterVersionCurrent && migrationRoutersEqual(doc, candidate) {
		return migrationRouterV6, nil, nil
	}
	return migrationRouterAbsent, nil, fmt.Errorf("existing router is not this migration's source or destination")
}

func migrationRouterBackupName(routerPath string, raw []byte) string {
	sum := sha256.Sum256(raw)
	return fmt.Sprintf("%s.v1-%s.bak", routerPath, hex.EncodeToString(sum[:])[:12])
}

// verifyMigrationRouterV1Backups validates any legacy router backup already in
// the directory. A backup must be content-addressed by its actual original
// bytes and must still be the strict C1 document. Absence is allowed because a
// migration that started with no router never created one.
func verifyMigrationRouterV1Backups(routerPath string, legacy credentials.RouterDocument, sync func(string) error) error {
	matches, err := filepath.Glob(routerPath + ".v1-*.bak")
	if err != nil {
		return err
	}
	sort.Strings(matches)
	prefix := filepath.Base(routerPath) + ".v1-"
	for _, path := range matches {
		name := filepath.Base(path)
		if !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, ".bak") {
			return fmt.Errorf("router backup name is invalid")
		}
		digest := strings.TrimSuffix(strings.TrimPrefix(name, prefix), ".bak")
		if len(digest) != 12 {
			return fmt.Errorf("router backup digest is invalid")
		}
		raw, err := platform.ReadPrivateFile(path, maxConfigReadBytes)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(raw)
		if hex.EncodeToString(sum[:])[:12] != digest {
			return fmt.Errorf("router backup digest does not match its bytes")
		}
		doc, err := credentials.ParseRouterForLoad(raw)
		if err != nil || doc.Version != 1 || !migrationRoutersEqual(doc, legacy) {
			return fmt.Errorf("router backup is not the migration source")
		}
		if err := syncMigrationPath(path, sync); err != nil {
			return err
		}
	}
	return nil
}

func (e cliEnv) runMigrate(args []string) int {
	if len(args) != 0 {
		return e.fail(ExitInput, "usage: sluice migrate")
	}
	if code := e.prepareRootCreation(); code != ExitSuccess {
		return code
	}
	userRelease, err := acquireUserInstance(e.stderr)
	if err != nil {
		return ExitUnavailable
	}
	defer userRelease()
	path, state, err := e.paths()
	if err != nil {
		return e.fail(ExitInput, "could not resolve migration paths")
	}
	// The same instance lock as serve covers all reads, backups and commits.
	release, err := platform.AcquireLock(state)
	if err != nil {
		return e.fail(ExitUnavailable, "stop Core before running sluice migrate")
	}
	defer release()
	// Remove a staged key-migration copy left by an interrupted offline
	// protect/unprotect run before reading or rewriting any private document.
	if err := credentials.CleanupRouterKeyStage(state); err != nil {
		return e.fail(ExitUnavailable, "an interrupted encrypted-key migration could not be cleaned up; no state was changed")
	}
	raw, err := readBoundedFile(path, maxConfigReadBytes)
	if err != nil {
		return e.fail(ExitInput, "migration config could not be read")
	}
	if _, err := config.ParseLoaded(raw); err == nil {
		fmt.Fprintln(e.stdout, "configuration already migrated")
		return ExitSuccess
	}
	cfg, err := config.ParseSchema3(raw)
	if err != nil {
		// Parser detail contains arbitrary source keys, including pasted secrets.
		category := "invalid schema 3 fields or endpoint definitions"
		if ce, ok := err.(*config.Error); ok && ce != nil {
			switch ce.Code {
			case config.CodeInvalidSyntax:
				category = "invalid TOML syntax"
			case "config_capacity":
				category = "config capacity exceeded"
			}
		}
		return e.fail(ExitInput, "migration source invalid: "+category)
	}
	for _, ep := range cfg.Graph.Endpoints() {
		if !credentials.ValidLinkID(ep.ID) {
			return e.fail(ExitInput, "migration endpoint identifier is invalid")
		}
		if cfg.LegacyPathPrefixes[ep.ID] != "/"+ep.ID {
			return e.fail(ExitInput, "endpoint "+ep.ID+": migration requires a valid link name and path_prefix /<id>")
		}
	}
	accountsPath, err := accountsPathFor(state)
	if err != nil {
		return e.fail(ExitInput, "migration accounts path is invalid")
	}
	accounts, err := credentials.ReadAccounts(accountsPath)
	if err != nil {
		return e.fail(ExitInput, "migration accounts are invalid")
	}
	templates, err := e.deps.loadCatalog()
	if err != nil {
		return e.fail(ExitInput, "migration presets are unavailable")
	}
	ids := []string{}
	for _, p := range templates {
		ids = append(ids, p.ID)
	}
	if credentials.ValidateAccountProviders(accounts, ids) != nil {
		return e.fail(ExitInput, "migration accounts reference an unknown preset")
	}

	legacy := migrationLegacyRouter(cfg, accounts, templates)
	legacyRaw, err := json.Marshal(legacy)
	if err != nil {
		return e.fail(ExitInput, "migration router candidate is invalid")
	}
	if _, err := credentials.ParseRouter(legacyRaw); err != nil {
		return e.fail(ExitInput, "migration router candidate is invalid")
	}
	endpointIDs := make([]string, 0, len(legacy.Links))
	for _, link := range legacy.Links {
		endpointIDs = append(endpointIDs, link.ID)
	}
	// A read error is not an empty selection set: migration stops rather than
	// silently dropping a real current provider.
	selections, err := store.ReadEndpointSelectionsForMigration(e.ctx, filepath.Join(state, platform.DatabaseName), endpointIDs)
	if err != nil {
		return e.fail(ExitUnavailable, "migration endpoint selections could not be read")
	}
	current := migrationRouterCurrent(legacy, selections)
	v5, report, err := credentials.ConvertRouterToV5(legacy, current, time.Now())
	if err != nil {
		return e.fail(ExitInput, "migration router candidate is invalid")
	}
	candidate, err := credentials.ConvertRouterToV6(v5)
	if err != nil {
		return e.fail(ExitInput, "migration router candidate is invalid")
	}
	candidateRaw, err := json.Marshal(candidate)
	if err != nil {
		return e.fail(ExitInput, "migration router candidate is invalid")
	}
	if _, err := credentials.ParseRouter(candidateRaw); err != nil {
		return e.fail(ExitInput, "migration router candidate is invalid")
	}
	newConfig, err := toml.Marshal(struct {
		SchemaVersion    int           `toml:"schema_version"`
		OpenCodeAuthFile string        `toml:"opencode_auth_file,omitempty"`
		Server           config.Server `toml:"server"`
	}{4, cfg.OpenCodeAuthFile, cfg.Server})
	if err != nil {
		return e.fail(ExitInput, "migration config could not be encoded")
	}
	cfg4, err := config.ParseLoaded(newConfig)
	if err != nil {
		return e.fail(ExitInput, "migration config could not be encoded")
	}
	routerPath := filepath.Join(state, "router.json")
	if _, err := compileRouterDocument(cfg4, routerPath, templates, candidate, strings.Repeat("0", 64)); err != nil {
		return e.fail(ExitInput, "migration router candidate is invalid")
	}

	routerState, existingRaw, err := inspectMigrationRouter(routerPath, legacy, candidate, e.deps.readRouterSnapshot)
	if err != nil {
		return e.fail(ExitInput, "router.json already exists; restore or finish the previous migration before retrying")
	}
	syncBackup := e.deps.migrationBackupSync
	if routerState == migrationRouterV6 {
		if err := requireMigrationBackup(path+".schema3.bak", raw, syncBackup); err != nil {
			return e.fail(ExitUnavailable, "config migration backup could not be created or verified")
		}
		if accRaw, err := platform.ReadPrivateFile(accountsPath, maxConfigReadBytes); err == nil {
			if err := requireMigrationBackup(accountsPath+".v1.bak", accRaw, syncBackup); err != nil {
				return e.fail(ExitUnavailable, "accounts migration backup could not be created or verified")
			}
		} else if os.IsNotExist(err) {
			// A backup without its source means the accounts file changed or
			// disappeared outside this interrupted migration. Do not resume.
			if _, backupErr := os.Lstat(accountsPath + ".v1.bak"); backupErr == nil {
				return e.fail(ExitUnavailable, "accounts migration backup could not be verified")
			} else if !os.IsNotExist(backupErr) {
				return e.fail(ExitUnavailable, "accounts migration backup could not be inspected")
			}
		} else {
			return e.fail(ExitUnavailable, "accounts migration backup could not be read")
		}
	} else {
		if err := migrationBackup(path+".schema3.bak", raw, syncBackup); err != nil {
			return e.fail(ExitUnavailable, "config migration backup could not be created or verified")
		}
		if accRaw, err := platform.ReadPrivateFile(accountsPath, maxConfigReadBytes); err == nil {
			if err := migrationBackup(accountsPath+".v1.bak", accRaw, syncBackup); err != nil {
				return e.fail(ExitUnavailable, "accounts migration backup could not be created or verified")
			}
		} else if !os.IsNotExist(err) {
			return e.fail(ExitUnavailable, "accounts migration backup could not be read")
		}
	}
	if routerState == migrationRouterV1 {
		if err := verifyMigrationRouterV1Backups(routerPath, legacy, syncBackup); err != nil {
			return e.fail(ExitUnavailable, "router migration backup could not be created or verified")
		}
		if err := migrationBackup(migrationRouterBackupName(routerPath, existingRaw), existingRaw, syncBackup); err != nil {
			return e.fail(ExitUnavailable, "router migration backup could not be created or verified")
		}
	}
	if routerState == migrationRouterV6 {
		if err := verifyMigrationRouterV1Backups(routerPath, legacy, syncBackup); err != nil {
			return e.fail(ExitUnavailable, "router migration backup could not be created or verified")
		}
	}

	ensureReport := e.deps.migrationReportEnsure
	if ensureReport == nil {
		ensureReport = credentials.EnsureConversionReport
	}
	if routerState == migrationRouterV6 {
		if _, _, ok, err := credentials.ReadConversionReport(filepath.Dir(routerPath)); err != nil || !ok {
			return e.fail(ExitInput, "router.json is migrated but its conversion report is missing or unreadable")
		}
		if err := ensureReport(filepath.Dir(routerPath), report); err != nil {
			return e.fail(ExitInput, "router.json is migrated but its conversion report is missing, unreadable or conflicting")
		}
		if err := syncMigrationPath(routerPath, syncBackup); err != nil {
			return e.fail(ExitUnavailable, "router.json resume sync could not be confirmed; schema 3 config preserved")
		}
	} else {
		if err := ensureReport(filepath.Dir(routerPath), report); err != nil {
			return e.fail(ExitUnavailable, "conversion report could not be ensured; backups preserved")
		}
		// The report is part of the pre-commit barrier. Confirm the file and its
		// parent directory through the existing migration sync owner; the report
		// writer itself only returns an error, so its post-rename sync warning is
		// not allowed to become an unobserved durable success.
		if err := syncMigrationPath(filepath.Join(filepath.Dir(routerPath), credentials.ConversionReportName), syncBackup); err != nil {
			return e.fail(ExitUnavailable, "conversion report could not be confirmed; backups preserved")
		}
	}

	if routerState != migrationRouterV6 {
		writeRouter := e.deps.migrationRouterWrite
		if writeRouter == nil {
			writeRouter = credentials.WriteRouterContext
		}
		result, err := writeRouter(e.ctx, routerPath, candidate)
		if !result.Committed {
			return e.fail(ExitUnavailable, "router.json migration could not be committed; backups preserved")
		}
		if err != nil || len(result.Warnings) > 0 {
			for _, warning := range result.Warnings {
				// Only the atomic writer's fixed, content-free category may leave Core.
				if warning == "accounts_directory_sync_failed" {
					fmt.Fprintln(e.stderr, "sluice: router.json migration committed with warning: "+warning)
				}
			}
			fmt.Fprintln(e.stderr, "sluice: router.json migration committed but its durability is unconfirmed; schema 3 config preserved")
			return ExitUnavailable
		}
	}
	// Reuse the private fsync/rename pipeline; config is replaced last, so an
	// interrupted migration never starts Core against an incomplete router file.
	writeConfig := e.deps.migrationConfigWrite
	if writeConfig == nil {
		writeConfig = credentials.WriteMigrationConfigContext
	}
	result, err := writeConfig(e.ctx, path, newConfig)
	if !result.Committed {
		return e.fail(ExitUnavailable, "schema 4 config could not be committed; backups preserved")
	}
	if err != nil || len(result.Warnings) > 0 {
		for _, warning := range result.Warnings {
			if warning == "accounts_directory_sync_failed" {
				fmt.Fprintln(e.stderr, "sluice: schema 4 config committed with warning: "+warning)
			}
		}
		fmt.Fprintln(e.stderr, "sluice: schema 4 config committed but its durability is unconfirmed")
		return ExitSuccess
	}
	fmt.Fprintln(e.stdout, "migration complete; backups preserved; run sluice serve")
	return ExitSuccess
}
