package control

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"reflect"
	"regexp"
	"strings"
	"unicode/utf8"

	"sluice/internal/credentials"
	"sluice/internal/jsonstrict"
	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
)

// ConfigUpdate is a private request, never a response or logging value.
// Manual selection is a pin on the selection endpoint, never part of a PUT;
// legacy selection/failover/target-group keys are refused with 409 before
// decoding. RouterVersion is the v6 write gate: it is required even when the
// provider list is empty, so an older writer cannot silently rewrite a v6
// document without protocols.
type ConfigUpdate struct {
	RouterVersion int                          `json:"router_version"`
	BaseRevision  string                       `json:"base_revision"`
	Models        []credentials.RouterModel    `json:"models"`
	Providers     []credentials.RouterProvider `json:"providers"`
	Links         []credentials.RouterLink     `json:"links"`
	// Schedules and Groups preserve field presence. An absent pointer keeps the
	// current policy part; a present pointer replaces it, including an empty array.
	Schedules *[]routepolicy.Schedule `json:"schedules,omitempty"`
	Groups    *[]routepolicy.Group    `json:"groups,omitempty"`
	// MaxConcurrentRequests preserves presence: absent keeps the saved value,
	// present (including the default 32) replaces it.
	MaxConcurrentRequests    *int  `json:"max_concurrent_requests,omitempty"`
	UpstreamAccountExclusive *bool `json:"upstream_account_exclusive,omitempty"`
	// Routing-extension declarations preserve presence: nil keeps the saved
	// value, non-nil replaces it. No default is written by an unrelated save.
	FirstTokenTimeout       *credentials.RouterFirstTokenTimeout `json:"first_token_timeout,omitempty"`
	FailoverPatienceSeconds *int                                 `json:"failover_patience_seconds,omitempty"`
	ImageFallback           *credentials.RouterImageFallback     `json:"image_fallback,omitempty"`
	Pricing                 *credentials.RouterPricing           `json:"pricing,omitempty"`
	// ClearModelPrices lists model IDs whose custom price must be removed in
	// this save. Omission preserves the saved price; only an explicit entry
	// clears it, so an unrelated edit can never restore list pricing.
	ClearModelPrices []string `json:"-"`
}

// configUpdateWire is the strict request overlay actually decoded from a PUT.
// Its provider models use the shared wire shape, including the optional limits
// object; decoding expands it to ConfigUpdate with stored credentials types.
type configUpdateWire struct {
	RouterVersion            int                                  `json:"router_version"`
	BaseRevision             string                               `json:"base_revision"`
	Models                   []configModelUpdate                  `json:"models"`
	Providers                []configProviderUpdate               `json:"providers"`
	Links                    []credentials.RouterLink             `json:"links"`
	Schedules                *[]routepolicy.Schedule              `json:"schedules,omitempty"`
	Groups                   *[]routepolicy.Group                 `json:"groups,omitempty"`
	MaxConcurrentRequests    *int                                 `json:"max_concurrent_requests,omitempty"`
	UpstreamAccountExclusive *bool                                `json:"upstream_account_exclusive,omitempty"`
	FirstTokenTimeout        *credentials.RouterFirstTokenTimeout `json:"first_token_timeout,omitempty"`
	FailoverPatienceSeconds  *int                                 `json:"failover_patience_seconds,omitempty"`
	ImageFallback            *credentials.RouterImageFallback     `json:"image_fallback,omitempty"`
	Pricing                  *credentials.RouterPricing           `json:"pricing,omitempty"`
}

// configModelUpdate mirrors the saved model on PUT and adds the control-only
// clear intent. Omission of price preserves the saved custom price; an explicit
// clear_price is the only way to remove it, so an unrelated save can never
// restore list pricing by accident.
type configModelUpdate struct {
	ID           string                        `json:"id"`
	Name         string                        `json:"name,omitempty"`
	ContextLimit int64                         `json:"context_limit"`
	OutputLimit  int64                         `json:"output_limit"`
	Thinking     string                        `json:"thinking,omitempty"`
	Capabilities *credentials.CapabilityValues `json:"capabilities,omitempty"`
	Price        *credentials.RouterPrice      `json:"price,omitempty"`
	ClearPrice   bool                          `json:"clear_price,omitempty"`
}

