package credentials

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
)

func routerLimitInt(value int) *int {
	return &value
}

// routerLimitsDocument builds one minimal document. providerLimits and
// modelLimits are raw object members, including their leading comma, so each
// case can exercise an exact on-disk spelling.
func routerLimitsDocument(version int, providerLimits, modelLimits string) []byte {
	link := `{"id":"build","models":["m"],"model":"m"}`
	targetGroups := ""
	if version >= 5 {
		link = `{"id":"build","models":["m"],"model":"m","route":[{"provider":"p"}],"attempts":1}`
	} else if version >= 2 {
		targetGroups = `"target_groups":[],`
	}
	return []byte(fmt.Sprintf(
		`{"version":%d,"models":[{"id":"m","context_limit":100,"output_limit":10}],%s"providers":[{"id":"p","preset":"deepseek","auth":{"type":"api","key":"FAKE_ONLY"}%s,"models":[{"model":"m"%s}]}],"links":[%s],"retired":{"providers":[]}}`,
		version, targetGroups, providerLimits, modelLimits, link))
}

// Accepting a legal document but losing or reordering the limits on the way
// through the writer breaks the router.json round trip.
func TestRouterLimitsAcceptedAndRoundTrip(t *testing.T) {
	const raw = `{
	  "version": 5,
	  "models": [{"id": "m", "context_limit": 100, "output_limit": 10}],
	  "providers": [
	    {"id": "p1", "preset": "deepseek", "auth": {"type": "api", "key": "FAKE_ONLY"},
	     "limits": {"concurrency": 1, "rates": [
	       {"unit": "requests", "per": "minute", "limit": 60},
	       {"unit": "tokens", "per": "minute", "limit": 4000000},
	       {"unit": "requests", "per": "second", "limit": 1},
	       {"unit": "tokens", "per": "second", "limit": 1000000000}]},
	     "models": [{"model": "m", "limits": {"concurrency": 8}}]},
	    {"id": "p2", "preset": "deepseek", "auth": {"type": "api", "key": "FAKE_ONLY"},
	     "limits": {"concurrency": 1024, "rates": [
	       {"unit": "requests", "per": "minute", "limit": 1000000},
	       {"unit": "tokens", "per": "second", "limit": 1}]},
	     "models": [{"model": "m"}]}
	  ],
	  "links": [{"id": "build", "models": ["m"], "model": "m",
	             "route": [{"provider": "p1"}, {"provider": "p2"}], "attempts": 2}],
	  "retired": {"providers": []}
	}`
	doc, err := ParseRouter([]byte(raw))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	wantP1 := &RouterLimits{
		Concurrency: routerLimitInt(1),
		Rates: []RouterRate{
			{Unit: "requests", Per: "minute", Limit: 60},
			{Unit: "tokens", Per: "minute", Limit: 4000000},
			{Unit: "requests", Per: "second", Limit: 1},
			{Unit: "tokens", Per: "second", Limit: 1000000000},
		},
	}
	wantP2 := &RouterLimits{
		Concurrency: routerLimitInt(1024),
		Rates: []RouterRate{
			{Unit: "requests", Per: "minute", Limit: 1000000},
			{Unit: "tokens", Per: "second", Limit: 1},
		},
	}
	if len(doc.Providers) != 2 || !reflect.DeepEqual(doc.Providers[0].Limits, wantP1) {
		t.Fatalf("provider limits = %+v, want %+v", doc.Providers[0].Limits, wantP1)
	}
	if !reflect.DeepEqual(doc.Providers[1].Limits, wantP2) {
		t.Fatalf("provider limits = %+v, want %+v", doc.Providers[1].Limits, wantP2)
	}
	wantModel := &RouterLimits{Concurrency: routerLimitInt(8)}
	if !reflect.DeepEqual(doc.Providers[0].Models[0].Limits, wantModel) || doc.Providers[1].Models[0].Limits != nil {
		t.Fatalf("model limits = %+v / %+v", doc.Providers[0].Models[0].Limits, doc.Providers[1].Models[0].Limits)
	}

	path := filepath.Join(t.TempDir(), "router.json")
	if _, err := WriteRouter(path, doc); err != nil {
		t.Fatalf("write: %v", err)
	}
	again, err := ReadRouter(path)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if !reflect.DeepEqual(doc, again) {
		t.Fatal("round trip changed the document")
	}
	if !reflect.DeepEqual(again.Providers[0].Limits, wantP1) || !reflect.DeepEqual(again.Providers[1].Limits, wantP2) {
		t.Fatal("round trip lost provider limits")
	}
	if !reflect.DeepEqual(again.Providers[0].Models[0].Limits, wantModel) {
		t.Fatal("round trip lost model limits")
	}
}

