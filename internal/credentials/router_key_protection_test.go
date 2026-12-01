package credentials

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"sluice/internal/platform"
	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
)

// keyProtectionSyntheticKey is used only in isolated temporary documents. No
// test prints it or forwards it through a failure message.
const keyProtectionSyntheticKey = "synthetic-provider-key-0001"

func keyProtectionPreset() *string {
	preset := "deepseek"
	return &preset
}

func keyProtectionTestDocument() RouterDocument {
	preset := keyProtectionPreset()
	return RouterDocument{
		Version: RouterVersionCurrent,
		Models:  []RouterModel{{ID: "m", ContextLimit: 8192, OutputLimit: 1024}},
		Providers: []RouterProvider{
			{ID: "api", Preset: preset, Protocol: protocol.OpenAIChat,
				Auth:   RouterAuth{Type: AuthTypeAPI, Key: keyProtectionSyntheticKey},
				Models: []RouterProviderModel{{Model: "m"}}},
			{ID: "env", Preset: preset, Protocol: protocol.OpenAIChat,
				Auth:   RouterAuth{Type: AuthTypeEnv, Env: "SYNTHETIC_ROUTER_KEY"},
				Models: []RouterProviderModel{{Model: "m"}}},
			{ID: "oc", Preset: preset, Protocol: protocol.OpenAIChat,
				Auth:   RouterAuth{Type: AuthTypeOpenCode, Ref: "synthetic-entry"},
				Models: []RouterProviderModel{{Model: "m"}}},
		},
		Links: []RouterLink{{
			ID: "work", Models: []string{"m"}, Model: "m", Attempts: 1,
			Route: []routepolicy.Card{{Provider: "api"}},
		}},
		Retired: RouterRetired{Providers: []string{}},
	}
}

func writeKeyProtectionRouter(t *testing.T, dir string, doc RouterDocument) string {
	t.Helper()
	path := filepath.Join(dir, "router.json")
	if _, err := WriteRouterContext(context.Background(), path, doc); err != nil {
		t.Fatalf("write plaintext router: %v", err)
	}
	return path
}

func writeCredentialKey(t *testing.T, dir string, key []byte) {
	t.Helper()
	if err := platform.WritePrivateFile(filepath.Join(dir, CredentialKeyFileName), key); err != nil {
		t.Fatalf("write credential key: %v", err)
	}
}

func readTestFile(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read test file: %v", err)
	}
	return raw
}

func keyProtectionDiskSHA256(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func protectFixture(t *testing.T) (string, string, RouterDocument) {
	t.Helper()
	dir := t.TempDir()
	doc := keyProtectionTestDocument()
	path := writeKeyProtectionRouter(t, dir, doc)
	if err := MigrateRouterKeys(context.Background(), dir, true); err != nil {
		t.Fatalf("protect: %v", err)
	}
	loaded, _, err := ReadRouterSnapshot(path)
	if err != nil {
		t.Fatalf("read protected snapshot: %v", err)
	}
	return dir, path, loaded
}

func decodeRouterObject(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var object map[string]any
	if err := json.Unmarshal(raw, &object); err != nil {
		t.Fatalf("decode test router object: %v", err)
	}
	return object
}

func encodeRouterObject(t *testing.T, object map[string]any) []byte {
	t.Helper()
	raw, err := json.Marshal(object)
	if err != nil {
		t.Fatalf("encode test router object: %v", err)
	}
	return raw
}

func rewriteRouterBytes(t *testing.T, path string, raw []byte) {
	t.Helper()
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatalf("rewrite test router: %v", err)
	}
}

func routerProviders(t *testing.T, object map[string]any) []any {
	t.Helper()
	providers, ok := object["providers"].([]any)
	if !ok {
		t.Fatal("test router has no provider array")
	}
	return providers
}

