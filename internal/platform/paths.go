// Package platform is the single OS-aware boundary for Router-owned paths,
// private files and secrets, and single-instance ownership.
//
// Only this package consults the environment, filesystem permissions or OS
// locks on behalf of the Router. It never reads OpenCode files, contacts a
// network, or starts a service.
package platform

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// LockName is the instance lock file inside the private state directory.
// InitLockName serializes initialization so concurrent initializers cannot
// generate identity material twice.
const (
	LockName     = "lock"
	InitLockName = "init.lock"
)

// Router-owned names inside the private state directory.
const (
	DatabaseName = "router.db"

	SecretDataToken      = "data-token"
	SecretControlToken   = "control-token"
	SecretSessionHMACKey = "session-hmac-key"
)

// Per-secret sizes. Bearer tokens are printable base64url text carrying 256
// bits of entropy so they can be sent as HTTP Authorization values; the session
// HMAC key is raw binary and must never be used as printable text.
const (
	BearerTokenEntropyBytes = 32
	// BearerTokenEncodedBytes is base64.RawURLEncoding.EncodedLen(BearerTokenEntropyBytes).
	BearerTokenEncodedBytes = 43
	SessionHMACKeyBytes     = 32
)

// secretNames is the fixed installation-secret policy. It is an unexported
// array so no importing package can mutate which files initialization creates
// or which pathnames ReadSecret authorizes.
var secretNames = [3]string{SecretDataToken, SecretControlToken, SecretSessionHMACKey}

// Stable platform error codes. Callers switch on Code, never on Detail.
const (
	// CodeStateSecretMissing means a Router database exists while an
	// installation secret is missing or invalid, so identity must not be
	// regenerated.
	CodeStateSecretMissing  = "state_secret_missing"
	CodeUnsafePath          = "platform_unsafe_path"
	CodeInsecurePermissions = "platform_insecure_permissions"
	CodeFileExists          = "platform_file_exists"
	CodeLocked              = "platform_locked"

	// CodeFileTooLarge means a bounded read found more than the caller's
	// limit. The object is not truncated silently.
	CodeFileTooLarge = "platform_file_too_large"

	// CodeMigrationConflict means both the legacy and current data roots
	// exist. Neither side is merged, removed or written.
	CodeMigrationConflict = "platform_migration_conflict"
	// CodeMigrationLocked means a manager, Core or other owner still holds a
	// legacy-root lock. Migration does not kill processes.
	CodeMigrationLocked = "platform_migration_locked"
	// CodeMigrationInflight means the legacy Core reported unfinished data
	// requests. Its normal shutdown is not forced.
	CodeMigrationInflight = "platform_migration_inflight"
	// CodeMigrationIdentity means the legacy Core could not be proven to be
	// the exact instance described by the legacy registration.
	CodeMigrationIdentity = "platform_migration_identity"
	// CodeMigrationStopTimeout means the legacy Core did not finish its normal
	// shutdown within the existing stop budget.
	CodeMigrationStopTimeout = "platform_migration_stop_timeout"
	// CodeMigrationFailed is an atomic rename or correction failure.
	CodeMigrationFailed = "platform_migration_failed"
)

// Error is a platform failure carrying a stable category. Detail never
// contains file content or secret bytes.
type Error struct {
	Code   string
	Detail string
}

func (e *Error) Error() string { return e.Code + ": " + e.Detail }

func platErr(code, format string, args ...any) *Error {
	return &Error{Code: code, Detail: fmt.Sprintf(format, args...)}
}

// Paths are the OS default locations of the Router config file and state dir.
type Paths struct {
	ConfigPath string
	StateDir   string
}

// DefaultPaths returns the current OS's default config path and state dir.
// Explicit --config/--state-dir overrides are applied by the CLI, not here.
func DefaultPaths() (Paths, error) {
	return defaultPaths(runtime.GOOS, os.Getenv, os.UserHomeDir)
}

