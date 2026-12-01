package control

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"sluice/internal/credentials"
)

// The same presence rule applies at both provider and model scope: an absent
// limits member keeps the saved value, an empty object asks to clear the scope,
// and a non-empty object replaces it. Only the explicit non-nil empty object
// may reach the mutation; absent must stay nil so the private keep union can
// preserve hand-written limits.
func TestConfigPUTLimitsPresenceReachesMutation(t *testing.T) {
	cases := []struct {
		name  string
		body  string
		want  *credentials.RouterLimits
		empty bool
	}{
		{
			name: "provider omitted",
			body: strings.Replace(configPutFixture, `"keep"},"models"`, `"keep"},"models"`, 1),
			want: nil,
		},
		{
			name:  "provider empty clears",
			body:  strings.Replace(configPutFixture, `"keep"},"models"`, `"keep"},"limits":{},"models"`, 1),
			want:  &credentials.RouterLimits{},
			empty: true,
		},
		{
			name: "provider values replace",
			body: strings.Replace(configPutFixture, `"keep"},"models"`,
				`"keep"},"limits":{"concurrency":2,"rates":[{"unit":"requests","per":"minute","limit":60}]},"models"`, 1),
			want: &credentials.RouterLimits{
				Concurrency: intPtr(2),
				Rates:       []credentials.RouterRate{{Unit: "requests", Per: "minute", Limit: 60}},
			},
		},
		{
			name: "model omitted",
			body: strings.Replace(configPutFixture, `{"model":"m"`, `{"model":"m"`, 1),
			want: nil,
		},
		{
			name:  "model empty clears",
			body:  strings.Replace(configPutFixture, `{"model":"m"}`, `{"model":"m","limits":{}}`, 1),
			want:  &credentials.RouterLimits{},
			empty: true,
		},
		{
			name: "model values replace",
			body: strings.Replace(configPutFixture, `{"model":"m"}`, `{"model":"m","limits":{"rates":[{"unit":"tokens","per":"second","limit":5}]}}`, 1),
			want: &credentials.RouterLimits{Rates: []credentials.RouterRate{{Unit: "tokens", Per: "second", Limit: 5}}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var got ConfigUpdate
			calls := 0
			h := NewConfigurationHandler(staticSource{snap: staticSnapshot()}, "control-token", "127.0.0.1:8788", nil, ConfigurationAPI{
				Put: func(_ context.Context, in ConfigUpdate) (ConfigResult, error) {
					calls++
					got = in
					return ConfigResult{Revision: "next", Warnings: []string{}}, nil
				},
			})
			w := c2ControlRequest(h, "PUT", "/api/v3/config", tc.body)
			if w.Code != 200 || calls != 1 {
				t.Fatalf("status=%d calls=%d body=%s", w.Code, calls, w.Body.String())
			}
			tmp := tc.want
			if strings.Contains(tc.name, "provider") {
				if !equalLimitsPresence(got.Providers[0].Limits, tmp) {
					t.Fatalf("provider limits = %#v, want %#v", got.Providers[0].Limits, tmp)
				}
				return
			}
			if !equalLimitsPresence(got.Providers[0].Models[0].Limits, tmp) {
				t.Fatalf("model limits = %#v, want %#v", got.Providers[0].Models[0].Limits, tmp)
			}
		})
	}
}

func intPtr(value int) *int { return &value }

func equalLimitsPresence(got, want *credentials.RouterLimits) bool {
	if got == nil || want == nil {
		return got == nil && want == nil
	}
	if got.Concurrency == nil || want.Concurrency == nil {
		if got.Concurrency != nil || want.Concurrency != nil {
			return false
		}
	} else if *got.Concurrency != *want.Concurrency {
		return false
	}
	if len(got.Rates) != len(want.Rates) {
		return false
	}
	for i := range got.Rates {
		if got.Rates[i] != want.Rates[i] {
			return false
		}
	}
	return true
}

