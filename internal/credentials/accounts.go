package credentials

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"time"

	"sluice/internal/platform"
)

const (
	// accountsVersion is the only supported private accounts document version.
	accountsVersion = 1

	// accountsTempPattern names the private staging file replaced atomically.
	accountsTempPattern = ".accounts-*.tmp"

	// maxAccountsFileBytes bounds the private accounts document on both read and
	// write; the writer rejects before staging so it can never commit a document
	// its own reader would refuse.
	maxAccountsFileBytes = 1 << 20

	// maxAccountKeyBytes bounds a locally stored api key. It is stricter than
	// the Authorization boundary (ValidKey) so an oversized key never loads.
	maxAccountKeyBytes = 1024

	// accountsDirSyncWarning is the fixed post-commit warning for a failed
	// directory fsync; the rename commit point already succeeded.
	accountsDirSyncWarning = "accounts_directory_sync_failed"
)

// Auth type discriminators for the flat account union.
const (
	AuthTypeAPI      = "api"
	AuthTypeOpenCode = "opencode"
	AuthTypeEnv      = "env"
)

// accountIDRE is the frozen P3 account ID grammar, also used for provider IDs.
var accountIDRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// Exact permitted field names. They are checked before any struct decode so a
// case alias ("Version", "Key") can never be confused with the real field.
var (
	accountsTopFields = map[string]struct{}{"version": {}, "accounts": {}, "retired": {}}
	accountFields     = map[string]struct{}{
		"id": {}, "provider": {}, "type": {}, "key": {}, "ref": {}, "env": {}, "openrouter_quantizations": {},
	}
)

// ValidAccountID reports whether id matches the frozen account ID grammar.
func ValidAccountID(id string) bool { return accountIDRE.MatchString(id) }

// AccountAuth is the discriminated credential union of one account. Exactly one
// member is set according to Type: Key for api, Ref for opencode, Env for env.
type AccountAuth struct {
	Type string
	Key  string
	Ref  string
	Env  string
}

// Account is one ordered accounts.json entry. OpenRouterQuantizations is nil for
// the default (omitted on disk) and a non-empty canonical set otherwise.
type Account struct {
	ID                      string
	Provider                string
	Auth                    AccountAuth
	OpenRouterQuantizations []string
}

// AccountFile is the versioned private accounts document. Accounts and Retired
// are always non-nil after a read.
type AccountFile struct {
	Version  int
	Accounts []Account
	Retired  []string
}

// AccountWriteResult reports whether the rename commit point was reached and
// any post-commit warning. Committed is true after a successful rename even if
// the following directory fsync failed; such a failure is never reported as an
// unchanged old file.
type AccountWriteResult struct {
	Committed   bool
	CommittedAt time.Time // Actual rename boundary, before potentially blocking directory sync.
	Warnings    []string
}

// emptyAccountFile is the missing-file result: version 1 and non-nil empty
// arrays, so callers never have to distinguish nil from "no accounts".
func emptyAccountFile() AccountFile {
	return AccountFile{Version: accountsVersion, Accounts: []Account{}, Retired: []string{}}
}

func accountFieldError(index int, field, reason string) error {
	return credErr(CodeFileInvalid, "accounts[%d].%s %s", index, field, reason)
}

func isJSONNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

// checkExactFields rejects any key outside allowed without echoing it: an
// arbitrary key can contain sensitive user content.
func checkExactFields(obj map[string]json.RawMessage, allowed map[string]struct{}, context string) error {
	for key := range obj {
		if _, ok := allowed[key]; !ok {
			return credErr(CodeFileInvalid, "%s has an unexpected field", context)
		}
	}
	return nil
}

// stringField reports a present string field. A JSON null is present but not a
// string and is rejected.
func stringField(obj map[string]json.RawMessage, name string) (string, bool, error) {
	raw, ok := obj[name]
	if !ok {
		return "", false, nil
	}
	if isJSONNull(raw) {
		return "", false, errors.New("null is not a string")
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", false, err
	}
	return value, true, nil
}

func requiredString(obj map[string]json.RawMessage, name string) (string, error) {
	value, ok, err := stringField(obj, name)
	if err != nil || !ok {
		return "", errors.New("missing string field")
	}
	return value, nil
}

// ReadAccounts strictly reads the private accounts file. A missing file is
// version 1 with empty arrays; any other read or parse failure is rejected
// without modifying the source.
func ReadAccounts(path string) (AccountFile, error) {
	raw, err := platform.ReadPrivateFile(path, maxAccountsFileBytes)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return emptyAccountFile(), nil
		}
		return AccountFile{}, mapSourceError(err)
	}
	return parseAccounts(raw)
}