func routerProviderAuth(t *testing.T, providers []any, index int) map[string]any {
	t.Helper()
	provider, ok := providers[index].(map[string]any)
	if !ok {
		t.Fatal("test router provider is not an object")
	}
	auth, ok := provider["auth"].(map[string]any)
	if !ok {
		t.Fatal("test router auth is not an object")
	}
	return auth
}

// keyProtectionLoadCompatibleFixture is accepted by ParseRouterForLoad but not
// by the strict save parser: route[0] names a provider that was removed outside
// the running Core, while later route entries remain viable.
const keyProtectionLoadCompatibleFixture = `{
  "version": 6,
  "models": [{"id": "m", "context_limit": 1000, "output_limit": 100}],
  "providers": [
    {"id": "chat", "preset": "deepseek", "protocol": "openai-chat",
     "auth": {"type": "api", "key": "FAKE_ONLY"}, "models": [{"model": "m"}]},
    {"id": "messages", "preset": "deepseek", "protocol": "openai-chat",
     "auth": {"type": "env", "env": "SYNTHETIC_ROUTER_KEY"}, "models": [{"model": "m"}]}
  ],
  "links": [
    {"id": "build", "models": ["m"], "model": "m", "attempts": 2,
     "route": [{"provider": "removed"}, {"provider": "chat"}, {"provider": "messages"}]}
  ],
  "retired": {"providers": []}
}`

// TestMigrateRouterKeysPreservesLoadCompatibleFallback proves the crypto-only
// rewrite does not apply stricter save-time reference validation. A document
// with a dangling route entry and a viable fallback loads, protects and
// unprotects unchanged; ordinary writes remain strict.
func TestMigrateRouterKeysPreservesLoadCompatibleFallback(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "router.json")
	raw := []byte(keyProtectionLoadCompatibleFixture)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ParseRouter(raw); err == nil {
		t.Fatal("fixture must be rejected by the strict save parser")
	}
	loaded, err := ParseRouterForLoad(raw)
	if err != nil {
		t.Fatalf("fixture must load: %v", err)
	}

	if err := MigrateRouterKeys(context.Background(), dir, true); err != nil {
		t.Fatalf("protect load-compatible document: %v", err)
	}
	protected, _, err := ReadRouterSnapshot(path)
	if err != nil {
		t.Fatalf("read protected document: %v", err)
	}
	if protected.KeyProtection == nil || protected.Providers[0].Auth.Key != "FAKE_ONLY" {
		t.Fatal("protection did not round-trip the credential")
	}
	if !reflect.DeepEqual(protected.Links[0].Route, loaded.Links[0].Route) {
		t.Fatalf("protection changed the route: %v", protected.Links[0].Route)
	}
	if bytes.Contains(readTestFile(t, path), []byte(`"key":`)) {
		t.Fatal("protected document kept a plaintext key member")
	}
	if _, err := RouterWriteDigest(protected); err == nil {
		t.Fatal("normal save accepted the load-compatible dangling route")
	}

	if err := MigrateRouterKeys(context.Background(), dir, false); err != nil {
		t.Fatalf("unprotect load-compatible document: %v", err)
	}
	plain, err := ParseRouterForLoad(readTestFile(t, path))
	if err != nil {
		t.Fatalf("unprotected document must load: %v", err)
	}
	if !reflect.DeepEqual(plain.Links[0].Route, loaded.Links[0].Route) {
		t.Fatalf("unprotection changed the route: %v", plain.Links[0].Route)
	}
	if plain.Providers[0].Auth.Key != "FAKE_ONLY" || plain.KeyProtection != nil {
		t.Fatal("unprotection did not restore the plaintext document")
	}
	if _, err := ParseRouter(readTestFile(t, path)); err == nil {
		t.Fatal("unprotection made the document save-valid unexpectedly")
	}
}

