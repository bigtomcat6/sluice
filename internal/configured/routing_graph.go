package configured

import (
	"bytes"
	"encoding/json"
	"maps"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"sluice/internal/capacity"
	"sluice/internal/catalog/thinking"
	"sluice/internal/credentials"
	"sluice/internal/jsonstrict"
	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
)

type Limit struct{ Context, Output int64 }
type ModelSpec struct {
	Limit Limit
	Body  map[string]json.RawMessage
	// WireModel is the upstream model id. It defaults to the model key when a
	// caller does not set it, so the public model id and the wire id may differ
	// per template without changing the routing key.
	WireModel string
	Thinking  string
	Spec      *InstanceSpec
	// ImageSetting is the user image declaration. A zero value follows verified
	// startup evidence; the resolved answer feeds admission, advertisement and
	// the provider-detail projection.
	ImageSetting credentials.InstanceImageSetting
	// Capacity is the model-scope limit declaration. It is local metadata:
	// Route and SameTarget deliberately do not carry it.
	Capacity capacity.Limits
	// ResponsesOnly requires this model's outbound wire to be Responses even
	// when the inbound protocol is otherwise declared. The provider must
	// declare Responses; the config validator enforces that before compile.
	ResponsesOnly bool
}
type ProviderSpec struct {
	ID, Name, API, BaseURL, ReasoningField string
	// TemplateID identifies the frozen catalog template an account instance came
	// from; ID stays the account id. Empty for declaration/template inputs.
	TemplateID string
	// AdditionalProtocols lists extra wire protocols this account supports
	// beyond API. Empty means only API is available. All protocols share the
	// same base URL, credential and account-wide limits.
	AdditionalProtocols []protocol.ID
	// ThinkingStyle selects the thinking wire shape for this gateway; see the
	// internal/catalog/thinking style constants. Empty uses the DeepSeek shape.
	ThinkingStyle           string
	CacheTTLSeconds         int
	OpenRouterQuantizations []string
	// AmdDailyPtsLimit is the optional manual AMD Radeon Cloud daily points
	// display cap. Zero means no local cap; it is local metadata and never
	// changes routing or request limits.
	AmdDailyPtsLimit int
	Credential       credentials.Ref
	Headers          map[string]string
	Body             map[string]json.RawMessage
	Models           map[string]ModelSpec
	ModelOrder       []string // Schema-4 provider configuration order; nil uses sorted map keys.
	// Capacity is the provider-scope limit declaration. It is local metadata:
	// Route and SameTarget deliberately do not carry it.
	Capacity capacity.Limits
	// CredentialDigest fingerprints the actual managed credential value. A
	// rotation can keep the reference unchanged, so target identity must also
	// compare this non-reversible digest.
	CredentialDigest string
	// SystemOneUpstreamFormat selects the saved System One envelope for this
	// provider. Empty is the ordinary System One wire; the only other
	// supported value is protocol.SystemOneUpstreamCloudflare. It selects a
	// different request path and body envelope, so target identity includes it.
	SystemOneUpstreamFormat string
}

func (p ProviderSpec) ModelIDs() []string {
	if p.ModelOrder != nil {
		return slices.Clone(p.ModelOrder)
	}
	return sortedKeys(p.Models)
}

type Upstream struct{ Provider, Model string }
type EndpointSpec struct {
	ID, Default string
	// Model is the declared public catalog model id. Body is a top-level request
	// overlay applied after the template provider/model bodies.
	Model     string
	Models    []string
	Providers []string // Derived saved-provider projection for schema-4 routes.
	// Route is the version 5 route list; order is the attempt order. Attempts
	// bounds how many candidates one request may really send.
	Route     []routepolicy.Card   `json:"route,omitempty"`
	Attempts  int                  `json:"attempts,omitempty"`
	SpecMode  routepolicy.SpecMode `json:"spec_mode,omitempty"`
	Body      map[string]json.RawMessage
	Thinking  map[string]string // Per-model link override; explicit follow wins over global.
	Upstreams []Upstream
	Limit     Limit // Fixed declaration advertisement, never derived from accounts.
}