// The account-specific scanner keeps its frozen, smaller structural budget on
// the already size-bounded document: duplicates at every nesting level, a
// nesting bound and exactly one complete value.
const (
	maxAccountsJSONDepth  = 64
	maxAccountsJSONTokens = 1 << 20
)

var errAccountsDuplicateKey = errors.New("duplicate JSON object key")

func checkStrictAccountsJSON(raw []byte) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	tokens := 0
	var walk func(depth int) error
	walk = func(depth int) error {
		tokens++
		if tokens > maxAccountsJSONTokens {
			return errors.New("accounts JSON exceeds the scan budget")
		}
		tok, err := dec.Token()
		if err != nil {
			return err
		}
		delim, ok := tok.(json.Delim)
		if !ok {
			return nil
		}
		if depth > maxAccountsJSONDepth {
			return errors.New("accounts JSON is nested too deeply")
		}
		switch delim {
		case '{':
			seen := map[string]struct{}{}
			for dec.More() {
				keyTok, err := dec.Token()
				if err != nil {
					return err
				}
				key, ok := keyTok.(string)
				if !ok {
					return errors.New("accounts JSON object key is not a string")
				}
				tokens++
				if tokens > maxAccountsJSONTokens {
					return errors.New("accounts JSON exceeds the scan budget")
				}
				if _, dup := seen[key]; dup {
					return errAccountsDuplicateKey
				}
				seen[key] = struct{}{}
				if err := walk(depth + 1); err != nil {
					return err
				}
			}
			_, err := dec.Token()
			return err
		case '[':
			for dec.More() {
				if err := walk(depth + 1); err != nil {
					return err
				}
			}
			_, err := dec.Token()
			return err
		default:
			return errors.New("accounts JSON has an unexpected delimiter")
		}
	}
	if err := walk(1); err != nil {
		return err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errors.New("accounts JSON has trailing data")
	}
	return nil
}

