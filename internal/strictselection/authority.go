// Package strictselection owns the opt-in, in-memory Router control plane for
// selecting one Router API account for the next OpenCode turn. It is not a
// general credential broker: a paired OpenCode plugin receives one revocable
// scope capability, may publish a non-sensitive catalog, read the pending
// selection and claim/release this turn's binding. Only the trusted native
// control boundary can register a scope or write a selection.
//
// Bindings freeze the selected route and the configured credential REFERENCE at
// the plugin's first context request. The value is resolved once for the turn,
// only after the request body is validated and before capacity, and is never
// captured at claim time. A continuation reuses that exact binding; a selection
// change, configuration publication or Core restart never retargets an admitted
// turn.
package strictselection

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"sluice/internal/configured"
	"sluice/internal/credentials"
)

const (
	maxScopes          = 32
	maxCatalogEntries  = 64
	maxCatalogBytes    = 32 << 10
	maxBindings        = 256
	scopeLifetime      = 24 * time.Hour
	bindingLifetime    = 30 * time.Minute
	maxInstanceBytes   = 256
	maxLocationBytes   = 4096
	maxSessionBytes    = 256
	maxHumanRootBytes  = 256
	maxCatalogIDBytes  = 64
	maxCatalogName     = 128
	maxCatalogCaps     = 8
	maxCatalogCapBytes = 32
	maxCatalogReason   = 240
	maxHandleBytes     = 64
)

// Stable failure categories. They never carry credential, capability or
// response content.
const (
	CodeScopeCapacity        = "scope_capacity"
	CodeScopeUnknown         = "scope_unknown"
	CodeScopeRevoked         = "scope_revoked"
	CodeCapabilityInvalid    = "capability_invalid"
	CodeSelectionConflict    = "selection_conflict"
	CodeSelectionInvalid     = "selection_invalid"
	CodeSelectionMissing     = "selection_missing"
	CodeSelectionMismatch    = "selection_target_mismatch"
	CodeSelectionUnavailable = "selection_target_unavailable"
	CodeCatalogInvalid       = "catalog_invalid"
	CodeBindingCapacity      = "binding_capacity"
	CodeBindingUnknown       = "binding_unknown"
	CodeBindingTerminal      = "binding_terminal"
	CodeBindingExpired       = "binding_expired"
	CodeBindingScopeMismatch = "binding_scope_mismatch"
	CodeSessionInvalid       = "session_invalid"
	CodeHumanRootInvalid     = "human_root_invalid"
	CodeContinuationUnbound  = "continuation_unbound"
	CodeTargetUnsupported    = "target_unsupported"
	CodeFreezeFailed         = "freeze_failed"
	// CodeCredentialUnavailable reports a configured credential reference whose
	// value could not be resolved once for this turn.
	CodeCredentialUnavailable  = "credential_unavailable"
	CodeScopeExpired           = "scope_expired"
	CodeScopeInvalid           = "scope_invalid"
	CodeBindingSessionMismatch = "binding_session_mismatch"
	CodeBindingTargetMismatch  = "binding_target_mismatch"
)

// Error is one stable, safe failure category.
type Error struct{ Code string }

func (e *Error) Error() string { return e.Code }

func errf(code string) error { return &Error{Code: code} }

func isCode(err error, code string) bool {
	var e *Error
	return errors.As(err, &e) && e.Code == code
}

// CatalogEntry is the only account projection a plugin may publish. It is
// deliberately non-sensitive: no token, credential reference or account prose.
type CatalogEntry struct {
	ID           string   `json:"id"`
	Label        string   `json:"label"`
	Kind         string   `json:"kind"`
	Capabilities []string `json:"capabilities"`
	Status       string   `json:"status"`
	Reason       string   `json:"reason,omitempty"`
}

// Selection is the pending choice for the next new turn. It is not an active
// binding.
type Selection struct {
	Endpoint       string `json:"endpoint"`
	Provider       string `json:"provider"`
	Model          string `json:"model"`
	ConfigRevision string `json:"config_revision"`
	Revision       int64  `json:"revision"`
	SetAt          string `json:"set_at"`
}