// ImageEvidence reports the verified startup-refreshed image declaration for
// one provider incarnation and upstream wire model. nil means the upstream did
// not state a usable answer. It is a read-only runtime overlay, never saved
// configuration, and it never enters a revision.
type ImageEvidence func(providerID, wireModel string) *bool

type GraphInput struct {
	DataAddr, ControlAddr string
	// MaxConcurrentRequests is the effective global request concurrency. Zero
	// selects the fixed default; the credentials boundary owns the 1-128 bound.
	MaxConcurrentRequests    int
	UpstreamAccountExclusive bool
	// ImageEvidence is the optional verified upstream image overlay applied
	// after explicit user settings and before the declared catalog snapshot.
	ImageEvidence ImageEvidence
	// Schema4 accepts an empty library and per-link declaration limits compiled
	// from the saved model library, rather than from effective upstreams.
	Schema4 bool
	// DefaultLimit is the fixed public advertisement applied to every endpoint.
	// When zero, the legacy minimum across the declared upstreams is used.
	DefaultLimit Limit
	Providers    []ProviderSpec
	Endpoints    []EndpointSpec
	// Policy is the version 5 route policy: reusable schedules and groups.
	Policy routepolicy.Policy
}
type Graph struct {
	providerOrder, endpointOrder                           []string
	providers                                              map[string]ProviderSpec
	endpoints                                              map[string]EndpointSpec
	policy                                                 *routepolicy.Compiled
	modelCompatible                                        bool
	maxConcurrentRequests                                  int
	upstreamAccountExclusive                               bool
	imageEvidence                                          ImageEvidence
	dataAddr, controlAddr, publicRevision, privateRevision string
	instanceRefs                                           map[string]map[string]bool
}
type Route struct {
	ModelID                                                                         string // Public model, distinct from the upstream wire name.
	Thinking                                                                        string // Effective level for this selected/bound model in the current view.
	EndpointID, ProviderID, TemplateID, UpstreamModel, API, BaseURL, ReasoningField string
	// PreferredProtocol is the provider's primary protocol. API keeps the wire
	// spelling a request froze; on a compiled graph route the two agree. It is
	// empty on legacy/hand-built routes and then derives from API.
	PreferredProtocol protocol.ID
	// AdditionalProtocols lists the extra wire protocols this target declares
	// beyond the primary. It is configuration authority only: a request freezes
	// its effective wire once and revalidates declaration membership, never the
	// live preferred protocol.
	AdditionalProtocols []protocol.ID
	// ResponsesOnly marks a model that must use Responses ahead of a declared
	// inbound match. Its provider must declare Responses; config validation
	// rejects the combination otherwise.
	ResponsesOnly                         bool
	ThinkingStyle                         string // Thinking wire shape of the selected gateway.
	OpenRouterQuantizations               []string
	Credential                            credentials.Ref
	CredentialDigest                      string
	Headers                               map[string]string
	ProviderBody, ModelBody, EndpointBody map[string]json.RawMessage
	Limit                                 Limit
	Capabilities                          *InstanceSpec // Effective frozen declaration; nil only in policy-only/structural routes.
	// SystemOneUpstreamFormat is the saved System One envelope selector. Empty
	// is the ordinary System One wire; the only other supported value is the
	// Cloudflare Workers AI platform envelope. It selects a different request
	// path and body envelope, so target identity includes it.
	SystemOneUpstreamFormat string
}

// SameTarget reports whether b still names the same actual upstream target
// and still declares the wire protocol frozen into a.API: destination, wire
// model, credential source and static headers must match, and b must declare
// the frozen wire. Local limits and request templates are excluded so an
// unrelated publication does not revoke an already-admitted target. It
// deliberately avoids comparing two preferred spellings: a later publication
// may change which protocol the provider prefers while continuing to support
// the wire this admitted request selected.
func SameTarget(a, b Route) bool {
	wire, ok := a.WireProtocol()
	if !ok {
		return false
	}
	return SameWireTarget(a, b) && b.DeclaresProtocol(wire)
}

