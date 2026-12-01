package app

import (
	"crypto/rand"
	"encoding/hex"
	"os"
	"path/filepath"
	"runtime"
	"slices"

	"sluice/internal/configured"
	"sluice/internal/credentials"
)

// accountsFileName is read only by explicit schema-3 migration.
const accountsFileName = "accounts.json"

// accountsPathFor resolves the migration source without making it a runtime store.
func accountsPathFor(stateDir string) (string, error) {
	return ensureAbsPath(filepath.Join(stateDir, accountsFileName))
}

// accountMetadata builds key-free provider metadata. Paths point at router.json
// (managed API auth) or the explicit OpenCode source; no key is resolved here.
func accountMetadata(accounts []credentials.Account, accountsPath, opencodeAuthPath string) []configured.AccountMetadata {
	out := make([]configured.AccountMetadata, 0, len(accounts))
	for _, a := range accounts {
		out = append(out, configured.AccountMetadata{
			ID:                      a.ID,
			Provider:                a.Provider,
			AuthType:                a.Auth.Type,
			OpenCodeRef:             a.Auth.Ref,
			Credential:              accountCredentialRef(a, accountsPath, opencodeAuthPath),
			OpenRouterQuantizations: slices.Clone(a.OpenRouterQuantizations),
		})
	}
	return out
}

func accountCredentialRef(a credentials.Account, accountsPath, opencodeAuthPath string) credentials.Ref {
	switch a.Auth.Type {
	case credentials.AuthTypeAPI:
		return credentials.Ref{Kind: credentials.KindManagedLocal, Path: accountsPath, ProviderID: a.ID}
	case credentials.AuthTypeOpenCode:
		return credentials.Ref{Kind: credentials.KindOpenCode, Path: opencodeAuthPath, ProviderID: a.Auth.Ref}
	case credentials.AuthTypeEnv:
		return credentials.Ref{Kind: credentials.KindEnv, Env: a.Auth.Env}
	default:
		return credentials.Ref{}
	}
}

// opencodeAuthPath is the default OpenCode auth.json location used to compile
// an OpenCode account reference. It resolves only a path; it never reads a key.
func opencodeAuthPath() string {
	home := os.Getenv("XDG_DATA_HOME")
	if home == "" {
		if userHome, err := os.UserHomeDir(); err == nil {
			home = filepath.Join(userHome, ".local", "share")
		}
	}
	if home == "" {
		return ""
	}
	path := filepath.Join(home, "opencode", "auth.json")
	if !credentials.ValidReferenceText(path, 4096) || credentials.CredentialPathReason(path, runtime.GOOS == "windows") != "" {
		return ""
	}
	return path
}

// randomViewRevision returns the initial View identity: 64 lowercase hex
// characters that carry no key material.
func randomViewRevision() (string, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}

func hash64(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, b := range []byte(s) {
		if !(b >= '0' && b <= '9' || b >= 'a' && b <= 'f') {
			return false
		}
	}
	return true
}
