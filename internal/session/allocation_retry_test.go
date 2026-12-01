package session

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/capacity"
	"sluice/internal/configured"
	"sluice/internal/gateway"
	"sluice/internal/routepolicy"
	"sluice/internal/store"
	"sluice/internal/upstream"
)

func t19Bool(v bool) *bool       { return &v }
func t19Int64(v int64) *int64    { return &v }
func t19String(v string) *string { return &v }

// t19Harness freezes every endpoint at the requested attempts budget on the
// deterministic sequential route other[b,c].
func t19Harness(t *testing.T, attempts int) *admissionHarness {
	t.Helper()
	in := admissionGraphInput(map[string]int{})
	for i := range in.Endpoints {
		in.Endpoints[i].Attempts = attempts
	}
	return allocationHarnessFromInput(t, in)
}

// t19ExternalHarness adds a one-member allocation group followed by an outer
// legacy provider, so a legal cursor advance leaves allocation scope.
func t19ExternalHarness(t *testing.T, attempts int) *admissionHarness {
	t.Helper()
	in := admissionGraphInput(map[string]int{})
	in.Policy.Groups = append(in.Policy.Groups, routepolicy.Group{
		ID: "single", Name: "Single", Kind: routepolicy.KindAllocation, Mode: "sequential",
		Members: []routepolicy.Card{{Provider: "b"}},
	})
	for i := range in.Endpoints {
		in.Endpoints[i].Attempts = attempts
	}
	in.Endpoints = append(in.Endpoints, configured.EndpointSpec{
		ID: "external", Model: "m1", Models: []string{"m1"}, Attempts: attempts,
		Limit: configured.Limit{Context: 8192, Output: 4096},
		Route: []routepolicy.Card{{Group: "single"}, {Provider: "c"}},
	})
	return allocationHarnessFromInput(t, in)
}

func t19Start(t *testing.T, h *admissionHarness, endpoint, hash string) *RequestSelection {
	t.Helper()
	sel, _ := commitPrepared(t, h, h.prepareRequest(t, endpoint, hash, "user"))
	return sel
}

func t19Begin(t *testing.T, h *admissionHarness, sel *RequestSelection, provider string) *AttemptLease {
	t.Helper()
	lease, _, err := h.r.BeginAttempt(context.Background(), sel, provider)
	if err != nil {
		t.Fatalf("begin %s: %v", provider, err)
	}
	lease.End()
	return lease
}

func t19Finish429(t *testing.T, h *admissionHarness, sel *RequestSelection, number int64) store.AttemptOutcome {
	t.Helper()
	out := store.AttemptOutcome{
		RequestID: sel.RequestID, Number: number, FinishedAtMS: h.now.Add(25 * time.Millisecond).UnixMilli(),
		Status: "failed", CommitState: "no",
		UpstreamStatus: t19Int64(429), ErrorCode: t19String(gateway.CodeUpstreamRateLimited),
		DispatchStarted: t19Bool(true),
	}
	if err := h.r.FinishAttempt(context.Background(), out); err != nil {
		t.Fatalf("finish 429 attempt %d: %v", number, err)
	}
	return out
}

// t19Evidence uses the production bounded classifier for a complete empty-body
// 429. No provider or network call is involved.
func t19Evidence(t *testing.T, h *admissionHarness, sel *RequestSelection, out store.AttemptOutcome, provider string) AllocationRetryEvidence {
	t.Helper()
	spec, ok := h.view.Graph().Provider(provider)
	if !ok {
		t.Fatalf("missing provider %s", provider)
	}
	observation, err := upstream.ReadHTTPFailure(strings.NewReader(""), 429, upstream.NewFailureClassifier(spec))
	if err != nil {
		t.Fatalf("classify 429: %v", err)
	}
	if !observation.Failure.CanFallback {
		t.Fatalf("classifier did not mark the 429 fallback-eligible: %+v", observation.Failure)
	}
	return AllocationRetryEvidence{
		Attempt: out.Number, Outcome: out, Failure: observation.Failure,
		Complete: true, Uncommitted: true,
	}
}

func t19AttemptRows(t *testing.T, h *admissionHarness, sel *RequestSelection) []store.AttemptRecord {
	t.Helper()
	rows, err := h.st.ReadAttempts(context.Background(), sel.RequestID)
	if err != nil {
		t.Fatalf("read attempts: %v", err)
	}
	return rows
}

func t19FailedAttempt(t *testing.T, h *admissionHarness, sel *RequestSelection) {
	t.Helper()
	out := store.AttemptOutcome{
		RequestID: sel.RequestID, Number: 1, FinishedAtMS: h.now.Add(25 * time.Millisecond).UnixMilli(),
		Status: "failed", CommitState: "no", ErrorCode: t19String("upstream_503"),
		DispatchStarted: t19Bool(true),
	}
	if err := h.r.FinishAttempt(context.Background(), out); err != nil {
		t.Fatalf("finish failed attempt: %v", err)
	}
}

