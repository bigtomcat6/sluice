package credentials

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"sluice/internal/catalog/thinking"
	"sluice/internal/platform"
	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
	"sluice/internal/targetgroup"
)

// RouterDocument is the sole private runtime configuration. Keys are deliberately
// absent from configured.View; managed references reread this document per request.
type RouterDocument struct {
	Version   int              `json:"version"`
	Models    []RouterModel    `json:"models"`
	Providers []RouterProvider `json:"providers"`
	Links     []RouterLink     `json:"links"`
	// MaxConcurrentRequests is the version 5 and newer global request
	// concurrency. Nil means the document never declared it, so the fixed
	// default applies and the field stays absent on disk.
	MaxConcurrentRequests    *int  `json:"max_concurrent_requests,omitempty"`
	UpstreamAccountExclusive *bool `json:"upstream_account_exclusive,omitempty"`
	// Routing-extension declarations are optional and absent until a user saves
	// them. Each owning feature reads only its Effective method.
	FirstTokenTimeout       *RouterFirstTokenTimeout `json:"first_token_timeout,omitempty"`
	FailoverPatienceSeconds *int                     `json:"failover_patience_seconds,omitempty"`
	ImageFallback           *RouterImageFallback     `json:"image_fallback,omitempty"`
	Pricing                 *RouterPricing           `json:"pricing,omitempty"`
	TargetGroups            *[]targetgroup.Group     `json:"target_groups,omitempty"`
	Schedules               []routepolicy.Schedule   `json:"schedules,omitempty"`
	Groups                  []routepolicy.Group      `json:"groups,omitempty"`
	Retired                 RouterRetired            `json:"retired"`
	// KeyProtection is the authenticated root marker for protected inline API
	// keys. Nil means every auth.key is plaintext. Both forms are accepted;
	// only the explicit offline migration changes one into the other.
	KeyProtection *RouterKeyProtection `json:"key_protection,omitempty"`
}
type RouterRetired struct {
	Providers []string `json:"providers"`
}
type RouterModel struct {
	ID           string `json:"id"`
	Name         string `json:"name,omitempty"`
	ContextLimit int64  `json:"context_limit"`
	OutputLimit  int64  `json:"output_limit"`
	Thinking     string `json:"thinking,omitempty"`
	// Capabilities is the global per-model user override. Omitted on PUT keeps
	// the saved override; a provided object replaces every member at once.
	Capabilities *CapabilityValues `json:"capabilities,omitempty"`
	// Price is this global model's custom USD-per-million-token declaration.
	// Nil means no custom price and keeps the external catalog/default.
	Price *RouterPrice `json:"price,omitempty"`
}
type RouterAuth struct {
	Type string `json:"type"`
	Key  string `json:"key,omitempty"`
	Ref  string `json:"ref,omitempty"`
	Env  string `json:"env,omitempty"`
	// KeyEnc is the opaque serialized ciphertext for a protected document. It
	// is never accepted from the control wire and is emitted only in place of
	// Key when a protected document is encoded. Runtime consumers always read
	// the decrypted Key.
	KeyEnc string `json:"key_enc,omitempty"`
}

// MarshalJSON emits exactly one credential spelling. The in-memory document
// keeps the decrypted Key and the original KeyEnc together so read, digest and
// rewrite are byte-stable; the private encoding never writes both.
func (a RouterAuth) MarshalJSON() ([]byte, error) {
	if a.KeyEnc == "" {
		type plain RouterAuth
		return json.Marshal(plain(a))
	}
	return json.Marshal(struct {
		Type   string `json:"type"`
		KeyEnc string `json:"key_enc"`
		Ref    string `json:"ref,omitempty"`
		Env    string `json:"env,omitempty"`
	}{Type: a.Type, KeyEnc: a.KeyEnc, Ref: a.Ref, Env: a.Env})
}

// MaxAmdDailyPtsLimit bounds the optional manual AMD Radeon Cloud daily
// points display cap. It never changes routing or request limits.
const MaxAmdDailyPtsLimit = 1_000_000