// SameWireTarget compares the actual destination identity while ignoring the
// preferred protocol spelling. A multi-protocol request uses it together with
// DeclaresProtocol to fence the frozen wire against the live declaration rather
// than against a possibly changed preference.
func SameWireTarget(a, b Route) bool {
	return a.ProviderID == b.ProviderID &&
		a.BaseURL == b.BaseURL &&
		a.UpstreamModel == b.UpstreamModel &&
		a.SystemOneUpstreamFormat == b.SystemOneUpstreamFormat &&
		a.Credential == b.Credential &&
		a.CredentialDigest == b.CredentialDigest &&
		maps.Equal(a.Headers, b.Headers)
}

func graphFieldError(path, reason string) error {
	return &Error{Code: "config_invalid_schema", Path: path, Reason: reason}
}

// ProtocolForAPI maps the compiled provider API spelling to the protocol it
// dispatches. The mapping is one-to-one and read-only.
func ProtocolForAPI(api string) (protocol.ID, bool) {
	for _, row := range protocolAPIs {
		if row.api == api {
			return row.id, true
		}
	}
	return "", false
}

// APIForProtocol maps a protocol to its compiled provider API spelling.
func APIForProtocol(id protocol.ID) (string, bool) {
	for _, row := range protocolAPIs {
		if row.id == id {
			return row.api, true
		}
	}
	return "", false
}

var protocolAPIs = [...]struct {
	id  protocol.ID
	api string
}{
	{protocol.OpenAIChat, "openai-compatible"},
	{protocol.OpenAIResponses, "openai-responses"},
	{protocol.AnthropicMessages, "anthropic-messages"},
	{protocol.Gemini, "gemini"},
	{protocol.Ollama, "ollama"},
	{protocol.SystemOne, "system-one"},
	{protocol.OpenAIDecisions, "openai-decisions"},
	{protocol.GeminiDecisions, "gemini-decisions"},
	{protocol.OpenRouterDecisions, "openrouter-decisions"},
}

// graphFieldPath escapes untrusted IDs/keys, never values or source lines.
func graphFieldPath(parent, key string) string {
	part := key
	if key == "" || strings.Trim(key, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789_-") != "" {
		part = strconv.QuoteToASCII(key)
	}
	if parent == "" {
		return part
	}
	return parent + "." + part
}

func sortedKeys[T any](m map[string]T) []string {
	return slices.Sorted(maps.Keys(m))
}

