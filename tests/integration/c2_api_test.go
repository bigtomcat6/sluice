package integration

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"sluice/internal/app"
	"sluice/internal/catalog"
	"sluice/internal/control"
	"sluice/internal/credentials"
	"sluice/internal/platform"
	"sluice/internal/routepolicy"
)

func c2HTTP(f *configuredCoreFixture, method, path string, body []byte) (int, []byte, error) {
	r, err := http.NewRequest(method, "http://"+f.ControlAddr+path, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	r.Header.Set("Authorization", "Bearer "+t16ControlToken)
	r.Header.Set("Content-Type", "application/json")
	resp, err := f.client.Do(r)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	return resp.StatusCode, raw, err
}
func c2Get(t *testing.T, f *configuredCoreFixture) control.ConfigDocument {
	t.Helper()
	status, raw, err := c2HTTP(f, "GET", "/api/v3/config", nil)
	var doc control.ConfigDocument
	if err != nil || status != 200 || json.Unmarshal(raw, &doc) != nil {
		t.Fatalf("GET failed: %d %v", status, err)
	}
	for _, secret := range []string{`"key":`, "synthetic-chat-key", "synthetic-code-key", "C2_PRIVATE_KEY"} {
		if bytes.Contains(raw, []byte(secret)) {
			t.Fatal("GET leaked credential")
		}
	}
	return doc
}
func c2PutBody(t *testing.T, revision string, doc credentials.RouterDocument) []byte {
	t.Helper()
	raw, err := json.Marshal(control.ConfigUpdate{RouterVersion: doc.Version, BaseRevision: revision, Models: doc.Models, Providers: doc.Providers, Links: doc.Links})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
func c2Put(t *testing.T, f *configuredCoreFixture, doc credentials.RouterDocument) control.ConfigResult {
	t.Helper()
	base := c2Get(t, f).Revision
	status, raw, err := c2HTTP(f, "PUT", "/api/v3/config", c2PutBody(t, base, doc))
	var result control.ConfigResult
	if err != nil || status != 200 || json.Unmarshal(raw, &result) != nil || result.Revision == base || result.Warnings == nil {
		t.Fatalf("PUT failed: %d %v %s", status, err, raw)
	}
	return result
}

func TestC2HTTPHotPublicationInflightRestartReuseAndSecrets(t *testing.T) {
	f := newConfiguredCoreFixture(t, hotConfigTemplate)
	base, stop := startConfiguredCore(t, f)
	defer func() { stop() }()
	path := filepath.Join(f.StateDir, "router.json")
	doc, err := credentials.ReadRouter(path)
	if err != nil {
		t.Fatal(err)
	}
	get := c2Get(t, f)
	if len(get.Presets) != len(catalog.Builtins()) || get.Providers[0].Auth.Type != "env" || get.Providers[0].Auth.Env != "T11_CHAT_KEY" || get.Providers[0].Auth.HasKey {
		t.Fatal("reference redaction changed")
	}
	beforeFile, _ := os.ReadFile(path)
	invalid := doc
	invalid.Providers = append([]credentials.RouterProvider(nil), doc.Providers...)
	invalid.Providers[0].Auth = credentials.RouterAuth{Type: "api", Key: "C2_PRIVATE_KEY INVALID"}
	badStatus, badRaw, badErr := c2HTTP(f, "PUT", "/api/v3/config", c2PutBody(t, get.Revision, invalid))
	afterFile, _ := os.ReadFile(path)
	if badErr != nil || badStatus != 400 || !bytes.Contains(badRaw, []byte("providers[0].auth")) || bytes.Contains(badRaw, []byte("C2_PRIVATE_KEY")) || !bytes.Equal(beforeFile, afterFile) || c2Get(t, f).Revision != get.Revision {
		t.Fatal("unsafe validation or mutation on 400", badStatus, badErr)
	}
	// Save a new API credential on an unused provider. GET must reread the
	// original auth union, not try to resolve its old public managed reference.
	doc.Providers[2].Auth = credentials.RouterAuth{Type: "api", Key: "C2_PRIVATE_KEY_KEEP"}
	doc.Models = append(doc.Models, credentials.RouterModel{ID: "small", ContextLimit: 1000, OutputLimit: 100})
	for i := range doc.Providers {
		doc.Providers[i].Models = append(doc.Providers[i].Models, credentials.RouterProviderModel{Model: "small", Upstream: doc.Providers[i].Models[0].Upstream})
	}
	doc.Links[0].Models = append(doc.Links[0].Models, "small")
	c2Put(t, f, doc)
	public := c2Get(t, f)
	if public.Providers[2].Auth.Type != "api" || !public.Providers[2].Auth.HasKey || public.Providers[2].Auth.KeyHint != "KEEP" {
		t.Fatal("saved API redaction missing")
	}
	// Hold a real downstream SSE request after its first bytes; model/config
	// mutations must finish while that request is still waiting on its backend.
	var once sync.Once
	release := func() { once.Do(func() { close(f.StreamRelease) }) }
	defer release()
	done := make(chan error, 1)
	first := make(chan struct{})
	go func() {
		r, _ := http.NewRequest("POST", base+"/v1/chat/completions", strings.NewReader(`{"model":"deepseek","messages":[{"role":"user","content":"x"}],"stream":true}`))
		r.Header.Set("Authorization", "Bearer "+t16DataToken)
		r.Header.Set("X-Session-ID", "hot-session")
		r.Header.Set("Content-Type", "application/json")
		resp, err := f.client.Do(r)
		if err != nil {
			done <- err
			return
		}
		defer resp.Body.Close()
		reader := bufio.NewReader(resp.Body)
		line, err := reader.ReadString('\n')
		if err != nil {
			done <- err
			return
		}
		if !strings.Contains(line, "A-first") {
			done <- io.ErrUnexpectedEOF
			return
		}
		close(first)
		rest, err := io.ReadAll(reader)
		if err == nil && line+string(rest) != hotFirst+hotTail {
			err = io.ErrUnexpectedEOF
		}
		done <- err
	}()
	select {
	case <-first:
	case err := <-done:
		t.Fatal("stream did not start", err)
	case <-time.After(waitBudget(5 * time.Second)):
		t.Fatal("stream barrier timeout")
	}
	status, raw, err := c2HTTP(f, "POST", "/api/v3/endpoints/deepseek/model", []byte(`{"model":"small"}`))
	var model control.ModelResult
	if err != nil || status != 200 || json.Unmarshal(raw, &model) != nil || model.Provider == nil || *model.Provider != "a" || model.PreviousModel != catalog.PublicModel {
		t.Fatal("model switch", status, err, string(raw))
	}
	// Snapshot must already expose the new revision/model, without polling.
	status, raw, err = c2HTTP(f, "GET", "/api/v3/snapshot", nil)
	s, decodeErr := control.DecodeSnapshot(raw, control.CoreBuild{Version: app.Version, Commit: app.Commit})
	if err != nil || status != 200 || decodeErr != nil || s.Endpoints[0].Model != "small" || s.ConfigRevision != *model.Revision || s.Endpoints[0].ContextLimit != 1000 || s.Status.InflightRequests != 1 {
		t.Fatal("snapshot not current before success", err, decodeErr)
	}
	release()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(waitBudget(5 * time.Second)):
		t.Fatal("inflight request interrupted")
	}
	stop()
	earlyLogs := f.stdout.String() + f.stderr.String()
	base, stop = startConfiguredCore(t, f) // same real SQLite binding, no memory state
	follow := `{"model":"deepseek","messages":[{"role":"assistant","content":"continue"}]}`
	if code, _ := configuredPost(t, base+"/v1", "hot-session", t16DataToken, follow); code != 200 {
		t.Fatal("restart continuation", code)
	}
	// Change the pinned route's wire model: latest configuration is used even
	// though the public model stays frozen to the old turn.
	doc.Links[0].Model = "small"
	doc.Providers[0].Models[0].Upstream = "vendor/latest"
	c2Put(t, f, doc)
	f.spy.mu.Lock()
	f.spy.responses = map[string]reply{"Bearer synthetic-chat-key": {reader: io.NopCloser(strings.NewReader(configuredWire(t, "final-response.json")))}}
	f.spy.mu.Unlock()
	if code, _ := configuredPost(t, base+"/v1", "hot-session", t16DataToken, follow); code != 200 {
		t.Fatal("latest upstream continuation", code)
	}
	attempts := f.spy.records()
	if attempts[len(attempts)-1].model != "vendor/latest" {
		t.Fatal("bound wire model stale")
	}
	// Removal aligns to b, then no new attempt may use a's credential.
	doc.Providers = doc.Providers[1:]
	doc.Links[0].Route = []routepolicy.Card{{Provider: "b"}, {Provider: "c"}}
	doc.Links[0].Attempts = 2
	result := c2Put(t, f, doc)
	if len(result.Warnings) == 0 {
		t.Fatal("alignment warning absent")
	}
	before := len(f.spy.records())
	if code, _ := configuredPost(t, base+"/v1", "hot-session", t16DataToken, follow); code != 200 {
		t.Fatal("removed provider follow", code)
	}
	attempts = f.spy.records()
	if len(attempts) != before+1 || attempts[before].key != "Bearer synthetic-code-key" {
		t.Fatal("removed provider key used")
	}
	status, raw, err = c2HTTP(f, "GET", "/api/v3/snapshot", nil)
	// Refresh history through a no-op model POST, the same synchronous producer.
	_, _, _ = c2HTTP(f, "POST", "/api/v3/endpoints/deepseek/model", []byte(`{"model":"small"}`))
	_, raw, _ = c2HTTP(f, "GET", "/api/v3/snapshot", nil)
	if !bytes.Contains(raw, []byte(`"decision":"forced_switch"`)) || !bytes.Contains(raw, []byte(`"model":"`+catalog.PublicModel+`"`)) {
		t.Fatal("forced switch/model history missing")
	}
	link := doc.Links[0]
	doc.Links = []credentials.RouterLink{}
	c2Put(t, f, doc)
	if code, body := configuredPost(t, base+"/v1", "hot-session", t16DataToken, follow); code != 404 || !strings.Contains(body, "link_not_found") {
		t.Fatal("deleted link still accessible")
	}
	link.Model = "small"
	link.Route = []routepolicy.Card{{Provider: "b"}}
	link.Attempts = 1
	doc.Links = []credentials.RouterLink{link}
	c2Put(t, f, doc)
	if code, _ := configuredPost(t, base+"/v1", "hot-session", t16DataToken, follow); code != 200 {
		t.Fatal("reused link failed", code)
	}
	stop()
	for _, suffix := range []string{"", "-wal", "-shm"} {
		blob, err := os.ReadFile(filepath.Join(f.StateDir, platform.DatabaseName) + suffix)
		if err != nil && (suffix == "" || !os.IsNotExist(err)) {
			t.Fatal(err)
		}
		if bytes.Contains(blob, []byte("C2_PRIVATE_KEY")) {
			t.Fatal("user key entered SQL")
		}
	}
	logs := earlyLogs + f.stdout.String() + f.stderr.String()
	for _, secret := range []string{"C2_PRIVATE_KEY", "synthetic-chat-key", "synthetic-code-key"} {
		if strings.Contains(logs, secret) {
			t.Fatal("private HTTP config in logs")
		}
	}
}

func TestC2HTTPConcurrentPutAndModelConflict(t *testing.T) {
	f := newConfiguredCoreFixture(t, hotConfigTemplate)
	_, stop := startConfiguredCore(t, f)
	defer stop()
	doc, err := credentials.ReadRouter(filepath.Join(f.StateDir, "router.json"))
	if err != nil {
		t.Fatal(err)
	}
	doc.Models = append(doc.Models, credentials.RouterModel{ID: "small", ContextLimit: 1000, OutputLimit: 100})
	for i := range doc.Providers {
		doc.Providers[i].Models = append(doc.Providers[i].Models, credentials.RouterProviderModel{Model: "small"})
	}
	doc.Links[0].Models = append(doc.Links[0].Models, "small")
	c2Put(t, f, doc)
	base := c2Get(t, f).Revision
	body := c2PutBody(t, base, doc)
	start := make(chan struct{})
	done := make(chan int, 2)
	for i := 0; i < 2; i++ {
		go func() { <-start; status, _, _ := c2HTTP(f, "PUT", "/api/v3/config", body); done <- status }()
	}
	close(start)
	a, b := <-done, <-done
	if !(a == 200 && b == 409 || a == 409 && b == 200) {
		t.Fatal("concurrent stale PUT not serialized", a, b)
	}
	base = c2Get(t, f).Revision
	body = c2PutBody(t, base, doc)
	start = make(chan struct{})
	done = make(chan int, 2)
	go func() { <-start; status, _, _ := c2HTTP(f, "PUT", "/api/v3/config", body); done <- status }()
	go func() {
		<-start
		status, _, _ := c2HTTP(f, "POST", "/api/v3/endpoints/deepseek/model", []byte(`{"model":"small"}`))
		done <- status
	}()
	close(start)
	a, b = <-done, <-done
	if a != 200 && a != 409 || b != 200 && b != 409 || a == 409 && b == 409 {
		t.Fatal("model/PUT transaction result", a, b)
	}
	get := c2Get(t, f)
	saved, err := credentials.ReadRouter(filepath.Join(f.StateDir, "router.json"))
	if err != nil || get.Revision == base || saved.Links[0].Model != get.Links[0].Model {
		t.Fatal("GET document/revision publication mismatch", err)
	}
	before, _ := os.ReadFile(filepath.Join(f.StateDir, "router.json"))
	status, raw, _ := c2HTTP(f, "PUT", "/api/v3/config", body)
	after, _ := os.ReadFile(filepath.Join(f.StateDir, "router.json"))
	if status != 409 || !bytes.Equal(before, after) || bytes.Contains(raw, []byte("synthetic")) {
		t.Fatal("409 changed file or leaked", status)
	}
}