// Each rejection must name the exact schema path and a fixed reason; a broad
// document error or an accepted out-of-range value silently changes routing
// capacity.
func TestRouterLimitsRejected(t *testing.T) {
	cases := []struct {
		name           string
		providerLimits string
		modelLimits    string
		path           string
		reason         string
	}{
		{
			name:           "concurrency zero",
			providerLimits: `,"limits":{"concurrency":0}`,
			path:           "providers[0].limits.concurrency",
			reason:         "must be an integer from 1 through 1024",
		},
		{
			name:           "concurrency above maximum",
			providerLimits: `,"limits":{"concurrency":1025}`,
			path:           "providers[0].limits.concurrency",
			reason:         "must be an integer from 1 through 1024",
		},
		{
			name:           "concurrency negative",
			providerLimits: `,"limits":{"concurrency":-1}`,
			path:           "providers[0].limits.concurrency",
			reason:         "must be an integer from 1 through 1024",
		},
		{
			name:           "concurrency fraction",
			providerLimits: `,"limits":{"concurrency":1.5}`,
			path:           "router.providers[0].limits.concurrency",
			reason:         "invalid field type",
		},
		{
			name:           "concurrency string",
			providerLimits: `,"limits":{"concurrency":"1"}`,
			path:           "router.providers[0].limits.concurrency",
			reason:         "invalid field type",
		},
		{
			name:           "concurrency null",
			providerLimits: `,"limits":{"concurrency":null}`,
			path:           "router.providers[0].limits.concurrency",
			reason:         "null is not permitted",
		},
		{
			name:           "limits null",
			providerLimits: `,"limits":null`,
			path:           "router.providers[0].limits",
			reason:         "null is not permitted",
		},
		{
			name:           "limits extra field",
			providerLimits: `,"limits":{"concurrency":1,"burst":2}`,
			path:           "router.providers[0].limits",
			reason:         "unknown field",
		},
		{
			name:           "limits array",
			providerLimits: `,"limits":[]`,
			path:           "router.providers[0].limits",
			reason:         "must be an object",
		},
		{
			name:           "rates null",
			providerLimits: `,"limits":{"rates":null}`,
			path:           "router.providers[0].limits.rates",
			reason:         "null is not permitted",
		},
		{
			name:           "rates object instead of array",
			providerLimits: `,"limits":{"rates":{}}`,
			path:           "router.providers[0].limits.rates",
			reason:         "must be an array",
		},
		{
			name:           "rate entry null",
			providerLimits: `,"limits":{"rates":[null]}`,
			path:           "router.providers[0].limits.rates[0]",
			reason:         "null is not permitted",
		},
		{
			name:           "more than four rates",
			providerLimits: `,"limits":{"rates":[{"unit":"requests","per":"minute","limit":1},{"unit":"tokens","per":"minute","limit":1},{"unit":"requests","per":"second","limit":1},{"unit":"tokens","per":"second","limit":1},{"unit":"requests","per":"minute","limit":2}]}`,
			path:           "providers[0].limits.rates[4]",
			reason:         "too many rates",
		},
		{
			name:           "unknown rate unit",
			providerLimits: `,"limits":{"rates":[{"unit":"request","per":"minute","limit":1}]}`,
			path:           "providers[0].limits.rates[0].unit",
			reason:         "must be requests or tokens",
		},
		{
			name:           "unknown rate window",
			providerLimits: `,"limits":{"rates":[{"unit":"requests","per":"hour","limit":1}]}`,
			path:           "providers[0].limits.rates[0].per",
			reason:         "must be second or minute",
		},
		{
			name:           "request limit zero",
			providerLimits: `,"limits":{"rates":[{"unit":"requests","per":"minute","limit":0}]}`,
			path:           "providers[0].limits.rates[0].limit",
			reason:         "must be an integer from 1 through 1000000",
		},
		{
			name:           "token limit zero",
			providerLimits: `,"limits":{"rates":[{"unit":"tokens","per":"minute","limit":0}]}`,
			path:           "providers[0].limits.rates[0].limit",
			reason:         "must be an integer from 1 through 1000000000",
		},
		{
			name:           "request limit above maximum",
			providerLimits: `,"limits":{"rates":[{"unit":"requests","per":"minute","limit":1000001}]}`,
			path:           "providers[0].limits.rates[0].limit",
			reason:         "must be an integer from 1 through 1000000",
		},
		{
			name:           "token limit above maximum",
			providerLimits: `,"limits":{"rates":[{"unit":"tokens","per":"minute","limit":1000000001}]}`,
			path:           "providers[0].limits.rates[0].limit",
			reason:         "must be an integer from 1 through 1000000000",
		},
		{
			name:           "token limit null",
			providerLimits: `,"limits":{"rates":[{"unit":"tokens","per":"minute","limit":null}]}`,
			path:           "router.providers[0].limits.rates[0].limit",
			reason:         "null is not permitted",
		},
		{
			name:           "rate unit wrong type",
			providerLimits: `,"limits":{"rates":[{"unit":1,"per":"minute","limit":1}]}`,
			path:           "router.providers[0].limits.rates[0].unit",
			reason:         "invalid field type",
		},
		{
			name:           "rate extra field",
			providerLimits: `,"limits":{"rates":[{"unit":"requests","per":"minute","limit":1,"window":"minute"}]}`,
			path:           "router.providers[0].limits.rates[0]",
			reason:         "unknown field",
		},
		{
			name:           "rate missing per",
			providerLimits: `,"limits":{"rates":[{"unit":"requests","limit":1}]}`,
			path:           "router.providers[0].limits.rates[0].per",
			reason:         "required field",
		},
		{
			name:           "duplicate unit and window",
			providerLimits: `,"limits":{"rates":[{"unit":"requests","per":"minute","limit":1},{"unit":"requests","per":"minute","limit":2}]}`,
			path:           "providers[0].limits.rates[1]",
			reason:         "duplicate rate rule",
		},
		{
			name:        "model concurrency zero",
			modelLimits: `,"limits":{"concurrency":0}`,
			path:        "providers[0].models[0].limits.concurrency",
			reason:      "must be an integer from 1 through 1024",
		},
		{
			name:        "model limits null",
			modelLimits: `,"limits":null`,
			path:        "router.providers[0].models[0].limits",
			reason:      "null is not permitted",
		},
		{
			name:        "model limits unknown field",
			modelLimits: `,"limits":{"burst":2}`,
			path:        "router.providers[0].models[0].limits",
			reason:      "unknown field",
		},
		{
			name:        "model token limit above maximum",
			modelLimits: `,"limits":{"rates":[{"unit":"tokens","per":"second","limit":1000000001}]}`,
			path:        "providers[0].models[0].limits.rates[0].limit",
			reason:      "must be an integer from 1 through 1000000000",
		},
		{
			name:        "model duplicate unit and window",
			modelLimits: `,"limits":{"rates":[{"unit":"tokens","per":"second","limit":1},{"unit":"tokens","per":"second","limit":2}]}`,
			path:        "providers[0].models[0].limits.rates[1]",
			reason:      "duplicate rate rule",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := routerLimitsDocument(5, tc.providerLimits, tc.modelLimits)
			_, err := ParseRouter(raw)
			assertRouterPathReason(t, err, tc.path, tc.reason)
		})
	}
}