// CompileGraph is pure: references are checked, never resolved. All owned
// collections (including RawMessage backing bytes) are copied after validation.
func CompileGraph(in GraphInput) (*Graph, error) {
	d, ok := listener(in.DataAddr)
	if !ok {
		return nil, graphFieldError("server.data_addr", "must be a 127.0.0.1 listener on port 1024–65535")
	}
	c, ok := listener(in.ControlAddr)
	if !ok || d == c {
		return nil, graphFieldError("server.control_addr", "must be a distinct 127.0.0.1 listener on port 1024–65535")
	}
	g := &Graph{providers: map[string]ProviderSpec{}, endpoints: map[string]EndpointSpec{}, dataAddr: in.DataAddr, controlAddr: in.ControlAddr, modelCompatible: in.Schema4, maxConcurrentRequests: in.MaxConcurrentRequests, upstreamAccountExclusive: in.UpstreamAccountExclusive, imageEvidence: in.ImageEvidence}
	if g.maxConcurrentRequests == 0 {
		g.maxConcurrentRequests = DefaultMaxConcurrentRequests
	}
	if !in.Schema4 && len(in.Endpoints) == 0 {
		return nil, graphFieldError("endpoints", "must not be empty")
	}
	for _, p := range in.Providers {
		p = cloneProvider(p)
		path := graphFieldPath("providers", p.ID)
		if p.ModelOrder != nil {
			seen := map[string]bool{}
			for _, id := range p.ModelOrder {
				if _, ok := p.Models[id]; !ok || seen[id] {
					return nil, graphFieldError(path+".models", "invalid model order")
				}
				seen[id] = true
			}
			if len(seen) != len(p.Models) {
				return nil, graphFieldError(path+".models", "incomplete model order")
			}
		}
		if _, exists := g.providers[p.ID]; exists || !idRE.MatchString(p.ID) {
			return nil, graphFieldError(path, "must have a unique valid provider ID")
		}
		if !text(p.Name) {
			return nil, graphFieldError(path+".name", "must be nonempty display text of at most 256 bytes")
		}
		if _, ok := ProtocolForAPI(p.API); !ok {
			return nil, graphFieldError(path+".api", "must be a canonical protocol API")
		}
		base, err := CanonicalBaseURL(p.BaseURL)
		if in.Schema4 {
			base, err = CanonicalModelBaseURL(p.BaseURL)
		}
		if err != nil {
			return nil, graphFieldError(path+".base_url", "must be HTTPS or literal loopback HTTP with a valid API path")
		}
		p.BaseURL = base
		if !validCredentialRef(p.Credential) {
			return nil, graphFieldError(path+".api_key", "only valid env, file or opencode references are supported")
		}
		if p.OpenRouterQuantizations != nil {
			norm, err := credentials.NormalizeQuantizations(p.OpenRouterQuantizations)
			if err != nil || !slices.Equal(norm, p.OpenRouterQuantizations) {
				return nil, graphFieldError(path+".openrouter_quantizations", "must be a canonical non-empty array")
			}
			p.OpenRouterQuantizations = norm
		}
		if p.ReasoningField == "" {
			p.ReasoningField = "reasoning_content"
		}
		if !text(p.ReasoningField) || standardMessageField(p.ReasoningField) {
			return nil, graphFieldError(path+".reasoning_field", "must be a nonstandard message field name")
		}
		if !thinking.ValidStyle(p.ThinkingStyle) {
			return nil, graphFieldError(path+".thinking_style", "must be a provider thinking style")
		}
		if p.SystemOneUpstreamFormat != "" && (p.API != "system-one" || p.SystemOneUpstreamFormat != protocol.SystemOneUpstreamCloudflare) {
			return nil, graphFieldError(path+".system_one_upstream_format", "must be cloudflare-workers-ai on a System One provider")
		}
		if len(p.AdditionalProtocols) > 0 {
			if p.TemplateID != "" {
				return nil, graphFieldError(path+".additional_protocols", "preset providers may not declare additional protocols")
			}
			primary, ok := ProtocolForAPI(p.API)
			if !ok {
				return nil, graphFieldError(path+".api", "must be a canonical protocol API")
			}
			if primary == protocol.SystemOne {
				return nil, graphFieldError(path+".additional_protocols", "System One providers may not declare additional protocols")
			}
			if len(p.AdditionalProtocols) > 4 {
				return nil, graphFieldError(path+".additional_protocols", "must have at most four entries")
			}
			seen := map[protocol.ID]bool{primary: true}
			for _, id := range p.AdditionalProtocols {
				descriptor, ok := protocol.Lookup(id)
				if !ok || descriptor.Family != protocol.FamilyConversation {
					return nil, graphFieldError(path+".additional_protocols", "must be conversation protocols")
				}
				if seen[id] {
					return nil, graphFieldError(path+".additional_protocols", "must not repeat a protocol")
				}
				seen[id] = true
			}
		}
		for id, m := range p.Models {
			if !m.ResponsesOnly {
				continue
			}
			primary, ok := ProtocolForAPI(p.API)
			declares := ok && primary == protocol.OpenAIResponses
			if !declares {
				for _, declared := range p.AdditionalProtocols {
					if declared == protocol.OpenAIResponses {
						declares = true
						break
					}
				}
			}
			if !declares {
				return nil, graphFieldError(graphFieldPath(path+".models", id)+".responses_only", "requires a declared Responses protocol")
			}
		}
		if err := validateHeaders(p.Headers, path+".headers"); err != nil {
			return nil, err
		}
		if err := validateBody(p.Body, path+".body"); err != nil {
			return nil, err
		}
		if !in.Schema4 && len(p.Models) == 0 {
			return nil, graphFieldError(path+".models", "must not be empty")
		}
		for _, id := range sortedKeys(p.Models) {
			mp := graphFieldPath(path+".models", id)
			m := p.Models[id]
			if m.Spec != nil {
				s := m.Spec
				if s.Limit.Context < 1 || s.Limit.Context > credentials.MaxRouterInstanceLimit || s.Limit.Output < 1 || s.Limit.Output > s.Limit.Context {
					return nil, graphFieldError(mp+".spec", "invalid instance limits")
				}
				if s.Input != nil && (*s.Input < 1 || *s.Input > credentials.MaxRouterInstanceLimit || *s.Input > s.Limit.Context) {
					return nil, graphFieldError(mp+".spec", "invalid instance input limit")
				}
			}
			if !modelID(id) {
				if id == "" {
					mp = path + ".models"
				}
				return nil, graphFieldError(mp, "model ID must be 1–256 printable ASCII bytes")
			}
			if m.Limit.Context < 1 {
				return nil, graphFieldError(mp+".limit.context", "must be a positive integer")
			}
			if m.Limit.Output < 1 || m.Limit.Output > m.Limit.Context {
				return nil, graphFieldError(mp+".limit.output", "must be positive and no greater than context")
			}
			if m.WireModel == "" {
				m.WireModel = id
			}
			if !modelID(m.WireModel) {
				return nil, graphFieldError(mp+".wire_model", "wire model ID must be 1–256 printable ASCII bytes")
			}
			if err := validateBody(m.Body, mp+".body"); err != nil {
				return nil, err
			}
			p.Models[id] = m
		}
		g.providers[p.ID] = cloneProvider(p)
		if in.Schema4 {
			g.providerOrder = append(g.providerOrder, p.ID)
		}
	}
	policy, err := compileRoutePolicy(in.Policy, in.Providers)
	if err != nil {
		return nil, err
	}
	g.policy = policy
	g.instanceRefs = map[string]map[string]bool{}
	for _, group := range in.Policy.Groups {
		if group.SpecMode.Instance() {
			if err := g.ValidateInstanceScope(policy, []routepolicy.Card{{Group: group.ID}}, nil); err != nil {
				return nil, err
			}
		}
	}
	for _, ep := range in.Endpoints {
		if in.Schema4 {
			// Compatibility is derived from saved models, never a route-local list.
			ep.Providers = append([]string{}, g.providerOrder...)
			ep.Upstreams = nil
			for _, id := range g.providerOrder {
				if _, ok := g.providers[id].Models[ep.Model]; ok {
					ep.Upstreams = append(ep.Upstreams, Upstream{Provider: id, Model: ep.Model})
				}
			}
			ep.Default = ""
			if len(ep.Upstreams) > 0 {
				ep.Default = ep.Upstreams[0].Provider
			}
		}
		path := graphFieldPath("endpoints", ep.ID)
		if _, exists := g.endpoints[ep.ID]; exists || !credentials.ValidLinkID(ep.ID) {
			return nil, graphFieldError(path, "must have a unique valid endpoint ID")
		}
		if ep.SpecMode != "" && !ep.SpecMode.Instance() {
			return nil, graphFieldError(path+".spec_mode", "must be min or max")
		}
		if ep.Model != "" {
			if !modelID(ep.Model) {
				return nil, graphFieldError(path+".model", "model ID must be 1–256 printable ASCII bytes")
			}
		}
		if err := validateBody(ep.Body, path+".body"); err != nil {
			return nil, err
		}
		seen := map[string]bool{}
		declared := in.Schema4 || in.DefaultLimit.Context > 0 && in.DefaultLimit.Output > 0
		if in.Schema4 && (ep.Limit.Context < 1 || ep.Limit.Output < 1 || ep.Limit.Output > ep.Limit.Context) {
			return nil, graphFieldError(path+".limit", "invalid declaration limits")
		}
		for idx, u := range ep.Upstreams {
			up := path + ".upstreams[" + strconv.Itoa(idx) + "]"
			p, ok := g.providers[u.Provider]
			if !ok || seen[u.Provider] {
				return nil, graphFieldError(up+".provider", "must reference a declared provider only once per endpoint")
			}
			m, ok := p.Models[u.Model]
			if !ok {
				return nil, graphFieldError(up+".model", "must reference a model declared by this provider")
			}
			if !declared {
				if idx == 0 {
					ep.Limit = m.Limit
				} else {
					ep.Limit = minLimit(ep.Limit, m.Limit)
				}
			}
			seen[u.Provider] = true
		}
		if in.DefaultLimit.Context > 0 && in.DefaultLimit.Output > 0 {
			ep.Limit = in.DefaultLimit
		}
		if len(ep.Upstreams) > 0 {
			if !seen[ep.Default] {
				return nil, graphFieldError(path+".default", "must reference a provider in upstreams")
			}
		} else if ep.Default != "" {
			return nil, graphFieldError(path+".default", "must be empty when the endpoint has no upstreams")
		}
		if err := g.validateEndpointRoute(ep, path); err != nil {
			return nil, err
		}
		if ep.SpecMode.Instance() {
			if err := g.ValidateInstanceScope(policy, ep.Route, ep.Body); err != nil {
				return nil, err
			}
			g.instanceRefs[ep.ID] = staticInstanceRefs(g.policy, ep.Route)
			if spec, ok := AggregateSpecs(ep.SpecMode, g.instanceLeaves(ep)); ok {
				ep.Limit = spec.Limit
			}
		}
		g.endpoints[ep.ID] = cloneEndpoint(ep)
		if in.Schema4 {
			g.endpointOrder = append(g.endpointOrder, ep.ID)
		}
	}
	g.setRoutingRevisions()
	return g, nil
}

