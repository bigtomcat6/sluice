// Version 5 routing-policy end-to-end coverage. Every test owns an isolated
// temp config/state tree, synthetic provider credentials and a local fake
// upstream; no real provider, user configuration or GUI state is read or
// written.
package integration

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sluice/internal/control"
	"sluice/internal/credentials"
	"sluice/internal/platform"
	"sluice/internal/routepolicy"
	"sluice/internal/store"
	"sluice/internal/targetgroup"
)

const rpCoreTOML = `schema_version = 3
[server]
data_addr = "127.0.0.1:8787"
control_addr = "127.0.0.1:8788"
[endpoints.deepseek]
model = "deepseek-v4.1-flash"
path_prefix = "/deepseek"
[endpoints.build]
model = "deepseek-v4.1-flash"
path_prefix = "/build"
[endpoints.review]
model = "deepseek-v4.1-flash"
path_prefix = "/review"
`

func rpSetClock(t *testing.T, f *configuredCoreFixture, at time.Time) {
	t.Helper()
	path := filepath.Join(f.StateDir, "test-clock")
	if err := os.WriteFile(path, []byte(at.UTC().Format(time.RFC3339Nano)), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ROUTER_TEST_INSTANCE", "1")
	t.Setenv("ROUTER_TEST_CLOCK_FILE", path)
}

func rpPost(t *testing.T, base, session, model string, messages ...map[string]string) (int, string) {
	t.Helper()
	encoded, err := json.Marshal(messages)
	if err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`{"model":%q,"messages":%s}`, model, encoded)
	req, err := http.NewRequest("POST", base+"/v1/chat/completions", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Session-ID", session)
	req.Header.Set("Authorization", "Bearer "+t16DataToken)
	client := &http.Client{Transport: &http.Transport{Proxy: nil}, Timeout: waitBudget(30 * time.Second)}
	defer client.CloseIdleConnections()
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

func rpControl(t *testing.T, f *configuredCoreFixture, method, path, body string) (int, []byte) {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, "http://"+f.ControlAddr+path, reader)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+t16ControlToken)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := f.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, raw
}