// Different units or windows are independent rules; collapsing them into one
// key would reject a legal provider.
func TestRouterLimitsSameUnitDifferentWindowAllowed(t *testing.T) {
	cases := []struct {
		name           string
		providerLimits string
		want           *RouterLimits
	}{
		{
			name:           "tokens per second and minute",
			providerLimits: `,"limits":{"rates":[{"unit":"tokens","per":"second","limit":10},{"unit":"tokens","per":"minute","limit":20}]}`,
			want: &RouterLimits{Rates: []RouterRate{
				{Unit: "tokens", Per: "second", Limit: 10},
				{Unit: "tokens", Per: "minute", Limit: 20},
			}},
		},
		{
			name:           "requests and tokens per minute",
			providerLimits: `,"limits":{"rates":[{"unit":"requests","per":"minute","limit":30},{"unit":"tokens","per":"minute","limit":40}]}`,
			want: &RouterLimits{Rates: []RouterRate{
				{Unit: "requests", Per: "minute", Limit: 30},
				{Unit: "tokens", Per: "minute", Limit: 40},
			}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			doc, err := ParseRouter(routerLimitsDocument(5, tc.providerLimits, ""))
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			if !reflect.DeepEqual(doc.Providers[0].Limits, tc.want) {
				t.Fatalf("limits = %+v, want %+v", doc.Providers[0].Limits, tc.want)
			}
		})
	}
}

