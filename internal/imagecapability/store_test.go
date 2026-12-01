package imagecapability

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sluice/internal/configured"
	"sluice/internal/credentials"
)

func testIdentity() Identity {
	return Identity{
		ProviderID:    "deepseek",
		Protocol:      "openai-chat",
		BaseURL:       "https://api.deepseek.com",
		CredentialRef: credentials.Ref{Kind: credentials.KindEnv, Env: "DEEPSEEK_KEY"},
		ConfigDigest:  strings.Repeat("a", 64),
	}
}

func imageValue(value bool) *bool { return &value }

func modalities(values ...Modality) *[]Modality { return &values }

func TestStoreConfigDigestCannotVerifyManagedKeyGuesses(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	store := NewStore(dir)
	p := configured.ProviderSpec{ID: "p", API: "openai-compatible", BaseURL: "http://127.0.0.1:19001/v1",
		Credential: credentials.Ref{Kind: credentials.KindManagedLocal, Path: filepath.Join(dir, "router.json"), ProviderID: "p"}}
	const keyA, keyB = "synthetic-key-a", "synthetic-key-b"
	identity := func(key string) Identity {
		p.CredentialDigest = credentials.CredentialDigest(key)
		return IdentityFor(p)
	}
	a, b := identity(keyA), identity(keyB)
	write := func(id Identity, key string) ProviderRecord {
		t.Helper()
		if err := store.ApplySuccess(id, key, map[string]ModelEvidence{"m": {Image: imageValue(true)}}, time.Now()); err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(filepath.Join(dir, stateFileName))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), key) || strings.Contains(string(raw), credentials.CredentialDigest(key)) {
			t.Fatal("state contains a plaintext key or its ordinary hash")
		}
		var file fileState
		if err := json.Unmarshal(raw, &file); err != nil {
			t.Fatal(err)
		}
		return file.Providers["p"]
	}
	recordA, recordB := write(a, keyA), write(b, keyB)
	if recordA.ConfigDigest == "" || recordA.ConfigDigest != recordB.ConfigDigest {
		t.Fatal("an ordinary state digest distinguishes guesses of the managed key")
	}
	restarted := NewStore(dir)
	if err := restarted.Load(); err != nil {
		t.Fatal(err)
	}
	if !restarted.Activate(b, keyB) || restarted.Activate(a, keyB) || restarted.Activate(b, keyA) {
		t.Fatal("restart did not require both the configured and resolved key identities")
	}
	if err := restarted.reconcile([]Identity{a}); err != nil {
		t.Fatal(err)
	}
	if restarted.Activate(b, keyB) {
		t.Fatal("managed key publication did not invalidate the old record without resolution")
	}
}

func TestStoreReconcileKeepsFailedCleanupUntrustedAndRetries(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	store := NewStore(dir)
	a, b := testIdentity(), testIdentity()
	b.ConfigDigest = strings.Repeat("b", 64)
	if err := store.ApplySuccess(a, "synthetic-key", map[string]ModelEvidence{"m": {Image: imageValue(true)}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(dir, stateFileName)
	// The existing contents survive, but the private-file boundary refuses to
	// replace them until the unsafe object is taken out of the way.
	if err := os.Rename(statePath, statePath+".saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(statePath, 0700); err != nil {
		t.Fatal(err)
	}
	if err := store.reconcile([]Identity{b}); err == nil {
		t.Fatal("expected cleanup write to fail")
	}
	if store.Activate(a, "synthetic-key") {
		t.Fatal("failed cleanup revived invalidated evidence")
	}
	if err := os.Remove(statePath); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(statePath+".saved", statePath); err != nil {
		t.Fatal(err)
	}
	if err := store.reconcile([]Identity{a}); err != nil {
		t.Fatal(err)
	}
	restarted := NewStore(dir)
	if err := restarted.Load(); err != nil {
		t.Fatal(err)
	}
	if restarted.Activate(a, "synthetic-key") {
		t.Fatal("repaired storage still contained invalidated evidence after retry and reload")
	}
}

func TestLegacyStateIsNeverTrustedAndActiveReconcileDropsIt(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	store := NewStore(dir)
	a := testIdentity()
	if err := store.EnsureKey(); err != nil {
		t.Fatal(err)
	}
	legacy := fileState{Version: 1, Providers: map[string]ProviderRecord{a.ProviderID: {
		Provider: a.ProviderID, Protocol: a.Protocol, BaseURL: a.BaseURL, CredentialRef: refString(a.CredentialRef),
		CredentialHMAC: strings.Repeat("b", 64), ConfigDigest: a.ConfigDigest, SuccessAt: stamp(time.Now()),
		Models: map[string]ModelEvidence{"m": {Image: imageValue(true)}},
	}}}
	if err := store.persistLocked(legacy); err != nil {
		t.Fatal(err)
	}
	store = NewStore(dir)
	if err := store.Load(); err != nil || store.HasState() {
		t.Fatalf("legacy state was not ignored: %v", err)
	}
	if err := store.reconcile([]Identity{a}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, stateFileName))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), a.ConfigDigest) {
		t.Fatal("active cleanup retained the legacy ordinary digest")
	}
}

