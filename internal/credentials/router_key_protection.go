package credentials

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"sluice/internal/platform"
)

const (
	// CredentialKeyFileName is the private 32-byte AES-256 master key inside
	// the state directory. It is created only by an explicit protect migration
	// and is never regenerated for existing protected content.
	CredentialKeyFileName = "credential-key"

	// credentialKeyBytes is the exact AES-256 key size. A file of any other
	// size is malformed and must never be replaced implicitly.
	credentialKeyBytes = 32

	// routerKeyProtectionMode is the only protected router credential format.
	// It is authenticated together with every sealed key, so a ciphertext from
	// another mode or master can never be accepted.
	routerKeyProtectionMode = "aes-256-gcm-v1"

	// routerAuthKeyTokenPrefix versions the opaque auth.key_enc envelope.
	routerAuthKeyTokenPrefix = "v1:"

	// The marker and per-key AAD values domain-separate the two seal uses and
	// bind each auth ciphertext to its provider ID.
	routerKeyProtectionAAD = "model-router/router/key-protection/aes-256-gcm-v1"
	routerAuthKeyAADPrefix = "model-router/router/auth-key/aes-256-gcm-v1\x00"

	// routerKeyStageName is the reserved same-directory unprotect staging
	// file. It holds plaintext for one atomic rename, so a leftover must be
	// removed by CleanupRouterKeyStage rather than promoted.
	routerKeyStageName = ".router-key-stage.tmp"

	// credentialKeyTempPattern names private master-key staging files. An
	// interrupted protect can leave one; CleanupRouterKeyStage removes it.
	credentialKeyTempPattern = ".credential-key-*.tmp"
)

// RouterKeyProtection is the authenticated root marker that tells the loader a
// document's inline API keys are sealed. Mode names the AEAD format and Seal is
// a sealed confirmation value, so a protected document with no credentials
// still fails closed under a wrong master key.
type RouterKeyProtection struct {
	Mode string `json:"mode"`
	Seal string `json:"seal"`
}

func routerCredentialKeyPath(stateDir string) string {
	return filepath.Join(stateDir, CredentialKeyFileName)
}

// readRouterCredentialKey reads the exact private master key. A missing file
// is reported as os.ErrNotExist so callers can distinguish an absent key from
// an unusable one; every other failure is final.
func readRouterCredentialKey(stateDir string) ([]byte, error) {
	raw, err := platform.ReadPrivateFile(routerCredentialKeyPath(stateDir), credentialKeyBytes)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, os.ErrNotExist
		}
		return nil, mapSourceError(err)
	}
	if len(raw) != credentialKeyBytes {
		return nil, credErr(CodeFileInvalid, "credential key has an invalid size")
	}
	return raw, nil
}

func newRouterKeyAEAD(master []byte) (cipher.AEAD, error) {
	if len(master) != credentialKeyBytes {
		return nil, credErr(CodeFileInvalid, "credential key has an invalid size")
	}
	block, err := aes.NewCipher(master)
	if err != nil {
		return nil, credErr(CodeFileInvalid, "credential key is not usable")
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, credErr(CodeFileInvalid, "credential key is not usable")
	}
	return aead, nil
}

// sealRouterToken returns a fresh random-nonce AEAD token. The token carries
// the version prefix, nonce and ciphertext/tag; no secret is logged.
func sealRouterToken(master, plaintext, aad []byte) (string, error) {
	aead, err := newRouterKeyAEAD(master)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", credErr(CodeFileInvalid, "credential seal could not be randomized")
	}
	sealed := aead.Seal(nonce, nonce, plaintext, aad)
	return routerAuthKeyTokenPrefix + base64.RawURLEncoding.EncodeToString(sealed), nil
}

func openRouterToken(master []byte, token string, aad []byte) ([]byte, error) {
	if !strings.HasPrefix(token, routerAuthKeyTokenPrefix) {
		return nil, credErr(CodeFileInvalid, "credential seal has an unsupported format")
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(token, routerAuthKeyTokenPrefix))
	if err != nil {
		return nil, credErr(CodeFileInvalid, "credential seal is not valid")
	}
	aead, err := newRouterKeyAEAD(master)
	if err != nil {
		return nil, err
	}
	if len(raw) <= aead.NonceSize() {
		return nil, credErr(CodeFileInvalid, "credential seal is not valid")
	}
	plaintext, err := aead.Open(nil, raw[:aead.NonceSize()], raw[aead.NonceSize():], aad)
	if err != nil {
		return nil, credErr(CodeFileInvalid, "credential seal did not authenticate")
	}
	return plaintext, nil
}

