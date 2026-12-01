// Package managedselection owns the shared wire contract for the additive
// /api/v3/opencode-managed control namespace. It contains bounded public DTOs
// and closed-value validation only; the authority, data edge and HTTP handlers
// live in their owning packages.
//
// The contract keeps the existing /api/v3/opencode namespace untouched. A
// managed scope is identified by a 32-hex scope_id and an opaque capability;
// the capability is a native-only secret and never part of ScopeProjection.
package managedselection

import (
	"encoding/json"
	"fmt"
	"regexp"
	"time"
	"unicode/utf8"
)

// Target kinds. An API target names an ordinary saved route/provider/model and
// the Core's real 64-hex configuration digest. A subscription target names an
// opaque connection reference and a model; the connection method stays in the
// safe catalog projection.
const (
	TargetAPI          = "api"
	TargetSubscription = "subscription"
)

// Claim and permit kinds. api_receipt authorizes the Core data edge; the
// subscription_lease authorizes the plugin's private native send path.
const (
	KindAPIReceipt        = "api_receipt"
	KindSubscriptionLease = "subscription_lease"
)

// Safe catalog methods. The three method IDs are the fixed OpenCode 2.2.5
// ChatGPT OAuth methods; unknown is the unpublished/undetermined state.
const (
	MethodTokenSharing = "chatgpt-token-sharing"
	MethodBrowser      = "chatgpt-browser"
	MethodHeadless     = "chatgpt-headless"
	MethodUnknown      = "unknown"
)

// Safe catalog status values. They describe the connection, never a native
// credential, account, client or token.
const (
	CatalogStatusUnknown     = "unknown"
	CatalogStatusAvailable   = "available"
	CatalogStatusNeedsAuth   = "needs_auth"
	CatalogStatusUnavailable = "unavailable"
)

// Scope lifecycle states. Reads only return live scopes; revoked or expired
// scopes are refused rather than authorized.
const (
	ScopeStatusActive  = "active"
	ScopeStatusExpired = "expired"
	ScopeStatusRevoked = "revoked"
)

// Closed release reasons. A released binding is terminal.
const (
	ReleaseCompleted = "completed"
	ReleaseCancelled = "cancelled"
	ReleaseFailed    = "failed"
	ReleaseExpired   = "expired"
)

// Stable machine-readable failure codes for the managed namespace. Generic
// transport failures keep the existing control API codes.
const (
	CodeManagedAllocationUnsupported = "managed_allocation_unsupported"
	CodeSelectionConflict            = "selection_conflict"
	CodeSelectionInvalid             = "selection_invalid"
	CodeCatalogInvalid               = "catalog_invalid"
	CodeCatalogConflict              = "catalog_conflict"
	CodeScopeConflict                = "scope_conflict"
	CodeScopeNotFound                = "scope_not_found"
	CodeScopeRevoked                 = "scope_revoked"
	CodeScopeExpired                 = "scope_expired"
	CodeCapabilityInvalid            = "capability_invalid"
	CodeClaimConflict                = "claim_conflict"
	CodeBindingCapacity              = "binding_capacity"
	CodeBindingNotFound              = "binding_not_found"
	CodeBindingTerminal              = "binding_terminal"
	CodeBindingExpired               = "binding_expired"
	CodeBindingScopeMismatch         = "binding_scope_mismatch"
	CodePermitConflict               = "permit_conflict"
	CodePermitConsumed               = "permit_consumed"
	CodePermitExpired                = "permit_expired"
	CodeHistoryIncompatible          = "history_incompatible"
	CodeTargetUnsupported            = "target_unsupported"
	CodeTargetUnavailable            = "target_unavailable"
	CodeCredentialUnavailable        = "credential_unavailable"
)

var (
	decimalRE    = regexp.MustCompile(`^(0|[1-9][0-9]{0,18})$`)
	endpointRE   = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)
	providerRE   = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	modelRE      = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	configRevRE  = regexp.MustCompile(`^[0-9a-f]{64}$`)
	scopeIDRE    = regexp.MustCompile(`^[0-9a-f]{32}$`)
	opaqueRE     = regexp.MustCompile(`^[A-Za-z0-9._~-]+$`)
	capabilityRE = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	bindingIDRE  = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
)

