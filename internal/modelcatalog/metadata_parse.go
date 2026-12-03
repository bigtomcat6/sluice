package modelcatalog

import (
	"encoding/json"
	"io"
	"regexp"
	"slices"
	"sluice/internal/catalog/thinking"
	"sluice/internal/configured"
	"sort"
	"strings"
)

var decimalRE = regexp.MustCompile(`^(0|[1-9][0-9]*)(\.[0-9]+)?([eE][+-]?[0-9]+)?$`)

// referenceProviderID matches the control/native catalog_provider query value.
// Provider rows outside this shape stay indexed for exact internal use, but
// are never offered as selectable choices.
var referenceProviderID = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// catalogEndpointAlias names one exact vendor runtime endpoint whose public
// models.dev api uses a different, documented spelling. The alias is keyed by
// the exact provider id and is only active when that provider publishes exactly
// catalogAPI; it never matches a host, path prefix, display name or template
// resemblance.
type catalogEndpointAlias struct {
	catalogAPI string
	baseURL    string
}

// catalogEndpointAliases was verified on 2026-11-25 against
// https://models.dev/api.json: provider "opencode-go" (OpenCode Go) publishes
// https://opencode.ai/inference/go/openai/v1, and https://opencode.ai/docs/console/go
// documents the Go OpenAI base as /inference/go/openai/v1. The shipped frozen
// account template still calls the same Go product at /zen/go/v1
// (internal/catalog/catalog.go), so only that exact pair is aliased.
var catalogEndpointAliases = map[string]catalogEndpointAlias{
	"opencode-go": {
		catalogAPI: "https://opencode.ai/inference/go/openai/v1",
		baseURL:    "https://opencode.ai/zen/go/v1",
	},
}

// knownOfficialPriceProviders is the narrowly scoped fallback for official
// provider entries whose public models.dev shape omits the `api` field, so the
// exact endpoint index has no row to bind. Each base is the exact canonical
// official runtime endpoint already used by the trusted protocol rules; the
// value is the exact models.dev provider key. This table never participates in
// discovery and never matches a proxy, alias, host suffix or approximate path.
var knownOfficialPriceProviders = map[string]string{
	thinking.OpenAIResponsesBaseURL:   "openai",
	thinking.AnthropicMessagesBaseURL: "anthropic",
	thinking.GeminiBaseURL:            "google",
	// The official OpenAI-compatible Gemini base documented by the provider
	// readiness contract; the native base above is a different exact path.
	"https://generativelanguage.googleapis.com/v1beta/openai": "google",
}

func positive(n json.Number) *int64 {
	v, e := n.Int64()
	if e != nil || v <= 0 || v > 9007199254740991 {
		return nil
	}
	return &v
}
func price(n json.Number) *string {
	s := n.String()
	if len(s) > 64 || !decimalRE.MatchString(s) {
		return nil
	}
	return &s
}

// modalityList keeps an explicitly empty public-catalog array distinguishable
// from a missing one. Invalid text makes only the comparison field unknown.
func modalityList(values []string) *[]string {
	if len(values) > maxDetailModalities {
		return nil
	}
	for _, value := range values {
		if !safeText(value, maxDetailModalitySize) {
			return nil
		}
	}
	if values == nil {
		values = []string{}
	}
	return &values
}