// Binding is the safe, non-secret projection of one frozen turn. The opaque
// execution handle is never part of this projection.
type Binding struct {
	ID             string `json:"id"`
	SessionHash    string `json:"session_hash"`
	HumanRootHash  string `json:"human_root_hash"`
	Endpoint       string `json:"endpoint"`
	Provider       string `json:"provider"`
	Model          string `json:"model"`
	ConfigRevision string `json:"config_revision"`
	ClaimedAt      string `json:"claimed_at"`
	ExpiresAt      string `json:"expires_at"`
	State          string `json:"state"`
	FailureCode    string `json:"failure_code,omitempty"`
}

// Scope is the trusted pairing projection. Capability and credential values are
// never fields here.
type Scope struct {
	ID                string         `json:"id"`
	InstanceID        string         `json:"instance_id"`
	Location          string         `json:"location"`
	CreatedAt         string         `json:"created_at"`
	ExpiresAt         string         `json:"expires_at"`
	Revision          int64          `json:"revision"`
	SelectionRevision int64          `json:"selection_revision"`
	Catalog           []CatalogEntry `json:"catalog"`
	Selection         *Selection     `json:"selection"`
	Bindings          []Binding      `json:"bindings"`
}

// Frozen is the immutable execution snapshot created at claim time. It embeds
// the resolved route (including the configured credential REFERENCE). The
// resolved credential value is empty until this turn's first validated body
// resolves it exactly once; it never appears in JSON, a log or persistence.
type Frozen struct {
	BindingID      string
	ScopeID        string
	Session        string
	HumanRoot      string
	EndpointID     string
	ProviderID     string
	PublicModel    string
	ConfigRevision string
	Route          configured.Route
	// Credential is the once-resolved value for this binding. It is empty at
	// claim and only ever installed against the identical active binding.
	Credential string
	handle     string
}

func (f Frozen) bindingHandle() string { return f.handle }

// Freezer snapshots the selected target, including its configured credential
// reference. It must not resolve the credential value, perform routing
// heuristics or reuse a prior selection.
type Freezer interface {
	Freeze(context.Context, string, string) (Frozen, error)
}

// CredentialResolver resolves one frozen binding's configured credential value.
// It must not change the frozen route or perform routing heuristics.
type CredentialResolver interface {
	ResolveCredential(context.Context, Frozen) (Frozen, error)
}

// ClaimInput is one plugin claim. The plugin supplies only the public route,
// model and human-root prompt identity; the account comes from the pending
// selection.
type ClaimInput struct {
	Session   string
	HumanRoot string
	Endpoint  string
	Model     string
}

// ClaimResult is safe to return to the plugin. It carries the opaque binding
// handle and selected target metadata, never the credential.
type ClaimResult struct {
	Handle         string `json:"handle"`
	BindingID      string `json:"binding_id"`
	Endpoint       string `json:"endpoint"`
	Provider       string `json:"provider"`
	Model          string `json:"model"`
	ConfigRevision string `json:"config_revision"`
	ExpiresAt      string `json:"expires_at"`
}

// ScopeRevision is the trusted pairing receipt returned only through the
// control-authenticated native boundary.
type ScopeRevision struct {
	Scope      Scope  `json:"scope"`
	Capability string `json:"capability"`
	ExpiresAt  string `json:"expires_at"`
}

type bindingRecord struct {
	handle         string
	scopeID        string
	key            string
	session        string
	humanRoot      string
	input          ClaimInput
	frozen         Frozen
	claimedAt      time.Time
	expiresAt      time.Time
	state          string
	failureCode    string
	selectionRev   int64
	configRevision string
	// credentialMu shares one resolution across concurrent first requests. It
	// is innermost: it is only ever taken without the authority mutex held.
	credentialMu sync.Mutex
	// credential is the single resolved value for this binding. It is never
	// persisted, logged or exposed through ClaimResult.
	credential string
}

type scopeRecord struct {
	id                string
	instance          string
	location          string
	createdAt         time.Time
	expiresAt         time.Time
	capabilityHash    [32]byte
	revision          int64
	selectionRevision int64
	catalog           []CatalogEntry
	catalogBytes      int
	selection         *Selection
	bindings          map[string]*bindingRecord // binding ID
	keys              map[string]string         // claim key -> binding ID (terminal tombstones included)
}

// Authority is the bounded in-memory selection/binding authority. Core restart
// destroys every scope and binding; an old capability or handle cannot be
// revived by a selection or configuration write.
type Authority struct {
	mu       sync.Mutex
	now      func() time.Time
	scopes   map[string]*scopeRecord
	caps     map[[32]byte]string
	byHandle map[string]*bindingRecord
}