// LegacyDefaultPaths returns the pre-Sluice defaults. Its only production
// use is the one-time directory migration and identifying processes started
// before the rename; every newly created path comes from DefaultPaths.
func LegacyDefaultPaths() (Paths, error) {
	return legacyDefaultPaths(runtime.GOOS, os.Getenv, os.UserHomeDir)
}

// DefaultGUISettingsPath returns the GUI's private settings file. The bundle
// identifier did not change with the product rename, so only path values inside
// the file, not the file's own location, move.
func DefaultGUISettingsPath() (string, error) {
	return defaultGUISettingsPath(runtime.GOOS, os.Getenv, os.UserHomeDir)
}

// DefaultLogsRoot returns the separate macOS application-log directory. Other
// platforms keep their logs inside the application/state root, so their value
// is empty rather than a second migration unit.
func DefaultLogsRoot() (string, error) {
	return defaultLogsRoot(runtime.GOOS, os.Getenv, os.UserHomeDir)
}

// LegacyDefaultLogsRoot returns the pre-Sluice macOS application-log
// directory. It exists only for the one-time directory migration.
func LegacyDefaultLogsRoot() (string, error) {
	return defaultLogsRootNamed(runtime.GOOS, legacyAppDirNameForOS(runtime.GOOS), os.Getenv, os.UserHomeDir)
}

func defaultLogsRoot(goos string, getenv func(string) string, home func() (string, error)) (string, error) {
	return defaultLogsRootNamed(goos, appDirNameForOS(goos), getenv, home)
}

func defaultLogsRootNamed(goos, appDirName string, getenv func(string) string, home func() (string, error)) (string, error) {
	switch goos {
	case "darwin":
		h, err := home()
		if err != nil || h == "" {
			return "", platErr(CodeUnsafePath, "home directory is not set")
		}
		return filepath.Join(h, "Library", "Logs", appDirName), nil
	case "linux", "windows":
		return "", nil
	default:
		return "", platErr(CodeUnsafePath, "unsupported operating system %q", goos)
	}
}

// defaultPaths is the pure OS/environment mapping behind DefaultPaths.
func defaultPaths(goos string, getenv func(string) string, home func() (string, error)) (Paths, error) {
	return defaultPathsNamed(goos, appDirNameForOS(goos), getenv, home)
}

// legacyDefaultPaths is the pure OS/environment mapping behind
// LegacyDefaultPaths.
func legacyDefaultPaths(goos string, getenv func(string) string, home func() (string, error)) (Paths, error) {
	return defaultPathsNamed(goos, legacyAppDirNameForOS(goos), getenv, home)
}

// defaultPathsNamed applies one directory spelling to the OS's config/state
// locations. Home is resolved lazily and only where the OS semantics need it
// (macOS always; Linux only when an XDG variable is unset; never on Windows).
// The goos argument is only ever the running OS in production; it exists so
// every platform branch is unit-testable on one host.
func defaultPathsNamed(goos, appDirName string, getenv func(string) string, home func() (string, error)) (Paths, error) {
	var cachedHome string
	var cachedErr error
	var resolved bool
	resolveHome := func() (string, error) {
		if !resolved {
			cachedHome, cachedErr = home()
			resolved = true
		}
		return cachedHome, cachedErr
	}

	switch goos {
	case "darwin":
		h, err := resolveHome()
		if err != nil || h == "" {
			return Paths{}, platErr(CodeUnsafePath, "home directory is not set")
		}
		base := filepath.Join(h, "Library", "Application Support", appDirName)
		return Paths{
			ConfigPath: filepath.Join(base, "config.toml"),
			StateDir:   filepath.Join(base, "state"),
		}, nil
	case "linux":
		configHome := getenv("XDG_CONFIG_HOME")
		if configHome == "" {
			h, err := resolveHome()
			if err != nil || h == "" {
				return Paths{}, platErr(CodeUnsafePath, "XDG_CONFIG_HOME and the home directory are both unset")
			}
			configHome = filepath.Join(h, ".config")
		}
		stateHome := getenv("XDG_STATE_HOME")
		if stateHome == "" {
			h, err := resolveHome()
			if err != nil || h == "" {
				return Paths{}, platErr(CodeUnsafePath, "XDG_STATE_HOME and the home directory are both unset")
			}
			stateHome = filepath.Join(h, ".local", "state")
		}
		return Paths{
			ConfigPath: filepath.Join(configHome, appDirName, "config.toml"),
			StateDir:   filepath.Join(stateHome, appDirName),
		}, nil
	case "windows":
		appData := getenv("APPDATA")
		localAppData := getenv("LOCALAPPDATA")
		if appData == "" || localAppData == "" {
			return Paths{}, platErr(CodeUnsafePath, "APPDATA and LOCALAPPDATA must be set")
		}
		return Paths{
			ConfigPath: filepath.Join(appData, appDirName, "config.toml"),
			StateDir:   filepath.Join(localAppData, appDirName, "state"),
		}, nil
	default:
		return Paths{}, platErr(CodeUnsafePath, "unsupported operating system %q", goos)
	}
}