func routerAuthKeyAAD(providerID string) []byte {
	return []byte(routerAuthKeyAADPrefix + providerID)
}

func sealRouterKeyProtection(master []byte) (string, error) {
	return sealRouterToken(master, []byte(routerKeyProtectionMode), []byte(routerKeyProtectionAAD))
}

func verifyRouterKeyProtection(marker RouterKeyProtection, master []byte) error {
	if marker.Mode != routerKeyProtectionMode {
		return credErr(CodeFileInvalid, "credential protection mode is not supported")
	}
	plaintext, err := openRouterToken(master, marker.Seal, []byte(routerKeyProtectionAAD))
	if err != nil {
		return err
	}
	if string(plaintext) != routerKeyProtectionMode {
		return credErr(CodeFileInvalid, "credential protection marker did not authenticate")
	}
	return nil
}

// applyRouterKeyProtection converts the serialized protected spelling into the
// runtime representation: plaintext Key plus the exact KeyEnc token. readMaster
// is nil for public parsing, which cannot resolve the state-directory key and
// therefore refuses protected content instead of guessing.
func applyRouterKeyProtection(doc *RouterDocument, version int, readMaster func() ([]byte, error)) error {
	if doc.KeyProtection == nil {
		for i := range doc.Providers {
			if doc.Providers[i].Auth.KeyEnc != "" {
				return routerError(fmt.Sprintf("providers[%d].auth", i), "encrypted credential requires key_protection")
			}
		}
		return nil
	}
	if version != RouterVersionCurrent && version != RouterVersionInstances {
		return routerError("key_protection", "requires router version 6 or 7")
	}
	if readMaster == nil {
		return routerError("key_protection", "requires the state-directory reader")
	}
	master, err := readMaster()
	if err != nil {
		return routerError("key_protection", "credential key is missing or unreadable")
	}
	if err := verifyRouterKeyProtection(*doc.KeyProtection, master); err != nil {
		return routerError("key_protection", "protection marker is invalid")
	}
	for i := range doc.Providers {
		auth := &doc.Providers[i].Auth
		if auth.Type != AuthTypeAPI {
			continue
		}
		if auth.KeyEnc == "" {
			return routerError(fmt.Sprintf("providers[%d].auth", i), "protected credential is missing key_enc")
		}
		plaintext, err := openRouterToken(master, auth.KeyEnc, routerAuthKeyAAD(doc.Providers[i].ID))
		if err != nil {
			return routerError(fmt.Sprintf("providers[%d].auth", i), "encrypted credential is invalid")
		}
		auth.Key = string(plaintext)
	}
	return nil
}

// plaintextRouterDocument removes protected metadata for validation paths that
// run without a master key. The decrypted Key values remain, so every ordinary
// auth check still sees the real credential.
func plaintextRouterDocument(doc RouterDocument) RouterDocument {
	plain := doc
	plain.KeyProtection = nil
	plain.Providers = slices.Clone(doc.Providers)
	for i := range plain.Providers {
		plain.Providers[i].Auth.KeyEnc = ""
	}
	return plain
}

// restoreRouterKeyProtection reattaches the marker and exact ciphertext to a
// document that was validated through its plaintext projection. Matching is by
// provider ID and the full plaintext auth shape, so a normalized or replaced
// key is never paired with another credential's ciphertext.
func restoreRouterKeyProtection(parsed, source RouterDocument) RouterDocument {
	if source.KeyProtection == nil {
		return parsed
	}
	marker := *source.KeyProtection
	parsed.KeyProtection = &marker
	byID := make(map[string]RouterAuth, len(source.Providers))
	for _, provider := range source.Providers {
		byID[provider.ID] = provider.Auth
	}
	for i := range parsed.Providers {
		auth := &parsed.Providers[i].Auth
		original, ok := byID[parsed.Providers[i].ID]
		if !ok || original.Type != auth.Type || original.Key != auth.Key ||
			original.Ref != auth.Ref || original.Env != auth.Env {
			continue
		}
		auth.KeyEnc = original.KeyEnc
	}
	return parsed
}

