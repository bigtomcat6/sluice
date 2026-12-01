package managedselection

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"sluice/internal/configured"
)

// Authority bounds and lifetimes. Scopes, bindings and permits are memory-only:
// a Core restart destroys every grant. Durable request/attempt facts are the
// existing store's responsibility, not this authority's.
const (
	maxScopes           = 32
	maxBindingsPerScope = 256
	maxPermitsPerBind   = 64
	scopeLifetime       = 24 * time.Hour
	bindingLifetime     = 30 * time.Minute
	permitLifetime      = 30 * time.Second
	receiptRetention    = 5 * time.Minute
)

// Additional stable failure categories owned by the authority. The wire codes
// in types.go are the shared surface; these cover lifecycle conflicts that are
// not part of a successful grant.
const (
	CodeScopeCapacity = "scope_capacity"
	CodeScopeInvalid  = "scope_invalid"
)

// Error is one stable, safe failure category. It never carries a capability,
// receipt, credential or request content.
type Error struct{ Code string }

func (e *Error) Error() string { return e.Code }

func errf(code string) error { return &Error{Code: code} }

// Frozen is the immutable execution snapshot created at claim time. For an API
// target it carries the exact route and credential value resolved under the
// claimed configuration digest. For a subscription target it carries only the
// safe target; the credential stays in OpenCode. Frozen has no JSON form and is
// never logged or persisted.
type Frozen struct {
	BindingID      string
	ScopeID        string
	Session        string
	HumanRoot      string
	Affinity       string
	Target         Target
	EndpointID     string
	ProviderID     string
	PublicModel    string
	ConfigRevision string
	// DataPath is the exact Core data-edge path advertised by an API permit.
	// The app freezes the managed Responses default /v1/responses; the legacy
	// Chat path remains an explicit compatibility entry, never a fallback. The
	// value is server-owned and never taken from the client.
	DataPath   string
	Route      configured.Route
	Credential string
	// PermitRequestID is the logical request whose single-use receipt was
	// consumed. PermitExpiresAt is the short grant deadline; both are
	// memory-only and are never sent upstream.
	PermitRequestID string
	PermitExpiresAt time.Time
	ExpiresAt       time.Time
}

// Freezer resolves the selected API target and snapshots its credential value.
// It must not perform routing heuristics, read the pending selection or reuse a
// prior selection. The returned ConfigRevision must equal the target digest;
// the authority treats a mismatch as a stale target.
type Freezer interface {
	Freeze(context.Context, Target) (Frozen, error)
}

type bindingRecord struct {
	id           string
	scopeID      string
	session      string
	humanRoot    string
	affinity     string
	selectionRev uint64
	kind         string
	target       Target
	frozen       Frozen
	state        string // claiming, active, released, failed, expired
	failureCode  string
	claimedAt    time.Time
	expiresAt    time.Time
	// permits retains one record per logical request for the life of the
	// binding. Expiring a permit's short grant window never removes its record:
	// that record is the request-id tombstone which keeps the same
	// binding_id/request_id from being granted twice. Only the receipt lookup
	// index is reclaimed; records are dropped when the binding is released or
	// expires, or when the scope is removed. maxPermitsPerBind bounds the set.
	permits map[string]*permitRecord
}

type permitRecord struct {
	bindingID  string
	scopeID    string
	requestID  string
	kind       string
	receipt    [32]byte
	hasReceipt bool
	expiresAt  time.Time
	consumed   bool
	expired    bool
}

type scopeRecord struct {
	id                string
	instance          string
	location          string
	epoch             string
	createdAt         time.Time
	expiresAt         time.Time
	capabilityHash    [32]byte
	selectionRevision uint64
	catalogRevision   uint64
	catalog           []Catalog
	pending           *PendingSelection
	bindings          map[string]*bindingRecord
	keys              map[string]string // claim key -> binding ID (terminal tombstones included)
}

// Authority is the bounded in-memory managed-selection authority.
type Authority struct {
	mu       sync.Mutex
	now      func() time.Time
	scopes   map[string]*scopeRecord
	caps     map[[32]byte]string
	bindings map[string]*bindingRecord
	receipts map[[32]byte]*permitRecord
}