func defaultGUISettingsPath(goos string, getenv func(string) string, home func() (string, error)) (string, error) {
	resolveHome := func() (string, error) {
		h, err := home()
		if err != nil || h == "" {
			return "", platErr(CodeUnsafePath, "home directory is not set")
		}
		return h, nil
	}
	switch goos {
	case "darwin":
		h, err := resolveHome()
		if err != nil {
			return "", err
		}
		return filepath.Join(h, "Library", "Application Support", GUISettingsDirName, GUISettingsFileName), nil
	case "linux":
		configHome := getenv("XDG_CONFIG_HOME")
		if configHome == "" {
			h, err := resolveHome()
			if err != nil {
				return "", platErr(CodeUnsafePath, "XDG_CONFIG_HOME and the home directory are both unset")
			}
			configHome = filepath.Join(h, ".config")
		}
		return filepath.Join(configHome, GUISettingsDirName, GUISettingsFileName), nil
	case "windows":
		appData := getenv("APPDATA")
		if appData == "" {
			return "", platErr(CodeUnsafePath, "APPDATA must be set")
		}
		return filepath.Join(appData, GUISettingsDirName, GUISettingsFileName), nil
	default:
		return "", platErr(CodeUnsafePath, "unsupported operating system %q", goos)
	}
}

// privateSDDL builds the Windows DACL for a Router-owned object: a protected
// DACL granting full control to the current user SID and the SYSTEM principal,
// with inheritance for directories. It is pure so any host can check the
// policy text; applying and verifying it is Windows-only.
func privateSDDL(sid string, isDir bool) string {
	inheritance := ""
	if isDir {
		inheritance = "OICI"
	}
	return fmt.Sprintf("D:P(A;%s;FA;;;%s)(A;%s;FA;;;SY)", inheritance, sid, inheritance)
}

// Windows SECURITY_INFORMATION flags. They live next to the policy they belong
// to so the apply mask is unit-testable on any host; only the Windows
// implementation calls the API.
const (
	ownerSecurityInformation         = 0x00000001
	daclSecurityInformation          = 0x00000004
	protectedDaclSecurityInformation = 0x80000000
)