func parseAccounts(raw []byte) (AccountFile, error) {
	if err := checkStrictAccountsJSON(raw); err != nil {
		return AccountFile{}, credErr(CodeFileInvalid, "accounts file is not strict JSON")
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil || top == nil {
		return AccountFile{}, credErr(CodeFileInvalid, "accounts file is not a valid object")
	}
	if err := checkExactFields(top, accountsTopFields, "accounts file"); err != nil {
		return AccountFile{}, err
	}
	versionRaw, ok := top["version"]
	if !ok || isJSONNull(versionRaw) {
		return AccountFile{}, credErr(CodeFileInvalid, "accounts version is required")
	}
	var version int
	if err := json.Unmarshal(versionRaw, &version); err != nil {
		return AccountFile{}, credErr(CodeFileInvalid, "accounts version is not a valid integer")
	}
	if version != accountsVersion {
		return AccountFile{}, credErr(CodeFileInvalid, "accounts version is not supported")
	}
	accountsRaw, ok := top["accounts"]
	if !ok || isJSONNull(accountsRaw) {
		return AccountFile{}, credErr(CodeFileInvalid, "accounts array is required")
	}
	var accountEntries []json.RawMessage
	if err := json.Unmarshal(accountsRaw, &accountEntries); err != nil {
		return AccountFile{}, credErr(CodeFileInvalid, "accounts must be an array")
	}
	doc := AccountFile{Version: accountsVersion, Accounts: make([]Account, 0, len(accountEntries)), Retired: []string{}}
	for i, rawAcc := range accountEntries {
		acc, err := parseAccount(rawAcc, i)
		if err != nil {
			return AccountFile{}, err
		}
		doc.Accounts = append(doc.Accounts, acc)
	}
	if retiredRaw, ok := top["retired"]; ok {
		if isJSONNull(retiredRaw) {
			return AccountFile{}, credErr(CodeFileInvalid, "retired must be an array")
		}
		var entries []json.RawMessage
		if err := json.Unmarshal(retiredRaw, &entries); err != nil {
			return AccountFile{}, credErr(CodeFileInvalid, "retired must be an array")
		}
		for i, entry := range entries {
			if isJSONNull(entry) {
				return AccountFile{}, credErr(CodeFileInvalid, "retired[%d] must be a string", i)
			}
			var id string
			if err := json.Unmarshal(entry, &id); err != nil {
				return AccountFile{}, credErr(CodeFileInvalid, "retired[%d] must be a string", i)
			}
			doc.Retired = append(doc.Retired, id)
		}
	}
	if err := validateAccountDocument(doc); err != nil {
		return AccountFile{}, err
	}
	return doc, nil
}

func parseAccount(raw json.RawMessage, index int) (Account, error) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return Account{}, accountFieldError(index, "entry", "is not a valid object")
	}
	if err := checkExactFields(obj, accountFields, "account"); err != nil {
		return Account{}, accountFieldError(index, "entry", "has an unexpected field")
	}
	id, err := requiredString(obj, "id")
	if err != nil || !ValidAccountID(id) {
		return Account{}, accountFieldError(index, "id", "is not a valid account ID")
	}
	provider, err := requiredString(obj, "provider")
	if err != nil || provider == "" {
		return Account{}, accountFieldError(index, "provider", "is required")
	}
	typ, err := requiredString(obj, "type")
	if err != nil {
		return Account{}, accountFieldError(index, "type", "is required")
	}
	key, keyPresent, err := stringField(obj, "key")
	if err != nil {
		return Account{}, accountFieldError(index, "key", "must be a string")
	}
	ref, refPresent, err := stringField(obj, "ref")
	if err != nil {
		return Account{}, accountFieldError(index, "ref", "must be a string")
	}
	env, envPresent, err := stringField(obj, "env")
	if err != nil {
		return Account{}, accountFieldError(index, "env", "must be a string")
	}

	var auth AccountAuth
	switch typ {
	case AuthTypeAPI:
		if !keyPresent || refPresent || envPresent {
			return Account{}, accountFieldError(index, "type", "api entries must set only key")
		}
		auth = AccountAuth{Type: AuthTypeAPI, Key: key}
	case AuthTypeOpenCode:
		if !refPresent || keyPresent || envPresent {
			return Account{}, accountFieldError(index, "type", "opencode entries must set only ref")
		}
		auth = AccountAuth{Type: AuthTypeOpenCode, Ref: ref}
	case AuthTypeEnv:
		if !envPresent || keyPresent || refPresent {
			return Account{}, accountFieldError(index, "type", "env entries must set only env")
		}
		auth = AccountAuth{Type: AuthTypeEnv, Env: env}
	default:
		return Account{}, accountFieldError(index, "type", "is not supported")
	}
	if err := validateAccountAuth(index, auth); err != nil {
		return Account{}, err
	}

	acc := Account{ID: id, Provider: provider, Auth: auth}
	if precRaw, ok := obj["openrouter_quantizations"]; ok {
		if provider != "openrouter" {
			return Account{}, accountFieldError(index, "openrouter_quantizations", "is only supported for OpenRouter")
		}
		if isJSONNull(precRaw) {
			return Account{}, accountFieldError(index, "openrouter_quantizations", "must be omitted for the default")
		}
		var values []string
		if err := json.Unmarshal(precRaw, &values); err != nil {
			return Account{}, accountFieldError(index, "openrouter_quantizations", "must be an array of quantizations")
		}
		if err := validateAccountPrecision(index, provider, values); err != nil {
			return Account{}, err
		}
		acc.OpenRouterQuantizations = values
	}
	return acc, nil
}

// validateAccountAuth applies the catalog-independent auth union rules shared by
// the reader, the writer and managed resolution.
func validateAccountAuth(index int, auth AccountAuth) error {
	switch auth.Type {
	case AuthTypeAPI:
		if auth.Ref != "" || auth.Env != "" || !ValidAccountKey(auth.Key) {
			return accountFieldError(index, "key", "is not a valid api key")
		}
	case AuthTypeOpenCode:
		if auth.Key != "" || auth.Env != "" || !validOpenCodeSelector(auth.Ref) {
			return accountFieldError(index, "ref", "is not a valid OpenCode reference")
		}
	case AuthTypeEnv:
		if auth.Key != "" || auth.Ref != "" || !envNameRE.MatchString(auth.Env) {
			return accountFieldError(index, "env", "is not a valid environment variable name")
		}
	default:
		return accountFieldError(index, "type", "is not supported")
	}
	return nil
}

// validateAccountPrecision applies the catalog-independent precision disk rules.
// Provider membership stays catalog-dependent and lives in ValidateAccountProviders.
func validateAccountPrecision(index int, provider string, values []string) error {
	if values == nil {
		return nil
	}
	if provider != "openrouter" {
		return accountFieldError(index, "openrouter_quantizations", "is only supported for OpenRouter")
	}
	norm, err := NormalizeQuantizations(values)
	if err != nil || !slices.Equal(norm, values) {
		return accountFieldError(index, "openrouter_quantizations", "must be a canonical non-empty array")
	}
	return nil
}

