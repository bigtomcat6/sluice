package session

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
	"sluice/internal/store"
)

type configHarness struct {
	r    *Router
	st   *store.Store
	db   *sql.DB
	path string
	now  time.Time
}

func c2Document() credentials.RouterDocument {
	d := credentials.EmptyRouter()
	d.Version = credentials.RouterVersionCurrent
	d.Models = []credentials.RouterModel{{ID: "m1", ContextLimit: 1000, OutputLimit: 100}, {ID: "m2", ContextLimit: 2000, OutputLimit: 200}}
	for _, id := range []string{"a", "b"} {
		d.Providers = append(d.Providers, credentials.RouterProvider{ID: id, BaseURL: "https://fake.invalid/" + id + "/v1", Protocol: protocol.OpenAIChat, Auth: credentials.RouterAuth{Type: "api", Key: "fake-" + id}, Models: []credentials.RouterProviderModel{{Model: "m1", Upstream: id + "-one"}, {Model: "m2", Upstream: id + "-two"}}})
	}
	d.Links = []credentials.RouterLink{{ID: "build", Model: "m1", Models: []string{"m1", "m2"}, Route: []routepolicy.Card{{Provider: "a"}}, Attempts: 2, Body: map[string]json.RawMessage{"reasoning_effort": json.RawMessage(`"low"`)}}}
	return d
}

// The session compiler seam is structural only; app tests cover the real compiler.
func c2Compile(path string, doc credentials.RouterDocument, revision string) (*configured.View, error) {
	in := configured.GraphInput{Schema4: true, DataAddr: "127.0.0.1:8787", ControlAddr: "127.0.0.1:8788",
		MaxConcurrentRequests: doc.EffectiveMaxConcurrentRequests(),
		Policy:                routepolicy.Policy{Schedules: doc.Schedules, Groups: doc.Groups}}
	for _, p := range doc.Providers {
		ttl := 300
		if p.CacheTTLSeconds != nil {
			ttl = *p.CacheTTLSeconds
		}
		api := "openai-compatible"
		if mapped, ok := configured.APIForProtocol(p.Protocol); ok {
			api = mapped
		}
		digest := p.Auth.Key
		if digest == "" {
			digest = p.Auth.Ref + "|" + p.Auth.Env
		}
		spec := configured.ProviderSpec{ID: p.ID, Name: p.ID, API: api, BaseURL: p.BaseURL, Credential: credentials.Ref{Kind: credentials.KindManagedLocal, Path: path, ProviderID: p.ID}, CredentialDigest: digest, CacheTTLSeconds: ttl, Models: map[string]configured.ModelSpec{}, AdditionalProtocols: append([]protocol.ID(nil), p.AdditionalProtocols...)}
		for _, m := range p.Models {
			for _, def := range doc.Models {
				if def.ID == m.Model {
					effective, _ := doc.EffectiveInstanceSpec(p.ID, m.Model)
					limit := configured.Limit{Context: effective.ContextLimit, Output: effective.OutputLimit}
					spec.Models[m.Model] = configured.ModelSpec{WireModel: m.Upstream, Limit: limit, ImageSetting: credentials.ImageSetting(def.Capabilities, m.Spec), Spec: &configured.InstanceSpec{Limit: limit, Tools: effective.Tools, Images: effective.Images, Reasoning: effective.Reasoning}, ResponsesOnly: m.EffectiveResponsesOnly()}
				}
			}
		}
		in.Providers = append(in.Providers, spec)
	}
	for _, l := range doc.Links {
		ep := configured.EndpointSpec{ID: l.ID, Model: l.Model, Models: l.Models, Providers: l.Providers, Body: l.Body,
			Route: append([]routepolicy.Card(nil), l.Route...), Attempts: l.Attempts}
		for _, def := range doc.Models {
			if slices.Contains(l.Models, def.ID) {
				if ep.Limit.Context == 0 {
					ep.Limit = configured.Limit{Context: def.ContextLimit, Output: def.OutputLimit}
				} else {
					ep.Limit.Context = min(ep.Limit.Context, def.ContextLimit)
					ep.Limit.Output = min(ep.Limit.Output, def.OutputLimit)
				}
			}
		}
		for _, id := range l.Providers {
			for _, p := range in.Providers {
				if p.ID == id {
					if _, ok := p.Models[l.Model]; ok {
						ep.Upstreams = append(ep.Upstreams, configured.Upstream{Provider: id, Model: l.Model})
					}
				}
			}
		}
		if len(ep.Upstreams) > 0 {
			ep.Default = ep.Upstreams[0].Provider
		}
		in.Endpoints = append(in.Endpoints, ep)
	}
	g, err := configured.CompileGraph(in)
	if err != nil {
		return nil, err
	}
	return configured.NewView(g, nil, revision)
}

