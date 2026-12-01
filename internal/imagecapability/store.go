// Package imagecapability owns the runtime-only image-input evidence refreshed
// from a provider's model list. It never writes router.json, never enters a
// configuration revision, and never exposes a credential value.
package imagecapability

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/platform"
)

const (
	stateFileName = "image-capabilities.json"
	keyFileName   = "image-capability.key"
	stateVersion  = 2
	keyBytes      = 32

	maxStateBytes       = 4 << 20
	maxProviders        = 256
	maxModelsPerRecord  = 2000
	maxModalities       = 16
	maxModalityBytes    = 32
	maxFailureBytes     = 256
	maxBaseURLBytes     = 2048
	maxProviderIDBytes  = 64
	maxProtocolBytes    = 32
	maxCredentialFields = 4096
)

// Identity is one provider incarnation. BaseURL is the canonical configured
// address including its path. CredentialRef is a reference, never a value.
// ConfigDigest fingerprints only non-secret configuration. CredentialDigest
// is an in-memory comparison value; only a purpose-separated HMAC of it is saved.
type Identity struct {
	ProviderID       string
	Protocol         string
	BaseURL          string
	CredentialRef    credentials.Ref
	CredentialDigest string
	ConfigDigest     string
}

// Modality is the finite provider model-list modality vocabulary. Upstream text
// is normalized to these trusted kinds before it is persisted or projected, so
// no provider-controlled string reaches state or the WebView.
type Modality string

const (
	ModalityText  Modality = "text"
	ModalityImage Modality = "image"
	ModalityAudio Modality = "audio"
	ModalityVideo Modality = "video"
	ModalityPDF   Modality = "pdf"
)

// ModelEvidence is one provider model-list row's usable image declaration.
// Image nil means the row supplied no usable boolean or input modality list.
type ModelEvidence struct {
	Image            *bool       `json:"image,omitempty"`
	InputModalities  *[]Modality `json:"input_modalities,omitempty"`
	OutputModalities *[]Modality `json:"output_modalities,omitempty"`
}

// ProviderRecord is the persisted evidence for one provider incarnation.
// FailureAt never clears SuccessAt: a failed refresh keeps the last successful
// rows and only records that the current attempt failed.
type ProviderRecord struct {
	Provider       string                   `json:"provider"`
	Protocol       string                   `json:"protocol"`
	BaseURL        string                   `json:"base_url"`
	CredentialRef  string                   `json:"credential_ref"`
	CredentialHMAC string                   `json:"credential_hmac"`
	ConfigDigest   string                   `json:"config_digest"`
	ManagedKeyHMAC string                   `json:"managed_key_hmac"`
	SuccessAt      string                   `json:"success_at,omitempty"`
	FailureAt      string                   `json:"failure_at,omitempty"`
	Failure        string                   `json:"failure,omitempty"`
	Models         map[string]ModelEvidence `json:"models,omitempty"`
}

type fileState struct {
	Version   int                       `json:"version"`
	Providers map[string]ProviderRecord `json:"providers"`
}

type useEntry struct {
	fingerprint string
	models      map[string]ModelEvidence
	successAt   string
	failureAt   string
	failure     string
}

type useState map[string]useEntry

// providerIncarnation is the process-local generation of one current provider
// identity. A provider keeps its generation across unrelated publications, but
// a removed, changed or A→B→A re-created provider receives a new one.
type providerIncarnation struct {
	fingerprint string
	generation  uint64
}

// Store is the process-local, immutable-overlay view of the separate state
// file. Mutations replace the persisted document and then swap the overlay.
type Store struct {
	dir string

	mu        sync.Mutex
	state     fileState
	hasState  bool
	dirty     bool // retired records stay absent in memory even if the disk cleanup fails
	key       []byte
	keyLoaded bool
	uses      atomic.Pointer[useState]
	// incarnations tracks the current provider identity generations used by the
	// startup refresher. It is memory-only and follows Reconcile publication
	// order; it never enters state, a snapshot or a revision.
	incarnations    map[string]providerIncarnation
	nextIncarnation uint64
}