// normalizeAutoInheritControlBits removes the Windows DACL/SACL "auto-inherited"
// (AI) and "auto-inherit-required" (AR) control tokens from an SDDL string.
// Windows marks a new object's DACL with those control bits when it applies
// inheritance, and the bits remain set on a subsequently protected DACL; they
// grant no access and a protected DACL cannot inherit ACEs regardless of them.
// The Router compares the owner and the concrete ACE list against its exact
// policy, so only those two non-semantic tokens are dropped. The protected
// ("P") token and the per-ACE inherited ("ID") flag are never touched, so an
// unsafe or inherited DACL still fails the exact comparison.
func normalizeAutoInheritControlBits(sddl string) string {
	var b strings.Builder
	b.Grow(len(sddl))
	for i := 0; i < len(sddl); {
		// A component's control tokens immediately follow its "D:"/"S:" label
		// and run until the first ACE or the end of the component.
		if (sddl[i] == 'D' || sddl[i] == 'S') && i+1 < len(sddl) && sddl[i+1] == ':' {
			b.WriteString(sddl[i : i+2])
			i += 2
			for i < len(sddl) && sddl[i] != '(' {
				if strings.HasPrefix(sddl[i:], "AI") || strings.HasPrefix(sddl[i:], "AR") {
					i += 2
					continue
				}
				b.WriteByte(sddl[i])
				i++
			}
			continue
		}
		b.WriteByte(sddl[i])
		i++
	}
	return b.String()
}

// privateApplySecurityInformation is the SECURITY_INFORMATION mask passed when
// applying the Router policy to an object this process just created. It sets the
// current-user owner so the object is not left with the creating token's default
// owner (on an elevated administrator token that default is the Administrators
// group, which the exact owner+DACL check rejects), and it sets the DACL with
// PROTECTED_DACL_SECURITY_INFORMATION because the SDDL "D:P" control bits alone
// do not stop a new object from inheriting parent ACEs when the mask omits the
// protected flag.
func privateApplySecurityInformation() uint32 {
	return ownerSecurityInformation | daclSecurityInformation | protectedDaclSecurityInformation
}

// mkdirChain creates every missing component of path without following
// symlinks. Existing components must be directories; every component this call
// creates receives private permissions. It never uses MkdirAll, so a symlinked
// component can never be silently traversed.
func mkdirChain(path string) error {
	path = filepath.Clean(path)
	var missing []string
	for current := path; ; {
		info, err := os.Lstat(current)
		if err == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				return platErr(CodeUnsafePath, "%s is a symlink", filepath.Base(current))
			}
			if !info.IsDir() {
				return platErr(CodeUnsafePath, "%s is not a directory", filepath.Base(current))
			}
			break
		}
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		missing = append(missing, current)
		parent := filepath.Dir(current)
		if parent == current {
			break
		}
		current = parent
	}
	for i := len(missing) - 1; i >= 0; i-- {
		if err := mkdirPrivate(missing[i]); err != nil {
			if !errors.Is(err, os.ErrExist) {
				return err
			}
			info, lerr := os.Lstat(missing[i])
			if lerr != nil {
				return lerr
			}
			if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
				return platErr(CodeUnsafePath, "%s is not a directory", filepath.Base(missing[i]))
			}
			continue
		}
	}
	return nil
}

// EnsurePrivateDir creates path (including any missing parent chain) as a
// private directory, or verifies that an existing directory is already exactly
// private and owned by the current user. Unsafe objects are rejected, never
// silently chmodded.
func EnsurePrivateDir(path string) error {
	if err := mkdirChain(path); err != nil {
		return err
	}
	_, err := checkPrivateObject(path, true)
	return err
}

// VerifyPrivateDir validates an existing directory against the OS-aware
// private directory policy without creating, chmodding or rewriting it.
func VerifyPrivateDir(path string) error {
	_, err := checkPrivateObject(path, true)
	return err
}

