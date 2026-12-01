package modelcatalog

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

func detailValue[T any](v T) *T { return &v }

func detailComparisonFor(t *testing.T, providerRow, official, metadataJSON string) (CatalogItem, CatalogItemDetails) {
	t.Helper()
	items, err := ParseProvider(strings.NewReader(`{"data":[` + providerRow + `]}`))
	if err != nil {
		t.Fatalf("ParseProvider: %v", err)
	}
	if len(items) != 1 || items[0].Details == nil {
		t.Fatalf("provider details missing: %+v", items)
	}
	m, err := ParseMetadata(strings.NewReader(metadataJSON))
	if err != nil {
		t.Fatalf("ParseMetadata: %v", err)
	}
	items[0].Details.Comparison = compareCatalogDetails(items[0].Details, matchOfficialReference(official, items[0].UpstreamID, m))
	return items[0], *items[0].Details
}

// Explicit false, numeric zero and an empty array are provider declarations;
// absent and explicit null stay unknown. A malformed optional field never
// invalidates the whole list.
func TestProviderDetailsPreserveExplicitValuesAndWhitelistedAliases(t *testing.T) {
	items, err := ParseProvider(strings.NewReader(`{"data":[
		{"id":"explicit","context_window":0,"max_input_tokens":0,"max_output_tokens":0,"input_modalities":[],"output_modalities":[],"tools":false,"vision":false,"reasoning":false},
		{"id":"aliases","context_length":128000,"max_completion_tokens":8192,"architecture":{"input_modalities":["text","image"],"output_modalities":["text"]},"capabilities":{"function_calling":true,"vision":true,"reasoning":false}},
		{"id":"nested","limit":{"context":64000,"input":32000,"output":16000},"modalities":{"input":["text"],"output":["text","image"]}},
		{"id":"unknown"},
		{"id":"invalid","context_window":"128000","max_input_tokens":-1,"input_modalities":["text",7],"tools":{"on":true}}
	]}`))
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]CatalogItem{}
	for _, item := range items {
		byID[item.UpstreamID] = item
	}

	explicit := byID["explicit"].Details
	if explicit == nil || explicit.Source != DetailsSourceProvider ||
		explicit.ContextWindow == nil || *explicit.ContextWindow != 0 ||
		explicit.MaxInputTokens == nil || *explicit.MaxInputTokens != 0 ||
		explicit.MaxOutputTokens == nil || *explicit.MaxOutputTokens != 0 ||
		explicit.InputModalities == nil || *explicit.InputModalities == nil || len(*explicit.InputModalities) != 0 ||
		explicit.OutputModalities == nil || *explicit.OutputModalities == nil || len(*explicit.OutputModalities) != 0 ||
		explicit.Tools == nil || *explicit.Tools ||
		explicit.Vision == nil || *explicit.Vision ||
		explicit.Reasoning == nil || *explicit.Reasoning {
		t.Fatalf("explicit values lost: %+v", explicit)
	}
	if source, ok := byID["explicit"].Sources["details"]; !ok || source.Source != "provider" {
		t.Fatalf("details source missing: %+v", byID["explicit"].Sources)
	}

	aliases := byID["aliases"].Details
	if aliases == nil || aliases.ContextWindow == nil || *aliases.ContextWindow != 128000 ||
		aliases.MaxInputTokens != nil || aliases.MaxOutputTokens == nil || *aliases.MaxOutputTokens != 8192 ||
		aliases.InputModalities == nil || !slices.Equal(*aliases.InputModalities, []string{"text", "image"}) ||
		aliases.OutputModalities == nil || !slices.Equal(*aliases.OutputModalities, []string{"text"}) ||
		aliases.Tools == nil || !*aliases.Tools || aliases.Vision == nil || !*aliases.Vision ||
		aliases.Reasoning == nil || *aliases.Reasoning {
		t.Fatalf("aliases lost: %+v", aliases)
	}
	// Detail values are not the canonical catalog projection; that stays untouched.
	if byID["aliases"].ContextLimit != nil || byID["aliases"].OutputLimit != nil {
		t.Fatal("provider details leaked into canonical limits")
	}

	nested := byID["nested"].Details
	if nested == nil || nested.ContextWindow == nil || *nested.ContextWindow != 64000 ||
		nested.MaxInputTokens == nil || *nested.MaxInputTokens != 32000 ||
		nested.MaxOutputTokens == nil || *nested.MaxOutputTokens != 16000 ||
		nested.InputModalities == nil || !slices.Equal(*nested.InputModalities, []string{"text"}) ||
		nested.OutputModalities == nil || !slices.Equal(*nested.OutputModalities, []string{"text", "image"}) ||
		nested.Vision != nil {
		t.Fatalf("nested values lost: %+v", nested)
	}

	if byID["unknown"].Details != nil {
		t.Fatal("absent details invented")
	}
	if _, ok := byID["unknown"].Sources["details"]; ok {
		t.Fatal("absent details has a source")
	}
	if byID["invalid"].Details != nil {
		t.Fatalf("malformed details invented values: %+v", byID["invalid"].Details)
	}
}