func ParseMetadata(r io.Reader) (Metadata, error) {
	var providers map[string]struct {
		Name   json.RawMessage            `json:"name"`
		API    json.RawMessage            `json:"api"`
		Models map[string]json.RawMessage `json:"models"`
	}
	if boundedJSON(r, MetadataMaxBytes, &providers) != nil || providers == nil {
		return Metadata{}, ErrInvalid
	}
	if len(providers) > MetadataMaxProviderEntries {
		return Metadata{}, ErrInvalid
	}
	m := Metadata{
		index:             make(map[string][]metadataRow),
		providerRows:      make(map[string][]metadataRow),
		providerNames:     make(map[string]string),
		endpointProviders: make(map[string]map[string]struct{}),
		aliasEndpoints:    make(map[string]string),
		normalized:        make(map[string][]normalizedRef),
		official:          make(map[string][]*metadataRow),
	}
	count := 0
	for providerKey, p := range providers {
		count += len(p.Models)
		if count > MetadataMaxModels {
			return Metadata{}, ErrInvalid
		}
		// Missing, malformed or templated provider APIs are not an endpoint
		// index entry, but they do not drop the provider's exact model rows.
		var api string
		_ = json.Unmarshal(p.API, &api)
		identity, endpointErr := configured.CanonicalModelBaseURL(api)
		referenceProvider := ""
		if safeText(providerKey, 128) {
			referenceProvider = providerKey
			name := providerKey
			var providerName string
			if json.Unmarshal(p.Name, &providerName) == nil && safeText(providerName, 128) {
				name = providerName
			}
			m.providerNames[providerKey] = name
			if _, ok := m.providerRows[providerKey]; !ok {
				m.providerRows[providerKey] = nil
			}
		}
		rowCount := 0
		for key, raw := range p.Models {
			var row struct {
				ID         string  `json:"id"`
				Name       *string `json:"name"`
				Reasoning  *bool   `json:"reasoning"`
				Tools      *bool   `json:"tool_call"`
				Modalities *struct {
					Input  []string `json:"input"`
					Output []string `json:"output"`
				} `json:"modalities"`
				Limit struct {
					Context json.Number `json:"context"`
					Input   json.Number `json:"input"`
					Output  json.Number `json:"output"`
				} `json:"limit"`
				Cost struct {
					Input      json.Number `json:"input"`
					Output     json.Number `json:"output"`
					CacheRead  json.Number `json:"cache_read"`
					CacheWrite json.Number `json:"cache_write"`
				} `json:"cost"`
			}
			if json.Unmarshal(raw, &row) != nil || !safeText(key, 4096) || row.ID != "" && row.ID != key {
				return Metadata{}, ErrInvalid
			}
			item := baseItem(key)
			item.Sources = map[string]FieldSource{}
			if row.Name != nil && safeText(*row.Name, 256) {
				item.Name = row.Name
				item.Sources["name"] = FieldSource{Source: "catalog"}
			}
			item.ContextLimit = positive(row.Limit.Input)
			if item.ContextLimit == nil {
				item.ContextLimit = positive(row.Limit.Context)
			}
			item.OutputLimit = positive(row.Limit.Output)
			item.Capabilities.Tools = row.Tools
			item.Capabilities.Reasoning = row.Reasoning
			if row.Modalities != nil && row.Modalities.Input != nil {
				vision := false
				for _, s := range row.Modalities.Input {
					vision = vision || s == "image"
				}
				item.Capabilities.Vision = &vision
			}
			for field, known := range map[string]bool{"context_limit": item.ContextLimit != nil, "output_limit": item.OutputLimit != nil, "tools": row.Tools != nil, "reasoning": row.Reasoning != nil, "vision": item.Capabilities.Vision != nil} {
				if known {
					item.Sources[field] = FieldSource{Source: "catalog"}
				}
			}
			p := ListPrice{Currency: "USD", PerTokens: 1000000, Input: price(row.Cost.Input), Output: price(row.Cost.Output), CacheRead: price(row.Cost.CacheRead), CacheWrite: price(row.Cost.CacheWrite)}
			if p.Input != nil || p.Output != nil || p.CacheRead != nil || p.CacheWrite != nil {
				item.ListPrice = &p
				item.Sources["list_price"] = FieldSource{Source: "catalog"}
			}
			reference := metadataRow{
				item:            item,
				provider:        referenceProvider,
				contextWindow:   positive(row.Limit.Context),
				maxInputTokens:  positive(row.Limit.Input),
				maxOutputTokens: positive(row.Limit.Output),
			}
			if row.Modalities != nil {
				if row.Modalities.Input != nil {
					reference.inputModalities = modalityList(row.Modalities.Input)
				}
				if row.Modalities.Output != nil {
					reference.outputModalities = modalityList(row.Modalities.Output)
				}
			}
			if endpointErr == nil {
				k := identity + "\x00" + key
				m.index[k] = append(m.index[k], reference)
				if alias, ok := catalogEndpointAliases[referenceProvider]; ok && identity == alias.catalogAPI && alias.baseURL != identity {
					m.index[alias.baseURL+"\x00"+key] = append(m.index[alias.baseURL+"\x00"+key], reference)
				}
			}
			if referenceProvider != "" {
				m.providerRows[referenceProvider] = append(m.providerRows[referenceProvider], reference)
				rowCount++
			}
		}
		if endpointErr == nil && rowCount > 0 && referenceProviderID.MatchString(referenceProvider) {
			if m.endpointProviders[identity] == nil {
				m.endpointProviders[identity] = make(map[string]struct{})
			}
			m.endpointProviders[identity][referenceProvider] = struct{}{}
			if alias, ok := catalogEndpointAliases[referenceProvider]; ok && identity == alias.catalogAPI {
				m.aliasEndpoints[alias.baseURL] = referenceProvider
			}
		}
	}
	for provider := range m.providerRows {
		rows := m.providerRows[provider]
		sort.Slice(rows, func(i, j int) bool { return rows[i].item.UpstreamID < rows[j].item.UpstreamID })
		m.providerRows[provider] = rows
	}
	m.buildNormalizedIndex()
	m.buildOfficialIndex()
	return m, nil
}