// Versions 1-4 own the absence of limits, including an empty object; both the
// load and save boundaries must refuse it at the provider or model path.
func TestRouterLimitsRejectedBeforeVersion5(t *testing.T) {
	scopes := []struct {
		name           string
		providerLimits string
		modelLimits    string
		path           string
	}{
		{"provider limits", `,"limits":{"concurrency":1}`, "", "providers[0].limits"},
		{"provider empty limits", `,"limits":{}`, "", "providers[0].limits"},
		{"model limits", "", `,"limits":{"concurrency":1}`, "providers[0].models[0].limits"},
		{"model empty limits", "", `,"limits":{}`, "providers[0].models[0].limits"},
	}
	parsers := []struct {
		name  string
		parse func([]byte) (RouterDocument, error)
	}{
		{"save", ParseRouter},
		{"load", ParseRouterForLoad},
	}
	for version := 1; version <= 4; version++ {
		for _, scope := range scopes {
			raw := routerLimitsDocument(version, scope.providerLimits, scope.modelLimits)
			for _, parser := range parsers {
				t.Run(fmt.Sprintf("v%d/%s/%s", version, scope.name, parser.name), func(t *testing.T) {
					_, err := parser.parse(raw)
					assertRouterPathReason(t, err, scope.path, "requires router version 5")
				})
			}
		}
	}
}