func t19RetainPending(t *testing.T, h *admissionHarness, sel *RequestSelection, out store.AttemptOutcome) {
	t.Helper()
	finished := out.FinishedAtMS
	job, err := h.r.PrepareFinalizeFailover(sel, store.FailoverFinalization{
		Completion: store.Completion{
			RequestID: sel.RequestID, FinishedAtMS: &finished, Status: "failed", CommitState: "no",
			DispatchStarted: t19Bool(true),
		},
		FinalAttempt: &out, State: "used",
	}, nil)
	if err != nil || job == nil {
		t.Fatalf("prepare finalization barrier: %+v, %v", job, err)
	}
	h.r.RetainFinalizePending(job)
}

func t19ChangePublicationEpoch(t *testing.T, h *admissionHarness) {
	t.Helper()
	current := h.r.allocation.Load()
	if current == nil || len(current.epochs) == 0 {
		t.Fatal("fixture has no allocation epochs")
	}
	next := &allocationPublicationState{
		phase: current.phase, diskRevision: current.diskRevision,
		epochs: make(map[allocationEpochKey]store.AllocationEpoch, len(current.epochs)),
	}
	for key, epoch := range current.epochs {
		epoch.Epoch++
		next.epochs[key] = epoch
	}
	h.r.allocation.Store(next)
}

