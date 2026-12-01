package app

import (
	"bytes"
	"context"
	"encoding/json"
	"sluice/internal/control"
	"sluice/internal/credentials"
	"sluice/internal/session"
	"sluice/internal/store"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestConfiguredSnapshotUsesActualProviderObservationAndRouteIDs(t *testing.T) {
	p, d, _, _ := hotProducer(t)
	p.generate(context.Background())
	s, _ := p.Latest(context.Background())
	if s.Providers[0].CredentialSource != "env" || s.Providers[0].API != "openai-compatible" || s.Providers[0].Models[0].ContextLimit != 1000000 || s.Endpoints[0].ContextLimit != 1000000 || s.Endpoints[0].OutputLimit != 384000 {
		t.Fatal("loaded model vs fixed declaration")
	}
	route, err := p.runtime.Load().Graph().Route("deepseek", "a")
	if err != nil || route.Limit.Context != 1000000 {
		t.Fatal("selected model limit changed")
	}
	if _, err := d.router.Pin(context.Background(), "deepseek", "b", ""); err != nil {
		t.Fatal(err)
	}
	p.generate(context.Background())
	s, _ = p.Latest(context.Background())
	if s.Selections[0].Current != "b" || s.Selections[0].Generation != "2" || len(s.Providers) != 2 {
		t.Fatal("not real router")
	}
}
func TestConfiguredSnapshotSeparatesRetainedShadow(t *testing.T) {
	p, _, st, _ := hotProducer(t)
	snapshotTurn(t, st, 1, "unconfigured", time.Now().UnixMilli())
	p.generate(context.Background())
	s, _ := p.Latest(context.Background())
	if s.RecentRequests[0].Provider != "unconfigured" || s.UsageTodayUTC.Providers[0].Provider != "unconfigured" || len(s.Providers) != 2 {
		t.Fatal("history filtered/invented config")
	}
	b, _ := json.Marshal(s)
	if strings.Contains(string(b), `"registry":`) || strings.Contains(string(b), `"configured":`) {
		t.Fatal("old wire")
	}
}
func TestAPI2GoClientDoesNotDowngrade(t *testing.T) {
	if _, err := control.DecodeSnapshot([]byte(`{"api_version":2,"routing_mode":"configured_v2","configured":{}}`), control.CoreBuild{Version: Version, Commit: Commit}); err == nil {
		t.Fatal("legacy envelope accepted")
	}
}
func TestStaticSnapshotBudgetLegalMaximumGraph(t *testing.T) {
	cfg := hotConfig(t)
	for _, name := range []string{strings.Repeat("<", 256), strings.Repeat("\u2028", 85) + "<", strings.Repeat("界", 85) + "a"} {
		templates := hotCatalog()
		templates[0].Name = name
		runtime, _ := testRuntimeFor(t, t.TempDir(), cfg, templates, hotAccounts())
		root := t.TempDir()
		st, err := openFixtureStore(t, filepath.Join(root, "router.db"))
		if err != nil {
			t.Fatal(err)
		}
		q := store.NewCompletionQueue(st)
		t.Cleanup(func() { _ = q.Shutdown(context.Background()); _ = st.Close() })
		d, err := newRoutingDispatcher(cfg, st, q, bytes.Repeat([]byte("s"), 32), runtime, seams{})
		if err != nil {
			t.Fatal(err)
		}
		p, err := newRoutingSnapshotProducer(cfg, producerConfigPath, st, d, q, runtime)
		if err != nil {
			t.Fatal(err)
		}
		s := p.routingStaticSnapshot(time.Now())
		// The projection's real serialized width (including Go's HTML/Unicode
		// escaping) must stay inside the 512 KiB control budget.
		if raw, err := json.Marshal(s); err != nil || len(raw) > control.MaxSnapshotBytes {
			t.Fatalf("legal metadata exceeded the wire budget: bytes=%d err=%v", len(raw), err)
		}
		// The actual production guard, not a standalone marshal, must accept the
		// legal maximum whose template facts match the compiled View.
		if err := validateRoutingStaticSnapshotBudget(cfg, runtime.Load(), p.configPath, s); err != nil {
			t.Fatal("production guard rejected the legal maximum", err)
		}
	}
}
func TestHotSnapshotResetWarningAndFinishingMemory(t *testing.T) {
	_, st, q, _, runtime := hotHarnessRT(t, seams{})
	ctx := context.Background()
	if err := st.PutEndpointSelection(ctx, store.EndpointSelection{EndpointID: "deepseek", ProviderID: "removed", Generation: 5, SelectedAtMS: 1}); err != nil {
		t.Fatal(err)
	}
	d, err := newRoutingDispatcher(hotConfig(t), st, q, bytes.Repeat([]byte("s"), 32), runtime, seams{resolveCredential: func(context.Context, credentials.Ref) (string, error) { return "synthetic-key", nil }})
	if err != nil {
		t.Fatal(err)
	}
	p, err := newRoutingSnapshotProducer(hotConfig(t), producerConfigPath, st, d, q, runtime)
	if err != nil {
		t.Fatal(err)
	}
	p.generate(ctx)
	s, _ := p.Latest(ctx)
	if s.Selections[0].ResetFrom == nil || *s.Selections[0].ResetFrom != "removed" || s.Selections[0].Generation != "6" {
		t.Fatal("reset not retained")
	}
	request, err := d.validate(hotBody)
	if err != nil {
		t.Fatal(err)
	}
	sel, _, err := d.router.Begin(ctx, "deepseek", strings.Repeat("a", 64), request, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.router.Pin(ctx, "deepseek", "b", ""); err != nil {
		t.Fatal(err)
	}
	d.router.End(sel, time.Now(), ptrString("tool_calls"), false)
	p.generate(ctx)
	s, _ = p.Latest(ctx)
	if s.Selections[0].FinishingSessions["a"] != 1 || s.Selections[0].ResetFrom == nil {
		t.Fatal("idle tool_calls not finishing")
	}
	continuation, err := d.validate(bytes.Replace(hotBody, []byte(`"user"`), []byte(`"assistant"`), 1))
	if err != nil {
		t.Fatal(err)
	}
	nextTurn, _, err := d.router.Begin(ctx, "deepseek", strings.Repeat("a", 64), continuation, time.Now())
	if err != nil || nextTurn.Route.ProviderID != "a" || nextTurn.Decision != "turn_continuation" {
		t.Fatal("finishing continuation lost old binding", err)
	}
	d.router.End(nextTurn, time.Now(), ptrString("stop"), false)
	p.generate(ctx)
	s, _ = p.Latest(ctx)
	if len(s.Selections[0].FinishingSessions) != 0 {
		t.Fatal("stop counted")
	}
	next, err := session.NewRouter(session.RouterDeps{Runtime: runtime, Store: st})
	if err != nil {
		t.Fatal(err)
	}
	if next.StartupSelections()[0].PreviousInvalid != nil || len(next.FinishingSessions("deepseek", "b")) != 0 {
		t.Fatal("restart fabricated reset/finish memory")
	}
}
