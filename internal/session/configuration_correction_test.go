package session

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"sluice/internal/credentials"
	"sluice/internal/routepolicy"
)

func TestConfigUnchangedAuthDoesNotResolve(t *testing.T) {
	for _, auth := range []credentials.RouterAuth{
		{Type: "api", Key: "fake-a"},
		{Type: "env", Env: "C2_FAKE_UNAVAILABLE"},
		{Type: "opencode", Ref: "fake-unavailable"},
	} {
		for _, keep := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/keep=%t", auth.Type, keep), func(t *testing.T) {
				doc := c2Document()
				doc.Providers[0].Auth = auth
				h := newConfigHarness(t, doc)
				calls := 0
				h.r.resolve = func(context.Context, credentials.Ref) (string, error) {
					calls++
					return "", hotExternalError{}
				}
				if keep {
					doc.Providers[0].Auth = credentials.RouterAuth{Type: "keep"}
				}
				doc.Links = append(doc.Links, credentials.RouterLink{ID: "tester", Model: "m1", Models: []string{"m1", "m2"}, Route: []routepolicy.Card{}})
				h.update(t, doc)
				if _, err := h.r.SwitchModel(context.Background(), "build", "m2"); err != nil {
					t.Fatal("selected unavailable credential blocked model switch", err)
				}
				if _, err := h.r.SwitchModel(context.Background(), "tester", "m2"); err != nil {
					t.Fatal("unrelated unavailable credential blocked model switch", err)
				}
				if calls != 0 {
					t.Fatalf("unchanged credentials resolved %d times", calls)
				}
			})
		}
	}
}

func TestConfigAuthPreflightDoesNotBypassStructuralValidation(t *testing.T) {
	for _, mode := range []string{"same_key", "new_key", "invalid_new_key", "invalid_unchanged_provider"} {
		t.Run(mode, func(t *testing.T) {
			h := newConfigHarness(t, c2Document())
			h.r.resolve = func(context.Context, credentials.Ref) (string, error) {
				t.Fatal("API credential must not resolve before commit")
				return "", nil
			}
			doc := c2Document()
			wantPath := ""
			switch mode {
			case "new_key":
				doc.Providers[0].Auth.Key = "fake-new-key"
			case "invalid_new_key":
				doc.Providers[0].Auth.Key = "PRIVATE INVALID KEY"
				wantPath = "providers[0].auth"
			case "invalid_unchanged_provider":
				doc.Providers[1].Models[0].Model = "missing"
				wantPath = "providers[1].models[0]"
			}
			view := h.r.runtime.Load()
			before, err := os.ReadFile(h.path)
			if err != nil {
				t.Fatal(err)
			}
			_, err = h.r.PutConfig(context.Background(), ConfigUpdate{BaseRevision: view.Revision(), Models: doc.Models, Providers: doc.Providers, Links: doc.Links})
			if wantPath == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			var field *credentials.RouterValidationError
			if !errors.As(err, &field) || field.Path != wantPath {
				t.Fatalf("want validation at %s, got %v", wantPath, err)
			}
			after, err := os.ReadFile(h.path)
			if err != nil || string(before) != string(after) || h.r.runtime.Load() != view {
				t.Fatal("invalid candidate changed authority", err)
			}
		})
	}
}

func TestModelSwitchDoesNotResolveUnavailableAuth(t *testing.T) {
	for _, kind := range []string{"env", "opencode"} {
		for _, selected := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/selected=%t", kind, selected), func(t *testing.T) {
				doc := c2Document()
				doc.Providers[0].Auth = credentials.RouterAuth{Type: "env", Env: "C2_FAKE_UNAVAILABLE"}
				if kind == "opencode" {
					doc.Providers[0].Auth = credentials.RouterAuth{Type: "opencode", Ref: "fake-unavailable"}
				}
				if !selected {
					doc.Links[0].Providers = []string{"b"}
				}
				h := newConfigHarness(t, doc)
				calls := 0
				h.r.resolve = func(context.Context, credentials.Ref) (string, error) {
					calls++
					return "", hotExternalError{}
				}
				result, err := h.r.SwitchModel(context.Background(), "build", "m2")
				if err != nil || !result.Changed || result.Model != "m2" || calls != 0 {
					t.Fatalf("model switch resolved credentials: calls=%d error=%v", calls, err)
				}
			})
		}
	}
}