func TestAllocationRetryPermitCannotEscape(t *testing.T) {
	t.Run("legacy scope", func(t *testing.T) {
		h := t19Harness(t, 2)
		sel, _, err := h.r.Begin(context.Background(), "legacy", strings.Repeat("a", 64), hotRequest(t, "user"), h.now)
		if err != nil {
			t.Fatalf("begin legacy route: %v", err)
		}
		lease := t19Begin(t, h, sel, sel.Route.ProviderID)
		if sel.ActualScope() != allocationScopeLegacy || sel.AllocationFacts() != nil {
			t.Fatalf("fixture scope = %s", sel.ActualScope())
		}
		out := t19Finish429(t, h, sel, lease.Number)
		if _, err := h.r.PrepareAllocationRetry(sel, t19Evidence(t, h, sel, out, sel.Route.ProviderID)); err == nil {
			t.Fatal("legacy send received an allocation retry permit")
		}
	})

	t.Run("current external scope", func(t *testing.T) {
		h := t19ExternalHarness(t, 3)
		hash := strings.Repeat("b", 64)
		sel := t19Start(t, h, "external", hash)
		if sel.Route.ProviderID != "b" || sel.ActualScope() != allocationScope {
			t.Fatalf("initial target = %+v scope=%s", sel.Route, sel.ActualScope())
		}
		first := t19Begin(t, h, sel, "b")
		t19Finish429(t, h, sel, first.Number)
		path := sel.AllocationPath()
		if path == nil {
			t.Fatal("missing initial allocation path")
		}
		next, err := sel.NextAllocation(AllocationAdvance{Key: allocationSourceKey(path.Source), Cause: allocationAdvanceHTTP})
		if err != nil || selectedProvider(t, h.r, capacity.Holder{Session: hash, Route: "external"}, next) != "c" {
			t.Fatalf("advance off allocation = %+v, %v", next, err)
		}
		if sel.ActualScope() != allocationScopeLegacy {
			t.Fatalf("outer send scope = %s", sel.ActualScope())
		}
		outer := t19Begin(t, h, sel, "c")
		out := t19Finish429(t, h, sel, outer.Number)
		if _, err := h.r.PrepareAllocationRetry(sel, t19Evidence(t, h, sel, out, "c")); err == nil {
			t.Fatal("outer legacy send received an allocation retry permit")
		}
	})

	t.Run("incomplete or committed evidence", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			edit func(*AllocationRetryEvidence)
		}{
			{"incomplete body", func(e *AllocationRetryEvidence) { e.Complete = false }},
			{"committed response", func(e *AllocationRetryEvidence) { e.Uncommitted = false }},
			{"no finite classification", func(e *AllocationRetryEvidence) { e.Failure = upstream.Failure{} }},
			{"veto classification", func(e *AllocationRetryEvidence) {
				e.Failure = upstream.Failure{Class: upstream.FailureRequest, Evidence: upstream.EvidenceHTTPStatus, CanFallback: false}
			}},
			{"not a 429", func(e *AllocationRetryEvidence) {
				e.Outcome.UpstreamStatus = t19Int64(503)
			}},
			{"not dispatched", func(e *AllocationRetryEvidence) { e.Outcome.DispatchStarted = t19Bool(false) }},
			{"wrong status", func(e *AllocationRetryEvidence) { e.Outcome.Status = "completed" }},
			{"wrong commit state", func(e *AllocationRetryEvidence) { e.Outcome.CommitState = "yes" }},
			{"wrong attempt", func(e *AllocationRetryEvidence) { e.Attempt = 2; e.Outcome.Number = 2 }},
			{"wrong request", func(e *AllocationRetryEvidence) { e.Outcome.RequestID = strings.Repeat("f", 32) }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				h := t19Harness(t, 3)
				sel := t19Start(t, h, "seq", strings.Repeat("c", 64))
				lease := t19Begin(t, h, sel, "b")
				out := t19Finish429(t, h, sel, lease.Number)
				e := t19Evidence(t, h, sel, out, "b")
				tc.edit(&e)
				if _, err := h.r.PrepareAllocationRetry(sel, e); err == nil {
					t.Fatal("ineligible evidence received a permit")
				}
				if rows := t19AttemptRows(t, h, sel); len(rows) != 1 {
					t.Fatalf("rejected permit changed attempts: %+v", rows)
				}
			})
		}
	})

	t.Run("attempt not durable", func(t *testing.T) {
		h := t19Harness(t, 3)
		sel := t19Start(t, h, "seq", strings.Repeat("d", 64))
		out := store.AttemptOutcome{
			RequestID: sel.RequestID, Number: 1, FinishedAtMS: h.now.UnixMilli(),
			Status: "failed", CommitState: "no", UpstreamStatus: t19Int64(429),
			DispatchStarted: t19Bool(true),
		}
		if _, err := h.r.PrepareAllocationRetry(sel, t19Evidence(t, h, sel, out, "b")); err == nil {
			t.Fatal("permit issued without a durable attempt")
		}
	})

	t.Run("terminal and pending requests", func(t *testing.T) {
		h := t19Harness(t, 3)
		sel := t19Start(t, h, "seq", strings.Repeat("e", 64))
		lease := t19Begin(t, h, sel, "b")
		out := t19Finish429(t, h, sel, lease.Number)
		t19RetainPending(t, h, sel, out)
		if _, err := h.r.PrepareAllocationRetry(sel, t19Evidence(t, h, sel, out, "b")); err == nil {
			t.Fatal("pending request received a permit")
		}

		other := t19Start(t, h, "seq", strings.Repeat("f", 64))
		otherLease := t19Begin(t, h, other, "b")
		otherOut := t19Finish429(t, h, other, otherLease.Number)
		h.r.End(other, h.now, nil, false)
		if _, err := h.r.PrepareAllocationRetry(other, t19Evidence(t, h, other, otherOut, "b")); err == nil {
			t.Fatal("terminal request received a permit")
		}
	})

	t.Run("old attempt and used permit", func(t *testing.T) {
		h := t19Harness(t, 3)
		sel := t19Start(t, h, "seq", strings.Repeat("0", 63)+"a")
		first := t19Begin(t, h, sel, "b")
		firstOut := t19Finish429(t, h, sel, first.Number)
		firstEvidence := t19Evidence(t, h, sel, firstOut, "b")
		permit, err := h.r.PrepareAllocationRetry(sel, firstEvidence)
		if err != nil {
			t.Fatal(err)
		}
		retry, _, err := h.r.BeginAllocationRetry(context.Background(), sel, permit)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := h.r.BeginAllocationRetry(context.Background(), sel, permit); err == nil {
			t.Fatal("used permit was reusable")
		}
		retry.End()
		secondOut := t19Finish429(t, h, sel, retry.Number)
		if _, err := h.r.PrepareAllocationRetry(sel, firstEvidence); err == nil {
			t.Fatal("old attempt received a new permit")
		}
		if _, err := h.r.PrepareAllocationRetry(sel, t19Evidence(t, h, sel, secondOut, "b")); err != nil {
			t.Fatalf("latest attempt did not receive a permit: %v", err)
		}
		if rows := t19AttemptRows(t, h, sel); len(rows) != 2 {
			t.Fatalf("used permit changed attempts: %+v", rows)
		}
	})

	t.Run("target path source and epoch changes", func(t *testing.T) {
		t.Run("cursor target", func(t *testing.T) {
			h := t19Harness(t, 3)
			sel := t19Start(t, h, "seq", strings.Repeat("1", 64))
			lease := t19Begin(t, h, sel, "b")
			out := t19Finish429(t, h, sel, lease.Number)
			permit, err := h.r.PrepareAllocationRetry(sel, t19Evidence(t, h, sel, out, "b"))
			if err != nil {
				t.Fatal(err)
			}
			path := sel.AllocationPath()
			if _, err := sel.NextAllocation(AllocationAdvance{Key: allocationSourceKey(path.Source), Cause: allocationAdvanceHTTP}); err != nil {
				t.Fatal(err)
			}
			if _, _, err := h.r.BeginAllocationRetry(context.Background(), sel, permit); err == nil {
				t.Fatal("permit survived a target change")
			}
		})

		t.Run("source occurrence", func(t *testing.T) {
			h := t19Harness(t, 3)
			sel := t19Start(t, h, "seq", strings.Repeat("2", 64))
			lease := t19Begin(t, h, sel, "b")
			out := t19Finish429(t, h, sel, lease.Number)
			permit, err := h.r.PrepareAllocationRetry(sel, t19Evidence(t, h, sel, out, "b"))
			if err != nil {
				t.Fatal(err)
			}
			sel.allocation.mu.Lock()
			sel.allocation.actual.Source[0].Index++
			sel.allocation.mu.Unlock()
			if _, _, err := h.r.BeginAllocationRetry(context.Background(), sel, permit); err == nil {
				t.Fatal("permit survived a source change")
			}
		})

		t.Run("binding revision", func(t *testing.T) {
			h := t19Harness(t, 3)
			sel := t19Start(t, h, "seq", strings.Repeat("3", 64))
			lease := t19Begin(t, h, sel, "b")
			out := t19Finish429(t, h, sel, lease.Number)
			permit, err := h.r.PrepareAllocationRetry(sel, t19Evidence(t, h, sel, out, "b"))
			if err != nil {
				t.Fatal(err)
			}
			sel.allocation.mu.Lock()
			sel.allocation.actual.Nodes[0].BindingRevision++
			sel.allocation.mu.Unlock()
			if _, _, err := h.r.BeginAllocationRetry(context.Background(), sel, permit); err == nil {
				t.Fatal("permit survived a path revision change")
			}
		})

		t.Run("publication epoch", func(t *testing.T) {
			h := t19Harness(t, 3)
			sel := t19Start(t, h, "seq", strings.Repeat("4", 64))
			lease := t19Begin(t, h, sel, "b")
			out := t19Finish429(t, h, sel, lease.Number)
			permit, err := h.r.PrepareAllocationRetry(sel, t19Evidence(t, h, sel, out, "b"))
			if err != nil {
				t.Fatal(err)
			}
			t19ChangePublicationEpoch(t, h)
			if _, _, err := h.r.BeginAllocationRetry(context.Background(), sel, permit); err == nil {
				t.Fatal("permit survived a rule epoch change")
			}
		})

		t.Run("equivalent republication", func(t *testing.T) {
			h := t19Harness(t, 3)
			sel := t19Start(t, h, "seq", strings.Repeat("d", 64))
			lease := t19Begin(t, h, sel, "b")
			out := t19Finish429(t, h, sel, lease.Number)
			permit, err := h.r.PrepareAllocationRetry(sel, t19Evidence(t, h, sel, out, "b"))
			if err != nil {
				t.Fatal(err)
			}
			current := h.r.AllocationPublication()
			h.r.storeAllocationPublication(AllocationPublicationReady, strings.Repeat("e", 64), current.Epochs)
			retry, _, err := h.r.BeginAllocationRetry(context.Background(), sel, permit)
			if err != nil {
				t.Fatalf("cosmetic publication revoked the permit: %v", err)
			}
			if retry.Number != 2 || retry.Route.ProviderID != "b" {
				t.Fatalf("cosmetic publication retry = %+v", retry)
			}
			retry.End()
		})
	})

	t.Run("permit belongs to one selection", func(t *testing.T) {
		h := t19Harness(t, 3)
		sel := t19Start(t, h, "seq", strings.Repeat("5", 64))
		lease := t19Begin(t, h, sel, "b")
		out := t19Finish429(t, h, sel, lease.Number)
		permit, err := h.r.PrepareAllocationRetry(sel, t19Evidence(t, h, sel, out, "b"))
		if err != nil {
			t.Fatal(err)
		}
		other := t19Start(t, h, "seq", strings.Repeat("6", 64))
		if _, _, err := h.r.BeginAllocationRetry(context.Background(), other, permit); err == nil {
			t.Fatal("permit crossed request selections")
		}
		if _, _, err := h.r.BeginAllocationRetry(context.Background(), sel, &AllocationRetryPermit{}); err == nil {
			t.Fatal("zero permit was accepted")
		}
	})
}