// Every limits field uses the same strict structural boundary as router.json.
// Bounds errors keep the private document's path, as existing control
// validation does for every schema-owned field.
func TestConfigPUTLimitsValidation(t *testing.T) {
	cases := []struct {
		name, body, path, reason string
	}{
		{
			name: "provider concurrency zero",
			body: strings.Replace(configPutFixture, `"keep"},"models"`, `"keep"},"limits":{"concurrency":0},"models"`, 1),
			path: "providers[0].limits.concurrency", reason: "must be an integer from 1 through 1024",
		},
		{
			name: "provider concurrency above maximum",
			body: strings.Replace(configPutFixture, `"keep"},"models"`, `"keep"},"limits":{"concurrency":1025},"models"`, 1),
			path: "providers[0].limits.concurrency", reason: "must be an integer from 1 through 1024",
		},
		{
			name: "provider concurrency null",
			body: strings.Replace(configPutFixture, `"keep"},"models"`, `"keep"},"limits":{"concurrency":null},"models"`, 1),
			path: "request.providers[0].limits.concurrency", reason: "null is not permitted",
		},
		{
			name: "provider limits null",
			body: strings.Replace(configPutFixture, `"keep"},"models"`, `"keep"},"limits":null,"models"`, 1),
			path: "request.providers[0].limits", reason: "null is not permitted",
		},
		{
			name: "provider limits unknown field",
			body: strings.Replace(configPutFixture, `"keep"},"models"`, `"keep"},"limits":{"burst":2},"models"`, 1),
			path: "request.providers[0].limits", reason: "unknown field",
		},
		{
			name: "provider rates null",
			body: strings.Replace(configPutFixture, `"keep"},"models"`, `"keep"},"limits":{"rates":null},"models"`, 1),
			path: "request.providers[0].limits.rates", reason: "null is not permitted",
		},
		{
			name: "provider rate unit",
			body: strings.Replace(configPutFixture, `"keep"},"models"`, `"keep"},"limits":{"rates":[{"unit":"images","per":"minute","limit":1}]},"models"`, 1),
			path: "providers[0].limits.rates[0].unit", reason: "must be requests or tokens",
		},
		{
			name: "provider rate window",
			body: strings.Replace(configPutFixture, `"keep"},"models"`, `"keep"},"limits":{"rates":[{"unit":"requests","per":"hour","limit":1}]},"models"`, 1),
			path: "providers[0].limits.rates[0].per", reason: "must be second or minute",
		},
		{
			name: "provider request rate limit",
			body: strings.Replace(configPutFixture, `"keep"},"models"`, `"keep"},"limits":{"rates":[{"unit":"requests","per":"minute","limit":1000001}]},"models"`, 1),
			path: "providers[0].limits.rates[0].limit", reason: "must be an integer from 1 through 1000000",
		},
		{
			name: "provider token rate limit",
			body: strings.Replace(configPutFixture, `"keep"},"models"`, `"keep"},"limits":{"rates":[{"unit":"tokens","per":"minute","limit":1000000001}]},"models"`, 1),
			path: "providers[0].limits.rates[0].limit", reason: "must be an integer from 1 through 1000000000",
		},
		{
			name: "provider too many rates",
			body: strings.Replace(configPutFixture, `"keep"},"models"`, `"keep"},"limits":{"rates":[{"unit":"requests","per":"minute","limit":1},{"unit":"tokens","per":"minute","limit":1},{"unit":"requests","per":"second","limit":1},{"unit":"tokens","per":"second","limit":1},{"unit":"requests","per":"minute","limit":2}]},"models"`, 1),
			path: "providers[0].limits.rates[4]", reason: "too many rates",
		},
		{
			name: "provider duplicate rate",
			body: strings.Replace(configPutFixture, `"keep"},"models"`, `"keep"},"limits":{"rates":[{"unit":"requests","per":"minute","limit":1},{"unit":"requests","per":"minute","limit":2}]},"models"`, 1),
			path: "providers[0].limits.rates[1]", reason: "duplicate rate rule",
		},
		{
			name: "model concurrency zero",
			body: strings.Replace(configPutFixture, `{"model":"m"}`, `{"model":"m","limits":{"concurrency":0}}`, 1),
			path: "providers[0].models[0].limits.concurrency", reason: "must be an integer from 1 through 1024",
		},
		{
			name: "model rate missing per",
			body: strings.Replace(configPutFixture, `{"model":"m"}`, `{"model":"m","limits":{"rates":[{"unit":"requests","limit":1}]}}`, 1),
			path: "request.providers[0].models[0].limits.rates[0].per", reason: "required field",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			h := NewConfigurationHandler(staticSource{snap: staticSnapshot()}, "control-token", "127.0.0.1:8788", nil, ConfigurationAPI{
				Put: func(context.Context, ConfigUpdate) (ConfigResult, error) {
					calls++
					return ConfigResult{Revision: "next", Warnings: []string{}}, nil
				},
			})
			w := c2ControlRequest(h, "PUT", "/api/v3/config", tc.body)
			if w.Code != 400 || calls != 0 {
				t.Fatalf("status=%d calls=%d body=%s", w.Code, calls, w.Body.String())
			}
			var e struct {
				Error struct{ Path, Reason string }
			}
			if json.Unmarshal(w.Body.Bytes(), &e) != nil || e.Error.Path != tc.path || e.Error.Reason != tc.reason {
				t.Fatalf("want %s %q, got %s", tc.path, tc.reason, w.Body.String())
			}
		})
	}
}