// buildNormalizedIndex maps every provider row to its normalized model id once.
// providerRows is sorted and never mutated after ParseMetadata, so the stored
// row pointers stay valid for the lifetime of this immutable snapshot.
func (m *Metadata) buildNormalizedIndex() {
	for provider, rows := range m.providerRows {
		for i := range rows {
			key := NormalizeModelID(rows[i].item.UpstreamID)
			if key == "" {
				continue
			}
			m.normalized[key] = append(m.normalized[key], normalizedRef{provider: provider, row: &rows[i]})
		}
	}
}

// buildOfficialIndex keeps the exact configured-template/model relation even
// when the provider api is missing or unusable. It never infers a counterpart
// from a base URL, suffix or alias.
func (m *Metadata) buildOfficialIndex() {
	m.official = make(map[string][]*metadataRow)
	for provider, rows := range m.providerRows {
		for i := range rows {
			row := &rows[i]
			k := officialKey(provider, row.item.UpstreamID)
			m.official[k] = append(m.official[k], row)
		}
	}
}

// ProviderChoices returns sorted, bounded, selectable provider identities.
// Providers whose key cannot pass the catalog_provider query contract are not
// exposed as a choice. The count and actual encoding/json byte budget keep the
// field compact on every page; an oversized choice is omitted only from the
// presentation, never from the exact metadata lookup.
func (m Metadata) ProviderChoices() []ProviderChoice {
	choices := make([]ProviderChoice, 0, len(m.providerNames))
	for provider, name := range m.providerNames {
		if !referenceProviderID.MatchString(provider) {
			continue
		}
		choices = append(choices, ProviderChoice{ID: provider, Name: name})
	}
	sort.Slice(choices, func(i, j int) bool { return choices[i].ID < choices[j].ID })
	if len(choices) > MetadataMaxProviders {
		choices = choices[:MetadataMaxProviders]
	}
	kept := make([]ProviderChoice, 0, len(choices))
	size := 2 // the enclosing []
	for _, choice := range choices {
		b, _ := json.Marshal(choice)
		next := size + len(b)
		if len(kept) > 0 {
			next++
		}
		if next > MetadataMaxChoiceBytes {
			continue
		}
		kept = append(kept, choice)
		size = next
	}
	return kept
}

func (m Metadata) knownProvider(provider string) bool {
	if !referenceProviderID.MatchString(provider) {
		return false
	}
	_, ok := m.providerNames[provider]
	return ok
}

// matchProviderEndpoint resolves one exact canonical provider api, never an
// account alias, display name or template ID. A direct provider api always
// participates; the validated alias table adds its exact runtime spelling.
// More than one distinct provider for the endpoint is ambiguous and yields no
// match.
func (m Metadata) matchProviderEndpoint(base string) (string, bool) {
	canonical, err := configured.CanonicalModelBaseURL(base)
	if err != nil {
		return "", false
	}
	candidates := make(map[string]struct{}, len(m.endpointProviders[canonical])+1)
	for provider := range m.endpointProviders[canonical] {
		candidates[provider] = struct{}{}
	}
	if provider, ok := m.aliasEndpoints[canonical]; ok {
		candidates[provider] = struct{}{}
	}
	if len(candidates) != 1 {
		return "", false
	}
	for provider := range candidates {
		return provider, true
	}
	return "", false
}

func officialKey(provider, id string) string { return provider + "\x00" + id }

func matchOfficialReference(provider, id string, m Metadata) *metadataRow {
	if provider == "" || id == "" {
		return nil
	}
	rows := m.official[officialKey(provider, id)]
	if len(rows) != 1 {
		return nil
	}
	return rows[0]
}

func MatchMetadata(identity, id string, m Metadata) MatchResult {
	canonical, e := configured.CanonicalModelBaseURL(identity)
	if e != nil {
		return MatchResult{}
	}
	rows := m.index[canonical+"\x00"+id]
	if len(rows) > 1 {
		return MatchResult{Ambiguous: true}
	}
	if len(rows) == 1 {
		v := rows[0].item
		return MatchResult{Item: &v}
	}
	return MatchResult{}
}

// modalityKey normalizes a modality list only for equality; the exact provider
// values remain in CatalogItemDetails.
func modalityKey(values []string) string {
	seen := make(map[string]struct{}, len(values))
	names := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.ToLower(strings.TrimSpace(value))
		if value == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		names = append(names, value)
	}
	slices.Sort(names)
	return strings.Join(names, "\x00")
}