// RouterProvider is one private provider entry. Auth is the closed API-key
// credential union: a ChatGPT subscription/OAuth account has no representable
// auth type, so no group path, including an allocation group, can make one
// routable.
type RouterProvider struct {
	ID                      string                `json:"id"`
	Name                    string                `json:"name,omitempty"`
	Preset                  *string               `json:"preset"`
	BaseURL                 string                `json:"base_url,omitempty"`
	CacheTTLSeconds         *int                  `json:"cache_ttl_seconds,omitempty"`
	Protocol                protocol.ID           `json:"protocol,omitempty"`
	Auth                    RouterAuth            `json:"auth"`
	Models                  []RouterProviderModel `json:"models"`
	Limits                  *RouterLimits         `json:"limits,omitempty"`
	OpenRouterQuantizations []string              `json:"openrouter_quantizations,omitempty"`
	// AmdDailyPtsLimit is the optional manual display cap for an AMD Radeon
	// Cloud daily points window. Nil means no local cap; it is dormant on
	// every other vendor and never affects routing.
	AmdDailyPtsLimit *int `json:"amd_daily_pts_limit,omitempty"`
	// ThinkingStyle selects the wire shape used to express thinking control on
	// this gateway. Empty means the default DeepSeek shape; see the
	// internal/catalog/thinking style constants. It never carries credentials.
	ThinkingStyle string `json:"thinking_style,omitempty"`
	// FirstTokenTimeoutExempt excludes this provider from the global first-token
	// deadline. Nil is the default false and stays absent on disk.
	FirstTokenTimeoutExempt *bool `json:"first_token_timeout_exempt,omitempty"`
	// UpstreamStream is follow or whole; follow is normalized to absence.
	UpstreamStream string `json:"upstream_stream,omitempty"`
	// Billing overrides automatic per-provider metering classification.
	Billing *RouterBilling `json:"billing,omitempty"`
	// SystemOneUpstreamFormat selects the saved System One envelope for this
	// provider. Empty is the ordinary System One wire; the only other
	// supported value is protocol.SystemOneUpstreamCloudflare. It is additive
	// metadata and never changes routing or request limits.
	SystemOneUpstreamFormat string `json:"system_one_upstream_format,omitempty"`
	// AdditionalProtocols lists extra wire protocols this account supports
	// beyond Protocol. Empty means only Protocol is available. The preferred
	// wire for a request is chosen once at admission: inbound if it appears in
	// {Protocol} ∪ AdditionalProtocols, otherwise Protocol. Concurrency, rate,
	// cooldown, quota and accounting remain shared by provider identity.
	AdditionalProtocols []protocol.ID `json:"additional_protocols,omitempty"`
}
type RouterProviderModel struct {
	Model    string              `json:"model"`
	Upstream string              `json:"upstream,omitempty"`
	Limits   *RouterLimits       `json:"limits,omitempty"`
	Spec     *RouterInstanceSpec `json:"spec,omitempty"`
	// ResponsesOnly forces this provider model onto the Responses wire even
	// when the inbound protocol is declared on the same account. Nil is the
	// default; an explicit false clears it. The provider must declare
	// openai-responses as its primary or an additional protocol.
	ResponsesOnly *bool `json:"responses_only,omitempty"`
	// DeclaredCapabilities is the imported catalog snapshot for this instance.
	// Omitted on PUT keeps the saved snapshot; a provided object replaces it.
	DeclaredCapabilities *CapabilityValues `json:"declared_capabilities,omitempty"`
}

func (m RouterProviderModel) EffectiveResponsesOnly() bool {
	return m.ResponsesOnly != nil && *m.ResponsesOnly
}

type RouterLink struct {
	Failover *RouterFailover `json:"failover,omitempty"`
	ID       string          `json:"id"`
	Models   []string        `json:"models"`
	Model    string          `json:"model"`
	// Deprecated: accepted from old clients/documents, never routing authority.
	Providers []string `json:"providers,omitempty"`
	// TargetGroup is the optional route-mode reference. The custom
	// RouterDocument codec still owns its private router.json spelling, while
	// this tag exposes the same field in the control configuration wire.
	// Both are read only for router documents of versions 1-4.
	TargetGroup *string                    `json:"target_group,omitempty"`
	Route       []routepolicy.Card         `json:"route,omitempty"`
	SpecMode    routepolicy.SpecMode       `json:"spec_mode,omitempty"`
	Attempts    int                        `json:"attempts,omitempty"`
	Body        map[string]json.RawMessage `json:"body,omitempty"`
	Thinking    map[string]string          `json:"thinking,omitempty"`
	// FirstTokenTimeout is the per-route override; inherit is normalized to
	// absence and the global default applies.
	FirstTokenTimeout *RouterLinkFirstTokenTimeout `json:"first_token_timeout,omitempty"`
}

