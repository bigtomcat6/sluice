// Package modelcatalog owns explicit, bounded model discovery. Its declarations
// are suggestions, never evidence of permission or successful model execution.
package modelcatalog

import "errors"

const ProviderMaxBytes = 2 << 20
const MetadataMaxBytes = 16 << 20
const ProviderMaxModels = 2000

// MetadataMaxModels is a hard parse bound, not a presentation cap. The public
// models.dev api.json captured on 2026-11-25 held 10,194 model rows across 326
// providers; the previous 10,000 bound rejected that real document outright.
const MetadataMaxModels = 20000

// MetadataMaxProviders bounds the compact provider-choice list carried on
// every page. MetadataMaxProviderEntries is the separate hard parse bound;
// rows beyond the choice bound stay usable by an exact catalog_provider
// request but are not silently offered as choices. MetadataMaxChoiceBytes
// bounds the choices' actual encoding/json wire bytes, because HTML-escaped
// names can be several times their raw length; it fits the 512-entry count
// bound with maximum raw names while reserving the page budget for rows.
const MetadataMaxProviders = 512
const MetadataMaxProviderEntries = 4096
const MetadataMaxChoiceBytes = 96 << 10

// DetailsSourceProvider is the only source of CatalogItemDetails values: the
// selected account's provider model-list row for that exact upstream ID.
const DetailsSourceProvider = "provider"

// ComparisonReferenceModelsDev labels the public catalog baseline. It is never
// evidence of vendor authorization or of the account's own capability.
const ComparisonReferenceModelsDev = "models.dev"

const (
	ListSourceProvider         = "provider"
	ListSourceModelsDev        = "models.dev"
	ListSourceOpenDesignPlugin = "opendesign-plugin"
)

// ProviderChoice is one compact loaded models.dev provider identity. It never
// carries a model payload.
type ProviderChoice struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

const (
	ComparisonDifferent = "different"
	ComparisonSame      = "same"
	ComparisonUnknown   = "unknown"
)

var ErrInvalid = errors.New("catalog_invalid_response")
var ErrUnavailable = errors.New("catalog_unavailable")
var ErrThrottled = errors.New("catalog_throttled")
var ErrCursor = errors.New("catalog_cursor_expired")
var ErrSelection = errors.New("catalog_selection_invalid")

// DetailError wraps a sentinel catalog failure with a sanitized display reason.
// Detail text is built only from fixed failure classes, HTTP status codes and
// the configured base URL — never from upstream response bodies, which can
// carry attacker-controlled text.
type DetailError struct {
	Err    error
	Detail string
}

func (e *DetailError) Error() string { return e.Detail }
func (e *DetailError) Unwrap() error { return e.Err }

type FieldSource struct {
	Status    string `json:"status"`
	Source    string `json:"source"`
	FetchedAt string `json:"fetched_at"`
}
type DeclaredCapabilities struct {
	Tools     *bool `json:"tools"`
	Vision    *bool `json:"vision"`
	Reasoning *bool `json:"reasoning"`
}
type ListPrice struct {
	Currency   string  `json:"currency"`
	PerTokens  int     `json:"per_tokens"`
	Input      *string `json:"input"`
	Output     *string `json:"output"`
	CacheRead  *string `json:"cache_read"`
	CacheWrite *string `json:"cache_write"`
}

// DatedListPrice is one captured catalog snapshot's price for an exact provider
// endpoint and upstream model. CapturedAtMS is when this checkout captured the
// metadata, never a vendor-claimed effective date. Price is nil when the
// snapshot still matched the endpoint but no longer listed that upstream.
type DatedListPrice struct {
	CapturedAtMS int64      `json:"captured_at_ms"`
	Price        *ListPrice `json:"price"`
}
type CatalogItem struct {
	UpstreamID      string                 `json:"upstream_id"`
	SuggestedID     string                 `json:"suggested_id"`
	Importable      bool                   `json:"importable"`
	Conflict        bool                   `json:"conflict"`
	Ambiguous       bool                   `json:"ambiguous"`
	Name            *string                `json:"name"`
	ContextLimit    *int64                 `json:"context_limit"`
	OutputLimit     *int64                 `json:"output_limit"`
	Capabilities    DeclaredCapabilities   `json:"declared_capabilities"`
	Sources         map[string]FieldSource `json:"source_metadata"`
	ListPrice       *ListPrice             `json:"list_price"`
	Details         *CatalogItemDetails    `json:"details,omitempty"`
	CatalogMatch    *string                `json:"catalog_match"`
	OutputDefaulted bool                   `json:"output_defaulted,omitempty"`
}

// CatalogItemDetails is the provider model-list row itself. It is deliberately
// separate from the canonical CatalogItem fields above, which public catalog
// metadata may enrich: these values are never copied from another model row or
// from the public catalog. Absent details means the provider supplied none of
// the whitelisted fields; inside details null means that field was not supplied,
// while explicit false, zero and [] remain real declarations.
type CatalogItemDetails struct {
	Source           string                `json:"source"`
	ContextWindow    *int64                `json:"context_window"`
	MaxInputTokens   *int64                `json:"max_input_tokens"`
	MaxOutputTokens  *int64                `json:"max_output_tokens"`
	InputModalities  *[]string             `json:"input_modalities"`
	OutputModalities *[]string             `json:"output_modalities"`
	Tools            *bool                 `json:"tools"`
	Vision           *bool                 `json:"vision"`
	Reasoning        *bool                 `json:"reasoning"`
	Comparison       CatalogItemComparison `json:"comparison"`
}

// CatalogItemComparison is only allowed between the provider row and an exact
// models.dev provider/model pair named by the configured official template ID.
// There is no suffix stripping, fuzzy matching or canonical-row fallback.
type CatalogItemComparison struct {
	Status           string   `json:"status"`
	OfficialProvider *string  `json:"official_provider"`
	OfficialID       *string  `json:"official_id"`
	DifferingFields  []string `json:"differing_fields"`
	ReferenceSource  string   `json:"reference_source"`
}

// metadataRow retains the exact public-catalog values needed by the comparison.
// The canonical fields still drive the existing enrichment unchanged.
type metadataRow struct {
	item             CatalogItem
	provider         string
	contextWindow    *int64
	maxInputTokens   *int64
	maxOutputTokens  *int64
	inputModalities  *[]string
	outputModalities *[]string
}

type Metadata struct {
	// index is the optional canonical-endpoint index used for enrichment. A
	// provider without a usable api is deliberately absent.
	index map[string][]metadataRow
	// providerRows keeps every valid exact provider/model row, including rows
	// whose provider api is missing or unusable.
	providerRows  map[string][]metadataRow
	providerNames map[string]string
	// endpointProviders maps one canonical provider api to its exact providers.
	endpointProviders map[string]map[string]struct{}
	// aliasEndpoints maps one exact configured runtime endpoint to the exact
	// models.dev provider it is an alias of. It is populated only from the
	// validated catalogEndpointAliases table.
	aliasEndpoints map[string]string
	// normalized indexes every provider row by NormalizeModelID once per
	// immutable parsed catalog, so cross-provider lookups never rescan or
	// normalize under a service lock.
	normalized map[string][]normalizedRef
	official   map[string][]*metadataRow
}

// normalizedRef points at one immutable provider-row entry in providerRows.
type normalizedRef struct {
	provider string
	row      *metadataRow
}
type MatchResult struct {
	Item      *CatalogItem
	Ambiguous bool
}