func newConfigHarness(t *testing.T, doc credentials.RouterDocument) *configHarness {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	h := &configHarness{path: filepath.Join(home, "router.json"), now: hotTime}
	if _, err := credentials.WriteRouter(h.path, doc); err != nil {
		t.Fatal(err)
	}
	v, err := c2Compile(h.path, doc, strings.Repeat("0", 64))
	if err != nil {
		t.Fatal(err)
	}
	h.st, h.db = hotStore(t)
	h.r, err = NewRouter(RouterDeps{Runtime: NewRuntime(v), Store: h.st, Now: func() time.Time { return h.now }, RouterPath: h.path, CompileCandidate: func(doc credentials.RouterDocument, revision string) (*configured.View, error) {
		return c2Compile(h.path, doc, revision)
	}})
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func (h *configHarness) update(t *testing.T, doc credentials.RouterDocument) ConfigMutationResult {
	t.Helper()
	result, err := h.r.PutConfig(context.Background(), ConfigUpdate{BaseRevision: h.r.runtime.Load().Revision(), Models: doc.Models, Providers: doc.Providers, Links: doc.Links})
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func (h *configHarness) begin(t *testing.T, role string) *RequestSelection {
	t.Helper()
	sel, key, err := h.r.Begin(context.Background(), "build", strings.Repeat("a", 64), hotRequest(t, role), h.now)
	if err != nil {
		t.Fatal(err)
	}
	if key != "fake-"+sel.Route.ProviderID {
		t.Fatal("wrong private credential")
	}
	return sel
}

func TestConfigRevisionConflictAndValidationAreUnchanged(t *testing.T) {
	h := newConfigHarness(t, c2Document())
	before, _ := os.ReadFile(h.path)
	view := h.r.runtime.Load()
	selection, _ := h.r.CurrentSelection("build")
	d := c2Document()
	d.Providers[0].Auth.Key = "PRIVATE KEY"
	_, err := h.r.PutConfig(context.Background(), ConfigUpdate{BaseRevision: strings.Repeat("f", 64), Models: d.Models, Providers: d.Providers, Links: d.Links})
	hotCode(t, err, CodeConfigConflict)
	_, err = h.r.PutConfig(context.Background(), ConfigUpdate{BaseRevision: view.Revision(), Models: d.Models, Providers: d.Providers, Links: d.Links})
	var invalid *credentials.RouterValidationError
	if !errors.As(err, &invalid) || invalid.Path != "providers[0].auth" || strings.Contains(err.Error(), "PRIVATE") {
		t.Fatalf("invalid credential not safe/typed: %v", err)
	}
	after, _ := os.ReadFile(h.path)
	persisted, loadErr := h.st.LoadEndpointSelection(context.Background(), "build")
	current, _ := h.r.CurrentSelection("build")
	if string(before) != string(after) || view != h.r.runtime.Load() || current != selection || persisted != selection || loadErr != nil {
		t.Fatal("rejected edit changed authority")
	}
}

func TestModelSwitchPinsPairAndUsesLatestRouteAfterRestart(t *testing.T) {
	h := newConfigHarness(t, c2Document())
	first := h.begin(t, "user")
	oldBody := string(first.Body)
	result, err := h.r.SwitchModel(context.Background(), "build", "m2")
	if err != nil || !result.Changed || result.PreviousModel != "m1" || result.Model != "m2" || result.Provider != "a" || result.Generation != 1 || result.Revision == first.ViewRevision {
		t.Fatalf("switch: %+v %v", result, err)
	}
	ep, _ := h.r.graph().Endpoint("build")
	if ep.Limit != (configured.Limit{Context: 1000, Output: 100}) {
		t.Fatal("model switch changed declaration")
	}
	d, _ := credentials.ReadRouter(h.path)
	d.Providers[0].Models[0].Upstream = "corrected-wire"
	h.update(t, d)
	if first.Route.UpstreamModel != "a-one" || string(first.Body) != oldBody {
		t.Fatal("in-flight request changed")
	}
	// Recompose session Core with the same durable store and latest view.
	h.r, err = NewRouter(RouterDeps{Runtime: NewRuntime(h.r.runtime.Load()), Store: h.st, Now: func() time.Time { return h.now }})
	if err != nil {
		t.Fatal(err)
	}
	continuation := h.begin(t, "assistant")
	if continuation.Route.ModelID != "m1" || continuation.Route.UpstreamModel != "corrected-wire" || continuation.Decision != "turn_continuation" {
		t.Fatalf("lost durable pair: %+v", continuation)
	}
	row, err := h.st.LoadTurnRequest(context.Background(), continuation.RequestID)
	if err != nil || row.ModelID != "m1" {
		t.Fatal("admission did not persist public model", err)
	}
	newTurn := h.begin(t, "user")
	if newTurn.Route.ModelID != "m2" || newTurn.Decision != "follow_selection" {
		t.Fatal("new turn ignored model change")
	}
}

func TestModelSwitchRejectsRouteWithoutSupportingModel(t *testing.T) {
	d := c2Document()
	d.Providers[0].Models = d.Providers[0].Models[:1]
	h := newConfigHarness(t, d)
	beforeSelection, _ := h.r.CurrentSelection("build")
	before, _ := os.ReadFile(h.path)
	if _, err := h.r.SwitchModel(context.Background(), "build", "m2"); err == nil {
		t.Fatal("model switch accepted a plan item that cannot serve the new model")
	}
	afterSelection, _ := h.r.CurrentSelection("build")
	after, _ := os.ReadFile(h.path)
	if beforeSelection != afterSelection || string(before) != string(after) {
		t.Fatal("rejected model switch changed authority")
	}
	_, err := h.r.SwitchModel(context.Background(), "build", "outside")
	hotCode(t, err, CodeModelNotInLink)
}

func TestContinuationCacheBoundariesUsePinnedProviderClock(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		ttl                   int
		delta                 time.Duration
		role, decision, model string
	}{
		{"equal", 1, time.Second, "assistant", "turn_continuation", "m1"},
		{"one_ms_over", 1, time.Second + time.Millisecond, "assistant", "cache_expired", "m2"},
		{"zero", 0, 0, "assistant", "cache_expired", "m2"},
		{"new_message", 1, 0, "user", "follow_selection", "m2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := c2Document()
			d.Providers[0].CacheTTLSeconds = &tc.ttl
			currentTTL := 0 // The selected provider's TTL must not expire pinned a.
			d.Providers[1].CacheTTLSeconds = &currentTTL
			h := newConfigHarness(t, d)
			first := h.begin(t, "user")
			h.r.End(first, h.now, nil, false)
			if _, err := h.r.SwitchModel(context.Background(), "build", "m2"); err != nil {
				t.Fatal(err)
			}
			if _, err := h.r.Pin(context.Background(), "build", "b", ""); err != nil {
				t.Fatal(err)
			}
			h.now = h.now.Add(tc.delta)
			next := h.begin(t, tc.role)
			if next.Decision != tc.decision || next.Route.ModelID != tc.model {
				t.Fatalf("decision=%s model=%s", next.Decision, next.Route.ModelID)
			}
		})
	}
}