var linkIDRE = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)

func ValidLinkID(id string) bool {
	return linkIDRE.MatchString(id)
}

func (d RouterDocument) EffectiveUpstreamAccountExclusive() bool {
	return d.UpstreamAccountExclusive != nil && *d.UpstreamAccountExclusive
}
func EmptyRouter() RouterDocument {
	return RouterDocument{Version: RouterVersionCurrent, Models: []RouterModel{}, Providers: []RouterProvider{}, Links: []RouterLink{}, Retired: RouterRetired{Providers: []string{}}}
}

// RouterValidationError contains schema paths and fixed reasons, never input values.
type RouterValidationError struct{ Path, Reason string }

func (e *RouterValidationError) Error() string {
	return "router_invalid: " + e.Path + ": " + e.Reason
}
func routerError(path, reason string) error {
	return &RouterValidationError{Path: path, Reason: reason}
}

// nullableCapabilityMember accepts null only for the tri-state capability
// members. Every other pointer field, including upstream_account_exclusive,
// keeps rejecting an explicit null.
func nullableCapabilityMember(path string) bool {
	for _, suffix := range []string{
		".capabilities.tools", ".capabilities.images", ".capabilities.reasoning",
		".declared_capabilities.tools", ".declared_capabilities.images", ".declared_capabilities.reasoning",
		".spec.reasoning",
	} {
		if strings.HasSuffix(path, suffix) {
			return true
		}
	}
	return false
}

// Exact spellings, scalar types and nulls are checked before encoding/json's
// case-insensitive struct matching. Paths contain only schema names and indices.
func routerShape(raw json.RawMessage, typ reflect.Type, path string) error {
	if typ == reflect.TypeFor[json.RawMessage]() {
		return nil
	}
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		if strings.HasSuffix(path, ".preset") || nullableCapabilityMember(path) {
			return nil
		}
		return routerError(path, "null is not permitted")
	}
	if typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	// Target groups and route-policy parts own stricter recursive decoders. The
	// envelope only requires an object here; the owning package validates the
	// exact fields, nulls, unions and duplicate keys with its own paths.
	if typ == reflect.TypeFor[targetgroup.Group]() ||
		typ == reflect.TypeFor[routepolicy.Group]() ||
		typ == reflect.TypeFor[routepolicy.Schedule]() ||
		typ == reflect.TypeFor[routepolicy.Rule]() ||
		typ == reflect.TypeFor[routepolicy.Card]() {
		var obj map[string]json.RawMessage
		if json.Unmarshal(raw, &obj) != nil || obj == nil {
			return routerError(path, "must be an object")
		}
		return nil
	}
	switch typ.Kind() {
	case reflect.Struct:
		var obj map[string]json.RawMessage
		if json.Unmarshal(raw, &obj) != nil || obj == nil {
			return routerError(path, "must be an object")
		}
		fields := map[string]reflect.StructField{}
		for i := 0; i < typ.NumField(); i++ {
			f := typ.Field(i)
			name := strings.Split(f.Tag.Get("json"), ",")[0]
			if name == "-" {
				continue
			}
			fields[name] = f
		}
		if typ == reflect.TypeFor[RouterLink]() {
			fields["target_group"] = reflect.StructField{Name: "TargetGroup", Type: reflect.TypeFor[*string](), Tag: `json:"target_group,omitempty"`}
		}
		for k, v := range obj {
			f, ok := fields[k]
			if !ok {
				return routerError(path, "unknown field")
			}
			if err := routerShape(v, f.Type, path+"."+k); err != nil {
				return err
			}
		}
		for k, f := range fields {
			if !strings.Contains(f.Tag.Get("json"), "omitempty") {
				if _, ok := obj[k]; !ok {
					return routerError(path+"."+k, "required field")
				}
			}
		}
		if typ == reflect.TypeFor[RouterAuth]() {
			var kind string
			_ = json.Unmarshal(obj["type"], &kind)
			if kind == AuthTypeAPI {
				if len(obj) != 2 {
					return routerError(path, "must contain exactly type and its credential field")
				}
				key, hasKey := obj["key"]
				enc, hasEnc := obj["key_enc"]
				if hasKey == hasEnc || hasKey && key == nil || hasEnc && enc == nil {
					return routerError(path, "must contain exactly type and its credential field")
				}
				if hasEnc {
					var token string
					if json.Unmarshal(enc, &token) != nil || token == "" {
						return routerError(path, "must contain exactly type and its credential field")
					}
				}
				return nil
			}
			field := map[string]string{AuthTypeEnv: "env", AuthTypeOpenCode: "ref"}[kind]
			if field == "" || len(obj) != 2 || obj[field] == nil {
				return routerError(path, "must contain exactly type and its credential field")
			}
		}
		if typ == reflect.TypeFor[RouterProvider]() {
			if !bytes.Equal(bytes.TrimSpace(obj["preset"]), []byte("null")) && obj["base_url"] != nil {
				return routerError(path+".base_url", "must be absent for presets")
			}
			if bytes.Equal(bytes.TrimSpace(obj["system_one_upstream_format"]), []byte(`""`)) {
				return routerError(path+".system_one_upstream_format", "must be "+protocol.SystemOneUpstreamCloudflare)
			}
		}
		if typ == reflect.TypeFor[RouterModel]() && bytes.Equal(bytes.TrimSpace(obj["thinking"]), []byte(`""`)) {
			return routerError(path+".thinking", "must be a model thinking level")
		}
	case reflect.Slice:
		var arr []json.RawMessage
		if json.Unmarshal(raw, &arr) != nil {
			return routerError(path, "must be an array")
		}
		for i, v := range arr {
			if err := routerShape(v, typ.Elem(), fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}
	case reflect.Map:
		var obj map[string]json.RawMessage
		if json.Unmarshal(raw, &obj) != nil {
			return routerError(path, "must be an object")
		}
		if typ.Elem().Kind() == reflect.String {
			for k, v := range obj {
				if !ValidAccountID(k) {
					return routerError(path, "invalid model id")
				}
				if err := routerShape(v, typ.Elem(), path+"."+k); err != nil {
					return err
				}
			}
		}
	default:
		v := reflect.New(typ).Interface()
		if json.Unmarshal(raw, v) != nil {
			return routerError(path, "invalid field type")
		}
	}
	return nil
}