// NewAuthority returns an empty authority.
func NewAuthority() *Authority {
	return &Authority{
		now:      time.Now,
		scopes:   make(map[string]*scopeRecord),
		caps:     make(map[[32]byte]string),
		bindings: make(map[string]*bindingRecord),
		receipts: make(map[[32]byte]*permitRecord),
	}
}

func (a *Authority) nowUTC() time.Time { return a.now().UTC() }

func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339) }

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

func hashSecret(value string) [32]byte { return sha256.Sum256([]byte(value)) }

func formatRevision(value uint64) string { return strconv.FormatUint(value, 10) }

func parseRevision(value string) (uint64, error) {
	if !decimalRE.MatchString(value) {
		return 0, errf(CodeSelectionInvalid)
	}
	n, err := strconv.ParseUint(value, 10, 64)
	if err != nil {
		return 0, errf(CodeSelectionInvalid)
	}
	return n, nil
}

// compareDecimal compares two canonical non-negative decimal strings by value
// without converting them to a fixed-width integer. It is used only for the
// monotonic scope epoch; config digests are compared for equality.
func compareDecimal(a, b string) int {
	if len(a) != len(b) {
		if len(a) < len(b) {
			return -1
		}
		return 1
	}
	return strings.Compare(a, b)
}

func cloneTarget(in Target) Target { return in }

func cloneCatalogList(in []Catalog) []Catalog {
	out := make([]Catalog, len(in))
	for i, entry := range in {
		entry.Models = append([]Model(nil), entry.Models...)
		for j := range entry.Models {
			entry.Models[j].Capabilities = append([]string(nil), entry.Models[j].Capabilities...)
		}
		out[i] = entry
	}
	return out
}