// WritePrivateFile creates path with private permissions and writes data. An
// existing path is never overwritten, including one reached through a symlink.
// A partially written file is removed so no truncated secret survives.
func WritePrivateFile(path string, data []byte) error {
	if _, err := os.Lstat(path); err == nil {
		return platErr(CodeFileExists, "%s already exists", filepath.Base(path))
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if err := privatizeNewObject(path, false); err != nil {
		f.Close()
		os.Remove(path)
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(path)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(path)
		return err
	}
	return nil
}

// CreatePrivateTemp creates a uniquely named staging file in dir and applies
// the OS-aware private-object policy before returning the open file. On Unix
// that is mode 0600; on Windows the current-user owner and protected DACL that
// ReadPrivateFile later requires. The caller owns Close and any cleanup.
func CreatePrivateTemp(dir, pattern string) (*os.File, error) {
	return createPrivateTemp(dir, pattern)
}

// VerifyPrivateFile re-validates path against the same OS-aware private regular
// file policy as ReadPrivateFile, without reading its contents. It is the
// staging-file re-check used immediately before an atomic rename.
func VerifyPrivateFile(path string) error {
	_, err := checkPrivateObject(path, false)
	return err
}

// FileIdentity is a no-follow identity snapshot of an existing filesystem
// object. Info is resolved from the validated descriptor, not lazily from the
// pathname, so replacing the path afterwards cannot change it. On Unix a
// regular file's descriptor stays open until Close, pinning the inode so an
// unlink-and-recreate cannot recycle its identity before a caller compares it
// with os.SameFile.
type FileIdentity struct {
	info   os.FileInfo
	closer io.Closer
}

// Info returns the identity captured when the snapshot was opened.
func (id *FileIdentity) Info() os.FileInfo { return id.info }

// Close releases the pinned descriptor, if this platform keeps one.
func (id *FileIdentity) Close() error {
	if id == nil || id.closer == nil {
		return nil
	}
	return id.closer.Close()
}

// OpenFileIdentity captures the no-follow identity of path. It does not apply
// the private regular-file policy: callers that only need to reject a changed or
// non-regular replacement keep their existing permission behavior. A symlink or
// non-regular path is returned as a snapshot for the caller to reject; Unix
// pins a regular file's inode until Close.
func OpenFileIdentity(path string) (*FileIdentity, error) {
	return openFileIdentity(path)
}

// PrivateFileIdentity captures the stable identity of an existing private
// regular file from a no-follow descriptor. On Unix the descriptor stays open
// until Close so the inode cannot be recycled into a replacement created at the
// same pathname. Callers compare Info with os.SameFile before publishing a
// replacement.
func PrivateFileIdentity(path string) (*FileIdentity, error) {
	return privateFileIdentity(path)
}

// HoldOpenFile keeps an open file's identity referenced after the original
// descriptor is closed. Unix duplicates the descriptor, so a remove-and-recreate
// at the same pathname cannot reuse the inode before the caller rechecks it.
// Windows returns nil: its identity is already resolved from the original
// handle, and a duplicate handle without delete sharing would block the
// replacement the caller must observe. The caller closes a non-nil result.
func HoldOpenFile(f *os.File) (*os.File, error) {
	return holdOpenFile(f)
}

// readBounded reads at most maxBytes bytes from r. One extra byte is read so
// an oversized object is reported instead of silently truncated.
func readBounded(r io.Reader, maxBytes int64) ([]byte, error) {
	if maxBytes < 0 {
		return nil, platErr(CodeFileTooLarge, "negative read limit")
	}
	data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, platErr(CodeFileTooLarge, "object exceeds %d bytes", maxBytes)
	}
	return data, nil
}

// EnsureState prepares stateDir for a Router instance: the private directory
// and every missing installation secret. Existing secrets are validated, never
// overwritten, and the data and control bearer tokens must always differ so the
// two planes never share an authorization value. A database that already exists
// pins session identity, so a missing, invalid or non-distinct secret fails
// closed with CodeStateSecretMissing and is never regenerated. An OS
// initialization lock serializes concurrent initializers and re-checks the
// database inside the critical section.
func EnsureState(stateDir string) error {
	if err := EnsurePrivateDir(stateDir); err != nil {
		return err
	}
	release, err := acquireInitLock(stateDir)
	if err != nil {
		return err
	}
	defer release()

	dbExists, err := pathExists(filepath.Join(stateDir, DatabaseName))
	if err != nil {
		return err
	}
	if dbExists {
		values := make(map[string][]byte, len(secretNames))
		for _, name := range secretNames {
			value, err := readValidatedSecret(stateDir, name)
			if err != nil {
				return platErr(CodeStateSecretMissing, "%s exists but %s is invalid or missing", DatabaseName, name)
			}
			values[name] = value
		}
		if bytes.Equal(values[SecretDataToken], values[SecretControlToken]) {
			return platErr(CodeStateSecretMissing, "%s exists but %s and %s are identical", DatabaseName, SecretDataToken, SecretControlToken)
		}
		return nil
	}
	return provisionSecrets(stateDir, generateSecret)
}