type configProviderUpdate struct {
	ID                      string                            `json:"id"`
	Name                    string                            `json:"name,omitempty"`
	Preset                  *string                           `json:"preset"`
	BaseURL                 string                            `json:"base_url,omitempty"`
	CacheTTLSeconds         *int                              `json:"cache_ttl_seconds,omitempty"`
	Protocol                protocol.ID                       `json:"protocol"`
	Auth                    credentials.RouterAuth            `json:"auth"`
	Models                  []credentials.RouterProviderModel `json:"models"`
	Limits                  *credentials.RouterLimits         `json:"limits,omitempty"`
	OpenRouterQuantizations []string                          `json:"openrouter_quantizations,omitempty"`
	// AmdDailyPtsLimit is the optional manual AMD daily points display cap.
	// A nil pointer on PUT keeps the saved cap; an explicit 0 clears it.
	AmdDailyPtsLimit        *int                       `json:"amd_daily_pts_limit,omitempty"`
	ThinkingStyle           string                     `json:"thinking_style,omitempty"`
	FirstTokenTimeoutExempt *bool                      `json:"first_token_timeout_exempt,omitempty"`
	UpstreamStream          string                     `json:"upstream_stream,omitempty"`
	Billing                 *credentials.RouterBilling `json:"billing,omitempty"`
	SystemOneUpstreamFormat string                     `json:"system_one_upstream_format,omitempty"`
	// AdditionalProtocols is the optional multi-protocol declaration. A nil
	// pointer keeps the saved list; an explicit empty array clears it; a
	// non-empty array replaces it.
	AdditionalProtocols *[]protocol.ID `json:"additional_protocols,omitempty"`
}

func (w configUpdateWire) update() ConfigUpdate {
	models := make([]credentials.RouterModel, len(w.Models))
	var clearModelPrices []string
	for i, m := range w.Models {
		models[i] = credentials.RouterModel{ID: m.ID, Name: m.Name, ContextLimit: m.ContextLimit, OutputLimit: m.OutputLimit,
			Thinking: m.Thinking, Capabilities: m.Capabilities, Price: m.Price}
		if m.ClearPrice {
			clearModelPrices = append(clearModelPrices, m.ID)
		}
	}
	providers := make([]credentials.RouterProvider, len(w.Providers))
	for i, p := range w.Providers {
		var additional []protocol.ID
		if p.AdditionalProtocols != nil {
			// Keep an explicit empty array non-nil so the candidate builder can
			// distinguish "clear" from an omitted field.
			additional = make([]protocol.ID, len(*p.AdditionalProtocols))
			copy(additional, *p.AdditionalProtocols)
		}
		providers[i] = credentials.RouterProvider{ID: p.ID, Name: p.Name, Preset: p.Preset, BaseURL: p.BaseURL,
			CacheTTLSeconds: p.CacheTTLSeconds, Auth: p.Auth, Models: p.Models, Protocol: p.Protocol, Limits: p.Limits,
			OpenRouterQuantizations: p.OpenRouterQuantizations, AmdDailyPtsLimit: p.AmdDailyPtsLimit, ThinkingStyle: p.ThinkingStyle,
			FirstTokenTimeoutExempt: p.FirstTokenTimeoutExempt, UpstreamStream: p.UpstreamStream, Billing: p.Billing, SystemOneUpstreamFormat: p.SystemOneUpstreamFormat,
			AdditionalProtocols: additional}
	}
	return ConfigUpdate{RouterVersion: w.RouterVersion, BaseRevision: w.BaseRevision, Models: models, ClearModelPrices: clearModelPrices, Providers: providers, Links: w.Links, Schedules: w.Schedules, Groups: w.Groups, MaxConcurrentRequests: w.MaxConcurrentRequests, UpstreamAccountExclusive: w.UpstreamAccountExclusive,
		FirstTokenTimeout: w.FirstTokenTimeout, FailoverPatienceSeconds: w.FailoverPatienceSeconds, ImageFallback: w.ImageFallback, Pricing: w.Pricing}
}

type ConfigResult struct {
	Revision   string                           `json:"revision"`
	Warnings   []string                         `json:"warnings"`
	Selections map[string]ConfigSelectionResult `json:"selections"`
}
type ConfigSelectionResult struct {
	Provider   *string `json:"provider"`
	Generation *int64  `json:"generation"`
	Changed    bool    `json:"changed"`
}

