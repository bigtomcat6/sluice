package health

import (
	"net/http"
	"strconv"
	"testing"
	"time"

	"sluice/internal/upstream"
)

// generic403 is the normalized unknown-403 candidate failure. A 403 that the
// upstream body proves to be a credential or account refusal is a different
// class and must keep the existing shared cooldown.
func generic403() upstream.Failure {
	return testFailure(upstream.FailureUnknown403, upstream.ScopeCandidate, upstream.PenaltyC60)
}

func finish403(ticket *Ticket, client string) {
	ticket.Finish(Result{
		Status:       http.StatusForbidden,
		Failure:      generic403(),
		ClientDigest: client,
	})
}

func newClientedTracker(t *testing.T, start time.Time, name string) (*Tracker, *time.Time, Identity) {
	t.Helper()
	h, now := trackerAt(start)
	h.ReplaceProviders(map[string]string{"p": "cfg"})
	return h, now, h.Identity("cfg", "p", name, "k")
}

func requireCooling(t *testing.T, h *Tracker, id Identity, want bool) {
	t.Helper()
	state := h.State(id)
	cooling := state.State == "cooling" && state.RetryAt != nil
	if cooling != want {
		t.Fatalf("cooling=%t, want %t: %+v", cooling, want, state)
	}
}

// TestClientScoped403KeepsOtherClientsServed reproduces the reported incident:
// one client's generic 403 must not start the shared C60 cooldown while the
// same exact candidate and credential keep serving another client 2xx.
func TestClientScoped403KeepsOtherClientsServed(t *testing.T) {
	h, _, id := newClientedTracker(t, time.Unix(130000, 0), "shared")
	clientA, clientB := h.ClientDigest("opencode/2.2.5"), h.ClientDigest("Python-urllib/3.12")
	if clientA == "" || clientB == "" || clientA == clientB {
		t.Fatalf("client digests are not distinct: %q %q", clientA, clientB)
	}

	h.Begin(id).Finish(Result{Status: http.StatusOK, BusinessSuccess: true, ClientDigest: clientA})
	for i := 0; i < 2; i++ {
		finish403(h.Begin(id), clientB)
	}
	requireCooling(t, h, id, false)
	state := h.State(id)
	if state.State != "auth_error" || state.Status == nil || *state.Status != http.StatusForbidden {
		t.Fatalf("rejected requester lost its diagnostic: %+v", state)
	}

	// The other client's traffic is still served: no failure terminal was
	// counted, so a later third rejection cannot cool either.
	finish403(h.Begin(id), clientB)
	requireCooling(t, h, id, false)
}

// TestClientScoped403EvidenceExpires keeps the rolling evidence bounded to the
// C60 window. While the peer success is inside the window the rejection is
// suppressed; once it is stale, that same rejection and the earlier genuine
// rejection behind it apply the existing threshold at once.
func TestClientScoped403EvidenceExpires(t *testing.T) {
	start := time.Unix(140000, 0)
	h, now, id := newClientedTracker(t, start, "expiry")
	clientA, clientB := h.ClientDigest("agent-a"), h.ClientDigest("agent-b")

	h.Begin(id).Finish(Result{Status: http.StatusOK, BusinessSuccess: true, ClientDigest: clientA})

	*now = start.Add(recentWindow)
	finish403(h.Begin(id), clientB)
	requireCooling(t, h, id, false)

	// A is now stale: no healthy peer remains, so B's suppressed rejection and
	// this one are the existing two genuine terminals. No third is required.
	*now = start.Add(recentWindow + time.Nanosecond)
	finish403(h.Begin(id), clientB)
	requireCooling(t, h, id, true)
}