// maxSecretGenerationAttempts bounds the regeneration of a not-yet-persisted
// bearer candidate that keeps colliding with a persisted token. A 256-bit
// collision is effectively impossible, so one attempt always suffices in
// production; the bound only turns a pathological generator into a clean
// fail-closed error instead of an infinite loop.
const maxSecretGenerationAttempts = 8

// provisionSecrets creates every missing installation secret in stateDir.
// generate is passed as a parameter (production passes generateSecret) so the
// initialization collision path is unit-testable with a deterministic
// generator; it is not a package-level random seam. It first preflights every
// existing secret, failing closed on an invalid or non-distinct persisted state
// before writing anything, then provisions the missing files collision-checked
// against the complete existing bearer set. Existing secrets are never
// overwritten.
func provisionSecrets(stateDir string, generate func(name string) ([]byte, error)) error {
	persistedTokens := make(map[string][]byte, 2)
	missing := make([]string, 0, len(secretNames))
	for _, name := range secretNames {
		path := filepath.Join(stateDir, name)
		exists, err := pathExists(path)
		if err != nil {
			return err
		}
		if !exists {
			missing = append(missing, name)
			continue
		}
		value, err := readValidatedSecret(stateDir, name)
		if err != nil {
			return err
		}
		if isBearerToken(name) {
			persistedTokens[name] = value
		}
	}
	if len(persistedTokens) == 2 && bytes.Equal(persistedTokens[SecretDataToken], persistedTokens[SecretControlToken]) {
		return platErr(CodeStateSecretMissing, "%s and %s must differ", SecretDataToken, SecretControlToken)
	}
	for _, name := range missing {
		value, err := generateMissingSecret(name, persistedTokens, generate)
		if err != nil {
			return err
		}
		if err := WritePrivateFile(filepath.Join(stateDir, name), value); err != nil {
			return err
		}
		if isBearerToken(name) {
			persistedTokens[name] = value
		}
	}
	return nil
}

// generateMissingSecret generates a fresh value for name. A bearer token is
// regenerated while it collides with an already-persisted bearer token, so a
// theoretical collision only replaces the not-yet-persisted candidate and never
// rotates an existing secret. The HMAC key keeps its raw 32-byte behavior.
func generateMissingSecret(name string, persistedTokens map[string][]byte, generate func(name string) ([]byte, error)) ([]byte, error) {
	if !isBearerToken(name) {
		return generate(name)
	}
	for attempt := 0; attempt < maxSecretGenerationAttempts; attempt++ {
		value, err := generate(name)
		if err != nil {
			return nil, err
		}
		if !collidesWithBearerToken(value, persistedTokens) {
			return value, nil
		}
	}
	return nil, platErr(CodeStateSecretMissing, "%s could not be generated distinct from the other bearer token", name)
}

// collidesWithBearerToken reports whether value duplicates any persisted bearer
// token. Only bearer tokens are tracked, so HMAC distinctness is unchanged.
func collidesWithBearerToken(value []byte, persistedTokens map[string][]byte) bool {
	for _, existing := range persistedTokens {
		if bytes.Equal(value, existing) {
			return true
		}
	}
	return false
}

// isBearerToken reports whether name is one of the two authorization tokens
// that must never be equal.
func isBearerToken(name string) bool {
	return name == SecretDataToken || name == SecretControlToken
}