// ConfigDocument deliberately has no private RouterAuth or retired IDs. The
// conversion field appears on GET only when the v5 conversion report exists.
type ConfigDocument struct {
	RouterVersion int                           `json:"router_version"`
	Revision      string                        `json:"revision"`
	Models        []ConfigModel                 `json:"models"`
	Providers     []ConfigProvider              `json:"providers"`
	Links         []credentials.RouterLink      `json:"links"`
	Schedules     []routepolicy.Schedule        `json:"schedules"`
	Groups        []routepolicy.Group           `json:"groups"`
	Presets       []ConfigPreset                `json:"presets"`
	Conversion    *credentials.ConversionReport `json:"conversion,omitempty"`
	// MaxConcurrentRequests is always the effective global request concurrency,
	// including the fixed default when the saved document omits it.
	MaxConcurrentRequests    int  `json:"max_concurrent_requests"`
	UpstreamAccountExclusive bool `json:"upstream_account_exclusive"`
	// Routing-extension declarations are emitted only when the saved document
	// carried them; absent keeps the response byte-compatible with older cores.
	FirstTokenTimeout       *credentials.RouterFirstTokenTimeout `json:"first_token_timeout,omitempty"`
	FailoverPatienceSeconds *int                                 `json:"failover_patience_seconds,omitempty"`
	ImageFallback           *credentials.RouterImageFallback     `json:"image_fallback,omitempty"`
	Pricing                 *credentials.RouterPricing           `json:"pricing,omitempty"`
}
type ConfigModel struct {
	ID             string   `json:"id"`
	Name           string   `json:"name,omitempty"`
	ContextLimit   int64    `json:"context_limit"`
	OutputLimit    int64    `json:"output_limit"`
	Thinking       string   `json:"thinking,omitempty"`
	ThinkingLevels []string `json:"thinking_levels"`
	ThinkingKnown  bool     `json:"thinking_known"`
	// Capabilities is the global per-model user override. Omitted on PUT keeps
	// the saved override; a provided object replaces every member at once.
	Capabilities *credentials.CapabilityValues `json:"capabilities,omitempty"`
	Price        *credentials.RouterPrice      `json:"price,omitempty"`
}
type ConfigAuth struct {
	Type    string `json:"type"`
	Ref     string `json:"ref,omitempty"`
	Env     string `json:"env,omitempty"`
	HasKey  bool   `json:"has_key"`
	KeyHint string `json:"key_hint"`
}

// ConfigProviderModel is the current control configuration wire shape for one
// provider model. Limits is present only when the scope declares at least one
// limit. On PUT, absent limits keep the saved value, an empty object clears the
// scope, and a non-empty object replaces it.
type ConfigProviderModel struct {
	Model          string                          `json:"model"`
	Upstream       string                          `json:"upstream,omitempty"`
	Limits         *credentials.RouterLimits       `json:"limits,omitempty"`
	Spec           *credentials.RouterInstanceSpec `json:"spec,omitempty"`
	ThinkingLevels []string                        `json:"thinking_levels,omitempty"`
	// ResponsesOnly is the saved model-scope requirement. It is omitted when
	// false so a single-protocol document keeps its previous shape.
	ResponsesOnly bool `json:"responses_only,omitempty"`
	// DeclaredCapabilities is the imported catalog snapshot for this instance.
	// Omitted on PUT keeps the saved snapshot; a provided object replaces it.
	DeclaredCapabilities *credentials.CapabilityValues `json:"declared_capabilities,omitempty"`
}