// HasState reports whether Load found a usable state file. It never resolves a
// credential and is used to avoid a second catalog load in offline CLI paths.
func (s *Store) HasState() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hasState
}

func NewStore(dir string) *Store {
	s := &Store{dir: dir, state: fileState{Version: stateVersion, Providers: map[string]ProviderRecord{}}, incarnations: map[string]providerIncarnation{}}
	empty := useState{}
	s.uses.Store(&empty)
	return s
}

// Load reads the private key and state file without creating or rewriting
// either. A missing file is an empty store. It never verifies a credential.
func (s *Store) Load() error {
	if s == nil || s.dir == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dirty {
		// A retry must flush the authoritative memory state, not reload retired rows.
		return nil
	}
	if key, err := platform.ReadPrivateFile(filepath.Join(s.dir, keyFileName), keyBytes); err == nil && len(key) == keyBytes {
		s.key = append([]byte(nil), key...)
		s.keyLoaded = true
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		// A malformed or unsafe key file must not be replaced or trusted.
		s.key, s.keyLoaded = nil, false
	}
	raw, err := platform.ReadPrivateFile(filepath.Join(s.dir, stateFileName), maxStateBytes)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		s.dirty = true
		return err
	}
	state, err := parseState(raw)
	if err != nil {
		s.dirty = true
		return err
	}
	if state.Version != stateVersion {
		// The v1 digest could depend on a managed secret. Do not use or carry
		// any legacy records into v2; active reconciliation replaces the file.
		s.dirty = true
		return nil
	}
	s.state = state
	s.hasState = true
	return nil
}

// EnsureKey creates the state-private HMAC key if it is absent. Only an active
// refresh path calls this; a standby reader never writes state.
func (s *Store) EnsureKey() error {
	if s == nil || s.dir == "" {
		return errors.New("imagecapability: no state directory")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ensureKeyLocked()
}

func (s *Store) ensureKeyLocked() error {
	if s.keyLoaded && len(s.key) == keyBytes {
		return nil
	}
	path := filepath.Join(s.dir, keyFileName)
	if key, err := platform.ReadPrivateFile(path, keyBytes); err == nil && len(key) == keyBytes {
		s.key, s.keyLoaded = append([]byte(nil), key...), true
		return nil
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := platform.EnsurePrivateDir(s.dir); err != nil {
		return err
	}
	key := make([]byte, keyBytes)
	if _, err := rand.Read(key); err != nil {
		return err
	}
	if err := platform.WritePrivateFile(path, key); err != nil {
		// A concurrent initializer may have won the exclusive create. Re-read
		// that exact private object rather than generating a different key.
		if existing, readErr := platform.ReadPrivateFile(path, keyBytes); readErr == nil && len(existing) == keyBytes {
			s.key, s.keyLoaded = append([]byte(nil), existing...), true
			return nil
		}
		return err
	}
	s.key, s.keyLoaded = key, true
	return nil
}

// Activate verifies one stored record against the exact current provider
// incarnation and credential value, then publishes its successful rows. A
// mismatch or unknown record clears the overlay entry. It never writes state.
func (s *Store) Activate(identity Identity, credential string) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	record, ok := s.verifiedLocked(identity, credential)
	if !ok {
		s.publishLocked(identity.ProviderID, useEntry{})
		return false
	}
	s.publishRecordLocked(identity, record)
	return record.SuccessAt != ""
}

// Reconcile drops persisted evidence that the current compiled configuration no
// longer supports, without resolving any credential. A provider absent from the
// view loses its record; a provider whose trusted local configuration changed
// loses it too, so reverting the configuration later cannot revive rows that an
// intermediate publication invalidated. Other providers are untouched.
//
// It is called at startup (after Load) and after every configuration
// publication, so a removal/revert or a same-id delete-and-recreate is observed
// even when the affected provider has no eligible refresh job.
func (s *Store) Reconcile(view *configured.View) error {
	if s == nil || view == nil || view.Graph() == nil {
		return nil
	}
	identities := make([]Identity, 0, len(view.Graph().Providers()))
	for _, p := range view.Graph().Providers() {
		identities = append(identities, IdentityFor(p))
	}
	return s.reconcile(identities)
}

// reconcile is Reconcile over an explicit incarnation list. Focused tests use it
// without compiling a graph.
func (s *Store) reconcile(identities []Identity) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	desired := make(map[string]Identity, len(identities))
	for _, identity := range identities {
		if identity.ProviderID != "" {
			desired[identity.ProviderID] = identity
		}
	}
	// Retire a generation on removal or any identity change, then give a newly
	// appearing incarnation a fresh one. An unrelated publication keeps the same
	// identity and therefore the same generation, so an in-flight startup GET is
	// not discarded by a route or limit edit elsewhere.
	if s.incarnations == nil {
		s.incarnations = map[string]providerIncarnation{}
	}
	for id, incarnation := range s.incarnations {
		want, ok := desired[id]
		if !ok || incarnation.fingerprint != fingerprint(want) {
			delete(s.incarnations, id)
		}
	}
	for id, want := range desired {
		if _, ok := s.incarnations[id]; !ok {
			s.nextIncarnation++
			s.incarnations[id] = providerIncarnation{fingerprint: fingerprint(want), generation: s.nextIncarnation}
		}
	}
	for id, record := range s.state.Providers {
		want, ok := desired[id]
		if ok && s.matchesConfigLocked(want, record) {
			continue
		}
		delete(s.state.Providers, id)
		s.publishLocked(id, useEntry{})
		s.dirty = true
	}
	return s.flushCleanupLocked()
}