func modelID(id string) bool {
	if len(id) < 1 || len(id) > 256 {
		return false
	}
	for _, b := range []byte(id) {
		if b < 0x20 || b > 0x7e {
			return false
		}
	}
	return true
}
func minLimit(a, b Limit) Limit {
	return Limit{Context: min(a.Context, b.Context), Output: min(a.Output, b.Output)}
}
func validCredentialRef(ref credentials.Ref) bool {
	var raw string
	switch ref.Kind {
	case credentials.KindEnv:
		raw = "{env:" + ref.Env + "}"
	case credentials.KindFile:
		raw = "{file:" + ref.Path + "}"
	case credentials.KindOpenCode:
		raw = "{opencode:" + ref.ProviderID + "}"
	case credentials.KindManagedLocal:
		// A managed account reference is an absolute private accounts path plus
		// a valid account ID and nothing else. The compiler never resolves the
		// key; resolution stays in credentials at request time.
		return ref.Env == "" && credentials.ValidAccountID(ref.ProviderID) &&
			credentials.ValidReferenceText(ref.Path, 4096) &&
			credentials.CredentialPathReason(ref.Path, runtime.GOOS == "windows") == ""
	default:
		return false
	}
	parsed, err := credentials.ParseReference(raw, ref.Path)
	return err == nil && parsed == ref
}
func standardMessageField(s string) bool {
	switch s {
	case "role", "content", "tool_calls", "tool_call_id", "name", "refusal", "function_call", "audio":
		return true
	}
	return false
}
func httpToken(s string) bool {
	if s == "" {
		return false
	}
	for _, b := range []byte(s) {
		if !(b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || strings.ContainsRune("!#$%&'*+-.^_`|~", rune(b))) {
			return false
		}
	}
	return true
}
func managedHeader(s string) bool {
	switch strings.ToLower(s) {
	case "authorization", "host", "content-type", "content-length", "accept", "connection", "keep-alive", "proxy-authenticate", "proxy-authorization", "te", "trailer", "transfer-encoding", "upgrade", "proxy-connection",
		// An explicit Accept-Encoding disables the transport's transparent
		// decompression, so compressed responses would reach the JSON/SSE parsers.
		"accept-encoding":
		return true
	}
	return false
}
func validateHeaders(headers map[string]string, path string) error {
	seen := map[string]bool{}
	for _, name := range sortedKeys(headers) {
		hp := graphFieldPath(path, name)
		lower := strings.ToLower(name)
		if !httpToken(name) || managedHeader(name) || seen[lower] {
			return graphFieldError(hp, "must be a unique HTTP token and not a router-managed header")
		}
		for _, b := range []byte(headers[name]) {
			if b < 0x20 || b == 0x7f {
				return graphFieldError(hp, "must not contain control characters")
			}
		}
		seen[lower] = true
	}
	return nil
}
func validateBody(body map[string]json.RawMessage, path string) error {
	for _, key := range sortedKeys(body) {
		bp := graphFieldPath(path, key)
		if key == "model" || key == "messages" || key == "stream" {
			return graphFieldError(bp, "is managed by the router")
		}
		if !utf8.Valid(body[key]) || jsonstrict.CheckNoDuplicateKeys(body[key]) != nil {
			return graphFieldError(bp, "must be a JSON value")
		}
		// Single-choice responses are assumed downstream (spec §6.5).
		if key == "n" && string(bytes.TrimSpace(body[key])) != "1" {
			return graphFieldError(bp, "may only be the integer 1")
		}
	}
	return nil
}
func cloneBody(body map[string]json.RawMessage) map[string]json.RawMessage {
	if body == nil {
		return nil
	}
	out := make(map[string]json.RawMessage, len(body))
	for key, v := range body {
		out[key] = append(json.RawMessage(nil), v...)
	}
	return out
}
func cloneProvider(p ProviderSpec) ProviderSpec {
	p.ModelOrder = slices.Clone(p.ModelOrder)
	p.AdditionalProtocols = slices.Clone(p.AdditionalProtocols)
	p.Headers = maps.Clone(p.Headers)
	p.Body = cloneBody(p.Body)
	p.OpenRouterQuantizations = slices.Clone(p.OpenRouterQuantizations)
	p.Capacity.Rates = slices.Clone(p.Capacity.Rates)
	if p.Models != nil {
		models := make(map[string]ModelSpec, len(p.Models))
		for id, m := range p.Models {
			m.Body = cloneBody(m.Body)
			m.Capacity.Rates = slices.Clone(m.Capacity.Rates)
			if m.Spec != nil {
				spec := *m.Spec
				if spec.Input != nil {
					input := *spec.Input
					spec.Input = &input
				}
				m.Spec = &spec
			}
			models[id] = m
		}
		p.Models = models
	}
	return p
}
func cloneEndpoint(ep EndpointSpec) EndpointSpec {
	ep.Models = slices.Clone(ep.Models)
	ep.Providers = slices.Clone(ep.Providers)
	ep.Route = append([]routepolicy.Card(nil), ep.Route...)
	ep.Upstreams = append([]Upstream(nil), ep.Upstreams...)
	ep.Body = cloneBody(ep.Body)
	ep.Thinking = maps.Clone(ep.Thinking)
	return ep
}
func (g *Graph) Provider(id string) (ProviderSpec, bool) {
	p, ok := g.providers[id]
	return cloneProvider(p), ok
}