// A variant or :free row never inherits another row's provider declaration.
func TestProviderDetailsVariantsDoNotInheritCanonicalValues(t *testing.T) {
	items, err := ParseProvider(strings.NewReader(`{"data":[
		{"id":"model","context_window":128000,"tools":true},
		{"id":"model:free"},
		{"id":"model:mini","max_output_tokens":0}
	]}`))
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]CatalogItem{}
	for _, item := range items {
		byID[item.UpstreamID] = item
	}
	if byID["model"].Details == nil || byID["model"].Details.ContextWindow == nil {
		t.Fatal("canonical details missing")
	}
	if byID["model:free"].Details != nil {
		t.Fatalf("variant inherited canonical details: %+v", byID["model:free"].Details)
	}
	mini := byID["model:mini"].Details
	if mini == nil || mini.MaxOutputTokens == nil || *mini.MaxOutputTokens != 0 || mini.ContextWindow != nil || mini.Tools != nil {
		t.Fatalf("variant values fabricated: %+v", mini)
	}
}

func TestCatalogDetailsStayProviderOnlyWhenMetadataEnrichesTopLevel(t *testing.T) {
	now := time.Unix(100, 0)
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.String() {
		case "https://p.invalid/v1/models":
			return reply(`{"data":[{"id":"m","name":"Provider Name","context_window":128,"max_input_tokens":96,"max_output_tokens":16,"input_modalities":["text"],"output_modalities":["text"],"tools":false,"vision":false,"reasoning":true}]}`), nil
		case MetadataURL:
			return reply(`{"reference":{"api":"https://p.invalid/v1","models":{"m":{"id":"m","name":"Catalog Name","tool_call":true,"reasoning":false,"modalities":{"input":["text"],"output":["text"]},"limit":{"context":999,"input":900,"output":111}}}}}`), nil
		}
		t.Fatalf("unexpected request %s", r.URL)
		return nil, nil
	})
	s := NewService(Dependencies{Now: func() time.Time { return now }, Transport: transport})
	if _, err := s.RefreshProvider(context.Background(), ProviderInput{Identity: "acct", BaseURL: "https://p.invalid/v1", Credential: "synthetic", OfficialProvider: "reference"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RefreshMetadata(context.Background()); err != nil {
		t.Fatal(err)
	}
	page, err := s.Read("acct", PageQuery{})
	if err != nil || len(page.Items) != 1 {
		t.Fatalf("page=%+v err=%v", page, err)
	}
	item := page.Items[0]
	// Existing enrichment still overwrites the canonical projection.
	if item.ContextLimit == nil || *item.ContextLimit != 900 || item.Capabilities.Tools == nil || !*item.Capabilities.Tools {
		t.Fatalf("existing metadata projection changed: %+v", item)
	}
	details := item.Details
	if details == nil || details.ContextWindow == nil || *details.ContextWindow != 128 ||
		details.MaxInputTokens == nil || *details.MaxInputTokens != 96 ||
		details.MaxOutputTokens == nil || *details.MaxOutputTokens != 16 ||
		details.Tools == nil || *details.Tools ||
		details.Vision == nil || *details.Vision ||
		details.Reasoning == nil || !*details.Reasoning {
		t.Fatalf("metadata overwrote provider details: %+v", details)
	}
	if source := item.Sources["details"]; source.Source != "provider" || source.Status != "fresh" || source.FetchedAt == "" {
		t.Fatalf("details source: %+v", source)
	}
	c := details.Comparison
	if c.Status != ComparisonDifferent || c.OfficialProvider == nil || *c.OfficialProvider != "reference" || c.OfficialID == nil || *c.OfficialID != "m" || c.ReferenceSource != ComparisonReferenceModelsDev {
		t.Fatalf("comparison identity/status: %+v", c)
	}
	if !slices.Equal(c.DifferingFields, []string{"context_window", "max_input_tokens", "max_output_tokens", "tools", "reasoning"}) {
		t.Fatalf("differing fields: %v", c.DifferingFields)
	}
}

func TestDetailsComparisonRequiresExactOfficialProviderAndComparableFields(t *testing.T) {
	const api = `"api":"https://catalog.invalid/v1"`
	tests := []struct {
		name         string
		official     string
		providerRow  string
		metadata     string
		status       string
		fields       []string
		wantOfficial bool
	}{
		{
			name:         "exact provider and id",
			official:     "official",
			providerRow:  `{"id":"m","context_window":128,"max_output_tokens":32,"tools":true}`,
			metadata:     `{"official":{` + api + `,"models":{"m":{"id":"m","limit":{"context":128,"output":32},"tool_call":true}}}}`,
			status:       ComparisonSame,
			fields:       []string{},
			wantOfficial: true,
		},
		{
			name:         "known unequal field",
			official:     "official",
			providerRow:  `{"id":"m","context_window":128,"max_output_tokens":32,"tools":true}`,
			metadata:     `{"official":{` + api + `,"models":{"m":{"id":"m","limit":{"context":100,"output":32},"tool_call":true}}}}`,
			status:       ComparisonDifferent,
			fields:       []string{"context_window"},
			wantOfficial: true,
		},
		{
			name:        "no official template",
			official:    "",
			providerRow: `{"id":"m","context_window":128}`,
			metadata:    `{"official":{` + api + `,"models":{"m":{"id":"m","limit":{"context":128}}}}}`,
			status:      ComparisonUnknown,
			fields:      []string{},
		},
		{
			name:        "different official provider",
			official:    "other",
			providerRow: `{"id":"m","context_window":128}`,
			metadata:    `{"official":{` + api + `,"models":{"m":{"id":"m","limit":{"context":128}}}}}`,
			status:      ComparisonUnknown,
			fields:      []string{},
		},
		{
			name:        "variant does not match canonical row",
			official:    "official",
			providerRow: `{"id":"m:free","context_window":128}`,
			metadata:    `{"official":{` + api + `,"models":{"m":{"id":"m","limit":{"context":128}}}}}`,
			status:      ComparisonUnknown,
			fields:      []string{},
		},
		{
			name:         "provider value without reference value",
			official:     "official",
			providerRow:  `{"id":"m","context_window":128,"max_output_tokens":32}`,
			metadata:     `{"official":{` + api + `,"models":{"m":{"id":"m","limit":{"context":128}}}}}`,
			status:       ComparisonUnknown,
			fields:       []string{},
			wantOfficial: true,
		},
		{
			name:         "reference value without provider value",
			official:     "official",
			providerRow:  `{"id":"m","context_window":128}`,
			metadata:     `{"official":{` + api + `,"models":{"m":{"id":"m","limit":{"context":128,"output":32}}}}}`,
			status:       ComparisonUnknown,
			fields:       []string{},
			wantOfficial: true,
		},
		{
			name:         "no comparable capability",
			official:     "official",
			providerRow:  `{"id":"m","tools":false}`,
			metadata:     `{"official":{` + api + `,"models":{"m":{"id":"m","name":"only a name"}}}}`,
			status:       ComparisonUnknown,
			fields:       []string{},
			wantOfficial: true,
		},
		{
			name:        "no baseline row",
			official:    "official",
			providerRow: `{"id":"m","context_window":128}`,
			metadata:    `{"official":{` + api + `,"models":{"other":{"id":"other","limit":{"context":128}}}}}`,
			status:      ComparisonUnknown,
			fields:      []string{},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, details := detailComparisonFor(t, tc.providerRow, tc.official, tc.metadata)
			c := details.Comparison
			if c.Status != tc.status || !slices.Equal(c.DifferingFields, tc.fields) || c.ReferenceSource != ComparisonReferenceModelsDev {
				t.Fatalf("comparison = %+v, want status %s fields %v", c, tc.status, tc.fields)
			}
			if tc.wantOfficial {
				if c.OfficialProvider == nil || *c.OfficialProvider != "official" || c.OfficialID == nil || *c.OfficialID != "m" {
					t.Fatalf("official identity = %+v", c)
				}
			} else if c.OfficialProvider != nil || c.OfficialID != nil {
				t.Fatalf("unknown counterpart has official identity: %+v", c)
			}
		})
	}
}