// validateAdditionalProtocols validates that a provider's AdditionalProtocols
// field meets the multi-protocol schema: at most 4 entries, distinct from the
// primary, and only conversation protocols. The caller gates on document
// version before invoking this function; this function only checks value constraints.
func validateAdditionalProtocols(path string, p *RouterProvider) error {
	if len(p.AdditionalProtocols) == 0 {
		return nil
	}
	if len(p.AdditionalProtocols) > 4 {
		return routerError(path+".additional_protocols", "maximum 4 additional protocols")
	}
	if p.Preset != nil {
		return routerError(path+".additional_protocols", "only custom providers may declare additional protocols")
	}
	primaryDescriptor, ok := protocol.Lookup(p.Protocol)
	if !ok || primaryDescriptor.Family != protocol.FamilyConversation {
		return routerError(path+".additional_protocols", "requires a conversation primary protocol")
	}
	seen := map[protocol.ID]bool{p.Protocol: true}
	for _, id := range p.AdditionalProtocols {
		if seen[id] {
			return routerError(path+".additional_protocols", "must not duplicate the primary protocol or another entry")
		}
		seen[id] = true
	}
	allowed := map[protocol.ID]bool{
		protocol.OpenAIChat:        true,
		protocol.OpenAIResponses:   true,
		protocol.AnthropicMessages: true,
		protocol.Gemini:            true,
		protocol.Ollama:            true,
	}
	for _, id := range p.AdditionalProtocols {
		if !allowed[id] {
			return routerError(path+".additional_protocols", "unsupported protocol")
		}
	}
	return nil
}

// providerDeclaresProtocol reports whether this provider may send the wire,
// either as its primary or through the additive declaration.
func providerDeclaresProtocol(p RouterProvider, id protocol.ID) bool {
	return p.Protocol == id || slices.Contains(p.AdditionalProtocols, id)
}

// validateResponsesOnly applies the model-scope constraint after additional
// protocols are validated: a required Responses wire must be declared by the
// same provider. Explicit false is normalized away so it never persists.
func validateResponsesOnly(version int, modelPath string, p RouterProvider, m *RouterProviderModel) error {
	if m.ResponsesOnly == nil {
		return nil
	}
	if version < RouterVersionCurrent {
		return routerError(modelPath+".responses_only", "requires router version 6")
	}
	if !*m.ResponsesOnly {
		m.ResponsesOnly = nil
		return nil
	}
	if !providerDeclaresProtocol(p, protocol.OpenAIResponses) {
		return routerError(modelPath+".responses_only", "requires a declared Responses protocol")
	}
	return nil
}