// TestClientScoped403StalePeerCannotHideBothClients covers the reported
// follow-up: A and B each succeed once, then both switch to 403. A stale
// success must not keep vouching after its own client is rejected.
func TestClientScoped403StalePeerCannotHideBothClients(t *testing.T) {
	start := time.Unix(145000, 0)
	h, now, id := newClientedTracker(t, start, "switched")
	clientA, clientB := h.ClientDigest("agent-a"), h.ClientDigest("agent-b")

	h.Begin(id).Finish(Result{Status: http.StatusOK, BusinessSuccess: true, ClientDigest: clientA})
	h.Begin(id).Finish(Result{Status: http.StatusOK, BusinessSuccess: true, ClientDigest: clientB})

	*now = start.Add(time.Second)
	finish403(h.Begin(id), clientB)
	requireCooling(t, h, id, false)

	// B's rejection invalidated B's own success, and A's success no longer
	// suppresses: the two genuine 403s cool immediately.
	*now = start.Add(2 * time.Second)
	finish403(h.Begin(id), clientA)
	requireCooling(t, h, id, true)
}

func TestClientScoped403CountsBothCompletionOrders(t *testing.T) {
	for _, seedPeers := range []bool{false, true} {
		name := "unsuppressed"
		if seedPeers {
			name = "suppressed"
		}
		for _, completion := range []string{"in-order", "reverse"} {
			t.Run(name+"/"+completion, func(t *testing.T) {
				h, _, id := newClientedTracker(t, time.Unix(145500, 0), "concurrent")
				a, b := h.ClientDigest("agent-a"), h.ClientDigest("agent-b")
				if seedPeers {
					for _, client := range []string{a, b} {
						h.Begin(id).Finish(Result{Status: http.StatusOK, BusinessSuccess: true, ClientDigest: client})
					}
				}
				older, newer := h.Begin(id), h.Begin(id)
				if completion == "reverse" {
					older, newer, a, b = newer, older, b, a
				}
				finish403(older, a)
				requireCooling(t, h, id, false)
				finish403(newer, b)
				requireCooling(t, h, id, true)
			})
		}
	}
}

// TestClientScoped403LateOlderSuccessCannotResurrect proves the observation
// order, not the completion order, decides. A success admitted before a newer
// 403 is ignored even when it finishes last, in either completion order.
func TestClientScoped403LateOlderSuccessCannotResurrect(t *testing.T) {
	for _, tc := range []struct {
		name          string
		finishSuccess bool
	}{
		{name: "rejection finishes first"},
		{name: "success finishes first", finishSuccess: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start := time.Unix(146000, 0)
			h, now, id := newClientedTracker(t, start, "order")
			clientA, clientB := h.ClientDigest("agent-a"), h.ClientDigest("agent-b")

			olderSuccess := h.Begin(id)
			newerReject := h.Begin(id)
			success := Result{Status: http.StatusOK, BusinessSuccess: true, ClientDigest: clientA}
			rejection := Result{Status: http.StatusForbidden, Failure: generic403(), ClientDigest: clientB}
			if tc.finishSuccess {
				olderSuccess.Finish(success)
				newerReject.Finish(rejection)
			} else {
				newerReject.Finish(rejection)
				olderSuccess.Finish(success)
			}
			requireCooling(t, h, id, false)

			// The newer rejection must have invalidated the older success, so a
			// later rejection from A applies the existing threshold instead of
			// being suppressed by stale evidence.
			*now = start.Add(time.Second)
			finish403(h.Begin(id), clientA)
			requireCooling(t, h, id, true)
		})
	}
}

