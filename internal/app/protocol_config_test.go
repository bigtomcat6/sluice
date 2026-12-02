package app

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sluice/internal/control"
	"sluice/internal/credentials"
	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
)

func TestConfigV6RevisionPublication(t *testing.T) {
	f := newTask6ControlFixture(t)
	w := task6ControlRequest(f.handler, "GET", "/api/v3/config", "")
	if w.Code != 200 {
		t.Fatalf("GET status=%d body=%s", w.Code, w.Body.String())
	}
	var document map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &document); err != nil {
		t.Fatal(err)
	}
	if document["router_version"] != float64(6) {
		t.Fatalf("router_version=%v", document["router_version"])
	}
	published, _ := document["revision"].(string)
	if published != f.runtime.Load().Revision() {
		t.Fatalf("revision=%q published=%q", published, f.runtime.Load().Revision())
	}
	providers, _ := document["providers"].([]any)
	if len(providers) != len(f.doc.Providers) {
		t.Fatalf("providers=%d", len(providers))
	}
	for i, raw := range providers {
		provider, _ := raw.(map[string]any)
		if provider["protocol"] != string(f.doc.Providers[i].Protocol) {
			t.Fatalf("providers[%d].protocol=%v", i, provider["protocol"])
		}
	}

	before, err := os.ReadFile(f.path)
	if err != nil {
		t.Fatal(err)
	}
	treeBefore := treeDigest(t, filepath.Dir(f.path))
	for name, body := range map[string]string{
		"missing_version":  `{"base_revision":"rev","models":[],"providers":[],"links":[]}`,
		"missing_protocol": `{"router_version":6,"base_revision":"rev","models":[],"providers":[{"id":"p","preset":null,"base_url":"http://127.0.0.1:19001","auth":{"type":"keep"},"models":[]}],"links":[]}`,
		"illegal_protocol": `{"router_version":6,"base_revision":"rev","models":[],"providers":[{"id":"p","protocol":"chat","preset":null,"base_url":"http://127.0.0.1:19001","auth":{"type":"keep"},"models":[]}],"links":[]}`,
	} {
		t.Run(name, func(t *testing.T) {
			if w := task6ControlRequest(f.handler, "PUT", "/api/v3/config", body); w.Code != 409 && w.Code != 400 {
				t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
			}
		})
	}
	after, err := os.ReadFile(f.path)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) || treeDigest(t, filepath.Dir(f.path)) != treeBefore {
		t.Fatal("invalid PUT changed private files")
	}
	stale := task6ControlRequest(f.handler, "PUT", "/api/v3/config", v6ConfigBody(t, "stale-revision", f.doc))
	if stale.Code != 409 {
		t.Fatalf("stale PUT status=%d body=%s", stale.Code, stale.Body.String())
	}
	var conflict struct {
		Error struct{ Code string } `json:"error"`
	}
	if json.Unmarshal(stale.Body.Bytes(), &conflict) != nil || conflict.Error.Code != "config_revision_conflict" {
		t.Fatalf("stale error=%s", stale.Body.String())
	}
	after, err = os.ReadFile(f.path)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) || treeDigest(t, filepath.Dir(f.path)) != treeBefore {
		t.Fatal("stale PUT changed private files")
	}
	if got := task6ControlRequest(f.handler, "GET", "/api/v3/config", ""); got.Code != 200 || got.Body.String() == "" {
		t.Fatal("GET after stale failed")
	}

	update := f.doc
	update.Providers = append([]credentials.RouterProvider(nil), f.doc.Providers...)
	update.Providers[0].Protocol = protocol.AnthropicMessages
	update.Providers[0].BaseURL = "http://127.0.0.1:19001"
	put := task6ControlRequest(f.handler, "PUT", "/api/v3/config", v6ConfigBody(t, f.runtime.Load().Revision(), update))
	if put.Code != 200 {
		t.Fatalf("PUT status=%d body=%s", put.Code, put.Body.String())
	}
	var receipt control.ConfigResult
	if err := json.Unmarshal(put.Body.Bytes(), &receipt); err != nil || receipt.Revision == "" || receipt.Revision == published {
		t.Fatalf("receipt=%s err=%v", put.Body.String(), err)
	}
	if got := f.runtime.Load().Revision(); got != receipt.Revision {
		t.Fatalf("published runtime revision=%q receipt=%q", got, receipt.Revision)
	}
	got := task6ControlRequest(f.handler, "GET", "/api/v3/config", "")
	var committed map[string]any
	if got.Code != 200 || json.Unmarshal(got.Body.Bytes(), &committed) != nil {
		t.Fatalf("GET after PUT status=%d", got.Code)
	}
	committedProviders, _ := committed["providers"].([]any)
	first, _ := committedProviders[0].(map[string]any)
	if committed["revision"] != receipt.Revision || committed["router_version"] != float64(6) || first["protocol"] != string(protocol.AnthropicMessages) {
		t.Fatalf("document/revision not atomically published: %s", got.Body.String())
	}

	report := credentials.ConversionReport{
		FromVersion:     4,
		ConvertedAt:     time.Date(2026, 11, 12, 8, 0, 0, 0, time.UTC),
		DroppedMembers:  map[string][]string{},
		UnusedFailover:  map[string][]string{},
		MergedSchedules: map[string][]credentials.ScheduleOrigin{},
		Routes:          map[string]credentials.ConvertedRoute{},
	}
	blob, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(filepath.Dir(f.path), credentials.ConversionReportName), blob, 0o600); err != nil {
		t.Fatal(err)
	}
	withReport := task6ControlRequest(f.handler, "GET", "/api/v3/config", "")
	var reported struct {
		RouterVersion int                           `json:"router_version"`
		Conversion    *credentials.ConversionReport `json:"conversion"`
	}
	if withReport.Code != 200 || json.Unmarshal(withReport.Body.Bytes(), &reported) != nil || reported.RouterVersion != 6 || reported.Conversion == nil || reported.Conversion.FromVersion != 4 {
		t.Fatalf("old conversion projection unavailable: %s", withReport.Body.String())
	}
	if err := os.WriteFile(filepath.Join(filepath.Dir(f.path), credentials.ConversionReportName), []byte(`{"from_version":`), 0o600); err != nil {
		t.Fatal(err)
	}
	damaged := task6ControlRequest(f.handler, "GET", "/api/v3/config", "")
	var damagedDoc map[string]any
	if damaged.Code != 200 || json.Unmarshal(damaged.Body.Bytes(), &damagedDoc) != nil || damagedDoc["router_version"] != float64(6) {
		t.Fatalf("damaged report broke the document: %s", damaged.Body.String())
	}
	if _, ok := damagedDoc["conversion"]; ok {
		t.Fatal("damaged report was fabricated")
	}
}