// Target is the closed next-turn target union. Only the fields of the selected
// kind are emitted; Validate rejects a cross-kind field.
type Target struct {
	Kind     string `json:"kind"`
	Endpoint string `json:"endpoint,omitempty"`
	Provider string `json:"provider,omitempty"`
	Model    string `json:"model"`
	// ConfigRevision is the Core's real 64-hex configuration digest. It is
	// compared for equality, never parsed as a number or sorted; the authority
	// maps the target to the frozen route/provider/model/credential.
	ConfigRevision string `json:"config_revision,omitempty"`
	ConnectionRef  string `json:"connection_ref,omitempty"`
}

// Validate enforces the closed API/subscription branch and the existing
// endpoint/provider ID grammars.
func (t Target) Validate() error {
	switch t.Kind {
	case TargetAPI:
		if t.ConnectionRef != "" {
			return invalid("api target must not carry connection_ref")
		}
		if !endpointRE.MatchString(t.Endpoint) {
			return invalid("api target endpoint is invalid")
		}
		if !providerRE.MatchString(t.Provider) {
			return invalid("api target provider is invalid")
		}
		if !modelRE.MatchString(t.Model) {
			return invalid("api target model is invalid")
		}
		if !configRevRE.MatchString(t.ConfigRevision) {
			return invalid("api target config_revision must be a 64-hex configuration digest")
		}
	case TargetSubscription:
		if t.Endpoint != "" || t.Provider != "" || t.ConfigRevision != "" {
			return invalid("subscription target must not carry endpoint, provider or config_revision")
		}
		if !opaqueRE.MatchString(t.ConnectionRef) || len(t.ConnectionRef) > 256 {
			return invalid("subscription target connection_ref is invalid")
		}
		if !modelRE.MatchString(t.Model) {
			return invalid("subscription target model is invalid")
		}
	default:
		return invalid("target kind is unknown")
	}
	return nil
}

// UnmarshalJSON keeps the closed target union closed even though one Go struct
// carries both branches. The HTTP handler still rejects duplicate keys before
// decoding.
func (t *Target) UnmarshalJSON(raw []byte) error {
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err != nil {
		return invalid("target must be a JSON object")
	}
	var kind string
	if err := json.Unmarshal(object["kind"], &kind); err != nil {
		return invalid("target kind must be a string")
	}
	allowed := map[string]bool{"kind": true, "model": true}
	switch kind {
	case TargetAPI:
		allowed["endpoint"], allowed["provider"], allowed["config_revision"] = true, true, true
	case TargetSubscription:
		allowed["connection_ref"] = true
	default:
		return invalid("target kind is unknown")
	}
	for key := range object {
		if !allowed[key] {
			return invalid("target has unsupported field %q", key)
		}
	}
	type alias Target
	var decoded alias
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return invalid("target fields are invalid")
	}
	*t = Target(decoded)
	return nil
}

// Capabilities is the fixed managed declaration. Both values are false: the
// contract promises neither allocation paths nor automatic retry.
type Capabilities struct {
	AllocationSupported bool `json:"allocation_supported"`
	AutomaticRetry      bool `json:"automatic_retry"`
}

// Validate rejects a producer that would overstate managed behavior.
func (c Capabilities) Validate() error {
	if c.AllocationSupported || c.AutomaticRetry {
		return invalid("managed capabilities must keep allocation_supported and automatic_retry false")
	}
	return nil
}

// Model is one safe catalog profile. Capabilities describe the model profile;
// they are not subscription eligibility.
type Model struct {
	ID           string   `json:"id"`
	Label        string   `json:"label,omitempty"`
	Capabilities []string `json:"capabilities"`
}

// Validate bounds the safe profile fields.
func (m Model) Validate() error {
	if !modelRE.MatchString(m.ID) {
		return invalid("catalog model id is invalid")
	}
	if m.Label != "" && !printable(m.Label, 128) {
		return invalid("catalog model label is invalid")
	}
	if len(m.Capabilities) > 8 {
		return invalid("catalog model has too many capabilities")
	}
	seen := make(map[string]bool, len(m.Capabilities))
	for _, capability := range m.Capabilities {
		if !printable(capability, 32) {
			return invalid("catalog model capability is invalid")
		}
		if seen[capability] {
			return invalid("catalog model capability is duplicated")
		}
		seen[capability] = true
	}
	return nil
}

// Catalog is the safe connection projection. An unpublished scope uses empty
// connection_ref/label, method unknown, status unknown and no models.
type Catalog struct {
	ConnectionRef string  `json:"connection_ref"`
	Label         string  `json:"label"`
	Method        string  `json:"method"`
	Status        string  `json:"status"`
	Models        []Model `json:"models"`
}