func TestAllocationImageAdmissionKeepsTargetAnswersAcrossCommitSwitchAndRetry(t *testing.T) {
	for _, stage := range []string{"before commit", "after turn write", "before retry"} {
		t.Run(stage, func(t *testing.T) {
			ctx := context.Background()
			in := admissionGraphInput(nil)
			var refreshed atomic.Bool
			in.ImageEvidence = func(_, _ string) *bool {
				yes := !refreshed.Load()
				return &yes
			}
			for i := range in.Endpoints {
				in.Endpoints[i].Attempts = 3
			}
			h := allocationHarnessFromInput(t, in)
			a, err := h.r.PrepareAllocation(ctx, "seq", strings.Repeat("a", 64), imageRequest(t), h.now)
			if err != nil {
				t.Fatal(err)
			}
			switch stage {
			case "before commit":
				refreshed.Store(true)
			case "after turn write":
				h.r.beforeAllocationLivePublish = func() { refreshed.Store(true) }
			}
			sel, _ := commitPrepared(t, h, a)
			defer h.r.End(sel, h.now, nil, false)
			first := t19Begin(t, h, sel, "b")
			refreshed.Store(true)
			out := t19Finish429(t, h, sel, first.Number)
			permit, err := h.r.PrepareAllocationRetry(sel, t19Evidence(t, h, sel, out, "b"))
			if err != nil {
				t.Fatal(err)
			}
			retry, _, err := h.r.BeginAllocationRetry(ctx, sel, permit)
			if err != nil {
				t.Fatalf("retry lost the admission image answer: %v", err)
			}
			retry.End()
			t19Finish429(t, h, sel, retry.Number)
			if _, err := sel.NextAllocation(AllocationAdvance{Key: allocationSourceKey(sel.AllocationPath().Source), Cause: allocationAdvanceHTTP}); err != nil {
				t.Fatal(err)
			}
			entry, err := h.r.PrepareAllocationEntry(ctx, sel)
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := h.r.CommitAllocation(ctx, entry, allocationEntryPick(t, entry, []string{"other"}, "c")); err != nil {
				t.Fatalf("fallback commit lost the admission image answer: %v", err)
			}
			backup := t19Begin(t, h, sel, "c")
			if backup.Number != 3 || !backup.Route.Capabilities.Images {
				t.Fatalf("fallback lost the admission image answer: %+v", backup.Route)
			}
		})
	}
}