// ParseRouter applies save-time validation: every referenced provider and
// route model must still be valid. A protected document can only be read with
// ReadRouterSnapshot/ReadRouter, which resolve the state-directory key.
func ParseRouter(raw []byte) (RouterDocument, error) {
	return parseRouter(raw, false, nil)
}

// ParseRouterForLoad applies load-time validation: structure, references to
// groups and schedules, attempts and counts. A provider removed outside the
// running Core is tolerated and skipped by the runtime local checks.
func ParseRouterForLoad(raw []byte) (RouterDocument, error) {
	return parseRouter(raw, true, nil)
}

// validateRouterProviderProtocols applies the version-owned protocol gate from
// the original raw provider declarations. Version 6 requires one canonical value
// per provider; older versions must not smuggle the field past the version gate.
func validateRouterProviderProtocols(raw json.RawMessage, version int, doc *RouterDocument) error {
	if len(raw) == 0 {
		return nil
	}
	var items []json.RawMessage
	if json.Unmarshal(raw, &items) != nil {
		return routerError("providers", "must be an array")
	}
	for i, item := range items {
		var obj map[string]json.RawMessage
		if json.Unmarshal(item, &obj) != nil || obj == nil {
			continue
		}
		path := fmt.Sprintf("providers[%d].protocol", i)
		value, present := obj["protocol"]
		if version < RouterVersionCurrent {
			if present {
				return routerError(path, fmt.Sprintf("not allowed in version %d", version))
			}
			if _, ok := obj["additional_protocols"]; ok {
				return routerError(fmt.Sprintf("providers[%d].additional_protocols", i), fmt.Sprintf("not allowed in version %d", version))
			}
			continue
		}
		if !present {
			return routerError(path, "required field")
		}
		var name string
		if json.Unmarshal(value, &name) != nil {
			return routerError(path, "unsupported protocol")
		}
		id, err := protocol.Parse(name)
		if err != nil {
			return routerError(path, "unsupported protocol")
		}
		if i < len(doc.Providers) {
			doc.Providers[i].Protocol = id
		}
	}
	return nil
}