func TestStorePersistsEvidenceAndBindsItToTheCredentialIdentity(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	store := NewStore(dir)
	if err := store.EnsureKey(); err != nil {
		t.Fatal(err)
	}
	identity := testIdentity()
	models := map[string]ModelEvidence{
		"deepseek-v4.1-flash": {Image: imageValue(true), InputModalities: modalities(ModalityText, ModalityImage)},
		"deepseek-v4-pro":     {Image: imageValue(false)},
	}
	at := time.Date(2026, 11, 24, 10, 0, 0, 0, time.UTC)
	if err := store.ApplySuccess(identity, "first-key", models, at); err != nil {
		t.Fatal(err)
	}
	if got := store.ImageFor(identity, "deepseek-v4.1-flash"); got == nil || !*got {
		t.Fatalf("in-memory image = %v", got)
	}

	raw, err := os.ReadFile(filepath.Join(dir, stateFileName))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "first-key") {
		t.Fatal("credential value was written to state")
	}

	loaded := NewStore(dir)
	if err := loaded.Load(); err != nil {
		t.Fatal(err)
	}
	if got := loaded.ImageFor(identity, "deepseek-v4.1-flash"); got != nil {
		t.Fatal("unverified file evidence was used before activation")
	}
	if !loaded.Activate(identity, "first-key") {
		t.Fatal("same identity did not activate")
	}
	if got := loaded.ImageFor(identity, "deepseek-v4.1-flash"); got == nil || !*got {
		t.Fatalf("loaded image = %v", got)
	}
	if loaded.Activate(identity, "second-key") {
		t.Fatal("changed credential value reused the old evidence")
	}
	if got := loaded.ImageFor(identity, "deepseek-v4.1-flash"); got != nil {
		t.Fatalf("changed credential kept old image = %v", got)
	}
	if !loaded.Activate(identity, "first-key") {
		t.Fatal("ABA back to the original credential did not re-activate")
	}
}

func TestStoreFailureKeepsSameIdentitySuccessAndInvalidatesChangedIdentity(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	store := NewStore(dir)
	identity := testIdentity()
	successAt := time.Date(2026, 11, 24, 10, 0, 0, 0, time.UTC)
	if err := store.ApplySuccess(identity, "key-1", map[string]ModelEvidence{"m": {Image: imageValue(true)}}, successAt); err != nil {
		t.Fatal(err)
	}
	failureAt := successAt.Add(time.Hour)
	if err := store.ApplyFailure(identity, "key-1", "HTTP 401", failureAt); err != nil {
		t.Fatal(err)
	}
	if got := store.ImageFor(identity, "m"); got == nil || !*got {
		t.Fatalf("same-identity failure dropped the successful rows: %v", got)
	}
	record, ok := store.Use(identity)
	if !ok || record.SuccessAt != successAt.UTC().Format(time.RFC3339Nano) || record.FailureAt != failureAt.UTC().Format(time.RFC3339Nano) || record.Failure != "HTTP 401" {
		t.Fatalf("failure metadata = %+v", record)
	}
	// A changed value at the same reference is a different identity: the old
	// success must not survive even when the failure itself is recorded.
	if err := store.ApplyFailure(identity, "key-2", "HTTP 401", failureAt); err != nil {
		t.Fatal(err)
	}
	if got := store.ImageFor(identity, "m"); got != nil {
		t.Fatalf("changed-value failure kept old image = %v", got)
	}
	record, ok = store.Use(identity)
	if !ok || record.SuccessAt != "" || record.FailureAt == "" {
		t.Fatalf("changed-value failure record = %+v", record)
	}
}