type ConfigProvider struct {
	ID                      string                    `json:"id"`
	Name                    string                    `json:"name,omitempty"`
	Preset                  *string                   `json:"preset"`
	BaseURL                 string                    `json:"base_url,omitempty"`
	CacheTTLSeconds         int                       `json:"cache_ttl_seconds"`
	Protocol                protocol.ID               `json:"protocol"`
	Auth                    ConfigAuth                `json:"auth"`
	Models                  []ConfigProviderModel     `json:"models"`
	Limits                  *credentials.RouterLimits `json:"limits,omitempty"`
	OpenRouterQuantizations []string                  `json:"openrouter_quantizations,omitempty"`
	// AmdDailyPtsLimit is the saved manual AMD daily points display cap.
	// Zero is omitted because a cleared cap is never persisted.
	AmdDailyPtsLimit        int                        `json:"amd_daily_pts_limit,omitempty"`
	ThinkingStyle           string                     `json:"thinking_style,omitempty"`
	FirstTokenTimeoutExempt *bool                      `json:"first_token_timeout_exempt,omitempty"`
	UpstreamStream          string                     `json:"upstream_stream,omitempty"`
	Billing                 *credentials.RouterBilling `json:"billing,omitempty"`
	SystemOneUpstreamFormat string                     `json:"system_one_upstream_format,omitempty"`
	// AdditionalProtocols is the optional multi-protocol declaration. Empty is
	// omitted so a single-protocol document stays byte-identical to older GETs.
	AdditionalProtocols []protocol.ID `json:"additional_protocols,omitempty"`
}
type ConfigPreset struct {
	ID       string        `json:"id"`
	Name     string        `json:"name"`
	BaseURL  string        `json:"base_url"`
	Verified bool          `json:"verified"`
	Models   []PresetModel `json:"models"`
}
type PresetModel struct {
	ID           string `json:"id"`
	Upstream     string `json:"upstream"`
	ContextLimit int64  `json:"context_limit"`
	OutputLimit  int64  `json:"output_limit"`
}
type ModelResult struct {
	Endpoint      string  `json:"endpoint"`
	PreviousModel string  `json:"previous_model"`
	Model         string  `json:"model"`
	Changed       bool    `json:"changed"`
	Provider      *string `json:"provider"`
	Generation    *int64  `json:"generation"`
	Revision      *string `json:"revision"`
}

type ConfigurationAPI struct {
	Get            func(context.Context) (ConfigDocument, error)
	Put            func(context.Context, ConfigUpdate) (ConfigResult, error)
	SwitchModel    func(context.Context, string, string) (ModelResult, error)
	PreviewRouting func(context.Context, RoutingPreviewRequest) (RoutingPreviewResult, error)
}

func NewConfigurationHandler(source SnapshotSource, token, host string, pinner SelectionPinner, api ConfigurationAPI) http.Handler {
	h := NewSelectionHandler(source, token, host, pinner).(*Handler)
	h.configuration = api
	return h
}

// ConfigError carries only schema-owned field paths and fixed public reasons.
type ConfigError struct {
	Status  int    `json:"-"`
	Code    string `json:"code"`
	Message string `json:"message"`
	Path    string `json:"path,omitempty"`
	Reason  string `json:"reason,omitempty"`
}

func (e *ConfigError) Error() string { return e.Code }

const configPath = "/api/v3/config"
const MaxConfigRequestBytes = 256 << 10

var modelPathRE = regexp.MustCompile(`^/api/v3/endpoints/([a-z][a-z0-9_-]{0,31})/model$`)

func modelEndpoint(uri string) string {
	m := modelPathRE.FindStringSubmatch(uri)
	if m == nil {
		return ""
	}
	return m[1]
}

func invalidConfig(path, reason string) *ConfigError {
	return &ConfigError{Status: 400, Code: "config_invalid", Message: "configuration is invalid", Path: path, Reason: reason}
}

// nullableCapabilityMember accepts null only for the tri-state capability
// members; every other pointer field keeps rejecting an explicit null.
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