func TestRouterKeyProtectionRoundTrip(t *testing.T) {
	dir := t.TempDir()
	doc := keyProtectionTestDocument()
	path := writeKeyProtectionRouter(t, dir, doc)
	plainRevision := keyProtectionDiskSHA256(readTestFile(t, path))

	if err := MigrateRouterKeys(context.Background(), dir, true); err != nil {
		t.Fatalf("protect: %v", err)
	}
	raw := readTestFile(t, path)
	if !bytes.Contains(raw, []byte(`"key_protection"`)) || !bytes.Contains(raw, []byte(`"key_enc"`)) {
		t.Fatal("protected document is missing its marker or ciphertext")
	}
	if bytes.Contains(raw, []byte(`"key"`)) {
		t.Fatal("protected document still contains a plaintext key member")
	}
	if bytes.Contains(raw, []byte(keyProtectionSyntheticKey)) {
		t.Fatal("protected document still contains the plaintext credential")
	}
	if keyProtectionDiskSHA256(raw) == plainRevision {
		t.Fatal("protect did not change the document")
	}

	loaded, diskDigest, err := ReadRouterSnapshot(path)
	if err != nil {
		t.Fatalf("read protected snapshot: %v", err)
	}
	if diskDigest != keyProtectionDiskSHA256(raw) {
		t.Fatal("snapshot revision is not the protected file bytes")
	}
	if loaded.KeyProtection == nil || loaded.Providers[0].Auth.KeyEnc == "" {
		t.Fatal("protected metadata was not loaded")
	}
	if loaded.Providers[0].Auth.Key != keyProtectionSyntheticKey {
		t.Fatal("protected credential did not decrypt")
	}
	if loaded.Providers[1].Auth != doc.Providers[1].Auth || loaded.Providers[2].Auth != doc.Providers[2].Auth {
		t.Fatal("reference credentials changed during protection")
	}
	writeDigest, err := RouterWriteDigest(loaded)
	if err != nil {
		t.Fatalf("protected write digest: %v", err)
	}
	if writeDigest != diskDigest {
		t.Fatal("protected write digest does not match the file bytes")
	}

	// Reading and writing the same document must not reseal or reorder bytes.
	if _, err := WriteRouterContext(context.Background(), path, loaded); err != nil {
		t.Fatalf("rewrite protected document: %v", err)
	}
	if !bytes.Equal(raw, readTestFile(t, path)) {
		t.Fatal("unchanged protected rewrite produced different bytes")
	}

	if err := MigrateRouterKeys(context.Background(), dir, false); err != nil {
		t.Fatalf("unprotect: %v", err)
	}
	plainRaw := readTestFile(t, path)
	if bytes.Contains(plainRaw, []byte("key_enc")) || bytes.Contains(plainRaw, []byte("key_protection")) {
		t.Fatal("unprotect left protected metadata")
	}
	if !bytes.Contains(plainRaw, []byte(keyProtectionSyntheticKey)) {
		t.Fatal("unprotect did not restore the plaintext credential")
	}
	if _, err := platform.ReadPrivateFile(filepath.Join(dir, CredentialKeyFileName), credentialKeyBytes); err != nil {
		t.Fatal("unprotect removed the credential key")
	}
	plainDoc, plainDigest, err := ReadRouterSnapshot(path)
	if err != nil {
		t.Fatalf("read plaintext snapshot: %v", err)
	}
	if plainDoc.KeyProtection != nil || plainDoc.Providers[0].Auth.Key != keyProtectionSyntheticKey {
		t.Fatal("unprotected document did not restore the runtime shape")
	}
	if digest, err := RouterWriteDigest(plainDoc); err != nil || digest != plainDigest {
		t.Fatalf("plaintext write digest is not the file bytes: %v", err)
	}
	for _, name := range []string{routerKeyStageName} {
		if _, err := os.Lstat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Fatalf("unprotect left the reserved staging file %s", name)
		}
	}
}