func parseRouter(raw []byte, load bool, readMaster func() ([]byte, error)) (RouterDocument, error) {
	if len(raw) > maxAccountsFileBytes || checkStrictAccountsJSON(raw) != nil {
		return RouterDocument{}, routerError("router", "must be bounded strict JSON")
	}
	if err := routerShape(raw, reflect.TypeFor[RouterDocument](), "router"); err != nil {
		return RouterDocument{}, err
	}
	var envelope map[string]json.RawMessage
	if json.Unmarshal(raw, &envelope) != nil || envelope == nil {
		return RouterDocument{}, routerError("router", "invalid JSON")
	}
	var identity struct {
		Version int `json:"version"`
	}
	if json.Unmarshal(raw, &identity) != nil {
		return RouterDocument{}, routerError("router", "invalid JSON")
	}
	if identity.Version < 1 || identity.Version > RouterVersionInstances {
		return RouterDocument{}, routerError("version", "unsupported version")
	}
	var groups *[]targetgroup.Group
	if identity.Version <= 4 {
		var err error
		groups, err = parseRouterTargetGroups(raw, identity.Version)
		if err != nil {
			return RouterDocument{}, err
		}
	}
	// Target groups are validated from their original raw declaration above.
	// Decode the remaining envelope separately so malformed group internals can
	// never degrade into the generic document-level JSON error.
	delete(envelope, "target_groups")
	rest, err := json.Marshal(envelope)
	if err != nil {
		return RouterDocument{}, routerError("router", "invalid JSON")
	}
	var doc RouterDocument
	if json.Unmarshal(rest, &doc) != nil {
		return RouterDocument{}, routerError("router", "invalid JSON")
	}
	doc.Version, doc.TargetGroups = identity.Version, groups
	if err := applyRouterKeyProtection(&doc, identity.Version, readMaster); err != nil {
		return RouterDocument{}, err
	}
	if err := validateRouterProviderProtocols(envelope["providers"], identity.Version, &doc); err != nil {
		return RouterDocument{}, err
	}
	if verr := validateRouterMaxConcurrentRequests(identity.Version, doc.MaxConcurrentRequests); verr != nil {
		return RouterDocument{}, verr
	}
	if err := ValidateRouterExtensions(identity.Version, doc.FirstTokenTimeout, doc.FailoverPatienceSeconds, doc.ImageFallback, doc.Pricing); err != nil {
		return RouterDocument{}, err
	}
	if err := parseRouterPolicy(raw, envelope, identity.Version, &doc, load); err != nil {
		return RouterDocument{}, err
	}
	models := map[string]bool{}
	for i, m := range doc.Models {
		path := fmt.Sprintf("models[%d]", i)
		if !ValidAccountID(m.ID) || models[m.ID] {
			return RouterDocument{}, routerError(path+".id", "invalid or duplicate id")
		}
		models[m.ID] = true
		if m.Name != "" && !validReferenceText(m.Name, 256) {
			return RouterDocument{}, routerError(path+".name", "invalid display name")
		}
		if m.ContextLimit < 1 || m.OutputLimit < 1 || m.OutputLimit > m.ContextLimit {
			return RouterDocument{}, routerError(path, "invalid context/output limits")
		}
		if m.Thinking != "" && (m.Thinking == thinking.Follow || !routerThinkingValid(doc, m.ID, m.Thinking)) {
			return RouterDocument{}, routerError(path+".thinking", "must be a non-follow model thinking level")
		}
		if err := validateRouterModelRoutingExtensions(identity.Version, path, m); err != nil {
			return RouterDocument{}, err
		}
	}
	providers := map[string]RouterProvider{}
	for i, p := range doc.Providers {
		path := fmt.Sprintf("providers[%d]", i)
		if _, dup := providers[p.ID]; dup || !ValidAccountID(p.ID) {
			return RouterDocument{}, routerError(path+".id", "invalid or duplicate id")
		}
		if p.Name != "" && !validReferenceText(p.Name, 256) {
			return RouterDocument{}, routerError(path+".name", "invalid display name")
		}
		if p.Preset != nil && p.BaseURL != "" || p.Preset == nil && p.BaseURL == "" {
			return RouterDocument{}, routerError(path+".base_url", "only custom providers require base_url")
		}
		if doc.Version >= 6 {
			if err := validateAdditionalProtocols(path, &p); err != nil {
				return RouterDocument{}, err
			}
			if p.Preset != nil && p.Protocol != protocol.OpenAIChat {
				return RouterDocument{}, routerError(path+".protocol", "preset providers must use openai-chat")
			}
			if p.Protocol != protocol.OpenAIChat {
				if p.ThinkingStyle != "" {
					return RouterDocument{}, routerError(path+".thinking_style", "only openai-chat providers may set thinking_style")
				}
				if p.OpenRouterQuantizations != nil {
					return RouterDocument{}, routerError(path+".openrouter_quantizations", "only openai-chat providers may set openrouter_quantizations")
				}
			}
		}
		if p.CacheTTLSeconds != nil && (*p.CacheTTLSeconds < 0 || *p.CacheTTLSeconds > 86400) {
			return RouterDocument{}, routerError(path+".cache_ttl_seconds", "must be an integer from 0 through 86400")
		}
		if p.AmdDailyPtsLimit != nil {
			if doc.Version < RouterVersionCurrent {
				return RouterDocument{}, routerError(path+".amd_daily_pts_limit", "requires router version 6")
			}
			if *p.AmdDailyPtsLimit < 1 || *p.AmdDailyPtsLimit > MaxAmdDailyPtsLimit {
				return RouterDocument{}, routerError(path+".amd_daily_pts_limit", "must be an integer from 1 through 1000000")
			}
		}
		auth := AccountAuth{Type: p.Auth.Type, Key: p.Auth.Key, Ref: p.Auth.Ref, Env: p.Auth.Env}
		if validateAccountAuth(i, auth) != nil {
			return RouterDocument{}, routerError(path+".auth", "invalid credential reference")
		}
		preset := ""
		if p.Preset != nil {
			preset = *p.Preset
		}
		if validateAccountPrecision(i, preset, p.OpenRouterQuantizations) != nil {
			return RouterDocument{}, routerError(path+".openrouter_quantizations", "invalid quantizations")
		}
		if p.ThinkingStyle != "" && !thinking.ValidStyle(p.ThinkingStyle) {
			return RouterDocument{}, routerError(path+".thinking_style", "must be a provider thinking style")
		}
		if err := validateRouterScopeLimits(doc.Version, path, p.Limits); err != nil {
			return RouterDocument{}, err
		}
		if err := validateRouterProviderRoutingExtensions(doc.Version, path, p); err != nil {
			return RouterDocument{}, err
		}
		seen := map[string]bool{}
		for j, m := range p.Models {
			modelPath := fmt.Sprintf("%s.models[%d]", path, j)
			if !models[m.Model] || seen[m.Model] {
				return RouterDocument{}, routerError(modelPath, "unknown or duplicate model")
			}
			seen[m.Model] = true
			if err := validateResponsesOnly(doc.Version, modelPath, p, &p.Models[j]); err != nil {
				return RouterDocument{}, err
			}
			if m.Spec != nil {
				if doc.Version < RouterVersionInstances {
					return RouterDocument{}, routerError(modelPath+".spec", "requires router version 7")
				}
				if err := validateRouterInstanceSpec(modelPath+".spec", m.Spec); err != nil {
					return RouterDocument{}, err
				}
			}
			if err := validateRouterScopeLimits(doc.Version, modelPath, m.Limits); err != nil {
				return RouterDocument{}, err
			}
		}
		// Range values are copies: write the canonical, limit-free spellings
		// back so memory and the saved file never carry empty limits objects.
		p.Limits = normalizeRouterLimits(p.Limits)
		if p.UpstreamStream == "follow" {
			p.UpstreamStream = ""
		}
		for j := range p.Models {
			p.Models[j].Limits = normalizeRouterLimits(p.Models[j].Limits)
		}
		doc.Providers[i] = p
		providers[p.ID] = p
	}
	retired := map[string]bool{}
	for i, id := range doc.Retired.Providers {
		_, active := providers[id]
		if !ValidAccountID(id) || retired[id] || active {
			return RouterDocument{}, routerError(fmt.Sprintf("retired.providers[%d]", i), "invalid, duplicate or active id")
		}
		retired[id] = true
	}
	if doc.ImageFallback != nil && doc.ImageFallback.Describer != nil {
		ref := doc.ImageFallback.Describer
		provider, ok := providers[ref.Provider]
		if !ok {
			return RouterDocument{}, routerError("image_fallback.describer.provider", "unknown provider")
		}
		known := false
		for _, m := range provider.Models {
			if m.Model == ref.Model {
				known = true
				break
			}
		}
		if !known {
			return RouterDocument{}, routerError("image_fallback.describer.model", "provider does not serve this model")
		}
	}
	links := map[string]bool{}
	for i, l := range doc.Links {
		path := fmt.Sprintf("links[%d]", i)
		if !ValidLinkID(l.ID) || links[l.ID] {
			return RouterDocument{}, routerError(path+".id", "invalid or duplicate link name")
		}
		links[l.ID] = true
		if len(l.Models) == 0 || !slices.Contains(l.Models, l.Model) {
			return RouterDocument{}, routerError(path+".models", "must contain the current model and be nonempty")
		}
		seen := map[string]bool{}
		if doc.Version < 4 {
			for _, id := range l.Providers {
				if _, ok := providers[id]; !ok || seen[id] {
					return RouterDocument{}, routerError(path+".providers", "unknown or duplicate provider")
				}
				seen[id] = true
			}
		}
		seen = map[string]bool{}
		for _, id := range l.Models {
			if !models[id] || seen[id] {
				return RouterDocument{}, routerError(path+".models", "unknown or duplicate model")
			}
			seen[id] = true
		}
		for id, level := range l.Thinking {
			// Instance overrides name the real leaf model, which needn't appear
			// in the public alias list. Save validation checks reachability.
			if !models[id] || !l.SpecMode.Instance() && !slices.Contains(l.Models, id) {
				return RouterDocument{}, routerError(path+".thinking", "model is not in the link model list")
			}
			if !routerThinkingValid(doc, id, level) {
				return RouterDocument{}, routerError(path+".thinking."+id, "must be a model thinking level")
			}
		}
		if err := validateRouterLinkRoutingExtensions(doc.Version, path, l); err != nil {
			return RouterDocument{}, err
		}
		normalizeRouterLinkTimeout(&doc.Links[i])
	}
	if doc.Version <= 4 {
		if err := validateRouterFailovers(doc, providers); err != nil {
			return RouterDocument{}, err
		}
		if err := validateRouterTargetGroupReferences(doc, providers); err != nil {
			return RouterDocument{}, err
		}
	}
	return doc, nil
}
func ReadRouter(path string) (RouterDocument, error) {
	doc, _, err := ReadRouterSnapshot(path)
	return doc, err
}

