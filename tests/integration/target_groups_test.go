// Target-group end-to-end coverage. Every test owns an isolated temp
// config/state tree, synthetic provider credentials and a local fake upstream;
// no real provider, user configuration or GUI state is read or written.
package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"sluice/internal/app"
	"sluice/internal/control"
	"sluice/internal/credentials"
	"sluice/internal/platform"
	"sluice/internal/targetgroup"
)

const tgCoreTOML = `schema_version = 3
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

func tgCore(t *testing.T, group targetgroup.Group, routes []string, seed map[string]string) *configuredCoreFixture {
	t.Helper()
	f := newConfiguredCoreFixture(t, tgCoreTOML)
	tgAttachGroup(t, f, group, routes, seed)
	return f
}

func tgAttachGroup(t *testing.T, f *configuredCoreFixture, group targetgroup.Group, routes []string, seed map[string]string) {
	t.Helper()
	path := filepath.Join(f.StateDir, "router.json")
	doc := scenarioLegacyRouter(t, f.StateDir, 2)
	groups := []targetgroup.Group{group}
	doc.TargetGroups = &groups
	byID := map[string]bool{}
	for _, id := range routes {
		byID[id] = true
	}
	for i := range doc.Links {
		if byID[doc.Links[i].ID] {
			id := group.ID
			doc.Links[i].TargetGroup = &id
		}
	}
	if _, err := credentials.WriteRouter(path, doc); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(f.StateDir, platform.DatabaseName)
	for route, provider := range seed {
		seedEndpointSelection(t, dbPath, route, provider)
	}
}

func tgSetClock(t *testing.T, f *configuredCoreFixture, at time.Time) {
	t.Helper()
	path := filepath.Join(f.StateDir, "test-clock")
	if err := os.WriteFile(path, []byte(at.UTC().Format(time.RFC3339Nano)), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ROUTER_TEST_INSTANCE", "1")
	t.Setenv("ROUTER_TEST_CLOCK_FILE", path)
}

func tgGroup(rules ...targetgroup.Rule) targetgroup.Group {
	if rules == nil {
		rules = []targetgroup.Rule{}
	}
	return targetgroup.Group{
		ID:            "auto",
		Name:          "synthetic automatic target",
		Timezone:      "UTC",
		Members:       []string{"a", "b", "c"},
		Rules:         rules,
		DefaultTarget: "b",
	}
}

func tgAllDayTarget(target string) targetgroup.Rule {
	return targetgroup.Rule{ID: "all-day", When: targetgroup.Condition{Time: &targetgroup.TimeCondition{Start: "00:00", End: "24:00"}}, Target: target}
}

func tgWaitEndpointCount(t *testing.T, f *configuredCoreFixture, want int) {
	t.Helper()
	deadline := time.Now().Add(waitBudget(6 * time.Second))
	for time.Now().Before(deadline) {
		if len(configuredSnapshot(t, f, 3).Endpoints) == want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("snapshot endpoint count never became %d", want)
}

func tgWaitUntil(t *testing.T, at time.Time) {
	t.Helper()
	if wait := time.Until(at); wait > 0 {
		time.Sleep(wait)
		return
	}
	if time.Since(at) > 10*time.Second {
		t.Fatalf("refusing to continue %.1fs after the captured boundary", time.Since(at).Seconds())
	}
}

func tgPostRaw(base, session, body string) (int, string, error) {
	req, err := http.NewRequest("POST", base+"/v1/chat/completions", strings.NewReader(body))
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Session-ID", session)
	req.Header.Set("Authorization", "Bearer "+t16DataToken)
	client := &http.Client{Transport: &http.Transport{Proxy: nil}, Timeout: waitBudget(60 * time.Second)}
	defer client.CloseIdleConnections()
	resp, err := client.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw), err
}

func tgPost(t *testing.T, base, session, model string, messages ...map[string]string) (int, string) {
	t.Helper()
	encoded, err := json.Marshal(messages)
	if err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`{"model":%q,"messages":%s}`, model, encoded)
	code, text, err := tgPostRaw(base, session, body)
	if err != nil {
		t.Fatal(err)
	}
	return code, text
}

type tgGateReader struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
	data    []byte
	off     int
}

func (g *tgGateReader) Read(p []byte) (int, error) {
	g.once.Do(func() {
		close(g.entered)
		<-g.release
	})
	if g.off >= len(g.data) {
		return 0, io.EOF
	}
	n := copy(p, g.data[g.off:])
	g.off += n
	return n, nil
}

func tgConfig(t *testing.T, f *configuredCoreFixture) control.ConfigDocument {
	t.Helper()
	req, _ := http.NewRequest("GET", "http://"+f.ControlAddr+"/api/v3/config", nil)
	req.Header.Set("Authorization", "Bearer "+t16ControlToken)
	resp, err := f.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("config GET status=%d err=%v", resp.StatusCode, err)
	}
	var doc control.ConfigDocument
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	return doc
}

func tgPutAuth(in control.ConfigAuth) credentials.RouterAuth {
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

func tgPutBody(doc control.ConfigDocument, groups *[]targetgroup.Group) ([]byte, error) {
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
			Auth: tgPutAuth(p.Auth), Models: models, OpenRouterQuantizations: p.OpenRouterQuantizations,
		})
	}
	payload := map[string]any{
		"base_revision": doc.Revision,
		"models":        models,
		"providers":     providers,
		"links":         doc.Links,
	}
	if groups != nil {
		payload["target_groups"] = *groups
	}
	return json.Marshal(payload)
}

func tgPutConfig(t *testing.T, f *configuredCoreFixture, doc control.ConfigDocument, groups *[]targetgroup.Group) (int, string) {
	t.Helper()
	body, err := tgPutBody(doc, groups)
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest("PUT", "http://"+f.ControlAddr+"/api/v3/config", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+t16ControlToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := f.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(raw)
}

func tgRunUse(t *testing.T, f *configuredCoreFixture, provider, endpoint string) (control.SelectionResult, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), waitBudget(8*time.Second))
	defer cancel()
	var out, errout bytes.Buffer
	code := app.Run(ctx, []string{"--config", f.ConfigPath, "--state-dir", f.StateDir, "use", provider, "--endpoint", endpoint, "--json"}, &out, &errout)
	if code != 0 {
		t.Fatalf("use exit=%d stderr=%s", code, errout.String())
	}
	var result control.SelectionResult
	if err := json.Unmarshal(out.Bytes(), &result); err != nil {
		t.Fatalf("use JSON: %v (%s)", err, out.String())
	}
	return result, out.String() + errout.String()
}

func tgAttemptLabels(f *configuredCoreFixture) []string {
	records := f.spy.records()
	out := make([]string, 0, len(records))
	for _, record := range records {
		out = append(out, record.host)
	}
	return out
}

func tgAssertAttempts(t *testing.T, f *configuredCoreFixture, want ...string) {
	t.Helper()
	got := tgAttemptLabels(f)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("upstream attempts=%v want=%v (no retry/fallback)", got, want)
	}
}

// A single stable build model follows the group at a real wall-clock boundary:
// a frozen in-flight request stays on the old provider, a new user turn follows
// the new provider, restart re-evaluates the current time without replay, and a
// manual same-provider exit only changes build while review keeps its group.
func mustInt64(t *testing.T, value string) int64 {
	t.Helper()
	var out int64
	if _, err := fmt.Sscan(value, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// Continuations keep the previous provider until the provider's existing TTL is
// exceeded, then follow the current group target. The group change is an accepted
// whole-config PUT; all request attempts stay on provider a or b exactly once.