func cloneRoute(in configured.Route) configured.Route {
	out := in
	if in.Capabilities != nil {
		capabilities := *in.Capabilities
		out.Capabilities = &capabilities
	}
	if in.Headers != nil {
		out.Headers = make(map[string]string, len(in.Headers))
		for k, v := range in.Headers {
			out.Headers[k] = v
		}
	}
	out.ProviderBody = cloneRawMap(in.ProviderBody)
	out.ModelBody = cloneRawMap(in.ModelBody)
	out.EndpointBody = cloneRawMap(in.EndpointBody)
	out.OpenRouterQuantizations = append([]string(nil), in.OpenRouterQuantizations...)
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

func cloneFrozen(in Frozen) Frozen {
	out := in
	out.Route = cloneRoute(in.Route)
	return out
}

// claimKey is the turn tombstone identity: one scope, human root and affinity.
// The transport session may change without granting a second claim for the same
// turn; a terminal binding stays terminal.
func claimKey(scopeID, affinity, humanRoot string) string {
	return strings.Join([]string{scopeID, affinity, humanRoot}, "\x00")
}

func permitKey(bindingID, requestID string) string { return bindingID + "\x00" + requestID }

func bindingKind(target Target) string {
	if target.Kind == TargetSubscription {
		return KindSubscriptionLease
	}
	return KindAPIReceipt
}

func (a *Authority) sweepLocked(now time.Time) {
	for id, scope := range a.scopes {
		if !now.Before(scope.expiresAt) {
			a.removeScopeLocked(scope)
			delete(a.scopes, id)
			continue
		}
		for _, binding := range scope.bindings {
			if binding.state == "active" && !now.Before(binding.expiresAt) {
				a.expireBindingLocked(binding)
			}
			for _, permit := range binding.permits {
				if !now.Before(permit.expiresAt.Add(receiptRetention)) {
					// Reclaim only the receipt lookup. The permit record remains
					// as the request-id tombstone until the binding is terminal.
					permit.expired = true
					a.reclaimPermitReceiptLocked(permit)
				}
			}
		}
	}
}

// expireBindingLocked makes one binding terminal and reclaims its permit
// records and receipt index entries. The binding itself stays in the scope as
// the terminal tombstone that prevents the same turn from claiming again.
func (a *Authority) expireBindingLocked(binding *bindingRecord) {
	binding.state = "expired"
	binding.failureCode = CodeBindingExpired
	a.clearPermitsLocked(binding)
}

func (a *Authority) clearPermitsLocked(binding *bindingRecord) {
	for key, permit := range binding.permits {
		permit.consumed = true
		a.reclaimPermitReceiptLocked(permit)
		delete(binding.permits, key)
	}
}

// reclaimPermitReceiptLocked drops one receipt from the data-edge lookup index
// while retaining the permit record as the logical-request tombstone.
func (a *Authority) reclaimPermitReceiptLocked(permit *permitRecord) {
	if !permit.hasReceipt {
		return
	}
	delete(a.receipts, permit.receipt)
	permit.hasReceipt = false
}

func (a *Authority) removeScopeLocked(scope *scopeRecord) {
	delete(a.caps, scope.capabilityHash)
	for _, binding := range scope.bindings {
		delete(a.bindings, binding.id)
		a.clearPermitsLocked(binding)
	}
}

func (a *Authority) byCapabilityLocked(capability string) (*scopeRecord, error) {
	if capability == "" || len(capability) > 128 {
		return nil, errf(CodeCapabilityInvalid)
	}
	id, ok := a.caps[hashSecret(capability)]
	if !ok {
		return nil, errf(CodeCapabilityInvalid)
	}
	scope := a.scopes[id]
	if scope == nil {
		return nil, errf(CodeCapabilityInvalid)
	}
	return scope, nil
}

func (a *Authority) capabilityScope(capability string, now time.Time) (*scopeRecord, error) {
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

// Pair creates one trusted pairing scope. Only the control-authenticated native
// boundary calls this; the capability is returned once and is never listed. A
// newer epoch for the same instance/location replaces the older scope; the same
// or an older epoch is a conflict, so a capability is never reissued.
func (a *Authority) Pair(instance, location, epoch string) (PairResult, error) {
	req := PairRequest{InstanceID: instance, Location: location, Epoch: epoch}
	if err := req.Validate(); err != nil {
		return PairResult{}, errf(CodeScopeInvalid)
	}
	location = filepath.Clean(location)
	if !printable(location, 4096) {
		return PairResult{}, errf(CodeScopeInvalid)
	}
	now := a.nowUTC()
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sweepLocked(now)
	for _, scope := range a.scopes {
		if scope.instance != instance || scope.location != location {
			continue
		}
		if compareDecimal(epoch, scope.epoch) <= 0 {
			return PairResult{}, errf(CodeScopeConflict)
		}
		a.removeScopeLocked(scope)
		delete(a.scopes, scope.id)
	}
	if len(a.scopes) >= maxScopes {
		return PairResult{}, errf(CodeScopeCapacity)
	}
	id, err := randomID(16)
	if err != nil {
		return PairResult{}, errf(CodeScopeInvalid)
	}
	capability, err := randomCapability()
	if err != nil {
		return PairResult{}, errf(CodeScopeInvalid)
	}
	scope := &scopeRecord{
		id: id, instance: instance, location: location, epoch: epoch,
		createdAt: now, expiresAt: now.Add(scopeLifetime),
		capabilityHash: hashSecret(capability),
		catalog:        []Catalog{}, bindings: make(map[string]*bindingRecord), keys: make(map[string]string),
	}
	a.scopes[id] = scope
	a.caps[scope.capabilityHash] = id
	return PairResult{Scope: scopeView(scope), Capability: capability, ExpiresAt: stamp(scope.expiresAt)}, nil
}

// Revoke removes a scope, its capability, bindings and every unconsumed receipt
// immediately. A late claim or data request can only observe the removed scope
// and fails closed.
func (a *Authority) Revoke(scopeID string) error {
	if !scopeIDRE.MatchString(scopeID) {
		return errf(CodeScopeNotFound)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	scope := a.scopes[scopeID]
	if scope == nil {
		return errf(CodeScopeNotFound)
	}
	a.removeScopeLocked(scope)
	delete(a.scopes, scopeID)
	return nil
}

// List returns deterministic safe scope projections. It never resolves a
// credential or a provider account.
func (a *Authority) List() ScopeList {
	now := a.nowUTC()
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sweepLocked(now)
	ids := make([]string, 0, len(a.scopes))
	for id := range a.scopes {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]ScopeProjection, 0, len(ids))
	for _, id := range ids {
		out = append(out, scopeView(a.scopes[id]))
	}
	return ScopeList{Scopes: out}
}

// Lookup returns one safe scope projection. It never resolves a credential.
func (a *Authority) Lookup(scopeID string) (ScopeProjection, error) {
	if !scopeIDRE.MatchString(scopeID) {
		return ScopeProjection{}, errf(CodeScopeNotFound)
	}
	now := a.nowUTC()
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sweepLocked(now)
	scope := a.scopes[scopeID]
	if scope == nil {
		return ScopeProjection{}, errf(CodeScopeNotFound)
	}
	return scopeView(scope), nil
}

func scopeView(scope *scopeRecord) ScopeProjection {
	catalog := cloneCatalogList(scope.catalog)
	if catalog == nil {
		catalog = []Catalog{}
	}
	var pending *PendingSelection
	if scope.pending != nil {
		copied := *scope.pending
		copied.Target = cloneTarget(copied.Target)
		pending = &copied
	}
	var current *CurrentBinding
	var currentAt time.Time
	for _, binding := range scope.bindings {
		if binding.state != "active" {
			continue
		}
		if current != nil && !binding.claimedAt.After(currentAt) {
			continue
		}
		projection := CurrentBinding{
			BindingID: binding.id, SessionHash: opaqueHash("session", binding.session),
			HumanRootHash: opaqueHash("root", binding.humanRoot), SelectionRevision: formatRevision(binding.selectionRev),
			Target: cloneTarget(binding.target), ClaimedAt: stamp(binding.claimedAt), ExpiresAt: stamp(binding.expiresAt),
		}
		current, currentAt = &projection, binding.claimedAt
	}
	catalogRevision := ""
	if scope.catalogRevision > 0 {
		catalogRevision = formatRevision(scope.catalogRevision)
	}
	return ScopeProjection{
		ScopeID: scope.id, InstanceID: scope.instance, Location: scope.location, Epoch: scope.epoch,
		SelectionRevision: formatRevision(scope.selectionRevision), CatalogRevision: catalogRevision,
		Catalog: catalog, Pending: pending, Current: current, Status: ScopeStatusActive,
		Capabilities: Capabilities{},
	}
}

func opaqueHash(domain, value string) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s:%d:", domain, len(value))
	h.Write([]byte(value))
	return hex.EncodeToString(h.Sum(nil))
}

func validSubscriptionTarget(scope *scopeRecord, target Target) error {
	if target.Kind != TargetSubscription {
		return errf(CodeSelectionInvalid)
	}
	for _, entry := range scope.catalog {
		if entry.ConnectionRef != target.ConnectionRef {
			continue
		}
		if entry.Method == MethodUnknown || entry.Status != CatalogStatusAvailable {
			return errf(CodeTargetUnavailable)
		}
		for _, model := range entry.Models {
			if model.ID == target.Model {
				return nil
			}
		}
		return errf(CodeTargetUnavailable)
	}
	return errf(CodeTargetUnavailable)
}

// SetSelection writes only the next-turn pending target with a selection
// revision CAS. The validator is supplied by the control boundary and checks an
// API target against the current Core view (route, model, digest, allocation).
// Active bindings are never retargeted.
func (a *Authority) SetSelection(scopeID, expected string, target Target, validate func(Target) error) (ScopeProjection, error) {
	if err := target.Validate(); err != nil {
		return ScopeProjection{}, errf(CodeSelectionInvalid)
	}
	expectedRevision, err := parseRevision(expected)
	if err != nil {
		return ScopeProjection{}, errf(CodeSelectionInvalid)
	}
	if target.Kind == TargetAPI {
		if validate == nil {
			return ScopeProjection{}, errf(CodeSelectionInvalid)
		}
		if err := validate(target); err != nil {
			return ScopeProjection{}, err
		}
	}
	now := a.nowUTC()
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sweepLocked(now)
	scope := a.scopes[scopeID]
	if scope == nil {
		return ScopeProjection{}, errf(CodeScopeNotFound)
	}
	if expectedRevision != scope.selectionRevision {
		return ScopeProjection{}, errf(CodeSelectionConflict)
	}
	if target.Kind == TargetSubscription {
		if err := validSubscriptionTarget(scope, target); err != nil {
			return ScopeProjection{}, err
		}
	}
	scope.selectionRevision++
	scope.pending = &PendingSelection{
		SelectionRevision: formatRevision(scope.selectionRevision),
		Target:            cloneTarget(target),
		SetAt:             stamp(now),
	}
	return scopeView(scope), nil
}

// PublishCatalog replaces the safe multi-account catalog with epoch and
// catalog_revision CAS guards. A stale epoch or revision never writes.
func (a *Authority) PublishCatalog(capability, epoch, expected string, catalog []Catalog) (string, error) {
	req := CatalogPublishRequest{Epoch: epoch, CatalogRevision: expected, Catalog: catalog}
	if err := req.Validate(); err != nil {
		return "", errf(CodeCatalogInvalid)
	}
	expectedRevision, err := parseRevision(expected)
	if err != nil {
		return "", errf(CodeCatalogInvalid)
	}
	now := a.nowUTC()
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sweepLocked(now)
	scope, err := a.byCapabilityLocked(capability)
	if err != nil {
		return "", err
	}
	if !now.Before(scope.expiresAt) {
		return "", errf(CodeScopeExpired)
	}
	if scope.epoch != epoch || expectedRevision != scope.catalogRevision {
		return "", errf(CodeCatalogConflict)
	}
	scope.catalog = cloneCatalogList(catalog)
	if scope.catalog == nil {
		scope.catalog = []Catalog{}
	}
	scope.catalogRevision++
	return formatRevision(scope.catalogRevision), nil
}

// Claim creates or idempotently reuses one frozen turn. The pending read,
// selection CAS and binding publication are one critical section. The external
// freeze runs outside the lock; a recheck before publication prevents a late
// claim from reviving a revoked scope or a changed selection.
func (a *Authority) Claim(ctx context.Context, capability string, req ClaimRequest, freezer Freezer) (ClaimResponse, error) {
	if err := req.Validate(); err != nil {
		return ClaimResponse{}, errf(CodeSelectionInvalid)
	}
	requestRevision, err := parseRevision(req.SelectionRevision)
	if err != nil {
		return ClaimResponse{}, errf(CodeSelectionInvalid)
	}
	if freezer == nil {
		return ClaimResponse{}, errf(CodeTargetUnavailable)
	}
	now := a.nowUTC()
	a.mu.Lock()
	a.sweepLocked(now)
	scope, err := a.byCapabilityLocked(capability)
	if err != nil {
		a.mu.Unlock()
		return ClaimResponse{}, err
	}
	if !now.Before(scope.expiresAt) {
		a.mu.Unlock()
		return ClaimResponse{}, errf(CodeScopeExpired)
	}
	key := claimKey(scope.id, req.Affinity, req.HumanRoot)
	if id, ok := scope.keys[key]; ok {
		existing := scope.bindings[id]
		if existing == nil {
			a.mu.Unlock()
			return ClaimResponse{}, errf(CodeBindingNotFound)
		}
		switch existing.state {
		case "active":
			if !now.Before(existing.expiresAt) {
				a.expireBindingLocked(existing)
				a.mu.Unlock()
				return ClaimResponse{}, errf(CodeBindingExpired)
			}
			// A same-turn retry reuses the frozen binding and never re-reads the
			// current pending selection or retargets it.
			response := claimResponse(existing)
			a.mu.Unlock()
			return response, nil
		case "claiming":
			a.mu.Unlock()
			return ClaimResponse{}, errf(CodeClaimConflict)
		default:
			a.mu.Unlock()
			return ClaimResponse{}, errf(CodeBindingTerminal)
		}
	}
	if scope.pending == nil {
		a.mu.Unlock()
		return ClaimResponse{}, errf(CodeSelectionConflict)
	}
	if requestRevision != scope.selectionRevision || scope.pending.SelectionRevision != req.SelectionRevision {
		a.mu.Unlock()
		return ClaimResponse{}, errf(CodeSelectionConflict)
	}
	if len(scope.bindings) >= maxBindingsPerScope {
		a.mu.Unlock()
		return ClaimResponse{}, errf(CodeBindingCapacity)
	}
	target := cloneTarget(scope.pending.Target)
	if target.Kind == TargetSubscription {
		if err := validSubscriptionTarget(scope, target); err != nil {
			a.mu.Unlock()
			return ClaimResponse{}, err
		}
	}
	id, err := randomID(16)
	if err != nil {
		a.mu.Unlock()
		return ClaimResponse{}, errf(CodeClaimConflict)
	}
	record := &bindingRecord{
		id: id, scopeID: scope.id, session: req.Session, humanRoot: req.HumanRoot, affinity: req.Affinity,
		selectionRev: requestRevision, kind: bindingKind(target), target: target,
		state: "claiming", claimedAt: now, expiresAt: now.Add(bindingLifetime),
		permits: make(map[string]*permitRecord),
	}
	scope.bindings[id] = record
	scope.keys[key] = id
	a.bindings[id] = record
	a.mu.Unlock()

	var frozen Frozen
	if target.Kind == TargetAPI {
		frozen, err = freezer.Freeze(ctx, target)
		if err != nil {
			a.abandonClaim(scope.id, record)
			return ClaimResponse{}, freezeError(err)
		}
		if frozen.ConfigRevision != target.ConfigRevision {
			a.abandonClaim(scope.id, record)
			return ClaimResponse{}, errf(CodeTargetUnavailable)
		}
	} else {
		frozen = Frozen{Target: target, EndpointID: "", PublicModel: target.Model}
	}

	now = a.nowUTC()
	a.mu.Lock()
	a.sweepLocked(now)
	current := a.scopes[scope.id]
	if current == nil {
		a.dropClaimLocked(scope.id, record)
		a.mu.Unlock()
		return ClaimResponse{}, errf(CodeScopeRevoked)
	}
	if !now.Before(current.expiresAt) {
		a.dropClaimLocked(scope.id, record)
		a.mu.Unlock()
		return ClaimResponse{}, errf(CodeScopeExpired)
	}
	if current.selectionRevision != requestRevision || current.pending == nil ||
		current.pending.SelectionRevision != req.SelectionRevision || current.pending.Target != target {
		a.dropClaimLocked(scope.id, record)
		a.mu.Unlock()
		return ClaimResponse{}, errf(CodeSelectionConflict)
	}
	if target.Kind == TargetSubscription {
		if err := validSubscriptionTarget(current, target); err != nil {
			a.dropClaimLocked(scope.id, record)
			a.mu.Unlock()
			return ClaimResponse{}, err
		}
	}
	if record.state != "claiming" || current.bindings[record.id] != record {
		a.dropClaimLocked(scope.id, record)
		a.mu.Unlock()
		return ClaimResponse{}, errf(CodeClaimConflict)
	}
	record.state = "active"
	record.claimedAt = now
	record.expiresAt = now.Add(bindingLifetime)
	record.frozen = frozen
	record.frozen.BindingID = record.id
	record.frozen.ScopeID = scope.id
	record.frozen.Session = req.Session
	record.frozen.HumanRoot = req.HumanRoot
	record.frozen.Affinity = req.Affinity
	record.frozen.Target = cloneTarget(target)
	record.frozen.ExpiresAt = record.expiresAt
	response := claimResponse(record)
	a.mu.Unlock()
	return response, nil
}

func freezeError(err error) error {
	var managed *Error
	if errors.As(err, &managed) {
		return managed
	}
	return errf(CodeTargetUnavailable)
}

func (a *Authority) abandonClaim(scopeID string, record *bindingRecord) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.dropClaimLocked(scopeID, record)
}