// Incarnation returns the current process-local generation for this exact
// provider identity. The first observation seeds a generation; Reconcile keeps
// it across unrelated publications and retires it on removal or an identity
// change. ok=false means this identity is not (or is no longer) the current
// incarnation, so a caller holding an older generation must discard its work.
func (s *Store) Incarnation(identity Identity) (uint64, bool) {
	if s == nil || identity.ProviderID == "" {
		return 0, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	incarnation, ok := s.incarnations[identity.ProviderID]
	if ok {
		if incarnation.fingerprint != fingerprint(identity) {
			return 0, false
		}
		return incarnation.generation, true
	}
	if s.incarnations == nil {
		s.incarnations = map[string]providerIncarnation{}
	}
	s.nextIncarnation++
	s.incarnations[identity.ProviderID] = providerIncarnation{fingerprint: fingerprint(identity), generation: s.nextIncarnation}
	return s.nextIncarnation, true
}

func (s *Store) cleanupPending() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dirty
}

func (s *Store) retryCleanup() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.flushCleanupLocked()
}

func (s *Store) flushCleanupLocked() error {
	if !s.dirty {
		return nil
	}
	if err := s.persistLocked(s.state); err != nil {
		return err
	}
	s.dirty = false
	return nil
}

// ImageFor is the read-only route/admin lookup. The caller supplies the full
// current target incarnation; a changed API, base address, reference, credential
// digest or provider configuration cannot reuse a prior record.
func (s *Store) ImageFor(identity Identity, upstreamModel string) *bool {
	if s == nil {
		return nil
	}
	entry, ok := s.useFor(identity)
	if !ok {
		return nil
	}
	model, ok := entry.models[upstreamModel]
	if !ok || model.Image == nil {
		return nil
	}
	value := *model.Image
	return &value
}

// Use returns one verified provider overlay for projections. It carries no
// credential, path or HMAC.
func (s *Store) Use(identity Identity) (ProviderRecord, bool) {
	if s == nil {
		return ProviderRecord{}, false
	}
	entry, ok := s.useFor(identity)
	if !ok {
		return ProviderRecord{}, false
	}
	return ProviderRecord{
		Provider:  identity.ProviderID,
		Protocol:  "openai-chat",
		BaseURL:   identity.BaseURL,
		SuccessAt: entry.successAt,
		FailureAt: entry.failureAt,
		Failure:   entry.failure,
		Models:    cloneModels(entry.models),
	}, true
}