func TestDetailsComparisonSeparatesContextInputAndOutput(t *testing.T) {
	_, details := detailComparisonFor(t,
		`{"id":"m","context_window":100,"max_input_tokens":80,"max_output_tokens":20}`,
		"official",
		`{"official":{"api":"https://catalog.invalid/v1","models":{"m":{"id":"m","limit":{"context":100,"input":90,"output":20}}}}}`)
	if details.Comparison.Status != ComparisonDifferent || !slices.Equal(details.Comparison.DifferingFields, []string{"max_input_tokens"}) {
		t.Fatalf("comparison = %+v", details.Comparison)
	}
}

func TestDetailsComparisonComparesModalitiesByDirection(t *testing.T) {
	_, details := detailComparisonFor(t,
		`{"id":"m","input_modalities":["text","image"],"output_modalities":["text"]}`,
		"official",
		`{"official":{"api":"https://catalog.invalid/v1","models":{"m":{"id":"m","modalities":{"input":["image","text"],"output":["text","image"]}}}}}`)
	if details.Comparison.Status != ComparisonDifferent || !slices.Equal(details.Comparison.DifferingFields, []string{"output_modalities"}) {
		t.Fatalf("comparison = %+v", details.Comparison)
	}

	_, empty := detailComparisonFor(t,
		`{"id":"m","output_modalities":[]}`,
		"official",
		`{"official":{"api":"https://catalog.invalid/v1","models":{"m":{"id":"m","modalities":{"output":[]}}}}}`)
	if empty.Comparison.Status != ComparisonSame || len(empty.Comparison.DifferingFields) != 0 {
		t.Fatalf("explicit empty modalities did not compare: %+v", empty.Comparison)
	}
}