func (a *Authority) dropClaimLocked(scopeID string, record *bindingRecord) {
	if record == nil {
		return
	}
	scope := a.scopes[scopeID]
	if scope != nil && scope.bindings[record.id] == record {
		delete(scope.bindings, record.id)
		for key, id := range scope.keys {
			if id == record.id {
				delete(scope.keys, key)
				break
			}
		}
	}
	a.clearPermitsLocked(record)
	delete(a.bindings, record.id)
}

func claimResponse(record *bindingRecord) ClaimResponse {
	return ClaimResponse{
		Kind: record.kind, BindingID: record.id, SelectionRevision: formatRevision(record.selectionRev),
		Target: cloneTarget(record.target), ExpiresAt: stamp(record.expiresAt),
	}
}

// Permit grants exactly one logical request for one active binding. A repeated
// binding_id/request_id is never granted twice. The API branch returns a
// single-use receipt and the complete data endpoint (the managed Responses
// default, with the legacy Chat edge retained only as an explicit compatibility
// entry); the subscription branch returns only a short permission window and
// never a Router data-edge secret.
func (a *Authority) Permit(capability string, req SendPermitRequest, dataBase string) (SendPermitResponse, error) {
	if err := req.Validate(); err != nil {
		return SendPermitResponse{}, errf(CodeSelectionInvalid)
	}
	if dataBase == "" || !printable(dataBase, 2048) {
		return SendPermitResponse{}, errf(CodeTargetUnavailable)
	}
	now := a.nowUTC()
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sweepLocked(now)
	scope, err := a.byCapabilityLocked(capability)
	if err != nil {
		return SendPermitResponse{}, err
	}
	if !now.Before(scope.expiresAt) {
		return SendPermitResponse{}, errf(CodeScopeExpired)
	}
	binding := a.bindings[req.BindingID]
	if binding == nil {
		return SendPermitResponse{}, errf(CodeBindingNotFound)
	}
	if binding.scopeID != scope.id {
		return SendPermitResponse{}, errf(CodeBindingScopeMismatch)
	}
	if binding.state != "active" {
		if binding.state == "expired" {
			return SendPermitResponse{}, errf(CodeBindingExpired)
		}
		return SendPermitResponse{}, errf(CodeBindingTerminal)
	}
	if !now.Before(binding.expiresAt) {
		a.expireBindingLocked(binding)
		return SendPermitResponse{}, errf(CodeBindingExpired)
	}
	key := permitKey(binding.id, req.RequestID)
	// Expired and consumed records stay in the map as request-id tombstones.
	// Any existing key is a duplicate, never reusable capacity.
	if _, exists := binding.permits[key]; exists {
		return SendPermitResponse{}, errf(CodePermitConsumed)
	}
	if len(binding.permits) >= maxPermitsPerBind {
		return SendPermitResponse{}, errf(CodePermitConflict)
	}
	expiresAt := now.Add(permitLifetime)
	if expiresAt.After(binding.expiresAt) {
		expiresAt = binding.expiresAt
	}
	permit := &permitRecord{bindingID: binding.id, scopeID: scope.id, requestID: req.RequestID, kind: binding.kind, expiresAt: expiresAt}
	if binding.kind == KindAPIReceipt {
		if binding.frozen.DataPath == "" {
			return SendPermitResponse{}, errf(CodeTargetUnsupported)
		}
		receipt, err := randomCapability()
		if err != nil {
			return SendPermitResponse{}, errf(CodePermitConflict)
		}
		permit.receipt = hashSecret(receipt)
		permit.hasReceipt = true
		binding.permits[key] = permit
		a.receipts[permit.receipt] = permit
		return SendPermitResponse{
			Kind: KindAPIReceipt, BindingID: binding.id, RequestID: req.RequestID,
			Receipt: receipt, DataEndpoint: strings.TrimRight(dataBase, "/") + binding.frozen.DataPath,
			ExpiresAt: stamp(expiresAt),
		}, nil
	}
	binding.permits[key] = permit
	return SendPermitResponse{
		Kind: KindSubscriptionLease, BindingID: binding.id, RequestID: req.RequestID,
		PermissionValidUntil: stamp(expiresAt),
	}, nil
}

