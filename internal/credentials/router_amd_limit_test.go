package credentials

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
)

// amdLimitRaw inserts one optional provider member into an otherwise valid document
// so each case controls the exact on-disk spelling and version.
func amdLimitRaw(version int, member string) []byte {
	link := `{"id":"build","models":["m"],"model":"m"}`
	targetGroups := ""
	if version >= 5 {
		link = `{"id":"build","models":["m"],"model":"m","route":[{"provider":"p"}],"attempts":1}`
	} else if version >= 2 {
		targetGroups = `"target_groups":[],`
	}
	if member != "" {
		member = "," + member
	}
	protocolMember := ""
	if version >= 6 {
		protocolMember = `"protocol":"openai-chat",`
	}
	return []byte(fmt.Sprintf(
		`{"version":%d,%s"models":[{"id":"m","context_limit":100,"output_limit":10}],"providers":[{"id":"p","preset":"deepseek",%s"auth":{"type":"api","key":"FAKE_ONLY"}%s,"models":[{"model":"m"}]}],"links":[%s],"retired":{"providers":[]}}`,
		version, targetGroups, protocolMember, member, link))
}

// The manual AMD daily points cap is display metadata: it must survive a save
// and reopen exactly, and an absent cap must not invent a field on disk.
func TestRouterAmdDailyPtsLimitAcceptedAndRoundTrip(t *testing.T) {
	for _, value := range []int{1, 500, MaxAmdDailyPtsLimit} {
		doc, err := ParseRouter(amdLimitRaw(RouterVersionCurrent, fmt.Sprintf(`"amd_daily_pts_limit":%d`, value)))
		if err != nil {
			t.Fatalf("parse %d: %v", value, err)
		}
		if doc.Providers[0].AmdDailyPtsLimit == nil || *doc.Providers[0].AmdDailyPtsLimit != value {
			t.Fatalf("amd limit = %v, want %d", doc.Providers[0].AmdDailyPtsLimit, value)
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
	doc, err := ParseRouter(amdLimitRaw(RouterVersionCurrent, ""))
	if err != nil || doc.Providers[0].AmdDailyPtsLimit != nil {
		t.Fatalf("absent cap = %v, err=%v", doc.Providers[0].AmdDailyPtsLimit, err)
	}
	path := filepath.Join(t.TempDir(), "router.json")
	if _, err := WriteRouter(path, doc); err != nil {
		t.Fatalf("write absent: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "amd_daily_pts_limit") {
		t.Fatalf("absent cap was written: %s", raw)
	}
	// The field is dormant, not vendor-bound: any provider may carry it and it
	// never changes the parsed document version or its routing references.
	if doc.Version != RouterVersionCurrent || len(doc.Links[0].Route) != 1 {
		t.Fatalf("document semantics changed: %+v", doc)
	}
}

// Out-of-range, fractional, string, null and pre-v6 spellings must fail at the
// exact provider path instead of silently saving a meaningless display cap.
func TestRouterAmdDailyPtsLimitRejected(t *testing.T) {
	cases := []struct {
		name    string
		version int
		member  string
		path    string
		reason  string
	}{
		{"zero", 6, `"amd_daily_pts_limit":0`, "providers[0].amd_daily_pts_limit", "must be an integer from 1 through 1000000"},
		{"negative", 6, `"amd_daily_pts_limit":-1`, "providers[0].amd_daily_pts_limit", "must be an integer from 1 through 1000000"},
		{"above maximum", 6, `"amd_daily_pts_limit":1000001`, "providers[0].amd_daily_pts_limit", "must be an integer from 1 through 1000000"},
		{"integer overflow", 6, `"amd_daily_pts_limit":9223372036854775808`, "router.providers[0].amd_daily_pts_limit", "invalid field type"},
		{"fraction", 6, `"amd_daily_pts_limit":1.5`, "router.providers[0].amd_daily_pts_limit", "invalid field type"},
		{"string", 6, `"amd_daily_pts_limit":"5"`, "router.providers[0].amd_daily_pts_limit", "invalid field type"},
		{"null", 6, `"amd_daily_pts_limit":null`, "router.providers[0].amd_daily_pts_limit", "null is not permitted"},
		{"version five", 5, `"amd_daily_pts_limit":5`, "providers[0].amd_daily_pts_limit", "requires router version 6"},
		{"version four", 4, `"amd_daily_pts_limit":5`, "providers[0].amd_daily_pts_limit", "requires router version 6"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := amdLimitRaw(tc.version, tc.member)
			for _, parse := range []struct {
				name string
				fn   func([]byte) (RouterDocument, error)
			}{{"save", ParseRouter}, {"load", ParseRouterForLoad}} {
				t.Run(parse.name, func(t *testing.T) {
					_, err := parse.fn(raw)
					assertRouterPathReason(t, err, tc.path, tc.reason)
				})
			}
		})
	}
}

// The control wire omits the value to keep it and sends zero to clear it, while
// the private document only accepts positive bounds. Candidate construction is
// the single place that translates the clear sentinel and preserves by ID.
func TestBuildRouterCandidateAmdDailyPtsLimit(t *testing.T) {
	preset := "deepseek"
	base := func() RouterDocument {
		return RouterDocument{
			Version: RouterVersionCurrent,
			Models:  []RouterModel{{ID: "m", ContextLimit: 100, OutputLimit: 10}},
			Providers: []RouterProvider{{
				ID: "p", Preset: &preset, Protocol: protocol.OpenAIChat,
				Auth:             RouterAuth{Type: AuthTypeAPI, Key: "FAKE_ONLY"},
				AmdDailyPtsLimit: routerLimitInt(500),
				Models:           []RouterProviderModel{{Model: "m"}},
			}},
			Links:   []RouterLink{{ID: "build", Models: []string{"m"}, Model: "m", Route: []routepolicy.Card{{Provider: "p"}}, Attempts: 1}},
			Retired: RouterRetired{Providers: []string{}},
		}
	}
	current := base()
	before, err := json.Marshal(current)
	if err != nil {
		t.Fatal(err)
	}
	providers := []RouterProvider{{
		ID: "p", Preset: &preset, Protocol: protocol.OpenAIChat, Auth: RouterAuth{Type: "keep"},
		Models: []RouterProviderModel{{Model: "m"}},
	}}
	next, err := BuildRouterCandidate(current, current.Models, providers, current.Links, nil, nil, nil)
	if err != nil {
		t.Fatalf("omitted candidate: %v", err)
	}
	if got := next.Providers[0].AmdDailyPtsLimit; got == nil || *got != 500 {
		t.Fatalf("omitted cap = %v, want preserved 500", got)
	}
	if _, err := BuildRouterCandidate(current, current.Models, providers, current.Links, nil, nil, nil); err != nil {
		t.Fatalf("omitted rebuild: %v", err)
	}
	providers[0].AmdDailyPtsLimit = routerLimitInt(0)
	next, err = BuildRouterCandidate(current, current.Models, providers, current.Links, nil, nil, nil)
	if err != nil {
		t.Fatalf("clear candidate: %v", err)
	}
	if next.Providers[0].AmdDailyPtsLimit != nil {
		t.Fatalf("explicit zero was not normalized away: %v", next.Providers[0].AmdDailyPtsLimit)
	}
	providers[0].AmdDailyPtsLimit = routerLimitInt(7)
	if next, err = BuildRouterCandidate(current, current.Models, providers, current.Links, nil, nil, nil); err != nil || next.Providers[0].AmdDailyPtsLimit == nil || *next.Providers[0].AmdDailyPtsLimit != 7 {
		t.Fatalf("replacement cap = %v, err=%v", next.Providers[0].AmdDailyPtsLimit, err)
	}
	providers[0].AmdDailyPtsLimit = routerLimitInt(0)
	next, err = BuildRouterCandidate(next, next.Models, providers, next.Links, nil, nil, nil)
	if err != nil || next.Providers[0].AmdDailyPtsLimit != nil {
		t.Fatalf("clear after replacement = %v, err=%v", next.Providers[0].AmdDailyPtsLimit, err)
	}
	providers[0].AmdDailyPtsLimit = nil
	providers[0].ID = "new"
	providers[0].Auth = RouterAuth{Type: AuthTypeAPI, Key: "FAKE_ONLY"}
	links := []RouterLink{{ID: "build", Models: []string{"m"}, Model: "m", Route: []routepolicy.Card{{Provider: "new"}}, Attempts: 1}}
	next, err = BuildRouterCandidate(current, current.Models, providers, links, nil, nil, nil)
	if err != nil {
		t.Fatalf("new provider candidate: %v", err)
	}
	if next.Providers[0].AmdDailyPtsLimit != nil {
		t.Fatalf("new provider inherited a cap: %v", next.Providers[0].AmdDailyPtsLimit)
	}
	// Out-of-range internal values must still be rejected rather than saved.
	providers[0].AmdDailyPtsLimit = routerLimitInt(1000001)
	if _, err := BuildRouterCandidate(current, current.Models, providers, links, nil, nil, nil); err == nil {
		t.Fatal("out-of-range cap was accepted")
	}
	after, err := json.Marshal(current)
	if err != nil || string(before) != string(after) {
		t.Fatalf("candidate construction mutated the current document: %v", err)
	}
}