func TestProtectedEmptyDocumentKeepsItsMarker(t *testing.T) {
	dir := t.TempDir()
	path := writeKeyProtectionRouter(t, dir, EmptyRouter())
	if err := MigrateRouterKeys(context.Background(), dir, true); err != nil {
		t.Fatalf("protect empty document: %v", err)
	}
	raw := readTestFile(t, path)
	if !bytes.Contains(raw, []byte(`"key_protection"`)) {
		t.Fatal("empty protected document lost its marker")
	}
	loaded, diskDigest, err := ReadRouterSnapshot(path)
	if err != nil {
		t.Fatalf("read empty protected snapshot: %v", err)
	}
	if loaded.KeyProtection == nil || len(loaded.Providers) != 0 {
		t.Fatal("empty protected document did not load")
	}
	next, err := BuildRouterCandidate(loaded, loaded.Models, loaded.Providers, loaded.Links, nil, nil, nil)
	if err != nil {
		t.Fatalf("build empty protected candidate: %v", err)
	}
	if next.KeyProtection == nil {
		t.Fatal("candidate lost the protection marker")
	}
	if digest, err := RouterWriteDigest(next); err != nil || digest != diskDigest {
		t.Fatalf("empty protected candidate digest is not stable: %v", err)
	}

	// A different same-size master must fail even though the document has no
	// credentials whose authentication could reveal it.
	other := bytes.Repeat([]byte{7}, credentialKeyBytes)
	if err := os.Remove(filepath.Join(dir, CredentialKeyFileName)); err != nil {
		t.Fatal(err)
	}
	writeCredentialKey(t, dir, other)
	if _, _, err := ReadRouterSnapshot(path); err == nil {
		t.Fatal("empty protected document accepted a different master key")
	}
}