// The AMD display cap is presence-sensitive on PUT: absent keeps the saved
// value, zero is the clear sentinel that must reach the mutation unchanged, and
// positive values are carried as-is.
func TestConfigPUTAmdDailyPtsLimitPresenceReachesMutation(t *testing.T) {
	cases := []struct {
		name string
		body string
		want *int
	}{
		{"omitted", configPutFixture, nil},
		{"clear", strings.Replace(configPutFixture, `"keep"},"models"`, `"keep"},"amd_daily_pts_limit":0,"models"`, 1), intPtr(0)},
		{"minimum", strings.Replace(configPutFixture, `"keep"},"models"`, `"keep"},"amd_daily_pts_limit":1,"models"`, 1), intPtr(1)},
		{"maximum", strings.Replace(configPutFixture, `"keep"},"models"`, `"keep"},"amd_daily_pts_limit":1000000,"models"`, 1), intPtr(1000000)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var got ConfigUpdate
			h := NewConfigurationHandler(staticSource{snap: staticSnapshot()}, "control-token", "127.0.0.1:8788", nil, ConfigurationAPI{
				Put: func(_ context.Context, in ConfigUpdate) (ConfigResult, error) {
					got = in
					return ConfigResult{Revision: "next", Warnings: []string{}}, nil
				},
			})
			w := c2ControlRequest(h, "PUT", "/api/v3/config", tc.body)
			if w.Code != 200 {
				t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
			}
			gotLimit := got.Providers[0].AmdDailyPtsLimit
			if tc.want == nil {
				if gotLimit != nil {
					t.Fatalf("omitted cap became present: %v", gotLimit)
				}
				return
			}
			if gotLimit == nil || *gotLimit != *tc.want {
				t.Fatalf("cap = %v, want %d", gotLimit, *tc.want)
			}
		})
	}
}

// The control boundary owns the clear sentinel and the display-cap bounds; a
// rejected value must never reach the mutation.
func TestConfigPUTAmdDailyPtsLimitValidation(t *testing.T) {
	for _, tc := range []struct {
		name, body, path, reason string
	}{
		{
			name: "negative",
			body: strings.Replace(configPutFixture, `"keep"},"models"`, `"keep"},"amd_daily_pts_limit":-1,"models"`, 1),
			path: "providers[0].amd_daily_pts_limit", reason: "must be an integer from 1 through 1000000",
		},
		{
			name: "above maximum",
			body: strings.Replace(configPutFixture, `"keep"},"models"`, `"keep"},"amd_daily_pts_limit":1000001,"models"`, 1),
			path: "providers[0].amd_daily_pts_limit", reason: "must be an integer from 1 through 1000000",
		},
		{
			name: "integer overflow",
			body: strings.Replace(configPutFixture, `"keep"},"models"`, `"keep"},"amd_daily_pts_limit":9223372036854775808,"models"`, 1),
			path: "request.providers[0].amd_daily_pts_limit", reason: "invalid field type",
		},
		{
			name: "fraction",
			body: strings.Replace(configPutFixture, `"keep"},"models"`, `"keep"},"amd_daily_pts_limit":1.5,"models"`, 1),
			path: "request.providers[0].amd_daily_pts_limit", reason: "invalid field type",
		},
		{
			name: "string",
			body: strings.Replace(configPutFixture, `"keep"},"models"`, `"keep"},"amd_daily_pts_limit":"5","models"`, 1),
			path: "request.providers[0].amd_daily_pts_limit", reason: "invalid field type",
		},
		{
			name: "null",
			body: strings.Replace(configPutFixture, `"keep"},"models"`, `"keep"},"amd_daily_pts_limit":null,"models"`, 1),
			path: "request.providers[0].amd_daily_pts_limit", reason: "null is not permitted",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			h := NewConfigurationHandler(staticSource{snap: staticSnapshot()}, "control-token", "127.0.0.1:8788", nil, ConfigurationAPI{
				Put: func(context.Context, ConfigUpdate) (ConfigResult, error) {
					calls++
					return ConfigResult{}, nil
				},
			})
			w := c2ControlRequest(h, "PUT", "/api/v3/config", tc.body)
			if w.Code != 400 || calls != 0 {
				t.Fatalf("status=%d calls=%d body=%s", w.Code, calls, w.Body.String())
			}
			var e struct {
				Error struct{ Path, Reason string }
			}
			if json.Unmarshal(w.Body.Bytes(), &e) != nil || e.Error.Path != tc.path || e.Error.Reason != tc.reason {
				t.Fatalf("want %s %q, got %s", tc.path, tc.reason, w.Body.String())
			}
		})
	}
}

