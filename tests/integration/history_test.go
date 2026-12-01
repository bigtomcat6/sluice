package integration

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sluice/internal/control"
	"sluice/internal/credentials"
	"sluice/internal/platform"
	"sluice/internal/targetgroup"
)

func queryHistory(t *testing.T, f *configuredCoreFixture, query string) control.HistoryPage {
	t.Helper()
	code, raw, err := c2HTTP(f, "POST", control.HistoryQueryPath, []byte(query))
	var p control.HistoryPage
	if err != nil || code != 200 || json.Unmarshal(raw, &p) != nil {
		t.Fatalf("history query: %d %v %s", code, err, raw)
	}
	return p
}
func historyDetail(t *testing.T, f *configuredCoreFixture, id string) control.HistoryDetail {
	t.Helper()
	code, raw, err := c2HTTP(f, "GET", "/api/v3/history/requests/"+id, nil)
	var d control.HistoryDetail
	if err != nil || code != 200 || json.Unmarshal(raw, &d) != nil {
		t.Fatalf("history detail: %d %v %s", code, err, raw)
	}
	for _, s := range []string{t16ControlToken, t16DataToken, t16HMACKey, "history-private-prompt", "history-private-session", "synthetic-chat-key"} {
		if bytes.Contains(raw, []byte(s)) {
			t.Fatal("history leaked private sentinel")
		}
	}
	return d
}
func TestHistoryEndToEndFrozenTrace(t *testing.T) {
	g := targetgroup.Group{ID: "auto", Timezone: "UTC", Members: []string{"a", "b"}, DefaultTarget: "b", Rules: []targetgroup.Rule{{ID: "all-days", Target: "a", When: targetgroup.Condition{Weekday: []int{1, 2, 3, 4, 5, 6, 7}}}}}
	f := tgCore(t, g, []string{"build"}, nil)
	base, stop := startConfiguredCore(t, f)
	defer stop()
	code, _ := tgPost(t, base, "history-private-session", "build", map[string]string{"role": "user", "content": "history-private-prompt"})
	if code != 200 {
		t.Fatal(code)
	}
	p := queryHistory(t, f, `{"endpoint":"build","limit":1}`)
	if len(p.Items) != 1 {
		t.Fatalf("items=%v", p.Items)
	}
	id := p.Items[0].RequestID
	before := historyDetail(t, f, id)
	if before.Decision.Source != "target_group" || before.Decision.RuleID == nil || *before.Decision.RuleID != "all-days" || before.Decision.AdmittedProvider != "a" {
		t.Fatalf("trace=%+v", before.Decision)
	}
	doc, err := credentials.ReadRouter(filepath.Join(f.StateDir, "router.json"))
	if err != nil {
		t.Fatal(err)
	}
	for i := range doc.Links {
		doc.Links[i].TargetGroup = nil
	}
	current := c2Get(t, f)
	raw, _ := json.Marshal(control.ConfigUpdate{RouterVersion: doc.Version, BaseRevision: current.Revision, Models: doc.Models, Providers: doc.Providers, Links: doc.Links})
	status, _, err := c2HTTP(f, "PUT", "/api/v3/config", raw)
	if err != nil || status != 200 {
		t.Fatalf("config change %d %v", status, err)
	}
	after := historyDetail(t, f, id)
	if after.Decision.RuleID == nil || *after.Decision.RuleID != "all-days" || after.Decision.ConfigRevision != before.Decision.ConfigRevision {
		t.Fatal("history reinterpreted current configuration")
	}
	if p.Coverage.RetentionDays != 14 || p.Coverage.TerminalCap != 50000 || !p.Coverage.Live {
		t.Fatalf("coverage=%+v", p.Coverage)
	}
	stop()
	data, err := os.ReadFile(filepath.Join(f.StateDir, platform.DatabaseName))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(data, []byte("history-private-prompt")) {
		t.Fatal("prompt persisted")
	}
}
func TestHistoryConcurrentReadersAndWriters(t *testing.T) {
	f := newConfiguredCoreFixture(t, hotConfigTemplate)
	base, stop := startConfiguredCore(t, f)
	defer stop()
	done := make(chan error, 1)
	go func() {
		for i := 0; i < 6; i++ {
			status, _, err := tgPostRaw(base, fmt.Sprintf("history-session-%d", i), `{"model":"deepseek","messages":[{"role":"user","content":"synthetic"}]}`)
			if err != nil || status != 200 {
				done <- fmt.Errorf("post %d: %v", status, err)
				return
			}
		}
		done <- nil
	}()
	for i := 0; i < 6; i++ {
		p := queryHistory(t, f, `{"limit":2}`)
		if len(p.Items) > 2 {
			t.Fatal("unbounded page")
		}
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(waitBudget(10 * time.Second)):
		t.Fatal("reader/writer stalled")
	}
	request, _ := http.NewRequest("POST", "http://"+f.ControlAddr+control.HistoryQueryPath, strings.NewReader(`{}`))
	response, err := f.client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != 401 {
		t.Fatal("unauthorized history readable")
	}
}
