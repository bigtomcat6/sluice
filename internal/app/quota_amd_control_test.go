package app

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"sluice/internal/credentials"
	"sluice/internal/quota"
	"sluice/internal/routepolicy"
)

const amdQuotaControlBase = "https://developer.amd.com.cn/radeon/api/v1"

func amdQuotaControlReply(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}
}

// TestAMDQuotaCapRevisionReuseThroughControl drives the published configuration
// and the real quota service together. A cap-only PUT publishes a new revision
// without changing the vendor snapshot, so the AMD read must be reused and the
// returned report must carry the new revision. A changed key or provider is a
// different identity and must start a new read without inheriting old rows.
func TestAMDQuotaCapRevisionReuseThroughControl(t *testing.T) {
	const (
		firstKey  = "INFERENCE-KEY-ORIGINAL"
		secondKey = "AMD-SECOND-ACCOUNT-KEY"
	)
	f := newQuotaAuthFixture(t, func(doc *credentials.RouterDocument) {
		doc.Providers[0].BaseURL = amdQuotaControlBase
		doc.Providers[0].Auth = credentials.RouterAuth{Type: credentials.AuthTypeEnv, Env: "TASK5_OD_KEY"}
		doc.Providers[0].Models = []credentials.RouterProviderModel{{Model: "large", Upstream: "amd/large"}}
		doc.Links[0].Route = []routepolicy.Card{{Provider: "od"}}
	})

	var (
		mu     sync.Mutex
		tokens []string
		calls  atomic.Int32
	)
	fake := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != amdQuotaControlBase+"/usage" {
			t.Errorf("endpoint = %s", r.URL)
		}
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		mu.Lock()
		tokens = append(tokens, token)
		mu.Unlock()
		calls.Add(1)
		if token == secondKey {
			return amdQuotaControlReply(503, `{"error":"private-vendor-prose","key":"`+secondKey+`"}`), nil
		}
		return amdQuotaControlReply(200, `{"daily_cost_used_usd":0.25,"daily_cost_limit_usd":5,"daily_cost_remaining_usd":4.75,"daily_reset_at":"2026-11-21T00:00:00Z","by_model":[{"model":"m","requests":2,"total_tokens":30,"cost":0.25}]}`), nil
	})
	previous := http.DefaultTransport
	http.DefaultTransport = fake
	t.Cleanup(func() { http.DefaultTransport = previous })
	// quota.New captures the current default transport, so the fake must be
	// installed before the service is built.
	query := quotaForControl(f.runtime, quota.New().Get)

	published := func() string {
		t.Helper()
		return f.runtime.Load().Revision()
	}
	read := func(provider string) quota.Report {
		t.Helper()
		report, err := query(context.Background(), provider, false)
		if err != nil {
			t.Fatalf("quota read: %v", err)
		}
		if report.ConfigRevision != published() {
			t.Fatalf("report revision = %q, published = %q", report.ConfigRevision, published())
		}
		return report
	}

	firstRevision := published()
	initial := read("od")
	if calls.Load() != 1 || initial.Status != "ready" || len(initial.Windows) != 1 ||
		initial.Windows[0].LimitSource != "" || initial.Windows[0].Limit == nil || *initial.Windows[0].Limit != 5 {
		t.Fatalf("initial = %+v calls=%d", initial, calls.Load())
	}

	f.put(t, func(doc *credentials.RouterDocument) {
		doc.Providers[0].AmdDailyPtsLimit = routerLimitIntPtr(2)
	})
	if published() == firstRevision {
		t.Fatal("cap-only PUT did not publish a new revision")
	}
	two := read("od")
	if calls.Load() != 1 || two.Windows[0].LimitSource != "local" ||
		two.Windows[0].Limit == nil || *two.Windows[0].Limit != 2 ||
		two.Windows[0].Remaining == nil || *two.Windows[0].Remaining != 1.75 ||
		two.Windows[0].UsedPercent == nil || *two.Windows[0].UsedPercent != 12.5 {
		t.Fatalf("cap update = %+v calls=%d", two, calls.Load())
	}

	f.put(t, func(doc *credentials.RouterDocument) {
		doc.Providers[0].AmdDailyPtsLimit = routerLimitIntPtr(1)
	})
	one := read("od")
	if calls.Load() != 1 || one.Windows[0].LimitSource != "local" ||
		one.Windows[0].Limit == nil || *one.Windows[0].Limit != 1 ||
		one.Windows[0].Remaining == nil || *one.Windows[0].Remaining != 0.75 {
		t.Fatalf("second cap update = %+v calls=%d", one, calls.Load())
	}

	// A rotated key behind the same reference is a different account. Its
	// failed vendor read must start a new fetch and surface no old rows.
	f.setKey("TASK5_OD_KEY", secondKey)
	rotated := read("od")
	if calls.Load() != 2 || rotated.Status != "unavailable" || rotated.ErrorCode != "upstream_error" ||
		len(rotated.Windows) != 0 || len(rotated.Balances) != 0 || rotated.UpdatedAt != nil {
		t.Fatalf("rotated key = %+v calls=%d", rotated, calls.Load())
	}
	encoded, _ := json.Marshal(rotated)
	if strings.Contains(string(encoded), secondKey) || strings.Contains(string(encoded), "private-vendor-prose") {
		t.Fatalf("rotated key leaked vendor data: %s", encoded)
	}

	// Restoring the first account reuses its still-fresh entry, not a failure.
	f.setKey("TASK5_OD_KEY", firstKey)
	restored := read("od")
	if calls.Load() != 2 || restored.Status != "ready" || len(restored.Windows) != 1 ||
		restored.Windows[0].Limit == nil || *restored.Windows[0].Limit != 1 {
		t.Fatalf("restored account = %+v calls=%d", restored, calls.Load())
	}

	// A renamed provider is a different cache identity even though the source
	// and key stay the same, so it cannot inherit the prior provider's rows.
	f.put(t, func(doc *credentials.RouterDocument) {
		doc.Providers[0].ID = "amd-two"
		doc.Links[0].Route = []routepolicy.Card{{Provider: "amd-two"}}
	})
	if _, err := query(context.Background(), "od", false); err == nil {
		t.Fatal("removed provider was still readable")
	}
	renamed := read("amd-two")
	if calls.Load() != 3 || renamed.Status != "ready" ||
		renamed.Windows[0].Limit == nil || *renamed.Windows[0].Limit != 1 {
		t.Fatalf("renamed provider = %+v calls=%d", renamed, calls.Load())
	}

	mu.Lock()
	seen := append([]string(nil), tokens...)
	mu.Unlock()
	want := []string{firstKey, secondKey, firstKey}
	if len(seen) != len(want) {
		t.Fatalf("authorizations = %q", seen)
	}
	for i := range want {
		if seen[i] != want[i] {
			t.Fatalf("authorizations = %q, want %q", seen, want)
		}
	}
}
