package modelcatalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

func refValue(v string) *string { return &v }

const referenceMetadata = `{
	"endpoint":{"name":"Endpoint","api":"https://p.invalid/v1","models":{"e":{"id":"e","name":"Endpoint Model","limit":{"context":64},"cost":{"input":"1"},"tool_call":true}}},
	"noapi":{"name":"No API","models":{"n":{"id":"n","name":"No API Model","limit":{"context":32},"cost":{"output":"2"},"reasoning":true}}},
	"templated":{"api":"{{base_url}}/v1","models":{"t":{"id":"t","name":"Templated Model"}}},
	"badtemplate":{"api":"https://shared.invalid/v1","models":{"b":{"id":"b"}}},
	"secondshared":{"api":"https://shared.invalid/v1","models":{"s":{"id":"s"}}},
	"ref":{"name":"Reference","models":{"d":{"id":"d"},"b":{"id":"b"},"a":{"id":"a"},"c":{"id":"c"}}},
	"otherref":{"name":"Other Reference","models":{"z":{"id":"z"}}}
}`

func referenceService(t *testing.T, metadata string) (*Service, time.Time) {
	t.Helper()
	now := time.Unix(100, 0)
	s := NewService(Dependencies{Now: func() time.Time { return now }, Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() == MetadataURL {
			return reply(metadata), nil
		}
		return nil, fmt.Errorf("unexpected reference request %s", r.URL)
	})})
	if _, err := s.RefreshMetadata(context.Background()); err != nil {
		t.Fatal(err)
	}
	return s, now
}

func requireReferencePage(t *testing.T, p Page, source, provider string) {
	t.Helper()
	if p.ListSource == nil || *p.ListSource != source || p.ReferenceProvider == nil || *p.ReferenceProvider != provider {
		t.Fatalf("list source=%v reference=%v, want %s/%s", p.ListSource, p.ReferenceProvider, source, provider)
	}
}

func requireNoReferenceSource(t *testing.T, p Page) {
	t.Helper()
	if p.ListSource != nil || p.ReferenceProvider != nil || p.ReferenceUpdatedAt != nil || p.ReferenceVersion != nil || len(p.Items) != 0 {
		t.Fatalf("invented reference source: %+v", p)
	}
	if p.ReferenceProviders == nil {
		t.Fatal("reference_providers must be an array, not null")
	}
}

func TestReferenceProviderRowsRetainMissingAndUnusableAPI(t *testing.T) {
	s, _ := referenceService(t, referenceMetadata)
	for _, tc := range []struct {
		provider string
		id       string
		name     string
	}{
		{"noapi", "n", "No API Model"},
		{"templated", "t", "Templated Model"},
		{"endpoint", "e", "Endpoint Model"},
	} {
		p, err := s.ReadCatalog(ReadInput{Identity: "acct", BaseURL: "https://unmatched.invalid/v1", Query: PageQuery{CatalogProvider: tc.provider}})
		if err != nil {
			t.Fatalf("%s: %v", tc.provider, err)
		}
		requireReferencePage(t, p, "models.dev", tc.provider)
		if p.Total != 1 || len(p.Items) != 1 || p.Items[0].UpstreamID != tc.id || p.Items[0].Name == nil || *p.Items[0].Name != tc.name {
			t.Fatalf("%s rows: %+v", tc.provider, p.Items)
		}
	}
	if _, err := s.ReadCatalog(ReadInput{Identity: "acct", BaseURL: "https://unmatched.invalid/v1", Query: PageQuery{CatalogProvider: "does-not-exist"}}); !errors.Is(err, ErrSelection) {
		t.Fatalf("unknown selection accepted: %v", err)
	}
	if matchOfficialReference("noapi", "n", s.metadata) == nil || matchOfficialReference("templated", "t", s.metadata) == nil {
		t.Fatal("api-less exact comparison rows were dropped")
	}
}