// NewAuthority returns an empty trial authority.
func NewAuthority() *Authority {
	return &Authority{now: time.Now, scopes: make(map[string]*scopeRecord), caps: make(map[[32]byte]string), byHandle: make(map[string]*bindingRecord)}
}

func (a *Authority) nowUTC() time.Time { return a.now().UTC() }

func stamp(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05Z") }

func randomID(n int) (string, error) {
	raw := make([]byte, n)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw), nil
}

func randomCapability() (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

func hashCapability(capability string) [32]byte { return sha256.Sum256([]byte(capability)) }

func opaqueHash(parts ...string) string {
	h := sha256.New()
	for _, part := range parts {
		fmt.Fprintf(h, "%d:", len(part))
		h.Write([]byte(part))
	}
	return hex.EncodeToString(h.Sum(nil)[:16])
}

func opaque(value string, max int) bool {
	if value == "" || len(value) > max || !utf8.ValidString(value) {
		return false
	}
	for _, r := range value {
		if r <= 0x20 || r >= 0x7f {
			return false
		}
	}
	return true
}

func printable(value string, max int) bool {
	if value == "" || len(value) > max || !utf8.ValidString(value) {
		return false
	}
	for _, r := range value {
		if r < 0x20 || r >= 0x7f && r <= 0x9f {
			return false
		}
	}
	return true
}

func validModelID(value string) bool { return credentials.ValidAccountID(value) }

func (a *Authority) sweepLocked(now time.Time) {
	for id, scope := range a.scopes {
		if !now.Before(scope.expiresAt) {
			a.removeScopeLocked(scope)
			delete(a.scopes, id)
			continue
		}
		for _, binding := range scope.bindings {
			if binding.state == "active" && !now.Before(binding.expiresAt) {
				binding.state = "expired"
				binding.failureCode = CodeBindingExpired
			}
		}
	}
}

func (a *Authority) removeScopeLocked(scope *scopeRecord) {
	delete(a.caps, scope.capabilityHash)
	for _, binding := range scope.bindings {
		delete(a.byHandle, binding.handle)
	}
}

// Register creates one trusted pairing scope. Only the control-authenticated
// native boundary calls this; the capability is returned once and is not listed
// by any read API.
func (a *Authority) Register(instance, location string) (ScopeRevision, error) {
	if !printable(instance, maxInstanceBytes) || !printable(location, maxLocationBytes) {
		return ScopeRevision{}, errf(CodeScopeInvalid)
	}
	now := a.nowUTC()
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sweepLocked(now)
	if len(a.scopes) >= maxScopes {
		return ScopeRevision{}, errf(CodeScopeCapacity)
	}
	id, err := randomID(16)
	if err != nil {
		return ScopeRevision{}, errf(CodeScopeInvalid)
	}
	capability, err := randomCapability()
	if err != nil {
		return ScopeRevision{}, errf(CodeScopeInvalid)
	}
	scope := &scopeRecord{
		id: id, instance: instance, location: location, createdAt: now, expiresAt: now.Add(scopeLifetime),
		capabilityHash: hashCapability(capability), revision: 1, selectionRevision: 0,
		catalog: []CatalogEntry{}, bindings: make(map[string]*bindingRecord), keys: make(map[string]string),
	}
	a.scopes[id] = scope
	a.caps[scope.capabilityHash] = id
	return ScopeRevision{Scope: scopeView(scope), Capability: capability, ExpiresAt: stamp(scope.expiresAt)}, nil
}

// Revoke removes a scope and every binding capability/handle immediately.
func (a *Authority) Revoke(scopeID string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	scope := a.scopes[scopeID]
	if scope == nil {
		return errf(CodeScopeUnknown)
	}
	a.removeScopeLocked(scope)
	delete(a.scopes, scopeID)
	return nil
}

// List returns the trusted scope projections. Catalog and active/terminal
// binding metadata are safe for the GUI; no capability or credential appears.
func (a *Authority) List() []Scope {
	now := a.nowUTC()
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sweepLocked(now)
	out := make([]Scope, 0, len(a.scopes))
	for _, scope := range a.scopes {
		out = append(out, scopeView(scope))
	}
	return out
}

// Lookup returns one scope projection by ID.
func (a *Authority) Lookup(scopeID string) (Scope, error) {
	now := a.nowUTC()
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sweepLocked(now)
	scope := a.scopes[scopeID]
	if scope == nil {
		return Scope{}, errf(CodeScopeUnknown)
	}
	return scopeView(scope), nil
}

func (a *Authority) byCapabilityLocked(capability string) (*scopeRecord, error) {
	if capability == "" || len(capability) > 128 {
		return nil, errf(CodeCapabilityInvalid)
	}
	id, ok := a.caps[hashCapability(capability)]
	if !ok {
		return nil, errf(CodeCapabilityInvalid)
	}
	scope := a.scopes[id]
	if scope == nil {
		return nil, errf(CodeCapabilityInvalid)
	}
	return scope, nil
}

func (a *Authority) capabilityScope(capability string) (*scopeRecord, error) {
	now := a.nowUTC()
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sweepLocked(now)
	scope, err := a.byCapabilityLocked(capability)
	if err != nil {
		return nil, err
	}
	if !now.Before(scope.expiresAt) {
		return nil, errf(CodeScopeExpired)
	}
	return scope, nil
}

func scopeView(scope *scopeRecord) Scope {
	catalog := make([]CatalogEntry, len(scope.catalog))
	for i, entry := range scope.catalog {
		entry.Capabilities = append([]string(nil), entry.Capabilities...)
		catalog[i] = entry
	}
	var selection *Selection
	if scope.selection != nil {
		copy := *scope.selection
		selection = &copy
	}
	bindings := make([]Binding, 0, len(scope.bindings))
	for _, binding := range scope.bindings {
		bindings = append(bindings, Binding{
			ID: binding.frozen.BindingID, SessionHash: opaqueHash("session", binding.session),
			HumanRootHash: opaqueHash("root", binding.humanRoot), Endpoint: binding.frozen.EndpointID,
			Provider: binding.frozen.ProviderID, Model: binding.frozen.PublicModel,
			ConfigRevision: binding.configRevision, ClaimedAt: stamp(binding.claimedAt),
			ExpiresAt: stamp(binding.expiresAt), State: binding.state, FailureCode: binding.failureCode,
		})
	}
	return Scope{
		ID: scope.id, InstanceID: scope.instance, Location: scope.location,
		CreatedAt: stamp(scope.createdAt), ExpiresAt: stamp(scope.expiresAt),
		Revision: scope.revision, SelectionRevision: scope.selectionRevision,
		Catalog: catalog, Selection: selection, Bindings: bindings,
	}
}

// PublishCatalog replaces the plugin-published, non-sensitive catalog.
func (a *Authority) PublishCatalog(capability string, entries []CatalogEntry) error {
	scope, err := a.capabilityScope(capability)
	if err != nil {
		return err
	}
	if len(entries) > maxCatalogEntries {
		return errf(CodeCatalogInvalid)
	}
	total := 0
	copied := make([]CatalogEntry, 0, len(entries))
	seen := make(map[string]bool, len(entries))
	for _, entry := range entries {
		if !printable(entry.ID, maxCatalogIDBytes) || !printable(entry.Label, maxCatalogName) ||
			!validKind(entry.Kind) || !validStatus(entry.Status) || !printable(entry.ID, maxCatalogIDBytes) ||
			seen[entry.ID] || len(entry.Capabilities) > maxCatalogCaps ||
			entry.Reason != "" && !printable(entry.Reason, maxCatalogReason) {
			return errf(CodeCatalogInvalid)
		}
		if entry.Status == "unsupported" && entry.Reason == "" {
			return errf(CodeCatalogInvalid)
		}
		if entry.Kind == "subscription" && entry.Status != "unsupported" {
			// Subscription credentials stay in OpenCode. This trial has no
			// runtime per-turn binding for them, so their catalog can never
			// claim availability or activation.
			return errf(CodeCatalogInvalid)
		}
		seen[entry.ID] = true
		copy := entry
		copy.Capabilities = make([]string, 0, len(entry.Capabilities))
		for _, capability := range entry.Capabilities {
			if !printable(capability, maxCatalogCapBytes) {
				return errf(CodeCatalogInvalid)
			}
			copy.Capabilities = append(copy.Capabilities, capability)
			total += len(capability)
		}
		total += len(copy.ID) + len(copy.Label) + len(copy.Reason)
		copied = append(copied, copy)
	}
	if total > maxCatalogBytes {
		return errf(CodeCatalogInvalid)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	// Re-read under the write lock so a concurrent revoke or expiry wins.
	a.sweepLocked(a.nowUTC())
	current := a.scopes[scope.id]
	if current == nil {
		return errf(CodeScopeUnknown)
	}
	current.catalog = copied
	current.catalogBytes = total
	current.revision++
	return nil
}

func validKind(value string) bool { return value == "api" || value == "subscription" }
func validStatus(value string) bool {
	return value == "available" || value == "unsupported" || value == "disabled"
}

// ReadSelection returns the pending selection to an authenticated scope. It is
// read-only and does not claim or freeze anything.
func (a *Authority) ReadSelection(capability string) (Selection, int64, error) {
	scope, err := a.capabilityScope(capability)
	if err != nil {
		return Selection{}, 0, err
	}
	now := a.nowUTC()
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sweepLocked(now)
	current := a.scopes[scope.id]
	if current == nil {
		return Selection{}, 0, errf(CodeScopeUnknown)
	}
	if current.selection == nil {
		return Selection{}, current.selectionRevision, errf(CodeSelectionMissing)
	}
	return *current.selection, current.selectionRevision, nil
}

// SetSelection writes the next-turn choice with a revision CAS. Active bindings
// are untouched.
func (a *Authority) SetSelection(scopeID string, expected int64, endpoint, provider, model string, view *configured.View) (Scope, error) {
	if view == nil || !credentials.ValidLinkID(endpoint) || !credentials.ValidAccountID(provider) || model != endpoint {
		return Scope{}, errf(CodeSelectionInvalid)
	}
	if _, err := view.Graph().Route(endpoint, provider); err != nil {
		return Scope{}, errf(CodeSelectionInvalid)
	}
	now := a.nowUTC()
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sweepLocked(now)
	scope := a.scopes[scopeID]
	if scope == nil {
		return Scope{}, errf(CodeScopeUnknown)
	}
	if expected != scope.selectionRevision {
		return Scope{}, errf(CodeSelectionConflict)
	}
	scope.selection = &Selection{Endpoint: endpoint, Provider: provider, Model: model, ConfigRevision: view.Revision(), Revision: scope.selectionRevision + 1, SetAt: stamp(now)}
	scope.selectionRevision++
	scope.revision++
	return scopeView(scope), nil
}

// Claim creates or returns this turn's frozen binding. The selection read,
// credential freeze and binding publication are one critical section, so a
// selection write has a definite order before or after the claim. A terminal
// binding is a tombstone: the same turn can never re-claim the current
// selection.
func (a *Authority) Claim(ctx context.Context, capability string, input ClaimInput, freezer Freezer) (ClaimResult, error) {
	if !opaque(input.Session, maxSessionBytes) || !opaque(input.HumanRoot, maxHumanRootBytes) ||
		!credentials.ValidLinkID(input.Endpoint) || !validModelID(input.Model) {
		return ClaimResult{}, errf(CodeHumanRootInvalid)
	}
	if freezer == nil {
		return ClaimResult{}, errf(CodeFreezeFailed)
	}
	scope, err := a.capabilityScope(capability)
	if err != nil {
		return ClaimResult{}, err
	}
	// The turn identity is the human root, not the current route/model. A
	// target change on the same root is a binding constraint violation, never a
	// new turn: otherwise a failed or still-running root could claim a second
	// pending selection after a selection edit.
	key := strings.Join([]string{scope.id, input.Session, input.HumanRoot}, "\x00")
	now := a.nowUTC()
	a.mu.Lock()
	defer a.mu.Unlock()
	current := a.scopes[scope.id]
	if current == nil {
		return ClaimResult{}, errf(CodeScopeUnknown)
	}
	a.sweepLocked(now)
	if existingID, ok := current.keys[key]; ok {
		existing := current.bindings[existingID]
		if existing == nil {
			return ClaimResult{}, errf(CodeBindingUnknown)
		}
		if existing.state != "active" {
			return ClaimResult{}, errf(CodeBindingTerminal)
		}
		if !now.Before(existing.expiresAt) {
			existing.state, existing.failureCode = "expired", CodeBindingExpired
			return ClaimResult{}, errf(CodeBindingExpired)
		}
		if existing.input.Endpoint != input.Endpoint || existing.input.Model != input.Model {
			return ClaimResult{}, errf(CodeBindingTargetMismatch)
		}
		return claimResult(existing), nil
	}
	if current.selection == nil {
		return ClaimResult{}, errf(CodeSelectionMissing)
	}
	if current.selection.Endpoint != input.Endpoint || current.selection.Model != input.Model {
		return ClaimResult{}, errf(CodeSelectionMismatch)
	}
	if len(current.bindings) >= maxBindings {
		return ClaimResult{}, errf(CodeBindingCapacity)
	}
	frozen, err := freezer.Freeze(ctx, current.selection.Endpoint, current.selection.Provider)
	if err != nil {
		return ClaimResult{}, errf(CodeFreezeFailed)
	}
	bindingID, err := randomID(16)
	if err != nil {
		return ClaimResult{}, errf(CodeFreezeFailed)
	}
	handle, err := randomCapability()
	if err != nil {
		return ClaimResult{}, errf(CodeFreezeFailed)
	}
	frozen.BindingID, frozen.ScopeID = bindingID, current.id
	frozen.Session, frozen.HumanRoot = input.Session, input.HumanRoot
	frozen.EndpointID, frozen.ProviderID = current.selection.Endpoint, current.selection.Provider
	frozen.Credential = ""
	frozen.handle = handle
	record := &bindingRecord{
		handle: handle, scopeID: current.id, key: key, session: input.Session, humanRoot: input.HumanRoot,
		input: input, frozen: frozen, claimedAt: now, expiresAt: now.Add(bindingLifetime),
		state: "active", selectionRev: current.selectionRevision, configRevision: frozen.ConfigRevision,
	}
	current.bindings[bindingID] = record
	current.keys[key] = bindingID
	a.byHandle[handle] = record
	current.revision++
	return claimResult(record), nil
}

func claimResult(record *bindingRecord) ClaimResult {
	return ClaimResult{
		Handle: record.handle, BindingID: record.frozen.BindingID, Endpoint: record.frozen.EndpointID,
		Provider: record.frozen.ProviderID, Model: record.frozen.PublicModel,
		ConfigRevision: record.configRevision, ExpiresAt: stamp(record.expiresAt),
	}
}

// ResolveHandle validates one execution handle and returns its immutable
// frozen snapshot. Expired, terminal, revoked and unknown handles fail closed;
// there is no fallback to the current selection.
func (a *Authority) ResolveHandle(handle string) (Frozen, error) {
	if handle == "" || len(handle) > maxHandleBytes {
		return Frozen{}, errf(CodeBindingUnknown)
	}
	now := a.nowUTC()
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sweepLocked(now)
	record := a.byHandle[handle]
	if record == nil {
		return Frozen{}, errf(CodeBindingUnknown)
	}
	scope := a.scopes[record.scopeID]
	if scope == nil {
		return Frozen{}, errf(CodeScopeRevoked)
	}
	if record.state != "active" {
		if record.state == "expired" {
			return Frozen{}, errf(CodeBindingExpired)
		}
		return Frozen{}, errf(CodeBindingTerminal)
	}
	if !now.Before(record.expiresAt) {
		record.state, record.failureCode = "expired", CodeBindingExpired
		delete(a.byHandle, handle)
		return Frozen{}, errf(CodeBindingExpired)
	}
	frozen := record.frozen
	frozen.Route.Headers = cloneMap(frozen.Route.Headers)
	frozen.Route.ProviderBody = cloneRawMap(frozen.Route.ProviderBody)
	if frozen.Route.Capabilities != nil {
		capabilities := *frozen.Route.Capabilities
		frozen.Route.Capabilities = &capabilities
	}
	frozen.Route.ModelBody = cloneRawMap(frozen.Route.ModelBody)
	frozen.Route.EndpointBody = cloneRawMap(frozen.Route.EndpointBody)
	frozen.Credential = record.credential
	frozen.handle = handle
	return frozen, nil
}

func cloneMap(in map[string]string) map[string]string {
	if in == nil {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func cloneRawMap(in map[string]json.RawMessage) map[string]json.RawMessage {
	if in == nil {
		return nil
	}
	out := make(map[string]json.RawMessage, len(in))
	for k, v := range in {
		out[k] = append(json.RawMessage(nil), v...)
	}
	return out
}

// ResolveCredential installs this binding's one credential value. It runs only
// after the request body was validated and before capacity, never at claim. The
// lookup happens outside every authority lock, and the value is installed only
// if the identical binding is still active and unexpired. Concurrent first
// requests for one binding share a single lookup. A failed lookup installs
// nothing and leaves the binding active, so the failure surfaces at dispatch.
func (a *Authority) ResolveCredential(ctx context.Context, frozen Frozen, resolver CredentialResolver) (Frozen, error) {
	if a == nil || resolver == nil {
		return Frozen{}, errf(CodeFreezeFailed)
	}
	handle := frozen.bindingHandle()
	if handle == "" {
		handle = frozen.BindingID
	}
	record, value, err := a.activeBinding(handle)
	if err != nil {
		return Frozen{}, err
	}
	if value != "" {
		frozen.Credential = value
		return frozen, nil
	}
	// Serialize this binding's first resolution outside the authority lock: a
	// slow credential source must never block another scope, claim or status
	// read. The record's credential field itself is only ever read or written
	// under the authority lock.
	record.credentialMu.Lock()
	defer record.credentialMu.Unlock()
	if _, value, err = a.activeBinding(handle); err != nil {
		return Frozen{}, err
	}
	if value != "" {
		frozen.Credential = value
		return frozen, nil
	}
	if err := ctx.Err(); err != nil {
		return Frozen{}, err
	}
	resolved, err := resolver.ResolveCredential(ctx, frozen)
	if err != nil || resolved.Credential == "" {
		return Frozen{}, errf(CodeCredentialUnavailable)
	}
	if err := a.installCredential(handle, resolved.Credential); err != nil {
		return Frozen{}, err
	}
	frozen.Credential = resolved.Credential
	return frozen, nil
}

// activeBinding re-reads one binding and its installed credential value under
// the authority lock, so the caller can prove the binding still exists, is
// active and has not expired before sharing a slow lookup.
func (a *Authority) activeBinding(handle string) (*bindingRecord, string, error) {
	if handle == "" || len(handle) > maxHandleBytes {
		return nil, "", errf(CodeBindingUnknown)
	}
	now := a.nowUTC()
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sweepLocked(now)
	record := a.byHandle[handle]
	if record == nil {
		return nil, "", errf(CodeBindingUnknown)
	}
	if a.scopes[record.scopeID] == nil {
		return nil, "", errf(CodeScopeRevoked)
	}
	if record.state != "active" {
		if record.state == "expired" {
			return nil, "", errf(CodeBindingExpired)
		}
		return nil, "", errf(CodeBindingTerminal)
	}
	if !now.Before(record.expiresAt) {
		record.state, record.failureCode = "expired", CodeBindingExpired
		return nil, "", errf(CodeBindingExpired)
	}
	return record, record.credential, nil
}

// installCredential stores the one resolved value only against the identical
// still-active binding. A revocation, expiry or replacement in the meantime
// discards the value.
func (a *Authority) installCredential(handle, value string) error {
	now := a.nowUTC()
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sweepLocked(now)
	record := a.byHandle[handle]
	if record == nil || record.state != "active" || !now.Before(record.expiresAt) || a.scopes[record.scopeID] == nil {
		return errf(CodeCredentialUnavailable)
	}
	record.credential = value
	return nil
}

// Fail marks one binding terminal. A later request with the same handle or a
// re-claim of the same turn is rejected rather than retargeted.
func (a *Authority) Fail(handle, code string) {
	if code == "" {
		code = "request_failed"
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	record := a.byHandle[handle]
	if record == nil || record.state != "active" {
		return
	}
	record.state, record.failureCode = "failed", code
	delete(a.byHandle, handle)
}

// Release marks one binding ended by its plugin. A repeat release fails closed
// with an unknown binding; it never reopens the turn.
func (a *Authority) Release(capability, handle string) error {
	scope, err := a.capabilityScope(capability)
	if err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sweepLocked(a.nowUTC())
	if a.scopes[scope.id] == nil {
		return errf(CodeScopeUnknown)
	}
	record := a.byHandle[handle]
	if record == nil {
		return errf(CodeBindingUnknown)
	}
	if record.scopeID != scope.id {
		return errf(CodeBindingScopeMismatch)
	}
	if record.state == "active" {
		record.state = "released"
	}
	delete(a.byHandle, handle)
	return nil
}