// HasWireModel checks the provider's configured upstream identity, independent
// of its public aliases and link policies.
func (g *Graph) HasWireModel(provider, wire string) bool {
	for _, model := range g.providers[provider].Models {
		if model.WireModel == wire {
			return true
		}
	}
	return false
}

// VisitWireRouteTargets visits every link and alias that accepts one of the
// supplied provider/wire pairs, regardless of the currently scheduled plan. A
// provider that declares additional protocols visits each declared wire: the
// per-wire evidence must see exactly the spellings a request can freeze.
func (g *Graph) VisitWireRouteTargets(targets map[Upstream]struct{}, visit func(Route)) {
	providersByModel := make(map[string][]string)
	tracked := make(map[Upstream]struct{})
	seenProviders := make(map[string]bool)
	for target := range targets {
		id := target.Provider
		if seenProviders[id] {
			continue
		}
		seenProviders[id] = true
		provider := g.providers[id]
		for model, spec := range provider.Models {
			if _, ok := targets[Upstream{id, spec.WireModel}]; ok {
				providersByModel[model] = append(providersByModel[model], id)
				tracked[Upstream{id, model}] = struct{}{}
			}
		}
	}
	visitDeclared := func(route Route) {
		visit(route)
		provider := g.providers[route.ProviderID]
		for _, id := range provider.AdditionalProtocols {
			if wired, ok := route.WithWireProtocol(id); ok {
				visit(wired)
			}
		}
	}
	resolve := func(endpoint, provider, model string) {
		if route, err := g.RouteTarget(endpoint, provider, model); err == nil {
			visitDeclared(route)
		}
	}
	for id, ep := range g.endpoints {
		if ep.SpecMode.Instance() {
			for ref := range g.instanceRefs[id] {
				provider, model, _ := strings.Cut(ref, "\x00")
				if _, ok := tracked[Upstream{provider, model}]; ok {
					resolve(id, provider, model)
				}
			}
			continue
		}
		for _, model := range ep.Models {
			for _, provider := range providersByModel[model] {
				resolve(id, provider, model)
			}
		}
	}
}

