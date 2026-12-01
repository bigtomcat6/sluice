package integration

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"sluice/internal/credentials"
	"sluice/internal/protocol"
	"sluice/internal/quota"
)

type quotaFixtureTransport struct {
	delegate http.RoundTripper
	calls    atomic.Int32
}

func (tr *quotaFixtureTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Host != "opencode.ai" && r.URL.Host != "api.commandcode.ai" {
		return tr.delegate.RoundTrip(r)
	}
	if r.Method != "GET" || r.URL.Scheme != "https" {
		return nil, fmt.Errorf("quota attempted a non-read request")
	}
	tr.calls.Add(1)
	body := ""
	switch r.URL.Host + r.URL.Path {
	case "opencode.ai/zen/go/v1/usage":
		percent := 25
		switch r.Header.Get("Authorization") {
		case "Bearer QUOTA_FAKE_KEY_GO_A":
		case "Bearer QUOTA_FAKE_KEY_GO_B":
			percent = 60
		default:
			return nil, fmt.Errorf("wrong synthetic Go credential")
		}
		body = fmt.Sprintf(`{"usage":{"rolling":{"percent":%d,"status":"ok","resetsAt":"2026-10-28T00:00:00Z"},"weekly":{"percent":50,"status":"ok","resetsAt":"2026-10-29T00:00:00Z"},"monthly":{"percent":0,"status":"ok","resetsAt":"2026-11-01T00:00:00Z"}}}`, percent)
	case "api.commandcode.ai/alpha/billing/credits":
		if r.Header.Get("Authorization") != "Bearer QUOTA_FAKE_KEY_CC" {
			return nil, fmt.Errorf("wrong synthetic CommandCode credential")
		}
		body = `{"credits":{"monthlyCredits":5.25,"purchasedCredits":0,"freeCredits":1},"windowLimits":{"fiveHour":{"used":3,"cap":12,"resetAt":1793145600000},"weekly":{"used":7,"cap":35,"resetAt":1793404800000}}}`
	case "api.commandcode.ai/alpha/billing/subscriptions":
		body = `{"success":true,"data":{"planId":"individual-goat-monthly","status":"active","currentPeriodEnd":1796083200000}}`
	default:
		return nil, fmt.Errorf("unexpected quota path")
	}
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
}

func TestQuotaThroughRunningCoreUsesSavedCredentialsAndCache(t *testing.T) {
	f := newConfiguredCoreFixture(t, hotConfigTemplate)
	wire := &quotaFixtureTransport{delegate: http.DefaultTransport}
	http.DefaultTransport = wire
	_, stop := startConfiguredCore(t, f)
	defer stop()
	doc, err := credentials.ReadRouter(filepath.Join(f.StateDir, "router.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []credentials.RouterProvider{
		{ID: "quota-go", BaseURL: "https://opencode.ai/zen/go/v1", Protocol: protocol.OpenAIChat, Auth: credentials.RouterAuth{Type: "api", Key: "QUOTA_FAKE_KEY_GO_A"}, Models: []credentials.RouterProviderModel{{Model: doc.Models[0].ID}}},
		{ID: "quota-cc", BaseURL: "https://api.commandcode.ai/provider/v1", Protocol: protocol.OpenAIChat, Auth: credentials.RouterAuth{Type: "api", Key: "QUOTA_FAKE_KEY_CC"}, Models: []credentials.RouterProviderModel{{Model: doc.Models[0].ID}}},
	} {
		doc.Providers = append(doc.Providers, p)
	}
	applied := c2Put(t, f, doc)
	get := func(method, path string) quota.Report {
		t.Helper()
		status, raw, err := c2HTTP(f, method, path, nil)
		var got quota.Report
		if err != nil || status != 200 || json.Unmarshal(raw, &got) != nil {
			t.Fatalf("%s %s =%d %v %s", method, path, status, err, raw)
		}
		if got.ConfigRevision != applied.Revision || got.Status != "ready" || got.UpdatedAt == nil {
			t.Fatalf("unconfirmed quota %+v", got)
		}
		if strings.Contains(string(raw), "QUOTA_FAKE_KEY") {
			t.Fatal("credential leaked in quota")
		}
		return got
	}
	goQuota := get("GET", "/api/v3/providers/quota-go/quota")
	if len(goQuota.Windows) != 3 || *goQuota.Windows[0].UsedPercent != 25 || goQuota.Windows[2].ResetsAt != nil {
		t.Fatalf("Go quota %+v", goQuota)
	}
	cc := get("GET", "/api/v3/providers/quota-cc/quota")
	if len(cc.Balances) != 3 || cc.Balances[0].Remaining == nil || *cc.Balances[0].Remaining != 5.25 || cc.Plan == nil || cc.Plan.ID != "individual-goat-monthly" {
		t.Fatalf("CC quota %+v", cc)
	}
	get("GET", "/api/v3/providers/quota-go/quota")
	get("POST", "/api/v3/providers/quota-cc/quota/refresh")
	if wire.calls.Load() != 3 {
		t.Fatalf("cache bypassed: %d billing calls", wire.calls.Load())
	}
	doc.Providers[len(doc.Providers)-2].Auth.Key = "QUOTA_FAKE_KEY_GO_B"
	applied = c2Put(t, f, doc)
	rotated := get("GET", "/api/v3/providers/quota-go/quota")
	if *rotated.Windows[0].UsedPercent != 60 || wire.calls.Load() != 4 {
		t.Fatalf("old key's quota survived rotation %+v", rotated)
	}
	status, _, err := c2HTTP(f, "GET", "/api/v3/providers/deleted/quota", nil)
	if err != nil || status != 404 || wire.calls.Load() != 4 {
		t.Fatalf("missing provider=%d err=%v calls=%d", status, err, wire.calls.Load())
	}
	routerPath := filepath.Join(f.StateDir, "router.json")
	saved, err := credentials.ReadRouter(routerPath)
	if err != nil {
		t.Fatalf("saved router unreadable: %v", err)
	}
	var savedKey string
	for _, p := range saved.Providers {
		if p.ID == "quota-go" {
			savedKey = p.Auth.Key
			break
		}
	}
	raw, err := os.ReadFile(routerPath)
	if err != nil {
		t.Fatal(err)
	}
	if savedKey != "QUOTA_FAKE_KEY_GO_B" || saved.KeyProtection == nil || !bytes.Contains(raw, []byte(`"key_enc"`)) {
		t.Fatal("saved fixture key missing or unprotected")
	}
	if bytes.Contains(raw, []byte("QUOTA_FAKE_KEY_GO_B")) {
		t.Fatal("saved fixture key is plaintext")
	}
}