// Validate exact schema names and presence before encoding/json's permissive
// struct decoder. Unknown names never become diagnostic paths.
func configShape(raw json.RawMessage, typ reflect.Type, path string) error {
	v := bytes.TrimSpace(raw)
	if bytes.Equal(v, []byte("null")) {
		if strings.HasSuffix(path, ".preset") {
			return nil
		}
		return invalidConfig(path, "null is not permitted")
	}
	if typ == reflect.TypeFor[json.RawMessage]() {
		return nil
	}
	if typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	switch typ.Kind() {
	case reflect.Struct:
		var obj map[string]json.RawMessage
		if json.Unmarshal(v, &obj) != nil || obj == nil {
			return invalidConfig(path, "must be an object")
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
		for key, value := range obj {
			f, ok := fields[key]
			if !ok {
				return invalidConfig(path, "unknown field")
			}
			// Capability members are tri-state: null inherits, and only these
			// exact paths accept an explicit null.
			if bytes.Equal(bytes.TrimSpace(value), []byte("null")) && nullableCapabilityMember(path+"."+key) {
				continue
			}
			if err := configShape(value, f.Type, path+"."+key); err != nil {
				return err
			}
		}
		for key, f := range fields {
			if !strings.Contains(f.Tag.Get("json"), "omitempty") && obj[key] == nil {
				return invalidConfig(path+"."+key, "required field")
			}
		}
		if typ == reflect.TypeFor[credentials.RouterLimits]() {
			// Bounds and duplicate rates are owned by the private document
			// validator; project its schema path and fixed reason.
			var limits credentials.RouterLimits
			if json.Unmarshal(v, &limits) != nil {
				return invalidConfig(path, "invalid field type")
			}
			var field *credentials.RouterValidationError
			// Bounds errors use the private document's schema path, while shape
			// errors keep the request prefix used for every incoming name.
			documentPath := strings.TrimPrefix(path, "request.")
			if err := credentials.ValidateRouterLimits(documentPath, &limits); errors.As(err, &field) {
				return invalidConfig(field.Path, field.Reason)
			} else if err != nil {
				return invalidConfig(path, "invalid field type")
			}
		}
		if typ == reflect.TypeFor[credentials.RouterInstanceSpec]() {
			var spec credentials.RouterInstanceSpec
			if json.Unmarshal(v, &spec) != nil {
				return invalidConfig(path, "invalid field type")
			}
			var field *credentials.RouterValidationError
			if err := credentials.ValidateRouterInstanceSpec(strings.TrimPrefix(path, "request."), &spec); errors.As(err, &field) {
				return invalidConfig(field.Path, field.Reason)
			}
		}
		if typ == reflect.TypeFor[credentials.RouterAuth]() {
			var kind string
			_ = json.Unmarshal(obj["type"], &kind)
			if kind == "keep" {
				if len(obj) != 1 {
					return invalidConfig(path, "keep must contain only type")
				}
			} else {
				field := map[string]string{"api": "key", "opencode": "ref", "env": "env"}[kind]
				if field == "" || len(obj) != 2 || obj[field] == nil {
					return invalidConfig(path, "must contain exactly type and its credential field")
				}
			}
		}
		if typ == reflect.TypeFor[credentials.RouterProvider]() || typ == reflect.TypeFor[configProviderUpdate]() {
			if !bytes.Equal(bytes.TrimSpace(obj["preset"]), []byte("null")) && obj["base_url"] != nil {
				return invalidConfig(path+".base_url", "must be absent for presets")
			}
			if bytes.Equal(bytes.TrimSpace(obj["system_one_upstream_format"]), []byte(`""`)) {
				return invalidConfig(path+".system_one_upstream_format", "must be "+protocol.SystemOneUpstreamCloudflare)
			}
		}
		if (typ == reflect.TypeFor[credentials.RouterModel]() || typ == reflect.TypeFor[configModelUpdate]()) &&
			bytes.Equal(bytes.TrimSpace(obj["thinking"]), []byte(`""`)) {
			return invalidConfig(path+".thinking", "must be a model thinking level")
		}
	case reflect.Slice:
		var arr []json.RawMessage
		if json.Unmarshal(v, &arr) != nil || arr == nil {
			return invalidConfig(path, "must be an array")
		}
		for i, value := range arr {
			if err := configShape(value, typ.Elem(), fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}
	case reflect.Map:
		var obj map[string]json.RawMessage
		if json.Unmarshal(v, &obj) != nil || obj == nil {
			return invalidConfig(path, "must be an object")
		}
		if typ.Elem().Kind() == reflect.String {
			for key, value := range obj {
				validID := credentials.ValidAccountID(key)
				if path == "request.selections" {
					validID = credentials.ValidLinkID(key)
				}
				if !validID {
					return invalidConfig(path, "invalid identifier")
				}
				if err := configShape(value, typ.Elem(), path+"."+key); err != nil {
					return err
				}
			}
		}
	case reflect.String:
		var s string
		if len(v) == 0 || v[0] != '"' || !validJSONUnicode(v) || json.Unmarshal(v, &s) != nil {
			return invalidConfig(path, "must be a Unicode string")
		}
		if typ == reflect.TypeFor[routepolicy.SpecMode]() {
			if _, ok := routepolicy.ParseSpecMode(s); !ok {
				return invalidConfig(path, "must be min or max")
			}
		}
	default:
		if json.Unmarshal(v, reflect.New(typ).Interface()) != nil {
			return invalidConfig(path, "invalid field type")
		}
	}
	return nil
}

func (h *Handler) readConfigBody(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, bool) {
	media, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/json" || len(r.Header.Values("Content-Type")) != 1 || params["charset"] != "" && !strings.EqualFold(params["charset"], "utf-8") {
		h.writeConfigError(w, &ConfigError{Status: 415, Code: "unsupported_media_type", Message: "Content-Type must be application/json with UTF-8 encoding"})
		return nil, false
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		h.writeConfigError(w, &ConfigError{Status: 413, Code: "request_too_large", Message: "control request is too large"})
		return nil, false
	}
	if !utf8.Valid(raw) || jsonstrict.CheckNoDuplicateKeys(raw) != nil || !json.Valid(raw) || !configUnicode(raw) {
		h.writeConfigError(w, invalidConfig("request", "must be strict UTF-8 JSON"))
		return nil, false
	}
	return raw, true
}

// ValidJSONUnicodeEscapes exposes the same raw-string Unicode boundary used by
// strict configuration writes to the CLI's bounded selection-error decoder.
func ValidJSONUnicodeEscapes(raw []byte) bool { return configUnicode(raw) }

// Raw body values remain opaque, but every JSON string (including object keys)
// must still be valid Unicode; encoding/json otherwise replaces lone surrogates.
func configUnicode(raw []byte) bool {
	for i := 0; i < len(raw); i++ {
		if raw[i] != '"' {
			continue
		}
		start := i
		i++
		for i < len(raw) && raw[i] != '"' {
			if raw[i] == '\\' {
				i++
			}
			i++
		}
		if i >= len(raw) || !validJSONUnicode(raw[start:i+1]) {
			return false
		}
	}
	return true
}

// upgradeRequiredError is the 409 returned for any legacy shape in a version 6
// PUT. The path names the offending schema field; no input value is echoed.
func upgradeRequiredError(path string) *ConfigError {
	return &ConfigError{Status: 409, Code: "config_upgrade_required", Message: "configuration requires the version 6 shape", Path: path, Reason: "not allowed in version 6"}
}

// validateRawV5Shape rejects the legacy target-group, selection, failover and
// route provider keys before any decoding.
func validateRawV5Shape(top map[string]json.RawMessage) *ConfigError {
	for _, key := range []string{"target_groups", "selections"} {
		if _, ok := top[key]; ok {
			return upgradeRequiredError(key)
		}
	}
	rawLinks, ok := top["links"]
	if !ok {
		return nil
	}
	var items []json.RawMessage
	if json.Unmarshal(rawLinks, &items) != nil {
		return nil
	}
	for i, item := range items {
		var obj map[string]json.RawMessage
		if json.Unmarshal(item, &obj) != nil {
			continue
		}
		for _, key := range []string{"failover", "target_group", "providers"} {
			if _, ok := obj[key]; ok {
				return upgradeRequiredError(fmt.Sprintf("links[%d].%s", i, key))
			}
		}
	}
	return nil
}

// validateRawV6Shape enforces the version envelope before decoding or any
// mutation. A missing envelope or provider protocol is an older writer and
// returns 409; a present but malformed value is strict invalid input. Neither
// path can fall back to Chat or reach ConfigurationAPI.Put.
func validateRawV6Shape(top map[string]json.RawMessage) *ConfigError {
	rawVersion, ok := top["router_version"]
	if !ok {
		return upgradeRequiredError("request.router_version")
	}
	var version int
	if bytes.Equal(bytes.TrimSpace(rawVersion), []byte("null")) || json.Unmarshal(rawVersion, &version) != nil || version != credentials.RouterVersionCurrent && version != credentials.RouterVersionInstances {
		return invalidConfig("request.router_version", "must be 6 or 7")
	}
	rawProviders, ok := top["providers"]
	if !ok {
		// configShape reports the missing required field without mutating.
		return nil
	}
	var providers []json.RawMessage
	if json.Unmarshal(rawProviders, &providers) != nil {
		return nil
	}
	for i, raw := range providers {
		var obj map[string]json.RawMessage
		if json.Unmarshal(raw, &obj) != nil || obj == nil {
			continue
		}
		path := fmt.Sprintf("request.providers[%d].protocol", i)
		value, ok := obj["protocol"]
		if !ok {
			return upgradeRequiredError(path)
		}
		var name string
		if bytes.Equal(bytes.TrimSpace(value), []byte("null")) || json.Unmarshal(value, &name) != nil {
			return invalidConfig(path, "must be one of the six protocols")
		}
		if _, err := protocol.Parse(name); err != nil {
			return invalidConfig(path, "must be one of the six protocols")
		}
		if err := validateRawAdditionalProtocols(i, name, obj); err != nil {
			return err
		}
	}
	return nil
}

// validateRawAdditionalProtocols validates the optional multi-protocol list on
// its raw provider object, before any typed decode or candidate build. The
// paths are request-owned; reasons never echo a client value.
func validateRawAdditionalProtocols(index int, primary string, obj map[string]json.RawMessage) *ConfigError {
	raw, ok := obj["additional_protocols"]
	if !ok {
		return nil
	}
	path := fmt.Sprintf("request.providers[%d].additional_protocols", index)
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return invalidConfig(path, "null is not permitted")
	}
	var names []string
	if json.Unmarshal(raw, &names) != nil {
		return invalidConfig(path, "must be an array of protocols")
	}
	if len(names) > 4 {
		return invalidConfig(path, "must have at most four entries")
	}
	if bytes.Equal(bytes.TrimSpace(obj["preset"]), []byte("null")) {
		// preset:null is the custom-provider spelling; non-null stays Chat-only.
	} else if _, present := obj["preset"]; present {
		return invalidConfig(path, "preset providers may not declare additional protocols")
	}
	seen := map[string]bool{primary: true}
	for _, name := range names {
		id, err := protocol.Parse(name)
		if err != nil {
			return invalidConfig(path, "must be one of the six protocols")
		}
		switch id {
		case protocol.OpenAIChat, protocol.OpenAIResponses, protocol.AnthropicMessages, protocol.Gemini, protocol.Ollama:
		default:
			return invalidConfig(path, "must be conversation protocols")
		}
		if seen[name] {
			return invalidConfig(path, "must not repeat a protocol")
		}
		seen[name] = true
	}
	return nil
}