// ReadRouterSnapshot reads the private router document once and derives both
// the load-validated document and the SHA-256 of the exact bytes that were
// read. A protected document is authenticated and decrypted with the private
// credential-key file beside it before any credential reaches validation or a
// runtime consumer. The bytes are never reparsed or concatenated with a second
// read, so a concurrent rename cannot pair one document with another revision.
// Failed private reads, missing/wrong keys or parse/validation leave the
// revision empty.
func ReadRouterSnapshot(path string) (RouterDocument, string, error) {
	raw, err := platform.ReadPrivateFile(path, maxAccountsFileBytes)
	if err != nil {
		return RouterDocument{}, "", mapSourceError(err)
	}
	stateDir := filepath.Dir(path)
	readMaster := func() ([]byte, error) {
		return readRouterCredentialKey(stateDir)
	}
	doc, err := parseRouter(raw, true, readMaster)
	if err != nil {
		return RouterDocument{}, "", err
	}
	sum := sha256.Sum256(raw)
	return doc, hex.EncodeToString(sum[:]), nil
}
func WriteRouter(path string, doc RouterDocument) (AccountWriteResult, error) {
	return WriteRouterContext(context.Background(), path, doc)
}

// encodeRouterDocument is the one canonical save encoding: marshal, validate
// and normalize through the save parser, then marshal the normalized value.
// WriteRouterContext writes these bytes and RouterWriteDigest hashes this same
// stream, so a candidate digest cannot drift from the bytes actually renamed
// into router.json. Protected metadata is validated through a plaintext
// projection and reattached byte-for-byte; this function never randomizes a
// seal.
func encodeRouterDocument(doc RouterDocument) ([]byte, error) {
	if doc.KeyProtection == nil {
		for i := range doc.Providers {
			if doc.Providers[i].Auth.KeyEnc != "" {
				return nil, routerError(fmt.Sprintf("providers[%d].auth", i), "encrypted credential requires key_protection")
			}
		}
	}
	plain := plaintextRouterDocument(doc)
	raw, err := json.Marshal(plain)
	if err != nil {
		return nil, routerError("router", "could not encode")
	}
	// Validate and keep the normalized result: the save boundary must write the
	// canonical spellings (for example, an empty limits object is omitted) even
	// when the caller constructed the document directly instead of parsing it.
	normalized, err := ParseRouter(raw)
	if err != nil {
		return nil, err
	}
	normalized = restoreRouterKeyProtection(normalized, doc)
	if err := requireSealedRouterAuths(normalized); err != nil {
		return nil, err
	}
	raw, err = json.Marshal(normalized)
	if err != nil {
		return nil, routerError("router", "could not encode")
	}
	// Protected base64 ciphertext is larger than the plaintext it replaces.
	// Refuse to write a document the bounded reader would refuse.
	if len(raw) > maxAccountsFileBytes {
		return nil, routerError("router", "must be bounded strict JSON")
	}
	return raw, nil
}