func TestAllocationRetryDurableAttempt(t *testing.T) {
	for _, tc := range []struct {
		attempts int
		resends  int
	}{
		{1, 0}, {2, 1}, {3, 2}, {4, 3},
	} {
		t.Run(fmt.Sprintf("N=%d", tc.attempts), func(t *testing.T) {
			h := t19Harness(t, tc.attempts)
			sel := t19Start(t, h, "seq", fmt.Sprintf("%064d", tc.attempts))
			lease := t19Begin(t, h, sel, "b")
			out := t19Finish429(t, h, sel, lease.Number)
			for i := 0; i < tc.resends; i++ {
				evidence := t19Evidence(t, h, sel, out, "b")
				permit, err := h.r.PrepareAllocationRetry(sel, evidence)
				if err != nil {
					t.Fatalf("resend %d permit: %v", i, err)
				}
				retry, _, err := h.r.BeginAllocationRetry(context.Background(), sel, permit)
				if err != nil {
					t.Fatalf("resend %d begin: %v", i, err)
				}
				if retry.Number != int64(i+2) || retry.Route.ProviderID != "b" {
					t.Fatalf("resend %d lease = %+v", i, retry)
				}
				retry.End()
				out = t19Finish429(t, h, sel, retry.Number)
			}
			rows := t19AttemptRows(t, h, sel)
			if len(rows) != tc.attempts {
				t.Fatalf("attempt rows = %d, want %d", len(rows), tc.attempts)
			}
			for i, row := range rows {
				if row.Provider != "b" || row.Number != int64(i+1) {
					t.Fatalf("attempt %d = %+v", i, row)
				}
			}
			if tc.resends > 0 {
				record := sel.AllocationFacts().Snapshot()
				if len(record.Attempts) != tc.attempts {
					t.Fatalf("allocation attempts = %+v", record.Attempts)
				}
				for i, attempt := range record.Attempts {
					if attempt.Number != int64(i+1) || attempt.Scope != allocationScope || attempt.Path == nil {
						t.Fatalf("allocation attempt %d = %+v", i, attempt)
					}
				}
			}
			last := t19Evidence(t, h, sel, out, "b")
			if _, err := h.r.PrepareAllocationRetry(sel, last); err == nil {
				t.Fatal("exhausted budget received another permit")
			}
			if _, _, err := h.r.BeginAttempt(context.Background(), sel, "c"); err == nil {
				t.Fatal("exhausted budget sent an ordinary fallback")
			}
		})
	}

	t.Run("normal fallback keeps distinct-provider dedup", func(t *testing.T) {
		h := t19ExternalHarness(t, 3)
		sel := t19Start(t, h, "external", strings.Repeat("7", 64))
		first := t19Begin(t, h, sel, "b")
		out := t19Finish429(t, h, sel, first.Number)
		permit, err := h.r.PrepareAllocationRetry(sel, t19Evidence(t, h, sel, out, "b"))
		if err != nil {
			t.Fatal(err)
		}
		retry, _, err := h.r.BeginAllocationRetry(context.Background(), sel, permit)
		if err != nil || retry.Number != 2 {
			t.Fatalf("same-provider resend = %+v, %v", retry, err)
		}
		retry.End()
		t19Finish429(t, h, sel, retry.Number)
		path := sel.AllocationPath()
		if path == nil {
			t.Fatal("missing allocation path before fallback")
		}
		if _, err := sel.NextAllocation(AllocationAdvance{Key: allocationSourceKey(path.Source), Cause: allocationAdvanceHTTP}); err != nil {
			t.Fatal(err)
		}
		if _, _, err := h.r.BeginAttempt(context.Background(), sel, "b"); err == nil {
			t.Fatal("ordinary BeginAttempt stopped deduplicating the retried provider")
		}
		fallback, _, err := h.r.BeginAttempt(context.Background(), sel, "c")
		if err != nil || fallback.Number != 3 || fallback.Route.ProviderID != "c" {
			t.Fatalf("ordinary fallback = %+v, %v", fallback, err)
		}
		fallback.End()
		if rows := t19AttemptRows(t, h, sel); len(rows) != 3 || rows[2].Provider != "c" {
			t.Fatalf("fallback rows = %+v", rows)
		}
	})

	t.Run("permit alone sends nothing", func(t *testing.T) {
		h := t19ExternalHarness(t, 3)
		sel := t19Start(t, h, "external", strings.Repeat("8", 64))
		lease := t19Begin(t, h, sel, "b")
		out := t19Finish429(t, h, sel, lease.Number)
		if _, err := h.r.PrepareAllocationRetry(sel, t19Evidence(t, h, sel, out, "b")); err != nil {
			t.Fatal(err)
		}
		if rows := t19AttemptRows(t, h, sel); len(rows) != 1 {
			t.Fatalf("permit preparation wrote an attempt: %+v", rows)
		}
		if _, _, err := h.r.BeginAttempt(context.Background(), sel, "b"); err == nil {
			t.Fatal("permit preparation bypassed ordinary dedup")
		}
		path := sel.AllocationPath()
		if path == nil {
			t.Fatal("missing allocation path before fallback")
		}
		if _, err := sel.NextAllocation(AllocationAdvance{Key: allocationSourceKey(path.Source), Cause: allocationAdvanceHTTP}); err != nil {
			t.Fatal(err)
		}
		fallback, _, err := h.r.BeginAttempt(context.Background(), sel, "c")
		if err != nil || fallback.Number != 2 {
			t.Fatalf("permit preparation consumed the real send budget: %+v, %v", fallback, err)
		}
		fallback.End()
	})

	t.Run("cancelled permit sends nothing", func(t *testing.T) {
		h := t19Harness(t, 3)
		sel := t19Start(t, h, "seq", strings.Repeat("9", 64))
		lease := t19Begin(t, h, sel, "b")
		out := t19Finish429(t, h, sel, lease.Number)
		permit, err := h.r.PrepareAllocationRetry(sel, t19Evidence(t, h, sel, out, "b"))
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, _, err := h.r.BeginAllocationRetry(ctx, sel, permit); err == nil {
			t.Fatal("cancelled resend returned a lease")
		}
		if rows := t19AttemptRows(t, h, sel); len(rows) != 1 {
			t.Fatalf("cancelled resend wrote an attempt: %+v", rows)
		}
		if _, _, err := h.r.BeginAllocationRetry(context.Background(), sel, permit); err == nil {
			t.Fatal("cancelled resend permit was reusable")
		}
	})

	t.Run("one permit one concurrent send", func(t *testing.T) {
		h := t19Harness(t, 3)
		sel := t19Start(t, h, "seq", strings.Repeat("a", 63)+"0")
		lease := t19Begin(t, h, sel, "b")
		out := t19Finish429(t, h, sel, lease.Number)
		permit, err := h.r.PrepareAllocationRetry(sel, t19Evidence(t, h, sel, out, "b"))
		if err != nil {
			t.Fatal(err)
		}
		type result struct {
			lease *AttemptLease
			err   error
		}
		start := make(chan struct{})
		results := make(chan result, 2)
		var wg sync.WaitGroup
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				lease, _, err := h.r.BeginAllocationRetry(context.Background(), sel, permit)
				if lease != nil {
					lease.End()
				}
				results <- result{lease: lease, err: err}
			}()
		}
		close(start)
		wg.Wait()
		close(results)
		success := 0
		for res := range results {
			if res.err == nil {
				success++
				if res.lease == nil || res.lease.Number != 2 {
					t.Fatalf("winning lease = %+v", res.lease)
				}
			}
		}
		if success != 1 {
			t.Fatalf("concurrent permit successes = %d, want 1", success)
		}
		if rows := t19AttemptRows(t, h, sel); len(rows) != 2 {
			t.Fatalf("concurrent permit attempts = %+v", rows)
		}
	})

	t.Run("durable write failure is not swallowed", func(t *testing.T) {
		h := t19Harness(t, 3)
		sel := t19Start(t, h, "seq", strings.Repeat("b", 63)+"0")
		lease := t19Begin(t, h, sel, "b")
		out := t19Finish429(t, h, sel, lease.Number)
		permit, err := h.r.PrepareAllocationRetry(sel, t19Evidence(t, h, sel, out, "b"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.db.Exec(`CREATE TRIGGER t19_fail_attempt BEFORE INSERT ON request_attempts BEGIN SELECT RAISE(ABORT,'test'); END`); err != nil {
			t.Fatal(err)
		}
		if _, _, err := h.r.BeginAllocationRetry(context.Background(), sel, permit); err == nil {
			t.Fatal("attempt write failure returned a send lease")
		}
		if _, err := h.db.Exec(`DROP TRIGGER t19_fail_attempt`); err != nil {
			t.Fatal(err)
		}
		if rows := t19AttemptRows(t, h, sel); len(rows) != 1 {
			t.Fatalf("failed write left an attempt: %+v", rows)
		}
	})
}

func TestT19ReviewEpochPublicationDuringGuard(t *testing.T) {
	for _, state := range []string{"pending", "changed_epoch"} {
		t.Run(state, func(t *testing.T) {
			h := t19Harness(t, 3)
			sel := t19Start(t, h, "seq", strings.Repeat("a", 64))
			first := t19Begin(t, h, sel, "b")
			out := t19Finish429(t, h, sel, first.Number)
			permit, err := h.r.PrepareAllocationRetry(sel, t19Evidence(t, h, sel, out, "b"))
			if err != nil {
				t.Fatal(err)
			}
			lease, _, err := h.r.BeginAllocationRetry(context.Background(), sel, permit, func(configured.Route, string, uint64) error {
				h.r.runtime.DecisionRW.Lock()
				defer h.r.runtime.DecisionRW.Unlock()
				if state == "pending" {
					current := h.r.AllocationPublication()
					h.r.storeAllocationPublication(AllocationPublicationPending, current.DiskRevision, current.Epochs)
				} else {
					t19ChangePublicationEpoch(t, h)
				}
				return nil
			})
			if lease != nil {
				lease.End()
			}
			if err == nil || lease != nil {
				t.Fatalf("revoked allocation returned send lease: number=%v err=%v rows=%d phase=%s", func() int64 {
					if lease != nil {
						return lease.Number
					}
					return 0
				}(), err, len(t19AttemptRows(t, h, sel)), h.r.AllocationPublication().Phase)
			}
		})
	}
}

// TestT19ReviewEpochPublicationDuringDurableWrite holds the SQLite writer open
// so the retry's attempt transaction cannot commit. The publication is revoked
// after the pre-store guard but while the real write is waiting; the retry must
// only discover the revocation after the attempt row commits, abandon that
// durable row and never return a send lease.
func TestT19ReviewEpochPublicationDuringDurableWrite(t *testing.T) {
	for _, state := range []string{"pending", "changed_epoch"} {
		t.Run(state, func(t *testing.T) {
			h := t19Harness(t, 3)
			sel := t19Start(t, h, "seq", strings.Repeat("b", 64))
			first := t19Begin(t, h, sel, "b")
			out := t19Finish429(t, h, sel, first.Number)
			permit, err := h.r.PrepareAllocationRetry(sel, t19Evidence(t, h, sel, out, "b"))
			if err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			conn, err := h.db.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
				t.Fatal(err)
			}
			defer conn.ExecContext(context.Background(), "ROLLBACK")
			guarded := make(chan struct{})
			type result struct {
				lease *AttemptLease
				err   error
			}
			done := make(chan result, 1)
			go func() {
				lease, _, err := h.r.BeginAllocationRetry(ctx, sel, permit, func(configured.Route, string, uint64) error {
					close(guarded)
					return nil
				})
				done <- result{lease: lease, err: err}
			}()
			<-guarded
			waitForGoroutineStack(t, "internal/store.(*Store).StartAttempt")
			if state == "pending" {
				current := h.r.AllocationPublication()
				h.r.storeAllocationPublication(AllocationPublicationPending, current.DiskRevision, nil)
			} else {
				t19ChangePublicationEpoch(t, h)
			}
			if _, err := conn.ExecContext(ctx, "ROLLBACK"); err != nil {
				t.Fatal(err)
			}
			res := <-done
			if res.lease != nil {
				res.lease.End()
			}
			if res.err == nil || res.lease != nil {
				t.Fatalf("revoked allocation returned send lease after durable write: lease=%+v err=%v", res.lease, res.err)
			}
			rows := t19AttemptRows(t, h, sel)
			if len(rows) != 2 {
				t.Fatalf("abandoned retry attempt rows = %+v", rows)
			}
			if rows[1].Status != "failed" || rows[1].DispatchStarted == nil || *rows[1].DispatchStarted ||
				rows[1].ErrorCode == nil || *rows[1].ErrorCode != "config_changed" {
				t.Fatalf("abandoned retry attempt is not provably unsent: %+v", rows[1])
			}
			record := sel.AllocationFacts().Snapshot()
			if len(record.Attempts) != 2 || record.Attempts[1].Number != 2 || record.Attempts[1].Scope != allocationScope {
				t.Fatalf("abandoned allocation facts = %+v", record.Attempts)
			}
			stored, err := h.st.LoadAllocationRecord(ctx, sel.RequestID)
			if err != nil {
				t.Fatal(err)
			}
			if stored == nil || len(stored.Attempts) != 2 || stored.Attempts[1].Number != 2 {
				t.Fatalf("abandoned durable allocation record = %+v", stored)
			}
			var count int64
			if err := h.db.QueryRow(`SELECT attempt_count FROM request_records WHERE request_id=?`, sel.RequestID).Scan(&count); err != nil {
				t.Fatal(err)
			}
			if count != 2 {
				t.Fatalf("abandoned durable attempt count = %d, want 2", count)
			}
		})
	}
}