func (h *Handler) serveConfiguration(w http.ResponseWriter, r *http.Request) {
	var result any
	var err error
	if r.Method == http.MethodGet {
		if h.configuration.Get == nil {
			h.configUnavailable(w)
			return
		}
		result, err = h.configuration.Get(r.Context())
	} else {
		raw, ok := h.readConfigBody(w, r, MaxConfigRequestBytes)
		if !ok {
			return
		}
		var top map[string]json.RawMessage
		if json.Unmarshal(raw, &top) != nil {
			h.writeConfigError(w, invalidConfig("request", "invalid JSON"))
			return
		}
		if err := validateRawV5Shape(top); err != nil {
			h.writeConfigFailure(w, err)
			return
		}
		if err := validateRawV6Shape(top); err != nil {
			h.writeConfigFailure(w, err)
			return
		}
		if err = configShape(raw, reflect.TypeFor[configUpdateWire](), "request"); err != nil {
			h.writeConfigFailure(w, err)
			return
		}
		// The typed Group struct loses kind-specific field presence through
		// omitempty. Decode the original groups array with the policy union
		// before any typed cleanup, so an unknown kind, an allocation mode
		// omission, or a field forbidden for a legacy kind cannot reach save.
		hasGroups := false
		var decodedGroups []routepolicy.Group
		if rawGroups, ok := top["groups"]; ok {
			groups, groupErr := routepolicy.DecodeGroups(rawGroups, "request.groups")
			if groupErr != nil {
				var field *routepolicy.ValidationError
				if errors.As(groupErr, &field) {
					h.writeConfigFailure(w, invalidConfig(field.Path, field.Reason))
				} else {
					h.writeConfigFailure(w, invalidConfig("request.groups", "invalid route policy"))
				}
				return
			}
			decodedGroups, hasGroups = groups, true
		}
		var wire configUpdateWire
		if json.Unmarshal(raw, &wire) != nil {
			h.writeConfigError(w, invalidConfig("request", "invalid JSON"))
			return
		}
		if hasGroups {
			wire.Groups = &decodedGroups
		}
		for i := range wire.Models {
			// Clearing and setting a price in the same node is contradictory;
			// refuse it instead of silently choosing one.
			if wire.Models[i].ClearPrice && wire.Models[i].Price != nil {
				h.writeConfigFailure(w, invalidConfig(fmt.Sprintf("request.models[%d].clear_price", i), "only allowed without price"))
				return
			}
		}
		in := wire.update()
		if in.MaxConcurrentRequests != nil && (*in.MaxConcurrentRequests < 1 || *in.MaxConcurrentRequests > credentials.MaxConcurrentRequestsLimit) {
			h.writeConfigFailure(w, invalidConfig("max_concurrent_requests", "must be an integer from 1 through 128"))
			return
		}
		for i := range in.Links {
			for j := range in.Links[i].Route {
				if in.Links[i].Route[j].Weight != nil {
					h.writeConfigFailure(w, invalidConfig(fmt.Sprintf("links[%d].route[%d].weight", i, j), "not allowed here"))
					return
				}
			}
		}
		if err := credentials.ValidateRouterExtensions(in.RouterVersion, in.FirstTokenTimeout, in.FailoverPatienceSeconds, in.ImageFallback, in.Pricing); err != nil {
			var field *credentials.RouterValidationError
			if errors.As(err, &field) {
				h.writeConfigFailure(w, invalidConfig(field.Path, field.Reason))
			} else {
				h.writeConfigFailure(w, invalidConfig("request", "invalid routing extensions"))
			}
			return
		}
		// An explicit zero is the clear sentinel for the AMD display cap; it is
		// normalized away before the private document is built.
		for i := range in.Providers {
			limit := in.Providers[i].AmdDailyPtsLimit
			if limit == nil || *limit == 0 {
				continue
			}
			if *limit < 1 || *limit > credentials.MaxAmdDailyPtsLimit {
				h.writeConfigFailure(w, invalidConfig(fmt.Sprintf("providers[%d].amd_daily_pts_limit", i), "must be an integer from 1 through 1000000"))
				return
			}
		}
		if h.configuration.Put == nil {
			h.configUnavailable(w)
			return
		}
		result, err = h.configuration.Put(r.Context(), in)
	}
	if err != nil {
		h.writeConfigFailure(w, err)
		return
	}
	h.writeConfigResult(w, result)
}