// TestClientScoped403RecoveredEpisodeIsNotBackfilled pins that a verified
// success clears that same client's ambiguous rejection from before it. After
// the client recovers and every success later goes stale, a new episode starts
// from one terminal instead of inheriting the stale one.
func TestClientScoped403RecoveredEpisodeIsNotBackfilled(t *testing.T) {
	start := time.Unix(147000, 0)
	h, now, id := newClientedTracker(t, start, "recovered")
	clientA, clientB := h.ClientDigest("agent-a"), h.ClientDigest("agent-b")

	h.Begin(id).Finish(Result{Status: http.StatusOK, BusinessSuccess: true, ClientDigest: clientA})
	*now = start.Add(time.Second)
	finish403(h.Begin(id), clientB)
	requireCooling(t, h, id, false)

	// B recovers: its own success disproves its earlier rejection.
	*now = start.Add(2 * time.Second)
	h.Begin(id).Finish(Result{Status: http.StatusOK, BusinessSuccess: true, ClientDigest: clientB})

	// Both successes are now stale, so no healthy peer remains. The first
	// rejection of the new episode must not inherit the cleared one.
	*now = start.Add(2*time.Second + recentWindow + time.Nanosecond)
	finish403(h.Begin(id), clientB)
	requireCooling(t, h, id, false)
	*now = start.Add(2*time.Second + recentWindow + 2*time.Nanosecond)
	finish403(h.Begin(id), clientB)
	requireCooling(t, h, id, true)
}

// TestClientScoped403PeerRecoveryKeepsOtherRejections keeps the converse: one
// client's plain success says nothing about a different client that is still
// refused, so the other client's genuine suppressed rejection is retained,
// never silently discarded as recovered. Only an explicit class recovery that
// disproves the episode clears it.
func TestClientScoped403PeerRecoveryKeepsOtherRejections(t *testing.T) {
	start := time.Unix(147500, 0)
	h, now, id := newClientedTracker(t, start, "peer-recovery")
	clientA, clientB := h.ClientDigest("agent-a"), h.ClientDigest("agent-b")

	h.Begin(id).Finish(Result{Status: http.StatusOK, BusinessSuccess: true, ClientDigest: clientA})
	*now = start.Add(time.Second)
	finish403(h.Begin(id), clientB)
	requireCooling(t, h, id, false)

	// A succeeds again; B is still refused, so B's retained rejection applies
	// with the next one as soon as A's evidence is stale.
	*now = start.Add(2 * time.Second)
	h.Begin(id).Finish(Result{Status: http.StatusOK, BusinessSuccess: true, ClientDigest: clientA})
	*now = start.Add(3 * time.Second)
	finish403(h.Begin(id), clientB)
	requireCooling(t, h, id, false)
	*now = start.Add(2*time.Second + recentWindow + time.Nanosecond)
	finish403(h.Begin(id), clientB)
	requireCooling(t, h, id, true)
}

// TestClientScoped403PendingEvidenceIsBounded keeps the suppressed genuine
// rejections bounded: a burst of distinct rejecting clients cannot grow state
// beyond the fixed evidence set.
func TestClientScoped403PendingEvidenceIsBounded(t *testing.T) {
	start := time.Unix(148000, 0)
	h, now, id := newClientedTracker(t, start, "bounded")
	clientA := h.ClientDigest("agent-a")
	h.Begin(id).Finish(Result{Status: http.StatusOK, BusinessSuccess: true, ClientDigest: clientA})

	for i := 0; i < 12; i++ {
		*now = start.Add(time.Duration(i+1) * time.Millisecond)
		finish403(h.Begin(id), h.ClientDigest("rejecting-agent-"+strconv.Itoa(i)))
		requireCooling(t, h, id, false)
	}
	entry := h.entries[id.digest]
	if entry == nil || len(entry.clients) > maxClientEvidence {
		t.Fatalf("client evidence unbounded: %+v", entry)
	}
}

// TestClientDigestDoesNotRetainTheUserAgent keeps the only stored value opaque
// and bounded: the digest is short, does not contain the input and differs
// between clients. The transport's canonical blank is hashed as one ordinary
// identity rather than disabling the exception.
func TestClientDigestDoesNotRetainTheUserAgent(t *testing.T) {
	h, _ := trackerAt(time.Unix(190000, 0))
	const agent = "Python-urllib/3.12"
	digest := h.ClientDigest(agent)
	if len(digest) != 32 || digest == agent {
		t.Fatalf("client digest = %q", digest)
	}
	if other := h.ClientDigest("opencode/2.2.5"); other == "" || other == digest {
		t.Fatalf("other client digest = %q", other)
	}
	blank := h.ClientDigest("")
	if len(blank) != 32 || blank == digest {
		t.Fatalf("blank user agent digest = %q, want one opaque identity", blank)
	}
	if repeat := h.ClientDigest(""); repeat != blank {
		t.Fatalf("blank user agent is not one stable identity: %q != %q", repeat, blank)
	}
}

