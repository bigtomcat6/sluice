package modelcatalog

import (
	"strings"
	"testing"
)

func TestNormalizeModelID(t *testing.T) {
	for _, tc := range []struct {
		in, want string
	}{
		{"openai/gpt-5", "gpt-5"},
		{"GPT-5", "gpt-5"},
		{"claude-sonnet-4-5-20250929", "claude-sonnet-4-5"},
		{"claude-sonnet-4-5-2025-09-29", "claude-sonnet-4-5"},
		{"deepseek-v3.2 (WB)", "deepseek-v3.2"},
		{"m-20250929 (WB)", "m"},
		{"【x】 m-20250929 【y】", "m"},
		{"[渠道] gpt-5", "gpt-5"},
		{"（测试） gpt-5 （beta）", "gpt-5"},
		{"【tag】 qwen3-coder 【extra】", "qwen3-coder"},
		{"gpt-5-mini", "gpt-5-mini"},
		{"qwen3-coder-plus", "qwen3-coder-plus"},
		{"  OpenAI/GPT-5  ", "gpt-5"},
		{"provider/sub/gpt-5", "gpt-5"},
		{"gpt\t 5", "gpt\t 5"},
		{"a  b", "a  b"},
		{"gpt-5 [beta]", "gpt-5"},
		{"", ""},
	} {
		got := NormalizeModelID(tc.in)
		if got != tc.want {
			t.Errorf("NormalizeModelID(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestNormalizeModelIDDistinguishesVariants(t *testing.T) {
	// Date snapshots ARE stripped, so claude-sonnet-4-5 and claude-sonnet-4-5-20250929
	// intentionally normalize to the same value. We only check that suffix variants
	// like -mini, -plus are preserved as distinct.
	pairs := [][2]string{
		{"gpt-5", "gpt-5-mini"},
		{"qwen3-coder", "qwen3-coder-plus"},
	}
	for _, pair := range pairs {
		a, b := NormalizeModelID(pair[0]), NormalizeModelID(pair[1])
		if a == b {
			t.Errorf("NormalizeModelID(%q) == NormalizeModelID(%q) == %q", pair[0], pair[1], a)
		}
	}
	// But date suffix is correctly normalized away.
	if NormalizeModelID("claude-sonnet-4-5") != NormalizeModelID("claude-sonnet-4-5-20250929") {
		t.Errorf("date snapshot not stripped")
	}
}

func testMetadataExact(t *testing.T) Metadata {
	t.Helper()
	raw := `{
		"openai":{"name":"OpenAI","api":"https://api.openai.com/v1","models":{
			"gpt-5":{"id":"gpt-5","limit":{"context":128000,"output":32000}},
			"gpt-5-mini":{"id":"gpt-5-mini","limit":{"context":64000,"output":16000}}
		}},
		"reseller":{"name":"Reseller","api":"https://reseller.invalid/v1","models":{
			"gpt-5":{"id":"gpt-5","limit":{"context":64000,"output":8000}}
		}}
	}`
	m, err := ParseMetadata(strings.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func testMetadataCrossProvider(t *testing.T) Metadata {
	t.Helper()
	raw := `{
		"openai":{"name":"OpenAI","api":"https://api.openai.com/v1","models":{
			"gpt-5":{"id":"gpt-5","limit":{"context":128000,"output":32000}},
			"gpt-5-mini":{"id":"gpt-5-mini","limit":{"context":64000,"output":16000}}
		}},
		"reseller":{"name":"Reseller","api":"https://reseller.invalid/v1","models":{
			"gpt-5":{"id":"gpt-5","limit":{"context":128000,"output":16000}}
		}},
		"deepseek":{"name":"DeepSeek","api":"https://api.deepseek.com","models":{
			"deepseek-v3.2":{"id":"deepseek-v3.2","limit":{"context":64000,"output":8192}}
		}},
		"anthropic":{"name":"Anthropic","api":"https://api.anthropic.com","models":{
			"claude-sonnet-4-5":{"id":"claude-sonnet-4-5","limit":{"context":200000,"output":64000}}
		}},
		"qwen":{"name":"Qwen","api":"","models":{
			"qwen3-coder":{"id":"qwen3-coder","limit":{"context":131072,"output":32768}},
			"qwen3-coder-plus":{"id":"qwen3-coder-plus","limit":{"context":262144,"output":65536}}
		}}
	}`
	m, err := ParseMetadata(strings.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func testMetadataAmbiguousExact(t *testing.T) Metadata {
	t.Helper()
	raw := `{
		"openai":{"name":"OpenAI","api":"https://api.openai.com/v1","models":{
			"gpt-5":{"id":"gpt-5","limit":{"context":128000,"output":32000}}
		}},
		"ambiguous":{"name":"Ambiguous","api":"https://api.openai.com/v1","models":{
			"gpt-5":{"id":"gpt-5","limit":{"context":999,"output":999}}
		}}
	}`
	m, err := ParseMetadata(strings.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestDescribeExactWinsOverNormalized(t *testing.T) {
	m := testMetadataExact(t)
	r := m.Describe("https://api.openai.com/v1", "gpt-5")
	if r.Match != "exact" {
		t.Fatalf("match=%q want exact", r.Match)
	}
	if r.ContextLimit == nil || *r.ContextLimit != 128000 {
		t.Fatalf("context=%v want 128000", r.ContextLimit)
	}
	if r.OutputLimit == nil || *r.OutputLimit != 32000 {
		t.Fatalf("output=%v want 32000", r.OutputLimit)
	}
}

func TestDescribeAmbiguousExactReturnsEmpty(t *testing.T) {
	m := testMetadataAmbiguousExact(t)
	// Two providers claim https://api.openai.com/v1 + gpt-5 → ambiguous exact.
	r := m.Describe("https://api.openai.com/v1", "gpt-5")
	if r.Match != "" || r.ContextLimit != nil || r.OutputLimit != nil {
		t.Fatalf("ambiguous exact leaked: %+v", r)
	}
}

func TestDescribeNormalizedFallbackAcrossProviders(t *testing.T) {
	m := testMetadataCrossProvider(t)
	// Unknown base URL forces normalized lookup; openai and reseller both
	// publish gpt-5 with context=128000 but different outputs. Mode picks
	// context=128000 (unanimous) and output=16000 (tie broken by smaller).
	r := m.Describe("https://proxy.invalid/v1", "openai/gpt-5")
	if r.Match != "same_model" {
		t.Fatalf("match=%q want same_model", r.Match)
	}
	if r.ContextLimit == nil || *r.ContextLimit != 128000 {
		t.Fatalf("context=%v want 128000", r.ContextLimit)
	}
	if r.OutputLimit == nil || *r.OutputLimit != 16000 {
		t.Fatalf("output=%v want 16000 (smaller of 32000, 16000)", r.OutputLimit)
	}
}

func TestDescribeNormalizedIsCaseTagAndSnapshotInsensitive(t *testing.T) {
	m := testMetadataCrossProvider(t)
	for _, id := range []string{"openai/gpt-5", "GPT-5", "[渠道] gpt-5", "deepseek-v3.2 (WB)", "claude-sonnet-4-5-20250929"} {
		r := m.Describe("https://proxy.invalid/v1", id)
		if r.Match != "same_model" || r.ContextLimit == nil {
			t.Errorf("id=%q match=%q ctx=%v", id, r.Match, r.ContextLimit)
		}
	}
	if r := m.Describe("https://proxy.invalid/v1", "claude-sonnet-4-5-20250929"); r.ContextLimit == nil || *r.ContextLimit != 200000 || r.OutputLimit == nil || *r.OutputLimit != 64000 {
		t.Fatalf("dated snapshot: %+v", r)
	}
}

func TestDescribeNormalizedDoesNotCrossVariants(t *testing.T) {
	m := testMetadataCrossProvider(t)
	r := m.Describe("https://proxy.invalid/v1", "gpt-5-mini")
	if r.Match != "same_model" || r.ContextLimit == nil || *r.ContextLimit != 64000 {
		t.Fatalf("mini variant: %+v", r)
	}
	r2 := m.Describe("https://proxy.invalid/v1", "qwen3-coder-plus")
	if r2.Match != "same_model" || r2.ContextLimit == nil || *r2.ContextLimit != 262144 {
		t.Fatalf("plus variant: %+v", r2)
	}
}

func TestDescribeContextOnlySynthesizesOutput(t *testing.T) {
	raw := `{"p":{"name":"P","api":"https://p.invalid/v1","models":{"m":{"id":"m","limit":{"context":20000}}}}}`
	m, err := ParseMetadata(strings.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	r := m.Describe("https://other.invalid/v1", "m")
	if r.Match != "same_model" || r.ContextLimit == nil || *r.ContextLimit != 20000 {
		t.Fatalf("context-only context: %+v", r)
	}
	if r.OutputLimit == nil || *r.OutputLimit != 20000 {
		t.Fatalf("context-only output should be min(32000,20000)=20000: %+v", r)
	}
	if !r.OutputDefaulted {
		t.Fatal("expected OutputDefaulted=true when output was synthesized")
	}
}

func TestDescribeOutputCappedToContext(t *testing.T) {
	raw := `{"p":{"name":"P","api":"https://p.invalid/v1","models":{"m":{"id":"m","limit":{"context":8000,"output":64000}}}}}`
	m, err := ParseMetadata(strings.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	r := m.Describe("https://other.invalid/v1", "m")
	if r.OutputLimit == nil || *r.OutputLimit != 8000 {
		t.Fatalf("output should be capped to context=8000: %+v", r)
	}
}

func TestDescribeUnknownReturnsEmpty(t *testing.T) {
	m := testMetadataCrossProvider(t)
	r := m.Describe("https://proxy.invalid/v1", "totally-unknown-model")
	if r.Match != "" || r.ContextLimit != nil || r.OutputLimit != nil {
		t.Fatalf("unknown model should return empty: %+v", r)
	}
}

func TestDescribeProviderVotePrefersBareIDAndOneVotePerProvider(t *testing.T) {
	// Provider A publishes the bare id plus an alias with different values.
	// Provider B publishes only the alias. The old per-row count would let the
	// alias outvote the bare row; each provider must contribute one vote, and
	// A's bare row must win inside A.
	raw := `{
		"a":{"name":"A","api":"","models":{
			"gpt-5":{"id":"gpt-5","limit":{"context":100000,"output":10000}},
			"openai/gpt-5":{"id":"openai/gpt-5","limit":{"context":200000,"output":20000}}
		}},
		"b":{"name":"B","api":"","models":{
			"openai/gpt-5":{"id":"openai/gpt-5","limit":{"context":200000,"output":20000}}
		}}
	}`
	m, err := ParseMetadata(strings.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	r := m.Describe("https://proxy.invalid/v1", "GPT-5")
	if r.Match != "same_model" || r.ContextLimit == nil || *r.ContextLimit != 100000 || r.OutputLimit == nil || *r.OutputLimit != 10000 {
		t.Fatalf("provider vote: %+v", r)
	}
}

func TestDescribeProviderAliasModeUsesOneVoteWithSmallerTie(t *testing.T) {
	// No provider has a bare row. Each provider votes by its own alias mode
	// (smaller tie); the global vote then breaks a provider tie the same way.
	raw := `{
		"a":{"name":"A","api":"","models":{
			"openai/qwen3-coder":{"id":"openai/qwen3-coder","limit":{"context":300000}},
			"vendor/qwen3-coder":{"id":"vendor/qwen3-coder","limit":{"context":200000}}
		}},
		"b":{"name":"B","api":"","models":{
			"x/qwen3-coder":{"id":"x/qwen3-coder","limit":{"context":300000}},
			"y/qwen3-coder":{"id":"y/qwen3-coder","limit":{"context":300000}}
		}}
	}`
	m, err := ParseMetadata(strings.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	r := m.Describe("https://proxy.invalid/v1", "qwen3-coder")
	if r.ContextLimit == nil || *r.ContextLimit != 200000 {
		t.Fatalf("alias mode: %+v", r)
	}
}