func (h *Handler) serveModel(w http.ResponseWriter, r *http.Request, endpoint string) {
	raw, ok := h.readConfigBody(w, r, 4<<10)
	if !ok {
		return
	}
	var in struct {
		Model string `json:"model"`
	}
	var obj map[string]json.RawMessage
	if configShape(raw, reflect.TypeOf(in), "request") != nil || json.Unmarshal(raw, &in) != nil || json.Unmarshal(raw, &obj) != nil || len(obj) != 1 || !slugPattern.MatchString(in.Model) {
		h.writeConfigError(w, invalidConfig("model", "one valid model is required"))
		return
	}
	if h.configuration.SwitchModel == nil {
		h.configUnavailable(w)
		return
	}
	result, err := h.configuration.SwitchModel(r.Context(), endpoint, in.Model)
	if err != nil {
		h.writeConfigFailure(w, err)
		return
	}
	h.writeConfigResult(w, result)
}

func (h *Handler) writeConfigResult(w http.ResponseWriter, result any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(result)
}
func (h *Handler) configUnavailable(w http.ResponseWriter) {
	h.writeConfigError(w, &ConfigError{Status: 503, Code: "config_mutation_unavailable", Message: "configuration is unavailable"})
}
func (h *Handler) writeConfigFailure(w http.ResponseWriter, err error) {
	if e, ok := err.(*ConfigError); ok && e != nil {
		h.writeConfigError(w, e)
		return
	}
	h.writeConfigError(w, &ConfigError{Status: 500, Code: "internal_error", Message: "control operation failed"})
}
func (h *Handler) writeConfigError(w http.ResponseWriter, e *ConfigError) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(e.Status)
	_ = json.NewEncoder(w).Encode(map[string]*ConfigError{"error": e})
}