func TestDeletedLinkReusesNameWithoutAffinityOrLateFailure(t *testing.T) {
	h := newConfigHarness(t, c2Document())
	old := h.begin(t, "user")
	d := c2Document()
	d.Links = []credentials.RouterLink{}
	d.Providers = d.Providers[1:]
	h.update(t, d)
	if counter := h.r.runtime.accountCounter("a"); counter != nil && counter.Load() != 0 {
		// Admission alone no longer registers an actual account; the attempt
		// lease owns that count, so a removed idle account has no counter.
		t.Fatal("admission fabricated an actual-send counter")
	}
	_, _, err := h.r.Begin(context.Background(), "build", strings.Repeat("a", 64), hotRequest(t, "user"), h.now)
	hotCode(t, err, "endpoint_not_found")
	if _, err := h.st.LoadTurnBinding(context.Background(), strings.Repeat("a", 64), "build"); !storeMissing(err) {
		t.Fatal("deleted link kept binding", err)
	}
	if _, err := h.st.LoadEndpointSelection(context.Background(), "build"); !storeMissing(err) {
		t.Fatal("deleted link kept selection", err)
	}
	d.Links = c2Document().Links
	d.Links[0].Route = []routepolicy.Card{{Provider: "b"}}
	d.Links[0].Model = "m2"
	h.update(t, d)
	next := h.begin(t, "user")
	if next.Route.ProviderID != "b" || next.Route.ModelID != "m2" || next.Decision != "new_session" {
		t.Fatal("reused link inherited affinity")
	}
	finishedMS := h.now.Add(time.Second).UnixMilli()
	if err := h.st.Complete(context.Background(), store.Completion{RequestID: old.RequestID, FinishedAtMS: &finishedMS, Status: "completed", CommitState: "yes"}); err != nil {
		t.Fatal(err)
	}
	if binding, err := h.st.LoadTurnBinding(context.Background(), next.SessionHMAC, "build"); err != nil || binding.ProviderID != "b" || binding.ModelID != "m2" {
		t.Fatal("late durable completion rewrote the recreated pair", err)
	}
	h.r.End(old, h.now, nil, true)
	if counter := h.r.runtime.accountCounter("a"); counter != nil && counter.Load() != 0 {
		t.Fatal("late completion leaked old counter")
	}
	if obs := h.r.Observations(); len(obs) != 1 || obs[0].Failed || obs[0].Inflight != 1 {
		t.Fatal("late completion affected new link", obs)
	}
	continuation := h.begin(t, "assistant")
	if continuation.Decision != "turn_continuation" || continuation.Route.ModelID != "m2" {
		t.Fatal("late completion affected new binding")
	}
	back, _ := credentials.ReadRouter(h.path)
	if !reflect.DeepEqual(back.Retired.Providers, []string{"a"}) {
		t.Fatal("removed provider not retired")
	}
}