// ConsumeReceipt consumes one API data-edge receipt exactly once. A consumed,
// expired, revoked or subscription permit is refused. The returned snapshot is
// the frozen route and credential; consuming it is not proof that a send
// happened.
func (a *Authority) ConsumeReceipt(receipt string) (Frozen, error) {
	if receipt == "" || len(receipt) > 1024 {
		return Frozen{}, errf(CodePermitExpired)
	}
	now := a.nowUTC()
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sweepLocked(now)
	permit := a.receipts[hashSecret(receipt)]
	if permit == nil || !permit.hasReceipt {
		return Frozen{}, errf(CodePermitExpired)
	}
	if permit.expired || !now.Before(permit.expiresAt) {
		permit.expired = true
		return Frozen{}, errf(CodePermitExpired)
	}
	if permit.consumed {
		return Frozen{}, errf(CodePermitConsumed)
	}
	scope := a.scopes[permit.scopeID]
	if scope == nil {
		return Frozen{}, errf(CodeScopeRevoked)
	}
	binding := a.bindings[permit.bindingID]
	if binding == nil || binding.scopeID != scope.id {
		return Frozen{}, errf(CodeBindingTerminal)
	}
	if binding.state != "active" {
		if binding.state == "expired" {
			return Frozen{}, errf(CodeBindingExpired)
		}
		return Frozen{}, errf(CodeBindingTerminal)
	}
	if !now.Before(binding.expiresAt) {
		a.expireBindingLocked(binding)
		return Frozen{}, errf(CodeBindingExpired)
	}
	permit.consumed = true
	frozen := cloneFrozen(binding.frozen)
	frozen.PermitRequestID = permit.requestID
	frozen.PermitExpiresAt = permit.expiresAt
	return frozen, nil
}