func rpWaitCurrent(t *testing.T, f *configuredCoreFixture, endpoint, provider string) control.SelectionSummary {
	t.Helper()
	deadline := time.Now().Add(waitBudget(6 * time.Second))
	var last control.SelectionSummary
	for time.Now().Before(deadline) {
		s := configuredSnapshot(t, f, 3)
		for _, selection := range s.Selections {
			if selection.Endpoint == endpoint {
				last = selection
				if selection.Current == provider {
					return selection
				}
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("selection %s did not settle on %s: %+v", endpoint, provider, last)
	return control.SelectionSummary{}
}

func rpConfig(t *testing.T, f *configuredCoreFixture) control.ConfigDocument {
	t.Helper()
	status, raw := rpControl(t, f, "GET", "/api/v3/config", "")
	if status != 200 {
		t.Fatalf("config GET status=%d body=%s", status, raw)
	}
	var doc control.ConfigDocument
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	return doc
}

func rpPutAuth(in control.ConfigAuth) credentials.RouterAuth {
	switch in.Type {
	case credentials.AuthTypeAPI:
		return credentials.RouterAuth{Type: "keep"}
	case credentials.AuthTypeEnv:
		return credentials.RouterAuth{Type: credentials.AuthTypeEnv, Env: in.Env}
	case credentials.AuthTypeOpenCode:
		return credentials.RouterAuth{Type: credentials.AuthTypeOpenCode, Ref: in.Ref}
	default:
		return credentials.RouterAuth{Type: in.Type}
	}
}

func rpConfigUpdateBody(t *testing.T, doc control.ConfigDocument, mutate func(*credentials.RouterLink)) []byte {
	t.Helper()
	models := make([]credentials.RouterModel, 0, len(doc.Models))
	for _, m := range doc.Models {
		models = append(models, credentials.RouterModel{ID: m.ID, Name: m.Name, ContextLimit: m.ContextLimit, OutputLimit: m.OutputLimit, Thinking: m.Thinking})
	}
	providers := make([]credentials.RouterProvider, 0, len(doc.Providers))
	for _, p := range doc.Providers {
		ttl := p.CacheTTLSeconds
		models := make([]credentials.RouterProviderModel, len(p.Models))
		for i, m := range p.Models {
			models[i] = credentials.RouterProviderModel{Model: m.Model, Upstream: m.Upstream}
		}
		providers = append(providers, credentials.RouterProvider{
			ID: p.ID, Name: p.Name, Preset: p.Preset, BaseURL: p.BaseURL, CacheTTLSeconds: &ttl,
			Auth: rpPutAuth(p.Auth), Protocol: p.Protocol, Models: models, OpenRouterQuantizations: p.OpenRouterQuantizations,
		})
	}
	links := append([]credentials.RouterLink(nil), doc.Links...)
	if mutate != nil {
		for i := range links {
			mutate(&links[i])
		}
	}
	update := control.ConfigUpdate{RouterVersion: doc.RouterVersion, BaseRevision: doc.Revision, Models: models, Providers: providers, Links: links, Schedules: &doc.Schedules, Groups: &doc.Groups}
	raw, err := json.Marshal(update)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func rpPutConfig(t *testing.T, f *configuredCoreFixture, body []byte) {
	t.Helper()
	status, raw := rpControl(t, f, "PUT", "/api/v3/config", string(body))
	if status != 200 {
		t.Fatalf("config PUT status=%d body=%s", status, raw)
	}
}

// TestLoadToleratesMissingProviderInRoute simulates an external edit that
// removes a provider while the v5 route still names it. Startup must keep the
// structural document and the coordinator must fall through to b; the save
// path must still reject the dangling reference.
func TestLoadToleratesMissingProviderInRoute(t *testing.T) {
	f := newConfiguredCoreFixture(t, hotConfigTemplate)
	_, stop := startConfiguredCore(t, f)
	stop()
	path := filepath.Join(f.StateDir, "router.json")
	doc, err := credentials.ReadRouter(path)
	if err != nil {
		t.Fatal(err)
	}
	doc.Links[0].Route = []routepolicy.Card{{Provider: "missing"}, {Provider: "b"}}
	doc.Links[0].Attempts = 2
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}

	_, stop = startConfiguredCore(t, f)
	defer stop()
	deadline := time.Now().Add(waitBudget(6 * time.Second))
	var current string
	for time.Now().Before(deadline) {
		for _, selection := range configuredSnapshot(t, f).Selections {
			if selection.Endpoint == "deepseek" {
				current = selection.Current
			}
		}
		if current == "b" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if current != "b" {
		t.Fatalf("missing provider did not fall through to b: %q", current)
	}
	if len(f.spy.records()) != 0 {
		t.Fatalf("startup dispatched %d upstream requests", len(f.spy.records()))
	}

	// The strict save path still rejects the same document.
	_, err = credentials.WriteRouter(path, doc)
	var validation *credentials.RouterValidationError
	if !errors.As(err, &validation) || validation.Path != "links[0].route[0]" || validation.Reason != "unknown provider" {
		t.Fatalf("save accepted dangling provider: %v", err)
	}
}

func rpFindRequest(d store.RoutingSnapshotData, match func(store.TurnRequestRecord) bool) store.TurnRequestRecord {
	for _, request := range d.RecentRequests {
		if match(request) {
			return request
		}
	}
	return store.TurnRequestRecord{}
}

func rpAssertAttempts(t *testing.T, f *configuredCoreFixture, want ...string) {
	t.Helper()
	records := f.spy.records()
	got := make([]string, 0, len(records))
	for _, record := range records {
		got = append(got, record.host)
	}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("upstream attempts=%v want=%v", got, want)
	}
}

// TestRoutingPolicyV5EndToEnd starts from a version 4 document, verifies the
// startup conversion, exercises peak/off-peak plan changes, pins and unpins,
// raises attempts to 3, and proves a cooling provider is skipped without
// consuming an attempt.
func TestRoutingPolicyV5EndToEnd(t *testing.T) {
	f := newConfiguredCoreFixture(t, rpCoreTOML)
	routerPath := filepath.Join(f.StateDir, "router.json")
	doc := scenarioLegacyRouter(t, f.StateDir, 4)
	groupID := "auto"
	doc.TargetGroups = &[]targetgroup.Group{{
		ID: groupID, Name: "Auto", Timezone: "UTC", Members: []string{"a", "b", "c"},
		Rules: []targetgroup.Rule{{
			ID:     "peak",
			When:   targetgroup.Condition{Time: &targetgroup.TimeCondition{Start: "09:00", End: "12:00"}},
			Target: "a",
		}},
		DefaultTarget: "b",
	}}
	for i := range doc.Links {
		switch doc.Links[i].ID {
		case "build", "review":
			doc.Links[i].TargetGroup = &groupID
		}
		if doc.Links[i].ID == "build" {
			doc.Links[i].Failover = &credentials.RouterFailover{Enabled: true, Providers: []string{"a", "b", "c"}}
		}
	}
	if _, err := credentials.WriteRouter(routerPath, doc); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(f.StateDir, platform.DatabaseName)
	seedEndpointSelection(t, dbPath, "deepseek", "a")
	seedEndpointSelection(t, dbPath, "build", "b")
	seedEndpointSelection(t, dbPath, "review", "b")
	rpSetClock(t, f, time.Date(2026, 10, 26, 13, 0, 0, 0, time.UTC))
	base, stop := startConfiguredCore(t, f)
	defer stop()

	converted, err := credentials.ReadRouter(routerPath)
	if err != nil {
		t.Fatal(err)
	}
	if converted.Version != credentials.RouterVersionCurrent || len(converted.Schedules) == 0 || len(converted.Groups) == 0 {
		t.Fatalf("v4 document was not converted: %+v", converted)
	}
	backups, err := filepath.Glob(routerPath + ".v4-*.bak")
	if err != nil || len(backups) != 1 {
		t.Fatalf("conversion backup: %v %v", backups, err)
	}
	if _, err := os.Stat(filepath.Join(f.StateDir, credentials.ConversionReportName)); err != nil {
		t.Fatalf("conversion report: %v", err)
	}
	rpWaitCurrent(t, f, "build", "b")
	if code, body := rpPost(t, base, "rp-offpeak", "build", map[string]string{"role": "user", "content": "off peak"}); code != 200 {
		t.Fatalf("off-peak request status=%d body=%s", code, body)
	}
	rpAssertAttempts(t, f, "code.example.invalid")
	// Cross the schedule boundary inside the live Core: the coordinator and
	// admission must see the changed plan without a restart.
	rpSetClock(t, f, time.Date(2026, 10, 27, 9, 0, 1, 0, time.UTC))
	rpWaitCurrent(t, f, "build", "a")
	if code, body := rpPost(t, base, "rp-peak", "build", map[string]string{"role": "user", "content": "peak"}); code != 200 {
		t.Fatalf("peak request status=%d body=%s", code, body)
	}
	rpAssertAttempts(t, f, "code.example.invalid", "chat.example.invalid")

	status, body := rpControl(t, f, "POST", "/api/v3/endpoints/build/selection", `{"provider":"c"}`)
	if status != 200 {
		t.Fatalf("pin status=%d body=%s", status, body)
	}
	var pinReceipt control.SelectionResult
	if err := json.Unmarshal(body, &pinReceipt); err != nil || pinReceipt.Pin == nil || pinReceipt.Pin.Provider != "c" || pinReceipt.Pin.ExpiresAt == nil {
		t.Fatalf("pin receipt=%+v err=%v body=%s", pinReceipt, err, body)
	}
	rpWaitCurrent(t, f, "build", "c")
	if code, body := rpPost(t, base, "rp-pin", "build", map[string]string{"role": "user", "content": "pinned"}); code != 200 {
		t.Fatalf("pinned request status=%d body=%s", code, body)
	}
	rpAssertAttempts(t, f, "code.example.invalid", "chat.example.invalid", "review.example.invalid")

	status, body = rpControl(t, f, "DELETE", "/api/v3/endpoints/build/selection", "")
	if status != 200 {
		t.Fatalf("unpin status=%d body=%s", status, body)
	}
	var unpinReceipt control.SelectionResult
	if err := json.Unmarshal(body, &unpinReceipt); err != nil || unpinReceipt.Pin != nil || !unpinReceipt.Changed || unpinReceipt.Current != "a" {
		t.Fatalf("unpin receipt=%+v err=%v body=%s", unpinReceipt, err, body)
	}
	// Restarting after the DELETE proves the plan-order selection and the
	// absence of a durable pin survive without a second mutation.
	stop()
	base, stop = startConfiguredCore(t, f)
	defer stop()
	rpWaitCurrent(t, f, "build", "a")
	if code, body := rpPost(t, base, "rp-unpin", "build", map[string]string{"role": "user", "content": "unpinned"}); code != 200 {
		t.Fatalf("unpinned request status=%d body=%s", code, body)
	}
	rpAssertAttempts(t, f, "code.example.invalid", "chat.example.invalid", "review.example.invalid", "chat.example.invalid")

	cfg := rpConfig(t, f)
	rpPutConfig(t, f, rpConfigUpdateBody(t, cfg, func(link *credentials.RouterLink) {
		if link.ID == "build" {
			link.Attempts = 3
		}
	}))
	if got := rpConfig(t, f); got.Links[0].ID != "build" {
		t.Fatalf("config order changed: %+v", got.Links)
	}

	// Same live boundary coverage in the other direction before the cooling
	// request; no restart may be needed for a schedule-only change.
	rpSetClock(t, f, time.Date(2026, 10, 27, 13, 0, 0, 0, time.UTC))
	rpWaitCurrent(t, f, "build", "b")
	f.spy.mu.Lock()
	f.spy.failHost = "code.example.invalid"
	f.spy.mu.Unlock()
	if code, body := rpPost(t, base, "rp-match", "build", map[string]string{"role": "user", "content": "retry b"}); code != 200 {
		t.Fatalf("fallback request status=%d body=%s", code, body)
	}
	rpAssertAttempts(t, f, "code.example.invalid", "chat.example.invalid", "review.example.invalid", "chat.example.invalid", "code.example.invalid", "chat.example.invalid")
	durable := configuredDurable(t, f)
	last := rpFindRequest(durable, func(request store.TurnRequestRecord) bool { return request.AttemptCount == 2 })
	if last.AttemptCount != 2 {
		t.Fatalf("real fallback attempt count=%d", last.AttemptCount)
	}

	if code, body := rpPost(t, base, "rp-cooling", "build", map[string]string{"role": "user", "content": "skip cooling"}); code != 200 {
		t.Fatalf("cooling-skip request status=%d body=%s", code, body)
	}
	rpAssertAttempts(t, f, "code.example.invalid", "chat.example.invalid", "review.example.invalid", "chat.example.invalid", "code.example.invalid", "chat.example.invalid", "chat.example.invalid")
	durable = configuredDurable(t, f)
	last = rpFindRequest(durable, func(request store.TurnRequestRecord) bool {
		return strings.Contains(request.FailoverSkips, `"provider":"b"`)
	})
	if last.AttemptCount != 1 || !strings.Contains(last.FailoverSkips, `"provider":"b"`) {
		t.Fatalf("cooling skip consumed an attempt: %+v", last)
	}
	f.spy.mu.Lock()
	f.spy.failHost = ""
	f.spy.mu.Unlock()
}