func TestMetadataMalformedAPITypeRetained(t *testing.T) {
	m, err := ParseMetadata(strings.NewReader(`{"p":{"api":42,"name":7,"models":{"m":{"id":"m"}}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if !m.knownProvider("p") || len(m.providerRows["p"]) != 1 {
		t.Fatalf("malformed api dropped rows: %+v", m.providerNames)
	}
	if _, ok := m.matchProviderEndpoint("https://p.invalid/v1"); ok {
		t.Fatal("malformed api became an endpoint")
	}
}

func TestListPriceHistoryIsExactDatedAndLocal(t *testing.T) {
	s, now := referenceService(t, referenceMetadata)
	history := s.ListPriceHistory("https://P.INVALID/v1/", "e")
	if len(history) != 1 || history[0].Price == nil || history[0].CapturedAtMS != now.UnixMilli() {
		t.Fatalf("history=%+v", history)
	}
	price := *history[0].Price
	if price.Currency != "USD" || price.PerTokens != 1000000 || price.Input == nil || *price.Input != "1" || price.Output != nil {
		t.Fatalf("price=%+v", price)
	}
	if history := s.ListPriceHistory("https://p.invalid/v1", "missing"); len(history) != 1 || history[0].Price != nil {
		t.Fatalf("unknown upstream history=%+v", history)
	}
	if history := s.ListPriceHistory("https://shared.invalid/v1", "b"); len(history) != 0 {
		t.Fatalf("ambiguous canonical base history=%+v", history)
	}
	if history := s.ListPriceHistory("https://unmatched.invalid/v1", "e"); len(history) != 0 {
		t.Fatalf("unmatched canonical base history=%+v", history)
	}
}

func TestOpenCodeGoEndpointAliasIsExactAndVerified(t *testing.T) {
	const openCodeGoMetadata = `{
		"opencode-go":{"name":"OpenCode Go","api":"https://opencode.ai/inference/go/openai/v1","models":{"go-flash":{"id":"go-flash","name":"Go Flash","cost":{"input":"0.5","output":"2","cache_read":"0.1"}}}}
	}`
	s, _ := referenceService(t, openCodeGoMetadata)
	history := s.ListPriceHistory("https://opencode.ai/zen/go/v1", "go-flash")
	if len(history) != 1 || history[0].Price == nil || history[0].Price.Input == nil || *history[0].Price.Input != "0.5" {
		t.Fatalf("go alias history=%+v", history)
	}
	if match := MatchMetadata("https://opencode.ai/zen/go/v1", "go-flash", s.metadata); match.Item == nil || match.Item.ListPrice == nil {
		t.Fatalf("go alias metadata match=%+v", match)
	}
	p, err := s.ReadCatalog(ReadInput{Identity: "acct", BaseURL: "https://opencode.ai/zen/go/v1"})
	if err != nil {
		t.Fatal(err)
	}
	requireReferencePage(t, p, "models.dev", "opencode-go")
	// The catalog's own documented endpoint still resolves directly.
	if history := s.ListPriceHistory("https://opencode.ai/inference/go/openai/v1", "go-flash"); len(history) != 1 || history[0].Price == nil {
		t.Fatalf("catalog endpoint history=%+v", history)
	}
	// Only the exact canonical runtime spelling aliases; no host, path-prefix
	// or scheme approximation participates.
	for _, base := range []string{
		"https://opencode.ai/zen/go/v2",
		"https://opencode.ai/zen/go",
		"http://opencode.ai/zen/go/v1",
		"https://opencode.ai.evil/zen/go/v1",
	} {
		if history := s.ListPriceHistory(base, "go-flash"); len(history) != 0 {
			t.Fatalf("%s was fuzzy-matched: %+v", base, history)
		}
	}

	for _, metadata := range []string{
		// The exact provider id must publish the evidenced public API.
		`{"opencode-go":{"api":"https://elsewhere.invalid/v1","models":{"go-flash":{"id":"go-flash","cost":{"input":"1"}}}}}`,
		// A different provider publishing that API is not this alias.
		`{"go-copy":{"api":"https://opencode.ai/inference/go/openai/v1","models":{"go-flash":{"id":"go-flash","cost":{"input":"1"}}}}}`,
	} {
		other, _ := referenceService(t, metadata)
		if history := other.ListPriceHistory("https://opencode.ai/zen/go/v1", "go-flash"); len(history) != 0 {
			t.Fatalf("alias activated without the exact provider/api pair: %+v", history)
		}
	}
}

// TestListPriceHistoryKnownOfficialNoAPI covers the public catalog shape where
// the OpenAI, Anthropic and Google provider entries omit `api`, so no exact
// endpoint index row exists. Only those exact canonical official bases may use
// the known provider fallback; proxies and approximate hosts must stay unknown.
func TestListPriceHistoryKnownOfficialNoAPI(t *testing.T) {
	const metadata = `{
		"openai":{"name":"OpenAI","models":{"official-chat":{"id":"official-chat","cost":{"input":"1.25","output":"10","cache_read":"0.125"}}}},
		"anthropic":{"name":"Anthropic","models":{"official-claude":{"id":"official-claude","cost":{"input":"3","output":"15","cache_read":"0.3","cache_write":"3.75"}}}},
		"google":{"name":"Google Gemini","models":{"official-gemini":{"id":"official-gemini","cost":{"input":"0.3","output":"2.5"}}}},
		"proxy":{"name":"Proxy","api":"https://proxy.invalid/v1","models":{"proxy-chat":{"id":"proxy-chat","cost":{"input":"9"}}}}
	}`
	s, _ := referenceService(t, metadata)

	for _, tc := range []struct {
		base, upstream, input string
	}{
		{"https://api.openai.com/v1", "official-chat", "1.25"},
		{"https://api.anthropic.com", "official-claude", "3"},
		{"https://generativelanguage.googleapis.com/v1beta", "official-gemini", "0.3"},
		{"https://generativelanguage.googleapis.com/v1beta/openai", "official-gemini", "0.3"},
	} {
		history := s.ListPriceHistory(tc.base, tc.upstream)
		if len(history) != 1 || history[0].Price == nil || history[0].Price.Input == nil || *history[0].Price.Input != tc.input {
			t.Fatalf("%s history=%+v", tc.base, history)
		}
	}

	// A third-party endpoint and every non-exact official spelling stay
	// unknown even when they quote the same upstream id.
	for _, base := range []string{
		"https://proxy.invalid/v1",
		"https://api.openai.com.evil/v1",
		"https://api.openai.com/v2",
		"http://api.openai.com/v1",
		"https://api.anthropic.com/v1",
		"https://generativelanguage.googleapis.com/v1",
	} {
		history := s.ListPriceHistory(base, "official-chat")
		if len(history) > 0 && history[len(history)-1].Price != nil {
			t.Fatalf("%s used an official fallback: %+v", base, history)
		}
	}
}

// TestListPriceHistoryExactEndpointWinsOverOfficialFallback proves the fallback
// is used only when no provider claims the exact canonical endpoint.
func TestListPriceHistoryExactEndpointWinsOverOfficialFallback(t *testing.T) {
	const metadata = `{
		"openai":{"name":"OpenAI","models":{"official-chat":{"id":"official-chat","cost":{"input":"1"}}}},
		"reseller":{"name":"Reseller","api":"https://api.openai.com/v1","models":{"resold-chat":{"id":"resold-chat","cost":{"input":"9"}}}}
	}`
	s, _ := referenceService(t, metadata)
	history := s.ListPriceHistory("https://api.openai.com/v1", "resold-chat")
	if len(history) != 1 || history[0].Price == nil || history[0].Price.Input == nil || *history[0].Price.Input != "9" {
		t.Fatalf("exact endpoint history=%+v", history)
	}
	if history := s.ListPriceHistory("https://api.openai.com/v1", "official-chat"); len(history) != 1 || history[0].Price != nil {
		t.Fatalf("official fallback bypassed exact match: %+v", history)
	}
}

func TestListPriceHistoryKeepsBoundedCapturedSnapshots(t *testing.T) {
	now := time.Unix(1000, 0)
	models := `"m":{"id":"m","cost":{"input":"0.5"}}`
	s := NewService(Dependencies{Now: func() time.Time { return now }, Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != MetadataURL {
			return nil, fmt.Errorf("unexpected request %s", r.URL)
		}
		return reply(`{"p":{"api":"https://p.invalid/v1","models":{` + models + `}}}`), nil
	})})
	refresh := func() {
		t.Helper()
		if _, err := s.RefreshMetadata(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	refresh()
	history := s.ListPriceHistory("https://p.invalid/v1", "m")
	if len(history) != 1 || history[0].CapturedAtMS != now.UnixMilli() || history[0].Price == nil || *history[0].Price.Input != "0.5" {
		t.Fatalf("first history=%+v", history)
	}
	now = now.Add(61 * time.Second)
	models = `"m":{"id":"m","cost":{"input":"0.6"}}`
	refresh()
	history = s.ListPriceHistory("https://p.invalid/v1", "m")
	if len(history) != 2 || history[1].Price == nil || *history[1].Price.Input != "0.6" || history[1].CapturedAtMS != now.UnixMilli() {
		t.Fatalf("dated history=%+v", history)
	}
	// A later capture that stops listing the upstream is a real unknown for
	// later buckets; it is kept as a nil barrier, not dropped so an older price
	// can silently apply again.
	now = now.Add(61 * time.Second)
	models = `"other":{"id":"other"}`
	refresh()
	history = s.ListPriceHistory("https://p.invalid/v1", "m")
	if len(history) != 3 || history[2].Price != nil || history[2].CapturedAtMS != now.UnixMilli() {
		t.Fatalf("removal barrier=%+v", history)
	}
	// The in-memory history is bounded; the oldest capture is discarded first.
	for i := 0; i < maxPriceSnapshots+1; i++ {
		now = now.Add(61 * time.Second)
		refresh()
	}
	history = s.ListPriceHistory("https://p.invalid/v1", "m")
	if len(history) != maxPriceSnapshots || history[0].CapturedAtMS <= time.Unix(1000, 0).UnixMilli() {
		t.Fatalf("bounded history len=%d first=%+v", len(history), history[0])
	}
}

func TestListPriceHistoryBarrierWhenEndpointStopsMatching(t *testing.T) {
	now := time.Unix(1000, 0)
	api := "https://p.invalid/v1"
	s := NewService(Dependencies{Now: func() time.Time { return now }, Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != MetadataURL {
			return nil, fmt.Errorf("unexpected request %s", r.URL)
		}
		return reply(`{"p":{"api":"` + api + `","models":{"m":{"id":"m","cost":{"input":"1"}}}}}`), nil
	})})
	if _, err := s.RefreshMetadata(context.Background()); err != nil {
		t.Fatal(err)
	}
	now = now.Add(61 * time.Second)
	api = "https://moved.invalid/v1"
	if _, err := s.RefreshMetadata(context.Background()); err != nil {
		t.Fatal(err)
	}
	history := s.ListPriceHistory("https://p.invalid/v1", "m")
	if len(history) != 2 || history[0].Price == nil || history[1].Price != nil || history[1].CapturedAtMS != now.UnixMilli() {
		t.Fatalf("endpoint-loss history=%+v", history)
	}
}

func TestReferenceEndpointSelectionRequiresOneExactProvider(t *testing.T) {
	s, _ := referenceService(t, referenceMetadata)
	p, err := s.ReadCatalog(ReadInput{Identity: "acct", BaseURL: "https://p.invalid/v1"})
	if err != nil {
		t.Fatal(err)
	}
	// The configured endpoint selects the one provider naming that exact API
	// alone, without consulting an account alias or display name.
	requireReferencePage(t, p, "models.dev", "endpoint")
	if len(p.Items) != 1 || p.Items[0].UpstreamID != "e" {
		t.Fatalf("items: %+v", p.Items)
	}
	p, err = s.ReadCatalog(ReadInput{Identity: "acct", BaseURL: "https://shared.invalid/v1"})
	if err != nil {
		t.Fatal(err)
	}
	// Two providers claim the endpoint; there is no guessed winner.
	requireNoReferenceSource(t, p)
	if len(p.ReferenceProviders) == 0 {
		t.Fatal("loaded provider choices are hidden")
	}
}

func TestReferenceRowsAreProvenanceOnly(t *testing.T) {
	s, _ := referenceService(t, referenceMetadata)
	p, err := s.ReadCatalog(ReadInput{Identity: "acct", BaseURL: "https://unmatched.invalid/v1", Query: PageQuery{CatalogProvider: "noapi"}})
	if err != nil || len(p.Items) != 1 {
		t.Fatal(p, err)
	}
	item := p.Items[0]
	// A reference row is identity and name only. The provider's own row is
	// metadata, never a limit, price or capability suggestion.
	if item.ContextLimit != nil || item.OutputLimit != nil || item.ListPrice != nil || item.Details != nil ||
		item.Capabilities.Tools != nil || item.Capabilities.Vision != nil || item.Capabilities.Reasoning != nil ||
		item.Conflict || item.Ambiguous || !item.Importable {
		t.Fatalf("reference row borrowed provider values: %+v", item)
	}
	if len(item.Sources) != 2 {
		t.Fatalf("sources: %+v", item.Sources)
	}
	upstream, name := item.Sources["upstream_id"], item.Sources["name"]
	if upstream.Source != "catalog" || upstream.Status != "fresh" || upstream.FetchedAt != s.metadataStamp {
		t.Fatalf("upstream provenance: %+v", upstream)
	}
	if name.Source != "catalog" || name.Status != "fresh" || name.FetchedAt != s.metadataStamp {
		t.Fatalf("name provenance: %+v", name)
	}
	for field := range item.Sources {
		if field != "upstream_id" && field != "name" {
			t.Fatalf("unexpected reference source %q", field)
		}
	}
	if p.UpdatedAt != nil {
		t.Fatal("reference timestamp surfaced as the provider's last success")
	}
	if p.ReferenceUpdatedAt == nil || *p.ReferenceUpdatedAt != s.metadataStamp || p.ReferenceVersion == nil || *p.ReferenceVersion != s.metadataRevision {
		t.Fatalf("reference age/version: %+v", p)
	}
	ids := make([]string, 0, len(p.ReferenceProviders))
	for _, choice := range p.ReferenceProviders {
		ids = append(ids, choice.ID)
		if choice.ID == "" || choice.Name == "" {
			t.Fatalf("provider choice: %+v", choice)
		}
	}
	if !slices.Equal(ids, []string{"badtemplate", "endpoint", "noapi", "otherref", "ref", "secondshared", "templated"}) {
		t.Fatalf("provider choices: %v", ids)
	}
}

func TestOpenDesignPluginReferenceIsExactAndPinned(t *testing.T) {
	s := NewService(Dependencies{})
	p, err := s.ReadCatalog(ReadInput{Identity: "acct", BaseURL: "https://amr-link.open-design.ai/v1"})
	if err != nil {
		t.Fatal(err)
	}
	if p.ListSource == nil || *p.ListSource != "opendesign-plugin" || p.ReferenceProvider != nil || p.ReferenceUpdatedAt != nil || p.ReferenceVersion == nil || *p.ReferenceVersion != OpenDesignPluginVersion {
		t.Fatalf("plugin source: %+v", p)
	}
	want := map[string]string{
		"claude-haiku-5.5":             "Claude Haiku 5.5",
		"deepseek-v4-flash":            "DeepSeek V4 Flash",
		"deepseek-v4-flash-vision-exp": "DeepSeek V4 Flash Vision (exp)",
		"deepseek-v4-pro":              "DeepSeek V4 Pro",
		"deepseek-v4.1-flash":          "DeepSeek V4.1 Flash",
		"deepseek-v4.1-flash-eco":      "DeepSeek V4.1 Flash Eco",
		"glm-5.3-flash":                "GLM 5.3 Flash",
		"glm-5.3-flashx":               "GLM 5.3 FlashX",
		"gpt-6-luna":                   "GPT-6 Luna",
		"kimi-k2.7-code":               "Kimi K2.7 Code",
		"mimo-v2.6-flash":              "MiMo V2.6 Flash",
		"mimo-v2.6-pro":                "MiMo V2.6 Pro",
	}
	if len(p.Items) != len(want) || p.Total != len(want) {
		t.Fatalf("plugin models: %d %+v", len(p.Items), p.Items)
	}
	for _, item := range p.Items {
		name, ok := want[item.UpstreamID]
		if !ok || item.Name == nil || *item.Name != name {
			t.Fatalf("plugin guessed or renamed %q: %+v", item.UpstreamID, item)
		}
		if item.ContextLimit != nil || item.OutputLimit != nil || item.ListPrice != nil || item.Details != nil ||
			item.Capabilities.Tools != nil || item.Capabilities.Vision != nil || item.Capabilities.Reasoning != nil || !item.Importable {
			t.Fatalf("plugin borrowed values: %+v", item)
		}
		src := item.Sources["upstream_id"]
		if src.Source != "catalog" || src.Status != "stale" || src.FetchedAt != OpenDesignPluginPublishedAt {
			t.Fatalf("plugin provenance: %+v", src)
		}
	}
	for _, base := range []string{
		"https://amr-link.open-design.ai/v2",
		"https://amr-link.open-design.ai.evil.invalid/v1",
		"http://amr-link.open-design.ai/v1",
		"https://AMR-LINK.OPEN-DESIGN.AI.evil/v1",
	} {
		p, err := s.ReadCatalog(ReadInput{Identity: "acct", BaseURL: base})
		if err != nil {
			t.Fatal(base, err)
		}
		requireNoReferenceSource(t, p)
	}
	// The official spelling with its canonical trailing slash is the same base.
	p, err = s.ReadCatalog(ReadInput{Identity: "acct", BaseURL: "https://amr-link.open-design.ai/v1/"})
	if err != nil || p.ListSource == nil || *p.ListSource != "opendesign-plugin" {
		t.Fatalf("canonical official base: %+v %v", p, err)
	}
}

func TestProviderListWinsAndFailedRefreshDoesNotAdvanceTimestamp(t *testing.T) {
	now := time.Unix(100, 0)
	fail := false
	s := NewService(Dependencies{Now: func() time.Time { return now }, Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.String() {
		case MetadataURL:
			return reply(referenceMetadata), nil
		case "https://p.invalid/v1/models":
			if fail {
				return &http.Response{StatusCode: 500, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(""))}, nil
			}
			return reply(`{"data":[{"id":"live","name":"Live"}]}`), nil
		}
		return nil, fmt.Errorf("unexpected request %s", r.URL)
	})})
	if _, err := s.RefreshMetadata(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RefreshProvider(context.Background(), ProviderInput{Identity: "acct", BaseURL: "https://p.invalid/v1", Credential: "synthetic"}); err != nil {
		t.Fatal(err)
	}
	p, err := s.ReadCatalog(ReadInput{Identity: "acct", BaseURL: "https://p.invalid/v1", Query: PageQuery{CatalogProvider: "noapi"}})
	if err != nil || p.ListSource == nil || *p.ListSource != "provider" || len(p.Items) != 1 || p.Items[0].UpstreamID != "live" {
		t.Fatalf("live list lost: %+v %v", p, err)
	}
	// Explicit reference selection may not replace a usable provider list.
	if p.ReferenceProvider != nil || p.ReferenceUpdatedAt != nil || p.ReferenceVersion != nil {
		t.Fatalf("reference fields on provider source: %+v", p)
	}
	if len(p.ReferenceProviders) == 0 {
		t.Fatal("loaded provider choices hidden while the provider list wins")
	}
	last := p.UpdatedAt
	if last == nil {
		t.Fatal("provider success timestamp missing")
	}
	fail = true
	now = now.Add(30 * time.Second)
	if _, err := s.RefreshProvider(context.Background(), ProviderInput{Identity: "acct", BaseURL: "https://p.invalid/v1", Credential: "synthetic"}); err == nil {
		t.Fatal("failed refresh reported success")
	}
	p, err = s.ReadCatalog(ReadInput{Identity: "acct", BaseURL: "https://p.invalid/v1"})
	if err != nil || p.Status != "stale" || p.ListSource == nil || *p.ListSource != "provider" || len(p.Items) != 1 {
		t.Fatalf("stale provider list lost: %+v %v", p, err)
	}
	if p.UpdatedAt == nil || *p.UpdatedAt != *last {
		t.Fatalf("failed refresh moved the provider timestamp: %v -> %v", last, p.UpdatedAt)
	}
}

func TestEmptyProviderListFallsBackToReference(t *testing.T) {
	now := time.Unix(100, 0)
	empty := false
	s := NewService(Dependencies{Now: func() time.Time { return now }, Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.String() {
		case MetadataURL:
			return reply(referenceMetadata), nil
		case "https://p.invalid/v1/models":
			if empty {
				return reply(`{"data":[]}`), nil
			}
			return reply(`{"data":[{"id":"live"}]}`), nil
		}
		return nil, fmt.Errorf("unexpected request %s", r.URL)
	})})
	if _, err := s.RefreshMetadata(context.Background()); err != nil {
		t.Fatal(err)
	}
	// No provider cache yet: the public reference fills the list.
	p, err := s.ReadCatalog(ReadInput{Identity: "acct", BaseURL: "https://p.invalid/v1"})
	if err != nil {
		t.Fatal(err)
	}
	requireReferencePage(t, p, "models.dev", "endpoint")
	if p.Status != "not_loaded" || p.UpdatedAt != nil || len(p.Items) != 1 {
		t.Fatalf("unloaded fallback: %+v", p)
	}
	// An empty successful provider list is not usable either.
	empty = true
	if _, err := s.RefreshProvider(context.Background(), ProviderInput{Identity: "acct", BaseURL: "https://p.invalid/v1", Credential: "synthetic"}); err != nil {
		t.Fatal(err)
	}
	p, err = s.ReadCatalog(ReadInput{Identity: "acct", BaseURL: "https://p.invalid/v1"})
	if err != nil {
		t.Fatal(err)
	}
	requireReferencePage(t, p, "models.dev", "endpoint")
	if p.Status != "loaded" || p.UpdatedAt == nil || len(p.Items) != 1 {
		t.Fatalf("empty provider fallback: %+v", p)
	}
	last := *p.UpdatedAt
	// The old provider cache lifetime is unchanged; after it expires the old
	// rows remain unavailable and the reference source still fills the page.
	now = now.Add(11 * time.Minute)
	p, err = s.ReadCatalog(ReadInput{Identity: "acct", BaseURL: "https://p.invalid/v1"})
	if err != nil {
		t.Fatal(err)
	}
	if p.Status != "expired" {
		t.Fatalf("stale lifetime extended: %+v", p)
	}
	if p.UpdatedAt == nil || *p.UpdatedAt != last {
		t.Fatalf("expiry changed the provider timestamp: %v", p.UpdatedAt)
	}
	requireReferencePage(t, p, "models.dev", "endpoint")
}

func TestEmptyMetadataReturnsChoicesArrayAndNoSource(t *testing.T) {
	s := NewService(Dependencies{})
	p, err := s.ReadCatalog(ReadInput{Identity: "acct", BaseURL: "https://unmatched.invalid/v1"})
	if err != nil {
		t.Fatal(err)
	}
	requireNoReferenceSource(t, p)
	if p.ReferenceProviders == nil || len(p.ReferenceProviders) != 0 {
		t.Fatalf("empty choices: %+v", p.ReferenceProviders)
	}
	if _, err := s.ReadCatalog(ReadInput{Identity: "acct", BaseURL: "https://unmatched.invalid/v1", Query: PageQuery{CatalogProvider: "anything"}}); !errors.Is(err, ErrSelection) {
		t.Fatalf("selection before a public refresh accepted: %v", err)
	}
}

func TestReferenceCursorBindsSelectionSourceRevisionAndIdentity(t *testing.T) {
	s, _ := referenceService(t, referenceMetadata)
	in := ReadInput{Identity: "acct", BaseURL: "https://unmatched.invalid/v1", Query: PageQuery{Limit: 1, CatalogProvider: "ref"}}
	p, err := s.ReadCatalog(in)
	if err != nil || p.NextCursor == nil || len(p.Items) != 1 || p.Items[0].UpstreamID != "a" {
		t.Fatalf("first reference page: %+v %v", p, err)
	}
	cursor := *p.NextCursor
	for _, changed := range []ReadInput{
		{Identity: "acct-v2", BaseURL: in.BaseURL, Query: in.Query},
		{Identity: in.Identity, BaseURL: in.BaseURL, Query: PageQuery{Limit: 1, CatalogProvider: "otherref"}},
	} {
		changed.Query.Cursor = cursor
		if _, err := s.ReadCatalog(changed); !errors.Is(err, ErrCursor) {
			t.Fatalf("changed scope accepted: %+v err=%v", changed, err)
		}
	}
	// A later public revision invalidates a reference cursor.
	s.metadataRevision = strings.Repeat("f", 64)
	if _, err := s.ReadCatalog(ReadInput{Identity: in.Identity, BaseURL: in.BaseURL, Query: PageQuery{Limit: 1, CatalogProvider: "ref", Cursor: cursor}}); !errors.Is(err, ErrCursor) {
		t.Fatalf("changed reference revision accepted: %v", err)
	}
}

func TestReferenceCursorBindsEffectiveReferenceProvider(t *testing.T) {
	m, err := ParseMetadata(strings.NewReader(`{"one":{"api":"https://multi.invalid/v1","models":{"a":{"id":"a"},"b":{"id":"b"}}},"two":{"models":{"z":{"id":"z"}}}}`))
	if err != nil {
		t.Fatal(err)
	}
	s := NewService(Dependencies{})
	s.metadata = m
	s.metadataStamp = "2026-10-28T00:00:00Z"
	s.metadataRevision = strings.Repeat("a", 64)
	in := ReadInput{Identity: "acct", BaseURL: "https://multi.invalid/v1", Query: PageQuery{Limit: 1}}
	p, err := s.ReadCatalog(in)
	if err != nil || p.NextCursor == nil || p.ReferenceProvider == nil || *p.ReferenceProvider != "one" {
		t.Fatalf("first endpoint page: %+v %v", p, err)
	}
	// Same account, selection, source kind and revision, but a different exact
	// endpoint winner must not continue the old list.
	s.metadata.endpointProviders["https://multi.invalid/v1"] = map[string]struct{}{"two": {}}
	in.Query.Cursor = *p.NextCursor
	if _, err := s.ReadCatalog(in); !errors.Is(err, ErrCursor) {
		t.Fatalf("changed reference provider accepted: %v", err)
	}
}

func TestProviderCursorBindsExplicitSelectionAndSource(t *testing.T) {
	now := time.Unix(100, 0)
	s := NewService(Dependencies{Now: func() time.Time { return now }, Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.String() {
		case MetadataURL:
			return reply(referenceMetadata), nil
		case "https://p.invalid/v1/models":
			return reply(`{"data":[{"id":"one"},{"id":"two"}]}`), nil
		}
		return nil, fmt.Errorf("unexpected request %s", r.URL)
	})})
	if _, err := s.RefreshMetadata(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RefreshProvider(context.Background(), ProviderInput{Identity: "acct", BaseURL: "https://p.invalid/v1", Credential: "synthetic"}); err != nil {
		t.Fatal(err)
	}
	p, err := s.ReadCatalog(ReadInput{Identity: "acct", BaseURL: "https://p.invalid/v1", Query: PageQuery{Limit: 1}})
	if err != nil || p.NextCursor == nil || p.ListSource == nil || *p.ListSource != "provider" {
		t.Fatalf("provider first page: %+v %v", p, err)
	}
	cursor := *p.NextCursor
	if _, err := s.ReadCatalog(ReadInput{Identity: "acct", BaseURL: "https://p.invalid/v1", Query: PageQuery{Limit: 1, Cursor: cursor}}); err != nil {
		t.Fatalf("same provider scope rejected: %v", err)
	}
	// The explicit selection participates in the cursor scope even though the
	// provider list currently wins.
	if _, err := s.ReadCatalog(ReadInput{Identity: "acct", BaseURL: "https://p.invalid/v1", Query: PageQuery{Limit: 1, CatalogProvider: "ref", Cursor: cursor}}); !errors.Is(err, ErrCursor) {
		t.Fatalf("selection change accepted: %v", err)
	}
}

func TestReferenceCursorInvalidAfterProviderSourceTakesOver(t *testing.T) {
	now := time.Unix(100, 0)
	s := NewService(Dependencies{Now: func() time.Time { return now }, Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.String() {
		case MetadataURL:
			return reply(referenceMetadata), nil
		case "https://p.invalid/v1/models":
			return reply(`{"data":[{"id":"live"}]}`), nil
		}
		return nil, fmt.Errorf("unexpected request %s", r.URL)
	})})
	if _, err := s.RefreshMetadata(context.Background()); err != nil {
		t.Fatal(err)
	}
	p, err := s.ReadCatalog(ReadInput{Identity: "acct", BaseURL: "https://p.invalid/v1"})
	if err != nil || p.NextCursor != nil {
		t.Fatal(p, err)
	}
	// Make the reference page paginate, then refresh the provider list.
	if _, err := s.ReadCatalog(ReadInput{Identity: "acct", BaseURL: "https://p.invalid/v1", Query: PageQuery{Limit: 1, CatalogProvider: "ref"}}); err != nil {
		t.Fatal(err)
	}
	p, err = s.ReadCatalog(ReadInput{Identity: "acct", BaseURL: "https://p.invalid/v1", Query: PageQuery{Limit: 1, CatalogProvider: "ref"}})
	if err != nil || p.NextCursor == nil {
		t.Fatalf("reference cursor: %+v %v", p, err)
	}
	cursor := *p.NextCursor
	if _, err := s.RefreshProvider(context.Background(), ProviderInput{Identity: "acct", BaseURL: "https://p.invalid/v1", Credential: "synthetic"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReadCatalog(ReadInput{Identity: "acct", BaseURL: "https://p.invalid/v1", Query: PageQuery{Limit: 1, CatalogProvider: "ref", Cursor: cursor}}); !errors.Is(err, ErrCursor) {
		t.Fatal("reference cursor crossed into the provider source")
	}
}

func TestReferenceChoicesStayWithinWireBudget(t *testing.T) {
	var metadata strings.Builder
	metadata.WriteByte('{')
	for i := 0; i < MetadataMaxProviders; i++ {
		if i > 0 {
			metadata.WriteByte(',')
		}
		id := fmt.Sprintf("p%03d", i)
		fmt.Fprintf(&metadata, `%q:{"name":%q,"models":{"m":{"id":"m"}}}`, id, strings.Repeat("n", 128))
	}
	metadata.WriteByte('}')
	m, err := ParseMetadata(strings.NewReader(metadata.String()))
	if err != nil {
		t.Fatal(err)
	}
	s := NewService(Dependencies{})
	s.metadata = m
	s.metadataStamp = "2026-10-28T00:00:00Z"
	s.metadataRevision = strings.Repeat("a", 64)
	page, err := s.ReadCatalog(ReadInput{Identity: "acct", BaseURL: "https://unmatched.invalid/v1", Query: PageQuery{CatalogProvider: "p000"}})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(page)
	if err != nil || len(raw) > 240<<10 {
		t.Fatalf("reference page bytes=%d err=%v", len(raw), err)
	}
	if len(page.ReferenceProviders) != MetadataMaxProviders {
		t.Fatalf("choices=%d", len(page.ReferenceProviders))
	}
}

func TestReferenceProviderCountBound(t *testing.T) {
	var metadata strings.Builder
	metadata.WriteByte('{')
	for i := 0; i <= MetadataMaxProviderEntries; i++ {
		if i > 0 {
			metadata.WriteByte(',')
		}
		fmt.Fprintf(&metadata, `"p%d":{"models":{"m":{"id":"m"}}}`, i)
	}
	metadata.WriteByte('}')
	if _, err := ParseMetadata(strings.NewReader(metadata.String())); err == nil {
		t.Fatal("provider count bound bypassed")
	}
}

func TestReferenceProviderChoiceNamesAreBoundedSafeText(t *testing.T) {
	m, err := ParseMetadata(strings.NewReader(`{"p":{"name":"` + strings.Repeat("n", 129) + `","models":{"m":{"id":"m"}}},"q":{"models":{"m":{"id":"m"}}},"Upper":{"api":"https://upper.invalid/v1","models":{"m":{"id":"m"}}}}`))
	if err != nil {
		t.Fatal(err)
	}
	// A row whose provider ID cannot be selected through the control/native
	// query contract is retained internally but never offered as a choice.
	if _, ok := m.providerRows["Upper"]; !ok {
		t.Fatal("unusable provider rows were dropped")
	}
	if m.knownProvider("Upper") {
		t.Fatal("unusable provider ID validated")
	}
	if _, ok := m.matchProviderEndpoint("https://upper.invalid/v1"); ok {
		t.Fatal("unusable provider ID selected by endpoint")
	}
	choices := m.ProviderChoices()
	if len(choices) != 2 || choices[0].ID != "p" || choices[0].Name != "p" || choices[1].ID != "q" || choices[1].Name != "q" {
		t.Fatalf("choices: %+v", choices)
	}
}

func pathologicalChoiceName(i int) string {
	switch i % 6 {
	case 0:
		return strings.Repeat("<", 128)
	case 1:
		return strings.Repeat(">", 128)
	case 2:
		return strings.Repeat("&", 128)
	case 3:
		return strings.Repeat("界", 42) + "aa"
	case 4:
		return strings.Repeat("\"", 128)
	default:
		return strings.Repeat(`\`, 128)
	}
}

func choicesMetadata(providers, modelsPer int, name func(int) string) string {
	var b strings.Builder
	b.WriteByte('{')
	for i := 0; i < providers; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		encoded, err := json.Marshal(name(i))
		if err != nil {
			panic(err)
		}
		fmt.Fprintf(&b, `%q:{"name":%s,"models":{`, fmt.Sprintf("p%03d", i), encoded)
		for j := 0; j < modelsPer; j++ {
			if j > 0 {
				b.WriteByte(',')
			}
			fmt.Fprintf(&b, `"m%d":{"id":"m%d"}`, j, j)
		}
		b.WriteString("}}")
	}
	b.WriteByte('}')
	return b.String()
}

func installMetadata(t *testing.T, s *Service, raw string) Metadata {
	t.Helper()
	m, err := ParseMetadata(strings.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	s.metadata = m
	s.metadataStamp = "2026-10-28T00:00:00Z"
	s.metadataRevision = strings.Repeat("a", 64)
	return m
}

func hasChoice(choices []ProviderChoice, id string) bool {
	for _, choice := range choices {
		if choice.ID == id {
			return true
		}
	}
	return false
}

func TestReferenceChoicesBoundActualWireBytes(t *testing.T) {
	const choiceBudget = MetadataMaxChoiceBytes
	s := NewService(Dependencies{})
	m := installMetadata(t, s, choicesMetadata(MetadataMaxProviders, 3, pathologicalChoiceName))
	// Reproduce the finding: the full 512-entry list of valid names, encoded
	// with encoding/json's HTML escaping, cannot fit the page budget.
	unbounded := make([]ProviderChoice, 0, len(m.providerNames))
	for provider, name := range m.providerNames {
		if referenceProviderID.MatchString(provider) {
			unbounded = append(unbounded, ProviderChoice{ID: provider, Name: name})
		}
	}
	unboundedRaw, err := json.Marshal(unbounded)
	if err != nil {
		t.Fatal(err)
	}
	if len(unboundedRaw) <= 240<<10 {
		t.Fatalf("fixture no longer exceeds the page budget: %d", len(unboundedRaw))
	}
	p, err := s.ReadCatalog(ReadInput{Identity: "acct", BaseURL: "https://unmatched.invalid/v1"})
	if err != nil {
		t.Fatal(err)
	}
	if p.ReferenceProviders == nil || len(p.ReferenceProviders) == 0 || len(p.ReferenceProviders) >= MetadataMaxProviders {
		t.Fatalf("choices should be trimmed but non-empty: %d", len(p.ReferenceProviders))
	}
	choicesRaw, err := json.Marshal(p.ReferenceProviders)
	if err != nil {
		t.Fatal(err)
	}
	pageRaw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(choicesRaw) > choiceBudget || len(pageRaw) > 240<<10 {
		t.Fatalf("wire bytes choices=%d page=%d", len(choicesRaw), len(pageRaw))
	}
	t.Logf("unbounded choices=%d bytes=%d; bounded choices=%d bytes=%d page=%d", len(unbounded), len(unboundedRaw), len(p.ReferenceProviders), len(choicesRaw), len(pageRaw))
	for _, choice := range p.ReferenceProviders {
		if choice.ID == "" || choice.Name == "" {
			t.Fatalf("empty choice: %+v", choice)
		}
	}
	// The byte trim is presentation only: every valid provider identity must
	// remain available to an exact catalog_provider lookup.
	for i := 0; i < MetadataMaxProviders; i++ {
		if id := fmt.Sprintf("p%03d", i); !m.knownProvider(id) {
			t.Fatalf("provider %s lost its exact lookup", id)
		}
	}
	if hasChoice(p.ReferenceProviders, "p511") {
		t.Fatal("oversized tail choice unexpectedly offered")
	}
	first, err := s.ReadCatalog(ReadInput{Identity: "acct", BaseURL: "https://unmatched.invalid/v1", Query: PageQuery{Limit: 1, CatalogProvider: "p511"}})
	if err != nil || first.ReferenceProvider == nil || *first.ReferenceProvider != "p511" || len(first.Items) != 1 || first.Items[0].UpstreamID != "m0" || first.NextCursor == nil {
		t.Fatalf("explicit omitted provider: %+v %v", first, err)
	}
	second, err := s.ReadCatalog(ReadInput{Identity: "acct", BaseURL: "https://unmatched.invalid/v1", Query: PageQuery{Limit: 1, CatalogProvider: "p511", Cursor: *first.NextCursor}})
	if err != nil || len(second.Items) != 1 || second.Items[0].UpstreamID != "m1" {
		t.Fatalf("reference pagination: %+v %v", second, err)
	}
}

func TestReferenceNormalProviderChoicesRemainAvailable(t *testing.T) {
	const choiceBudget = MetadataMaxChoiceBytes
	m := installMetadata(t, NewService(Dependencies{}), choicesMetadata(324, 0, func(i int) string { return fmt.Sprintf("Provider %03d", i) }))
	choices := m.ProviderChoices()
	if len(choices) != 324 {
		t.Fatalf("normal choices=%d", len(choices))
	}
	raw, err := json.Marshal(choices)
	if err != nil || len(raw) > choiceBudget {
		t.Fatalf("normal choices bytes=%d err=%v", len(raw), err)
	}
	t.Logf("normal choices=%d bytes=%d", len(choices), len(raw))
}

func TestReferenceLargeModelRowsStayPaginableWithChoices(t *testing.T) {
	// Pathological choices plus one provider with many maximum-length model
	// IDs: model rows must still be trimmed and remain paginable while the
	// bounded choices are carried on every page.
	var metadata strings.Builder
	metadata.WriteString(choicesMetadata(MetadataMaxProviders, 0, pathologicalChoiceName))
	raw := metadata.String()
	raw = raw[:len(raw)-1] + `,"big":{"models":{`
	for i := 0; i < 20; i++ {
		if i > 0 {
			raw += ","
		}
		id := strings.Repeat("<", 4092) + fmt.Sprintf("%04d", i)
		encodedID, err := json.Marshal(id)
		if err != nil {
			t.Fatal(err)
		}
		raw += string(encodedID) + `:{"id":` + string(encodedID) + `}`
	}
	raw += "}}}"
	s := NewService(Dependencies{})
	installMetadata(t, s, raw)
	p, err := s.ReadCatalog(ReadInput{Identity: "acct", BaseURL: "https://unmatched.invalid/v1", Query: PageQuery{Limit: 100, CatalogProvider: "big"}})
	if err != nil {
		t.Fatal(err)
	}
	if p.Total != 20 || len(p.Items) == 0 || len(p.Items) >= 20 || p.NextCursor == nil {
		t.Fatalf("large rows page: total=%d items=%d cursor=%v", p.Total, len(p.Items), p.NextCursor)
	}
	body, err := json.Marshal(p)
	if err != nil || len(body) > 240<<10 {
		t.Fatalf("large rows page bytes=%d err=%v", len(body), err)
	}
	choices, err := json.Marshal(p.ReferenceProviders)
	if err != nil || len(choices) > MetadataMaxChoiceBytes {
		t.Fatalf("large rows page choices bytes=%d err=%v", len(choices), err)
	}
	next, err := s.ReadCatalog(ReadInput{Identity: "acct", BaseURL: "https://unmatched.invalid/v1", Query: PageQuery{Limit: 100, CatalogProvider: "big", Cursor: *p.NextCursor}})
	if err != nil || len(next.Items) == 0 || next.Total != 20 {
		t.Fatalf("large rows next page: %+v %v", next, err)
	}
}

func TestReferenceProviderListPageWithBoundChoices(t *testing.T) {
	const choiceBudget = MetadataMaxChoiceBytes
	now := time.Unix(100, 0)
	s := NewService(Dependencies{Now: func() time.Time { return now }, Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() == "https://p.invalid/v1/models" {
			return reply(`{"data":[{"id":"m0"},{"id":"m1"},{"id":"m2"}]}`), nil
		}
		return nil, fmt.Errorf("unexpected request %s", r.URL)
	})})
	installMetadata(t, s, choicesMetadata(MetadataMaxProviders, 0, pathologicalChoiceName))
	if _, err := s.RefreshProvider(context.Background(), ProviderInput{Identity: "acct", BaseURL: "https://p.invalid/v1", Credential: "synthetic"}); err != nil {
		t.Fatal(err)
	}
	p, err := s.ReadCatalog(ReadInput{Identity: "acct", BaseURL: "https://p.invalid/v1", Query: PageQuery{Limit: 1}})
	if err != nil || p.ListSource == nil || *p.ListSource != ListSourceProvider || len(p.Items) != 1 || p.Items[0].UpstreamID != "m0" || p.NextCursor == nil {
		t.Fatalf("provider first page: %+v %v", p, err)
	}
	raw, err := json.Marshal(p)
	if err != nil || len(raw) > 240<<10 {
		t.Fatalf("provider page bytes=%d err=%v", len(raw), err)
	}
	choicesRaw, err := json.Marshal(p.ReferenceProviders)
	if err != nil || len(choicesRaw) > choiceBudget {
		t.Fatalf("provider page choices bytes=%d err=%v", len(choicesRaw), err)
	}
	next, err := s.ReadCatalog(ReadInput{Identity: "acct", BaseURL: "https://p.invalid/v1", Query: PageQuery{Limit: 1, Cursor: *p.NextCursor}})
	if err != nil || len(next.Items) != 1 || next.Items[0].UpstreamID != "m1" {
		t.Fatalf("provider pagination: %+v %v", next, err)
	}
}