// validateAccountDocument is the single catalog-independent identity/null/union
// validator. The reader, the writer and (through ReadAccounts) managed
// resolution all call it, so no layer can accept a document another rejects.
func validateAccountDocument(doc AccountFile) error {
	if doc.Version != accountsVersion {
		return credErr(CodeFileInvalid, "accounts version is not supported")
	}
	active := make(map[string]struct{}, len(doc.Accounts))
	for i, acc := range doc.Accounts {
		if !ValidAccountID(acc.ID) {
			return accountFieldError(i, "id", "is not a valid account ID")
		}
		if _, dup := active[acc.ID]; dup {
			return accountFieldError(i, "id", "duplicates an account id")
		}
		active[acc.ID] = struct{}{}
		if acc.Provider == "" {
			return accountFieldError(i, "provider", "is required")
		}
		if err := validateAccountAuth(i, acc.Auth); err != nil {
			return err
		}
		if err := validateAccountPrecision(i, acc.Provider, acc.OpenRouterQuantizations); err != nil {
			return err
		}
	}
	retired := make(map[string]struct{}, len(doc.Retired))
	for i, id := range doc.Retired {
		if !ValidAccountID(id) {
			return credErr(CodeFileInvalid, "retired[%d] is not a valid account ID", i)
		}
		if _, dup := retired[id]; dup {
			return credErr(CodeFileInvalid, "retired[%d] duplicates an id", i)
		}
		retired[id] = struct{}{}
		if _, ok := active[id]; ok {
			return credErr(CodeFileInvalid, "retired[%d] is also an active account", i)
		}
	}
	return nil
}

// ValidateAccountProviders checks the catalog-dependent fact a structural
// validation cannot: every provider must be a known template. credentials never
// imports catalog.
func ValidateAccountProviders(doc AccountFile, providerIDs []string) error {
	if err := validateAccountDocument(doc); err != nil {
		return err
	}
	known := make(map[string]struct{}, len(providerIDs))
	for _, id := range providerIDs {
		known[id] = struct{}{}
	}
	for i, acc := range doc.Accounts {
		if _, ok := known[acc.Provider]; !ok {
			return accountFieldError(i, "provider", "is not a known template")
		}
	}
	return nil
}

// accountsTempFile is the narrow seam over the staging file so each pipeline
// stage can fail deterministically in tests.
type accountsTempFile interface {
	Name() string
	Stat() (os.FileInfo, error)
	Write([]byte) (int, error)
	Sync() error
	Hold() (*os.File, error)
	Close() error
}

// accountsStagingFile implements accountsTempFile for the real platform temp
// file and exposes the descriptor hold the pipeline needs before closing.
type accountsStagingFile struct{ *os.File }

// Hold pins the staging inode across Close so a same-path replacement cannot
// recycle it before the source-identity check.
func (f accountsStagingFile) Hold() (*os.File, error) {
	return platform.HoldOpenFile(f.File)
}

var (
	accountsLstat  = os.Lstat
	accountsRename = os.Rename
	accountsRemove = os.Remove

	// newAccountsTemp creates a staging file with the OS-aware private policy
	// already applied (0600 on Unix, current-user owner and protected DACL on
	// Windows) so Windows never relies on chmod.
	newAccountsTemp = func(dir string) (accountsTempFile, error) {
		f, err := platform.CreatePrivateTemp(dir, accountsTempPattern)
		if err != nil {
			return nil, err
		}
		return accountsStagingFile{f}, nil
	}

	syncAccountsDir = syncDirectory
)