func TestRouterKeyProtectionRejectsMalformedDocuments(t *testing.T) {
	base := func(t *testing.T) (string, string, RouterDocument) {
		t.Helper()
		return protectFixture(t)
	}

	t.Run("unmarked ciphertext", func(t *testing.T) {
		dir, path, _ := base(t)
		_ = dir
		object := decodeRouterObject(t, readTestFile(t, path))
		delete(object, "key_protection")
		rewriteRouterBytes(t, path, encodeRouterObject(t, object))
		if _, _, err := ReadRouterSnapshot(path); err == nil {
			t.Fatal("accepted key_enc without key_protection")
		}
	})

	t.Run("protected plaintext member", func(t *testing.T) {
		_, path, current := base(t)
		object := decodeRouterObject(t, readTestFile(t, path))
		auth := routerProviderAuth(t, routerProviders(t, object), 0)
		delete(auth, "key_enc")
		auth["key"] = current.Providers[0].Auth.Key
		rewriteRouterBytes(t, path, encodeRouterObject(t, object))
		if _, _, err := ReadRouterSnapshot(path); err == nil {
			t.Fatal("accepted a plaintext auth member in a protected document")
		}
	})

	t.Run("both credential members", func(t *testing.T) {
		_, path, current := base(t)
		object := decodeRouterObject(t, readTestFile(t, path))
		auth := routerProviderAuth(t, routerProviders(t, object), 0)
		auth["key"] = current.Providers[0].Auth.Key
		rewriteRouterBytes(t, path, encodeRouterObject(t, object))
		if _, _, err := ReadRouterSnapshot(path); err == nil {
			t.Fatal("accepted both key and key_enc")
		}
	})

	t.Run("encrypted reference auth", func(t *testing.T) {
		_, path, _ := base(t)
		object := decodeRouterObject(t, readTestFile(t, path))
		auth := routerProviderAuth(t, routerProviders(t, object), 1)
		auth["key_enc"] = "v1:AAAA"
		rewriteRouterBytes(t, path, encodeRouterObject(t, object))
		if _, _, err := ReadRouterSnapshot(path); err == nil {
			t.Fatal("accepted key_enc on an environment reference")
		}
	})

	t.Run("malformed ciphertext", func(t *testing.T) {
		_, path, _ := base(t)
		object := decodeRouterObject(t, readTestFile(t, path))
		routerProviderAuth(t, routerProviders(t, object), 0)["key_enc"] = "v1:not-base64!"
		rewriteRouterBytes(t, path, encodeRouterObject(t, object))
		if _, _, err := ReadRouterSnapshot(path); err == nil {
			t.Fatal("accepted malformed ciphertext")
		}
	})

	t.Run("wrong master with credentials", func(t *testing.T) {
		dir, path, _ := base(t)
		if err := os.Remove(filepath.Join(dir, CredentialKeyFileName)); err != nil {
			t.Fatal(err)
		}
		writeCredentialKey(t, dir, bytes.Repeat([]byte{9}, credentialKeyBytes))
		if _, _, err := ReadRouterSnapshot(path); err == nil {
			t.Fatal("accepted a different master key")
		}
	})

	t.Run("tampered marker", func(t *testing.T) {
		_, path, _ := base(t)
		object := decodeRouterObject(t, readTestFile(t, path))
		marker, ok := object["key_protection"].(map[string]any)
		if !ok {
			t.Fatal("protected marker is not an object")
		}
		marker["seal"] = "v1:AAAA"
		rewriteRouterBytes(t, path, encodeRouterObject(t, object))
		if _, _, err := ReadRouterSnapshot(path); err == nil {
			t.Fatal("accepted a tampered protection marker")
		}
	})

	t.Run("provider-bound ciphertext swap", func(t *testing.T) {
		dir := t.TempDir()
		doc := keyProtectionTestDocument()
		second := doc.Providers[0]
		second.ID = "api-two"
		second.Auth.Key = "synthetic-provider-key-0002"
		doc.Providers = append(doc.Providers, second)
		path := writeKeyProtectionRouter(t, dir, doc)
		if err := MigrateRouterKeys(context.Background(), dir, true); err != nil {
			t.Fatalf("protect: %v", err)
		}
		object := decodeRouterObject(t, readTestFile(t, path))
		providers := routerProviders(t, object)
		first := routerProviderAuth(t, providers, 0)
		other := routerProviderAuth(t, providers, len(providers)-1)
		other["key_enc"] = first["key_enc"]
		rewriteRouterBytes(t, path, encodeRouterObject(t, object))
		if _, _, err := ReadRouterSnapshot(path); err == nil {
			t.Fatal("accepted a ciphertext moved to another provider")
		}
	})

	t.Run("missing master", func(t *testing.T) {
		dir, path, _ := base(t)
		if err := os.Remove(filepath.Join(dir, CredentialKeyFileName)); err != nil {
			t.Fatal(err)
		}
		if _, _, err := ReadRouterSnapshot(path); err == nil {
			t.Fatal("accepted protected content without a master key")
		}
	})

	t.Run("public parser refuses protected content", func(t *testing.T) {
		_, path, _ := base(t)
		if _, err := ParseRouter(readTestFile(t, path)); err == nil {
			t.Fatal("public parser accepted protected content without the state directory")
		}
	})
}