// TestClientScoped403BlankUserAgentIsOneIdentity proves a missing or invalid
// inbound User-Agent (sent as the transport's canonical blank) is a real
// identity, not a disabled exception: blank counts as another client's healthy
// peer, but the blank client's own success never suppresses its own rejections
// and two blank rejections with no peer still cool.
func TestClientScoped403BlankUserAgentIsOneIdentity(t *testing.T) {
	h, _, id := newClientedTracker(t, time.Unix(191000, 0), "blank")
	blank := h.ClientDigest("")
	h.Begin(id).Finish(Result{Status: http.StatusOK, BusinessSuccess: true, ClientDigest: blank})
	named := h.ClientDigest("agent-b")
	for i := 0; i < 2; i++ {
		finish403(h.Begin(id), named)
	}
	requireCooling(t, h, id, false)

	// The blank client's own success was invalidated by its own rejection, so
	// two blank rejections with no other healthy peer cool as usual.
	h2, _, id2 := newClientedTracker(t, time.Unix(192000, 0), "blank-rejecting")
	blank2 := h2.ClientDigest("")
	h2.Begin(id2).Finish(Result{Status: http.StatusOK, BusinessSuccess: true, ClientDigest: blank2})
	for i := 0; i < 2; i++ {
		finish403(h2.Begin(id2), blank2)
	}
	requireCooling(t, h2, id2, true)
}

// TestStrictSuccessRecordsWithoutHealthEffects pins the strict positive
// evidence hook: it adds inbound-client success evidence for the current
// generation, never counts a request, never clears or applies a penalty, and
// ignores a stale credential generation.
func TestStrictSuccessRecordsWithoutHealthEffects(t *testing.T) {
	h, _, id := newClientedTracker(t, time.Unix(193000, 0), "strict")
	clientA, clientB := h.ClientDigest("agent-a"), h.ClientDigest("agent-b")

	h.BeginClientObservation(id, clientA).Finish(Result{BusinessSuccess: true})
	finish403(h.Begin(id), clientB)
	finish403(h.Begin(id), clientB)
	requireCooling(t, h, id, false)
	if requests := h.State(id).Requests; requests != 2 {
		t.Fatalf("evidence hook counted requests: %d", requests)
	}

	// A recorded success never clears an existing penalty.
	h2, _, id2 := newClientedTracker(t, time.Unix(194000, 0), "strict-penalty")
	for i := 0; i < 2; i++ {
		finish403(h2.Begin(id2), h2.ClientDigest("agent-z"))
	}
	requireCooling(t, h2, id2, true)
	before := h2.State(id2)
	h2.BeginClientObservation(id2, h2.ClientDigest("agent-a")).Finish(Result{BusinessSuccess: true})
	after := h2.State(id2)
	if after.State != "cooling" || after.RetryAt == nil || before.RetryAt == nil || *after.RetryAt != *before.RetryAt {
		t.Fatalf("strict evidence changed a penalty: before=%+v after=%+v", before, after)
	}

	// A stale credential generation is not scored.
	h3, _, id3 := newClientedTracker(t, time.Unix(195000, 0), "strict-rotated")
	rotated := h3.Identity("cfg", "p", "strict-rotated", "new-key")
	if claim := h3.ObserveIdentityAt(rotated, h3.NextIdentityObservation()); claim == nil {
		t.Fatal("rotated credential was not observed")
	}
	h3.BeginClientObservation(id3, h3.ClientDigest("agent-a")).Finish(Result{BusinessSuccess: true})
	finish403(h3.Begin(rotated), h3.ClientDigest("agent-b"))
	finish403(h3.Begin(rotated), h3.ClientDigest("agent-b"))
	requireCooling(t, h3, rotated, true)
}