func TestAllocationRetryNeverBypassesHealth(t *testing.T) {
	t.Run("guard failure blocks the resend", func(t *testing.T) {
		h := t19Harness(t, 3)
		sel := t19Start(t, h, "seq", strings.Repeat("c", 63)+"0")
		lease := t19Begin(t, h, sel, "b")
		out := t19Finish429(t, h, sel, lease.Number)
		permit, err := h.r.PrepareAllocationRetry(sel, t19Evidence(t, h, sel, out, "b"))
		if err != nil {
			t.Fatal(err)
		}
		blocked := errors.New("health recovery owner busy")
		calls := 0
		if _, _, err := h.r.BeginAllocationRetry(context.Background(), sel, permit, func(configured.Route, string, uint64) error {
			calls++
			return blocked
		}); !errors.Is(err, blocked) {
			t.Fatalf("guard error = %v", err)
		}
		if calls != 1 {
			t.Fatalf("guard calls = %d, want 1", calls)
		}
		if rows := t19AttemptRows(t, h, sel); len(rows) != 1 {
			t.Fatalf("blocked resend wrote an attempt: %+v", rows)
		}
		if _, err := h.r.PrepareAllocationRetry(sel, t19Evidence(t, h, sel, out, "b")); err == nil {
			t.Fatal("blocked resend reopened the same evidence")
		}
	})

	t.Run("every resend revalidates", func(t *testing.T) {
		h := t19Harness(t, 3)
		sel := t19Start(t, h, "seq", strings.Repeat("d", 63)+"0")
		lease := t19Begin(t, h, sel, "b")
		out := t19Finish429(t, h, sel, lease.Number)
		var seen []configured.Route
		for number := int64(2); number <= 3; number++ {
			permit, err := h.r.PrepareAllocationRetry(sel, t19Evidence(t, h, sel, out, "b"))
			if err != nil {
				t.Fatal(err)
			}
			retry, _, err := h.r.BeginAllocationRetry(context.Background(), sel, permit, func(route configured.Route, key string, order uint64) error {
				if key != "synthetic-key" || order == 0 {
					t.Fatalf("guard credential evidence = %q/%d", key, order)
				}
				seen = append(seen, route)
				return nil
			})
			if err != nil {
				t.Fatalf("guarded resend %d: %v", number, err)
			}
			if retry.Number != number || retry.Route.ProviderID != "b" {
				t.Fatalf("guarded resend = %+v", retry)
			}
			retry.End()
			out = t19Finish429(t, h, sel, retry.Number)
		}
		if len(seen) != 2 {
			t.Fatalf("guards ran %d times, want 2", len(seen))
		}
		for _, route := range seen {
			if route.ProviderID != "b" {
				t.Fatalf("guard saw route %+v", route)
			}
		}
	})
}