// Validate bounds the catalog and every safe model profile.
func (c Catalog) Validate() error {
	if c.ConnectionRef != "" && (!opaqueRE.MatchString(c.ConnectionRef) || len(c.ConnectionRef) > 256) {
		return invalid("catalog connection_ref is invalid")
	}
	if c.Label != "" && !printable(c.Label, 128) {
		return invalid("catalog label is invalid")
	}
	if !validMethod(c.Method) {
		return invalid("catalog method is unknown")
	}
	if !validCatalogStatus(c.Status) {
		return invalid("catalog status is unknown")
	}
	if len(c.Models) > 64 {
		return invalid("catalog has too many models")
	}
	seen := make(map[string]bool, len(c.Models))
	for _, model := range c.Models {
		if err := model.Validate(); err != nil {
			return err
		}
		if seen[model.ID] {
			return invalid("catalog model id is duplicated")
		}
		seen[model.ID] = true
	}
	return nil
}

// PendingSelection is the next-turn selection. It never retargets an active
// binding.
type PendingSelection struct {
	SelectionRevision string `json:"selection_revision"`
	Target            Target `json:"target"`
	SetAt             string `json:"set_at"`
}

// CurrentBinding is the active safe binding projection. It carries hashes, not
// raw session or human-root identifiers, and no receipt or lease capability.
type CurrentBinding struct {
	BindingID         string `json:"binding_id"`
	SessionHash       string `json:"session_hash"`
	HumanRootHash     string `json:"human_root_hash"`
	SelectionRevision string `json:"selection_revision"`
	Target            Target `json:"target"`
	ClaimedAt         string `json:"claimed_at"`
	ExpiresAt         string `json:"expires_at"`
}

// ScopeProjection is the only scope object a WebView may receive. The scope
// capability is deliberately absent. Catalog is an array because one OpenCode
// instance may report several safe accounts.
type ScopeProjection struct {
	ScopeID           string            `json:"scope_id"`
	InstanceID        string            `json:"instance_id"`
	Location          string            `json:"location"`
	Epoch             string            `json:"epoch"`
	SelectionRevision string            `json:"selection_revision"`
	CatalogRevision   string            `json:"catalog_revision,omitempty"`
	Catalog           []Catalog         `json:"catalog"`
	Pending           *PendingSelection `json:"pending"`
	Current           *CurrentBinding   `json:"current"`
	Status            string            `json:"status"`
	Capabilities      Capabilities      `json:"capabilities"`
}

// ScopeList is the trusted native list projection.
type ScopeList struct {
	Scopes []ScopeProjection `json:"scopes"`
}

// PairRequest creates one scope for an OpenCode instance/location and its
// current decimal epoch.
type PairRequest struct {
	InstanceID string `json:"instance_id"`
	Location   string `json:"location"`
	Epoch      string `json:"epoch"`
}

// Validate bounds the pairing input.
func (r PairRequest) Validate() error {
	if !printable(r.InstanceID, 256) {
		return invalid("instance_id is invalid")
	}
	if !printable(r.Location, 4096) {
		return invalid("location is invalid")
	}
	if !decimalRE.MatchString(r.Epoch) {
		return invalid("epoch must be a canonical decimal string")
	}
	return nil
}

// PairResult is the one-time native pairing receipt. Capability is a sibling of
// the safe projection and must be written only to a private native file.
type PairResult struct {
	Scope      ScopeProjection `json:"scope"`
	Capability string          `json:"capability"`
	ExpiresAt  string          `json:"expires_at"`
}

// Validate bounds the one-time receipt before native code writes it.
func (r PairResult) Validate() error {
	if !scopeIDRE.MatchString(r.Scope.ScopeID) {
		return invalid("scope_id is invalid")
	}
	if !capabilityRE.MatchString(r.Capability) || len(r.Capability) > 128 {
		return invalid("capability is invalid")
	}
	if !validTimestamp(r.ExpiresAt) {
		return invalid("expires_at must be RFC3339")
	}
	return nil
}

// SelectionRequest writes only the next-turn pending target with a
// selection_revision compare-and-swap.
type SelectionRequest struct {
	SelectionRevision string `json:"selection_revision"`
	Target            Target `json:"target"`
}

