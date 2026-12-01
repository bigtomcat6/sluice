package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"sluice/internal/configured"
	"sluice/internal/control"
	"sluice/internal/credentials"
)

func TestC4SnapshotProjectsOnlyLastObservedCredentialState(t *testing.T) {
	reads := 0
	available := false
	d, runtime, _, _, p := c2MutationCompositionFull(t, func(h *seams) {
		h.resolveCredential = func(context.Context, credentials.Ref) (string, error) {
			reads++
			if !available {
				return "", errors.New("C4_PRIVATE_ERROR")
			}
			return "C4_PRIVATE_KEY", nil
		}
	})
	ctx := context.Background()
	route, err := runtime.Load().Graph().Route("build", "fake")
	if err != nil {
		t.Fatal(err)
	}
	check := func(want string, wantReads int) {
		t.Helper()
		p.generate(ctx)
		s, err := p.Latest(ctx)
		if err != nil {
			t.Fatal(err)
		}
		s.Providers[0].CredentialState = "unavailable"
		fresh, _ := p.Latest(ctx)
		if fresh.Providers[0].CredentialState != want {
			t.Fatal("Latest borrowed credential state")
		}
		s = fresh
		for _, candidate := range []bool{false, true} {
			runtime.DecisionRW.RLock()
			static := p.routingStaticProjection(time.Now(), runtime.Load(), candidate)
			runtime.DecisionRW.RUnlock()
			if err := validateRoutingStaticSnapshotBudget(*p.loaded, runtime.Load(), p.configPath, static); err != nil {
				t.Fatal(err)
			}
			for _, snapshot := range []control.Snapshot{s, static} {
				wire, err := json.Marshal(snapshot)
				if err != nil {
					t.Fatal(err)
				}
				var raw struct {
					Providers []map[string]any `json:"providers"`
				}
				if err := json.Unmarshal(wire, &raw); err != nil {
					t.Fatal(err)
				}
				for _, provider := range raw.Providers {
					if provider["credential_state"] != want {
						t.Fatalf("credential_state=%v want %s", provider["credential_state"], want)
					}
					for key := range provider {
						if strings.HasPrefix(key, "credential_") && key != "credential_source" && key != "credential_state" {
							t.Fatalf("private credential field %s", key)
						}
					}
				}
				if strings.Contains(string(wire), "C4_PRIVATE") {
					t.Fatal("private marker leaked")
				}
				for _, private := range []string{route.Credential.Path, route.Credential.Env} {
					if private != "" && strings.Contains(string(wire), private) {
						t.Fatal("credential reference leaked")
					}
				}
				if _, err := control.DecodeSnapshot(wire, snapshot.CoreBuild); err != nil {
					t.Fatal(err)
				}
			}
		}
		if reads != wantReads {
			t.Fatalf("snapshot read credentials: reads=%d want=%d", reads, wantReads)
		}
	}
	check("not_checked", 0)
	if _, err := d.router.ResolveSelected(ctx, route); err == nil {
		t.Fatal("expected unavailable")
	}
	check("unavailable", 1)
	available = true
	check("unavailable", 1) // Changing the source is not a new observation.
	if key, err := d.router.ResolveSelected(ctx, route); err != nil || key != "C4_PRIVATE_KEY" {
		t.Fatal("resolve failed", err)
	}
	check("locally_available", 2)
	available = false
	check("locally_available", 2)
}

