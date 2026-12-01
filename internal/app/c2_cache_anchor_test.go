package app

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"sluice/internal/credentials"
	"sluice/internal/session"
	"sluice/internal/store"
)

func TestC2SnapshotCacheAnchorUsesAdmissionAcrossCompletionAndRestart(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(map[bool]string{false: "same_core", true: "restart"}[restart], func(t *testing.T) {
			ctx := context.Background()
			now := time.UnixMilli(0).UTC()
			d, runtime, _, path, p := c2MutationCompositionFull(t, func(h *seams) { h.now = func() time.Time { return now } })
			doc, err := credentials.ReadRouter(path)
			if err != nil {
				t.Fatal(err)
			}
			ttl := 1
			doc.Providers[0].CacheTTLSeconds = &ttl
			if _, err := d.router.PutConfig(ctx, session.ConfigUpdate{BaseRevision: runtime.Load().Revision(), Models: doc.Models, Providers: doc.Providers, Links: doc.Links}); err != nil {
				t.Fatal(err)
			}
			begin := func(role string) *session.RequestSelection {
				t.Helper()
				request, err := d.validate([]byte(`{"model":"router","messages":[{"role":"` + role + `","content":"x"}]}`))
				if err != nil {
					t.Fatal(err)
				}
				sel, _, err := d.router.Begin(ctx, "build", strings.Repeat("a", 64), request, now)
				if err != nil {
					t.Fatal(err)
				}
				return sel
			}
			first := begin("user")
			p.generate(ctx)
			snapshot, err := p.Latest(ctx)
			if err != nil || snapshot.Status.InflightRequests != 1 || len(snapshot.Sessions) != 1 || snapshot.Sessions[0].InflightRequests != 1 {
				t.Fatal("inflight projection", err)
			}
			now = time.UnixMilli(500).UTC()
			finished, duration := int64(500), int64(500)
			if err := p.store.Complete(ctx, store.Completion{RequestID: first.RequestID, FinishedAtMS: &finished, DurationMS: &duration, Status: "completed", CommitState: "yes"}); err != nil {
				t.Fatal(err)
			}
			record, err := p.store.LoadTurnRequest(ctx, first.RequestID)
			if err != nil || record.FinishedAtMS == nil || *record.FinishedAtMS != 500 {
				t.Fatal("actual durable finish changed", err)
			}
			d.router.End(first, now, nil, false)
			if _, err := d.router.SwitchModel(ctx, "build", "small"); err != nil {
				t.Fatal(err)
			}
			checkAnchor := func() {
				t.Helper()
				p.generate(ctx)
				s, err := p.Latest(ctx)
				if err != nil || s.DataState != "ready" || len(s.Sessions) != 1 || len(s.RecentRequests) != 1 {
					t.Fatal("history unavailable", err)
				}
				if s.Sessions[0].LastActivityAt != "1970-01-01T00:00:00Z" {
					t.Errorf("cache anchor advanced on completion: %s", s.Sessions[0].LastActivityAt)
				}
				if s.Status.InflightRequests != 0 || s.Sessions[0].InflightRequests != 0 || s.Counts.SessionsTotal == nil || *s.Counts.SessionsTotal != 1 || s.Counts.RequestsRetainedTotal == nil || *s.Counts.RequestsRetainedTotal != 1 {
					t.Error("completion counts changed")
				}
				// Existing request timestamps serialize at whole-second precision.
				if r := s.RecentRequests[0]; r.FinishedAt == nil || *r.FinishedAt != "1970-01-01T00:00:00Z" || r.DurationMS == nil || *r.DurationMS != 500 || r.Status != "completed" {
					t.Error("actual completion metadata changed")
				}
				// Exercise independent public ownership, not a borrowed runtime row.
				s.Sessions[0].LastActivityAt = "mutated"
			}
			now = time.UnixMilli(1001).UTC()
			checkAnchor()
			if restart {
				d.router, err = session.NewRouter(session.RouterDeps{Runtime: runtime, Store: p.store, Now: func() time.Time { return now }})
				if err != nil {
					t.Fatal(err)
				}
				checkAnchor()
			}
			next := begin("assistant")
			if next.Decision != "cache_expired" || next.Route.ModelID != "small" {
				t.Fatalf("Core disagrees with public TTL anchor: %s/%s", next.Decision, next.Route.ModelID)
			}
			p.generate(ctx)
			snapshot, err = p.Latest(ctx)
			if err != nil || snapshot.Sessions[0].LastActivityAt != "1970-01-01T00:00:01.001Z" || snapshot.Status.InflightRequests != 1 {
				t.Fatal("new admission not projected", err)
			}
			if raw, err := json.Marshal(snapshot); err != nil || strings.Contains(string(raw), "C1_FAKE_SECRET") {
				t.Fatal("snapshot serialization/privacy")
			}
		})
	}
}