func TestCredentialKeyLifecycle(t *testing.T) {
	t.Run("protect reuses the generated key and is idempotent", func(t *testing.T) {
		dir := t.TempDir()
		path := writeKeyProtectionRouter(t, dir, keyProtectionTestDocument())
		if err := MigrateRouterKeys(context.Background(), dir, true); err != nil {
			t.Fatalf("protect: %v", err)
		}
		keyPath := filepath.Join(dir, CredentialKeyFileName)
		first, err := platform.ReadPrivateFile(keyPath, credentialKeyBytes)
		if err != nil || len(first) != credentialKeyBytes {
			t.Fatalf("generated key is not a private 32-byte file: %v", err)
		}
		raw := readTestFile(t, path)
		if err := MigrateRouterKeys(context.Background(), dir, true); err != nil {
			t.Fatalf("second protect: %v", err)
		}
		second, err := platform.ReadPrivateFile(keyPath, credentialKeyBytes)
		if err != nil || !bytes.Equal(first, second) {
			t.Fatalf("second protect replaced the master key: %v", err)
		}
		if !bytes.Equal(raw, readTestFile(t, path)) {
			t.Fatal("second protect rewrote a protected document")
		}
	})

	t.Run("malformed key is never replaced", func(t *testing.T) {
		dir := t.TempDir()
		_ = writeKeyProtectionRouter(t, dir, keyProtectionTestDocument())
		malformed := bytes.Repeat([]byte{3}, credentialKeyBytes-1)
		writeCredentialKey(t, dir, malformed)
		if err := MigrateRouterKeys(context.Background(), dir, true); err == nil {
			t.Fatal("protect accepted a malformed master key")
		}
		after := readTestFile(t, filepath.Join(dir, CredentialKeyFileName))
		if !bytes.Equal(after, malformed) {
			t.Fatal("protect replaced a malformed master key")
		}
	})

	t.Run("existing valid key is reused", func(t *testing.T) {
		dir := t.TempDir()
		_ = writeKeyProtectionRouter(t, dir, keyProtectionTestDocument())
		key := bytes.Repeat([]byte{5}, credentialKeyBytes)
		writeCredentialKey(t, dir, key)
		if err := MigrateRouterKeys(context.Background(), dir, true); err != nil {
			t.Fatalf("protect: %v", err)
		}
		after, err := platform.ReadPrivateFile(filepath.Join(dir, CredentialKeyFileName), credentialKeyBytes)
		if err != nil || !bytes.Equal(after, key) {
			t.Fatalf("protect did not reuse the existing key: %v", err)
		}
	})

	t.Run("cleanup removes reserved stages only", func(t *testing.T) {
		dir := t.TempDir()
		path := writeKeyProtectionRouter(t, dir, keyProtectionTestDocument())
		if err := MigrateRouterKeys(context.Background(), dir, true); err != nil {
			t.Fatalf("protect: %v", err)
		}
		stage := filepath.Join(dir, routerKeyStageName)
		if err := os.WriteFile(stage, []byte("synthetic stage"), 0o600); err != nil {
			t.Fatal(err)
		}
		temp, err := platform.CreatePrivateTemp(dir, credentialKeyTempPattern)
		if err != nil {
			t.Fatal(err)
		}
		tempPath := temp.Name()
		if err := temp.Close(); err != nil {
			t.Fatal(err)
		}
		if err := CleanupRouterKeyStage(dir); err != nil {
			t.Fatalf("cleanup: %v", err)
		}
		for _, removed := range []string{stage, tempPath} {
			if _, err := os.Lstat(removed); !os.IsNotExist(err) {
				t.Fatalf("cleanup left a reserved staging file")
			}
		}
		for _, kept := range []string{path, filepath.Join(dir, CredentialKeyFileName)} {
			if _, err := os.Lstat(kept); err != nil {
				t.Fatalf("cleanup removed a live file: %v", err)
			}
		}
	})

	t.Run("stale stage does not block a new migration", func(t *testing.T) {
		dir := t.TempDir()
		path := writeKeyProtectionRouter(t, dir, keyProtectionTestDocument())
		if err := os.WriteFile(filepath.Join(dir, routerKeyStageName), []byte("stale plaintext"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := MigrateRouterKeys(context.Background(), dir, true); err != nil {
			t.Fatalf("protect with stale stage: %v", err)
		}
		if err := MigrateRouterKeys(context.Background(), dir, false); err != nil {
			t.Fatalf("unprotect with stale stage: %v", err)
		}
		if _, err := os.Lstat(filepath.Join(dir, routerKeyStageName)); !os.IsNotExist(err) {
			t.Fatal("migration left the reserved stage behind")
		}
		if doc, _, err := ReadRouterSnapshot(path); err != nil || doc.Providers[0].Auth.Key != keyProtectionSyntheticKey {
			t.Fatalf("migration result is not readable plaintext: %v", err)
		}
	})
}

func TestRouterCandidatePreservesProtectedCiphertext(t *testing.T) {
	dir := t.TempDir()
	currentDoc := keyProtectionTestDocument()
	path := writeKeyProtectionRouter(t, dir, currentDoc)
	if err := MigrateRouterKeys(context.Background(), dir, true); err != nil {
		t.Fatalf("protect: %v", err)
	}
	current, diskDigest, err := ReadRouterSnapshot(path)
	if err != nil {
		t.Fatalf("read protected snapshot: %v", err)
	}
	originalToken := current.Providers[0].Auth.KeyEnc
	if originalToken == "" {
		t.Fatal("fixture has no ciphertext")
	}

	providers := func(auth RouterAuth, name string) []RouterProvider {
		out := append([]RouterProvider(nil), current.Providers...)
		out[0].Name = name
		out[0].Auth = auth
		return out
	}
	build := func(auth RouterAuth, name string) RouterDocument {
		t.Helper()
		next, err := BuildRouterCandidate(current, current.Models, providers(auth, name), current.Links, nil, nil, nil)
		if err != nil {
			t.Fatalf("build candidate: %v", err)
		}
		if next.KeyProtection == nil {
			t.Fatal("candidate lost the protection marker")
		}
		return next
	}

	t.Run("keep keeps the exact ciphertext and digest", func(t *testing.T) {
		next := build(RouterAuth{Type: "keep"}, "")
		if next.Providers[0].Auth.KeyEnc != originalToken || next.Providers[0].Auth.Key != current.Providers[0].Auth.Key {
			t.Fatal("keep changed the protected credential")
		}
		sealed, err := SealRouterCandidateKeys(next, dir)
		if err != nil {
			t.Fatalf("seal keep candidate: %v", err)
		}
		if sealed.Providers[0].Auth.KeyEnc != originalToken {
			t.Fatal("candidate seam resealed an unchanged credential")
		}
		if digest, err := RouterWriteDigest(sealed); err != nil || digest != diskDigest {
			t.Fatalf("unchanged keep candidate digest drifted: %v", err)
		}
	})

	t.Run("explicit same key keeps the exact ciphertext", func(t *testing.T) {
		next := build(RouterAuth{Type: AuthTypeAPI, Key: current.Providers[0].Auth.Key}, "renamed")
		if next.Providers[0].Auth.KeyEnc != originalToken {
			t.Fatal("same-plaintext replace resealed the credential")
		}
		if _, err := RouterWriteDigest(next); err != nil {
			t.Fatalf("same-key replace was not writable before resealing: %v", err)
		}
		sealed, err := SealRouterCandidateKeys(next, dir)
		if err != nil {
			t.Fatalf("seal same-key candidate: %v", err)
		}
		if sealed.Providers[0].Auth.KeyEnc != originalToken {
			t.Fatal("candidate seam resealed an unchanged plaintext key")
		}
		if _, err := WriteRouterContext(context.Background(), path, sealed); err != nil {
			t.Fatalf("write same-key candidate: %v", err)
		}
		loaded, _, err := ReadRouterSnapshot(path)
		if err != nil {
			t.Fatalf("read same-key snapshot: %v", err)
		}
		if loaded.Providers[0].Name != "renamed" || loaded.Providers[0].Auth.KeyEnc != originalToken ||
			loaded.Providers[0].Auth.Key != current.Providers[0].Auth.Key {
			t.Fatal("non-key change did not preserve the protected credential")
		}
	})

	t.Run("new key is sealed only at the candidate seam", func(t *testing.T) {
		const newKey = "synthetic-provider-key-0002"
		next := build(RouterAuth{Type: AuthTypeAPI, Key: newKey}, "rotated")
		if next.Providers[0].Auth.KeyEnc != "" {
			t.Fatal("candidate build sealed a new key")
		}
		if _, err := RouterWriteDigest(next); err == nil {
			t.Fatal("digest accepted an unsealed protected credential")
		}
		sealed, err := SealRouterCandidateKeys(next, dir)
		if err != nil {
			t.Fatalf("seal candidate: %v", err)
		}
		if sealed.Providers[0].Auth.KeyEnc == "" || sealed.Providers[0].Auth.KeyEnc == originalToken {
			t.Fatal("new key was not freshly sealed")
		}
		if _, err := WriteRouterContext(context.Background(), path, sealed); err != nil {
			t.Fatalf("write sealed candidate: %v", err)
		}
		loaded, _, err := ReadRouterSnapshot(path)
		if err != nil {
			t.Fatalf("read rotated snapshot: %v", err)
		}
		if loaded.Providers[0].Auth.Key != newKey || loaded.Providers[1].Auth != current.Providers[1].Auth || loaded.Providers[2].Auth != current.Providers[2].Auth {
			t.Fatal("rotated document did not keep the exact runtime credentials")
		}
	})
}

// A protected v6 document keeps its marker and exact ciphertext when a
// non-key save promotes it to version 7.
func TestProtectedCandidatePromotesV6ToV7WithoutResealing(t *testing.T) {
	dir := t.TempDir()
	base := instanceCandidateBase(t)
	path := writeKeyProtectionRouter(t, dir, base)
	if err := MigrateRouterKeys(context.Background(), dir, true); err != nil {
		t.Fatalf("protect: %v", err)
	}
	current, _, err := ReadRouterSnapshot(path)
	if err != nil {
		t.Fatalf("read protected snapshot: %v", err)
	}
	tokens := map[string]string{}
	for _, provider := range current.Providers {
		if provider.Auth.KeyEnc == "" {
			t.Fatalf("provider %s was not sealed", provider.ID)
		}
		tokens[provider.ID] = provider.Auth.KeyEnc
	}

	groups := []routepolicy.Group{
		{ID: "legacy", Kind: routepolicy.KindFailover,
			Members: []routepolicy.Card{{Provider: "p1"}, {Provider: "p2"}}},
		{ID: "instances", Kind: routepolicy.KindFailover, SpecMode: routepolicy.SpecModeMin,
			Members: []routepolicy.Card{{Provider: "p1", Model: "m1"}, {Provider: "p2", Model: "m1"}}},
	}
	links := []RouterLink{{
		ID: "build", Models: []string{"m1", "m2"}, Model: "m1", SpecMode: routepolicy.SpecModeMin,
		Route: []routepolicy.Card{{Group: "instances"}}, Attempts: 2,
	}}
	next, err := BuildRouterCandidate(current, current.Models, current.Providers, links, nil, &groups, nil)
	if err != nil {
		t.Fatalf("build promoted candidate: %v", err)
	}
	if next.Version != RouterVersionInstances || next.KeyProtection == nil {
		t.Fatal("candidate did not retain the protected v7 shape")
	}
	for _, provider := range next.Providers {
		if provider.Auth.KeyEnc != tokens[provider.ID] {
			t.Fatalf("provider %s ciphertext changed during version promotion", provider.ID)
		}
	}
	sealed, err := SealRouterCandidateKeys(next, dir)
	if err != nil {
		t.Fatalf("seal promoted candidate: %v", err)
	}
	for _, provider := range sealed.Providers {
		if provider.Auth.KeyEnc != tokens[provider.ID] {
			t.Fatalf("provider %s was resealed without a key change", provider.ID)
		}
	}
	if _, err := WriteRouterContext(context.Background(), path, sealed); err != nil {
		t.Fatalf("write promoted candidate: %v", err)
	}
	loaded, _, err := ReadRouterSnapshot(path)
	if err != nil {
		t.Fatalf("read promoted snapshot: %v", err)
	}
	if loaded.Version != RouterVersionInstances || loaded.KeyProtection == nil {
		t.Fatal("promoted document lost its protected version")
	}
	for _, provider := range loaded.Providers {
		if provider.Auth.KeyEnc != tokens[provider.ID] || provider.Auth.Key != "FAKE_ONLY" {
			t.Fatalf("provider %s credential changed during version promotion", provider.ID)
		}
	}
}