// requireSealedRouterAuths enforces that a protected document is complete
// before it can be encoded. Every API auth must carry a token; references stay
// references and must not.
func requireSealedRouterAuths(doc RouterDocument) error {
	if doc.KeyProtection == nil {
		for i := range doc.Providers {
			if doc.Providers[i].Auth.KeyEnc != "" {
				return routerError(fmt.Sprintf("providers[%d].auth", i), "encrypted credential requires key_protection")
			}
		}
		return nil
	}
	if doc.Version != RouterVersionCurrent && doc.Version != RouterVersionInstances {
		return routerError("key_protection", "requires router version 6 or 7")
	}
	for i := range doc.Providers {
		auth := doc.Providers[i].Auth
		if auth.Type != AuthTypeAPI {
			if auth.KeyEnc != "" {
				return routerError(fmt.Sprintf("providers[%d].auth", i), "only api credentials may be encrypted")
			}
			continue
		}
		if auth.KeyEnc == "" {
			return routerError(fmt.Sprintf("providers[%d].auth", i), "protected credential is not sealed")
		}
	}
	return nil
}

// sealRouterDocumentKeys seals every inline API key and writes the root marker
// with fresh nonces. It is called only by the explicit protect migration after
// the plaintext document was fully validated.
func sealRouterDocumentKeys(doc RouterDocument, master []byte) (RouterDocument, error) {
	if doc.Version != RouterVersionCurrent && doc.Version != RouterVersionInstances {
		return RouterDocument{}, routerError("version", "requires version 6 or 7")
	}
	next := doc
	next.Providers = slices.Clone(doc.Providers)
	for i := range next.Providers {
		auth := &next.Providers[i].Auth
		if auth.Type != AuthTypeAPI {
			if auth.KeyEnc != "" {
				return RouterDocument{}, routerError(fmt.Sprintf("providers[%d].auth", i), "only api credentials may be encrypted")
			}
			continue
		}
		if !ValidAccountKey(auth.Key) {
			return RouterDocument{}, routerError(fmt.Sprintf("providers[%d].auth", i), "invalid credential reference")
		}
		token, err := sealRouterToken(master, []byte(auth.Key), routerAuthKeyAAD(next.Providers[i].ID))
		if err != nil {
			return RouterDocument{}, routerError(fmt.Sprintf("providers[%d].auth", i), "credential could not be sealed")
		}
		auth.KeyEnc = token
	}
	seal, err := sealRouterKeyProtection(master)
	if err != nil {
		return RouterDocument{}, routerError("key_protection", "protection marker could not be sealed")
	}
	next.KeyProtection = &RouterKeyProtection{Mode: routerKeyProtectionMode, Seal: seal}
	return next, nil
}

// SealRouterCandidateKeys is the live-write seam. A protected candidate gets a
// fresh ciphertext for each new or changed plaintext API key; already sealed
// keys, references and unrelated fields keep their exact bytes. It is a no-op
// for an unprotected document and never creates a master key. Callers must run
// it after building the candidate and before RouterWriteDigest or a write.
func SealRouterCandidateKeys(doc RouterDocument, stateDir string) (RouterDocument, error) {
	if doc.KeyProtection == nil {
		return doc, nil
	}
	if stateDir == "" {
		return RouterDocument{}, routerError("key_protection", "credential key state directory is empty")
	}
	if doc.Version != RouterVersionCurrent && doc.Version != RouterVersionInstances {
		return RouterDocument{}, routerError("key_protection", "requires router version 6 or 7")
	}
	master, err := readRouterCredentialKey(stateDir)
	if err != nil {
		return RouterDocument{}, routerError("key_protection", "credential key is missing or unreadable")
	}
	if err := verifyRouterKeyProtection(*doc.KeyProtection, master); err != nil {
		return RouterDocument{}, routerError("key_protection", "protection marker is invalid")
	}
	next := doc
	next.Providers = slices.Clone(doc.Providers)
	for i := range next.Providers {
		auth := &next.Providers[i].Auth
		if auth.KeyEnc != "" {
			continue
		}
		if auth.Type != AuthTypeAPI {
			continue
		}
		if !ValidAccountKey(auth.Key) {
			return RouterDocument{}, routerError(fmt.Sprintf("providers[%d].auth", i), "invalid credential reference")
		}
		token, err := sealRouterToken(master, []byte(auth.Key), routerAuthKeyAAD(next.Providers[i].ID))
		if err != nil {
			return RouterDocument{}, routerError(fmt.Sprintf("providers[%d].auth", i), "credential could not be sealed")
		}
		auth.KeyEnc = token
	}
	return next, nil
}