// TestClientScoped403RequiresAnotherClient keeps same-client success from
// suppressing that client's own rejections, and an unattributed request (no
// stable client identity) always counts.
func TestClientScoped403RequiresAnotherClient(t *testing.T) {
	h, _, id := newClientedTracker(t, time.Unix(150000, 0), "same-client")
	clientB := h.ClientDigest("agent-b")
	h.Begin(id).Finish(Result{Status: http.StatusOK, BusinessSuccess: true, ClientDigest: clientB})
	finish403(h.Begin(id), clientB)
	finish403(h.Begin(id), clientB)
	requireCooling(t, h, id, true)

	h2, _, id2 := newClientedTracker(t, time.Unix(160000, 0), "unattributed")
	h2.Begin(id2).Finish(Result{Status: http.StatusOK, BusinessSuccess: true, ClientDigest: h2.ClientDigest("agent-a")})
	finish403(h2.Begin(id2), "")
	finish403(h2.Begin(id2), "")
	requireCooling(t, h2, id2, true)
}

// TestClientScoped403UsesTheSharedCredential proves the evidence is scoped to
// the exact service and credential: another model of the same provider and
// credential sees it, while another provider never does.
func TestClientScoped403UsesTheSharedCredential(t *testing.T) {
	h, _ := trackerAt(time.Unix(170000, 0))
	h.ReplaceProviders(map[string]string{"p": "cfg", "q": "cfg-q"})
	id := h.Identity("cfg", "p", "scoped", "k")
	clientA, clientB := h.ClientDigest("agent-a"), h.ClientDigest("agent-b")
	h.Begin(id).Finish(Result{Status: http.StatusOK, BusinessSuccess: true, ClientDigest: clientA})

	otherModel := h.Identity("cfg", "p", "other-model", "k")
	finish403(h.Begin(otherModel), clientB)
	finish403(h.Begin(otherModel), clientB)
	requireCooling(t, h, otherModel, false)

	otherProvider := h.Identity("cfg-q", "q", "scoped", "k")
	finish403(h.Begin(otherProvider), clientB)
	finish403(h.Begin(otherProvider), clientB)
	requireCooling(t, h, otherProvider, true)

	// The evidence's own target keeps its shared gate: two 403s from the
	// evidence client's peer still never cool it.
	finish403(h.Begin(id), clientB)
	finish403(h.Begin(id), clientB)
	requireCooling(t, h, id, false)
}

// TestClientScoped403LeavesOtherClassesAlone pins that only the generic
// unknown-403 class is client-scoped. Explicit credential and account refusals
// and ordinary temporary/rate-limit failures keep the existing shared cooldown
// even with fresh other-client success evidence.
func TestClientScoped403LeavesOtherClassesAlone(t *testing.T) {
	for _, tc := range []struct {
		name     string
		class    upstream.FailureClass
		scope    upstream.FailureScope
		penalty  upstream.Penalty
		failures int
	}{
		{"unknown_401", upstream.FailureUnknown401, upstream.ScopeCandidate, upstream.PenaltyC60, 2},
		{"unknown_402", upstream.FailureUnknown402, upstream.ScopeCandidate, upstream.PenaltyC60, 2},
		{"unknown_404", upstream.FailureUnknown404, upstream.ScopeCandidate, upstream.PenaltyC60, 2},
		{"temporary_5xx", upstream.FailureTemporary, upstream.ScopeCandidate, upstream.PenaltyT30, 1},
		{"rate_limit", upstream.FailureRateLimit, upstream.ScopeCandidate, upstream.PenaltyR, 1},
		{"explicit_credential", upstream.FailureCredential, upstream.ScopeCredential, upstream.PenaltyA300, 2},
		{"explicit_account", upstream.FailureAccount, upstream.ScopeCredential, upstream.PenaltyA300, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _, id := newClientedTracker(t, time.Unix(180000, 0), tc.name)
			clientA, clientB := h.ClientDigest("agent-a"), h.ClientDigest("agent-b")
			h.Begin(id).Finish(Result{Status: http.StatusOK, BusinessSuccess: true, ClientDigest: clientA})
			for range tc.failures {
				failure := testFailure(tc.class, tc.scope, tc.penalty)
				h.Begin(id).Finish(Result{Failure: failure, ClientDigest: clientB})
			}
			requireCooling(t, h, id, true)
		})
	}
}