func (g *Graph) Endpoint(id string) (EndpointSpec, bool) {
	ep, ok := g.endpoints[id]
	return cloneEndpoint(ep), ok
}
func (g *Graph) Providers() []ProviderSpec {
	out := sortedValues(g.providers)
	if len(g.providerOrder) > 0 {
		out = make([]ProviderSpec, 0, len(g.providerOrder))
		for _, id := range g.providerOrder {
			out = append(out, g.providers[id])
		}
	}
	for idx := range out {
		out[idx] = cloneProvider(out[idx])
	}
	return out
}
func (g *Graph) Endpoints() []EndpointSpec {
	out := sortedValues(g.endpoints)
	if len(g.endpointOrder) > 0 {
		out = make([]EndpointSpec, 0, len(g.endpointOrder))
		for _, id := range g.endpointOrder {
			out = append(out, g.endpoints[id])
		}
	}
	for idx := range out {
		out[idx] = cloneEndpoint(out[idx])
	}
	return out
}
func (g *Graph) Route(endpointID, providerID string) (Route, error) {
	ep, ok := g.endpoints[endpointID]
	if !ok {
		return Route{}, failure("route_unavailable")
	}
	for _, u := range ep.Upstreams {
		if u.Provider == providerID {
			return g.routeForModel(ep, providerID, u.Model)
		}
	}
	return Route{}, failure("route_unavailable")
}