// VerifySend is the final pre-transport lifecycle fence. It proves the scope
// and binding are still active and that the consumed receipt belongs to this
// exact frozen target. It does not resolve a credential or inspect the current
// configuration; the app performs those checks before calling it.
func (a *Authority) VerifySend(frozen Frozen) error {
	if frozen.BindingID == "" || frozen.ScopeID == "" {
		return errf(CodeBindingNotFound)
	}
	now := a.nowUTC()
	if !frozen.PermitExpiresAt.IsZero() && !now.Before(frozen.PermitExpiresAt) {
		return errf(CodePermitExpired)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sweepLocked(now)
	scope := a.scopes[frozen.ScopeID]
	if scope == nil {
		return errf(CodeScopeRevoked)
	}
	if !now.Before(scope.expiresAt) {
		return errf(CodeScopeExpired)
	}
	binding := a.bindings[frozen.BindingID]
	if binding == nil || binding.scopeID != scope.id {
		return errf(CodeBindingTerminal)
	}
	if binding.state != "active" {
		if binding.state == "expired" {
			return errf(CodeBindingExpired)
		}
		return errf(CodeBindingTerminal)
	}
	if !now.Before(binding.expiresAt) {
		a.expireBindingLocked(binding)
		return errf(CodeBindingExpired)
	}
	if binding.target != frozen.Target || binding.kind != KindAPIReceipt {
		return errf(CodeBindingTerminal)
	}
	return nil
}

// Release makes one binding terminal with a closed reason. A repeat release or
// a wrong-scope binding fails closed and never resurrects a permit.
func (a *Authority) Release(capability string, req ReleaseRequest) error {
	if err := req.Validate(); err != nil {
		return errf(CodeSelectionInvalid)
	}
	now := a.nowUTC()
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sweepLocked(now)
	scope, err := a.byCapabilityLocked(capability)
	if err != nil {
		return err
	}
	if !now.Before(scope.expiresAt) {
		return errf(CodeScopeExpired)
	}
	binding := a.bindings[req.BindingID]
	if binding == nil {
		return errf(CodeBindingNotFound)
	}
	if binding.scopeID != scope.id {
		return errf(CodeBindingScopeMismatch)
	}
	if binding.state != "active" {
		if binding.state == "expired" {
			return errf(CodeBindingExpired)
		}
		return errf(CodeBindingTerminal)
	}
	binding.state = "released"
	binding.failureCode = req.Reason
	a.clearPermitsLocked(binding)
	return nil
}

// ScopeForCapability returns the safe projection for an authenticated plugin
// capability. It is used only for request-side scope checks; no credential is
// resolved.
func (a *Authority) ScopeForCapability(capability string) (ScopeProjection, error) {
	now := a.nowUTC()
	scope, err := a.capabilityScope(capability, now)
	if err != nil {
		return ScopeProjection{}, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	current := a.scopes[scope.id]
	if current == nil {
		return ScopeProjection{}, errf(CodeScopeRevoked)
	}
	return scopeView(current), nil
}