func TestConfigCandidateReferenceFailureHasSafeField(t *testing.T) {
	h := newConfigHarness(t, c2Document())
	d := c2Document()
	d.Providers[0].Auth = credentials.RouterAuth{Type: "env", Env: "C2_MISSING_FAKE_KEY"}
	h.r.resolve = func(context.Context, credentials.Ref) (string, error) { return "", hotExternalError{} }
	before, _ := os.ReadFile(h.path)
	_, err := h.r.PutConfig(context.Background(), ConfigUpdate{BaseRevision: h.r.runtime.Load().Revision(), Models: d.Models, Providers: d.Providers, Links: d.Links})
	var field *credentials.RouterValidationError
	if !errors.As(err, &field) || field.Path != "providers[0].auth" {
		t.Fatalf("unavailable candidate source is not field validation: %v", err)
	}
	after, _ := os.ReadFile(h.path)
	if string(before) != string(after) {
		t.Fatal("unavailable candidate committed")
	}
}

func TestConfigForcedPairsAndFailureModelIsolation(t *testing.T) {
	for _, mode := range []string{"provider_removed", "provider_unselected", "model_unselected", "model_unsupported", "credential", "previous_model_failed"} {
		t.Run(mode, func(t *testing.T) {
			h := newConfigHarness(t, c2Document())
			old := h.begin(t, "user")
			h.r.End(old, h.now, nil, mode == "previous_model_failed")
			d := c2Document()
			d.Links[0].Model = "m2"
			d.Links[0].Providers = []string{"b", "a"}
			switch mode {
			case "provider_removed":
				d.Providers = d.Providers[1:]
				d.Links[0].Route = []routepolicy.Card{{Provider: "b"}}
			case "provider_unselected":
				d.Links[0].Route = []routepolicy.Card{{Provider: "b"}}
			case "model_unselected":
				d.Links[0].Models = []string{"m2"}
				d.Links[0].Route = []routepolicy.Card{{Provider: "b"}}
			case "model_unsupported":
				d.Providers[0].Models = d.Providers[0].Models[1:]
				d.Links[0].Route = []routepolicy.Card{{Provider: "b"}}
			}
			h.update(t, d)
			if mode == "credential" {
				h.r.resolve = func(ctx context.Context, ref credentials.Ref) (string, error) {
					if ref.ProviderID == "a" {
						return "", hotExternalError{}
					}
					return credentials.Resolve(ctx, ref)
				}
				if _, err := h.r.Pin(context.Background(), "build", "b", ""); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "previous_model_failed" {
				// A failure from m1 must not affect the replacement m2 binding, even
				// when both models use the same provider and the old result is latest.
				newTurn := h.begin(t, "user")
				if newTurn.Route.ModelID != "m2" {
					t.Fatal("fixture did not move model")
				}
				if _, err := h.r.SwitchModel(context.Background(), "build", "m1"); err != nil {
					t.Fatal(err)
				}
			}
			next := h.begin(t, "assistant")
			if mode == "provider_unselected" {
				if next.Decision != "turn_continuation" || next.Route.ProviderID != "a" || next.Route.ModelID != "m1" {
					t.Fatal("legacy list disrupted compatible continuation")
				}
				return
			}
			if mode == "previous_model_failed" {
				if next.Decision != "turn_continuation" || next.Route.ModelID != "m2" {
					t.Fatal("failure from another model moved binding")
				}
				return
			}
			if next.Decision != "forced_switch" || next.Route.ModelID != "m2" {
				t.Fatalf("invalid pair not forced: %s/%s", next.Decision, next.Route.ModelID)
			}
		})
	}
}