func TestContinuationExpiryRequiresDifferentPair(t *testing.T) {
	for _, pair := range []string{"same", "model", "provider", "both"} {
		for _, tc := range []struct {
			name  string
			ttl   int
			delta time.Duration
		}{
			{"hot", 1, 0},
			{"boundary", 1, time.Second},
			{"expired", 1, time.Second + time.Millisecond},
			{"zero", 0, 0},
		} {
			t.Run(pair+"/"+tc.name, func(t *testing.T) {
				doc := c2Document()
				doc.Providers[0].CacheTTLSeconds = &tc.ttl
				h := newConfigHarness(t, doc)
				first := h.begin(t, "user")
				h.r.End(first, h.now, nil, false)
				if pair == "model" || pair == "both" {
					if _, err := h.r.SwitchModel(context.Background(), "build", "m2"); err != nil {
						t.Fatal(err)
					}
				}
				if pair == "provider" || pair == "both" {
					if _, err := h.r.Pin(context.Background(), "build", "b", ""); err != nil {
						t.Fatal(err)
					}
				}
				h.now = h.now.Add(tc.delta)
				wantDecision, wantProvider, wantModel := "turn_continuation", "a", "m1"
				if pair != "same" && (tc.name == "expired" || tc.name == "zero") {
					wantDecision = "cache_expired"
					if pair == "model" || pair == "both" {
						wantModel = "m2"
					}
					if pair == "provider" || pair == "both" {
						wantProvider = "b"
					}
				}
				next := h.begin(t, "assistant")
				row, err := h.st.LoadTurnRequest(context.Background(), next.RequestID)
				if err != nil || next.Decision != wantDecision || next.Route.ProviderID != wantProvider || next.Route.ModelID != wantModel || row.Decision != wantDecision || row.ProviderID != wantProvider || row.ModelID != wantModel {
					t.Fatalf("want %s/%s/%s, got %s/%s/%s (persistence: %v)", wantDecision, wantProvider, wantModel, next.Decision, next.Route.ProviderID, next.Route.ModelID, err)
				}
			})
		}
	}
}

func TestContinuationExpiryPreservesPrecedenceAndNewTurns(t *testing.T) {
	for _, mode := range []string{"removed", "failed", "same_failed", "new_same", "new_model", "new_provider"} {
		t.Run(mode, func(t *testing.T) {
			doc := c2Document()
			zero := 0
			doc.Providers[0].CacheTTLSeconds = &zero
			h := newConfigHarness(t, doc)
			first := h.begin(t, "user")
			h.r.End(first, h.now, nil, mode == "failed" || mode == "same_failed")
			wantDecision, provider, model, role := "turn_continuation", "a", "m1", "assistant"
			switch mode {
			case "removed":
				doc.Providers = doc.Providers[1:]
				doc.Links[0].Route = []routepolicy.Card{{Provider: "b"}}
				h.update(t, doc)
				wantDecision, provider = "forced_switch", "b"
			case "failed", "new_model":
				if _, err := h.r.SwitchModel(context.Background(), "build", "m2"); err != nil {
					t.Fatal(err)
				}
				wantDecision, model = "follow_after_failure", "m2"
			case "new_provider":
				if _, err := h.r.Pin(context.Background(), "build", "b", ""); err != nil {
					t.Fatal(err)
				}
				provider = "b"
			}
			if mode == "new_same" {
				role, wantDecision = "user", "same_provider"
			} else if mode == "new_model" || mode == "new_provider" {
				role, wantDecision = "user", "follow_selection"
			}
			h.now = h.now.Add(time.Hour)
			next := h.begin(t, role)
			if next.Decision != wantDecision || next.Route.ProviderID != provider || next.Route.ModelID != model {
				t.Fatalf("want %s/%s/%s, got %s/%s/%s", wantDecision, provider, model, next.Decision, next.Route.ProviderID, next.Route.ModelID)
			}
		})
	}
}