func (s *Store) useFor(identity Identity) (useEntry, bool) {
	if identity.Protocol != "openai-chat" {
		// Evidence is only ever refreshed for the audited Chat contract, so no
		// other protocol spelling may reuse a stored record.
		return useEntry{}, false
	}
	uses := s.uses.Load()
	if uses == nil {
		return useEntry{}, false
	}
	entry, ok := (*uses)[identity.ProviderID]
	if !ok || entry.fingerprint == "" {
		return useEntry{}, false
	}
	if entry.fingerprint != fingerprint(identity) {
		return useEntry{}, false
	}
	return entry, true
}

// Model returns one verified row for a projection, including success/failure
// metadata. It never reads a credential.
func (s *Store) Model(identity Identity, upstreamModel string) (ModelEvidence, string, string, string, bool) {
	if s == nil {
		return ModelEvidence{}, "", "", "", false
	}
	entry, ok := s.useFor(identity)
	if !ok {
		return ModelEvidence{}, "", "", "", false
	}
	model, ok := entry.models[upstreamModel]
	return cloneModel(model), entry.successAt, entry.failureAt, entry.failure, ok
}

// RefreshMetadata returns the provider-level success/failure timestamps even
// when this exact model row is unknown.
func (s *Store) RefreshMetadata(identity Identity) (string, string, string, bool) {
	if s == nil {
		return "", "", "", false
	}
	entry, ok := s.useFor(identity)
	if !ok {
		return "", "", "", false
	}
	return entry.successAt, entry.failureAt, entry.failure, true
}