// Validate bounds the selection write.
func (r SelectionRequest) Validate() error {
	if !decimalRE.MatchString(r.SelectionRevision) {
		return invalid("selection_revision must be a canonical decimal string")
	}
	return r.Target.Validate()
}

// RevokeResult acknowledges scope revocation.
type RevokeResult struct {
	Revoked bool `json:"revoked"`
}

// CatalogPublishRequest publishes the safe multi-account catalog with epoch
// and catalog_revision compare-and-swap guards.
type CatalogPublishRequest struct {
	Epoch           string    `json:"epoch"`
	CatalogRevision string    `json:"catalog_revision"`
	Catalog         []Catalog `json:"catalog"`
}

// Validate bounds the publication and requires a real connection identity for
// every entry. An empty array is a valid "no recognized account" publication.
func (r CatalogPublishRequest) Validate() error {
	if !decimalRE.MatchString(r.Epoch) {
		return invalid("epoch must be a canonical decimal string")
	}
	if !decimalRE.MatchString(r.CatalogRevision) {
		return invalid("catalog_revision must be a canonical decimal string")
	}
	return ValidateCatalogList(r.Catalog)
}

// ValidateCatalogList bounds one safe catalog publication. Every published
// entry needs its own opaque connection reference and label; duplicates and
// oversized input are rejected. Unknown status is allowed in the catalog but
// can never be selected or claimed.
func ValidateCatalogList(catalog []Catalog) error {
	if catalog == nil {
		return invalid("catalog must be a JSON array")
	}
	if len(catalog) > 64 {
		return invalid("catalog has too many entries")
	}
	total := 0
	seen := make(map[string]bool, len(catalog))
	for _, entry := range catalog {
		if err := entry.Validate(); err != nil {
			return err
		}
		if entry.ConnectionRef == "" {
			return invalid("catalog connection_ref is required")
		}
		if entry.Label == "" {
			return invalid("catalog label is required")
		}
		if seen[entry.ConnectionRef] {
			return invalid("catalog connection_ref is duplicated")
		}
		seen[entry.ConnectionRef] = true
		total += len(entry.ConnectionRef) + len(entry.Label)
		for _, model := range entry.Models {
			total += len(model.ID) + len(model.Label)
			for _, capability := range model.Capabilities {
				total += len(capability)
			}
		}
	}
	if total > 32<<10 {
		return invalid("catalog is too large")
	}
	return nil
}

// CatalogPublishResult returns the new catalog revision.
type CatalogPublishResult struct {
	CatalogRevision string `json:"catalog_revision"`
}

// ClaimRequest creates or idempotently reuses one frozen turn. The target is
// never accepted from the client; it comes only from the current pending
// selection.
type ClaimRequest struct {
	SelectionRevision string `json:"selection_revision"`
	Session           string `json:"session"`
	Affinity          string `json:"affinity"`
	HumanRoot         string `json:"human_root"`
}

// Validate bounds the claim input.
func (r ClaimRequest) Validate() error {
	if !decimalRE.MatchString(r.SelectionRevision) {
		return invalid("selection_revision must be a canonical decimal string")
	}
	if !printable(r.Session, 256) {
		return invalid("session is invalid")
	}
	if !printable(r.Affinity, 256) {
		return invalid("affinity is invalid")
	}
	if !printable(r.HumanRoot, 256) {
		return invalid("human_root is invalid")
	}
	return nil
}

// ClaimResponse is the plugin-only frozen binding. Kind is api_receipt or
// subscription_lease and must match the target kind.
type ClaimResponse struct {
	Kind              string `json:"kind"`
	BindingID         string `json:"binding_id"`
	SelectionRevision string `json:"selection_revision"`
	Target            Target `json:"target"`
	ExpiresAt         string `json:"expires_at"`
}

// Validate enforces the branch discriminator and common binding fields.
func (r ClaimResponse) Validate() error {
	if r.Kind != KindAPIReceipt && r.Kind != KindSubscriptionLease {
		return invalid("claim kind is unknown")
	}
	if !bindingIDRE.MatchString(r.BindingID) || len(r.BindingID) > 64 {
		return invalid("binding_id is invalid")
	}
	if !decimalRE.MatchString(r.SelectionRevision) {
		return invalid("selection_revision must be a canonical decimal string")
	}
	if err := r.Target.Validate(); err != nil {
		return err
	}
	if r.Kind == KindAPIReceipt && r.Target.Kind != TargetAPI {
		return invalid("api_receipt requires an api target")
	}
	if r.Kind == KindSubscriptionLease && r.Target.Kind != TargetSubscription {
		return invalid("subscription_lease requires a subscription target")
	}
	if !validTimestamp(r.ExpiresAt) {
		return invalid("expires_at must be RFC3339")
	}
	return nil
}

