// Non-chat protocol admission regressions. Every request enters through a
// production inbound URI and traverses the shared global admission and provider
// capacity path; the fake upstream is loopback-only and synthetic.
package integration

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"sluice/internal/credentials"
	"sluice/internal/gateway"
	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
)

var protocolLimitInbound = []protocol.ID{protocol.OpenAIChat, protocol.OpenAIResponses, protocol.AnthropicMessages, protocol.Gemini, protocol.Ollama}

// protocolLimitUpstream classifies sends by the synthetic provider credential
// carrier and can hold or reject the limited provider only.
type protocolLimitUpstream struct {
	mu            sync.Mutex
	counts        map[string]int
	active        map[string]int
	maxActive     map[string]int
	holdAll       bool
	holdLimited   bool
	rejectLimited bool
	gate          chan struct{}
}

func newProtocolLimitUpstream() *protocolLimitUpstream {
	return &protocolLimitUpstream{counts: map[string]int{}, active: map[string]int{}, maxActive: map[string]int{}}
}

func (u *protocolLimitUpstream) count(key string) int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.counts[key]
}

func (u *protocolLimitUpstream) max(key string) int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.maxActive[key]
}

func (u *protocolLimitUpstream) waitCount(t testing.TB, key string, want int) {
	t.Helper()
	deadline := time.Now().Add(waitBudget(10 * time.Second))
	for time.Now().Before(deadline) {
		if u.count(key) >= want {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("upstream %s count did not reach %d", key, want)
}

func (u *protocolLimitUpstream) reply(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	u.mu.Lock()
	u.counts[key]++
	u.active[key]++
	if u.active[key] > u.maxActive[key] {
		u.maxActive[key] = u.active[key]
	}
	hold := u.holdAll || u.holdLimited && key == "protocol-limit-key"
	u.mu.Unlock()
	defer func() {
		u.mu.Lock()
		u.active[key]--
		u.mu.Unlock()
	}()
	if hold {
		select {
		case <-u.gate:
		case <-r.Context().Done():
			return
		}
	}
	if u.rejectLimited && key == "protocol-limit-key" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":{"message":"synthetic upstream rate limit","type":"rate_limit"}}`)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if strings.HasSuffix(r.URL.Path, "/systemone") {
		_, _ = w.Write(systemOneAnswers(nil, true))
		return
	}
	_, _ = io.WriteString(w, `{"id":"proto-limit","choices":[{"index":0,"message":{"role":"assistant","content":"synthetic complete"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":1}}`)
}

// newProtocolLimitCore rewrites the protocol harness's two providers as
// synthetic env credentials: target is the limited provider and backup is
// unlimited. The route keeps attempts=2 so a full target is skipped.
func newProtocolLimitCore(t testing.TB, in, out protocol.ID) (*protocolCoreFixture, *protocolLimitUpstream) {
	t.Helper()
	t.Setenv("PROTOCOL_LIMIT_KEY", "protocol-limit-key")
	t.Setenv("PROTOCOL_BACKUP_KEY", "protocol-backup-key")
	f := newProtocolCore(t, in, out)
	f.Stop()
	path := filepath.Join(f.StateDir, "router.json")
	doc, err := credentials.ReadRouter(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(doc.Providers) != 2 || len(doc.Links) != 1 {
		t.Fatalf("protocol fixture providers/links=%d/%d", len(doc.Providers), len(doc.Links))
	}
	one := 1
	for i := range doc.Providers {
		switch doc.Providers[i].ID {
		case "target":
			doc.Providers[i].Auth = credentials.RouterAuth{Type: credentials.AuthTypeEnv, Env: "PROTOCOL_LIMIT_KEY"}
			doc.Providers[i].Limits = &credentials.RouterLimits{Concurrency: &one}
		case "backup":
			doc.Providers[i].Auth = credentials.RouterAuth{Type: credentials.AuthTypeEnv, Env: "PROTOCOL_BACKUP_KEY"}
		default:
			t.Fatalf("unexpected protocol fixture provider %q", doc.Providers[i].ID)
		}
	}
	doc.Links[0].Route = []routepolicy.Card{{Provider: "target"}, {Provider: "backup"}}
	doc.Links[0].Attempts = 2
	if _, err := credentials.WriteRouter(path, doc); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.doc = doc
	f.mu.Unlock()
	u := newProtocolLimitUpstream()
	f.Upstream.SetReply(u.reply)
	f.start(t)
	return f, u
}

func protocolLimitProbe(t *testing.T, f *protocolCoreFixture, in protocol.ID, session string) (int, []byte, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 350*time.Millisecond)
	defer cancel()
	path, body := protocolRoutes(in, false), protocolTextRequest(in, false)
	if in == protocol.SystemOne {
		path, body = systemOneNativeEntry, systemOneQuestions("synthetic-capacity")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+f.DataAddr+path, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for name, values := range protocolHeaders(in, session) {
		for _, value := range values {
			req.Header.Add(name, value)
		}
	}
	resp, err := f.Client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, raw, readErr
}

// A saturated global admission slot rejects every non-chat inbound route before
// dispatch, exactly like chat completions, even when a limited provider is free.
func TestProtocolGlobalAdmissionCoversAllInboundProtocols(t *testing.T) {
	f, u := newProtocolLimitCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
	gated := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(gated) }) }
	defer release()
	u.mu.Lock()
	u.holdAll = true
	u.gate = gated
	u.mu.Unlock()

	var wg sync.WaitGroup
	for i := 0; i < gateway.MaxConcurrentRequests; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, _, _ = protocolLimitProbeNoTimeout(t, f, protocol.OpenAIChat, fmt.Sprintf("protocol-saturated-%d", i))
		}(i)
	}
	u.waitCount(t, "protocol-limit-key", 1)
	u.waitCount(t, "protocol-backup-key", gateway.MaxConcurrentRequests-1)
	before := u.count("protocol-limit-key") + u.count("protocol-backup-key")

	for _, in := range append(protocolLimitInbound, protocol.SystemOne) {
		status, _, err := protocolLimitProbe(t, f, in, "protocol-global-probe")
		if err == nil || status != 0 {
			t.Fatalf("saturated %s admitted: status=%d body=%s err=%v", in, status, "", err)
		}
	}
	if after := u.count("protocol-limit-key") + u.count("protocol-backup-key"); after != before {
		t.Fatalf("saturated non-chat requests reached upstream: before=%d after=%d", before, after)
	}
	release()
	wg.Wait()
}