// RouteModel resolves a durable turn pair against the latest configuration, not
// the effective upstream list for the link's current model.
func (g *Graph) RouteModel(endpointID, providerID, modelID string) (Route, error) {
	ep, ok := g.endpoints[endpointID]
	if !ok || !slices.Contains(ep.Models, modelID) && (!ep.SpecMode.Instance() || !g.instanceRefs[endpointID][instanceRefKey(providerID, modelID)]) {
		return Route{}, failure("route_unavailable")
	}
	selected := g.modelCompatible || slices.Contains(ep.Providers, providerID)
	if !g.modelCompatible && ep.Providers == nil { // Legacy structural fixtures have only upstreams.
		selected = slices.ContainsFunc(ep.Upstreams, func(u Upstream) bool { return u.Provider == providerID })
	}
	if !selected {
		return Route{}, failure("route_unavailable")
	}
	return g.routeForModel(ep, providerID, modelID)
}

func (g *Graph) routeForModel(ep EndpointSpec, providerID, modelID string) (Route, error) {
	p, ok := g.providers[providerID]
	if !ok {
		return Route{}, failure("route_unavailable")
	}
	m, ok := p.Models[modelID]
	if !ok {
		return Route{}, failure("route_unavailable")
	}
	if ep.SpecMode.Instance() {
		m.Limit = g.effectiveSpec(providerID, m).Limit
	}
	level := m.Thinking
	if local, exists := ep.Thinking[modelID]; exists {
		level = local
	}
	if level == "" {
		level = thinking.Follow
	}
	capabilities := g.effectiveSpec(providerID, m)
	primary, _ := ProtocolForAPI(p.API)
	return Route{ModelID: modelID, Thinking: level, EndpointID: ep.ID, ProviderID: p.ID, TemplateID: p.TemplateID, UpstreamModel: m.WireModel, API: p.API, BaseURL: p.BaseURL, ReasoningField: p.ReasoningField, ThinkingStyle: p.ThinkingStyle, OpenRouterQuantizations: append([]string(nil), p.OpenRouterQuantizations...), Credential: p.Credential, CredentialDigest: p.CredentialDigest, Headers: maps.Clone(p.Headers), ProviderBody: cloneBody(p.Body), ModelBody: cloneBody(m.Body), EndpointBody: cloneBody(ep.Body), Limit: m.Limit, Capabilities: &capabilities, SystemOneUpstreamFormat: p.SystemOneUpstreamFormat, PreferredProtocol: primary, AdditionalProtocols: append([]protocol.ID(nil), p.AdditionalProtocols...), ResponsesOnly: m.ResponsesOnly}, nil
}