// ApplySuccess atomically replaces one verified provider record and persists
// it before publishing the new overlay. The prior success rows are replaced;
// the prior failure marker is cleared.
func (s *Store) ApplySuccess(identity Identity, credential string, models map[string]ModelEvidence, now time.Time) error {
	if s == nil || s.dir == "" {
		return errors.New("imagecapability: no state directory")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureKeyLocked(); err != nil {
		return err
	}
	next := s.cloneStateLocked()
	record := s.newRecordLocked(identity, credential)
	record.SuccessAt = stamp(now)
	record.Models = cloneModels(models)
	next.Providers[identity.ProviderID] = record
	if err := s.persistLocked(next); err != nil {
		return err
	}
	s.state = next
	s.dirty = false
	s.publishRecordLocked(identity, record)
	return nil
}

// ApplyFailure records the failed attempt for the exact identity. A prior
// success with the same identity keeps its rows and SuccessAt. A changed
// credential identity invalidates the old success before recording the failure.
func (s *Store) ApplyFailure(identity Identity, credential, detail string, now time.Time) error {
	if s == nil || s.dir == "" {
		return errors.New("imagecapability: no state directory")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if credential == "" {
		// A missing/unavailable key cannot prove which credential the stored
		// rows belong to, so this observation is memory-only. Persisting it
		// would either write an empty HMAC record, which makes the whole file
		// unreadable for every provider on the next load, or attach a failure
		// to an identity this process never verified.
		entry := useEntry{fingerprint: fingerprint(identity), failureAt: stamp(now), failure: sanitizeFailure(detail)}
		if current, ok := (*s.uses.Load())[identity.ProviderID]; ok && current.fingerprint == entry.fingerprint {
			// A verified activation earlier in this process stays visible; its
			// rows are not republished because this attempt did not verify them.
			entry.successAt = current.successAt
		}
		s.publishLocked(identity.ProviderID, entry)
		return nil
	}
	if err := s.ensureKeyLocked(); err != nil {
		return err
	}
	next := s.cloneStateLocked()
	record, ok := s.verifiedLocked(identity, credential)
	if !ok {
		record = s.newRecordLocked(identity, credential)
	}
	record.FailureAt = stamp(now)
	record.Failure = sanitizeFailure(detail)
	next.Providers[identity.ProviderID] = record
	if err := s.persistLocked(next); err != nil {
		return err
	}
	s.state = next
	s.dirty = false
	s.publishRecordLocked(identity, record)
	return nil
}

func (s *Store) verifiedLocked(identity Identity, credential string) (ProviderRecord, bool) {
	record, ok := s.state.Providers[identity.ProviderID]
	if !ok || !s.matchesConfigLocked(identity, record) {
		return ProviderRecord{}, false
	}
	if !hmac.Equal([]byte(s.hmacLocked("resolved-key", credential)), []byte(record.CredentialHMAC)) {
		return ProviderRecord{}, false
	}
	return record, true
}

func (s *Store) matchesConfigLocked(identity Identity, record ProviderRecord) bool {
	return s.keyLoaded && record.Protocol == identity.Protocol && record.BaseURL == identity.BaseURL &&
		record.CredentialRef == refString(identity.CredentialRef) && record.ConfigDigest == identity.ConfigDigest &&
		hmac.Equal([]byte(s.hmacLocked("managed-key-digest", identity.CredentialDigest)), []byte(record.ManagedKeyHMAC))
}

func (s *Store) newRecordLocked(identity Identity, credential string) ProviderRecord {
	return ProviderRecord{
		Provider:       identity.ProviderID,
		Protocol:       identity.Protocol,
		BaseURL:        identity.BaseURL,
		CredentialRef:  refString(identity.CredentialRef),
		ConfigDigest:   identity.ConfigDigest,
		CredentialHMAC: s.hmacLocked("resolved-key", credential),
		ManagedKeyHMAC: s.hmacLocked("managed-key-digest", identity.CredentialDigest),
	}
}

// hmacLocked requires the private key to have been loaded or created.
func (s *Store) hmacLocked(purpose, value string) string {
	m := hmac.New(sha256.New, s.key)
	_, _ = m.Write([]byte("model-router/image-capability/v2/" + purpose + "\x00" + value))
	return hex.EncodeToString(m.Sum(nil))
}

func (s *Store) cloneStateLocked() fileState {
	next := fileState{Version: stateVersion, Providers: make(map[string]ProviderRecord, len(s.state.Providers))}
	for id, record := range s.state.Providers {
		record.Models = cloneModels(record.Models)
		next.Providers[id] = record
	}
	return next
}

func (s *Store) persistLocked(next fileState) error {
	raw, err := json.Marshal(next)
	if err != nil || len(raw) > maxStateBytes {
		return errors.New("imagecapability: state encoding failed")
	}
	if err := platform.EnsurePrivateDir(s.dir); err != nil {
		return err
	}
	path := filepath.Join(s.dir, stateFileName)
	if _, err := os.Lstat(path); err == nil {
		if _, err := platform.ReadPrivateFile(path, maxStateBytes); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	f, err := platform.CreatePrivateTemp(s.dir, ".image-capabilities-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(raw); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), path); err != nil {
		return err
	}
	return platform.SyncDirectory(s.dir)
}

func (s *Store) publishRecordLocked(identity Identity, record ProviderRecord) {
	s.publishLocked(identity.ProviderID, useEntry{
		fingerprint: fingerprint(identity),
		models:      cloneModels(record.Models),
		successAt:   record.SuccessAt,
		failureAt:   record.FailureAt,
		failure:     record.Failure,
	})
}

func (s *Store) publishLocked(providerID string, entry useEntry) {
	current := s.uses.Load()
	next := make(useState, len(*current)+1)
	if current != nil {
		for id, existing := range *current {
			next[id] = existing
		}
	}
	if entry.fingerprint == "" {
		delete(next, providerID)
	} else {
		next[providerID] = entry
	}
	s.uses.Store(&next)
}

func fingerprint(identity Identity) string {
	h := sha256.New()
	for _, part := range []string{identity.ProviderID, identity.Protocol, identity.BaseURL, refString(identity.CredentialRef), identity.CredentialDigest, identity.ConfigDigest} {
		_, _ = h.Write([]byte(strconv.Itoa(len(part)) + ":" + part))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// IdentityFor derives the identity used for lookup and reconciliation from the
// compiled provider. The configuration digest covers the locally trusted facts
// that decide which upstream rows belong to this provider incarnation: the
// audited template, protocol, canonical address, credential reference and
// the ordered public-to-wire model mapping. Local declarations that cannot
// change the upstream model list (numeric limits, capability flags, capacity,
// headers, bodies, display name) are deliberately excluded, so saving them keeps
// verified evidence. A changed template, address, credential or model mapping
// invalidates it.
func IdentityFor(p configured.ProviderSpec) Identity {
	identity := Identity{ProviderID: p.ID, Protocol: ProtocolForAPI(p.API), BaseURL: p.BaseURL, CredentialRef: p.Credential, CredentialDigest: p.CredentialDigest}
	h := sha256.New()
	digestPart := func(part string) { _, _ = h.Write([]byte(strconv.Itoa(len(part)) + ":" + part)) }
	for _, part := range []string{p.TemplateID, p.API, p.BaseURL, refString(p.Credential)} {
		digestPart(part)
	}
	for _, id := range providerModelIDs(p) {
		digestPart(id)
		wire := p.Models[id].WireModel
		if wire == "" {
			wire = id
		}
		digestPart(wire)
	}
	identity.ConfigDigest = hex.EncodeToString(h.Sum(nil))
	return identity
}

// ProtocolForAPI maps the compiled provider API spelling to the stored protocol.
// Only the audited Chat contract is refreshed, so every other spelling keeps its
// own value and can never reuse Chat evidence.
func ProtocolForAPI(api string) string {
	if api == "openai-compatible" {
		return "openai-chat"
	}
	return api
}

// providerModelIDs returns the configured model ids in a deterministic order.
func providerModelIDs(p configured.ProviderSpec) []string {
	if p.ModelOrder != nil {
		return p.ModelOrder
	}
	ids := make([]string, 0, len(p.Models))
	for id := range p.Models {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func refString(ref credentials.Ref) string {
	return strings.Join([]string{ref.Kind, ref.Env, ref.Path, ref.ProviderID}, "\x00")
}

func stamp(now time.Time) string {
	if now.IsZero() {
		now = time.Now()
	}
	return now.UTC().Format(time.RFC3339Nano)
}

func sanitizeFailure(detail string) string {
	detail = strings.Join(strings.Fields(detail), " ")
	if len(detail) > maxFailureBytes {
		detail = strings.TrimSpace(detail[:maxFailureBytes])
	}
	return detail
}

func cloneModels(in map[string]ModelEvidence) map[string]ModelEvidence {
	if in == nil {
		return nil
	}
	out := make(map[string]ModelEvidence, len(in))
	for id, model := range in {
		out[id] = cloneModel(model)
	}
	return out
}

func cloneModel(in ModelEvidence) ModelEvidence {
	out := in
	if in.Image != nil {
		value := *in.Image
		out.Image = &value
	}
	out.InputModalities = cloneStrings(in.InputModalities)
	out.OutputModalities = cloneStrings(in.OutputModalities)
	return out
}

func cloneStrings(in *[]Modality) *[]Modality {
	if in == nil {
		return nil
	}
	out := append([]Modality(nil), (*in)...)
	return &out
}

func validModalities(values *[]Modality) bool {
	if values == nil {
		return true
	}
	if len(*values) > maxModalities {
		return false
	}
	for _, value := range *values {
		if !value.valid() {
			return false
		}
	}
	return true
}

// valid reports whether the value is one of the five trusted kinds.
func (m Modality) valid() bool {
	switch m {
	case ModalityText, ModalityImage, ModalityAudio, ModalityVideo, ModalityPDF:
		return true
	}
	return false
}

// NormalizeModalities maps one upstream modality list to the trusted finite
// vocabulary. Unknown, over-long or non-UTF8 entries are dropped; the caller
// keeps only what the enum can carry. Input media types collapse to their kind,
// so "image/jpeg;q=1" and "image" both become "image".
func NormalizeModalities(values *[]string) *[]Modality {
	if values == nil {
		return nil
	}
	seen := make(map[Modality]bool, len(*values))
	out := make([]Modality, 0, len(*values))
	for _, raw := range *values {
		kind, ok := NormalizeModality(raw)
		if !ok || seen[kind] {
			continue
		}
		if len(out) == maxModalities {
			break
		}
		seen[kind] = true
		out = append(out, kind)
	}
	if len(out) == 0 {
		empty := []Modality{}
		return &empty
	}
	return &out
}

// NormalizeModality classifies one upstream string. Only the finite kinds are
// accepted, including media types of that kind.
func NormalizeModality(raw string) (Modality, bool) {
	if len(raw) > maxModalityBytes || !utf8.ValidString(raw) {
		return "", false
	}
	value := strings.ToLower(strings.TrimSpace(raw))
	if i := strings.IndexByte(value, ';'); i >= 0 {
		value = strings.TrimSpace(value[:i])
	}
	switch value {
	case "text", "image", "audio", "video", "pdf":
		return Modality(value), true
	case "application/pdf":
		return ModalityPDF, true
	}
	if i := strings.IndexByte(value, '/'); i > 0 {
		mediaType := value[:i]
		switch mediaType {
		case "image", "audio", "video":
			return Modality(mediaType), true
		}
	}
	return "", false
}

func parseState(raw []byte) (fileState, error) {
	var state fileState
	if len(raw) > maxStateBytes || json.Unmarshal(raw, &state) != nil || state.Providers == nil || len(state.Providers) > maxProviders {
		return fileState{}, errors.New("imagecapability: invalid state")
	}
	if state.Version != 1 && state.Version != stateVersion {
		return fileState{}, errors.New("imagecapability: invalid state version")
	}
	for id, record := range state.Providers {
		if id != record.Provider || len(id) == 0 || len(id) > maxProviderIDBytes || record.Protocol != "openai-chat" ||
			record.BaseURL == "" || len(record.BaseURL) > maxBaseURLBytes ||
			len(record.CredentialRef) > maxCredentialFields || len(record.CredentialHMAC) != 64 || !lowerHex(record.CredentialHMAC) ||
			len(record.Failure) > maxFailureBytes || len(record.Models) > maxModelsPerRecord {
			return fileState{}, errors.New("imagecapability: invalid record")
		}
		if state.Version == stateVersion && (len(record.ConfigDigest) != 64 || !lowerHex(record.ConfigDigest) ||
			len(record.ManagedKeyHMAC) != 64 || !lowerHex(record.ManagedKeyHMAC)) {
			return fileState{}, errors.New("imagecapability: invalid configuration digest")
		}
		if !validStamp(record.SuccessAt) || !validStamp(record.FailureAt) {
			return fileState{}, errors.New("imagecapability: invalid timestamp")
		}
		for model, evidence := range record.Models {
			if model == "" || len(model) > 256 || !validModalities(evidence.InputModalities) || !validModalities(evidence.OutputModalities) {
				return fileState{}, errors.New("imagecapability: invalid model row")
			}
		}
	}
	return state, nil
}

func validStamp(value string) bool {
	if value == "" {
		return true
	}
	_, err := time.Parse(time.RFC3339Nano, value)
	return err == nil
}

func lowerHex(value string) bool {
	for _, r := range value {
		digit := r >= '0' && r <= '9'
		letter := r >= 'a' && r <= 'f'
		if !digit && !letter {
			return false
		}
	}
	return true
}