// RouterWriteDigest returns the SHA-256 of the exact bytes WriteRouterContext
// would write for doc. It is the candidate disk revision for the allocation
// publication journal, never a random View revision.
func RouterWriteDigest(doc RouterDocument) (string, error) {
	raw, err := encodeRouterDocument(doc)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// WriteRouterContext keeps cancellation on the pre-rename side of the existing
// atomic writer. CommittedAt owns the shared post-rename finalization deadline.
func WriteRouterContext(ctx context.Context, path string, doc RouterDocument) (AccountWriteResult, error) {
	raw, err := encodeRouterDocument(doc)
	if err != nil {
		return AccountWriteResult{}, err
	}
	return writeAccountsAtomic(ctx, path, raw)
}

// WriteMigrationConfigContext uses the same private atomic boundary as
// router.json and returns the writer's committed plan, including an
// unconfirmed directory sync after the rename.
func WriteMigrationConfigContext(ctx context.Context, path string, raw []byte) (AccountWriteResult, error) {
	return writeAccountsAtomic(ctx, path, raw)
}

// WriteMigrationConfig keeps the original signature for callers that only need
// the error. New migration code uses WriteMigrationConfigContext.
func WriteMigrationConfig(path string, raw []byte) error {
	_, err := WriteMigrationConfigContext(context.Background(), path, raw)
	return err
}