// generateSecret produces a fresh installation secret for name. Bearer tokens
// are printable raw-base64url text over 256 bits of entropy so they are always
// valid HTTP Authorization values; the session HMAC key stays raw binary.
func generateSecret(name string) ([]byte, error) {
	switch name {
	case SecretDataToken, SecretControlToken:
		raw := make([]byte, BearerTokenEntropyBytes)
		if _, err := rand.Read(raw); err != nil {
			return nil, err
		}
		encoded := make([]byte, base64.RawURLEncoding.EncodedLen(len(raw)))
		base64.RawURLEncoding.Encode(encoded, raw)
		return encoded, nil
	case SecretSessionHMACKey:
		raw := make([]byte, SessionHMACKeyBytes)
		if _, err := rand.Read(raw); err != nil {
			return nil, err
		}
		return raw, nil
	default:
		return nil, platErr(CodeUnsafePath, "unknown secret %q", name)
	}
}

// validateSecretValue applies the per-secret content policy to a value that was
// read from a secret file. It is the single validator used by both existing
// state validation and ReadSecret.
func validateSecretValue(name string, value []byte) error {
	switch name {
	case SecretDataToken, SecretControlToken:
		if len(value) != BearerTokenEncodedBytes {
			return platErr(CodeStateSecretMissing, "%s has an invalid encoded length", name)
		}
		decoded, err := base64.RawURLEncoding.DecodeString(string(value))
		if err != nil || len(decoded) != BearerTokenEntropyBytes {
			return platErr(CodeStateSecretMissing, "%s is not a valid bearer token", name)
		}
		return nil
	case SecretSessionHMACKey:
		if len(value) != SessionHMACKeyBytes {
			return platErr(CodeStateSecretMissing, "%s is not %d bytes", name, SessionHMACKeyBytes)
		}
		return nil
	default:
		return platErr(CodeUnsafePath, "unknown secret %q", name)
	}
}

// secretMaxBytes is the largest encoded size a Router installation secret may
// have, used to bound every secret read before validation.
func secretMaxBytes(name string) int64 {
	switch name {
	case SecretDataToken, SecretControlToken:
		return BearerTokenEncodedBytes
	case SecretSessionHMACKey:
		return SessionHMACKeyBytes
	default:
		return 0
	}
}

// readValidatedSecret reads one pre-existing secret through the no-follow
// descriptor/handle and applies the per-secret content policy. Symlinks are
// never followed and a malformed file is never overwritten.
func readValidatedSecret(stateDir, name string) ([]byte, error) {
	value, err := ReadPrivateFile(filepath.Join(stateDir, name), secretMaxBytes(name))
	if err != nil {
		return nil, err
	}
	if err := validateSecretValue(name, value); err != nil {
		return nil, err
	}
	return value, nil
}

// ReadSecret returns one Router installation secret. The fixed name is
// authorized first, then the object is validated and read through a single
// no-follow descriptor/handle so the returned bytes always come from the object
// that was checked. Bearer token bytes are printable base64url text; the
// session HMAC key is raw binary. An absent or malformed secret reports
// CodeStateSecretMissing so callers never treat empty bytes as a usable key.
func ReadSecret(stateDir, name string) ([]byte, error) {
	if !isSecretName(name) {
		return nil, platErr(CodeUnsafePath, "unknown secret %q", name)
	}
	path := filepath.Join(stateDir, name)
	value, err := ReadPrivateFile(path, secretMaxBytes(name))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, platErr(CodeStateSecretMissing, "%s is missing", name)
		}
		var perr *Error
		if errors.As(err, &perr) && perr.Code == CodeFileTooLarge {
			return nil, platErr(CodeStateSecretMissing, "%s is not the expected size", name)
		}
		return nil, err
	}
	if err := validateSecretValue(name, value); err != nil {
		return nil, err
	}
	return value, nil
}

func isSecretName(name string) bool {
	for _, candidate := range secretNames {
		if candidate == name {
			return true
		}
	}
	return false
}

func pathExists(path string) (bool, error) {
	_, err := os.Lstat(path)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, err
}