// The frontend contract requires null for unknown values but [] for an explicit
// empty list, and no details key when the provider supplied nothing.
func TestCatalogDetailsJSONShape(t *testing.T) {
	empty := []string{}
	item := CatalogItem{UpstreamID: "m", Details: &CatalogItemDetails{
		Source:          DetailsSourceProvider,
		ContextWindow:   detailValue[int64](0),
		InputModalities: &empty,
		Tools:           detailValue(false),
		Comparison: CatalogItemComparison{
			Status:          ComparisonUnknown,
			DifferingFields: []string{},
			ReferenceSource: ComparisonReferenceModelsDev,
		},
	}}
	raw, err := json.Marshal(item)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`"source":"provider"`, `"context_window":0`, `"max_input_tokens":null`,
		`"input_modalities":[]`, `"output_modalities":null`, `"tools":false`,
		`"vision":null`, `"official_provider":null`, `"differing_fields":[]`,
		`"reference_source":"models.dev"`,
	} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("details JSON missing %s: %s", want, raw)
		}
	}
	raw, err = json.Marshal(CatalogItem{UpstreamID: "m"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"details"`) {
		t.Fatalf("absent details emitted: %s", raw)
	}
}

func TestProviderDetailsImageInputPrecedenceAndMediaTypes(t *testing.T) {
	cases := []struct {
		name string
		row  string
		want *bool
	}{
		{"explicit vision true wins over empty modalities", `{"id":"m","vision":true,"input_modalities":[]}`, detailValue(true)},
		{"explicit vision false wins over image modalities", `{"id":"m","capabilities":{"vision":false},"input_modalities":["image/jpeg"]}`, detailValue(false)},
		{"media type counts", `{"id":"m","input_modalities":["text","image/jpeg"]}`, detailValue(true)},
		{"bare image counts", `{"id":"m","architecture":{"input_modalities":["IMAGE"]}}`, detailValue(true)},
		{"parameterized media type counts", `{"id":"m","modalities":{"input":["image/png; charset=binary"]}}`, detailValue(true)},
		{"text only is explicit unsupported", `{"id":"m","input_modalities":["text"]}`, detailValue(false)},
		{"empty list is unsupported", `{"id":"m","input_modalities":[]}`, detailValue(false)},
		{"output image does not imply input", `{"id":"m","output_modalities":["text","image"]}`, nil},
		{"nothing supplied is unknown", `{"id":"m","name":"n"}`, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			items, err := ParseProvider(strings.NewReader(`{"data":[` + tc.row + `]}`))
			if err != nil {
				t.Fatal(err)
			}
			if len(items) != 1 {
				t.Fatalf("items = %d", len(items))
			}
			var got *bool
			if items[0].Details != nil {
				got = items[0].Details.ImageInput()
			}
			if tc.want == nil || got == nil {
				if tc.want != nil || got != nil {
					t.Fatalf("image input = %v, want %v", got, tc.want)
				}
				return
			}
			if *got != *tc.want {
				t.Fatalf("image input = %v, want %v", *got, *tc.want)
			}
		})
	}
}