// protocolLimitProbeNoTimeout is the held-chat blocker: it uses the fixture
// timeout rather than the short probe deadline so release makes it complete.
func protocolLimitProbeNoTimeout(t *testing.T, f *protocolCoreFixture, in protocol.ID, session string) (int, []byte, error) {
	t.Helper()
	path, body := protocolRoutes(in, false), protocolTextRequest(in, false)
	if in == protocol.SystemOne {
		path, body = systemOneNativeEntry, systemOneQuestions("synthetic-capacity")
	}
	req, err := http.NewRequest(http.MethodPost, "http://"+f.DataAddr+path, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	for name, values := range protocolHeaders(in, session) {
		for _, value := range values {
			req.Header.Add(name, value)
		}
	}
	resp, err := f.Client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, raw, readErr
}

// A full limited provider is skipped for every inbound protocol; the unlimited
// backup serves the request and target never exceeds its declared concurrency.
func TestProtocolProviderCapacityCoversAllInboundProtocols(t *testing.T) {
	f, u := newProtocolLimitCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
	gated := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(gated) }) }
	defer release()
	u.mu.Lock()
	u.holdLimited = true
	u.gate = gated
	u.mu.Unlock()

	held := make(chan struct {
		status int
		err    error
	}, 1)
	go func() {
		status, _, err := protocolLimitProbeNoTimeout(t, f, protocol.OpenAIChat, "protocol-capacity-held")
		held <- struct {
			status int
			err    error
		}{status, err}
	}()
	u.waitCount(t, "protocol-limit-key", 1)

	for _, in := range protocolLimitInbound {
		for attempt := 0; attempt < 2; attempt++ {
			status, body, err := protocolLimitProbeNoTimeout(t, f, in, fmt.Sprintf("protocol-capacity-%s-%d", in, attempt))
			if err != nil || status != http.StatusOK {
				t.Fatalf("%s attempt %d: status=%d body=%s err=%v", in, attempt, status, body, err)
			}
		}
	}
	if got := u.count("protocol-limit-key"); got != 1 {
		t.Fatalf("limited provider sends=%d want 1 (held request only)", got)
	}
	if got := u.max("protocol-limit-key"); got > 1 {
		t.Fatalf("limited provider concurrency=%d exceeds declared 1", got)
	}
	release()
	result := <-held
	if result.err != nil || result.status != http.StatusOK {
		t.Fatalf("held request: status=%d err=%v", result.status, result.err)
	}
}

func TestSystemOneProviderAndModelCapacityThroughCore(t *testing.T) {
	for _, scope := range []string{"provider", "model"} {
		t.Run(scope, func(t *testing.T) {
			f, u := newProtocolLimitCore(t, protocol.SystemOne, protocol.SystemOne)
			if scope == "model" {
				f.Configure(t, func(doc *credentials.RouterDocument) {
					one := 1
					doc.Providers[0].Limits = &credentials.RouterLimits{}
					doc.Providers[0].Models[0].Limits = &credentials.RouterLimits{Concurrency: &one}
				})
			}
			gate := make(chan struct{})
			var once sync.Once
			release := func() { once.Do(func() { close(gate) }) }
			defer release()
			u.mu.Lock()
			u.holdLimited, u.gate = true, gate
			u.mu.Unlock()
			held := make(chan error, 1)
			go func() {
				status, _, err := protocolLimitProbeNoTimeout(t, f, protocol.SystemOne, "decision-held")
				if err == nil && status != http.StatusOK {
					err = fmt.Errorf("held decision status=%d", status)
				}
				held <- err
			}()
			u.waitCount(t, "protocol-limit-key", 1)
			status, body, err := protocolLimitProbeNoTimeout(t, f, protocol.SystemOne, "decision-next")
			if err != nil || status != http.StatusOK || !bytes.Equal(body, systemOneAnswers(nil, true)) {
				t.Fatalf("%s-limited decision: status=%d err=%v", scope, status, err)
			}
			if u.count("protocol-limit-key") != 1 || u.max("protocol-limit-key") != 1 || u.count("protocol-backup-key") != 1 {
				t.Fatal("decision bypassed full scope or counted a skip as a send")
			}
			release()
			if err := <-held; err != nil {
				t.Fatal(err)
			}
		})
	}
}