// CleanupRouterKeyStage removes a reserved unprotect staging file and any
// private master-key staging file left by an interrupted run. It never
// promotes a stage: an existing router.json is the only live document.
func CleanupRouterKeyStage(stateDir string) error {
	removed := false
	stage := filepath.Join(stateDir, routerKeyStageName)
	info, err := os.Lstat(stage)
	switch {
	case err == nil:
		if info.IsDir() {
			return credErr(CodeFileInvalid, "encrypted key staging path is not a file")
		}
		if err := os.Remove(stage); err != nil {
			return err
		}
		removed = true
	case !errors.Is(err, os.ErrNotExist):
		return err
	}
	entries, err := os.ReadDir(stateDir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, ".credential-key-") || !strings.HasSuffix(name, ".tmp") || entry.IsDir() {
			continue
		}
		if err := os.Remove(filepath.Join(stateDir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		removed = true
	}
	if !removed {
		return nil
	}
	return platform.SyncDirectory(stateDir)
}

// ensureRouterCredentialKey reuses a valid master key, including one left by an
// interrupted protect, and creates a new one only when the path is absent.
// A malformed file is never replaced.
func ensureRouterCredentialKey(stateDir string) ([]byte, error) {
	key, err := readRouterCredentialKey(stateDir)
	if err == nil {
		// A retry can reuse a key whose link was created by an interrupted
		// protect before the state-directory entry was confirmed durable. Sync
		// it again before router.json may reference it; this writes nothing.
		if err := syncRouterKeyDir(stateDir); err != nil {
			return nil, credErr(CodeFileInvalid, "credential key directory could not be synced")
		}
		return key, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	key = make([]byte, credentialKeyBytes)
	if _, err := rand.Read(key); err != nil {
		return nil, credErr(CodeFileInvalid, "credential key could not be generated")
	}
	path := routerCredentialKeyPath(stateDir)
	f, err := platform.CreatePrivateTemp(stateDir, credentialKeyTempPattern)
	if err != nil {
		return nil, err
	}
	temp := f.Name()
	fail := func() {
		f.Close()
		os.Remove(temp)
	}
	if _, err := f.Write(key); err != nil {
		fail()
		return nil, credErr(CodeFileInvalid, "credential key staging write failed")
	}
	if err := f.Sync(); err != nil {
		fail()
		return nil, credErr(CodeFileInvalid, "credential key staging sync failed")
	}
	if err := f.Close(); err != nil {
		os.Remove(temp)
		return nil, credErr(CodeFileInvalid, "credential key staging close failed")
	}
	if err := platform.VerifyPrivateFile(temp); err != nil {
		os.Remove(temp)
		return nil, err
	}
	// A hard link publishes the fully synced inode without ever replacing an
	// existing key. A concurrent creator wins; its key is reused only if valid.
	if err := os.Link(temp, path); err != nil {
		os.Remove(temp)
		if !errors.Is(err, os.ErrExist) {
			return nil, credErr(CodeFileInvalid, "credential key could not be published")
		}
		existing, readErr := readRouterCredentialKey(stateDir)
		if readErr != nil {
			return nil, readErr
		}
		// The concurrent creator may not have confirmed its link yet. Sync
		// again before router.json may reference this reused key.
		if err := syncRouterKeyDir(stateDir); err != nil {
			return nil, credErr(CodeFileInvalid, "credential key directory could not be synced")
		}
		return existing, nil
	}
	// The link must be durable before router.json may reference the key.
	if err := platform.SyncDirectory(stateDir); err != nil {
		// The caller aborts without writing router.json. Leaving the synced key
		// in place lets a retry reuse it instead of replacing a valid file.
		return nil, credErr(CodeFileInvalid, "credential key directory could not be synced")
	}
	// A leftover temp is private and removable; failure here must not undo the
	// already durable key.
	_ = os.Remove(temp)
	return key, nil
}

// newRouterKeyStage creates the exact reserved unprotect staging file with the
// OS-aware private policy already applied. The atomic writer owns its content
// and cleanup.
func newRouterKeyStage(dir string) (accountsTempFile, error) {
	stage := filepath.Join(dir, routerKeyStageName)
	if err := platform.WritePrivateFile(stage, nil); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(stage, os.O_RDWR, 0)
	if err != nil {
		os.Remove(stage)
		return nil, err
	}
	return accountsStagingFile{f}, nil
}

// The migration writer and its confirmation use the same OS-aware directory
// flush. In particular, Windows cannot flush the legacy read-only handle.
var syncRouterKeyDir = platform.SyncDirectory

// errRouterKeyDurabilityUnconfirmed is the fixed safe failure for a conversion
// whose rename committed but whose state-directory sync could not be confirmed.
// It never carries a key, path or document content. The committed document is
// never rolled back; rerunning the same conversion retries the sync.
var errRouterKeyDurabilityUnconfirmed = errors.New(
	"router key state is committed but its directory entry is not durable; rerun the same conversion to confirm durability")

// confirmRouterKeyDurability retries the state-directory sync that the atomic
// writer performs after its rename. That writer fsyncs the staged file before
// rename, so only the directory entry is unconfirmed; router.json and the
// credential-key share the state directory, so one sync covers both. This is
// also the retry path for an already-converted document, which must confirm
// durability instead of returning without syncing.
func confirmRouterKeyDurability(stateDir string) error {
	if err := syncRouterKeyDir(stateDir); err != nil {
		return errRouterKeyDurabilityUnconfirmed
	}
	return nil
}

// finishRouterKeyMigration keeps cancellation and pre-rename failures on the
// ordinary error path. A committed rename with a directory-sync warning is
// retried once through the same owner; only a still-unconfirmed sync becomes
// the fixed durability error.
func finishRouterKeyMigration(stateDir string, result AccountWriteResult, err error) error {
	if err != nil {
		return err
	}
	if len(result.Warnings) == 0 {
		return nil
	}
	return confirmRouterKeyDurability(stateDir)
}

// encodeRouterKeyMigrationDocument is the crypto-only rewrite encoding used by
// MigrateRouterKeys. The document was already accepted by load validation, and
// the migration changes only credential spelling and the root marker. Applying
// save-time reference validation here would reject load-compatible states such
// as a dangling route provider with a viable fallback; ordinary writes remain
// strict through encodeRouterDocument. One credential spelling and the reader's
// byte bound are still enforced because the result must be readable again.
func encodeRouterKeyMigrationDocument(doc RouterDocument) ([]byte, error) {
	if err := requireSealedRouterAuths(doc); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		return nil, routerError("router", "could not encode")
	}
	if len(raw) > maxAccountsFileBytes {
		return nil, routerError("router", "must be bounded strict JSON")
	}
	return raw, nil
}

// MigrateRouterKeys is the explicit offline protect/unprotect conversion. The
// caller holds the state-directory lock. Protect seals the current v6/v7
// plaintext document and creates the master key only when absent; unprotect
// writes the full plaintext document back through a reserved staging name and
// retains the master key. A rerun of an already-converted document confirms
// the committed directory entry is durable.
func MigrateRouterKeys(ctx context.Context, stateDir string, protect bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if stateDir == "" {
		return credErr(CodeFileInvalid, "router state directory is empty")
	}
	if err := CleanupRouterKeyStage(stateDir); err != nil {
		return err
	}
	path := filepath.Join(stateDir, "router.json")
	doc, _, err := ReadRouterSnapshot(path)
	if err != nil {
		return err
	}
	if doc.Version != RouterVersionCurrent && doc.Version != RouterVersionInstances {
		return credErr(CodeFileInvalid, "router keys require version 6 or 7")
	}
	createTemp := newAccountsTemp
	if protect {
		if doc.KeyProtection != nil {
			return confirmRouterKeyDurability(stateDir)
		}
		master, err := ensureRouterCredentialKey(stateDir)
		if err != nil {
			return err
		}
		doc, err = sealRouterDocumentKeys(doc, master)
		if err != nil {
			return err
		}
	} else {
		if doc.KeyProtection == nil {
			return confirmRouterKeyDurability(stateDir)
		}
		doc.KeyProtection = nil
		doc.Providers = slices.Clone(doc.Providers)
		for i := range doc.Providers {
			doc.Providers[i].Auth.KeyEnc = ""
		}
		createTemp = newRouterKeyStage
	}
	raw, err := encodeRouterKeyMigrationDocument(doc)
	if err != nil {
		return err
	}
	result, err := writeAccountsAtomicWithTemp(ctx, path, raw, createTemp, syncRouterKeyDir)
	return finishRouterKeyMigration(stateDir, result, err)
}