// SendPermitRequest authorizes exactly one logical request for a binding.
type SendPermitRequest struct {
	BindingID string `json:"binding_id"`
	RequestID string `json:"request_id"`
}

// Validate bounds the permit input.
func (r SendPermitRequest) Validate() error {
	if !bindingIDRE.MatchString(r.BindingID) || len(r.BindingID) > 64 {
		return invalid("binding_id is invalid")
	}
	if !opaqueRE.MatchString(r.RequestID) || len(r.RequestID) > 128 {
		return invalid("request_id is invalid")
	}
	return nil
}

// SendPermitResponse is the plugin-only permit union. api_receipt carries one
// single-use receipt and the data endpoint; subscription_lease carries only the
// permission validity window.
type SendPermitResponse struct {
	Kind                 string `json:"kind"`
	BindingID            string `json:"binding_id"`
	RequestID            string `json:"request_id"`
	Receipt              string `json:"receipt,omitempty"`
	DataEndpoint         string `json:"data_endpoint,omitempty"`
	ExpiresAt            string `json:"expires_at,omitempty"`
	PermissionValidUntil string `json:"permission_valid_until,omitempty"`
}

// Validate enforces exactly one permit branch and rejects cross-branch fields.
func (r SendPermitResponse) Validate() error {
	if r.Kind != KindAPIReceipt && r.Kind != KindSubscriptionLease {
		return invalid("permit kind is unknown")
	}
	if !bindingIDRE.MatchString(r.BindingID) || len(r.BindingID) > 64 {
		return invalid("binding_id is invalid")
	}
	if !opaqueRE.MatchString(r.RequestID) || len(r.RequestID) > 128 {
		return invalid("request_id is invalid")
	}
	switch r.Kind {
	case KindAPIReceipt:
		if r.PermissionValidUntil != "" {
			return invalid("api_receipt must not carry permission_valid_until")
		}
		if !opaqueRE.MatchString(r.Receipt) || len(r.Receipt) > 1024 {
			return invalid("api_receipt receipt is invalid")
		}
		if !printable(r.DataEndpoint, 2048) {
			return invalid("api_receipt data_endpoint is invalid")
		}
		if !validTimestamp(r.ExpiresAt) {
			return invalid("api_receipt expires_at must be RFC3339")
		}
	case KindSubscriptionLease:
		if r.Receipt != "" || r.DataEndpoint != "" || r.ExpiresAt != "" {
			return invalid("subscription_lease must not carry receipt, data_endpoint or expires_at")
		}
		if !validTimestamp(r.PermissionValidUntil) {
			return invalid("permission_valid_until must be RFC3339")
		}
	}
	return nil
}

// ReleaseRequest releases one binding with a closed reason.
type ReleaseRequest struct {
	BindingID string `json:"binding_id"`
	Reason    string `json:"reason"`
}

// Validate bounds the release input.
func (r ReleaseRequest) Validate() error {
	if !bindingIDRE.MatchString(r.BindingID) || len(r.BindingID) > 64 {
		return invalid("binding_id is invalid")
	}
	switch r.Reason {
	case ReleaseCompleted, ReleaseCancelled, ReleaseFailed, ReleaseExpired:
	default:
		return invalid("release reason is unknown")
	}
	return nil
}

// ReleaseResult acknowledges release. A second release fails closed.
type ReleaseResult struct {
	Released bool `json:"released"`
}

// ErrorBody is the safe machine-readable error detail. It never carries a
// capability, credential, token, request body or upstream prose.
type ErrorBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func validMethod(value string) bool {
	switch value {
	case MethodTokenSharing, MethodBrowser, MethodHeadless, MethodUnknown:
		return true
	default:
		return false
	}
}

func validCatalogStatus(value string) bool {
	switch value {
	case CatalogStatusUnknown, CatalogStatusAvailable, CatalogStatusNeedsAuth, CatalogStatusUnavailable:
		return true
	default:
		return false
	}
}

func validTimestamp(value string) bool {
	_, err := time.Parse(time.RFC3339, value)
	return err == nil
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

func invalid(format string, args ...any) error {
	return fmt.Errorf("managedselection: "+format, args...)
}
