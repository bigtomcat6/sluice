package credentials

import (
	"crypto/sha256"
	"encoding/hex"
)

// ValidAccountKey applies the common account boundary to every credential source,
// without changing the legacy non-account Authorization utility's wider limit.
func ValidAccountKey(key string) bool {
	return len(key) >= 1 && len(key) <= maxAccountKeyBytes && ValidKey(key)
}

// CredentialDigest is a non-reversible fingerprint of a locally stored managed
// key. It lets a publication fence an already-admitted target when the key
// rotates without changing the credential reference; it never carries the
// value itself.
func CredentialDigest(value string) string {
	if value == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

// resolveManaged is the managed_local resolver. Ref.Path is the absolute private
// router.json path and Ref.ProviderID is the provider ID. It strictly rereads the
// file on every call, matches the ID exactly and returns only that account's
// locally stored api key. There is no cache and no fallback to an env, file or
// OpenCode source.
func resolveManaged(ref Ref) (string, error) {
	if ref.Path == "" {
		return "", credErr(CodeMissing, "managed accounts path is empty")
	}
	if ref.ProviderID == "" {
		return "", credErr(CodeMissing, "managed account id is empty")
	}
	doc, err := ReadRouter(ref.Path)
	if err != nil {
		return "", err
	}
	for _, acc := range doc.Providers {
		if acc.ID != ref.ProviderID {
			continue
		}
		if acc.Auth.Type != AuthTypeAPI {
			// opencode and env accounts keep their own source identity and are
			// compiled to those reference kinds; managed_local never borrows
			// them.
			return "", credErr(CodeTypeNotSupported, "managed account does not store a local api key")
		}
		if !ValidAccountKey(acc.Auth.Key) {
			return "", credErr(CodeFileInvalid, "managed account key is invalid")
		}
		return acc.Auth.Key, nil
	}
	return "", credErr(CodeMissing, "managed account id is not present")
}