func TestStoreRejectsMalformedStateWithoutReplacingTheKey(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	store := NewStore(dir)
	if err := store.EnsureKey(); err != nil {
		t.Fatal(err)
	}
	keyBefore, err := os.ReadFile(filepath.Join(dir, keyFileName))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, stateFileName), []byte(`{"version":1,"providers":{"x":{"provider":"x"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	loaded := NewStore(dir)
	if err := loaded.Load(); err == nil {
		t.Fatal("malformed state was accepted")
	}
	keyAfter, err := os.ReadFile(filepath.Join(dir, keyFileName))
	if err != nil || string(keyAfter) != string(keyBefore) {
		t.Fatal("load rewrote the stable HMAC key")
	}
}

func TestStoreUnavailableCredentialKeepsSuccessButWithholdsEvidence(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	store := NewStore(dir)
	identity := testIdentity()
	at := time.Date(2026, 11, 24, 10, 0, 0, 0, time.UTC)
	if err := store.ApplySuccess(identity, "key-1", map[string]ModelEvidence{"m": {Image: imageValue(true)}}, at); err != nil {
		t.Fatal(err)
	}
	if err := store.ApplyFailure(identity, "", "credential_unavailable", at.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	record, ok := store.Use(identity)
	if !ok || record.SuccessAt == "" || record.FailureAt == "" || record.Failure != "credential_unavailable" {
		t.Fatalf("unavailable credential metadata = %+v", record)
	}
	if got := store.ImageFor(identity, "m"); got != nil {
		t.Fatalf("unverified evidence was used: %v", got)
	}
	if !store.Activate(identity, "key-1") {
		t.Fatal("the stored success did not survive an unavailable credential attempt")
	}
	if got := store.ImageFor(identity, "m"); got == nil || !*got {
		t.Fatalf("restored image = %v", got)
	}
}

// A provider whose key is missing must not persist an unverifiable record: an
// empty HMAC makes the shared file invalid for every provider on the next load,
// which silently discarded another provider's verified history across runs.
func TestStoreUnavailableCredentialNeverCorruptsAnotherProviderHistory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	a := testIdentity()
	at := time.Date(2026, 11, 24, 10, 0, 0, 0, time.UTC)
	first := NewStore(dir)
	if err := first.ApplySuccess(a, "key-a", map[string]ModelEvidence{"m": {Image: imageValue(true)}}, at); err != nil {
		t.Fatal(err)
	}

	b := Identity{
		ProviderID:    "openrouter",
		Protocol:      "openai-chat",
		BaseURL:       "https://openrouter.ai/api/v1",
		CredentialRef: credentials.Ref{Kind: credentials.KindEnv, Env: "OPENROUTER_KEY"},
		ConfigDigest:  strings.Repeat("b", 64),
	}
	second := NewStore(dir)
	if err := second.Load(); err != nil {
		t.Fatal(err)
	}
	if err := second.ApplyFailure(b, "", "credential_unavailable", at.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	record, ok := second.Use(b)
	if !ok || record.FailureAt == "" || record.SuccessAt != "" {
		t.Fatalf("in-memory unavailable metadata = %+v", record)
	}

	third := NewStore(dir)
	if err := third.Load(); err != nil {
		t.Fatalf("unavailable credential made the shared file unreadable: %v", err)
	}
	if !third.Activate(a, "key-a") {
		t.Fatal("the other provider's verified history was lost across a restart")
	}
	if got := third.ImageFor(a, "m"); got == nil || !*got {
		t.Fatalf("restored image = %v", got)
	}
}

// An A→B→A configuration change must not revive rows invalidated in between,
// while an unrelated provider keeps its verified history. The digest only covers
// the trusted evidence identity, so the test drives Reconcile with the same
// compiled-view shape the Core publishes.
func TestStoreReconcileDoesNotReviveEvidenceAfterAConfigurationReverts(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	a := testIdentity()
	other := Identity{
		ProviderID:    "openrouter",
		Protocol:      "openai-chat",
		BaseURL:       "https://openrouter.ai/api/v1",
		CredentialRef: credentials.Ref{Kind: credentials.KindEnv, Env: "OPENROUTER_KEY"},
		ConfigDigest:  strings.Repeat("c", 64),
	}
	at := time.Date(2026, 11, 24, 10, 0, 0, 0, time.UTC)
	store := NewStore(dir)
	if err := store.ApplySuccess(a, "key-a", map[string]ModelEvidence{"m": {Image: imageValue(true)}}, at); err != nil {
		t.Fatal(err)
	}
	if err := store.ApplySuccess(other, "key-other", map[string]ModelEvidence{"m": {Image: imageValue(true)}}, at); err != nil {
		t.Fatal(err)
	}

	// The compiled view for the intermediate configuration has the same public
	// id and address but a different wire model, so IdentityFor yields digest B.
	b := a
	b.ConfigDigest = strings.Repeat("b", 64)
	if err := store.reconcile([]Identity{b, other}); err != nil {
		t.Fatal(err)
	}
	if got := store.ImageFor(a, "m"); got != nil {
		t.Fatalf("intermediate configuration kept evidence: %v", got)
	}
	if got := store.ImageFor(b, "m"); got != nil {
		t.Fatalf("intermediate configuration published evidence: %v", got)
	}
	if store.Activate(a, "key-a") {
		t.Fatal("reverting to the original configuration revived the record")
	}
	if got := store.ImageFor(a, "m"); got != nil {
		t.Fatalf("A→B→A revived evidence: %v", got)
	}
	if !store.Activate(other, "key-other") {
		t.Fatal("an unrelated provider lost its verified evidence")
	}
	if got := store.ImageFor(other, "m"); got == nil || !*got {
		t.Fatalf("unrelated provider image = %v", got)
	}

	// The invalidation is durable: a fresh process cannot revive the old rows.
	restarted := NewStore(dir)
	if err := restarted.Load(); err != nil {
		t.Fatal(err)
	}
	if restarted.Activate(a, "key-a") {
		t.Fatal("the tombstone was resurrected across a restart")
	}
	if !restarted.Activate(other, "key-other") {
		t.Fatal("restart lost an unrelated verified record")
	}
}

// A same-id delete-and-recreate is a different incarnation. The recreated
// provider must start unknown even when its public id and wire model match.
func TestStoreDeleteAndRecreateStartsWithoutPriorEvidence(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	a := testIdentity()
	at := time.Date(2026, 11, 24, 10, 0, 0, 0, time.UTC)
	store := NewStore(dir)
	if err := store.ApplySuccess(a, "key-a", map[string]ModelEvidence{"m": {Image: imageValue(true)}}, at); err != nil {
		t.Fatal(err)
	}
	// Delete then recreate under the same id: the recreated incarnation has a
	// different wire model, so its digest differs.
	recreated := a
	recreated.ConfigDigest = strings.Repeat("d", 64)
	if err := store.reconcile([]Identity{}); err != nil {
		t.Fatal(err)
	}
	if err := store.reconcile([]Identity{recreated}); err != nil {
		t.Fatal(err)
	}
	if store.Activate(recreated, "key-a") {
		t.Fatal("a recreated provider reused evidence from the deleted incarnation")
	}
	if got := store.ImageFor(recreated, "m"); got != nil {
		t.Fatalf("recreated provider image = %v", got)
	}
}

func TestNormalizeModalitiesKeepsOnlyTheFiniteVocabulary(t *testing.T) {
	cases := []struct {
		name string
		in   []string
		want []Modality
	}{
		{"media types collapse to kinds", []string{"text", "image/jpeg", "audio/mpeg; q=1", "video/mp4", "application/pdf"}, []Modality{ModalityText, ModalityImage, ModalityAudio, ModalityVideo, ModalityPDF}},
		{"unknown and duplicate entries drop", []string{"text", "text", "<script>", strings.Repeat("x", maxModalityBytes+1), "image"}, []Modality{ModalityText, ModalityImage}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := NormalizeModalities(&tc.in)
			if got == nil {
				t.Fatal("nil result")
			}
			if len(*got) != len(tc.want) {
				t.Fatalf("modalities = %v, want %v", *got, tc.want)
			}
			for i := range tc.want {
				if (*got)[i] != tc.want[i] {
					t.Fatalf("modalities = %v, want %v", *got, tc.want)
				}
			}
		})
	}
	if got := NormalizeModalities(nil); got != nil {
		t.Fatalf("absent modalities = %v", got)
	}
	empty := NormalizeModalities(&[]string{"unsupported"})
	if empty == nil || len(*empty) != 0 {
		t.Fatalf("unusable modalities must stay an explicit empty list: %v", empty)
	}
}