func TestC4CandidateBudgetReservesWidestCredentialState(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	p, _, _, _ := hotProducer(t)
	base := p.runtime.Load()
	// Grow only valid static model metadata to find the real serialized reserve
	// boundary, then prove an observation cannot change candidate admission.
	accepts := func(padding int, state string) bool {
		t.Helper()
		providers := base.Graph().Providers()
		providers[0].ModelOrder = nil
		for i := 0; i < 256; i++ {
			n := min(padding, 255)
			padding -= n
			providers[0].Models[fmt.Sprintf("padding-%03d", i)] = configured.ModelSpec{WireModel: "x" + strings.Repeat("<", n), Limit: configured.Limit{Context: 8192, Output: 4096}}
		}
		graph, err := configured.CompileGraph(configured.GraphInput{Schema4: true, DataAddr: p.loaded.Server.DataAddr, ControlAddr: p.loaded.Server.ControlAddr, Providers: providers, Endpoints: base.Graph().Endpoints()})
		if err != nil {
			t.Fatal(err)
		}
		view, err := configured.NewView(graph, base.Accounts(), base.Revision())
		if err != nil {
			t.Fatal(err)
		}
		p.runtime.DecisionRW.RLock()
		s := p.routingStaticProjection(time.Now(), view, true)
		p.runtime.DecisionRW.RUnlock()
		for i := range s.Providers {
			s.Providers[i].CredentialState = state
		}
		if err := validateRoutingSnapshotMetadata(*p.loaded, view, p.configPath, s); err != nil {
			t.Fatal("invalid boundary fixture", err)
		}
		before, _ := json.Marshal(s)
		err = validateRoutingStaticSnapshotBudget(*p.loaded, view, p.configPath, s)
		after, _ := json.Marshal(s)
		if string(before) != string(after) {
			t.Fatal("budget mutated caller state")
		}
		return err == nil
	}
	low, high := 0, 256*255
	if !accepts(low, "not_checked") || accepts(high, "not_checked") {
		t.Fatal("fixture does not bracket byte boundary")
	}
	for low+1 < high {
		mid := (low + high) / 2
		if accepts(mid, "not_checked") {
			low = mid
		} else {
			high = mid
		}
	}
	for _, state := range []string{"not_checked", "locally_available", "unavailable"} {
		if !accepts(low, state) || accepts(high, state) {
			t.Fatalf("candidate admission depends on observed enum width: %s", state)
		}
	}
}

func TestC4CandidateNewProviderDefaultsWithoutCredentialReads(t *testing.T) {
	reads := 0
	d, runtime, _, _, p := c2MutationCompositionFull(t, func(h *seams) {
		h.resolveCredential = func(context.Context, credentials.Ref) (string, error) { reads++; return "C4_PRIVATE_KEY", nil }
	})
	base := runtime.Load()
	route, err := base.Graph().Route("build", "fake")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.router.ResolveSelected(context.Background(), route); err != nil {
		t.Fatal(err)
	}
	providers := base.Graph().Providers()
	added := providers[0]
	added.ID = "new-provider"
	providers = append(providers, added)
	graph, err := configured.CompileGraph(configured.GraphInput{Schema4: true, DataAddr: p.loaded.Server.DataAddr, ControlAddr: p.loaded.Server.ControlAddr, Providers: providers, Endpoints: base.Graph().Endpoints()})
	if err != nil {
		t.Fatal(err)
	}
	view, err := configured.NewView(graph, append(base.Accounts(), configured.AccountMetadata{ID: added.ID}), base.Revision())
	if err != nil {
		t.Fatal(err)
	}
	runtime.DecisionRW.RLock()
	s := p.routingStaticProjection(time.Now(), view, true)
	runtime.DecisionRW.RUnlock()
	if s.Providers[0].CredentialState != "locally_available" || s.Providers[1].CredentialState != "not_checked" || reads != 1 {
		t.Fatal("candidate confused unobserved provider with old observation or read credentials")
	}
	if err := validateRoutingStaticSnapshotBudget(*p.loaded, view, p.configPath, s); err != nil {
		t.Fatal(err)
	}
	for _, state := range []string{"", "invalid", "not_required"} {
		s.Providers[1].CredentialState = state
		if err := validateRoutingStaticSnapshotBudget(*p.loaded, view, p.configPath, s); !errors.Is(err, control.ErrSnapshotStaticBudget) {
			t.Fatal("invalid producer state accepted")
		}
	}
}