// TestClientScoped403OnlyCoversStatusOnlyEvidence distinguishes an explicitly
// established refusal from an ambiguous permission denial: a native 403 naming
// an account condition, or a vendor-rule 403, keeps the shared cooldown even
// while another client is verified healthy. The exact native permission
// meanings and the bare status are eligible for the client-scoped exception.
func TestClientScoped403OnlyCoversStatusOnlyEvidence(t *testing.T) {
	established := testFailure(upstream.FailureUnknown403, upstream.ScopeCandidate, upstream.PenaltyC60)
	established.Evidence = upstream.EvidenceNativeProtocol

	for _, tc := range []struct {
		name    string
		failure upstream.Failure
		cooling bool
	}{
		{"native_account", established, true},
		{"vendor_rule", func() upstream.Failure {
			failure := established
			failure.Evidence = upstream.EvidenceVendorRule
			return failure
		}(), true},
		{"native_permission", func() upstream.Failure {
			failure := established
			failure.Ambiguous403 = true
			return failure
		}(), false},
		{"bare_status", generic403(), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _, id := newClientedTracker(t, time.Unix(185000, 0), tc.name)
			clientA, clientB := h.ClientDigest("agent-a"), h.ClientDigest("agent-b")
			h.Begin(id).Finish(Result{Status: http.StatusOK, BusinessSuccess: true, ClientDigest: clientA})
			for i := 0; i < 2; i++ {
				h.Begin(id).Finish(Result{Status: http.StatusForbidden, Failure: tc.failure, ClientDigest: clientB})
			}
			requireCooling(t, h, id, tc.cooling)
		})
	}
}

// TestClientScoped403ForgetsRetiredCredential keeps success evidence with the
// credential generation: a rotated credential never inherits the old evidence.
func TestClientScoped403ForgetsRetiredCredential(t *testing.T) {
	start := time.Unix(200000, 0)
	h, now, id := newClientedTracker(t, start, "rotation")
	clientA, clientB := h.ClientDigest("agent-a"), h.ClientDigest("agent-b")
	h.Begin(id).Finish(Result{Status: http.StatusOK, BusinessSuccess: true, ClientDigest: clientA})

	rotated := h.Identity("cfg", "p", "rotation", "new-key")
	if claim := h.ObserveIdentityAt(rotated, h.NextIdentityObservation()); claim == nil {
		t.Fatal("rotated credential was not observed")
	}
	*now = start.Add(time.Second)
	finish403(h.Begin(rotated), clientB)
	finish403(h.Begin(rotated), clientB)
	requireCooling(t, h, rotated, true)
}