func TestSystemOneConfigContract(t *testing.T) {
	f := newTask6ControlFixture(t)
	before, err := os.ReadFile(f.path)
	if err != nil {
		t.Fatal(err)
	}
	treeBefore := treeDigest(t, filepath.Dir(f.path))
	currentRevision := f.runtime.Load().Revision()

	readDocument := func(t *testing.T) control.ConfigDocument {
		t.Helper()
		w := task6ControlRequest(f.handler, "GET", "/api/v3/config", "")
		if w.Code != 200 {
			t.Fatalf("GET status=%d body=%s", w.Code, w.Body.String())
		}
		var document control.ConfigDocument
		if err := json.Unmarshal(w.Body.Bytes(), &document); err != nil {
			t.Fatal(err)
		}
		return document
	}
	get := readDocument(t)
	if get.RouterVersion != 6 || len(get.Providers) != 2 || get.Providers[0].Protocol != protocol.OpenAIChat {
		t.Fatalf("baseline document=%+v", get)
	}

	private, err := credentials.ReadRouter(f.path)
	if err != nil {
		t.Fatal(err)
	}
	update := private
	update.Providers = append([]credentials.RouterProvider(nil), private.Providers...)
	update.Providers[0].Protocol = protocol.SystemOne
	update.Providers[0].Auth = credentials.RouterAuth{Type: "keep"}
	update.Links = append([]credentials.RouterLink(nil), private.Links...)
	update.Links[0].Route = []routepolicy.Card{{Provider: "p1"}}
	update.Links[0].Attempts = 1
	bodyForRevision := func(base string, mutate func(*credentials.RouterDocument)) string {
		doc := update
		doc.Providers = append([]credentials.RouterProvider(nil), update.Providers...)
		doc.Links = append([]credentials.RouterLink(nil), update.Links...)
		if mutate != nil {
			mutate(&doc)
		}
		return v6ConfigBody(t, base, doc)
	}
	bodyFor := func(mutate func(*credentials.RouterDocument)) string {
		return bodyForRevision(currentRevision, mutate)
	}

	invalid := []struct {
		name   string
		body   string
		status int
	}{
		{"missing_version", strings.Replace(bodyFor(nil), `,"router_version":6`, "", 1), 409},
		{"missing_protocol", bodyFor(func(doc *credentials.RouterDocument) { doc.Providers[0].Protocol = "" }), 409},
		{"protocol_alias", strings.Replace(bodyFor(nil), `"protocol":"system-one"`, `"protocol":"systemone"`, 1), 400},
		{"protocol_unknown", strings.Replace(bodyFor(nil), `"protocol":"system-one"`, `"protocol":"system-two"`, 1), 400},
		{"empty_upstream_format", strings.Replace(bodyFor(nil), `"protocol":"system-one"`, `"protocol":"system-one","system_one_upstream_format":""`, 1), 400},
		{"null_upstream_format", strings.Replace(bodyFor(nil), `"protocol":"system-one"`, `"protocol":"system-one","system_one_upstream_format":null`, 1), 400},
		{"unknown_upstream_format", bodyFor(func(doc *credentials.RouterDocument) {
			doc.Providers[0].SystemOneUpstreamFormat = "some-other-envelope"
		}), 400},
		{"upstream_format_on_chat", bodyFor(func(doc *credentials.RouterDocument) {
			doc.Providers[1].SystemOneUpstreamFormat = "cloudflare-workers-ai"
		}), 400},
		{"preset", bodyFor(func(doc *credentials.RouterDocument) {
			preset := "deepseek"
			doc.Providers[0].Preset = &preset
			doc.Providers[0].BaseURL = ""
		}), 400},
		{"thinking_style", bodyFor(func(doc *credentials.RouterDocument) {
			doc.Providers[0].ThinkingStyle = "deepseek"
		}), 400},
		{"quantizations", bodyFor(func(doc *credentials.RouterDocument) {
			doc.Providers[0].OpenRouterQuantizations = []string{"fp16"}
		}), 400},
		{"missing_base", bodyFor(func(doc *credentials.RouterDocument) {
			doc.Providers[0].BaseURL = ""
		}), 400},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			w := task6ControlRequest(f.handler, "PUT", "/api/v3/config", tc.body)
			if w.Code != tc.status {
				t.Fatalf("status=%d want=%d body=%s", w.Code, tc.status, w.Body.String())
			}
			after, err := os.ReadFile(f.path)
			if err != nil {
				t.Fatal(err)
			}
			if string(before) != string(after) || treeDigest(t, filepath.Dir(f.path)) != treeBefore || f.runtime.Load().Revision() != currentRevision {
				t.Fatal("rejected System One PUT changed private state")
			}
		})
	}

	put := task6ControlRequest(f.handler, "PUT", "/api/v3/config", bodyFor(nil))
	if put.Code != 200 {
		t.Fatalf("PUT status=%d body=%s", put.Code, put.Body.String())
	}
	var receipt control.ConfigResult
	if err := json.Unmarshal(put.Body.Bytes(), &receipt); err != nil || receipt.Revision == "" || receipt.Revision == currentRevision {
		t.Fatalf("receipt=%s err=%v", put.Body.String(), err)
	}
	if got := f.runtime.Load().Revision(); got != receipt.Revision {
		t.Fatalf("published runtime revision=%q receipt=%q", got, receipt.Revision)
	}
	committed := readDocument(t)
	if committed.Revision != receipt.Revision || committed.RouterVersion != 6 || committed.Providers[0].Protocol != protocol.SystemOne {
		t.Fatalf("document not atomically published: %+v", committed)
	}
	if committed.Providers[0].Auth.Type != credentials.AuthTypeEnv || committed.Providers[0].Auth.Env != "TASK6_GROUP_A" {
		t.Fatalf("keep did not preserve saved auth: %+v", committed.Providers[0].Auth)
	}
	committedTree := treeDigest(t, filepath.Dir(f.path))

	f.producer.generate(context.Background())
	snapshot, err := f.producer.Latest(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, provider := range snapshot.Providers {
		if provider.ID == "p1" {
			found = provider.API == "system-one"
		}
	}
	if !found {
		t.Fatalf("snapshot has no compiled system-one API: %+v", snapshot.Providers)
	}

	savedKey := "SYNTHETIC_SYSTEM_ONE_KEY_1234"
	keyBody := bodyForRevision(receipt.Revision, func(doc *credentials.RouterDocument) {
		doc.Providers[0].Auth = credentials.RouterAuth{Type: credentials.AuthTypeAPI, Key: savedKey}
	})
	keyPut := task6ControlRequest(f.handler, "PUT", "/api/v3/config", keyBody)
	if keyPut.Code != 200 {
		t.Fatalf("saved-key PUT status=%d body=%s", keyPut.Code, keyPut.Body.String())
	}
	keyGet := task6ControlRequest(f.handler, "GET", "/api/v3/config", "")
	if keyGet.Code != 200 || strings.Contains(keyGet.Body.String(), savedKey) || strings.Contains(keyGet.Body.String(), `"key":`) || strings.Contains(keyGet.Body.String(), "SYNTHETIC_PRIVATE_KEY") {
		t.Fatalf("GET leaked a saved key: %s", keyGet.Body.String())
	}
	var redacted control.ConfigDocument
	if err := json.Unmarshal(keyGet.Body.Bytes(), &redacted); err != nil || !redacted.Providers[0].Auth.HasKey || redacted.Providers[0].Auth.KeyHint != "1234" {
		t.Fatalf("redacted auth=%+v err=%v", redacted.Providers[0].Auth, err)
	}
	keyRevision := redacted.Revision
	keyBytes, err := os.ReadFile(f.path)
	if err != nil {
		t.Fatal(err)
	}
	keyTree := treeDigest(t, filepath.Dir(f.path))
	if keyTree == committedTree {
		t.Fatal("saved-key PUT did not commit")
	}

	stale := task6ControlRequest(f.handler, "PUT", "/api/v3/config", bodyFor(nil))
	if stale.Code != 409 {
		t.Fatalf("stale PUT status=%d body=%s", stale.Code, stale.Body.String())
	}
	afterStale, err := os.ReadFile(f.path)
	if err != nil {
		t.Fatal(err)
	}
	if string(keyBytes) != string(afterStale) || treeDigest(t, filepath.Dir(f.path)) != keyTree || f.runtime.Load().Revision() != keyRevision {
		t.Fatal("stale System One PUT changed private state")
	}
}

func v6ConfigBody(t *testing.T, base string, doc credentials.RouterDocument) string {
	t.Helper()
	blob, err := json.Marshal(map[string]any{
		"router_version": 6,
		"base_revision":  base,
		"models":         doc.Models,
		"providers":      doc.Providers,
		"links":          doc.Links,
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(blob)
}

func treeDigest(t *testing.T, root string) string {
	t.Helper()
	hash := sha256.New()
	if err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		fmt.Fprintf(hash, "%s\x00%d\x00", path, info.Mode())
		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		hash.Write(content)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%x", hash.Sum(nil))
}