func TestConfigPUTMaxConcurrentPresenceReachesMutation(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want *int
	}{
		{"omitted", configPutFixture, nil},
		{"value", strings.Replace(configPutFixture, `"base_revision":"rev"`, `"base_revision":"rev","max_concurrent_requests":16`, 1), intPtr(16)},
		{"default", strings.Replace(configPutFixture, `"base_revision":"rev"`, `"base_revision":"rev","max_concurrent_requests":32`, 1), intPtr(32)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got ConfigUpdate
			h := NewConfigurationHandler(staticSource{snap: staticSnapshot()}, "control-token", "127.0.0.1:8788", nil, ConfigurationAPI{
				Put: func(_ context.Context, in ConfigUpdate) (ConfigResult, error) {
					got = in
					return ConfigResult{Revision: "next", Warnings: []string{}}, nil
				},
			})
			w := c2ControlRequest(h, "PUT", "/api/v3/config", tc.body)
			if w.Code != 200 {
				t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
			}
			if tc.want == nil {
				if got.MaxConcurrentRequests != nil {
					t.Fatal("omitted max became present")
				}
				return
			}
			if got.MaxConcurrentRequests == nil || *got.MaxConcurrentRequests != *tc.want {
				t.Fatalf("max = %v, want %d", got.MaxConcurrentRequests, *tc.want)
			}
			if *tc.want == 16 && !strings.Contains(tc.body, `"max_concurrent_requests":16`) {
				t.Fatal("test fixture did not carry the exact value")
			}
		})
	}
}

func TestConfigPUTMaxConcurrentValidation(t *testing.T) {
	for _, tc := range []struct {
		name, body, path, reason string
	}{
		{"zero", `{"router_version":6,"base_revision":"rev","max_concurrent_requests":0,"models":[],"providers":[],"links":[]}`, "max_concurrent_requests", "must be an integer from 1 through 128"},
		{"above maximum", `{"router_version":6,"base_revision":"rev","max_concurrent_requests":129,"models":[],"providers":[],"links":[]}`, "max_concurrent_requests", "must be an integer from 1 through 128"},
		{"null", `{"router_version":6,"base_revision":"rev","max_concurrent_requests":null,"models":[],"providers":[],"links":[]}`, "request.max_concurrent_requests", "null is not permitted"},
		{"string", `{"router_version":6,"base_revision":"rev","max_concurrent_requests":"32","models":[],"providers":[],"links":[]}`, "request.max_concurrent_requests", "invalid field type"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			h := NewConfigurationHandler(staticSource{snap: staticSnapshot()}, "control-token", "127.0.0.1:8788", nil, ConfigurationAPI{
				Put: func(context.Context, ConfigUpdate) (ConfigResult, error) {
					calls++
					return ConfigResult{}, nil
				},
			})
			w := c2ControlRequest(h, "PUT", "/api/v3/config", tc.body)
			if w.Code != 400 || calls != 0 {
				t.Fatalf("status=%d calls=%d body=%s", w.Code, calls, w.Body.String())
			}
			var e struct {
				Error struct{ Path, Reason string }
			}
			if json.Unmarshal(w.Body.Bytes(), &e) != nil || e.Error.Path != tc.path || e.Error.Reason != tc.reason {
				t.Fatalf("want %s %q, got %s", tc.path, tc.reason, w.Body.String())
			}
		})
	}
}