// A concurrency cap with an empty rate array keeps the cap and drops the empty
// array from memory and the file.
func TestRouterLimitsConcurrencyWithEmptyRates(t *testing.T) {
	doc, err := ParseRouter(routerLimitsDocument(5,
		`,"limits":{"concurrency":5,"rates":[]}`,
		`,"limits":{"concurrency":3,"rates":[]}`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if doc.Providers[0].Limits == nil || doc.Providers[0].Limits.Concurrency == nil ||
		*doc.Providers[0].Limits.Concurrency != 5 || doc.Providers[0].Limits.Rates != nil {
		t.Fatalf("provider limits = %+v, want concurrency 5 and no rates", doc.Providers[0].Limits)
	}
	if doc.Providers[0].Models[0].Limits == nil || doc.Providers[0].Models[0].Limits.Concurrency == nil ||
		*doc.Providers[0].Models[0].Limits.Concurrency != 3 || doc.Providers[0].Models[0].Limits.Rates != nil {
		t.Fatalf("model limits = %+v, want concurrency 3 and no rates", doc.Providers[0].Models[0].Limits)
	}
	path := filepath.Join(t.TempDir(), "router.json")
	if _, err := WriteRouter(path, doc); err != nil {
		t.Fatalf("write: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "rates") {
		t.Fatalf("saved document kept an empty rates array: %s", raw)
	}
	again, err := ReadRouter(path)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if !reflect.DeepEqual(doc, again) {
		t.Fatal("round trip changed the document")
	}
}

// A caller can construct a document directly rather than round-tripping through
// ParseRouter; the save boundary itself must still write the normalized
// spellings, not the caller's empty limits objects.
func TestWriteRouterNormalizesDirectlyConstructedLimits(t *testing.T) {
	doc := RouterDocument{
		Version: 5,
		Models:  []RouterModel{{ID: "m", ContextLimit: 100, OutputLimit: 10}},
		Providers: []RouterProvider{{
			ID: "p", Preset: routerGroupPreset(), Auth: RouterAuth{Type: AuthTypeAPI, Key: "FAKE_ONLY"},
			Limits: &RouterLimits{},
			Models: []RouterProviderModel{
				{Model: "m", Limits: &RouterLimits{Rates: []RouterRate{}}},
			},
		}},
		Links: []RouterLink{{
			ID: "build", Models: []string{"m"}, Model: "m",
			Route: []routepolicy.Card{{Provider: "p"}}, Attempts: 1,
		}},
		Retired: RouterRetired{Providers: []string{}},
	}
	path := filepath.Join(t.TempDir(), "router.json")
	if _, err := WriteRouter(path, doc); err != nil {
		t.Fatalf("write: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "limits") {
		t.Fatalf("directly constructed empty limits were written: %s", raw)
	}
	back, err := ReadRouter(path)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if back.Providers[0].Limits != nil || back.Providers[0].Models[0].Limits != nil {
		t.Fatalf("read back limits = %+v / %+v", back.Providers[0].Limits, back.Providers[0].Models[0].Limits)
	}
}

// A directly constructed concurrency-only scope keeps the cap but must not
// write an empty rate array.
func TestWriteRouterDirectConcurrencyDropsEmptyRates(t *testing.T) {
	doc := RouterDocument{
		Version: 5,
		Models:  []RouterModel{{ID: "m", ContextLimit: 100, OutputLimit: 10}},
		Providers: []RouterProvider{{
			ID: "p", Preset: routerGroupPreset(), Auth: RouterAuth{Type: AuthTypeAPI, Key: "FAKE_ONLY"},
			Limits: &RouterLimits{Concurrency: routerLimitInt(4), Rates: []RouterRate{}},
			Models: []RouterProviderModel{{Model: "m"}},
		}},
		Links: []RouterLink{{
			ID: "build", Models: []string{"m"}, Model: "m",
			Route: []routepolicy.Card{{Provider: "p"}}, Attempts: 1,
		}},
		Retired: RouterRetired{Providers: []string{}},
	}
	path := filepath.Join(t.TempDir(), "router.json")
	if _, err := WriteRouter(path, doc); err != nil {
		t.Fatalf("write: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "rates") {
		t.Fatalf("directly constructed empty rates were written: %s", raw)
	}
	back, err := ReadRouter(path)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if back.Providers[0].Limits == nil || back.Providers[0].Limits.Concurrency == nil || *back.Providers[0].Limits.Concurrency != 4 {
		t.Fatalf("concurrency was not kept: %+v", back.Providers[0].Limits)
	}
}

// Empty objects and empty rate arrays mean no limits and must not survive into
// memory or the saved file.
func TestRouterLimitsEmptyDropped(t *testing.T) {
	cases := []struct {
		name           string
		providerLimits string
		modelLimits    string
	}{
		{"empty object", `,"limits":{}`, `,"limits":{}`},
		{"empty rates", `,"limits":{"rates":[]}`, `,"limits":{"rates":[]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			doc, err := ParseRouter(routerLimitsDocument(5, tc.providerLimits, tc.modelLimits))
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			if doc.Providers[0].Limits != nil || doc.Providers[0].Models[0].Limits != nil {
				t.Fatalf("limits = %+v / %+v, want nil", doc.Providers[0].Limits, doc.Providers[0].Models[0].Limits)
			}
			path := filepath.Join(t.TempDir(), "router.json")
			if _, err := WriteRouter(path, doc); err != nil {
				t.Fatalf("write: %v", err)
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(raw), "limits") {
				t.Fatalf("saved document kept empty limits: %s", raw)
			}
			again, err := ReadRouter(path)
			if err != nil {
				t.Fatalf("read back: %v", err)
			}
			if !reflect.DeepEqual(doc, again) {
				t.Fatal("round trip changed the document")
			}
		})
	}
}

// maxConcurrentRaw inserts one optional top-level max_concurrent_requests
// member into an otherwise valid document so each case controls exact presence.
func maxConcurrentRaw(version int, member string) []byte {
	link := `{"id":"build","models":["m"],"model":"m"}`
	targetGroups := ""
	if version >= 5 {
		link = `{"id":"build","models":["m"],"model":"m","route":[{"provider":"p"}],"attempts":1}`
	} else if version >= 2 {
		targetGroups = `"target_groups":[],`
	}
	if member != "" {
		member += ","
	}
	return []byte(fmt.Sprintf(
		`{"version":%d,%s"models":[{"id":"m","context_limit":100,"output_limit":10}],%s"providers":[{"id":"p","preset":"deepseek","auth":{"type":"api","key":"FAKE_ONLY"},"models":[{"model":"m"}]}],"links":[%s],"retired":{"providers":[]}}`,
		version, member, targetGroups, link))
}

func TestRouterMaxConcurrentRequestsAcceptedAndRoundTrip(t *testing.T) {
	for _, value := range []int{1, 32, 128} {
		raw := maxConcurrentRaw(5, fmt.Sprintf(`"max_concurrent_requests":%d`, value))
		doc, err := ParseRouter(raw)
		if err != nil {
			t.Fatalf("parse %d: %v", value, err)
		}
		if doc.MaxConcurrentRequests == nil || *doc.MaxConcurrentRequests != value {
			t.Fatalf("max_concurrent_requests = %v, want %d", doc.MaxConcurrentRequests, value)
		}
		path := filepath.Join(t.TempDir(), "router.json")
		if _, err := WriteRouter(path, doc); err != nil {
			t.Fatalf("write %d: %v", value, err)
		}
		again, err := ReadRouter(path)
		if err != nil || !reflect.DeepEqual(doc, again) {
			t.Fatalf("round trip %d changed: %v", value, err)
		}
	}
	// Absent keeps the fixed default and never invents a field on disk.
	doc, err := ParseRouter(maxConcurrentRaw(5, ""))
	if err != nil || doc.MaxConcurrentRequests != nil || doc.EffectiveMaxConcurrentRequests() != 32 {
		t.Fatalf("absent default = %v/%d, err=%v", doc.MaxConcurrentRequests, doc.EffectiveMaxConcurrentRequests(), err)
	}
}

func TestRouterMaxConcurrentRequestsRejected(t *testing.T) {
	cases := []struct {
		name    string
		version int
		member  string
		path    string
		reason  string
	}{
		{"version four", 4, `"max_concurrent_requests":32`, "max_concurrent_requests", "requires router version 5"},
		{"zero", 5, `"max_concurrent_requests":0`, "max_concurrent_requests", "must be an integer from 1 through 128"},
		{"above maximum", 5, `"max_concurrent_requests":129`, "max_concurrent_requests", "must be an integer from 1 through 128"},
		{"negative", 5, `"max_concurrent_requests":-1`, "max_concurrent_requests", "must be an integer from 1 through 128"},
		{"fraction", 5, `"max_concurrent_requests":1.5`, "router.max_concurrent_requests", "invalid field type"},
		{"string", 5, `"max_concurrent_requests":"32"`, "router.max_concurrent_requests", "invalid field type"},
		{"null", 5, `"max_concurrent_requests":null`, "router.max_concurrent_requests", "null is not permitted"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseRouter(maxConcurrentRaw(tc.version, tc.member))
			assertRouterPathReason(t, err, tc.path, tc.reason)
		})
	}
}

func TestBuildRouterCandidateMaxConcurrentRequests(t *testing.T) {
	preset := "deepseek"
	current := RouterDocument{
		Version:   RouterVersionCurrent,
		Models:    []RouterModel{{ID: "m", ContextLimit: 100, OutputLimit: 10}},
		Providers: []RouterProvider{{ID: "p", Preset: &preset, Protocol: protocol.OpenAIChat, Auth: RouterAuth{Type: AuthTypeAPI, Key: "FAKE_ONLY"}, Models: []RouterProviderModel{{Model: "m"}}}},
		Links:     []RouterLink{{ID: "build", Models: []string{"m"}, Model: "m", Route: []routepolicy.Card{{Provider: "p"}}, Attempts: 1}},
		Retired:   RouterRetired{Providers: []string{}},
	}
	explicit := 16
	next, err := BuildRouterCandidate(current, current.Models, current.Providers, current.Links, nil, nil, &explicit)
	if err != nil || next.MaxConcurrentRequests == nil || *next.MaxConcurrentRequests != 16 {
		t.Fatalf("explicit max = %v, err=%v", next.MaxConcurrentRequests, err)
	}
	kept := 7
	current.MaxConcurrentRequests = &kept
	for _, tc := range []struct {
		name string
		in   *int
		want int
	}{{"omitted keeps", nil, 7}, {"value replaces", &explicit, 16}, {"default restores", routerLimitInt(32), 32}} {
		t.Run(tc.name, func(t *testing.T) {
			next, err := BuildRouterCandidate(current, current.Models, current.Providers, current.Links, nil, nil, tc.in)
			if err != nil || next.MaxConcurrentRequests == nil || *next.MaxConcurrentRequests != tc.want {
				t.Fatalf("max = %v, want %d, err=%v", next.MaxConcurrentRequests, tc.want, err)
			}
		})
	}
	bad := 0
	if _, err := BuildRouterCandidate(current, current.Models, current.Providers, current.Links, nil, nil, &bad); err == nil {
		t.Fatal("zero max concurrent requests was accepted")
	}
}