// TestClientScoped403ClassRecoveryDoesNotBackfill keeps the recovery fence: a
// verified success covering the ambiguous-403 class disproves suppressed
// rejections observed before it, so the next episode starts from one terminal.
func TestClientScoped403ClassRecoveryDoesNotBackfill(t *testing.T) {
	start := time.Unix(149000, 0)
	h, now, id := newClientedTracker(t, start, "class-recovery")
	clientA, clientB := h.ClientDigest("agent-a"), h.ClientDigest("agent-b")

	h.Begin(id).Finish(Result{Status: http.StatusOK, BusinessSuccess: true, ClientDigest: clientA})
	*now = start.Add(time.Second)
	finish403(h.Begin(id), clientB)
	requireCooling(t, h, id, false)

	*now = start.Add(2 * time.Second)
	h.Begin(id).Finish(Result{
		Status: http.StatusOK, BusinessSuccess: true, ClientDigest: clientA,
		Recovery: upstream.RecoveryEvidence{Candidate: candidateMask(upstream.FailureUnknown403)},
	})

	*now = start.Add(2*time.Second + recentWindow + time.Nanosecond)
	finish403(h.Begin(id), clientB)
	requireCooling(t, h, id, false)
	*now = start.Add(2*time.Second + recentWindow + 2*time.Nanosecond)
	finish403(h.Begin(id), clientB)
	requireCooling(t, h, id, true)
}

func TestClientScoped403LatePreRecoveryRejectionCannotBackfill(t *testing.T) {
	start := time.Unix(200000, 0)
	h, now, id := newClientedTracker(t, start, "late-rejection")
	a, b := h.ClientDigest("agent-a"), h.ClientDigest("agent-b")
	late := h.Begin(id)
	h.Begin(id).Finish(Result{Status: http.StatusOK, BusinessSuccess: true, ClientDigest: a,
		Recovery: upstream.RecoveryEvidence{Candidate: candidateMask(upstream.FailureUnknown403)}})
	*now = start.Add(time.Second)
	finish403(late, b)
	*now = start.Add(recentWindow + time.Nanosecond)
	finish403(h.Begin(id), b)
	requireCooling(t, h, id, false)
	finish403(h.Begin(id), b)
	requireCooling(t, h, id, true)
}

func TestClientScoped403LatePreRecoveryRejectionCannotConsumePending(t *testing.T) {
	start := time.Unix(201000, 0)
	h, now, id := newClientedTracker(t, start, "pending-after-recovery")
	a, b, c := h.ClientDigest("agent-a"), h.ClientDigest("agent-b"), h.ClientDigest("agent-c")
	late := h.Begin(id)
	h.Begin(id).Finish(Result{Status: http.StatusOK, BusinessSuccess: true, ClientDigest: a,
		Recovery: upstream.RecoveryEvidence{Candidate: candidateMask(upstream.FailureUnknown403)}})
	*now = start.Add(time.Second)
	finish403(h.Begin(id), b)
	requireCooling(t, h, id, false)
	*now = start.Add(recentWindow + time.Nanosecond)
	finish403(late, c)
	requireCooling(t, h, id, false)
	finish403(h.Begin(id), b)
	requireCooling(t, h, id, true)
}

func TestClientScoped403RecoveryKeepsRejectionOrder(t *testing.T) {
	for _, completion := range []string{"before-recovery", "after-recovery"} {
		t.Run(completion, func(t *testing.T) {
			start := time.Unix(202000, 0)
			h, now, id := newClientedTracker(t, start, "recovery-order")
			a, b, c := h.ClientDigest("agent-a"), h.ClientDigest("agent-b"), h.ClientDigest("agent-c")
			stalePositive, rejection, recovery := h.Begin(id), h.Begin(id), h.Begin(id)
			if completion == "before-recovery" {
				finish403(rejection, b)
			}
			recovery.Finish(Result{Status: http.StatusOK, BusinessSuccess: true, ClientDigest: a,
				Recovery: upstream.RecoveryEvidence{Candidate: candidateMask(upstream.FailureUnknown403)}})
			*now = start.Add(time.Second)
			if completion == "after-recovery" {
				finish403(rejection, b)
			}
			stalePositive.Finish(Result{Status: http.StatusOK, BusinessSuccess: true, ClientDigest: b})
			*now = start.Add(recentWindow + time.Nanosecond)
			finish403(h.Begin(id), c)
			requireCooling(t, h, id, false)
			finish403(h.Begin(id), c)
			requireCooling(t, h, id, true)
		})
	}
}