// syncDirectory flushes a directory entry so a rename survives a crash.
func syncDirectory(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

// writeAccountsAtomic performs temp write -> file fsync -> close -> rename ->
// directory fsync. Rename is the logical commit point. A failure before or at
// rename leaves the old file untouched with no residue; a directory fsync
// failure after rename is a success carrying a warning. A cancelled ctx aborts
// before the rename only; the committed document is never rolled back by ctx.
func writeAccountsAtomic(ctx context.Context, path string, raw []byte) (AccountWriteResult, error) {
	return writeAccountsAtomicWithTemp(ctx, path, raw, newAccountsTemp, syncAccountsDir)
}

// writeAccountsAtomicWithTemp is the same atomic boundary with an explicit
// staging factory and directory sync. Key migrations use the same sync for
// the rename and its confirmation; unprotect also uses a reserved staging name.
func writeAccountsAtomicWithTemp(ctx context.Context, path string, raw []byte, createTemp func(string) (accountsTempFile, error), syncDir func(string) error) (AccountWriteResult, error) {
	dir := filepath.Dir(path)
	// The destination identity stays pinned open across staging. On ext4 a
	// replacement created after an unlink can otherwise reuse the same inode
	// number, and os.SameFile would report the two files as equal.
	before, beforeErr := platform.OpenFileIdentity(path)
	if beforeErr == nil {
		defer before.Close()
	}
	if beforeErr != nil {
		if !errors.Is(beforeErr, os.ErrNotExist) {
			return AccountWriteResult{}, beforeErr
		}
	} else if before.Info().Mode()&os.ModeSymlink != 0 || !before.Info().Mode().IsRegular() {
		return AccountWriteResult{}, credErr(CodeFileInvalid, "accounts path is not a regular file")
	}

	f, err := createTemp(dir)
	if err != nil {
		return AccountWriteResult{}, credErr(CodeFileInvalid, "accounts staging file could not be created")
	}
	stagingPath := f.Name()
	stagingInfo, err := f.Stat()
	if err != nil {
		f.Close()
		accountsRemove(stagingPath)
		return AccountWriteResult{}, credErr(CodeFileInvalid, "accounts staging file is not readable")
	}
	closed := false
	cleanup := func() {
		if closed {
			accountsRemove(stagingPath)
			return
		}
		closed = true
		f.Close()
		accountsRemove(stagingPath)
	}
	if _, err := f.Write(raw); err != nil {
		cleanup()
		return AccountWriteResult{}, credErr(CodeFileInvalid, "accounts staging write failed")
	}
	if err := f.Sync(); err != nil {
		cleanup()
		return AccountWriteResult{}, credErr(CodeFileInvalid, "accounts staging sync failed")
	}
	// The write descriptor is about to close, but the source-identity check
	// below must still observe the inode that was written. Keep a duplicate
	// descriptor open so a same-path replacement cannot recycle it.
	hold, holdErr := f.Hold()
	if holdErr != nil {
		cleanup()
		return AccountWriteResult{}, credErr(CodeFileInvalid, "accounts staging file could not be held")
	}
	if hold != nil {
		defer hold.Close()
	}
	if err := f.Close(); err != nil {
		accountsRemove(stagingPath)
		return AccountWriteResult{}, credErr(CodeFileInvalid, "accounts staging close failed")
	}
	closed = true

	// The staging pathname must still name the private regular file that was
	// written. A symlink, FIFO, other file or lowered privacy is refused, and
	// only our own staging path is ever removed.
	sourceNow, sourceErr := accountsLstat(stagingPath)
	if sourceErr != nil || !os.SameFile(stagingInfo, sourceNow) ||
		sourceNow.Mode()&os.ModeSymlink != 0 || !sourceNow.Mode().IsRegular() {
		accountsRemove(stagingPath)
		return AccountWriteResult{}, credErr(CodeFileInvalid, "accounts staging file changed during write")
	}
	if err := platform.VerifyPrivateFile(stagingPath); err != nil {
		accountsRemove(stagingPath)
		return AccountWriteResult{}, credErr(CodeFileInvalid, "accounts staging file is not private")
	}

	after, afterErr := accountsLstat(path)
	if beforeErr == nil {
		if afterErr != nil || !os.SameFile(before.Info(), after) || after.Mode()&os.ModeSymlink != 0 || !after.Mode().IsRegular() {
			accountsRemove(stagingPath)
			return AccountWriteResult{}, credErr(CodeFileInvalid, "accounts path changed during write")
		}
	} else if afterErr == nil {
		accountsRemove(stagingPath)
		return AccountWriteResult{}, credErr(CodeFileInvalid, "accounts path appeared during write")
	} else if !errors.Is(afterErr, os.ErrNotExist) {
		accountsRemove(stagingPath)
		return AccountWriteResult{}, afterErr
	}

	// The logical commit point. A client cancellation observed here abandons the
	// staged file and leaves the old file untouched; after this rename the
	// document is committed and ctx must not roll it back.
	if err := ctx.Err(); err != nil {
		accountsRemove(stagingPath)
		return AccountWriteResult{}, err
	}
	if err := accountsRename(stagingPath, path); err != nil {
		accountsRemove(stagingPath)
		return AccountWriteResult{}, credErr(CodeFileInvalid, "accounts file could not be committed")
	}

	result := AccountWriteResult{Committed: true, CommittedAt: time.Now(), Warnings: []string{}}
	if err := syncDir(dir); err != nil {
		result.Warnings = append(result.Warnings, accountsDirSyncWarning)
	}
	return result, nil
}
